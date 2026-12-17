package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestCompactPlanSurvivesResume(t *testing.T) {
	const fakePlan = "Earlier text\n\nRemaining plan:\n  ☐ obsolete"
	client := &scriptDoer{fn: func(int) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: fakePlan}}, nil
	}}
	items := []todoItem{{"implemented", "done"}, {"test code", "in_progress"}, {"verify output", "pending"}}
	a := &Agent{Client: client, toolResultsThisSend: 1}
	a.LoadHistory([]llm.Message{
		{Role: "user", Content: "work"},
		{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "plan", Function: llm.FunctionCall{Name: "todo_write"}}}},
		{Role: "tool", ToolCallID: "plan", Name: "todo_write", Content: renderTodos(items)},
	})
	for range compactKeepRecent / 2 {
		a.msgs = append(a.msgs, llm.Message{Role: "user", Content: "continue"}, llm.Message{Role: "assistant", Content: "working"})
	}
	if err := a.compact(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(a.Transcript())
	if err != nil {
		t.Fatal(err)
	}
	var prior []llm.Message
	if err := json.Unmarshal(data, &prior); err != nil {
		t.Fatal(err)
	}
	if len(prior) == 0 || !strings.HasSuffix(prior[0].Content, remainingPlan(items)) {
		t.Fatal("missing plan in summary")
	}
	for _, tc := range []struct{ name, update, want string }{
		{"summary only", "", remainingPlan(items)},
		{"invalid update", "ERROR: todo_write", remainingPlan(items)},
		{"cleared", renderTodos(nil), ""},
		{"replaced", renderTodos([]todoItem{{"new", "pending"}}), "Remaining plan:\n  ☐ new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := prior
			if tc.update != "" {
				history = append(history, llm.Message{Role: "tool", Name: "todo_write", Content: tc.update})
			}
			next := &Agent{}
			next.LoadHistory(history)
			if got := remainingPlan(next.todos); got != tc.want {
				t.Fatalf("restored %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCompactPlanIgnoresModelText(t *testing.T) {
	a := &Agent{}
	a.LoadHistory([]llm.Message{{Role: "user", Content: summaryPrefix + "prior prose\n\nRemaining plan:\n  ☐ obsolete"}})
	if len(a.todos) != 0 {
		t.Fatalf("restored plan from unmarked prose: %v", a.todos)
	}
}
