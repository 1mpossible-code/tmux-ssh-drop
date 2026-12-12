package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"
)

func readDownloadPath(c paneConnection) (string, error) {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return "", err
	}
	defer term.Restore(fd, old)
	t := term.NewTerminal(struct {
		io.Reader
		io.Writer
	}{os.Stdin, os.Stdout},
		"Absolute remote file path (Tab completes, blank cancels): ")
	if w, h, err := term.GetSize(fd); err == nil && w > 0 && h > 0 {
		_ = t.SetSize(w, h)
	}
	t.SetBracketedPasteMode(true)
	defer t.SetBracketedPasteMode(false)
	t.AutoCompleteCallback = func(line string, pos int, key rune) (string, int, bool) {
		if key != '\t' || pos != len(line) {
			return line, pos, false
		}
		completed, options, err := completeRemotePath(line, c.listDirectory)
		if err != nil {
			fmt.Fprintln(t, cleanError(err))
		} else if len(options) > 1 && completed == line {
			fmt.Fprintln(t, strings.Join(options[:min(len(options), 8)], "  "))
		} else if len(options) == 0 {
			fmt.Fprintln(t, "No matching remote paths")
		}
		return completed, len(completed), true
	}
	for {
		line, err := t.ReadLine()
		if !errors.Is(err, term.ErrPasteIndicator) {
			return line, err
		}
		fmt.Fprintln(t, "Paste a single path, then press Enter yourself.")
	}
}

func completeRemotePath(line string, list func(string) ([]string, error)) (string, []string, error) {
	if !path.IsAbs(line) || strings.ContainsFunc(line, unicode.IsControl) {
		return line, nil, errors.New("start with / to complete an absolute remote path")
	}
	split := strings.LastIndexByte(line, '/') + 1
	dir, partial := line[:split], line[split:]
	entries, err := list(dir)
	if err != nil {
		return line, nil, err
	}
	var options []string
	prefix := ""
	for _, entry := range entries {
		if !strings.HasPrefix(entry, partial) || (partial == "" && strings.HasPrefix(entry, ".")) {
			continue
		}
		if len(options) == 0 {
			prefix = entry
		}
		options = append(options, entry)
		for !strings.HasPrefix(entry, prefix) {
			_, size := utf8.DecodeLastRuneInString(prefix)
			prefix = prefix[:len(prefix)-size]
		}
	}
	if len(options) == 0 {
		return line, nil, nil
	}
	return dir + prefix, options, nil
}

const remoteList = `cd "$1" || exit 1
printf 'ssh-drop-list\000'
for entry in ./* ./.[!.]* ./..?*; do
  [ -e "$entry" ] || [ -L "$entry" ] || continue
  suffix=''
  if [ -d "$entry" ]; then suffix=/; fi
  printf '%s%s\000' "${entry#./}" "$suffix"
done`

func (c paneConnection) listDirectory(dir string) ([]string, error) {
	if c.current() != c {
		return nil, changedPane
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	remote := "sh -c " + shellQuote(remoteList) + " sh " + shellQuote(dir)
	cmd := exec.CommandContext(ctx, sshPath, "-T", "-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes", "--", c.host, remote)
	cmd.WaitDelay = time.Second
	stdout := limitedOutput{limit: 128 * 1024}
	var stderr limitedOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("could not list remote directory: %w: %s", err, strings.TrimSpace(stderr.buf.String()))
	}
	data, ok := strings.CutPrefix(stdout.buf.String(), "ssh-drop-list\x00")
	if !ok || stdout.overflow {
		return nil, errors.New("remote directory listing was too large or contained unexpected SSH output")
	}
	var entries []string
	for _, entry := range strings.Split(data, "\x00") {
		if entry != "" && utf8.ValidString(entry) && !strings.ContainsFunc(entry, unicode.IsControl) {
			entries = append(entries, entry)
		}
	}
	return entries, nil
}
