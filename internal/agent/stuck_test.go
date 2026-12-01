package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// noteStuck catches the loop noteRepeat cannot see: the same error text coming
// back for a tool while the arguments keep changing.
func TestNoteStuckSameErrorVaryingArgs(t *testing.T) {
	a := &Agent{}
	err := "ERROR: mcp tool error: pass exactly one of every, before, bookmarks, or max_mb"
	// Attempts 1 and 2: plain error, no nudge yet.
	for i := 0; i < stuckThreshold-1; i++ {
		if got := a.noteStuck("doc_split", err); got != err {
			t.Fatalf("attempt %d should pass through, got %q", i+1, got)
		}
	}
	// Attempt 3: the nudge fires, ERROR: prefix preserved.
	got := a.noteStuck("doc_split", err)
	if !strings.HasPrefix(got, "ERROR:") || !strings.Contains(got, "SAME error 3 times") || !strings.Contains(got, "re-read it literally") {
		t.Fatalf("expected stuck nudge with ERROR: prefix, got %q", got)
	}
	// A DIFFERENT error resets the counter.
	other := "ERROR: mcp tool error: doc 2 is not open"
	if got := a.noteStuck("doc_split", other); got != other {
		t.Fatalf("different error must reset, got %q", got)
	}
	// A success clears the record entirely.
	if got := a.noteStuck("doc_split", "applied"); got != "applied" {
		t.Fatalf("success must pass through, got %q", got)
	}
	if got := a.noteStuck("doc_split", err); got != err {
		t.Fatalf("after success the first error is plain again, got %q", got)
	}
	// Counters are per tool.
	a.noteStuck("doc_open", err)
	a.noteStuck("doc_open", err)
	if got := a.noteStuck("doc_split", err); strings.Contains(got, "SAME error") {
		t.Fatalf("doc_open's attempts leaked into doc_split: %q", got)
	}
}

// The repeat guard ends the task once the same call keeps returning the same
// result past nudging (a partial, so the orchestrator can retry elsewhere).
func TestRepeatCircuitBreaker(t *testing.T) {
	r := NewRegistry()
	r.Register(Tool{
		Def:     llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "doc_open", Parameters: obj(props{"path": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) { return "", fmt.Errorf("not a readable PDF") },
	})
	call := func() *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant",
			ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "doc_open", Arguments: `{"path":"report.pdf"}`}}}}}
	}
	a := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) { return call(), nil }}, Registry: r, MaxSteps: 50}
	res, err := a.Run(context.Background(), "open the report")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped || !strings.Contains(res.StopReason, "stuck") || res.Steps != repeatAbortCalls {
		t.Fatalf("want a stuck partial after %d steps, got stopped=%v reason=%q steps=%d", repeatAbortCalls, res.Stopped, res.StopReason, res.Steps)
	}
}

// The stuck guard also ends the task once the same error keeps coming back
// past the nudge while the arguments vary.
func TestStuckCircuitBreaker(t *testing.T) {
	r := NewRegistry()
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "set_cell", Parameters: obj(props{"cell": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			return "", fmt.Errorf("missing required argument `input`")
		},
	})
	n := 0
	a := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		n++
		return &llm.Response{Message: llm.Message{Role: "assistant",
			ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "set_cell", Arguments: fmt.Sprintf(`{"cell":"A%d"}`, n)}}}}}, nil
	}}, Registry: r, MaxSteps: 50}
	res, err := a.Run(context.Background(), "fill the sheet")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stopped || !strings.Contains(res.StopReason, "stuck") || res.Steps != stuckAbortCount {
		t.Fatalf("want a stuck partial after %d steps, got stopped=%v reason=%q steps=%d", stuckAbortCount, res.Stopped, res.StopReason, res.Steps)
	}
}
