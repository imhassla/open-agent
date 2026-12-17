package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncateUTF8Trace(t *testing.T) {
	for _, r := range []string{"Я", "界", "🧪"} {
		for cut := 1; cut < len(r); cut++ {
			head := strings.Repeat("a", 500-cut)
			s := head + r + "tail"
			if got := truncate(s, 500); got != head+"…" || !utf8.ValidString(got) {
				t.Errorf("cut %d into %q: %q", cut, r, got[len(head):])
			}
			if got := truncate(s, len(head+r)); got != head+r+"…" {
				t.Errorf("lost complete rune %q", r)
			}
		}
	}
}
