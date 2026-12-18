package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRemoveScratchFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	run := func(args ...string) {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	write := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("scratch-committed.md")
	run("add", "scratch-committed.md")
	run("-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "-m", "init")
	for _, p := range []string{"scratch-note-json-report.md", "sub/tmp_debug.py", "wc.py.orig", "wc.py", "notes.md", "tmp_report.md"} {
		write(p)
	}
	changed := []string{"scratch-note-json-report.md", "sub/tmp_debug.py", "wc.py.orig", "wc.py", "notes.md", "tmp_report.md", "scratch-committed.md"}
	got := removeScratchFiles("write the summary to tmp_report.md", changed)
	// tmp_* is kept: it may be a real output the goal did not name.
	want := map[string]bool{"scratch-note-json-report.md": true, "wc.py.orig": true}
	if len(got) != len(want) {
		t.Fatalf("removed %v", got)
	}
	for _, p := range got {
		if !want[p] {
			t.Errorf("removed %s", p)
		}
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s still exists", p)
		}
	}
	for _, keep := range []string{"wc.py", "notes.md", "tmp_report.md", "scratch-committed.md", "sub/tmp_debug.py"} {
		if _, err := os.Stat(keep); err != nil {
			t.Errorf("%s was removed", keep)
		}
	}
}

func TestRemoveScratchFilesFromSubdirectory(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	t.Chdir(t.TempDir())
	if err := exec.Command("git", "init", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll("sub/sub", 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir("sub")
	if err := os.WriteFile(".gitignore", []byte("scratch-ignored.md\n"), 0644); err != nil {
		t.Fatal(err)
	}
	const path = "sub/scratch-note.md"
	if err := os.WriteFile(path, []byte("preexisting"), 0644); err != nil {
		t.Fatal(err)
	}
	before := dirtySet(".")
	if err := os.WriteFile("scratch-note.md", []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../scratch-outside.md", "scratch-ignored.md"} {
		if err := os.WriteFile(name, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	changed := append(changedSince(before, dirtySet(".")), "sub/scratch-ignored.md")
	removed := removeScratchFiles("inspect", changed)
	for _, name := range []string{"../scratch-outside.md", "scratch-ignored.md"} {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("lost %s: %v", name, err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "preexisting" {
		t.Errorf("preexisting file lost, %v", err)
	}
	if _, err := os.Stat("scratch-note.md"); !os.IsNotExist(err) || len(removed) != 1 || removed[0] != path {
		t.Errorf("expected new scratch file removed, got %v, %v", removed, err)
	}
}
