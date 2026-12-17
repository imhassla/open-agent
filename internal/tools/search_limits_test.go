package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestGlobWildcardAncestors(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, part := range []string{"app", "vendor", "node_modules", ".cache"} {
		dir := filepath.Join("src", part, "pkg")
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(dir, "a.go"), "")
	}
	for _, pattern := range []string{"src/*/pkg/**/*.go", "src/*/*/**/*.go"} {
		got, err := Glob(pattern)
		if err != nil || !slices.Equal(got, []string{"src/app/pkg/a.go"}) {
			t.Errorf("%s: %q %v", pattern, got, err)
		}
	}
	got, err := Glob("src/vendor/pkg/**/*.go")
	if err != nil || !slices.Equal(got, []string{"src/vendor/pkg/a.go"}) {
		t.Fatalf("explicit root: %q, %v", got, err)
	}
}

func TestGrepWarningBudget(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "a.txt", strings.Repeat("x", 1<<20)+"\n")
	for i := range 20 {
		if err := os.Link("a.txt", fmt.Sprintf("b%d%s", i, strings.Repeat("д", 80))); err != nil {
			t.Skip(err)
		}
	}
	mustWrite(t, "z.txt", strings.Repeat("needle"+strings.Repeat("b", 280)+"\n", 108))
	got, err := Grep(t.Context(), "needle", ".", 200)
	if err != nil || !strings.Contains(got, "z.txt:108:needle") || !strings.Contains(got, "skipped line") || !strings.Contains(got, "more warnings") || len(got) > grepTotalMax || !utf8.ValidString(got) {
		t.Fatalf("bytes=%d, %v, tail %q", len(got), err, got[max(0, len(got)-160):])
	}
}

func TestGrepCombinedCap(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "bad", strings.Repeat("x", 1<<20))
	mustWrite(t, "many", strings.Repeat("needle"+strings.Repeat("д", 140)+"\n", 150))
	got, err := Grep(t.Context(), "needle", ".", 200)
	if err != nil || len(got) > grepTotalMax || !strings.Contains(got, "output capped") || !strings.Contains(got, "warning") || !utf8.ValidString(got) {
		t.Fatalf("%v %d %q", err, len(got), got[max(0, len(got)-160):])
	}
}

func BenchmarkGrepBundles(b *testing.B) {
	dir := b.TempDir()
	data := []byte(strings.Repeat("x", 180<<10) + "\n")
	for i := range 40 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.js", i)), data, 0600); err != nil {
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
