package agent

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// coderObserver stamps the task id on every consensus sub-call event so the
// spend is attributable to the task that triggered it.
func TestCoderObserverCarriesTaskID(t *testing.T) {
	em := &recEmitter{}
	obs := coderObserver(em, "t7")
	obs("gen", "model-a", llm.Usage{PromptTokens: 12, TotalTokens: 12, Cost: 0.003})

	evs := em.byKindPhase("llm", "gen")
	if len(evs) != 1 {
		t.Fatalf("llm/gen events = %d, want 1", len(evs))
	}
	if evs[0].TaskID != "t7" {
		t.Errorf("event task id = %q, want %q", evs[0].TaskID, "t7")
	}
}

// A consensus sub-call with a non-positive total must be recorded as
// prompt+completion in the emitted event.
func TestCoderObserverNonPositiveTotalFallsBack(t *testing.T) {
	em := &recEmitter{}
	obs := coderObserver(em, "t7")
	obs("gen", "model-a", llm.Usage{PromptTokens: 12, CompletionTokens: 3, TotalTokens: -15, Cost: 0.003})
	evs := em.byKindPhase("llm", "gen")
	if len(evs) != 1 {
		t.Fatalf("llm/gen events = %d, want 1", len(evs))
	}
	if got := evs[0].Tokens; got != 15 {
		t.Errorf("event tokens = %d, want 15 (prompt+completion fallback)", got)
	}
}
