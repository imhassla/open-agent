package event

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestZeroNewFieldsOmitKeys verifies that a zero-valued Event does not emit the
// Phase/PromptTokens/CompletionTokens keys, keeping existing JSON byte-compatible
// for consumers that never set them.
func TestZeroNewFieldsOmitKeys(t *testing.T) {
	data, err := json.Marshal(Event{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, key := range []string{"Phase", "PromptTokens", "CompletionTokens"} {
		if strings.Contains(string(data), `"`+key+`"`) {
			t.Errorf("zero-valued Event JSON %s unexpectedly contains %q", data, key)
		}
	}
}

// TestNewFieldsRoundTrip verifies the new fields marshal when set.
func TestNewFieldsRoundTrip(t *testing.T) {
	in := Event{Kind: "llm", Phase: "critic", PromptTokens: 7, CompletionTokens: 3}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out Event
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Phase != in.Phase || out.PromptTokens != in.PromptTokens || out.CompletionTokens != in.CompletionTokens {
		t.Fatalf("round-trip mismatch: got %+v want %+v", out, in)
	}
}
