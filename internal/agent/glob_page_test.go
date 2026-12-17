package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func globTree(t testing.TB, dirs int) []string {
	t.Helper()
	var want []string
	for i := range dirs {
		dir := fmt.Sprintf("d%03d", i)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for j := range 50 {
			path := fmt.Sprintf("%s/%03d-%s.go", dir, j, strings.Repeat("文", 30))
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			want = append(want, path)
		}
	}
	return want
}

func TestGlobPages(t *testing.T) {
	t.Chdir(t.TempDir())
	want := globTree(t, 15)
	tool, _ := CoreTools().Get("glob")
	for _, pattern := range []string{"**/*.go", "d*/**/*.go", "d*/*.go"} {
		var all []string
		for len(all) < len(want) {
			args := map[string]any{"pattern": pattern, "offset": float64(len(all))}
			got, err := tool.Handler(t.Context(), args)
			if err != nil || len(got) > 32<<10 || !utf8.ValidString(got) {
				t.Errorf("%s: %d bytes, %v", pattern, len(got), err)
				break
			}
			body, marker, more := strings.Cut(got, "\n…[")
			all = append(all, strings.Split(body, "\n")...)
			if !more {
				break
			}
			if len(all) >= len(want) || !strings.Contains(marker, fmt.Sprintf("offset=%d]", len(all))) {
				t.Fatalf("bad resume: %q", marker)
			}
		}
		if !slices.Equal(want, all) {
			t.Errorf("%s got %d of %d paths", pattern, len(all), len(want))
		}
	}
}

func TestGlobCanceled(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tool, _ := CoreTools().Get("glob")
	if _, err := tool.Handler(ctx, map[string]any{"pattern": "**/*"}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func BenchmarkGlobFirstPage(b *testing.B) {
	b.Chdir(b.TempDir())
	globTree(b, 80)
	tool, _ := CoreTools().Get("glob")
	args := map[string]any{"pattern": "**/*.go"}
	b.ReportAllocs()
	for b.Loop() {
		got, err := tool.Handler(b.Context(), args)
		if err != nil || !strings.HasPrefix(got, "d000/000-") {
			b.Fatal(err)
		}
	}
}
