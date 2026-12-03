package llm

import (
	"encoding/json"
	"testing"
)

func TestReasoningEffortInBody(t *testing.T) {
	c := &Client{}
	raw, err := c.body([]Message{{Role: "user", Content: "x"}}, ChatOptions{Model: "openai/gpt-6-luna", ReasoningEffort: "high"}, false)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if r, _ := m["reasoning"].(map[string]any); r["effort"] != "high" {
		t.Errorf("reasoning = %v, want {effort: high}", m["reasoning"])
	}
	raw, _ = c.body([]Message{{Role: "user", Content: "x"}}, ChatOptions{Model: "openai/gpt-6-luna"}, false)
	m = nil
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["reasoning"]; ok {
		t.Error("no effort set → no reasoning field (provider default)")
	}
}

func TestEffortMaxTokens(t *testing.T) {
	for _, c := range []struct {
		base   int
		effort string
		want   int
	}{{2048, "", 2048}, {2048, "low", 2048}, {2048, "medium", 8192}, {2048, "high", 16384}, {32768, "high", 32768}} {
		if got := EffortMaxTokens(c.base, c.effort); got != c.want {
			t.Errorf("EffortMaxTokens(%d, %q) = %d, want %d", c.base, c.effort, got, c.want)
		}
	}
}
