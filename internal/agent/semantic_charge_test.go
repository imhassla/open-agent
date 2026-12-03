package agent

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/memory"
)

// fakeEmbedUsageDoer is a fake llm.Doer that also reports provider usage, so the
// semantic_recall handler can charge and emit embedding spend.
type fakeEmbedUsageDoer struct {
	usage llm.Usage
	calls int
}

func (f *fakeEmbedUsageDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return nil, nil
}

func (f *fakeEmbedUsageDoer) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return f.Chat(ctx, m, o)
}

func (f *fakeEmbedUsageDoer) Embed(ctx context.Context, model string, input []string) ([][]float32, error) {
	v, _, err := f.EmbedUsage(ctx, model, input)
	return v, err
}

func (f *fakeEmbedUsageDoer) EmbedUsage(_ context.Context, _ string, input []string) ([][]float32, llm.Usage, error) {
	f.calls++
	out := make([][]float32, len(input))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out, f.usage, nil
}

// A semantic_recall embedding call must charge the run budget and emit a
// Kind "llm" Phase "embed" event carrying the task id and provider cost.
func TestSemanticRecallChargesEmbedding(t *testing.T) {
	mem, err := memory.Open(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Store("k1", "value one", nil); err != nil {
		t.Fatal(err)
	}
	// Pre-seed a matching-dimension vector so only the query is embedded.
	if err := mem.SetEmbedding("k1", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}

	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	client := &fakeEmbedUsageDoer{usage: llm.Usage{PromptTokens: 100, TotalTokens: 100, Cost: 0.002}}
	reg := CoreTools()
	RegisterSemanticRecall(reg, client, mem, llm.ModelEmbed, bud, em, "t1")
	tool, _ := reg.Get("semantic_recall")

	if _, err := tool.Handler(context.Background(), map[string]any{"query": "value"}); err != nil {
		t.Fatal(err)
	}

	evs := em.byKindPhase("llm", "embed")
	if len(evs) != 1 {
		t.Fatalf("llm/embed events = %d, want 1", len(evs))
	}
	if evs[0].TaskID != "t1" {
		t.Errorf("event task id = %q, want t1", evs[0].TaskID)
	}
	if evs[0].Cost != 0.002 {
		t.Errorf("event cost = %v, want 0.002", evs[0].Cost)
	}
	if got := bud.CostUSD(); got != 0.002 {
		t.Errorf("budget cost = %v, want 0.002", got)
	}
}

// An embedding response with a non-positive total must be recorded as the
// prompt count in the emitted event, matching the budget ledger.
func TestSemanticRecallNonPositiveTotalFallsBack(t *testing.T) {
	mem, err := memory.Open(filepath.Join(t.TempDir(), "memory.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mem.Store("k1", "value one", nil); err != nil {
		t.Fatal(err)
	}
	if err := mem.SetEmbedding("k1", []float32{1, 0}); err != nil {
		t.Fatal(err)
	}
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	client := &fakeEmbedUsageDoer{usage: llm.Usage{PromptTokens: 100, TotalTokens: -100, Cost: 0.002}}
	reg := CoreTools()
	RegisterSemanticRecall(reg, client, mem, llm.ModelEmbed, bud, em, "t1")
	tool, _ := reg.Get("semantic_recall")
	if _, err := tool.Handler(context.Background(), map[string]any{"query": "value"}); err != nil {
		t.Fatal(err)
	}
	evs := em.byKindPhase("llm", "embed")
	if len(evs) != 1 {
		t.Fatalf("llm/embed events = %d, want 1", len(evs))
	}
	if got := evs[0].Tokens; got != 100 {
		t.Errorf("event tokens = %d, want 100 (prompt fallback)", got)
	}
	if got := bud.Tokens(); got != 100 {
		t.Errorf("budget tokens = %d, want 100", got)
	}
}
