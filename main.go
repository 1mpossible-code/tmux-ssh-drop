package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const sshPath = "/usr/bin/ssh"

var destination = regexp.MustCompile(`^[A-Za-z0-9_.%+@:\[\]][A-Za-z0-9_.%+@:\[\]-]*$`)

func main() {
	args := os.Args[1:]
	if len(args) == 4 && args[0] == "--download-open" {
		lease, _ := strings.CutPrefix(args[3], "lease=")
		openDownload(args[1], args[2], lease)
		return
	}
	if len(args) == 3 && args[0] == "--download-popup" {
		downloadPopup(args[1], args[2])
		return
	}
	if len(args) == 3 && args[0] == "--confirm-popup" && destination.MatchString(args[1]) {
		os.Exit(popupConfirmation(args[1], args[2]))
	}
	if len(args) == 0 || !destination.MatchString(args[0]) || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		fmt.Fprintln(os.Stderr, "Usage from a terminal: ssh-drop HOST [REMOTE_COMMAND ...]")
		os.Exit(2)
	}
	if err := connect(args); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() >= 0 {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "ssh-drop:", err)
		os.Exit(1)
	}
}

func connect(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return err
	}
	defer term.Restore(fd, old)

	size, err := pty.GetsizeFull(os.Stdin)
	if err != nil {
		return err
	}
	session, sshArgs, cleanup := newSSHSession(args)
	defer cleanup()
	cmd := exec.Command(sshPath, sshArgs...)
	master, err := pty.StartWithSize(cmd, size)
	if err != nil {
		return err
	}
	defer master.Close()
	return bridgeSession(ctx, fd, master, cmd, session)
}

func bridgeSession(ctx context.Context, fd int, master *os.File, cmd *exec.Cmd, session *sshSession) error {
	ctx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	output := make(chan error, 1)
	go func() {
		_, err := io.Copy(&session.output, master)
		if flushErr := session.output.flush(); err == nil {
			err = flushErr
		}
		output <- err
		disconnect()
	}()
	go resize(ctx, master)
	if release, err := registerPane(ctx, session.host); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "\r\nssh-drop: download shortcut unavailable: %s\r\n", cleanError(err))
	} else if release != nil {
		defer release()
		defer context.AfterFunc(ctx, release)()
	}

	inputErr := forwardInput(ctx, fd, master, os.Stderr, session.host, session.pin, session.upload)
	if !errors.Is(inputErr, context.Canceled) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return inputErr
	}
	select {
	case err := <-output:
		if err == nil || errors.Is(err, syscall.EIO) {
			return cmd.Wait()
		}
		inputErr = err
	default:
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	return inputErr
}

func resize(ctx context.Context, master *os.File) {
	changed := make(chan os.Signal, 1)
	signal.Notify(changed, syscall.SIGWINCH)
	defer signal.Stop(changed)
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
			_ = pty.InheritSize(os.Stdin, master)
		}
	}
}

func forwardInput(ctx context.Context, fd int, master, notices io.Writer, host string,
	pin func(context.Context) *uploadTarget, transfer func(context.Context, string, []byte) (string, error),
) error {
	send := func(data []byte) error {
		if len(data) == 0 {
			return nil
		}
		_, err := master.Write(data)
		return err
	}
	replace := func(data []byte) ([]byte, bool) {
		path := filePath(data)
		if path == "" {
			return data, false
		}
		target := pin(ctx)
		if target != nil {
			defer target.close()
		}
		asked := false
		remote, err := uploadFile(path, func(path string) (bool, error) {
			asked = true
			return confirm(ctx, fd, notices, path, host)
		}, func(name string, content []byte) (string, error) {
			return transfer(ctx, name, content)
		})
		if err != nil && ctx.Err() == nil {
			fmt.Fprintf(notices, "\r\nssh-drop: %s; original paste kept\r\n", cleanError(err))
		}
		if remote == "" {
			return data, asked
		}
		if target == nil || !target.paste(ctx, remote) {
			fmt.Fprintf(notices, "\r\nUploaded: %s\r\n", remote)
		}
		return nil, asked
	}
	return readPastes(ctx, fd, send, replace)
}

func readPastes(ctx context.Context, fd int, send func([]byte) error, replace pasteReplacement) error {
	var parser pasteParser
	var lastRead time.Time
	buf := make([]byte, 4096)
	for {
		wait := 100
		if !parser.inPaste && len(parser.pending) != 0 {
			wait = 50 // An ordinary Esc should not wait as long as a split paste.
		}
		n, err := readTTY(ctx, fd, buf, wait)
		if err != nil {
			return err
		}
		if n != 0 {
			lastRead = time.Now()
			err = parser.feed(buf[:n], send, replace)
		} else if !parser.inPaste || time.Since(lastRead) >= time.Second {
			err = parser.flush(send)
		}
		if err != nil {
			return err
		}
	}
}

func readTTY(ctx context.Context, fd int, buf []byte, ms int) (int, error) {
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		ready, err := unix.Poll(poll, ms)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil || ready == 0 {
			return 0, err
		}
		n, err := unix.Read(fd, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil && n == 0 {
			err = io.EOF
		}
		return n, err
	}
}

func discardTTYInput(ctx context.Context, fd int) error {
	var buf [256]byte
	for {
		n, err := readTTY(ctx, fd, buf[:], 0)
		if err != nil || n == 0 {
			return err
		}
	}
}

func confirmInline(ctx context.Context, fd int, notices io.Writer, path, host string) (bool, error) {
	// Discard terminal type-ahead before asking for consent, including bytes not yet read.
	if err := discardTTYInput(ctx, fd); err != nil {
		return false, err
	}
	if _, err := fmt.Fprintf(notices, "\r\nssh-drop: upload %s to %s? [y/N] (press one key) ", strconv.QuoteToASCII(path), host); err != nil {
		return false, err
	}
	defer fmt.Fprint(notices, "\r\n")
	var parser pasteParser
	var keys confirmationKeys
	var done, yes bool
	consume := func(data []byte) error {
		if parser.inPaste || done {
			return nil
		}
		for _, b := range data {
			if !keys.plain(b) {
				continue
			}
			switch b {
			case 'y', 'Y':
				done, yes = true, true
				return nil
			case 'n', 'N', '\r', '\n', 3:
				done = true
				return nil
			}
		}
		return nil
	}
	buf := make([]byte, 256)
	for !done {
		n, err := readTTY(ctx, fd, buf, 100)
		if err != nil {
			return false, err
		}
		if n != 0 {
			_ = parser.feed(buf[:n], consume, nil)
		}
	}
	return yes, nil
}

func cleanError(err error) string {
	text := strconv.QuoteToASCII(err.Error())
	return text[1 : len(text)-1]
}
