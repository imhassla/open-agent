package tools

import (
	"os"
	"strings"
	"testing"
)

func TestLooseMatchPreservesNumericFields(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "rows.tsv"
	const original = "1\told\nfoo\n"
	mustWrite(t, path, original)
	if _, _, err := EditFilePreview(path, "1\tfoo", "1\tbar", false); err == nil {
		t.Error("preview matched unrelated unnumbered row")
	}
	if _, err := ApplyPatch([]PatchEdit{{Path: path, Search: "1\tfoo", Replace: "1\tbar"}}); err == nil {
		t.Error("patch accepted stale TSV row")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Errorf("stale edit changed file: %q, %v", got, err)
	}

	if _, err := EditFile(path, "     2\tfoo", "2\tbar", false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "1\told\n2\tbar\n" {
		t.Errorf("lost numeric field: %q, %v", got, err)
	}
	// Large real line numbers remain usable when copied from read_file.
	head := strings.Repeat("x\n", 99999)
	mustWrite(t, path, head+"foo\n")
	if _, err := EditFile(path, "100000\tfoo", "100000\tbar", false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != head+"bar\n" {
		t.Error("failed to strip genuine line number")
	}
}

func TestLooseMatchWideNumericFields(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "wide.tsv", "123456\told\nfoo\n")
	if _, err := EditFile("wide.tsv", "123456\tfoo", "123456\tbar", false); err == nil {
		t.Error("stale six-digit field matched another row")
	}
	mustWrite(t, "wide.tsv", "foo\n")
	if _, err := EditFile("wide.tsv", "     1\tfoo", "123456\tbar", false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile("wide.tsv"); string(b) != "123456\tbar\n" {
		t.Errorf("lost field: %q", b)
	}
}
