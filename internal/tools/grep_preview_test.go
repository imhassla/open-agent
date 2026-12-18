package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestGrepPreviewLateMatch(t *testing.T) {
	dir := t.TempDir()
	line := strings.Repeat("界", 20000) + "ключ=значение" + strings.Repeat("д", 20000)
	mustWrite(t, filepath.Join(dir, "a.txt"), line+"\n")
	mustWrite(t, filepath.Join(dir, "b.txt"), "ключ=два\n")
	got, err := Grep(t.Context(), "ключ=.", dir, 10)
	if err != nil || !strings.Contains(got, "ключ=значение") || !strings.Contains(got, "b.txt:1:ключ=два") || !utf8.ValidString(got) || len(got) > 1000 {
		t.Fatalf("%v: %q", err, got)
	}
}

func TestGrepPreviewKeepsFittingMatchAfterUTF8(t *testing.T) {
	t.Chdir(t.TempDir())
	// Only one byte of preceding context fits, less than a single rune.
	match := strings.Repeat("a", grepLineMax-2) + "!"
	mustWrite(t, "line", strings.Repeat("界", 200)+match+"tail\n")
	for _, pattern := range []string{match, "a+!"} {
		got, err := Grep(t.Context(), pattern, "line", 1)
		if err != nil || !strings.Contains(got, match) || !utf8.ValidString(got) {
			t.Errorf("missing end of match or invalid UTF-8: %q, %v", got, err)
		}
	}
}

func TestGrepRootErrors(t *testing.T) {
	dir := t.TempDir()
	if got, err := Grep(t.Context(), "foo", filepath.Join(dir, "missing"), 1); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing root: %q %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Grep(ctx, "foo", dir, 1); !errors.Is(err, context.Canceled) {
		t.Errorf("empty directory: %v", err)
	}
}

func BenchmarkGrepTree(b *testing.B) {
	dir := b.TempDir()
	data := []byte(strings.Repeat("package example\n", 64))
	for i := range 300 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%04d.go", i)), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := Grep(b.Context(), "absent", dir, 100); err != nil || got != "(no matches)" {
			b.Fatal(got, err)
		}
	}
}
