package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/term"
)

const popupApproved = 42

func confirm(ctx context.Context, fd int, notices io.Writer, path, host string) (bool, error) {
	pane := os.Getenv("TMUX_PANE")
	if pane == "" || os.Getenv("TMUX") == "" {
		return confirmInline(ctx, fd, notices, path, host)
	}
	clients, err := exec.CommandContext(ctx, "tmux", "list-clients", "-F", "#{client_name}\t#{pane_id}").Output()
	client := activeClient(string(clients), pane)
	if err != nil || client == "" {
		return confirmInline(ctx, fd, notices, path, host)
	}
	self, err := os.Executable()
	if err != nil {
		return false, err
	}
	cmd := exec.CommandContext(ctx, "tmux", "display-popup", "-E", "-c", client, "-t", pane,
		"-w", "80%", "-h", "45%", "-T", "Confirm file upload", self, "--confirm-popup", host, path)
	var stderr limitedOutput
	cmd.Stderr = &stderr
	err = cmd.Run()
	// The pane may have received keystrokes just before the popup opened.
	if drainErr := discardTTYInput(ctx, fd); drainErr != nil {
		return false, drainErr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == popupApproved {
		return true, nil
	}
	if stderr.buf.Len() != 0 {
		return false, fmt.Errorf("tmux confirmation: %s", strings.TrimSpace(stderr.buf.String()))
	}
	return false, nil
}

func activeClient(rows, pane string) string {
	var client string
	for _, row := range strings.Split(rows, "\n") {
		name, active, ok := strings.Cut(row, "\t")
		if !ok || active != pane || name == "" {
			continue
		}
		if client != "" {
			return ""
		}
		client = name
	}
	return client
}

func popupConfirmation(host, path string) int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil || !term.IsTerminal(int(os.Stdout.Fd())) {
		if err == nil {
			_ = term.Restore(fd, old)
		}
		return 1
	}
	defer term.Restore(fd, old)
	if _, err := fmt.Fprint(os.Stdout, "\x1b[?2004h"); err != nil {
		return 1
	}
	defer fmt.Fprint(os.Stdout, "\x1b[?2004l")
	yes, err := confirmInline(context.Background(), fd, os.Stdout, path, host)
	if err == nil && yes {
		return popupApproved
	}
	return 1
}
