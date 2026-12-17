package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// Check the decision against the full serialized request at both sides of
// the 80% threshold, including a delta where one missing comma changes it.
func TestWindowBoundaryAfterAppend(t *testing.T) {
	const model = "test/window-boundary"
	const window = 1000000
	const billed = 10000
	llm.SetContextLength(model, window)
	defer llm.SetContextLength(model, 0)
	d := &optsDoer{fn: func(int) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: llm.Usage{PromptTokens: billed}}
	}}
	a := &Agent{Client: d, Registry: NewRegistry(), Model: model}
	if _, err := a.Send(context.Background(), "start"); err != nil {
		t.Fatal(err)
	}
	baseline, err := json.Marshal(d.got[0])
	if err != nil {
		t.Fatal(err)
	}
	for i := range 24 {
		tc := call(fmt.Sprint(i))
		tc.Function.Arguments = `{"path":"<file>&"}`
		a.msgs = append(a.msgs, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}, ReasoningDetails: json.RawMessage(`[{"test":true}]`)}, llm.Message{Role: "tool", ToolCallID: tc.ID, Content: strings.Repeat("é\n<\\", i+1) + strings.Repeat("x", i%3)})
		data, err := json.Marshal(a.msgs)
		if err != nil {
			t.Fatal(err)
		}
		edge := window*8/10 - billed - (len(data)-len(baseline))/3
		if a.nearWindow(edge) || !a.nearWindow(edge+1) {
			t.Fatalf("batch %d: growth=%d, expected edge %d", i, len(data)-len(baseline), edge)
		}
	}
}

func TestWindowHistoryChanges(t *testing.T) {
	const model = "test/window-history"
	llm.SetContextLength(model, 1000000)
	defer llm.SetContextLength(model, 0)
	for _, scenario := range []string{"reset", "reload", "poison"} {
		t.Run(scenario, func(t *testing.T) {
			d := &optsDoer{fn: func(int) *llm.Response {
				return &llm.Response{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: llm.Usage{PromptTokens: 799990}}
			}}
			a := &Agent{Client: d, Model: model, Registry: NewRegistry()}
			tc := call("1")
			a.LoadHistory([]llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{tc}},
				{Role: "tool", ToolCallID: tc.ID, Content: strings.Repeat("a", 300)},
			})
			if _, err := a.Send(context.Background(), "first"); err != nil {
				t.Fatal(err)
			}
			if !a.nearWindow(11) {
				t.Fatal("missing billed prompt")
			}
			switch scenario {
			case "reset":
				a.Reset()
			case "reload":
				a.LoadHistory([]llm.Message{{Role: "user", Content: "other session"}})
			case "poison":
				if !a.dropLastToolExchange() {
					t.Fatal("exchange missing")
				}
				if a.nearWindow(10) || !a.nearWindow(11) {
					t.Fatal("removed exchange must not count as growth")
				}
				return
			}
			if a.nearWindow(11) {
				t.Fatal("stale prompt after history replacement")
			}
		})
	}
}

func TestWindowSkillReminderReplacement(t *testing.T) {
	d := &optsDoer{}
	a := &Agent{Client: d, Model: "test/reminder", Registry: NewRegistry()}
	a.skillMemory.Sources = []skillSource{{Name: "example", Source: "example.md"}}
	d.fn = func(i int) *llm.Response {
		if i == 1 {
			want := wireBytes(d.got[1]) - wireBytes(d.got[0])
			if got := a.promptGrowth(); got != want {
				t.Errorf("growth %d, want %d", got, want)
			}
		}
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "ok"}, Usage: llm.Usage{PromptTokens: 100}}
	}
	for _, input := range []string{"first", "second"} {
		a.skillMemory.Instructions = append(a.skillMemory.Instructions, input)
		if _, err := a.Send(context.Background(), input); err != nil {
			t.Fatal(err)
		}
	}
	if len(d.got) != 2 || d.got[0][1].Name != "skill_reminder" {
		t.Fatal("missing reminder in original prompt")
	}
}
