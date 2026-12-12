package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
)

type sshSession struct {
	host, socket string
	output       ttyOutput
}

func newSSHSession(args []string) (*sshSession, []string, func()) {
	session := &sshSession{host: args[0], output: ttyOutput{writer: os.Stdout}}
	defaultArgs := append([]string{"-t", "--"}, args...)
	marker, err := randomHex()
	if err != nil {
		return session, defaultArgs, func() {}
	}
	dir, err := os.MkdirTemp("/tmp", "ssh-drop-ssh-")
	if err != nil {
		return session, defaultArgs, func() {}
	}
	session.socket = filepath.Join(dir, "mux")
	session.output.marker = []byte("\x1e" + marker + ":")
	// Report this SSH channel's actual remote tty before running the shell or command.
	boot := `printf '\036%s:%s\037' "$1" "${SSH_TTY-}"`
	command := "sh -c " + shellQuote(boot) + " sh " + shellQuote(marker) + "; "
	if len(args) == 1 {
		command += `exec "$SHELL" -l`
	} else {
		command += strings.Join(args[1:], " ")
	}
	sshArgs := []string{"-t", "-M", "-o", "ControlPersist=no", "-S", session.socket, "--", session.host, command}
	return session, sshArgs, func() { _ = os.RemoveAll(dir) }
}

func randomHex() (string, error) {
	var value [12]byte
	_, err := rand.Read(value[:])
	return hex.EncodeToString(value[:]), err
}

func (s *sshSession) command(ctx context.Context, remote string, mux bool) *exec.Cmd {
	args := []string{"-T", "-o", "BatchMode=yes", "-o", "ClearAllForwardings=yes"}
	if mux {
		// Never open a new network connection if this particular SSH master is gone.
		args = append(args, "-S", s.socket, "-o", "ControlMaster=no", "-o", "ProxyCommand=/usr/bin/false")
	}
	return exec.CommandContext(ctx, sshPath, append(args, "--", s.host, remote)...)
}

var remoteTTY = regexp.MustCompile(`^/dev/(ttys[0-9]+|pts/[0-9]+|tty[0-9a-z]+)$`)

type ttyOutput struct {
	writer          io.Writer
	marker, pending []byte
	tty             atomic.Pointer[string]
}

func (o *ttyOutput) Write(p []byte) (int, error) {
	if len(o.marker) == 0 {
		return o.writer.Write(p)
	}
	o.pending = append(o.pending, p...)
	i := bytes.Index(o.pending, o.marker)
	if i < 0 {
		end := len(o.pending) - markerSuffix(o.pending, o.marker)
		_, err := o.writer.Write(o.pending[:end])
		o.pending = o.pending[end:]
		return len(p), err
	}
	after := o.pending[i+len(o.marker):]
	end := bytes.IndexByte(after, 0x1f)
	if end < 0 && len(after) <= 64 {
		_, err := o.writer.Write(o.pending[:i])
		o.pending = o.pending[i:]
		return len(p), err
	}
	if end >= 0 {
		tty := string(after[:end])
		if remoteTTY.MatchString(tty) {
			o.tty.Store(&tty)
		}
		o.pending = append(o.pending[:i], after[end+1:]...)
	}
	o.marker = nil
	return len(p), o.flush()
}

func (o *ttyOutput) flush() error {
	_, err := o.writer.Write(o.pending)
	o.pending = nil
	return err
}
