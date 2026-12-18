package tools

import (
	"fmt"
	"strings"
	"testing"
)

func TestReadFileLinesBlockBoundaries(t *testing.T) {
	t.Chdir(t.TempDir())
	const block = 64 << 10
	for _, n := range []int{block - 2, block - 1, block, block*3 + 1} {
		for _, ending := range []string{"", "\n"} {
			content := strings.Repeat("x", n) + "\n\nabc\r\n界" + ending
			mustWrite(t, "sample", content)
			got, err := ReadFileLines("sample", 2, 4)
			want := "# sample (lines 2-4 of 4)\n     2\t\n     3\tabc\r\n     4\t界"
			if err != nil || got != want {
				t.Fatalf("size=%d ending=%q got %q err=%v", n, ending, got, err)
			}
			got, err = ReadFileLines("sample", 1, 0)
			if err != nil || !strings.Contains(got, strings.Repeat("x", n)+"\n…[range truncated at line 1") {
				t.Fatalf("lost long line at %d", n)
			}
		}
	}
}

func TestReadFileLinesManyBlocks(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "lines", strings.Repeat("text\n", 100000))
	for _, i := range []int{1, 13108, 50001, 99999, 100000} {
		got, err := ReadFileLines("lines", i, i)
		want := fmt.Sprintf("# lines (lines %d-%d of 100000)\n%6d\ttext", i, i, i)
		if err != nil || got != want {
			t.Fatalf("line %d: %q %v", i, got, err)
		}
	}
}

func TestReadFileLinesDefersOversizedNextLine(t *testing.T) {
	t.Chdir(t.TempDir())
	huge := strings.Repeat("界", 100000)
	for _, tail := range []string{"", "\r\ntail"} {
		mustWrite(t, "sample", "first\n"+huge+tail)
		total := 2 + strings.Count(tail, "\n")
		got, err := ReadFileLines("sample", 1, 0)
		want := fmt.Sprintf("# sample (lines 1-1 of %d)\n     1\tfirst\n…[range truncated at line 1 of requested 1-%d. Continue with start=2]", total, total)
		if err != nil || got != want {
			t.Errorf("got %d bytes, want just the first line and a continuation notice, err=%v", len(got), err)
		}
		next, err := ReadFileLines("sample", 2, 0)
		if err != nil || !strings.HasPrefix(next, fmt.Sprintf("# sample (lines 2-2 of %d)\n     2\t", total)+huge) {
			t.Errorf("missing complete oversized line or incorrect page header, err=%v", err)
		}
	}
}
