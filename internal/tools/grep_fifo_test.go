//go:build unix

package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestGrepSkipsFIFO(t *testing.T) {
	for _, kind := range []string{"direct", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			pipe := filepath.Join(root, "a.pipe")
			if kind == "symlink" {
				target := filepath.Join(t.TempDir(), "pipe")
				if err := os.Symlink(target, pipe); err != nil {
					t.Fatal(err)
				}
				pipe = target
			}
			if err := unix.Mkfifo(pipe, 0o600); err != nil {
				t.Fatal(err)
			}
			// An idle writer makes a mistaken read block. Closing it on timeout
			// lets even a broken implementation finish the scan.
			writer, err := os.OpenFile(pipe, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			mustWrite(t, filepath.Join(root, "b.txt"), "needle\n")
			if err := os.Symlink("b.txt", filepath.Join(root, "c.txt")); err != nil {
				t.Fatal(err)
			}
			timer := time.AfterFunc(time.Second, func() { writer.Close() })
			got, err := Grep(context.Background(), "needle", root, 10)
			if !timer.Stop() {
				t.Error("grep stalled until the FIFO writer closed")
			}
			if err != nil || !strings.Contains(got, "b.txt:1:needle") || !strings.Contains(got, "c.txt:1:needle") {
				t.Fatalf("regular file or symlink missing: %q, %v", got, err)
			}
		})
	}
}
