package main

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const tmuxClients = "#{client_tty}\t#{socket_path}\t#{pid}\t#{start_time}\t#{client_pid}\t#{client_created}\t#{pane_id}"

const remoteClients = `root=${TMUX_TMPDIR:-/tmp}
for socket in "$root/tmux-$(id -u)"/*; do
  [ -S "$socket" ] || continue
  tmux -S "$socket" list-clients -F "$1" 2>/dev/null || :
done`

// These events invalidate the guard even if the client returns to its original pane.
// Conservatively, a focus change elsewhere on the same server also invalidates it.
var paneEvents = []string{"window-pane-changed", "session-window-changed", "client-session-changed", "client-detached"}
var decimal = regexp.MustCompile(`^[0-9]+$`)

type uploadTarget struct {
	ssh           *sshSession
	tty, socket   string
	server, start string
	client, since string
	pane, token   string
	hookIndex     uint64
}

func (s *sshSession) pin(ctx context.Context) *uploadTarget {
	tty := s.output.tty.Load()
	if tty == nil || s.socket == "" {
		return nil
	}
	rows := s.runOutput(ctx, "sh -c "+shellQuote(remoteClients)+" sh "+shellQuote(tmuxClients))
	target := findRemotePane(rows, *tty)
	if target == nil {
		return nil
	}
	token, err := randomHex()
	if err != nil {
		return nil
	}
	target.ssh, target.token = s, token
	index, _ := strconv.ParseUint(token[:7], 16, 32)
	target.hookIndex = index | (1 << 30)
	if !target.arm(ctx) {
		target.close()
		return nil
	}
	return target
}

func findRemotePane(rows, tty string) *uploadTarget {
	if !remoteTTY.MatchString(tty) {
		return nil
	}
	var found *uploadTarget
	for _, row := range strings.Split(rows, "\n") {
		f := strings.Split(row, "\t")
		if len(f) == 0 || f[0] != tty {
			continue
		}
		if found != nil || len(f) != 7 || !path.IsAbs(f[1]) || !paneID.MatchString(f[6]) {
			return nil
		}
		for _, value := range f[2:6] {
			if !decimal.MatchString(value) {
				return nil
			}
		}
		found = &uploadTarget{tty: tty, socket: f[1], server: f[2], start: f[3], client: f[4], since: f[5], pane: f[6]}
	}
	return found
}

func (t *uploadTarget) predicate() string {
	client := tmuxEqual("client_tty", t.tty)
	for _, f := range [][2]string{{"client_pid", t.client}, {"client_created", t.since}, {"pane_id", t.pane}, {"client_readonly", "0"}, {"bracket_paste_flag", "1"}, {"pane_in_mode", "0"}} {
		client = tmuxAnd(client, tmuxEqual(f[0], f[1]))
	}
	sameServer := tmuxAnd(tmuxEqual("pid", t.server), tmuxEqual("start_time", t.start))
	return tmuxAnd(sameServer, "#{==:#{L:#{?"+client+",1,}},1}")
}

func tmuxEqual(variable, literal string) string { return "#{==:#{" + variable + "}," + literal + "}" }
func tmuxAnd(a, b string) string                { return "#{&&:" + a + "," + b + "}" }

func (t *uploadTarget) option() string { return "@ssh-drop-" + t.token }

func (t *uploadTarget) hook(event string) string {
	return fmt.Sprintf("%s[%d]", event, t.hookIndex)
}

func (t *uploadTarget) cleanup() string {
	commands := []string{"set-option -suq " + t.option()}
	for _, event := range paneEvents {
		commands = append(commands, "set-hook -gu "+t.hook(event))
	}
	return strings.Join(commands, " ; ")
}

func (t *uploadTarget) arm(ctx context.Context) bool {
	commands := []string{"set-option -s " + t.option() + " 1"}
	for _, event := range paneEvents {
		commands = append(commands, "set-hook -g "+t.hook(event)+" "+strconv.Quote(t.cleanup()))
	}
	commands = append(commands, "display-message -p ssh-drop-armed")
	return t.tmux(ctx, "if-shell", "-F", "-t", t.pane, t.predicate(), strings.Join(commands, " ; ")) == "ssh-drop-armed\n"
}

func (t *uploadTarget) paste(ctx context.Context, remote string) bool {
	if !uploadPath.MatchString(remote + "\n") {
		return false
	}
	buffer := "ssh-drop-" + t.token
	command := "set-buffer -b " + buffer + " -- " + remote + " ; paste-buffer -d -p -b " + buffer +
		" -t " + t.pane + " ; display-message -p ssh-drop-pasted"
	condition := tmuxAnd(t.predicate(), tmuxEqual(t.option(), "1"))
	return t.tmux(ctx, "if-shell", "-F", "-t", t.pane, condition, command) == "ssh-drop-pasted\n"
}

func (t *uploadTarget) close() {
	// Avoid touching a different server if the socket was replaced during the upload.
	condition := tmuxAnd(tmuxEqual("pid", t.server), tmuxEqual("start_time", t.start))
	t.tmux(context.Background(), "if-shell", "-F", condition, t.cleanup())
}

func (t *uploadTarget) tmux(ctx context.Context, args ...string) string {
	command := "tmux -S " + shellQuote(t.socket)
	for _, arg := range args {
		command += " " + shellQuote(arg)
	}
	return t.ssh.runOutput(ctx, command)
}

func (s *sshSession) runOutput(ctx context.Context, command string) string {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmd := s.command(ctx, command, true)
	cmd.WaitDelay = time.Second
	out := limitedOutput{limit: 128 * 1024}
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil || out.overflow {
		return ""
	}
	return out.buf.String()
}
