package tools

import (
	"os"
	"strings"
	"testing"
)

func TestLooseMatchMixedSource(t *testing.T) {
	for _, content := range []string{"one\ntwo\r\nthree\r\n", "one\r\ntwo\nthree\r\n", "one\ntwo\r\nthree"} {
		t.Run(content, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const path = "rows.txt"
			mustWrite(t, path, content)
			read, err := ReadFileLines(path, 1, 3)
			if err != nil {
				t.Fatal(err)
			}
			_, old, _ := strings.Cut(read, "\n")
			for _, search := range []string{old, strings.ReplaceAll(old, "\r", "")} {
				mustWrite(t, path, content)
				replacement := strings.Replace(search, "two", "updated", 1)
				want := strings.Replace(content, "two", "updated", 1)
				if _, got, err := EditFilePreview(path, search, replacement, false); err != nil || got != want {
					t.Errorf("preview %q, %v, want %q", got, err, want)
				}
				if _, err := ApplyPatch([]PatchEdit{{Path: path, Search: search, Replace: replacement}}); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(path); err != nil || string(got) != want {
					t.Errorf("disk %q, %v, want %q", got, err, want)
				}
			}
		})
	}
}
