package agent

import (
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestDirectVisibleAnswer(t *testing.T) {
	const literal = "Close the block with </think>"
	for _, tc := range []struct {
		name, content, finish, want string
		steps                       int
	}{
		{"literal delimiter", literal, "stop", literal, 1},
		{"reasoning then literal", " <think>notes</think> " + literal, "stop", literal, 1},
		{"unfinished reasoning", "<think>notes", "stop", "done", 2},
		{"truncated reasoning", "<think>notes", "length", "done", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{Registry: NewRegistry(), MaxSteps: 4, Client: &scriptDoer{fn: func(call int) (*llm.Response, error) {
				if call == 0 {
					return &llm.Response{Message: llm.Message{Content: tc.content}, FinishReason: tc.finish}, nil
				}
				return &llm.Response{Message: llm.Message{Content: "done"}}, nil
			}}}
			r, err := a.Run(t.Context(), "explain")
			if err != nil || r.Answer != tc.want || r.Steps != tc.steps || r.Stopped {
				t.Fatalf("result=%+v, err=%v", r, err)
			}
		})
	}
}

func TestPartialUnfinishedReasoning(t *testing.T) {
	a := &Agent{sendInput: "inspect", msgs: []llm.Message{{Role: "user", Content: "inspect"}, {Role: "tool", Content: "file contents"}, {Role: "assistant", Content: "<think>unfinished"}}}
	if answer, assistant := a.bestPartialAnswer(); assistant || !strings.HasSuffix(answer, "file contents") {
		t.Fatalf("answer=%q assistant=%v", answer, assistant)
	}
}
