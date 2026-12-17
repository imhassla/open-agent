package agent

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestDedupeToolCalls(t *testing.T) {
	calls := []llm.ToolCall{
		{ID: "1", Function: llm.FunctionCall{Name: "x", Arguments: `{"a":1,"b":2}`}},
		{ID: "2", Function: llm.FunctionCall{Name: "x", Arguments: `{ "b": 2, "a": 1 }`}}, // same, reordered
		{ID: "3", Function: llm.FunctionCall{Name: "x", Arguments: `{"a":1}`}},
		{ID: "4", Function: llm.FunctionCall{Name: "y", Arguments: `{"a":1,"b":2}`}}, // other tool
		{ID: "5", Function: llm.FunctionCall{Name: "x", Arguments: `not json`}},
		{ID: "6", Function: llm.FunctionCall{Name: "x", Arguments: ` not json `}},
	}
	got := dedupeToolCalls(calls)
	want := []int{0, 0, 2, 3, 4, 4}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("alias = %v, want %v", got, want)
		}
	}
}

// Identical calls in one step run the handler once; every call still gets a
// reply under its own id.
func TestDispatchAllSharesIdenticalCalls(t *testing.T) {
	var runs atomic.Int32
	r := NewRegistry()
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "lookup", Parameters: obj(props{"q": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			runs.Add(1)
			return "big listing", nil
		},
	})
	a := &Agent{Registry: r}
	calls := []llm.ToolCall{
		{ID: "a", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"q":"all"}`}},
		{ID: "b", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"q":"all"}`}},
		{ID: "c", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"q":"one"}`}},
	}
	res, _ := a.dispatchAll(context.Background(), calls)
	if runs.Load() != 2 {
		t.Fatalf("handler ran %d times, want 2", runs.Load())
	}
	for i, m := range res {
		if m.ToolCallID != calls[i].ID || m.Role != "tool" || m.Content != "big listing" {
			t.Fatalf("result %d = %+v", i, m)
		}
	}
}
