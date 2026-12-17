package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNestedGitFile(t *testing.T) {
	root := t.TempDir()
	writeMarker := func(dir string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: ../metadata\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeMarker(root)
	if nestedGitBelow(root) {
		t.Fatal("the root worktree's own gitfile disabled checkpoints")
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0755); err != nil {
		t.Fatal(err)
	}
	writeMarker(sub)
	if !nestedGitBelow(root) {
		t.Fatal("nested submodule or worktree gitfile missed")
	}
}

func TestNestedGitSkipsRootMetadata(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git", "cache", ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	if nestedGitBelow(root) {
		t.Fatal("mistook root repository metadata for worktree files")
	}
}
