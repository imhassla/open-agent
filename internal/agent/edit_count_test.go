package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestBatchEditCount(t *testing.T) {
	for _, mode := range []string{"regular", "with final_answer"} {
		t.Run(mode, func(t *testing.T) {
			var runs atomic.Int32
			reg := NewRegistry()
			reg.Register(Tool{
				Def:     schema("write_file", "write", obj(props{"path": str("p")}, "path")),
				Applies: true,
				Handler: func(context.Context, map[string]any) (string, error) { runs.Add(1); return "ok", nil },
			})
			calls := []llm.ToolCall{
				{ID: "a", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"a"}`}},
				{ID: "b", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{ "path": "a" }`}},
				{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"b"}`}},
			}
			if mode == "with final_answer" {
				calls = append([]llm.ToolCall{{ID: "f", Type: "function", Function: llm.FunctionCall{Name: "final_answer", Arguments: `{"answer":"done"}`}}}, calls...)
			}
			a := &Agent{Registry: reg, MaxSteps: 3, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
				if n == 0 {
					return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: calls}}, nil
				}
				return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
			}}}
			r, err := a.Run(context.Background(), "write files")
			if err != nil {
				t.Fatal(err)
			}
			if runs.Load() != 2 || !r.Applied || r.EditsApplied != 2 {
				t.Fatalf("executed=%d reported=%d applied=%t", runs.Load(), r.EditsApplied, r.Applied)
			}
		})
	}
}
