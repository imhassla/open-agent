package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestFinalAnswerUpdatesCarriedPlan(t *testing.T) {
	for _, tc := range []struct {
		name, todos, answer, want string
		steps                     int
	}{
		{"completed", `{"todos":[{"content":"test","status":"done"}]}`, `{"answer":"ready"}`, "☑ test", 1},
		{"cleared", `{"todos":[]}`, `{"answer":"ready"}`, "(todo list cleared)", 1},
		{"retry empty answer", `{"todos":[]}`, `{}`, "(todo list cleared)", 2},
		{"invalid plan", `{"todos":[42]}`, `{"answer":"ready"}`, "ERROR: todo_write", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{Registry: CoreTools(), MaxSteps: 3, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
				if n > 0 {
					return &llm.Response{Message: llm.Message{Content: "ready"}}, nil
				}
				return &llm.Response{Message: llm.Message{ToolCalls: []llm.ToolCall{
					{ID: "finish", Type: "function", Function: llm.FunctionCall{Name: "final_answer", Arguments: tc.answer}},
					{ID: "update", Type: "function", Function: llm.FunctionCall{Name: "todo_write", Arguments: tc.todos}},
				}}}, nil
			}}}
			a.LoadHistory([]llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "old", Type: "function", Function: llm.FunctionCall{Name: "todo_write", Arguments: `{"todos":["test"]}`}}}},
				{Role: "tool", Name: "todo_write", ToolCallID: "old", Content: "Plan (0/1 done):\n  ☐ test"},
			})
			res, err := a.Send(context.Background(), "finish")
			if err != nil || res.Steps != tc.steps || res.Answer != "ready" {
				t.Fatalf("result=%+v err=%v", res, err)
			}
			var output string
			for _, m := range a.msgs {
				if m.ToolCallID == "update" {
					output = m.Content
				}
			}
			if !strings.Contains(output, tc.want) {
				t.Fatalf("todo result %q, want %q", output, tc.want)
			}
			reloaded := &Agent{}
			reloaded.LoadHistory(a.Transcript())
			invalid := strings.HasPrefix(tc.want, "ERROR:")
			if !a.HasToolResults() || (len(a.ToolErrors) > 0) != invalid || (remainingPlan(a.todos) != "") != invalid || (remainingPlan(reloaded.todos) != "") != invalid {
				t.Fatalf("tool errors=%v current plan=%v restored=%v", a.ToolErrors, a.todos, reloaded.todos)
			}
		})
	}
}

// A -> B -> A is a real state transition even though A repeats. Restoring
// the transcript must also ignore a failed final update.
func TestBatchedPlanUpdatesKeepLastSuccessfulState(t *testing.T) {
	for _, sequence := range []string{"ABA", "ABA!", "ABABA!"} {
		var calls []llm.ToolCall
		for i, name := range sequence {
			args := `{"todos":["` + string(name) + `"]}`
			if name == '!' {
				args = `{"todos":[42]}`
			}
			calls = append(calls, llm.ToolCall{ID: string(rune('a' + i)), Type: "function", Function: llm.FunctionCall{Name: "todo_write", Arguments: args}})
		}
		calls = append(calls, llm.ToolCall{ID: "end", Type: "function", Function: llm.FunctionCall{Name: "final_answer", Arguments: `{"answer":"ready"}`}})
		a := &Agent{Registry: CoreTools(), MaxSteps: 1, Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
			return &llm.Response{Message: llm.Message{ToolCalls: calls}}, nil
		}}}
		res, err := a.Send(context.Background(), "update plan")
		if err != nil || res.Answer != "ready" {
			t.Fatalf("result=%+v err=%v", res, err)
		}
		reloaded := &Agent{}
		reloaded.LoadHistory(a.Transcript())
		if len(a.todos) != 1 || a.todos[0].Content != "A" || len(reloaded.todos) != 1 || reloaded.todos[0] != a.todos[0] {
			t.Errorf("updates=%s, current=%v restored=%v, want A for both", sequence, a.todos, reloaded.todos)
		}
	}
}

func TestRepeatedPlanStillStopsLoop(t *testing.T) {
	a := &Agent{Registry: CoreTools(), MaxSteps: repeatAbortCalls + 2, Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		tc := llm.ToolCall{ID: "update", Type: "function", Function: llm.FunctionCall{Name: "todo_write", Arguments: `{"todos":["test"]}`}}
		return &llm.Response{Message: llm.Message{ToolCalls: []llm.ToolCall{tc}}}, nil
	}}}
	res, err := a.Send(context.Background(), "update plan")
	if err != nil || res.Steps != repeatAbortCalls || !strings.Contains(res.StopReason, "stuck") {
		t.Fatalf("expected repeat guard to stop plan loop, result=%+v err=%v", res, err)
	}
}
