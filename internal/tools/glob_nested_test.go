package tools

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestGlobNested(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, path := range []string{"src/test/a.go", "src/lib/test/b.go", "src/lib/test/sub/c.go", "src/lib/tmp/test/z.ts", "src/lib/vendor/test/x.go", "src/.git/test/h.go", "other/test/d.go", "src/lib/test2/no.go"} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, path, "")
	}
	for _, tc := range []struct {
		pattern string
		want    []string
	}{
		{"src/**/test/*.go", []string{"src/lib/test/b.go", "src/test/a.go"}},
		{"src/**/test/**/*.go", []string{"src/lib/test/b.go", "src/lib/test/sub/c.go", "src/test/a.go"}},
		{"src/**/**/test/?.go", []string{"src/lib/test/b.go", "src/test/a.go"}},
		{"src/*/**/test/*.go", []string{"src/lib/test/b.go"}},
		{"src/l*/**/test/*.ts", []string{"src/lib/tmp/test/z.ts"}},
		{"**/test/[ad].go", []string{"other/test/d.go", "src/test/a.go"}},
		{"src/*/test/*.go", []string{"src/.git/test/h.go", "src/lib/test/b.go"}},
	} {
		got, err := Glob(tc.pattern)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s got %v, %v; want %v", tc.pattern, got, err, tc.want)
		}
	}
	for _, bad := range []string{"**/[", "missing/**/bad[/*.go"} {
		if _, err := Glob(bad); !errors.Is(err, filepath.ErrBadPattern) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
