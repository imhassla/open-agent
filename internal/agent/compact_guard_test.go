package agent

import (
	"context"
	"reflect"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

func compactGuardHistory() []llm.Message {
	msgs := []llm.Message{{Role: "system", Content: "system"}, {Role: "user", Content: "preserve important details"}, {Role: "assistant", Content: "details"}}
	for range compactKeepRecent / 2 {
		msgs = append(msgs, llm.Message{Role: "user", Content: "question"}, llm.Message{Role: "assistant", Content: "answer"})
	}
	return msgs
}

func TestCompactRejectsTruncatedSummary(t *testing.T) {
	bud := budget.New(0, 0, 0, 0)
	a := &Agent{msgs: compactGuardHistory(), Client: &scriptDoer{fn: func(int) (*llm.Response, error) {
		return &llm.Response{FinishReason: "length", Message: llm.Message{Content: "incomplete"}, Usage: llm.Usage{TotalTokens: 120, Cost: 0.02}}, nil
	}}}
	err := a.compact(context.Background(), bud)
	if err == nil || !reflect.DeepEqual(a.msgs, compactGuardHistory()) {
		t.Errorf("truncated summary must leave history intact, err=%v messages=%d", err, len(a.msgs))
	}
	if a.TotalCost != 0.02 || bud.Tokens() != 120 || bud.CostUSD() != 0.02 {
		t.Fatal("rejected summary was not billed")
	}
}

func TestCompactRefreshesCompletionBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		proactive bool
		tokens    int
		cost      float64
		wantStop  string
		wantCaps  []int
	}{
		{"reactive cost exceeded", false, 0, 0.01, "max_cost", []int{2048}},
		{"proactive exact token limit", true, 120, 0, "max_tokens", []int{120}},
		{"reactive smaller retry", false, 170, 0, "", []int{170, 50}},
		{"proactive smaller request", true, 170, 0, "", []int{170, 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []int
			first := true
			a := &Agent{msgs: compactGuardHistory(), Registry: NewRegistry(), Model: "test/compact-guard", CompactModel: "summary", Budget: budget.New(5, tc.tokens, tc.cost, 0)}
			if tc.proactive {
				llm.SetContextLength(a.Model, 100000)
				defer llm.SetContextLength(a.Model, 0)
				a.lastPromptTokens = llm.ContextLength(a.Model)
			}
			a.Client = optDoer{func(o llm.ChatOptions) (*llm.Response, error) {
				if !tc.proactive && first {
					first = false
					return nil, &llm.APIError{Kind: llm.ErrContextLength, Status: 400}
				}
				got = append(got, o.MaxTokens)
				if o.Model == "summary" {
					return &llm.Response{Message: llm.Message{Content: "complete"}, Usage: llm.Usage{TotalTokens: 120, Cost: 0.02}}, nil
				}
				return &llm.Response{Message: llm.Message{Content: "finished"}}, nil
			}}
			res, err := a.Send(context.Background(), "go")
			if err != nil || res.StopReason != tc.wantStop || !reflect.DeepEqual(got, tc.wantCaps) {
				t.Fatalf("got caps %v result %+v err %v, want caps %v stop %q", got, res, err, tc.wantCaps, tc.wantStop)
			}
		})
	}
}
