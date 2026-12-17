package agent

import (
	"context"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func TestCancelToolBoundary(t *testing.T) {
	for _, steps := range []int{1, 5} {
		ctx, cancel := context.WithCancel(t.Context())
		reg := NewRegistry()
		reg.Register(Tool{Def: schema("look", "look up", obj(props{})), Handler: func(context.Context, map[string]any) (string, error) {
			cancel()
			return "incomplete output", nil
		}})
		calls := 0
		a := &Agent{Registry: reg, MaxSteps: steps, Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
			calls++
			if n == 0 {
				return reportLookup(0), nil
			}
			return nil, ctx.Err()
		}}}
		res, err := a.Run(ctx, "inspect")
		cancel()
		if err != nil || res.StopReason != "interrupted" || calls != 1 || res.Steps != 1 || res.Answer != "(interrupted before a final answer)" {
			t.Errorf("limit %d: calls=%d result=%+v err=%v", steps, calls, res, err)
		}
	}
}

func TestCancelFinalReport(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &Agent{WrapUp: true, MaxSteps: 1, Streaming: true, Registry: reportRegistry(), Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
		if n == 0 {
			return reportLookup(0), nil
		}
		cancel()
		return &llm.Response{Message: llm.Message{Content: "<think>notes</think>Partial report"}, Usage: llm.Usage{TotalTokens: 30}}, ctx.Err()
	}}}
	res, err := a.Run(ctx, "research")
	if err != nil || res.StopReason != "interrupted" || res.Answer != "Partial report" || res.TotalTokens != 130 {
		t.Fatalf("result=%+v err=%v", res, err)
	}
}
