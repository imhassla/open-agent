package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestCrashingToolLoopGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		vary  bool
	}{
		{"identical", repeatAbortCalls, false},
		{"changing arguments", stuckAbortCount, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := CoreTools()
			tool, _ := reg.Get("edit_file")
			tool.Handler = func(context.Context, map[string]any) (string, error) { panic("broken tool") }
			reg.Register(tool)
			a := &Agent{Registry: reg, MaxSteps: stuckAbortCount + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
				if !tc.vary {
					n = 0
				}
				return editCall("edit", "edit_file", fmt.Sprintf(`{"path":"%d.go","old_string":"before","new_string":"after"}`, n)), nil
			}}}
			r, err := a.Run(t.Context(), "edit")
			if err != nil {
				t.Fatal(err)
			}
			if !r.Stopped || !strings.HasPrefix(r.StopReason, "stuck:") || r.Steps != tc.limit || len(a.ToolErrors) != tc.limit || r.Applied {
				t.Fatalf("steps=%d stop=%q errors=%d applied=%v, want stuck at %d", r.Steps, r.StopReason, len(a.ToolErrors), r.Applied, tc.limit)
			}
			if !strings.Contains(a.ToolErrors[0], "broken tool") {
				t.Fatal("lost panic detail")
			}
		})
	}
}
