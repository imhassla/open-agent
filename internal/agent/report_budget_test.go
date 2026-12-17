package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// Trigger a second step after the first has already paid for a lookup.
func reportLookup(cost float64) *llm.Response {
	return &llm.Response{
		Usage: llm.Usage{TotalTokens: 100, Cost: cost},
		Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID: "c", Type: "function", Function: llm.FunctionCall{Name: "look", Arguments: "{}"},
		}}},
	}
}

func reportRegistry() *Registry {
	reg := NewRegistry()
	reg.Register(Tool{Def: schema("look", "look up", obj(props{})),
		Handler: func(context.Context, map[string]any) (string, error) { return "fact", nil }})
	return reg
}

func TestFinalReportHonorsRemainingBudget(t *testing.T) {
	for _, tc := range []struct {
		name                string
		maxSteps, maxTokens int
		cost                float64
		wantLimit           int
		wantStop            string
	}{
		{"steps and money spent", 1, 0, 0.01, 0, "max_cost"},
		{"steps and tokens spent", 1, 100, 0, 0, "max_tokens"},
		{"early reserve empty", 3, 0, 0.01, 0, "max_cost"},
		{"last step limited tokens", 1, 141, 0, 41, "max_steps"},
		{"early report limited tokens", 3, 141, 0.009, 41, "max_cost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := budget.New(0, tc.maxTokens, 0.01, 0)
			bud := parent.Child(tc.maxSteps, 0, 0, 0)
			calls, limit := 0, 0
			a := &Agent{WrapUp: true, Registry: reportRegistry(), Budget: bud, Model: llm.DeepSeekCoder,
				Client: optDoer{func(o llm.ChatOptions) (*llm.Response, error) {
					calls++
					if calls == 1 {
						return reportLookup(tc.cost), nil
					}
					limit = o.MaxTokens
					return &llm.Response{Message: llm.Message{Content: "Report"}}, nil
				}}}
			res, err := a.Run(context.Background(), "research")
			if err != nil || res.StopReason != tc.wantStop || limit != tc.wantLimit || (tc.wantLimit == 0 && calls != 1) {
				t.Fatalf("calls=%d final limit=%d want %d, result=%+v want stop %q err=%v", calls, limit, tc.wantLimit, res, tc.wantStop, err)
			}
		})
	}
}

func TestFinalReportChargesInterruptedReply(t *testing.T) {
	bud := budget.New(1, 0, 0, 0)
	a := &Agent{WrapUp: true, Streaming: true, Registry: reportRegistry(), Budget: bud, Model: llm.DeepSeekCoder,
		Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
			if n == 0 {
				return reportLookup(0), nil
			}
			return &llm.Response{Usage: llm.Usage{TotalTokens: 30, Cost: 0.003}, Message: llm.Message{Content: "partial"}}, errors.New("stream ended")
		}}}
	res, err := a.Run(context.Background(), "research")
	if err != nil || res.TotalTokens != 130 || bud.Tokens() != 130 || res.TotalCost != 0.003 || bud.CostUSD() != 0.003 {
		t.Fatalf("wrong usage: %+v err=%v budget=%d/%g", res, err, bud.Tokens(), bud.CostUSD())
	}
}
