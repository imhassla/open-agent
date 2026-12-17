package tools

import (
	"os"
	"strings"
	"testing"
)

func TestApplyPatchOverlapBeforeLooseMatch(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "rows.txt"
	const original = "value\nvalue  \n"
	mustWrite(t, path, original)
	edits := []PatchEdit{
		{Path: path, Search: "value\n", Replace: "one\n"},
		{Path: path, Search: "value\n", Replace: "two\n"},
	}
	if _, _, _, err := ApplyPatchPreview(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
		t.Errorf("expected preview conflict, got %v", err)
	}
	if _, err := ApplyPatch(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
		t.Errorf("expected patch conflict, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("unexpected write: %q, %v", got, err)
	}

	// An unrelated edit must not disable ordinary whitespace recovery.
	edits[1].Search = "value   \n"
	if _, err := ApplyPatch(edits); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "one\ntwo\n" {
		t.Fatalf("ordinary recovery: %q, %v", got, err)
	}
}
