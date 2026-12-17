package agent

import (
	"context"
	"reflect"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestCompactVisibleSummary(t *testing.T) {
	for _, tc := range []struct{ reply, want string }{
		{" <think>private notes</think> ", ""},
		{"<think>unfinished", ""},
		{"<think>private notes</think> Done", "Done"},
		{"Fix the literal </think> delimiter", "Fix the literal </think> delimiter"},
	} {
		t.Run(tc.reply, func(t *testing.T) {
			a := &Agent{msgs: compactGuardHistory(), Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
				return &llm.Response{Message: llm.Message{Content: tc.reply}, Usage: llm.Usage{TotalTokens: 50}}, nil
			}}}
			err := a.compact(context.Background(), nil)
			if a.TotalTokens != 50 {
				t.Fatal("missing usage")
			}
			if tc.want == "" {
				if err == nil || !reflect.DeepEqual(a.msgs, compactGuardHistory()) {
					t.Errorf("reasoning alone replaced history, err=%v", err)
				}
			} else if err != nil || a.msgs[1].Content != summaryPrefix+tc.want {
				t.Errorf("unexpected summary %q, err=%v", a.msgs[1].Content, err)
			}
		})
	}
}

func TestCompactSkipsEmptyTranscript(t *testing.T) {
	a := &Agent{msgs: compactGuardHistory(), Preamble: "context", sendInput: "task", Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		t.Fatal("paid summary call when only the preserved task precedes the tail")
		return nil, nil
	}}}
	a.msgs[1] = llm.Message{Role: "user", Content: a.Preamble}
	a.msgs[2] = llm.Message{Role: "user", Content: a.sendInput}
	if err := a.compact(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}
