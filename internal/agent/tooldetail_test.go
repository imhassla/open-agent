package agent

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapDetailCutsOnLineOrRuneBoundary(t *testing.T) {
	diff := strings.Repeat("+1 abc\n", 100)
	got := capDetail(diff, 50)
	if !strings.HasSuffix(got, "\n~") || strings.Contains(got[:len(got)-2], "~") {
		t.Fatalf("diff cap = %q", got)
	}
	for _, l := range strings.Split(strings.TrimSuffix(got, "\n~"), "\n") {
		if l != "+1 abc" {
			t.Fatalf("a line was cut mid-way: %q", l)
		}
	}
	if s := capDetail(strings.Repeat("ж", 100), 51); !utf8.ValidString(s) {
		t.Fatalf("cut mid-rune: %q", s)
	}
	if !isBinary("PDF\x00\x01") || isBinary("plain text") {
		t.Fatal("isBinary")
	}
}

func TestCommandExit(t *testing.T) {
	if n, ok := commandExit("exit error: exit status 3\n--- output ---\nx"); !ok || n != 3 {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := commandExit("exit error: signal: killed\n--- output ---\n"); ok {
		t.Fatal("a signal has no exit status")
	}
}
