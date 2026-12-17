package agent

import (
	"os"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestDuplicateReadPayload(t *testing.T) {
	t.Chdir(t.TempDir())
	data := "ERROR: log data\n" + strings.Repeat("line\n", 1000)
	if err := os.WriteFile("log", []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	a := &Agent{Registry: CoreTools()}
	calls := []llm.ToolCall{
		{ID: "a", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"log"}`}},
		{ID: "b", Function: llm.FunctionCall{Name: "read_file", Arguments: `{ "path": "log" }`}},
		{ID: "c", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"log","start":1,"end":1}`}},
	}
	got, alias := a.dispatchAll(t.Context(), calls)
	if !strings.Contains(got[0].Content, data) || alias[1] != 0 || got[1].ToolCallID != "b" || len(got[1].Content) > 128 || !strings.Contains(got[1].Content, "call #1") {
		t.Errorf("duplicate read returned %d bytes, alias %v", len(got[1].Content), alias)
	}
	if alias[2] != 2 || !strings.Contains(got[2].Content, "lines 1-1") {
		t.Fatalf("lost range: %q", got[2].Content)
	}
	if err := os.WriteFile("log", []byte("updated"), 0600); err != nil {
		t.Fatal(err)
	}
	next, _ := a.dispatchAll(t.Context(), calls[:2])
	if next[0].Content != "updated" || next[1].Content != "updated" {
		t.Fatalf("stale results: %v", next)
	}
	broken := []llm.ToolCall{
		{ID: "x", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"missing"}`}},
		{ID: "y", Function: llm.FunctionCall{Name: "read_file", Arguments: `{"path":"missing"}`}},
	}
	bad, _ := a.dispatchAll(t.Context(), broken)
	if !strings.HasPrefix(bad[1].Content, "ERROR:") || bad[1].Content != bad[0].Content {
		t.Fatal("lost error")
	}
}
