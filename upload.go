package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/webp"
	"golang.org/x/sys/unix"
)

const maxFile = 32 << 20

func filePath(payload []byte) string {
	for _, b := range payload {
		if b < 32 || b == 127 {
			return ""
		}
	}
	literal := string(payload)
	for _, path := range []string{literal, unquotePath(literal)} {
		if !filepath.IsAbs(path) {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

// Decode one shell-escaped word without evaluating expansions or shell syntax.
func unquotePath(text string) string {
	var path strings.Builder
	var quote byte
	for i := 0; i < len(text); i++ {
		b := text[i]
		switch {
		case quote != 0 && b == quote:
			quote = 0
		case quote == 0 && (b == '\'' || b == '"'):
			quote = b
		case quote != '\'' && b == '\\':
			if i+1 == len(text) {
				return ""
			}
			if quote == '"' && !strings.ContainsRune("\\\"$`", rune(text[i+1])) {
				path.WriteByte(b)
				continue
			}
			i++
			path.WriteByte(text[i])
		case quote == 0 && b == ' ':
			return ""
		default:
			path.WriteByte(b)
		}
	}
	if quote != 0 {
		return ""
	}
	return path.String()
}

func readFile(path string) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFile {
		return nil, errors.New("expected a regular file no larger than 32 MiB")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxFile+1))
	if err == nil && len(data) > maxFile {
		err = errors.New("file exceeded 32 MiB while reading")
	}
	return data, err
}

func verifiedImage(data []byte) bool {
	config, _, err := image.DecodeConfig(bytes.NewReader(data))
	const maxPixels = 25_000_000
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > maxPixels/config.Height {
		return false
	}
	_, _, err = image.Decode(bytes.NewReader(data))
	return err == nil
}

func uploadFile(path string, confirm func(string) (bool, error), transfer func(string, []byte) (string, error)) (string, error) {
	if path == "" {
		return "", nil
	}
	data, err := readFile(path)
	if err != nil {
		return "", err
	}
	if !verifiedImage(data) {
		ok, err := confirm(path)
		if err != nil || !ok {
			return "", err
		}
	}
	return transfer(safeName(filepath.Base(path)), data)
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func safeName(name string) string {
	name = strings.TrimLeft(unsafeName.ReplaceAllString(name, "_"), ".-")
	if name == "" {
		return "file"
	}
	ext := filepath.Ext(name)
	if len(ext) > 20 {
		ext = ""
	}
	base := strings.TrimSuffix(name, ext)
	return base[:min(len(base), 100-len(ext))] + ext
}

const remoteUpload = `umask 077; dir=$(mktemp -d /tmp/ssh-drop.XXXXXXXX) || exit 1
file="$dir/$1"
if (set -C; exec 3> "$file" || exit 1; cat >&3 || { rm -f "$file"; exit 1; }); then
  printf '%s\n' "$file"
else rmdir "$dir"; exit 1; fi`

func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", "'\"'\"'") + "'"
}

var uploadPath = regexp.MustCompile(`^/tmp/ssh-drop\.[A-Za-z0-9]{8}/([A-Za-z0-9._-]+)\n$`)

func (s *sshSession) upload(ctx context.Context, name string, data []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	remote := "sh -c " + shellQuote(remoteUpload) + " sh " + shellQuote(name)
	cmd := s.command(ctx, remote, s.socket != "")
	cmd.WaitDelay = time.Second
	cmd.Stdin = bytes.NewReader(data)
	var stdout, stderr limitedOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("upload to %s: %w", s.host, ctx.Err())
		}
		return "", fmt.Errorf("upload to %s: %w (SSH stderr: %s)", s.host, err, strconv.QuoteToASCII(strings.TrimSpace(stderr.buf.String())))
	}
	match := uploadPath.FindStringSubmatch(stdout.buf.String())
	if stdout.overflow || len(match) == 0 || match[1] != name {
		return "", fmt.Errorf("upload to %s returned an unexpected path; check SSH startup output", s.host)
	}
	return strings.TrimSuffix(match[0], "\n"), nil
}

type limitedOutput struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (out *limitedOutput) Write(p []byte) (int, error) {
	limit := out.limit
	if limit == 0 {
		limit = 4096
	}
	n := min(len(p), limit-out.buf.Len())
	out.overflow = out.overflow || n < len(p)
	out.buf.Write(p[:n])
	return len(p), nil
}
