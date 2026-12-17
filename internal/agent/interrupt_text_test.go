package agent

import (
	"context"
	"io"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestInterruptedStreamPreservesText(t *testing.T) {
	for _, tc := range []struct {
		name          string
		retry         bool
		content, want string
	}{
		{"visible", false, "<think>notes</think>Partial ✓", "Partial ✓"},
		{"retry after overflow", true, "Partial ✓", "Partial ✓"},
		{"no visible text", false, "<think>notes", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a := &Agent{Streaming: true, StreamOut: io.Discard, Registry: NewRegistry(), Client: &scriptDoer{fn: func(i int) (*llm.Response, error) {
				if tc.retry && i == 0 {
					return nil, &llm.APIError{Kind: llm.ErrContextLength, Status: 400}
				}
				cancel()
				return &llm.Response{Message: llm.Message{Role: "assistant", Content: tc.content, Reasoning: "private", ToolCalls: []llm.ToolCall{{ID: "unfinished"}}}}, context.Canceled
			}}}
			res, err := a.Run(ctx, "go")
			if err != nil || res.StopReason != "interrupted" || !res.Stopped {
				t.Fatalf("result %+v err %v", res, err)
			}
			last := a.msgs[len(a.msgs)-1]
			if tc.want == "" {
				if last.Role != "user" || res.Answer != "(interrupted before a final answer)" {
					t.Fatalf("unexpected answer or history %+v %+v", res, last)
				}
				return
			}
			if res.Answer != tc.want || !res.AnswerStreamed || last.Role != "assistant" || last.Content != tc.want || len(last.ToolCalls) != 0 || last.Reasoning != "" {
				t.Fatalf("lost text or replayed partial tool: %+v %+v", res, last)
			}
		})
	}
}

func TestInterruptedStreamDuringCompaction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &Agent{msgs: compactGuardHistory(), Registry: NewRegistry(), CompactModel: "summary"}
	a.Client = optDoer{func(o llm.ChatOptions) (*llm.Response, error) {
		if o.Model != "summary" {
			return nil, &llm.APIError{Kind: llm.ErrContextLength, Status: 400}
		}
		cancel()
		return nil, context.Canceled
	}}
	res, err := a.Send(ctx, "go")
	if err != nil || !res.Stopped || res.StopReason != "interrupted" {
		t.Fatalf("result %+v err %v", res, err)
	}
}
