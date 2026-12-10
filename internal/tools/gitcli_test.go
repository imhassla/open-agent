package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParsePorcelainZ(t *testing.T) {
	out := " M a.go\x00?? new/x.txt\x00D  gone.go\x00R  b.go\x00old.go\x00 T link\x00"
	st := parsePorcelainZ(out)
	want := map[string]fileStatus{
		"a.go":      {' ', 'M'},
		"new/x.txt": {'?', '?'},
		"gone.go":   {'D', ' '},
		"b.go":      {'R', ' '},
		"old.go":    {'D', ' '},
		"link":      {' ', 'M'},
	}
	if len(st) != len(want) {
		t.Fatalf("got %v", st)
	}
	for p, w := range want {
		if st[p] != w {
			t.Errorf("%s: got %q%q want %q%q", p, st[p].Staging, st[p].Worktree, w.Staging, w.Worktree)
		}
	}
	if (gitStatus{}).IsClean() != true || st.IsClean() {
		t.Error("IsClean wrong")
	}
}

// materializeHEAD reproduces committed bytes, the exec bit and symlinks, and
// ignores uncommitted worktree edits.
func TestMaterializeHEADFidelity(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "sub", "run.sh"), "#!/bin/sh\necho hi\n")
	if err := os.Chmod(filepath.Join(dir, "sub", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "plain.txt"), "committed\n")
	if err := os.Symlink("sub/run.sh", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, dir, "init", time.Unix(1000, 0))
	writeFile(t, filepath.Join(dir, "plain.txt"), "live edit\n")

	dest := t.TempDir()
	if err := materializeHEAD(context.Background(), dir, dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "plain.txt")); string(b) != "committed\n" {
		t.Errorf("plain.txt = %q", b)
	}
	fi, err := os.Stat(filepath.Join(dest, "sub", "run.sh"))
	if err != nil || fi.Mode().Perm()&0o100 == 0 {
		t.Errorf("run.sh lost its exec bit: %v %v", fi, err)
	}
	if target, err := os.Readlink(filepath.Join(dest, "link")); err != nil || target != "sub/run.sh" {
		t.Errorf("link = %q, %v", target, err)
	}
}

func TestGitLogBlameFormat(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "f.txt"), "one\ntwo\nthree\n")
	commitFiles(t, dir, "first line\n\nbody", time.Date(2024, 3, 5, 12, 0, 0, 0, time.UTC))

	logOut, err := GitLog(dir, 5)
	if err != nil {
		t.Fatal(err)
	}
	f := strings.SplitN(logOut, " ", 2)
	if len(f[0]) != 8 || f[1] != "2024-03-05  first line" {
		t.Errorf("log = %q", logOut)
	}

	blame, err := GitBlame(dir, "f.txt", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(blame, "\n")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " 2: two") || !strings.HasSuffix(lines[1], " 3: three") {
		t.Fatalf("blame = %q", blame)
	}
	if !strings.HasPrefix(lines[0], f[0]+" t@t ") {
		t.Errorf("blame line = %q", lines[0])
	}

	// A subdirectory resolves to the repo root.
	writeFile(t, filepath.Join(dir, "d", "x.txt"), "x\n")
	if st, _ := GitStatus(filepath.Join(dir, "d")); st != "?? d/x.txt" {
		t.Errorf("status from subdir = %q", st)
	}
}
