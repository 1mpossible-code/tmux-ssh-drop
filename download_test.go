package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/sys/unix"
)

func TestDownloadFile(t *testing.T) {
	const remote = "/remote/a file.txt"
	const name = "a file.txt"
	failure := errors.New("transfer failed")
	for _, tc := range []struct {
		label, existing string
		transferErr     error
		want            error
		loseConnection  bool
		race            bool
	}{
		{label: "spaces"},
		{label: "existing", existing: "keep", want: os.ErrExist},
		{label: "failed", transferErr: failure, want: failure},
		{label: "connection changes", loseConnection: true, want: changedPane},
		{label: "conflict during transfer", race: true, want: os.ErrExist},
	} {
		t.Run(tc.label, func(t *testing.T) {
			dir := t.TempDir()
			final := filepath.Join(dir, name)
			if tc.existing != "" {
				if err := os.WriteFile(final, []byte(tc.existing), 0600); err != nil {
					t.Fatal(err)
				}
			}
			available, transferred := true, false
			got, err := downloadFile(dir, remote, func() bool { return available }, func(temp string) error {
				transferred = true
				if err := os.WriteFile(temp, []byte("received"), 0600); err != nil {
					return err
				}
				available = !tc.loseConnection
				if tc.race {
					return os.WriteFile(final, []byte("new"), 0600)
				}
				return tc.transferErr
			})
			if !errors.Is(err, tc.want) || transferred != (tc.existing == "") || (err == nil && got != final) {
				t.Fatalf("path=%q error=%v transferred=%v", got, err, transferred)
			}
			wantContent := tc.existing
			if tc.race {
				wantContent = "new"
			} else if err == nil {
				wantContent = "received"
			}
			assertDownload(t, dir, final, wantContent)
		})
	}
}

func assertDownload(t *testing.T, dir, final, want string) {
	t.Helper()
	data, err := os.ReadFile(final)
	if want == "" && !errors.Is(err, os.ErrNotExist) || want != "" && (err != nil || string(data) != want) {
		t.Fatalf("final contents=%q error=%v, want %q", data, err, want)
	}
	if partials, _ := filepath.Glob(filepath.Join(dir, ".ssh-drop-part-*")); len(partials) != 0 {
		t.Fatalf("left partial files: %v", partials)
	}
}

func TestMissingOrStalePaneConnection(t *testing.T) {
	file, err := os.CreateTemp("/tmp", "ssh-drop-lease-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.WriteString("%12 mm\n"); err != nil {
		t.Fatal(err)
	}
	if leaseHost("%12", "") != "" || leaseHost("%12", file.Name()) != "" {
		t.Fatal("used an absent or unlocked lease")
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if leaseHost("%12", file.Name()) != "mm" || leaseHost("%13", file.Name()) != "" {
		t.Fatal("live lease did not identify only its own pane")
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if leaseHost("%12", file.Name()) != "" {
		t.Fatal("used a closed connection's lease")
	}
	_, err = downloadFile(t.TempDir(), "/remote/file", func() bool { return false }, func(string) error {
		t.Fatal("started a download without a live connection")
		return nil
	})
	if !errors.Is(err, changedPane) {
		t.Fatalf("download without a connection: %v", err)
	}
}

func TestRemotePathCompletion(t *testing.T) {
	for _, tc := range []struct {
		line, want string
		options    []string
	}{
		{"/dir/Down", "/dir/Download check ", []string{"Download check 1.txt", "Download check 2.txt"}},
		{"/dir/Download check 2", "/dir/Download check 2.txt", []string{"Download check 2.txt"}},
		{"/dir/Folder", "/dir/Folder with spaces/", []string{"Folder with spaces/"}},
		{"/dir/.priv", "/dir/.private", []string{".private"}},
		{"/dir/nope", "/dir/nope", nil},
		{"/dir/unicode", "/dir/unicode", []string{"unicodeé", "unicodeê"}},
	} {
		got, options, err := completeRemotePath(tc.line, func(dir string) ([]string, error) {
			if dir != "/dir/" {
				t.Fatalf("listed %q", dir)
			}
			return []string{".private", "Download check 1.txt", "Download check 2.txt", "Folder with spaces/", "unicodeé", "unicodeê"}, nil
		})
		if err != nil || got != tc.want || !reflect.DeepEqual(options, tc.options) {
			t.Fatalf("completion of %q: got %q, %q, %v", tc.line, got, options, err)
		}
	}
}

func TestDownloadPastedPath(t *testing.T) {
	for _, tc := range []struct {
		input string
		first error
		want  []string
	}{
		{`/dir/a b.txt`, nil, []string{`/dir/a b.txt`}},
		{`"/dir/a b.txt"`, nil, []string{`/dir/a b.txt`}},
		{`/dir/a\ b.txt`, nil, []string{`/dir/a\ b.txt`}},
		{`/dir/a\ b.txt`, remoteFileMissing, []string{`/dir/a\ b.txt`, `/dir/a b.txt`}},
		{`/dir/a\ b.txt`, os.ErrPermission, []string{`/dir/a\ b.txt`}},
	} {
		var seen []string
		_, _ = downloadPastedPath(tc.input, func(path string) (string, error) {
			seen = append(seen, path)
			if len(seen) == 1 {
				return "", tc.first
			}
			return "", nil
		})
		if !reflect.DeepEqual(seen, tc.want) {
			t.Fatalf("attempts for %q: got %q, want %q", tc.input, seen, tc.want)
		}
	}
}

func TestSFTPPathIsOneQuotedArgument(t *testing.T) {
	if got := sftpPath(`/dir/a \" *?[x].txt`); got != `"/dir/a \\\" *?[x].txt"` {
		t.Fatalf("unexpected batch argument: %q", got)
	}
	for _, remote := range []string{"relative", "/dir/", "/dir/file\nget other", "/dir/.."} {
		if _, err := downloadFile(t.TempDir(), remote, func() bool {
			t.Fatal("accepted invalid path")
			return true
		}, nil); err == nil {
			t.Fatalf("accepted %q", remote)
		}
	}
}
