package telemetry

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestRecordZeroSplitOmitted verifies that a Record with a zero token split
// marshals without the prompt_tokens/completion_tokens keys, keeping existing
// JSON byte-compatible.
func TestRecordZeroSplitOmitted(t *testing.T) {
	b, err := json.Marshal(Record{Kind: "run", Model: "m", Tokens: 3})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, k := range []string{"prompt_tokens", "completion_tokens"} {
		if _, ok := m[k]; ok {
			t.Fatalf("zero split should omit %q, got %s", k, b)
		}
	}
}

// TestRecordSplitRoundTrip verifies that a nonzero token split survives
// Record()/Recent().
func TestRecordSplitRoundTrip(t *testing.T) {
	log := Open(filepath.Join(t.TempDir(), "runs.jsonl"))
	want := Record{Kind: "llm", Model: "m", Tokens: 15, PromptTokens: 10, CompletionTokens: 5, Cost: 0.01, OK: true}
	if err := log.Record(want); err != nil {
		t.Fatalf("record: %v", err)
	}
	recs, err := log.Recent(0, "llm")
	if err != nil {
		t.Fatalf("recent: %v", err)
	}
	if len(recs) != 1 {
		t.Fatalf("got %d records, want 1", len(recs))
	}
	got := recs[0]
	if got.PromptTokens != want.PromptTokens || got.CompletionTokens != want.CompletionTokens {
		t.Fatalf("split = (%d,%d), want (%d,%d)", got.PromptTokens, got.CompletionTokens, want.PromptTokens, want.CompletionTokens)
	}
	if got.Tokens != want.Tokens || got.Model != want.Model || got.Kind != want.Kind {
		t.Fatalf("record = %+v, want %+v", got, want)
	}
}
