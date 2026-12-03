package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	p := filepath.Join("f.go")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEditFileToleratesReadFileGutter(t *testing.T) {
	p := writeTemp(t, "package x\n\nfunc A() int {\n\treturn 1\n}\n")
	res, err := EditFile(p, "     3\tfunc A() int {\n     4\t\treturn 1", "     3\tfunc A() int {\n     4\t\treturn 2", false)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "package x\n\nfunc A() int {\n\treturn 2\n}\n" {
		t.Fatalf("got %q", got)
	}
	if !strings.Contains(res, "line-number") {
		t.Fatalf("result should say what was tolerated: %s", res)
	}
}

func TestEditFileToleratesTrailingWhitespace(t *testing.T) {
	p := writeTemp(t, "a\nb\nc\n")
	if _, err := EditFile(p, "a  \nb \n", "A\nB\n", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "A\nB\nc\n" {
		t.Fatalf("got %q", got)
	}
}

func TestEditFileKeepsCRLF(t *testing.T) {
	p := writeTemp(t, "a\r\nb\r\nc\r\n")
	if _, err := EditFile(p, "a\nb", "x\ny", false); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "x\r\ny\r\nc\r\n" {
		t.Fatalf("got %q", got)
	}
}

func TestEditFileIndentMismatchQuotesExactLines(t *testing.T) {
	p := writeTemp(t, "func A() {\n\tif x {\n\t\treturn\n\t}\n}\n")
	_, err := EditFile(p, "    if x {\n        return\n    }", "    if y {\n        return\n    }", false)
	if err == nil {
		t.Fatal("an indentation-only match must not be applied")
	}
	msg := err.Error()
	for _, want := range []string{"not found in", "read_file it again", "line 2", "\tif x {\n\t\treturn\n\t}"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("error lacks %q:\n%s", want, msg)
		}
	}
	got, _ := os.ReadFile(p)
	if !strings.Contains(string(got), "if x") {
		t.Fatal("file must be unchanged")
	}
}

func TestEditFileAmbiguousLooseMatchNotApplied(t *testing.T) {
	p := writeTemp(t, "x := 1 \ny\nx := 1\t\n")
	_, err := EditFile(p, "x := 1  \n", "x := 2\n", false)
	if err == nil || !strings.Contains(err.Error(), "matches 2 places") {
		t.Fatalf("want ambiguity error, got %v", err)
	}
}

func TestEditFileMissPointsAtClosestLine(t *testing.T) {
	p := writeTemp(t, "package x\n\nfunc Compute(a, b int) int { return a + b }\n")
	_, err := EditFile(p, "func Compute(a int, b int) int { return a + b }", "z", false)
	if err == nil || !strings.Contains(err.Error(), "closest line is 3") {
		t.Fatalf("want closest-line hint, got %v", err)
	}
}

func TestApplyPatchToleratesTrailingWhitespace(t *testing.T) {
	p := writeTemp(t, "a\nb\nc\n")
	if _, err := ApplyPatch([]PatchEdit{{Path: p, Search: "b   ", Replace: "B"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != "a\nB\nc\n" {
		t.Fatalf("got %q", got)
	}
}
