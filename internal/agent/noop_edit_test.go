package agent

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// editCall builds one assistant tool call.
func editCall(id, name, args string) *llm.Response {
	return &llm.Response{Message: llm.Message{Role: "assistant",
		ToolCalls: []llm.ToolCall{{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: args}}}}}
}

// editRegistry registers edit_file and apply_patch with counting handlers, so a
// test can assert the handler did NOT run for a no-op edit.
func editRegistry(editHits, patchHits *int32) *Registry {
	r := NewRegistry()
	r.Register(Tool{
		Applies: true,
		Def:     llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "edit_file", Parameters: obj(props{"path": str(""), "old_string": str(""), "new_string": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			atomic.AddInt32(editHits, 1)
			return "applied", nil
		},
	})
	r.Register(Tool{
		Applies: true,
		Def:     llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "apply_patch", Parameters: obj(props{"edits": objArr("edits", props{"path": str(""), "search": str(""), "replace": str("")})})}},
		Handler: func(context.Context, map[string]any) (string, error) {
			atomic.AddInt32(patchHits, 1)
			return "applied", nil
		},
	})
	return r
}

// (a) A no-op edit_file is rejected before the handler runs.
func TestNoopEditFileGuard(t *testing.T) {
	var editHits, patchHits int32
	r := editRegistry(&editHits, &patchHits)
	a := &Agent{
		Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return editCall("c1", "edit_file", `{"path":"a.go","old_string":"foo","new_string":"foo"}`), nil
		}},
		Registry: r,
		MaxSteps: 10,
	}
	res, err := a.Run(context.Background(), "edit a.go")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&editHits) != 0 {
		t.Fatalf("no-op edit_file must NOT reach the handler, handler ran %d times", editHits)
	}
	if len(a.ToolErrors) == 0 || !strings.Contains(a.ToolErrors[0], "no-op") || !strings.HasPrefix(a.ToolErrors[0], "ERROR:") {
		t.Fatalf("no-op edit_file must produce an ERROR: result mentioning no-op, got %q", a.ToolErrors)
	}
	if len(a.msgs) == 0 {
		t.Fatal("no messages recorded")
	}
	if res == nil {
		t.Fatal("nil result")
	}
}

// (b) A no-op apply_patch is rejected before the handler runs.
func TestNoopApplyPatchGuard(t *testing.T) {
	var editHits, patchHits int32
	r := editRegistry(&editHits, &patchHits)
	a := &Agent{
		Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return editCall("c1", "apply_patch", `{"edits":[{"path":"a.go","search":"foo","replace":"foo"}]}`), nil
		}},
		Registry: r,
		MaxSteps: 10,
	}
	res, err := a.Run(context.Background(), "patch a.go")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&patchHits) != 0 {
		t.Fatalf("no-op apply_patch must NOT reach the handler, handler ran %d times", patchHits)
	}
	if len(a.ToolErrors) == 0 || !strings.Contains(a.ToolErrors[0], "no-op") {
		t.Fatalf("no-op apply_patch must produce an ERROR: result mentioning no-op, got %q", a.ToolErrors)
	}
	if res == nil {
		t.Fatal("nil result")
	}
}

// (c) Three no-op edits (different paths, so the repeat guard never fires) abort
// the run as a partial at step 3.
func TestNoopEditCircuitBreaker(t *testing.T) {
	var editHits, patchHits int32
	r := editRegistry(&editHits, &patchHits)
	a := &Agent{
		Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
			args := `{"path":"f` + string(rune('0'+n)) + `.go","old_string":"foo","new_string":"foo"}`
			return editCall("c", "edit_file", args), nil
		}},
		Registry: r,
		MaxSteps: 50,
	}
	res, err := a.Run(context.Background(), "keep editing")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&editHits) != 0 {
		t.Fatalf("no-op edits must never reach the handler, ran %d times", editHits)
	}
	if !res.Stopped || !strings.Contains(res.StopReason, "no-op") || res.Steps != 3 {
		t.Fatalf("want a stuck partial after 3 steps, got stopped=%v reason=%q steps=%d", res.Stopped, res.StopReason, res.Steps)
	}
}

// (d) A real edit (old_string != new_string) still reaches the handler.
func TestRealEditReachesHandler(t *testing.T) {
	var editHits, patchHits int32
	r := editRegistry(&editHits, &patchHits)
	a := &Agent{
		Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
			if n == 0 {
				return editCall("c1", "edit_file", `{"path":"a.go","old_string":"foo","new_string":"bar"}`), nil
			}
			return &llm.Response{Message: llm.Message{Role: "assistant", Content: "done"}}, nil
		}},
		Registry: r,
		MaxSteps: 10,
	}
	res, err := a.Run(context.Background(), "edit a.go")
	if err != nil {
		t.Fatal(err)
	}
	if atomic.LoadInt32(&editHits) != 1 {
		t.Fatalf("a real edit must reach the handler exactly once, ran %d times", editHits)
	}
	if res.Answer != "done" {
		t.Fatalf("expected the final answer, got %q", res.Answer)
	}
}
