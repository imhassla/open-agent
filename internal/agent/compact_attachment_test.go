package agent

import (
	"context"
	"reflect"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// A repeated prompt can refer to a different screenshot on each turn. Its
// text alone does not distinguish the current attachment from a previous one.
func TestCompactKeepsCurrentAttachment(t *testing.T) {
	image := func(data string) []llm.ImagePart {
		return []llm.ImagePart{{MIME: "image/png", Data: []byte(data)}}
	}
	for _, tc := range []struct {
		name    string
		prompt  string
		current []llm.ImagePart
		inTail  bool
	}{
		{"repeated prompt in middle", "check this", image("new"), false},
		{"repeated prompt in tail", "check this", image("new"), true},
		{"image only", "", image("new"), false},
		{"no attachment this time", "check this", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
				return &llm.Response{Message: llm.Message{Content: "earlier context"}}, nil
			}}, sendInput: tc.prompt}
			a.LoadHistory([]llm.Message{
				{Role: "user", Content: tc.prompt, Images: image("old")},
				{Role: "assistant", Content: "old answer"},
				{Role: "user", Content: "another request"},
				{Role: "assistant", Content: "another answer"},
			})
			a.msgs = append(a.msgs, llm.Message{Role: "user", Content: tc.prompt, Images: tc.current})
			n := compactKeepRecent / 2
			if tc.inTail {
				n--
			}
			for range n {
				a.msgs = append(a.msgs, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "c", Function: llm.FunctionCall{Name: "look", Arguments: "{}"}}}}, llm.Message{Role: "tool", ToolCallID: "c", Content: "fact"})
			}
			if err := a.compact(context.Background(), nil); err != nil {
				t.Fatal(err)
			}
			var got [][]llm.ImagePart
			for _, m := range a.msgs {
				if m.Role == "user" && m.Content == tc.prompt {
					got = append(got, m.Images)
				}
			}
			if len(got) != 1 || !reflect.DeepEqual(got[0], tc.current) {
				t.Fatalf("expected exactly one current prompt with images %v, got %v", tc.current, got)
			}
		})
	}
}
