package tools

import (
	"os"
	"strings"
	"testing"
)

func TestApplyPatchBoundaryOverlap(t *testing.T) {
	for _, tc := range []struct{ replacement, search string }{
		{"value", "e\n"},
		{"value", "lue\n"},
		{"value\nextra", "value   \nextra\n"},
	} {
		t.Run(tc.search, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const original = "start\nvalue  \n"
			mustWrite(t, "rows", original)
			edits := []PatchEdit{
				{Path: "rows", Search: "start", Replace: tc.replacement},
				{Path: "rows", Search: tc.search, Replace: "one\n"},
				{Path: "rows", Search: "value\n", Replace: "two\n"},
			}
			if _, _, _, err := ApplyPatchPreview(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
				t.Errorf("expected preview conflict, got %v", err)
			}
			if _, err := ApplyPatch(edits); err == nil || !strings.Contains(err.Error(), "earlier edit") {
				t.Errorf("expected conflict, got %v", err)
			}
			if got, err := os.ReadFile("rows"); err != nil || string(got) != original {
				t.Fatalf("unexpected write %q, %v", got, err)
			}
		})
	}
}
