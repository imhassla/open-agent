package agent

import (
	"slices"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestMultilineTodosSurviveHistory(t *testing.T) {
	want := []todoItem{
		{"Run checks:\n  go test ./...\n    keep indentation", "in_progress"},
		{"Review fixture\n\nRemaining plan:\n  ☐ literal checkbox", "pending"},
		{"Finish", "pending"},
	}
	for name, m := range map[string]llm.Message{
		"tool":    {Role: "tool", Name: "todo_write", Content: renderTodos(want)},
		"summary": {Role: "user", Name: summaryWithPlan, Content: summaryPrefix + "progress\n\n" + remainingPlan(want)},
	} {
		t.Run(name, func(t *testing.T) {
			var a Agent
			a.LoadHistory([]llm.Message{m})
			if !slices.Equal(a.todos, want) {
				t.Fatalf("got %#v, want %#v", a.todos, want)
			}
		})
	}
}
