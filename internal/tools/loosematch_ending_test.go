package tools

import (
	"os"
	"testing"
)

func TestLooseMatchEndingAtEOF(t *testing.T) {
	for _, tc := range []struct{ name, file, old, repl, want string }{
		{"numbered EOF", "one\r\ntwo", "     2\ttwo", "     2\tupdated\nextra", "one\r\nupdated\r\nextra"},
		{"trailing spaces EOF", "one\r\ntwo  ", "two\n", "updated\nextra\n", "one\r\nupdated\r\nextra"},
		{"LF EOF", "one\ntwo", "     2\ttwo", "     2\tupdated\nextra", "one\nupdated\nextra"},
		{"local LF", "one\r\ntwo\n", "     2\ttwo", "     2\tupdated\nextra", "one\r\nupdated\nextra\n"},
		{"normalized search", "one\r\ntwo\r\n", "     2\ttwo", "     2\tupdated\r", "one\r\nupdated\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			const path = "rows.txt"
			mustWrite(t, path, tc.file)
			if _, got, err := EditFilePreview(path, tc.old, tc.repl, false); err != nil || got != tc.want {
				t.Errorf("preview %q %v, want %q", got, err, tc.want)
			}
			if _, err := ApplyPatch([]PatchEdit{{Path: path, Search: tc.old, Replace: tc.repl}}); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != tc.want {
				t.Errorf("disk %q %v, want %q", got, err, tc.want)
			}
		})
	}
}
