package agent

import (
	"context"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
)

// recEmitter records every emitted event so a test can assert on the trace.
type recEmitter struct {
	mu     sync.Mutex
	events []event.Event
}

func (r *recEmitter) Emit(e event.Event) {
	r.mu.Lock()
	r.events = append(r.events, e)
	r.mu.Unlock()
}

func (r *recEmitter) byKindPhase(kind, phase string) []event.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []event.Event
	for _, e := range r.events {
		if e.Kind == kind && e.Phase == phase {
			out = append(out, e)
		}
	}
	return out
}

// A worker step must charge the prompt/completion split to the run budget and
// carry those counts on its "step" event.
func TestStepEventCarriesTokenSplit(t *testing.T) {
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	a := &Agent{
		Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return &llm.Response{
				Message: llm.Message{Role: "assistant", Content: "done"},
				Usage: llm.Usage{
					PromptTokens:     30,
					CompletionTokens: 10,
					TotalTokens:      40,
					Cost:             0.001,
				},
			}, nil
		}},
		Registry: NewRegistry(),
		Budget:   bud,
		Emit:     em,
		Label:    "task-1",
	}
	if _, err := a.Run(context.Background(), "do it"); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	steps := em.byKindPhase("step", "")
	if len(steps) != 1 {
		t.Fatalf("step events = %d, want 1", len(steps))
	}
	if steps[0].PromptTokens != 30 || steps[0].CompletionTokens != 10 {
		t.Errorf("step event split = %d/%d, want 30/10", steps[0].PromptTokens, steps[0].CompletionTokens)
	}
	if steps[0].Tokens != 40 {
		t.Errorf("step event tokens = %d, want 40", steps[0].Tokens)
	}
	if bud.PromptTokens() != 30 || bud.CompletionTokens() != 10 {
		t.Errorf("budget split = %d/%d, want 30/10", bud.PromptTokens(), bud.CompletionTokens())
	}
}

// compact() must charge the summarization call's split to the budget and emit
// exactly one llm/compact event carrying the compact model, token split and cost.
func TestCompactEmitsOneLLMEvent(t *testing.T) {
	const cost = 0.02
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	a := &Agent{
		Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return &llm.Response{
				Message: llm.Message{Role: "assistant", Content: "SUMMARY"},
				Usage: llm.Usage{
					PromptTokens:     100,
					CompletionTokens: 20,
					TotalTokens:      120,
					Cost:             cost,
				},
			}, nil
		}},
		Emit: em,
	}
	tc := func(name string) llm.Message {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: name, Function: llm.FunctionCall{Name: name}}}}
	}
	tr := func(name string) llm.Message {
		return llm.Message{Role: "tool", ToolCallID: name, Name: name, Content: name + " result"}
	}
	a.msgs = []llm.Message{
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "u1"},
		tc("c1"),
		tr("c1"),
		{Role: "assistant", Content: "a1"},
		tc("c2"),
		tr("c2"),
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "u2"},
		tc("c3"),
		tr("c3"),
		{Role: "assistant", Content: "a3"},
	}

	before := bud.CostUSD()
	if err := a.compact(context.Background(), bud); err != nil {
		t.Fatalf("compact failed: %v", err)
	}

	evs := em.byKindPhase("llm", "compact")
	if len(evs) != 1 {
		t.Fatalf("llm/compact events = %d, want 1", len(evs))
	}
	e := evs[0]
	if e.Model != a.compactModel() {
		t.Errorf("event model = %q, want %q", e.Model, a.compactModel())
	}
	if e.PromptTokens != 100 || e.CompletionTokens != 20 || e.Tokens != 120 {
		t.Errorf("event tokens = %d (%d/%d), want 120 (100/20)", e.Tokens, e.PromptTokens, e.CompletionTokens)
	}
	if e.Cost != cost {
		t.Errorf("event cost = %v, want %v", e.Cost, cost)
	}
	if got := bud.CostUSD() - before; got != cost {
		t.Errorf("budget cost delta = %v, want %v", got, cost)
	}
	if bud.PromptTokens() != 100 || bud.CompletionTokens() != 20 {
		t.Errorf("budget split = %d/%d, want 100/20", bud.PromptTokens(), bud.CompletionTokens())
	}
}

// A provider-reported non-positive total (0 or a negative sentinel) must be
// recorded as prompt+completion everywhere — the step event, the agent's own
// TotalTokens and the budget ledger — so the three never disagree and phase
// summaries can never subtract tokens.
func TestStepEventNonPositiveTotalFallsBack(t *testing.T) {
	for _, total := range []int{0, -1, -40} {
		em := &recEmitter{}
		bud := budget.New(0, 0, 0, 0)
		a := &Agent{
			Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
				return &llm.Response{
					Message: llm.Message{Role: "assistant", Content: "done"},
					Usage: llm.Usage{
						PromptTokens:     30,
						CompletionTokens: 10,
						TotalTokens:      total,
						Cost:             0.001,
					},
				}, nil
			}},
			Registry: NewRegistry(),
			Budget:   bud,
			Emit:     em,
			Label:    "task-1",
		}
		if _, err := a.Run(context.Background(), "do it"); err != nil {
			t.Fatalf("total %d: run failed: %v", total, err)
		}
		steps := em.byKindPhase("step", "")
		if len(steps) != 1 {
			t.Fatalf("total %d: step events = %d, want 1", total, len(steps))
		}
		if got := steps[0].Tokens; got != 40 {
			t.Errorf("total %d: step event tokens = %d, want 40 (prompt+completion fallback)", total, got)
		}
		if got := a.TotalTokens; got != 40 {
			t.Errorf("total %d: agent TotalTokens = %d, want 40", total, got)
		}
		if got := bud.Tokens(); got != 40 {
			t.Errorf("total %d: budget tokens = %d, want 40", total, got)
		}
	}
}

// compact() must apply the same non-positive fallback to the summarization
// call's recorded total (event, agent totals and budget ledger).
func TestCompactNonPositiveTotalFallsBack(t *testing.T) {
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	a := &Agent{
		Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return &llm.Response{
				Message: llm.Message{Role: "assistant", Content: "SUMMARY"},
				Usage: llm.Usage{
					PromptTokens:     100,
					CompletionTokens: 20,
					TotalTokens:      -120,
					Cost:             0.02,
				},
			}, nil
		}},
		Emit: em,
	}
	tc := func(name string) llm.Message {
		return llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: name, Function: llm.FunctionCall{Name: name}}}}
	}
	tr := func(name string) llm.Message {
		return llm.Message{Role: "tool", ToolCallID: name, Name: name, Content: name + " result"}
	}
	a.msgs = []llm.Message{
		{Role: "system", Content: "SYS"},
		{Role: "user", Content: "u1"},
		tc("c1"), tr("c1"),
		{Role: "assistant", Content: "a1"},
		tc("c2"), tr("c2"),
		{Role: "assistant", Content: "a2"},
		{Role: "user", Content: "u2"},
		tc("c3"), tr("c3"),
		{Role: "assistant", Content: "a3"},
	}
	if err := a.compact(context.Background(), bud); err != nil {
		t.Fatalf("compact failed: %v", err)
	}
	evs := em.byKindPhase("llm", "compact")
	if len(evs) != 1 {
		t.Fatalf("llm/compact events = %d, want 1", len(evs))
	}
	if got := evs[0].Tokens; got != 120 {
		t.Errorf("compact event tokens = %d, want 120 (prompt+completion fallback)", got)
	}
	if got := a.TotalTokens; got != 120 {
		t.Errorf("agent TotalTokens = %d, want 120", got)
	}
	if got := bud.Tokens(); got != 120 {
		t.Errorf("budget tokens = %d, want 120", got)
	}
}
