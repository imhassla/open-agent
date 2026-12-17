package tools

import (
	"os"
	"strings"
	"testing"
)

func TestEditFileOverlappingMatches(t *testing.T) {
	t.Chdir(t.TempDir())
	const original = "x\nx\nx\n"
	mustWrite(t, "a.txt", original)
	if _, _, err := EditFilePreview("a.txt", "x\nx\n", "y\n", false); err == nil {
		t.Error("preview accepted a match starting at either line 1 or line 2")
	}
	if _, err := EditFile("a.txt", "x\nx\n", "y\n", false); err == nil {
		t.Error("edit accepted ambiguous search")
	}
	if got, err := os.ReadFile("a.txt"); err != nil || string(got) != original {
		t.Fatalf("ambiguous edit changed the file: %q, %v", got, err)
	}
	// Explicit replace_all retains the non-overlapping behavior of ReplaceAll.
	out, err := EditFile("a.txt", "x\nx\n", "y\n", true)
	if err != nil || !strings.Contains(out, "1 replacement(s)") {
		t.Fatalf("replace_all: %q, %v", out, err)
	}
	if got, err := os.ReadFile("a.txt"); err != nil || string(got) != "y\nx\n" {
		t.Fatalf("replace_all result: %q, %v", got, err)
	}
}

func TestApplyPatchOverlappingMatches(t *testing.T) {
	t.Chdir(t.TempDir())
	const original = "start abax"
	mustWrite(t, "a.txt", original)
	edits := []PatchEdit{
		{Path: "a.txt", Search: "x", Replace: "ba"},
		{Path: "a.txt", Search: "aba", Replace: "z"}, // ababa has two matches
	}
	if _, _, _, err := ApplyPatchPreview(edits); err == nil {
		t.Error("preview accepted ambiguity introduced by the first block")
	}
	if _, err := ApplyPatch(edits); err == nil || !strings.Contains(err.Error(), "edit 2") {
		t.Errorf("want ambiguity in edit 2, got %v", err)
	}
	if got, err := os.ReadFile("a.txt"); err != nil || string(got) != original {
		t.Fatalf("failed patch changed the file: %q, %v", got, err)
	}
}
