package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

func openDownload(pane, client, lease string) {
	c := paneConnection{pane: pane, lease: lease}.current()
	if c.host == "" {
		tmuxMessage(client, noPane.Error())
		return
	}
	self, err := os.Executable()
	if err == nil {
		cmd := exec.Command("tmux", "display-popup", "-E", "-c", client, "-t", pane,
			"-w", "80%", "-h", "45%", "-T", "Download from SSH pane", self, "--download-popup", pane, c.lease)
		err = cmd.Run()
	}
	if err != nil {
		tmuxMessage(client, "ssh-drop: could not open the download popup")
	}
}

func tmuxMessage(client, message string) {
	if err := exec.Command("tmux", "display-message", "-c", client, message).Run(); err != nil {
		fmt.Fprintln(os.Stderr, message)
	}
}

func downloadPopup(pane, lease string) {
	c := paneConnection{pane: pane, lease: lease}.current()
	if c.host == "" {
		fmt.Fprintln(os.Stdout, changedPane)
	} else {
		fmt.Fprintf(os.Stdout, "Download from %s\n", c.host)
		line, err := readDownloadPath(c)
		if errors.Is(err, io.EOF) || (err == nil && line == "") {
			return
		}
		if err == nil {
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM)
			err = downloadFromPane(ctx, c, line)
			canceled := ctx.Err() != nil
			stop()
			if canceled {
				return
			}
		}
		if err != nil {
			fmt.Fprintf(os.Stdout, "ssh-drop: %s\n", cleanError(err))
		}
	}
	fmt.Fprint(os.Stdout, "Press Enter to close. ")
	_, _ = bufio.NewReader(os.Stdin).ReadSlice('\n')
}

func downloadFromPane(ctx context.Context, c paneConnection, remote string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "Downloads")
	local, err := downloadPastedPath(remote, func(remote string) (string, error) {
		return downloadFile(dir, remote, func() bool {
			return ctx.Err() == nil && c.current() == c
		}, func(temp string) error {
			return sftpDownload(ctx, c.host, remote, dir, filepath.Base(temp))
		})
	})
	if err == nil {
		fmt.Fprintf(os.Stdout, "Downloaded to %q\n", local)
	}
	return err
}

func downloadFile(dir, remote string, connected func() bool, fetch func(string) error) (string, error) {
	name := path.Base(remote)
	if !path.IsAbs(remote) || name == "/" || name == "." || name == ".." || strings.HasSuffix(remote, "/") || strings.ContainsFunc(remote, unicode.IsControl) {
		return "", errors.New("enter an absolute remote file path without control characters")
	}
	if !connected() {
		return "", changedPane
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	final := filepath.Join(dir, name)
	if _, err := os.Lstat(final); err == nil {
		return "", fmt.Errorf("already exists: %s: %w", final, os.ErrExist)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".ssh-drop-part-")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	if err := file.Close(); err != nil {
		return "", err
	}
	if err := fetch(file.Name()); err != nil {
		return "", err
	}
	if !connected() {
		return "", changedPane
	}
	// A hard link publishes the finished file atomically without replacing any entry.
	if err := os.Link(file.Name(), final); err != nil {
		return "", fmt.Errorf("could not save to %s: %w", final, err)
	}
	return final, nil
}

var remoteFileMissing = errors.New("remote file not found")

func downloadPastedPath(remote string, save func(string) (string, error)) (string, error) {
	if strings.HasPrefix(remote, `"`) || strings.HasPrefix(remote, `'`) {
		if decoded := unquotePath(remote); path.IsAbs(decoded) {
			remote = decoded
		}
	}
	local, err := save(remote)
	if errors.Is(err, remoteFileMissing) && strings.Contains(remote, `\ `) {
		if decoded := unquotePath(remote); path.IsAbs(decoded) && decoded != remote {
			return save(decoded)
		}
	}
	return local, err
}

func sftpDownload(ctx context.Context, host, remote, dir, temp string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/sftp", "-q", "-b", "-", "-o", "BatchMode=yes",
		"-o", "ClearAllForwardings=yes", "-o", "ConnectTimeout=10", "--", host)
	cmd.Dir = dir
	cmd.WaitDelay = time.Second
	cmd.Stdin = strings.NewReader("get " + sftpPath(remote) + " " + sftpPath(temp) + "\n")
	var stdout, stderr limitedOutput
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		detail := strings.TrimSpace(stderr.buf.String())
		if strings.HasSuffix(detail, " not found.") {
			return fmt.Errorf("download from %s: %w: %s", host, remoteFileMissing, detail)
		}
		return fmt.Errorf("download from %s: %w: %s", host, err, detail)
	}
	return nil
}

func sftpPath(value string) string {
	// OpenSSH sftp's quoted arguments are literal, including wildcard characters.
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}
