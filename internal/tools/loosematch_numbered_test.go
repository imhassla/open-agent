package tools

import (
	"os"
	"strings"
	"testing"
)

func TestLooseMatchNumberedCRLF(t *testing.T) {
	p := writeTemp(t, "foo\r\nbar\r\nbaz\r\n")
	read, err := ReadFileLines(p, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	_, old, _ := strings.Cut(read, "\n")
	repl := strings.Replace(old, "bar", "updated", 1)
	if _, err := EditFile(p, old, repl, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != "foo\r\nupdated\r\nbaz\r\n" {
		t.Fatalf("round trip yielded %q, %v", got, err)
	}
}

func TestLooseMatchNumberedMismatch(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"foo\nbar\n", "expected a blank line at line 2, found \"bar\""},
		{"foo\r\nbar\r\n", "expected a blank line at line 2, found \"bar\""},
		{"foo\n", "expected a blank line at line 2, found EOF"},
		{"other\n\n", "line 1, found \"other\""},
	} {
		p := writeTemp(t, tc.file)
		_, _, err := EditFilePreview(p, "     1\tfoo\n     2\t", "     1\tbaz", false)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("for %q want %q, got %v", tc.file, tc.want, err)
		}
	}
}

func TestEditFileReportsCRLF(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"foo\r\nbar\r\nbaz\r\n", "wrote 3 CRLF line endings"},
		{"foo\r\nbar\nbaz\r\n", "mixed line endings"},
		{"foo\r\r\nbar\r\n", "mixed line endings"},
		{"foo\nbar\n", ""},
	} {
		p := writeTemp(t, tc.body)
		got, err := EditFile(p, "bar", "updated", false)
		if err != nil || !strings.Contains(got, tc.want) || (tc.want == "" && strings.Contains(got, "line endings")) {
			t.Errorf("file %q: %q %v", tc.body, got, err)
		}
	}
}
