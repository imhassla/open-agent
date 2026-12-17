package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestSessionIndependentSaves(t *testing.T) {
	t.Chdir(t.TempDir())
	path := sessionStatePath()
	// Simulate a different writer that already owns the legacy staging path.
	stale := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("other writer"), 0600); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	for i := 1; i <= 12; i++ {
		writers.Go(func() {
			s := &session{tokens: i, history: []llm.Message{{Role: "user", Content: strings.Repeat("x", i*8192)}}}
			if err := saveSession(s); err != nil {
				t.Errorf("save %d: %v", i, err)
			}
		})
	}
	writers.Wait()
	st, ok := loadSession()
	if !ok || len(st.History) != 1 || st.Tokens < 1 || st.Tokens > 12 || len(st.History[0].Content) != st.Tokens*8192 {
		t.Error("missing or mixed session")
	}
	if got, err := os.ReadFile(stale); err != nil || string(got) != "other writer" {
		t.Error("overwrote another writer's staging file")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0077 != 0 {
		t.Error("expected private session file")
	}
}

func TestSessionFailedRenameCleansUp(t *testing.T) {
	t.Chdir(t.TempDir())
	path := sessionStatePath()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(&session{tokens: 1}); err == nil {
		t.Fatal("rename onto directory succeeded")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != ".gitignore" && entry.Name() != filepath.Base(path) {
			t.Errorf("temporary file left behind: %s", entry.Name())
		}
	}
}
