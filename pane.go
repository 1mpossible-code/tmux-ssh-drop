package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const paneOption = "@ssh-drop-lease"

var (
	paneID      = regexp.MustCompile(`^%[0-9]+$`)
	leasePath   = regexp.MustCompile(`^/tmp/ssh-drop-lease-[0-9]+$`)
	noPane      = errors.New("No ssh-drop connection in this pane")
	changedPane = errors.New("SSH connection in this pane closed or changed")
)

func registerPane(ctx context.Context, host string) (func(), error) {
	pane := os.Getenv("TMUX_PANE")
	if os.Getenv("TMUX") == "" || !paneID.MatchString(pane) {
		return nil, nil
	}
	lease, err := os.CreateTemp("/tmp", "ssh-drop-lease-")
	if err != nil {
		return nil, err
	}
	release := sync.OnceFunc(func() {
		_ = os.Remove(lease.Name())
		_ = lease.Close()
	})
	if err := unix.Flock(int(lease.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		release()
		return nil, err
	}
	if _, err := fmt.Fprintln(lease, pane, host); err != nil {
		release()
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tmux", "set-option", "-p", "-t", pane, paneOption, lease.Name())
	if output, err := cmd.CombinedOutput(); err != nil {
		release()
		return nil, fmt.Errorf("register tmux pane: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return release, nil
}

type paneConnection struct{ pane, lease, host string }

func paneLease(ctx context.Context, pane string) string {
	if !paneID.MatchString(pane) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", "show-options", "-p", "-q", "-v", "-t", pane, paneOption).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(out), "\n")
}

func (c paneConnection) current() paneConnection {
	if paneLease(context.Background(), c.pane) == c.lease {
		c.host = leaseHost(c.pane, c.lease)
		return c
	}
	return paneConnection{}
}

func leaseHost(pane, lease string) string {
	if !leasePath.MatchString(lease) {
		return ""
	}
	file, err := os.OpenFile(lease, os.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(int(file.Fd()), &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0777 != 0600 || int(stat.Uid) != os.Getuid() {
		return ""
	}
	// A live wrapper holds the exclusive lock until its SSH connection ends.
	if err := unix.Flock(int(file.Fd()), unix.LOCK_SH|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, 1024))
	fields := strings.Fields(string(data))
	if err != nil || len(fields) != 2 || fields[0] != pane || !destination.MatchString(fields[1]) {
		return ""
	}
	return fields[1]
}
