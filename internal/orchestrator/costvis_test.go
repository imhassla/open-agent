package orchestrator

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/skills"
)

// phaseDoer answers by call type: planner (JSON object, no reviewer prompt),
// critic (reviewer system prompt) and worker (plain chat), each with distinct
// usage so a mis-attributed or dropped event shows up in the sums.
type phaseDoer struct{}

func (phaseDoer) reply(msgs []llm.Message, opt llm.ChatOptions) *llm.Response {
	sys := ""
	if len(msgs) > 0 {
		sys = msgs[0].Content
	}
	mk := func(content string, p, c int, cost float64) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: content},
			Usage: llm.Usage{PromptTokens: p, CompletionTokens: c, TotalTokens: p + c, Cost: cost}}
	}
	switch {
	case strings.Contains(sys, "strict, independent reviewer"):
		return mk(`{"pass":true,"feedback":"ok"}`, 300, 10, 0.0007)
	case opt.JSONObject:
		return mk(`{"goal":"g","tasks":[{"id":"t1","goal":"explain A","role":"ask","deps":[]},{"id":"t2","goal":"explain B","role":"ask","deps":[]},{"id":"t3","goal":"summarize","role":"ask","deps":["t1","t2"]}]}`, 900, 120, 0.0031)
	default:
		return mk("an answer", 500, 40, 0.0013)
	}
}

func (p phaseDoer) Chat(_ context.Context, m []llm.Message, o llm.ChatOptions) (*llm.Response, error) {
	return p.reply(m, o), nil
}

func (p phaseDoer) ChatStream(_ context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return p.reply(m, o), nil
}

func (phaseDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

// TestPlannedRunEventsSumToBudget: every model call of a planned run (planner,
// workers, critic) is visible as a cost-bearing event, and those events sum to
// exactly what the run budget — and so the `do` envelope — reports.
func TestPlannedRunEventsSumToBudget(t *testing.T) {
	d := testDeps(t, phaseDoer{})
	em := &collectEmitter{}
	d.Emit = em
	bud := budget.New(50, 0, 0, 0)

	p, err := MakePlanConsensusWithRequest(context.Background(), d, "explain A then summarize", skills.Request{Instructions: "explain A then summarize"}, 1, bud)
	if err != nil {
		t.Fatal(err)
	}
	cfg := RunConfig{Concurrency: 1, VerifyRetries: 1,
		Verifier: CriticVerifier{Client: d.Client, JudgeModel: "judge/model", Budget: bud, Emit: d.Emit}}
	if err := Run(context.Background(), d, p, NewBlackboard(""), bud, cfg); err != nil {
		t.Fatal(err)
	}

	var cost float64
	var prompt, completion int
	phases := map[string]int{}
	for _, e := range append(em.byKind("step"), em.byKind("llm")...) {
		cost += e.Cost
		prompt += e.PromptTokens
		completion += e.CompletionTokens
		if e.Kind == "llm" {
			phases[e.Phase]++
		}
	}
	if phases["plan"] != 1 || phases["critic"] < 1 {
		t.Fatalf("expected plan and critic llm events, got %v", phases)
	}
	if len(em.byKind("step")) < 2 {
		t.Fatalf("expected worker step events, got %d", len(em.byKind("step")))
	}
	if math.Abs(cost-bud.CostUSD()) > 1e-9 {
		t.Errorf("event cost %.6f != budget cost %.6f", cost, bud.CostUSD())
	}
	if int64(prompt) != bud.PromptTokens() || int64(completion) != bud.CompletionTokens() {
		t.Errorf("event split %d/%d != budget split %d/%d", prompt, completion, bud.PromptTokens(), bud.CompletionTokens())
	}
}
