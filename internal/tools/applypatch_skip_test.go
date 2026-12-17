package tools

import (
	"os"
	"strings"
	"testing"
)

func TestApplyPatch_SkippedFilePreserved(t *testing.T) {
	t.Chdir(t.TempDir())
	const original = "keep\nother lines\n"
	mustWrite(t, "a.txt", original)
	mustWrite(t, "b.txt", "old\n")
	edits := []PatchEdit{
		{Path: "a.txt", Search: "keep", Replace: "keep"},
		{Path: "b.txt", Search: "old", Replace: "new"},
	}
	_, before, after, err := ApplyPatchPreview(edits)
	if err != nil {
		t.Fatal(err)
	}
	if before["a.txt"] != original || after["a.txt"] != original {
		t.Errorf("preview changed skipped file: %q -> %q", before["a.txt"], after["a.txt"])
	}
	if _, err := ApplyPatch(edits); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"a.txt": original, "b.txt": "new\n"} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
}

func TestApplyPatch_SkippedBlockDoesNotDuplicatePath(t *testing.T) {
	t.Chdir(t.TempDir())
	mustWrite(t, "a.txt", "keep old\n")
	edits := []PatchEdit{
		{Path: "a.txt", Search: "keep", Replace: "keep"},
		{Path: "./a.txt", Search: "old", Replace: "new"},
		{Path: "a.txt", Search: "new", Replace: "new"},
	}
	order, _, after, err := ApplyPatchPreview(edits)
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || order[0] != "a.txt" || after["a.txt"] != "keep new\n" {
		t.Errorf("unexpected preview: order=%v after=%q", order, after)
	}
	result, err := ApplyPatch(edits)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result, "applied 1 edit(s) across 1 file(s)") || !strings.Contains(result, "skipped edit(s) 1, 3") {
		t.Errorf("unexpected summary: %s", result)
	}
}
