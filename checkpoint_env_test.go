package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A Git hook can export the user's index and object directory. Checkpoint
// commands must keep the user's staged version and store their own objects.
func TestCheckpointIsolatesGitEnvironment(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	t.Chdir(work)
	index := filepath.Join(work, ".git", "index")
	t.Setenv("GIT_INDEX_FILE", index)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile("file.txt", []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("staged")
	git("add", "file.txt")
	staged, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	write("unstaged work")
	cp := newCheckpointStore()
	if !cp.enabled {
		t.Fatal(cp.why)
	}
	var sha string
	t.Run("snapshot", func(t *testing.T) {
		t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(work, ".git", "objects"))
		var err error
		sha, err = cp.snapshot("baseline")
		if err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(index); err != nil || !bytes.Equal(got, staged) {
			t.Errorf("snapshot changed user's staging area: %v", err)
		}
	})
	if sha == "" {
		t.Fatal("missing checkpoint")
	}
	// The snapshot must be readable without the hook's object directory.
	if got, err := cp.git("show", sha+":file.txt"); err != nil || got != "unstaged work" {
		t.Fatalf("shadow repo did not retain its own snapshot: %v: %s", err, got)
	}
	write("later edit")
	if err := cp.restore(sha); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile("file.txt"); err != nil || string(got) != "unstaged work" {
		t.Fatalf("restore: %v: %s", err, got)
	}
	if got, err := os.ReadFile(index); err != nil || !bytes.Equal(got, staged) {
		t.Fatalf("rewind changed user's staging area: %v", err)
	}
}
