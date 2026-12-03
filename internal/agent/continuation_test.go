package agent

import (
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func call(id string) llm.ToolCall {
	tc := llm.ToolCall{ID: id}
	tc.Function.Name = "read_file"
	return tc
}

func TestWellFormedPrefixDropsUnansweredToolCall(t *testing.T) {
	msgs := []llm.Message{
		{Role: "user", Content: "task"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("a"), call("b")}},
		{Role: "tool", ToolCallID: "a", Content: "A"},
		{Role: "tool", ToolCallID: "b", Content: "B"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{call("c"), call("d")}},
		{Role: "tool", ToolCallID: "c", Content: "C"}, // d never answered (interrupt)
	}
	got := wellFormedPrefix(msgs)
	if len(got) != 4 {
		t.Fatalf("kept %d messages, want 4 (drop the half-answered call and its partial results)", len(got))
	}
	if all := wellFormedPrefix(msgs[:4]); len(all) != 4 {
		t.Fatalf("a well-formed transcript must be kept whole, got %d", len(all))
	}
}

func TestTranscriptSkipsSystemAndPreambleAndBoundsSize(t *testing.T) {
	a := &Agent{System: "sys", Preamble: "pre"}
	a.LoadHistory([]llm.Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}})
	if a.Transcript() != nil {
		t.Fatal("a turn that ran no tool has nothing to carry")
	}
	a.toolResultsThisSend = 1
	got := a.Transcript()
	if len(got) != 2 || got[0].Content != "q" || got[1].Content != "a" {
		t.Fatalf("Transcript = %+v, want just the dialog", got)
	}
	got[0].Content = "mutated"
	if a.msgs[2].Content != "q" {
		t.Fatal("Transcript must return a copy")
	}
	big := llm.ToolCall{ID: "w"}
	big.Function.Name = "write_file"
	big.Function.Arguments = strings.Repeat("x", MaxCarryBytes) // size hides in the arguments, not Content
	a.LoadHistory([]llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{big}}, {Role: "tool", ToolCallID: "w", Content: "ok"}})
	a.toolResultsThisSend = 1
	if a.Transcript() != nil {
		t.Fatal("an oversized transcript must not be carried")
	}
}

func TestLoadHistoryCarriesApplied(t *testing.T) {
	reg := NewRegistry()
	wt := Tool{Applies: true}
	wt.Def.Function.Name = "write_file"
	reg.Register(wt)
	a := &Agent{System: "s", Registry: reg}
	wc := llm.ToolCall{ID: "w"}
	wc.Function.Name = "write_file"
	a.LoadHistory([]llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{wc}}, {Role: "tool", Name: "write_file", ToolCallID: "w", Content: "wrote x"}})
	if !a.carriedApplied {
		t.Fatal("a successful write in the carried transcript must count as applied")
	}
	a.LoadHistory([]llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{wc}}, {Role: "tool", Name: "write_file", ToolCallID: "w", Content: "ERROR: denied"}})
	if a.carriedApplied {
		t.Fatal("a failed write must not count as applied")
	}
}
