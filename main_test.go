package main

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func TestPasteSplits(t *testing.T) {
	input := "typed\x1b[200~path\x1b[201~tail\x03"
	want := "typed\x1b[200~/tmp/remote.png\x1b[201~tail\x03"
	for i := range len(input) + 1 {
		for j := i; j <= len(input); j++ {
			var parser pasteParser
			var out bytes.Buffer
			calls := 0
			for _, chunk := range []string{input[:i], input[i:j], input[j:]} {
				if err := parser.feed([]byte(chunk), func(p []byte) error { _, err := out.Write(p); return err }, func(p []byte) ([]byte, bool) {
					calls++
					if string(p) != "path" {
						t.Fatalf("unexpected payload: %q", p)
					}
					return []byte("/tmp/remote.png"), false
				}); err != nil {
					t.Fatal(err)
				}
			}
			if out.String() != want || calls != 1 {
				t.Fatalf("splits %d,%d: %q, %d replacements", i, j, out.String(), calls)
			}
		}
	}
}

func TestOversizeAndEscapePassThrough(t *testing.T) {
	var parser pasteParser
	var out bytes.Buffer
	send := func(p []byte) error { _, err := out.Write(p); return err }
	chunks := []string{string(startPaste) + strings.Repeat("a", maxPaste+1), string(startPaste) + "literal" + string(endPaste), "\x1b"}
	for _, chunk := range chunks {
		if err := parser.feed([]byte(chunk), send, func([]byte) ([]byte, bool) { t.Fatal("oversized paste was rewritten"); return nil, false }); err != nil {
			t.Fatal(err)
		}
	}
	if err := parser.flush(send); err != nil || out.String() != strings.Join(chunks, "") {
		t.Fatalf("flush: output length %d, error %v", out.Len(), err)
	}
}

func TestPathForms(t *testing.T) {
	path := filepath.Join(t.TempDir(), "screenshot with 'quotes' at 10.39.10\u202fPM.png")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, form := range []string{path, shellQuote(path), `"` + path + `"`, strings.NewReplacer(" ", `\ `, "'", `\'`).Replace(path)} {
		if actual := filePath([]byte(form)); actual != path {
			t.Errorf("filePath(%q) = %q", form, actual)
		}
	}
	fifo := filepath.Join(filepath.Dir(path), "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{filepath.Dir(path), fifo, path + " " + path, path + "\n", "image.png"} {
		if filePath([]byte(text)) != "" {
			t.Errorf("accepted %q", text)
		}
	}
	if _, err := readFile(fifo); err == nil {
		t.Error("opened FIFO accepted")
	}
}

func TestReplaceFile(t *testing.T) {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if !verifiedImage(picture.Bytes()) || verifiedImage(picture.Bytes()[:35]) {
		t.Fatal("expected a decodable image, not just a PNG header")
	}
	failure := errors.New("SSH failed")
	for _, tc := range []struct {
		label                        string
		data                         []byte
		allow, fail, confirm, upload bool
	}{
		{label: "image", data: picture.Bytes(), upload: true},
		{label: "fake PNG declined", data: []byte("not PNG"), confirm: true},
		{label: "non-image accepted", data: []byte("notes"), allow: true, confirm: true, upload: true},
		{label: "failed transfer", data: picture.Bytes(), fail: true, upload: true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "Screenshot $(x).png")
			if err := os.WriteFile(path, tc.data, 0600); err != nil {
				t.Fatal(err)
			}
			asked, sent := false, false
			remote := "/tmp/ssh-drop.abCD1234/Screenshot_x_.png"
			result, err := uploadFile(path, func(string) (bool, error) {
				asked = true
				return tc.allow, nil
			}, func(name string, data []byte) (string, error) {
				sent = true
				if name != "Screenshot_x_.png" || !bytes.Equal(data, tc.data) {
					t.Fatal("unexpected filename or bytes")
				}
				if tc.fail {
					return "", failure
				}
				return remote, nil
			})
			want := ""
			if tc.upload && !tc.fail {
				want = remote
			}
			if string(result) != want || asked != tc.confirm || sent != tc.upload || (tc.fail && !errors.Is(err, failure)) || (!tc.fail && err != nil) {
				t.Fatalf("got %q, confirmed=%t, uploaded=%t, error=%v", result, asked, sent, err)
			}
		})
	}
}

func TestPopupTargetsOnlyOneClientInTheOriginatingPane(t *testing.T) {
	for rows, want := range map[string]string{
		"/dev/ttys001\t%4\n/dev/ttys002\t%6\n": "/dev/ttys001",
		"/dev/ttys001\t%4\n/dev/ttys002\t%4\n": "",
		"/dev/ttys001\t%6\n":                   "",
	} {
		if got := activeClient(rows, "%4"); got != want {
			t.Errorf("activeClient(%q) = %q, want %q", rows, got, want)
		}
	}
}

func TestConfirmationRequiresFreshLocalInput(t *testing.T) {
	t.Setenv("TMUX", "")
	for name, answer := range map[string]string{
		"no fresh input":       "",
		"approve key":          "y",
		"decline key":          "n",
		"default no":           "\r",
		"pasted y":             string(startPaste) + "y" + string(endPaste) + "n",
		"unicode then approve": "‘y",
		"unicode then decline": "‘n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "notes.txt")
			if err := os.WriteFile(path, []byte("notes"), 0600); err != nil {
				t.Fatal(err)
			}
			master, slave, err := pty.Open()
			if err != nil {
				t.Fatal(err)
			}
			defer master.Close()
			defer slave.Close()
			fd := int(slave.Fd())
			if _, err := term.MakeRaw(fd); err != nil {
				t.Fatal(err)
			}
			frame := string(startPaste) + path + string(endPaste)
			if _, err := master.WriteString(frame + "y\r"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			var out bytes.Buffer
			var uploaded, prompted, reported bool
			const replacement = "/tmp/ssh-drop.abCD1234/notes.txt"
			notices := writerFunc(func(text []byte) (int, error) {
				if bytes.Contains(text, []byte("[y/N]")) {
					prompted = true
					if _, err := master.WriteString(answer); err != nil {
						return 0, err
					}
				}
				if bytes.Contains(text, []byte("Uploaded: "+replacement)) {
					reported = true
					cancel()
				}
				return len(text), nil
			})
			wantUpload := name == "approve key" || name == "unicode then approve"
			err = forwardInput(ctx, fd, writerFunc(func(data []byte) (int, error) {
				cancel()
				return out.Write(data)
			}), notices, "test-host", func(context.Context) *uploadTarget { return nil }, func(context.Context, string, []byte) (string, error) {
				uploaded = true
				return replacement, nil
			})
			want := frame
			if wantUpload {
				want = ""
			}
			wantErr := context.Canceled
			if answer == "" {
				wantErr = context.DeadlineExceeded
			}
			if !prompted || out.String() != want || uploaded != wantUpload || reported != wantUpload || !errors.Is(err, wantErr) {
				t.Fatalf("prompted=%t, sent %q, uploaded=%t, error=%v", prompted, out.String(), uploaded, err)
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(data []byte) (int, error) { return w(data) }

func TestConfirmationIgnoresTerminalSequences(t *testing.T) {
	for _, sequence := range []string{"\x1by", "\x1b[Y", "\x1b[121;3u", "\x1bOy", "\x1b]0;y\a", "\x1b]0;“y\a", "\x1bP+y\x1b\\", "\x9by"} {
		var keys confirmationKeys
		for i := range len(sequence) {
			if keys.plain(sequence[i]) {
				t.Fatalf("treated byte %q of %q as a literal key", sequence[i], sequence)
			}
		}
		if !keys.plain('y') {
			t.Fatalf("plain key rejected after %q", sequence)
		}
	}
}

func TestConfirmationIgnoresSplitUnicode(t *testing.T) {
	for _, answer := range []byte{'y', 'n'} {
		var keys confirmationKeys
		for _, part := range []string{"\xe2", "\x80", "\x98"} {
			if keys.plain(part[0]) {
				t.Fatalf("treated UTF-8 byte %q as a literal key", part)
			}
		}
		if !keys.plain(answer) {
			t.Fatalf("plain key %q rejected after UTF-8", answer)
		}
	}
}

func TestSplitAltYDoesNotApprove(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()
	fd := int(slave.Fd())
	if _, err := term.MakeRaw(fd); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	prompt := make(chan struct{}, 1)
	approved := make(chan bool, 1)
	go func() {
		yes, err := confirmInline(ctx, fd, writerFunc(func(text []byte) (int, error) {
			if bytes.Contains(text, []byte("[y/N]")) {
				prompt <- struct{}{}
			}
			return len(text), nil
		}), "/tmp/notes.txt", "test-host")
		approved <- yes && err == nil
	}()
	select {
	case <-prompt:
	case <-ctx.Done():
		t.Fatal("confirmation prompt never appeared")
	}
	write := func(text string) {
		if _, err := master.WriteString(text); err != nil {
			t.Fatal(err)
		}
	}
	write("\x1b")
	time.Sleep(75 * time.Millisecond)
	write("y")
	select {
	case result := <-approved:
		t.Fatalf("Alt+y resolved confirmation: %v", result)
	case <-time.After(150 * time.Millisecond):
	}
	write("y")
	if !<-approved {
		t.Fatal("literal y did not immediately approve")
	}
}

func TestSizeLimitAndOrdinaryPaste(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxFile + 1); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"ordinary paste", path} {
		out, err := uploadFile(filePath([]byte(text)), func(string) (bool, error) {
			t.Fatal("unexpected confirmation")
			return false, nil
		}, func(string, []byte) (string, error) { t.Fatal("unexpected upload"); return "", nil })
		if out != "" || (err != nil) != (text == path) {
			t.Fatalf("got %q, %v for %q", out, err, text)
		}
	}
}
