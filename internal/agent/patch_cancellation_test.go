package agent

import (
	"context"
	"os"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestPatchCancellationCount(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.WriteFile("a", []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCall{ID: "a", Type: "function", Function: llm.FunctionCall{Name: "apply_patch", Arguments: `{"edits":[{"path":"a","search":"before","replace":"after"},{"path":"a","search":"after","replace":"before"}]}`}}
	reg := CoreTools()
	GateEdits(reg, func(path, diff string) bool { t.Error("unexpected approval"); return false })
	a := &Agent{Registry: reg, MaxSteps: 3, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n == 0 {
			return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}}, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "unchanged"}}, nil
	}}}
	r, err := a.Run(context.Background(), "check patch")
	if err != nil {
		t.Fatal(err)
	}
	if r.Applied || r.EditsApplied != 0 {
		t.Fatalf("applied=%t edits=%d", r.Applied, r.EditsApplied)
	}
}
