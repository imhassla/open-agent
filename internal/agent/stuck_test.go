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

// A guard that fired in one Send must not poison every later Send: the loop-guard
// state (abortReason, noopEdits) is per-turn, reset at the start of each Send.
func TestSendResetsAbortReason(t *testing.T) {
	r := NewRegistry()
	fail := true
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "doc_open", Parameters: obj(props{"path": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			if fail {
				return "", fmt.Errorf("not a readable PDF")
			}
			return "opened", nil
		},
	})
	phase, secondCalls := 0, 0
	a := &Agent{Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if phase == 0 {
			return &llm.Response{Message: llm.Message{Role: "assistant",
				ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "doc_open", Arguments: `{"path":"report.pdf"}`}}}}}, nil
		}
		secondCalls++
		if secondCalls == 1 {
			return &llm.Response{Message: llm.Message{Role: "assistant",
				ToolCalls: []llm.ToolCall{{ID: "c2", Type: "function", Function: llm.FunctionCall{Name: "doc_open", Arguments: `{"path":"report.pdf"}`}}}}}, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
	}}, Registry: r, MaxSteps: 50}

	first, err := a.Send(context.Background(), "open the report")
	if err != nil {
		t.Fatal(err)
	}
	if !first.Stopped || !strings.Contains(first.StopReason, "stuck") {
		t.Fatalf("first Send should abort as stuck, got stopped=%v reason=%q", first.Stopped, first.StopReason)
	}

	fail = false
	phase = 1
	second, err := a.Send(context.Background(), "try again")
	if err != nil {
		t.Fatal(err)
	}
	if second.Stopped {
		t.Fatalf("abortReason leaked into the next Send: stopped=%v reason=%q", second.Stopped, second.StopReason)
	}
	if second.Answer != "done" {
		t.Fatalf("want the second Send to complete normally, got %q", second.Answer)
	}
}

// The no-op edit streak is per-Send too: two no-ops in one turn must not leave
// the next turn one no-op away from the 3-abort threshold.
func TestSendResetsNoopEditStreak(t *testing.T) {
	var editHits, patchHits int32
	r := editRegistry(&editHits, &patchHits)
	phase, secondCalls := 0, 0
	a := &Agent{Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if phase == 0 {
			if n < 2 {
				return editCall("c", "edit_file", `{"path":"f`+string(rune('0'+n))+`.go","old_string":"foo","new_string":"foo"}`), nil
			}
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "first done"}}, nil
		}
		secondCalls++
		if secondCalls == 1 {
			return editCall("c", "edit_file", `{"path":"g.go","old_string":"foo","new_string":"foo"}`), nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "second done"}}, nil
	}}, Registry: r, MaxSteps: 50}

	first, err := a.Send(context.Background(), "keep editing")
	if err != nil {
		t.Fatal(err)
	}
	if first.Stopped {
		t.Fatalf("two no-op edits must not abort, got reason=%q", first.StopReason)
	}

	phase = 1
	second, err := a.Send(context.Background(), "one more edit")
	if err != nil {
		t.Fatal(err)
	}
	if second.Stopped {
		t.Fatalf("no-op streak carried across Sends: stopped=%v reason=%q", second.Stopped, second.StopReason)
	}
	if second.Answer != "second done" {
		t.Fatalf("want the second Send to complete normally, got %q", second.Answer)
	}
}

// Reset starts a genuinely fresh session: the per-tool stuck counters must not
// survive it, or identical errors in the new session inherit the old count and
// trip the stuck nudge/abort early.
func TestResetClearsStuckCounters(t *testing.T) {
	a := &Agent{}
	err := "ERROR: mcp tool error: pass exactly one of every, before, bookmarks, or max_mb"
	// Two identical errors: one short of the nudge threshold.
	for i := 0; i < stuckThreshold-1; i++ {
		if got := a.noteStuck("doc_split", err); got != err {
			t.Fatalf("attempt %d should pass through, got %q", i+1, got)
		}
	}
	a.Reset()
	// After Reset the first error of the new session must be plain again.
	if got := a.noteStuck("doc_split", err); got != err {
		t.Fatalf("stuck count leaked across Reset: got %q", got)
	}
	if a.abortReason != "" {
		t.Fatalf("Reset left abortReason set: %q", a.abortReason)
	}
}
