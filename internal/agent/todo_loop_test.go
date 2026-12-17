package agent

import (
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// Changing malformed entries should not bypass the stuck guard. A valid
// update between two runs of failures must start a fresh streak.
func TestTodoChangingInvalidEntries(t *testing.T) {
	a := &Agent{Registry: CoreTools(), MaxSteps: 2*stuckAbortCount + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		args := fmt.Sprintf(`{"todos":[%d]}`, n)
		if n == stuckAbortCount-1 {
			args = `{"todos":["keep this task"]}`
		}
		tc := llm.ToolCall{ID: fmt.Sprint(n), Type: "function", Function: llm.FunctionCall{Name: "todo_write", Arguments: args}}
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
	}}}
	r, err := a.Run(t.Context(), "update the plan")
	if err != nil {
		t.Fatal(err)
	}
	if r.Steps != 2*stuckAbortCount || !strings.Contains(r.StopReason, "stuck") || len(a.ToolErrors) != r.Steps-1 {
		t.Fatalf("steps=%d stop=%q errors=%d", r.Steps, r.StopReason, len(a.ToolErrors))
	}
	resumed := &Agent{}
	resumed.LoadHistory(a.Transcript())
	if len(resumed.todos) != 1 || resumed.todos[0].Content != "keep this task" {
		t.Fatalf("lost last valid plan: %v", resumed.todos)
	}
}
