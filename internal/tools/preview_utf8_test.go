package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadFileOutlineUTF8(t *testing.T) {
	p := filepath.Join(t.TempDir(), "unicode.go")
	for _, prefix := range []string{"func ", "    def "} {
		head := prefix + strings.Repeat("x", 119-len(prefix))
		data := "header\n" + head + "界More()\nfunc Следующая() {}"
		if err := os.WriteFile(p, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadFile(p, 7)
		if err != nil || !utf8.ValidString(got) || !strings.Contains(got, "2: "+head+"…\n  3: func Следующая()") {
			t.Fatalf("%v: %q", err, got)
		}
	}
}

func BenchmarkPreviewMixed(b *testing.B) {
	p := filepath.Join(b.TempDir(), "mixed.py")
	data := "class Demo:\n" + strings.Repeat("    def test(self):\n        return 0\n\n", 30000) + "def last():"
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		got, err := ReadFile(p, 0)
		if err != nil || !strings.Contains(got, "90002: def last():") {
			b.Fatal(err)
		}
	}
}

func TestOutlineIndentBoundary(t *testing.T) {
	p := filepath.Join(t.TempDir(), "indent.py")
	data := "header\n\t       def yes():\n         def no():\n### Title\n    pub(crate) fn nested()"
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadFile(p, 7)
	if err != nil || strings.Contains(got, "no()") || !strings.Contains(got, "yes()") || !strings.Contains(got, "4: ### Title") || !strings.Contains(got, "5:     pub(crate) fn nested()") {
		t.Fatalf("%v: %s", err, got)
	}
}
