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
	for _, want := range []string{"not found in", "read_file the exact range again", "line 2", "\tif x {\n\t\treturn\n\t}"} {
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

// Review regressions (fcff363): each case below was a wrong edit or a false
// success.
func TestLooseMatchReviewRegressions(t *testing.T) {
	cases := []struct {
		name, file, old, new, want string
		wantErr                    string
	}{
		{name: "gutter search must match whole lines, not a substring",
			file: "func f() {\n\tmax := 1\n}\n", old: "     2\tx := 1", new: "     2\tx := 2", wantErr: "not found in"},
		{name: "stale TSV row is not stripped onto another row",
			file: "1\tbar\n3\tfoo\n", old: "1\tfoo", new: "1\tbaz", wantErr: "not found in"},
		{name: "mixed guttered replacement is stripped per line",
			file: "a\nb\nc\n", old: "     1\ta\n     2\tb", new: "     1\ta\nNEW\n     2\tb", want: "a\nNEW\nb\nc\n"},
		{name: "loose no-op is an error, not a success",
			file: "foo\nbar\n", old: "foo   ", new: "foo", wantErr: "nothing would change"},
		{name: "loose line deletion removes the line ending",
			file: "a\nfoo  \nc\n", old: "foo\n", new: "", want: "a\nc\n"},
		{name: "single CRLF line keeps CRLF for a multi-line replacement",
			file: "a\r\nfoo  \r\nc\r\n", old: "foo\n", new: "x\ny\n", want: "a\r\nx\r\ny\r\nc\r\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeTemp(t, c.file)
			_, err := EditFile(p, c.old, c.new, false)
			got, _ := os.ReadFile(p)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("want error %q, got %v (file %q)", c.wantErr, err, got)
				}
				if string(got) != c.file {
					t.Fatalf("a failed edit must not touch the file: %q", got)
				}
				return
			}
			if err != nil || string(got) != c.want {
				t.Fatalf("got %q err=%v, want %q", got, err, c.want)
			}
		})
	}
}
