package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestMalformedArgsRepairedOnlyInHistory(t *testing.T) {
	r := NewRegistry()
	mutations, reads := 0, 0
	r.Register(Tool{Applies: true, Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "mutate", Parameters: obj(props{})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			mutations++
			return "done", nil
		}})
	r.Register(Tool{Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "lookup", Parameters: obj(props{})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			reads++
			return "found", nil
		}})

	const broken = `{"path":"unfinished`
	reply := &llm.Response{Message: llm.Message{Role: "assistant", Reasoning: "thinking", ToolCalls: []llm.ToolCall{
		{ID: "bad", Type: "function", Function: llm.FunctionCall{Name: "mutate", Arguments: broken}},
		{ID: "good", Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: `{}`}},
	}}}
	a := &Agent{Registry: r, MaxSteps: 3, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n == 0 {
			return reply, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "finished"}}, nil
	}}}
	res, err := a.Run(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	if mutations != 0 || reads != 1 || res.Applied || res.EditsApplied != 0 {
		t.Fatalf("mutations=%d reads=%d applied=%v edits=%d", mutations, reads, res.Applied, res.EditsApplied)
	}
	if reply.Message.ToolCalls[0].Function.Arguments != broken {
		t.Fatal("history repair modified the original response")
	}
	if len(a.ToolErrors) != 1 || !strings.Contains(a.ToolErrors[0], "could not parse arguments JSON") {
		t.Fatalf("expected a parse error, got %v", a.ToolErrors)
	}
	for i, m := range a.msgs {
		if len(m.ToolCalls) != 2 {
			continue
		}
		args := m.ToolCalls[0].Function.Arguments
		if !json.Valid([]byte(args)) || !strings.Contains(args, "_malformed_args") || m.Reasoning != "" {
			t.Fatalf("unrepaired history: %+v", m)
		}
		if a.msgs[i+1].ToolCallID != "bad" || a.msgs[i+1].Content != a.ToolErrors[0] || a.msgs[i+2].Content != "found" {
			t.Fatalf("wrong tool replies: %+v", a.msgs[i+1:])
		}
		return
	}
	t.Fatal("missing tool exchange in history")
}

func TestMalformedArgsTripRepeatGuard(t *testing.T) {
	r := NewRegistry()
	r.Register(Tool{Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "lookup", Parameters: obj(props{})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			return "unexpected", nil
		}})
	a := &Agent{Registry: r, MaxSteps: repeatAbortCalls + 2, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "bad", Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"path":`}},
		}}}, nil
	}}}
	res, err := a.Run(context.Background(), "work")
	if err != nil || !strings.Contains(res.StopReason, "stuck") || res.Steps != repeatAbortCalls || len(a.ToolErrors) != repeatAbortCalls {
		t.Fatalf("expected guard to stop repeated parse errors, got %+v err=%v tool errors=%v", res, err, a.ToolErrors)
	}
}
