package tools

import (
	"os"
	"strings"
	"testing"
)

func TestOutlineKeywordBoundaries(t *testing.T) {
	data := "intro\n" + strings.Repeat("class名 = 0\nfunction$helper()\n", 40) + "async function fetchAll() {}\nasync\tdef read():\n    def\tmethod(self):\n    pub(crate) fn\tlookup() {}\n### End\n"
	got := outlineAfter([]byte(data), 1)
	for _, want := range []string{"82: async function fetchAll()", "83: async\tdef read()", "84:     def\tmethod", "85:     pub(crate) fn\tlookup", "86: ### End"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "class名") || strings.Contains(got, "function$helper") {
		t.Error("identifiers mistaken for declarations")
	}
}

func BenchmarkPreviewStatements(b *testing.B) {
	b.Chdir(b.TempDir())
	data := "package demo\n" + strings.Repeat("    value = compute()\n    return value\n\n", 30000) + "func Last() {}"
	if err := os.WriteFile("source", []byte(data), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if got, err := ReadFile("source", 0); err != nil || !strings.Contains(got, "90002: func Last()") {
			b.Fatal(err)
		}
	}
}
