package tools

import (
	"strings"
	"testing"
)

func TestApplyPatchOnlyReportsChangedFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "skipped.go", "package skip\nfunc incomplete(")
	mustWrite(t, "reverted.go", "package old\nfunc incomplete(")
	mustWrite(t, "edited.txt", "before")
	edits := []PatchEdit{
		{Path: "skipped.go", Search: "skip", Replace: "skip"},
		{Path: "reverted.go", Search: "old", Replace: "next"},
		{Path: "reverted.go", Search: "next", Replace: "old"},
		{Path: "edited.txt", Search: "before", Replace: "after"},
	}
	order, _, _, err := ApplyPatchPreview(edits)
	if err != nil || len(order) != 1 || order[0] != "edited.txt" {
		t.Errorf("preview paths %v, %v", order, err)
	}
	result, err := ApplyPatch(edits)
	if err != nil || !strings.Contains(result, "across 1 file(s): edited.txt") || strings.Contains(result, ".go") || !strings.Contains(result, "skipped edit(s) 1") {
		t.Errorf("unexpected result %q, %v", result, err)
	}
	result, err = ApplyPatch(edits[1:3])
	if err != nil || !strings.Contains(result, "nothing was written") || strings.Contains(result, "[verify:") {
		t.Errorf("net-zero result %q, %v", result, err)
	}
}
