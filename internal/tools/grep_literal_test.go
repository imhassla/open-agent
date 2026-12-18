package tools

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestGrepExplicitCR(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "rows", "one\r\ntwo\n\r\n"+strings.Repeat("x", 70000)+"end\r\nlast")
	for _, tc := range []struct {
		pattern string
		lines   []int
	}{
		{`\r$`, []int{1, 3, 4}},
		{`[\r\n]$`, []int{1, 3, 4}},
		{`[\t\x0d]$`, []int{1, 3, 4}},
		{`(?:\r|o)$`, []int{1, 2, 3, 4}},
		{`\s$`, nil},
		{`[^\r]$`, []int{1, 2, 4, 5}},
		{`[\\r]$`, nil},
		{`one\x0d`, []int{1}},
		{"\r", []int{1, 3, 4}},
		{"^one$", []int{1}},
		{"^on$", nil},
		{"^one$|end\\r$", []int{1, 4}},
		{"^$", []int{3}},
		{"^.$", nil},
		{`\\r`, nil},
	} {
		got, err := Grep(t.Context(), tc.pattern, "rows", 10)
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 5; i++ {
			if strings.Contains(got, fmt.Sprintf("rows:%d:", i)) != slices.Contains(tc.lines, i) {
				t.Errorf("%q line %d: %.70q", tc.pattern, i, got)
			}
		}
	}
}

func TestGrepLiteralSemantics(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "rows", "A+B\nAAAB\nbad\xff\n雪\n")
	for pattern, want := range map[string]string{"A\\+B": "rows:1:", "A+B": "rows:2:", "�": "rows:3:", "雪": "rows:4:", "(?i)a+b": "rows:2:"} {
		if got, err := Grep(t.Context(), pattern, "rows", 10); err != nil || !strings.HasPrefix(got, want) {
			t.Errorf("%q: %q %v", pattern, got, err)
		}
	}
}

func BenchmarkGrepLiteral(b *testing.B) {
	b.Chdir(b.TempDir())
	if err := os.WriteFile("source", []byte(strings.Repeat("    return value + 1\n", 100000)+"finalMarker\n"), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := Grep(b.Context(), "finalMarker", "source", 100); err != nil || got != "source:100001:finalMarker" {
			b.Fatal(got, err)
		}
	}
}
