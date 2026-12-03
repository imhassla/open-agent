package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/event"
)

// recordingEmitter records every emitted event so a test can assert on the trace.
type recordingEmitter struct {
	events []event.Event
}

func (r *recordingEmitter) Emit(e event.Event) { r.events = append(r.events, e) }

// TestReadOnlyAgentCarriesEmit: a read-only reviewer/verifier agent must carry
// the run-scoped emitter (so its steps land in the run trace) and its label.
func TestReadOnlyAgentCarriesEmit(t *testing.T) {
	rec := &recordingEmitter{}
	reviewEmit = rec
	defer func() { reviewEmit = nil }()

	ag := readOnlyAgent(nil, "m", "sys", nil, false, "verify", 3)
	if ag.Emit == nil {
		t.Fatal("readOnlyAgent did not carry reviewEmit")
	}
	if ag.Label != "verify" {
		t.Fatalf("Label = %q, want verify", ag.Label)
	}
}
