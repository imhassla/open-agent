package tools

import (
	"os"
	"testing"
)

func TestLooseMatchRequiresRealBlankLine(t *testing.T) {
	for _, tc := range []struct{ name, ending string }{{"LF", "\n"}, {"CRLF", "\r\n"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const p = "a.txt"
			original := "keep  " + tc.ending
			mustWrite(t, p, original)
			const old = "keep\n\n"
			const replacement = "changed\n"
			if _, _, err := EditFilePreview(p, old, replacement, false); err == nil {
				t.Error("preview matched missing blank line")
			}
			edits := []PatchEdit{{Path: p, Search: old, Replace: replacement}}
			if _, err := ApplyPatch(edits); err == nil {
				t.Error("patch matched missing blank line")
			}
			if got, err := os.ReadFile(p); err != nil || string(got) != original {
				t.Errorf("unexpected write %q, %v", got, err)
			}
			mustWrite(t, p, original+tc.ending)
			if _, err := ApplyPatch(edits); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(p); err != nil || string(got) != "changed"+tc.ending {
				t.Errorf("real blank line: %q, %v", got, err)
			}
		})
	}
}
