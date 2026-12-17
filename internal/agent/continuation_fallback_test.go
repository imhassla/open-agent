package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// bigArgCall builds an assistant tool call whose size hides in its arguments.
func bigArgCall(id, name string, argBytes int) llm.ToolCall {
	tc := llm.ToolCall{ID: id, Type: "function"}
	tc.Function.Name = name
	tc.Function.Arguments = `{"content":"` + strings.Repeat("x", argBytes) + `"}`
	return tc
}

// TestTranscriptFallbackUTF8AndEscaping checks that the size accounting matches
// real JSON serialization for multi-byte UTF-8 and characters that escape.
func TestTranscriptFallbackUTF8AndEscaping(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	// Each message is ~1/3 of the cap in raw bytes but escapes to more.
	chunk := strings.Repeat("é\"\\\n", 20000)
	var msgs []llm.Message
	msgs = append(msgs, llm.Message{Role: "user", Content: "keep: " + chunk})
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"echo"}`}}}},
			llm.Message{Role: "tool", ToolCallID: id, Name: "bash", Content: chunk})
	}
	got := boundedTranscriptFallback(msgs)
	if got == nil {
		t.Fatal("expected a bounded fallback")
	}
	if wireBytes(got) > MaxCarryBytes {
		t.Fatalf("wire size %d exceeds cap %d", wireBytes(got), MaxCarryBytes)
	}
	if got[0].Role != "user" || got[0].Content != "keep: "+chunk {
		t.Fatal("user message with UTF-8/escapes was not preserved verbatim")
	}
	// Verify the suffix is contiguous and ends at the newest batch.
	if got[len(got)-1].Role != "tool" || got[len(got)-1].ToolCallID != "c5" {
		t.Fatalf("newest batch missing: %+v", got[len(got)-1])
	}
}

// TestTranscriptFallbackIncompleteBatch ensures a trailing incomplete parallel
// batch is never split: the fallback starts only at a non-tool boundary and
// keeps complete batches.
func TestTranscriptFallbackIncompleteBatch(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	big := strings.Repeat("y", MaxCarryBytes/3)
	msgs := []llm.Message{
		{Role: "user", Content: "task"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{bigArgCall("old", "write_file", MaxCarryBytes)}},
		{Role: "tool", ToolCallID: "old", Content: "old"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("a"), call("b")}},
		{Role: "tool", ToolCallID: "a", Name: "read_file", Content: big},
		{Role: "tool", ToolCallID: "b", Name: "read_file", Content: big},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("c"), call("d")}},
		{Role: "tool", ToolCallID: "c", Name: "read_file", Content: "C"},
		// d unanswered: wellFormedPrefix would drop this batch before fallback.
	}
	a := &Agent{msgs: msgs, toolResultsThisSend: 3}
	got := a.Transcript()
	if got == nil {
		t.Fatal("expected fallback for the complete earlier batch")
	}
	if wireBytes(got) > MaxCarryBytes {
		t.Fatalf("wire size %d exceeds cap", wireBytes(got))
	}
	// The incomplete batch (c/d) must not appear at all.
	for _, m := range got {
		for _, tc := range m.ToolCalls {
			if tc.ID == "c" || tc.ID == "d" || tc.ID == "old" {
				t.Fatalf("incomplete batch leaked into fallback: %+v", m)
			}
		}
	}
	// The complete parallel batch a/b must be kept together.
	seenA, seenB := false, false
	for _, m := range got {
		if m.Role == "tool" && m.ToolCallID == "a" {
			seenA = true
		}
		if m.Role == "tool" && m.ToolCallID == "b" {
			seenB = true
		}
	}
	if !seenA || !seenB {
		t.Fatalf("parallel batch split: a=%v b=%v", seenA, seenB)
	}
}

// TestTranscriptFallbackDropsWhenImpossible verifies nil is returned when even
// the minimal preserved users + notice + newest batch cannot fit.
func TestTranscriptFallbackDropsWhenImpossible(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs := []llm.Message{
		{Role: "user", Content: strings.Repeat("u", MaxCarryBytes)},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("a")}},
		{Role: "tool", ToolCallID: "a", Name: "read_file", Content: "ok"},
	}
	if got := boundedTranscriptFallback(msgs); got != nil {
		t.Fatalf("expected nil when users alone exceed cap, got %d msgs", len(got))
	}
}

// TestTranscriptFallbackDisabledByEnv verifies OPEN_AGENT_NO_ELIDE=1 disables
// the fallback (Transcript returns nil rather than dropping history).
func TestTranscriptFallbackDisabledByEnv(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "1")
	a := &Agent{System: "s"}
	prior := []llm.Message{
		{Role: "user", Content: "task"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{bigArgCall("w1", "write_file", MaxCarryBytes)}},
		{Role: "tool", ToolCallID: "w1", Name: "write_file", Content: "wrote"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("recent")}},
		{Role: "tool", ToolCallID: "recent", Content: "body"},
	}
	a.LoadHistory(prior)
	a.toolResultsThisSend = 1
	if got := a.Transcript(); got != nil {
		t.Fatalf("OPEN_AGENT_NO_ELIDE=1 must drop, got %d msgs", len(got))
	}
}

// TestTranscriptFallbackDeterministic verifies repeated calls produce identical
// output (no map iteration or timing dependence).
func TestTranscriptFallbackDeterministic(t *testing.T) {
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	msgs := []llm.Message{{Role: "user", Content: "task"}}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: id, Function: llm.FunctionCall{Name: "bash", Arguments: `{"command":"x"}`}}}},
			llm.Message{Role: "tool", ToolCallID: id, Name: "bash", Content: strings.Repeat("z", 40000)})
	}
	first, _ := json.Marshal(boundedTranscriptFallback(msgs))
	if string(first) == "null" || !strings.Contains(string(first), omittedHistoryNote) {
		t.Fatal("missing notice")
	}
	for i := 0; i < 5; i++ {
		next, _ := json.Marshal(boundedTranscriptFallback(msgs))
		if string(next) != string(first) {
			t.Fatal("fallback is not deterministic")
		}
	}
}
