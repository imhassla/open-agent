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

// GuardRecovery (runs a person watches): the first trip injects one recovery
// note and resets the guards; a model that changes approach finishes normally,
// one that keeps looping is aborted on the second trip.
func TestGuardRecoveryOneRound(t *testing.T) {
	newReg := func() *Registry {
		r := NewRegistry()
		r.Register(Tool{
			Def:     llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "doc_open", Parameters: obj(props{"path": str("")})}},
			Handler: func(context.Context, map[string]any) (string, error) { return "", fmt.Errorf("not a readable PDF") },
		})
		return r
	}
	loop := func() *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant",
			ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "doc_open", Arguments: `{"path":"report.pdf"}`}}}}}
	}

	// Recovers: after the note it answers instead of repeating.
	var a *Agent
	a = &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		for _, m := range a.msgs {
			if m.Role == "user" && strings.HasPrefix(m.Content, "(loop guard:") {
				return &llm.Response{Message: llm.Message{Role: "assistant", Content: "the PDF is unreadable; stopping"}}, nil
			}
		}
		return loop(), nil
	}}, Registry: newReg(), MaxSteps: 50, GuardRecovery: true}
	res, err := a.Run(context.Background(), "open the report")
	if err != nil || res.Stopped || res.Answer != "the PDF is unreadable; stopping" {
		t.Fatalf("one recovery round should let the model finish: res=%+v err=%v", res, err)
	}

	// Keeps looping: aborted on the second trip, after one recovery round.
	b := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) { return loop(), nil }}, Registry: newReg(), MaxSteps: 50, GuardRecovery: true}
	res, err = b.Run(context.Background(), "open the report")
	if err != nil || !res.Stopped || !strings.Contains(res.StopReason, "stuck") || res.Steps != 2*repeatAbortCalls {
		t.Fatalf("want a stuck partial after %d steps, got %+v err=%v", 2*repeatAbortCalls, res, err)
	}
}

// A tool still running when the turn is canceled says so in its result, and
// the partial does not pass the last tool's output off as the answer.
func TestInterruptedToolIsMarked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := NewRegistry()
	r.Register(Tool{
		Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "slow", Parameters: obj(props{})}},
		Handler: func(ctx context.Context, _ map[string]any) (string, error) {
			cancel() // the user presses Ctrl-C while it runs
			<-ctx.Done()
			return "partial output", nil
		},
	})
	a := &Agent{Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n > 1 {
			return nil, context.Canceled
		}
		return &llm.Response{Message: llm.Message{Role: "assistant",
			ToolCalls: []llm.ToolCall{{ID: "c", Type: "function", Function: llm.FunctionCall{Name: "slow", Arguments: `{}`}}}}}, nil
	}}, Registry: r, MaxSteps: 10}
	res, err := a.Run(ctx, "run it")
	if err != nil || !res.Stopped || res.StopReason != "interrupted" {
		t.Fatalf("want an interrupted partial, got %+v err=%v", res, err)
	}
	if res.Answer != "(interrupted before a final answer)" {
		t.Fatalf("the tool output must not become the answer: %q", res.Answer)
	}
	tr := a.Transcript()
	last := tr[len(tr)-1]
	if last.Role != "tool" || !strings.Contains(last.Content, "[interrupted:") {
		t.Fatalf("the killed call's result must carry the interrupt marker: %+v", last)
	}
	if note := ContinuationNoteFor("interrupted"); !strings.Contains(note, "resume the earlier work only if") {
		t.Fatalf("an interrupted turn must not be resumed blindly: %q", note)
	}
	if note := ContinuationNoteFor("max_steps"); note != ContinuationNote {
		t.Fatalf("a budget stop keeps the plain continue note")
	}
}

// A provider timeout (the HTTP client's own deadline, which unwraps to
// DeadlineExceeded) is a failure — not the user pressing Ctrl-C.
func TestProviderTimeoutIsNotAnInterrupt(t *testing.T) {
	a := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		return nil, fmt.Errorf("m: chat failed after 3 attempts: %w", context.DeadlineExceeded)
	}}, Registry: NewRegistry(), MaxSteps: 5}
	res, err := a.Run(context.Background(), "hi")
	if err == nil || (res != nil && res.StopReason == "interrupted") {
		t.Fatalf("want an error, got res=%+v err=%v", res, err)
	}
}

// An interrupted turn must not return an EARLIER turn's answer as its own.
func TestInterruptedPartialIgnoresLoadedHistory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) { return nil, context.Canceled }}, Registry: NewRegistry(), MaxSteps: 5}
	a.LoadHistory([]llm.Message{{Role: "user", Content: "q1"}, {Role: "assistant", Content: "OLD ANSWER"}})
	res, err := a.Send(ctx, "q2")
	if err != nil || res.StopReason != "interrupted" || strings.Contains(res.Answer, "OLD ANSWER") {
		t.Fatalf("got %+v err=%v", res, err)
	}
}

// A generation canceled mid-stream is billed by the provider; the turn books
// an estimate (prior step's prompt bill + received output) instead of $0.
func TestCutOffGenerationIsCharged(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	r := NewRegistry()
	r.Register(Tool{Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "noop", Parameters: obj(props{})}},
		Handler: func(context.Context, map[string]any) (string, error) { return "ok", nil }})
	a := &Agent{Model: "deepseek/deepseek-v4.1-flash-1017", Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n == 0 { // scriptDoer counts calls from 0
			return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c", Type: "function",
				Function: llm.FunctionCall{Name: "noop", Arguments: `{}`}}}},
				Usage: llm.Usage{PromptTokens: 1000, CompletionTokens: 10, TotalTokens: 1010, Cost: 0.001}}, nil
		}
		cancel()
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: strings.Repeat("x", 4000)}},
			fmt.Errorf("stream read (partial returned): %w", context.Canceled)
	}}, Registry: r, MaxSteps: 5}
	res, err := a.Run(ctx, "go")
	if err != nil || res.StopReason != "interrupted" {
		t.Fatalf("got %+v err=%v", res, err)
	}
	if a.TotalCost <= 0.001 || a.TotalTokens < 1010+1000+1000 {
		t.Fatalf("the cut-off step must be charged: cost=%v tokens=%d", a.TotalCost, a.TotalTokens)
	}
}

// final_answer batched with a write: the write runs, and the finish waits for
// the model to see its result (it used to answer "ok" without running it).
func TestFinalAnswerBatchedWithWorkRunsTheWork(t *testing.T) {
	r := NewRegistry()
	wrote := 0
	r.Register(Tool{Applies: true, Def: llm.Tool{Type: "function", Function: llm.ToolFunction{Name: "write_file", Parameters: obj(props{"path": str("")})}},
		Handler: func(context.Context, map[string]any) (string, error) { wrote++; return "wrote x.py", nil }})
	a := &Agent{Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n == 0 {
			return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "w", Type: "function", Function: llm.FunctionCall{Name: "write_file", Arguments: `{"path":"x.py"}`}},
				{ID: "f", Type: "function", Function: llm.FunctionCall{Name: "final_answer", Arguments: `{"answer":"wrote x.py"}`}}}}}, nil
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: "f2", Type: "function", Function: llm.FunctionCall{Name: "final_answer", Arguments: `{"answer":"done"}`}}}}}, nil
	}}, Registry: r, MaxSteps: 5}
	res, err := a.Run(context.Background(), "write x.py")
	if err != nil || wrote != 1 || !res.Applied || res.Answer != "done" || res.Steps != 2 {
		t.Fatalf("got res=%+v err=%v wrote=%d", res, err, wrote)
	}
}
