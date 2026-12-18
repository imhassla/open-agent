package tools

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadFileResumeBoundary(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name, content, prefix string
		limit, start          int
	}{
		{"single line", "abcdef", "abc", 3, 1},
		{"partial rune", "ab界c\ntail", "ab", 4, 1},
		{"empty first line", "\nabcdef", "", 3, 2},
		{"complete first line", "abc\ntail", "abc", 3, 2},
		{"complete CRLF first line", "abc\r\ntail", "abc", 3, 2},
		{"complete CRLF second line", "a\r\nbc\r\ntail", "a\r\nbc", 5, 3},
		{"only final CRLF omitted", "abc\r\n", "abc", 3, 0},
		{"bare CR is data", "abc\rtail", "abc", 3, 1},
		{"extra byte before LF", "abcd\ntail", "abc", 3, 1},
		{"only final newline omitted", "abc\n", "abc", 3, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mustWrite(t, "file.txt", tc.content)
			got, err := ReadFile("file.txt", tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if !utf8.ValidString(got) || !strings.HasPrefix(got, tc.prefix+"\n…[truncated:") {
				t.Errorf("want valid prefix %q, got %q", tc.prefix, got)
			}
			if tc.start == 0 {
				if strings.Contains(got, "start=") {
					t.Errorf("should not suggest paging past EOF: %q", got)
				}
			} else if !strings.Contains(got, fmt.Sprintf("start=%d]", tc.start)) {
				t.Errorf("want resume at line %d, got %q", tc.start, got)
			}
		})
	}
}
