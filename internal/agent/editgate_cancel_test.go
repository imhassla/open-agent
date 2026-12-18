package agent

import (
	"context"
	"errors"
	"os"
	"testing"
)

func TestCanceledEditApproval(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before bool
		tool   string
		args   map[string]any
	}{
		{"queued", true, "write_file", map[string]any{"path": "a.txt", "content": "changed"}},
		{"single", false, "edit_file", map[string]any{"path": "a.txt", "old_string": "original", "new_string": "changed"}},
		{"batch", false, "apply_patch", map[string]any{"edits": []any{map[string]any{"path": "a.txt", "search": "original", "replace": "changed"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			if err := os.WriteFile("a.txt", []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.before {
				cancel()
			}
			r := CoreTools()
			prompts := 0
			GateEdits(r, func(path, diff string) bool {
				prompts++
				cancel() // The turn ends while the preview is displayed.
				return true
			})
			tool, _ := r.Get(tc.tool)
			_, err := tool.Handler(ctx, tc.args)
			got, readErr := os.ReadFile("a.txt")
			if !errors.Is(err, context.Canceled) || readErr != nil || string(got) != "original" || tc.before && prompts != 0 || !tc.before && prompts != 1 {
				t.Fatalf("prompts=%d, err=%v, disk=%q readErr=%v", prompts, err, got, readErr)
			}
		})
	}
}
