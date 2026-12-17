package tools

import (
	"os"
	"strings"
	"testing"
)

func TestApplyPatchIntermediateOverlap(t *testing.T) {
	t.Chdir(t.TempDir())
	const path = "rows.txt"
	const original = "start\nvalue  \n"
	mustWrite(t, path, original)
	edits := []PatchEdit{
		{Path: path, Search: "start\n", Replace: "value\n"},
		{Path: path, Search: "value\n", Replace: "one\n"},
		{Path: path, Search: "value\n", Replace: "two\n"},
	}
	if _, _, _, err := ApplyPatchPreview(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
		t.Errorf("expected preview conflict, got %v", err)
	}
	if _, err := ApplyPatch(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
		t.Errorf("expected conflict, got %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != original {
		t.Fatalf("unexpected write %q, %v", got, err)
	}
	// A later block can still match the same text after it is explicitly restored.
	edits = append(edits[:2], PatchEdit{Path: path, Search: "one\n", Replace: "value\n"}, edits[2])
	if _, err := ApplyPatch(edits); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "two\nvalue  \n" {
		t.Fatalf("restored match: %q, %v", got, err)
	}
}

func TestApplyPatchIntermediateSubmatch(t *testing.T) {
	t.Chdir(t.TempDir())
	const original = "start\nvalue  \n"
	mustWrite(t, "rows", original)
	edits := []PatchEdit{
		{Path: "rows", Search: "start\n", Replace: "value\nextra\n"},
		{Path: "rows", Search: "value\nextra\n", Replace: "one\n"},
		{Path: "rows", Search: "value\n", Replace: "two\n"},
	}
	if _, err := ApplyPatch(edits); err == nil {
		t.Error("retargeted part of an earlier edit")
	}
	if got, err := os.ReadFile("rows"); err != nil || string(got) != original {
		t.Fatalf("unexpected write %q, %v", got, err)
	}
}
