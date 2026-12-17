package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyPatchFileIdentity(t *testing.T) {
	for _, kind := range []string{"absolute", "symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			const original = "alpha beta\n"
			mustWrite(t, "a.txt", original)
			alias := "alias.txt"
			switch kind {
			case "absolute":
				alias = filepath.Join(dir, "a.txt")
			case "symlink":
				if err := os.Symlink("a.txt", alias); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
			case "hardlink":
				if err := os.Link("a.txt", alias); err != nil {
					t.Skipf("cannot create hard link: %v", err)
				}
			}
			edits := []PatchEdit{
				{Path: "a.txt", Search: "alpha", Replace: "A"},
				{Path: alias, Search: "beta", Replace: "B"},
			}
			order, before, after, err := ApplyPatchPreview(edits)
			if err != nil {
				t.Fatal(err)
			}
			if len(order) != 1 || order[0] != "a.txt" || before["a.txt"] != original || after["a.txt"] != "A B\n" {
				t.Errorf("inconsistent preview: order=%v before=%q after=%q", order, before, after)
			}
			result, err := ApplyPatch(edits)
			if err != nil || !strings.Contains(result, "same file") || !strings.Contains(result, "applied 2 edit(s) across 1 file(s)") {
				t.Errorf("patch result: %q, %v", result, err)
			}
			if got, err := os.ReadFile(alias); err != nil || string(got) != "A B\n" {
				t.Errorf("lost an edit: %q, %v", got, err)
			}
		})
	}
}

func TestApplyPatchFileIdentityConflict(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	mustWrite(t, "a.txt", "original")
	_, err := ApplyPatch([]PatchEdit{
		{Path: filepath.Join(dir, "a.txt"), Search: "original", Replace: "one"},
		{Path: "a.txt", Search: "original", Replace: "two"},
	})
	if err == nil || !strings.Contains(err.Error(), "earlier edit") || !strings.Contains(err.Error(), "same file") || !strings.Contains(err.Error(), filepath.Join(dir, "a.txt")) {
		t.Errorf("expected a conflict with the first edit, got %v", err)
	}
	if got, err := os.ReadFile("a.txt"); err != nil || string(got) != "original" {
		t.Fatalf("conflicting patch changed file: %q, %v", got, err)
	}
}
