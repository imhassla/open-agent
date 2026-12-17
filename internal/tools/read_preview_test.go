package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFilePreviewPriority(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.py")
	data := "class X:\n" + strings.Repeat("    def method():\n", 100) + strings.Repeat("class Y:\n", 59) + "def last():"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(path, 9)
	if err != nil || strings.Contains(got, "method") || strings.Count(got, "class Y") != 59 || !strings.Contains(got, "161: def last():\n  … 100 more") {
		t.Fatalf("%v: %s", err, got)
	}
}

func BenchmarkReadFilePreview(b *testing.B) {
	path := filepath.Join(b.TempDir(), "large.go")
	data := "package example\n" + strings.Repeat("// ordinary line\n", 100000) + "func Last() {}"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		got, err := ReadFile(path, 0)
		if err != nil || !strings.Contains(got, "100002: func Last()") {
			b.Fatal(err)
		}
	}
}
