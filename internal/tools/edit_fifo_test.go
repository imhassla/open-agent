//go:build unix

package tools

import (
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestEditingRejectsFIFO(t *testing.T) {
	const path = "pipe.go"
	patch := []PatchEdit{
		{Path: "a.txt", Search: "old", Replace: "new"},
		{Path: path, Search: "old", Replace: "new"},
	}
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"edit", func() error { _, err := EditFile(path, "old", "new", false); return err }},
		{"patch", func() error { _, err := ApplyPatch(patch); return err }},
		{"replaceGo", func() error { _, err := ReplaceGoFunc(path, "F", "func F() {}"); return err }},
		{"preview", func() error { _, _, _, err := WriteFilePreview(path, "new"); return err }},
		{"append", func() error { _, err := AppendFile(path, "new"); return err }},
		{"overwrite", func() error { _, err := WriteFile(path, "new"); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			mustWrite(t, "a.txt", "old")
			if err := unix.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			peer, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			// Release a stuck reader on regression. Move the FIFO first so
			// an append following the read cannot block again on write.
			timer := time.AfterFunc(time.Second, func() {
				os.Rename(path, "old.pipe")
				peer.Close()
			})
			err = tc.run()
			if !timer.Stop() {
				t.Error("operation stalled on FIFO")
			}
			if err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Errorf("expected non-regular file error, got %v", err)
			}
			if got, err := os.ReadFile("a.txt"); err != nil || string(got) != "old" {
				t.Errorf("unrelated file changed: %q, %v", got, err)
			}
		})
	}
}

func TestWriteFileRegularSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, err := WriteFile("target", "long original text"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod("target", 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", "alias"); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile("alias", "new"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("target"); err != nil || string(got) != "new" {
		t.Fatalf("target = %q, %v", got, err)
	}
	if info, err := os.Stat("target"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("target mode changed: %v, %v", info, err)
	}
}
