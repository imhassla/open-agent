package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func BenchmarkReadFileLinesWindow(b *testing.B) {
	p := filepath.Join(b.TempDir(), "sample.txt")
	if err := os.WriteFile(p, []byte(strings.Repeat("a line of text\n", 100000)+"last"), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		s, err := ReadFileLines(p, 99992, 100001)
		if err != nil || !strings.HasSuffix(s, "100001\tlast") {
			b.Fatalf("bad range %q, %v", s, err)
		}
	}
}
