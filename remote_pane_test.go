package main

import (
	"bytes"
	"testing"
)

func TestRemoteTTYMarkerSplit(t *testing.T) {
	marker := []byte("\x1edrop-marker:")
	data := []byte("before\x1edrop-marker:/dev/ttys005\x1fafter")
	for split := range len(data) + 1 {
		var terminal bytes.Buffer
		out := ttyOutput{writer: &terminal, marker: marker}
		for _, chunk := range [][]byte{data[:split], data[split:]} {
			if _, err := out.Write(chunk); err != nil {
				t.Fatal(err)
			}
		}
		if err := out.flush(); err != nil {
			t.Fatal(err)
		}
		if tty := out.tty.Load(); tty == nil || *tty != "/dev/ttys005" || terminal.String() != "beforeafter" {
			t.Fatalf("split %d: tty=%v terminal=%q", split, tty, terminal.String())
		}
	}
}

func TestRemotePaneRequiresExactlyOneVerifiedClient(t *testing.T) {
	const tty = "/dev/ttys005"
	const row = tty + "\t/private/tmp/tmux-501/dev\t102\t100000\t103\t100001\t%42\n"
	if got := findRemotePane(row, tty); got == nil || got.pane != "%42" || got.client != "103" {
		t.Fatalf("did not identify the tty's exact client/pane: %+v", got)
	}
	for _, rows := range []string{"", row + row, tty + "\t/tmp/server\t123\t1\t124\t2\t%bad\n"} {
		if got := findRemotePane(rows, tty); got != nil {
			t.Fatalf("used an ambiguous or invalid client: %+v", got)
		}
	}
}
