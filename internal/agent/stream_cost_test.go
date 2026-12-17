package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

func TestStreamErrorAccounting(t *testing.T) {
	usage := llm.Usage{PromptTokens: 100, CompletionTokens: 5, Cost: 0.012}
	usage.PromptTokensDetails.CachedTokens = 80
	partial := strings.Repeat("x", 4000)
	for _, tc := range []struct {
		name  string
		text  string
		usage llm.Usage
		retry bool
	}{
		{"partial EOF", partial, llm.Usage{}, false},
		{"partial EOF after context retry", partial, llm.Usage{}, true},
		{"empty stream", "", llm.Usage{}, false},
		{"usage before EOF", partial, usage, false},
		{"usage without text", "", usage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bud := budget.New(0, 0, 0, 0)
			em := &recEmitter{}
			cut := &llm.APIError{Kind: llm.ErrServer, Status: 200, Body: "stream ended before a finish reason or [DONE]"}
			a := &Agent{Streaming: true, Model: llm.DeepSeekCoder, Registry: NewRegistry(), Budget: bud, Emit: em,
				Client: &scriptDoer{fn: func(n int) (*llm.Response, error) {
					if tc.retry && n == 0 {
						return nil, &llm.APIError{Kind: llm.ErrContextLength, Status: 400}
					}
					return &llm.Response{Message: llm.Message{Role: "assistant", Content: tc.text}, Usage: tc.usage}, cut
				}},
			}
			res, err := a.Run(context.Background(), "go")
			if tc.retry {
				if err != nil || res == nil || res.StopReason != "context_length" {
					t.Fatalf("retry result=%+v err=%v", res, err)
				}
			} else if !errors.Is(err, cut) {
				t.Fatalf("expected stream error, got %v", err)
			}
			steps := em.byKindPhase("step", "")
			if tc.text == "" && tc.usage == (llm.Usage{}) {
				if len(steps) != 0 || a.TotalCost != 0 || a.TotalTokens != 0 || bud.CostUSD() != 0 || bud.Tokens() != 0 {
					t.Fatalf("charged an empty stream: %+v", steps)
				}
				return
			}
			if len(steps) != 1 || steps[0].Tokens != a.TotalTokens || steps[0].Cost != a.TotalCost || bud.Tokens() != int64(a.TotalTokens) || bud.CostUSD() <= 0 {
				t.Fatalf("agent, budget and trace disagree: cost=%v tokens=%d budget=%v/%d steps=%+v", a.TotalCost, a.TotalTokens, bud.CostUSD(), bud.Tokens(), steps)
			}
			if tc.usage.Cost > 0 {
				if a.TotalTokens != 105 || a.TotalCost != usage.Cost || bud.CostUSD() != usage.Cost || a.TotalCachedTokens != 80 || steps[0].Text != "" {
					t.Fatalf("expected reported usage, got %+v", steps[0])
				}
			} else if bud.CompletionTokens() < 1000 || !strings.Contains(steps[0].Text, "estimated") {
				t.Fatalf("expected estimate, got %+v", steps[0])
			}
		})
	}
}
