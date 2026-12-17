package tools

import (
	"os"
	"strings"
	"testing"
)

func TestLooseMatchNumberedBlankLine(t *testing.T) {
	for _, ending := range []string{"\n", "\r\n"} {
		t.Run(ending, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const p = "rows.txt"
			const old = "     1\tfoo\n     2\t"
			const replacement = "     1\tbaz"
			edits := []PatchEdit{{Path: p, Search: old, Replace: replacement}}
			original := "foo" + ending + "bar" + ending
			mustWrite(t, p, original)
			if _, _, err := EditFilePreview(p, old, replacement, false); err == nil {
				t.Error("preview ignored stale numbered blank line")
			}
			if _, err := ApplyPatch(edits); err == nil {
				t.Error("patch ignored stale numbered blank line")
			}
			if got, err := os.ReadFile(p); err != nil || string(got) != original {
				t.Errorf("unexpected write %q, %v", got, err)
			}
			mustWrite(t, p, "foo"+ending+ending+"bar"+ending)
			if _, err := ApplyPatch(edits); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(p); err != nil || string(got) != "baz"+ending+"bar"+ending {
				t.Errorf("real blank line %q, %v", got, err)
			}
		})
	}
}

func TestLooseMatchNumberedBlankReplacement(t *testing.T) {
	const old = "     1\tfoo\n     2\tbar\n"
	const replacement = "     1\tbaz\n     2\t"
	p := writeTemp(t, "foo\nbar  ")
	if _, err := EditFile(p, old, replacement, false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != "baz\n" {
		t.Errorf("lost separator %q, %v", got, err)
	}
}

func TestLooseMatchNumberedBlankHint(t *testing.T) {
	p := writeTemp(t, "foo\nbar\n")
	_, _, err := EditFilePreview(p, "     1\tfoo\n     2\t", "     1\tbaz", false)
	if err == nil || !strings.Contains(err.Error(), "expected a blank line at line 2") {
		t.Fatalf("missing numbered blank line hint: %v", err)
	}
}
