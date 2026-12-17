package tools

import (
	"os"
	"testing"
)

func TestEditFileLooseCRLF(t *testing.T) {
	for _, tc := range []struct {
		name, content, replacement, want string
	}{
		{"one line", "old  \r\ntail\r\n", "new\r\n", "new\r\ntail\r\n"},
		{"multiple lines", "old  \r\n", "one\r\ntwo\r\n", "one\r\ntwo\r\n"},
		{"mixed endings", "old  \r\n", "one\r\ntwo\nthree\n", "one\r\ntwo\r\nthree\r\n"},
		{"no final newline", "old  ", "new\r\n", "new"},
		{"deletion", "old  \r\ntail\r\n", "", "tail\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTemp(t, tc.content)
			_, after, err := EditFilePreview(p, "old\r\n", tc.replacement, false)
			if err != nil || after != tc.want {
				t.Errorf("preview = %q, %v, want %q", after, err, tc.want)
			}
			if _, err := EditFile(p, "old\r\n", tc.replacement, false); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(p); err != nil || string(got) != tc.want {
				t.Errorf("disk = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

func TestApplyPatchLooseCRLF(t *testing.T) {
	t.Chdir(t.TempDir())
	const p = "a.txt"
	mustWrite(t, p, "old  \r\ntail\r\n")
	edits := []PatchEdit{
		{Path: p, Search: "old\n", Replace: "new\r\n"},
		// The next block needs an exact match spanning the preserved ending.
		{Path: p, Search: "ew\r\ntail", Replace: "ow"},
	}
	if _, err := ApplyPatch(edits); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(p); err != nil || string(got) != "now\r\n" {
		t.Errorf("disk = %q, %v", got, err)
	}
}
