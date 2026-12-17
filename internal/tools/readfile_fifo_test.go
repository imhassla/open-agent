//go:build unix

package tools

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestReadFileRejectsFIFO(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := unix.Mkfifo("pipe", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pipe", "alias"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		ranged bool
	}{
		{"pipe", false},
		{"alias", true},
		{"missing/alias", false},
		{"missing/pipe", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			// Release a blocked read on the old implementation so the failure
			// is reported without hanging the entire test process.
			writer, err := os.OpenFile("pipe", os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			timer := time.AfterFunc(time.Second, func() { writer.Close() })
			if tc.ranged {
				_, err = ReadFileLines(tc.path, 1, 2)
			} else {
				_, err = ReadFile(tc.path, 0)
			}
			if !timer.Stop() {
				t.Error("read_file stalled until the FIFO writer closed")
			}
			if err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Errorf("expected non-regular file error, got %v", err)
			}
		})
	}
}

func TestReadFileRejectsDevice(t *testing.T) {
	if _, err := ReadFile(os.DevNull, 0); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected non-regular file error, got %v", err)
	}
}

func TestReadFileFollowsRegularSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "data.txt", "one\ntwo\n")
	if err := os.Symlink("data.txt", "alias"); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadFile("alias", 0); err != nil || got != "one\ntwo\n" {
		t.Fatalf("read = %q, %v", got, err)
	}
	if got, err := ReadFileLines("missing/alias", 2, 2); err != nil || !strings.HasSuffix(got, "2\ttwo") {
		t.Fatalf("range = %q, %v", got, err)
	}
}
