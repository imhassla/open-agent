package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestLogContentIsNotToolFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	const line = "ERROR: fixture log"
	for i := range stuckAbortCount {
		if err := os.WriteFile(fmt.Sprintf("%d.log", i), []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
	}
	a := &Agent{Registry: CoreTools(), MaxSteps: stuckAbortCount + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n >= stuckAbortCount {
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "finished"}}, nil
		}
		call := llm.ToolCall{ID: fmt.Sprint(n), Type: "function", Function: llm.FunctionCall{Name: "read_file", Arguments: fmt.Sprintf(`{"path":"%d.log"}`, n)}}
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}}, nil
	}}}
	r, err := a.Run(context.Background(), "inspect the log files")
	if err != nil {
		t.Fatal(err)
	}
	if len(a.ToolErrors) != 0 || r.Stopped || r.Answer != "finished" {
		t.Errorf("errors=%v stop=%q answer=%q", a.ToolErrors, r.StopReason, r.Answer)
	}
	for _, tc := range []llm.FunctionCall{{Name: "bash", Arguments: `{"command":"printf 'ERROR: fixture log'"}`}, {Name: "read_file", Arguments: `{"path":"0.log"}`}} {
		got := a.dispatch(context.Background(), llm.ToolCall{Function: tc}).Content
		if strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, line) {
			t.Errorf("%s result %q", tc.Name, got)
		}
	}
	bad := a.dispatch(context.Background(), llm.ToolCall{Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"missing"}`}})
	if !strings.HasPrefix(bad.Content, "ERROR:") {
		t.Fatalf("lost real read failure: %q", bad.Content)
	}
}
