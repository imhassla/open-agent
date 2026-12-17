package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadFileLinesReversed(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "rows", "one\ntwo\nthree\n")
	got, err := ReadFileLines("rows", 3, 1)
	if err == nil || !strings.Contains(err.Error(), "start") || !strings.Contains(err.Error(), "end") || got != "" {
		t.Fatalf("reversed range returned %q, %v", got, err)
	}
}

func TestReadFileLinesWideNumbers(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "rows", strings.Repeat("\n", 999998)+"a\r\nб\n\n")
	got, err := ReadFileLines("rows", 999999, 0)
	want := "# rows (lines 999999-1000001 of 1000001)\n999999\ta\r\n1000000\tб\n1000001\t"
	if err != nil || got != want {
		t.Fatalf("got %q, %v", got, err)
	}
}

func BenchmarkRangeRender(b *testing.B) {
	for _, n := range []int{200, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "rows")
			if err := os.WriteFile(path, []byte(strings.Repeat("const x = 1\n", 4000)), 0600); err != nil {
				b.Fatal(err)
			}
			suffix := fmt.Sprintf("%6d\tconst x = 1", n+500)
			b.ReportAllocs()
			for b.Loop() {
				got, err := ReadFileLines(path, 501, 500+n)
				if err != nil || !strings.HasSuffix(got, suffix) {
					b.Fatal(err)
				}
			}
		})
	}
}
