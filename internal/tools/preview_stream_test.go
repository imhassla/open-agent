package tools

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPreviewExactCut(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tail := range []string{"", "third\n"} {
		mustWrite(t, "example", "first\nsecond\n"+tail)
		got, err := ReadFile("example", len("first\nsecond"))
		if err != nil || !strings.HasPrefix(got, "first\nsecond\n…[truncated:") || (tail == "" && strings.Contains(got, "start=")) || (tail != "" && !strings.Contains(got, "start=3]")) {
			t.Errorf("%q %v", got, err)
		}
	}
}

func TestPreviewAcrossBlocks(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, n := range []int{65535, 65536, 65537, 3 << 20} {
		content := "one\n" + strings.Repeat("x", n) + "func NotADeclaration()\n" + strings.Repeat("defaultValue = 0\n", 80) + "func Last() {}"
		mustWrite(t, "source", content)
		got, err := ReadFile("source", 4)
		if err != nil || !strings.Contains(got, "83: func Last()") || strings.Contains(got, "NotADeclaration") || strings.Contains(got, "defaultValue") || !strings.Contains(got, fmt.Sprintf("of %d chars", len(content))) || !utf8.ValidString(got) {
			t.Errorf("length %d: %v, tail %q", n, err, got[max(0, len(got)-100):])
		}
	}
}

func BenchmarkPreviewLongLine(b *testing.B) {
	b.Chdir(b.TempDir())
	if err := os.WriteFile("bundle", []byte("first\n"+strings.Repeat("x", 12<<20)+"\nfunc Last() {}"), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := ReadFile("bundle", 0); err != nil || !strings.Contains(got, "3: func Last()") {
			b.Fatal(err)
		}
	}
}

// outlineAfter lists the top-level declarations after line `after` (1-based)
// with their line numbers — the map a truncated read gives the model instead
// of the rest of the file.
func outlineAfter(s []byte, after int) string {
	outline, _, _, _ := scanOutline(bytes.NewReader(s), after)
	return outline
}
