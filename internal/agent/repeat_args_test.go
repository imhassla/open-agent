package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestRepeatGuardEquivalentJSON(t *testing.T) {
	r := NewRegistry()
	calls := 0
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "lookup", Parameters: obj(props{"path": str(""), "query": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			calls++
			return "no matches", nil
		},
	})
	args := []string{`{"path":"src","query":"a b"}`, `{ "query": "a b", "path": "src" }`}
	a := &Agent{Registry: r, MaxSteps: repeatAbortCalls + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		tc := llm.ToolCall{ID: fmt.Sprintf("c%d", n), Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: args[n%2]}}
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
	}}}
	res, err := a.Run(context.Background(), "find a b")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped || !strings.Contains(res.StopReason, "stuck") || calls != repeatAbortCalls {
		t.Fatalf("repeated lookup ran %d times, want %d before stopping, got %+v", calls, repeatAbortCalls, res)
	}
}

func TestRepeatGuardPreservesStringWhitespace(t *testing.T) {
	a := &Agent{}
	a.noteRepeat("lookup", `{"query":"a b"}`, "no matches")
	if _, repeated := a.noteRepeat("lookup", `{"query":"a  b"}`, "no matches"); repeated {
		t.Fatal("whitespace inside the query changes its meaning")
	}
}
