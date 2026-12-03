package coder

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// fakeConsensusDoer answers generator calls with distinct valid Go candidates and
// the judge call with a JSON pick, each carrying a fixed usage.
type fakeConsensusDoer struct {
	mu    sync.Mutex
	calls int
}

func (f *fakeConsensusDoer) Chat(_ context.Context, msgs []llm.Message, opt llm.ChatOptions) (*llm.Response, error) {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if opt.JSONObject { // judge
		return &llm.Response{
			Message: llm.Message{Role: "assistant", Content: `{"choice": 1}`},
			Usage:   llm.Usage{PromptTokens: 200, CompletionTokens: 20, TotalTokens: 220, Cost: 0.02},
		}, nil
	}
	// Distinct candidates so execRerank keeps more than one and the judge runs.
	body := strings.Repeat("// variant\n", n) + "func Add(a, b int) int { return a + b }"
	return &llm.Response{
		Message: llm.Message{Role: "assistant", Content: body},
		Usage:   llm.Usage{PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, Cost: 0.01},
	}, nil
}

func (f *fakeConsensusDoer) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return f.Chat(ctx, m, o)
}

func (f *fakeConsensusDoer) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

// SelfConsistency must report every generator call and the judge call through
// obs, and the sum of the reported costs must equal the budget's spend.
func TestSelfConsistencyObserverReportsEveryCall(t *testing.T) {
	bud := budget.New(0, 0, 0, 0)
	doer := &fakeConsensusDoer{}

	var mu sync.Mutex
	var phases []string
	var sumCost float64
	obs := func(phase, model string, u llm.Usage) {
		mu.Lock()
		defer mu.Unlock()
		phases = append(phases, phase)
		cost := u.Cost
		if cost == 0 {
			cost = llm.CostUSD(model, u.PromptTokens, u.CompletionTokens)
		}
		sumCost += cost
	}

	const n = 3
	if _, err := SelfConsistency(context.Background(), doer, []string{"gen-a", "gen-b"}, "judge-x", "add two ints", n, bud, obs); err != nil {
		t.Fatalf("SelfConsistency: %v", err)
	}

	gen, judge := 0, 0
	for _, p := range phases {
		switch p {
		case "consensus-gen":
			gen++
		case "consensus-judge":
			judge++
		default:
			t.Errorf("unexpected phase %q", p)
		}
	}
	if gen != n {
		t.Errorf("consensus-gen observations = %d, want %d", gen, n)
	}
	if judge != 1 {
		t.Errorf("consensus-judge observations = %d, want 1", judge)
	}
	if diff := sumCost - bud.CostUSD(); diff > 1e-9 || diff < -1e-9 {
		t.Errorf("sum of observed costs = %v, budget cost = %v", sumCost, bud.CostUSD())
	}
}

// A nil observer must not panic.
func TestSelfConsistencyNilObserver(t *testing.T) {
	doer := &fakeConsensusDoer{}
	if _, err := SelfConsistency(context.Background(), doer, []string{"gen-a"}, "judge-x", "add", 2, nil, nil); err != nil {
		t.Fatalf("SelfConsistency with nil observer/budget: %v", err)
	}
}
