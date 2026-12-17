package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestUnknownToolLoopGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		vary  bool
	}{
		{"identical", repeatAbortCalls, false},
		{"changing arguments", stuckAbortCount, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{Registry: CoreTools(), MaxSteps: stuckAbortCount + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
				args := "{}"
				if tc.vary {
					args = fmt.Sprintf(`{"file":"%d.go"}`, n)
				}
				call := llm.ToolCall{ID: fmt.Sprint(n), Type: "function", Function: llm.FunctionCall{Name: "go_build", Arguments: args}}
				return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}}, nil
			}}}
			r, err := a.Run(t.Context(), "build project")
			if err != nil {
				t.Fatal(err)
			}
			if !r.Stopped || !strings.Contains(r.StopReason, "stuck") || r.Steps != tc.limit || len(a.ToolErrors) != tc.limit {
				t.Fatalf("steps=%d stop=%q errors=%d, want stuck at %d", r.Steps, r.StopReason, len(a.ToolErrors), tc.limit)
			}
			if !strings.Contains(a.ToolErrors[0], `unknown tool "go_build"`) || !strings.Contains(a.ToolErrors[0], "bash") {
				t.Fatalf("lost recovery hint: %q", a.ToolErrors[0])
			}
		})
	}
}
