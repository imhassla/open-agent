package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
)

// fakeSearchDoer returns a canned grounded response with citations.
type fakeSearchDoer struct{ gotModel string }

func (f *fakeSearchDoer) Chat(_ context.Context, _ []llm.Message, opt llm.ChatOptions) (*llm.Response, error) {
	f.gotModel = opt.Model
	m := llm.Message{Role: "assistant", Content: "Go 1.24.0 was released on February 11, 2025."}
	m.Annotations = []llm.Annotation{{Type: "url_citation"}}
	m.Annotations[0].URLCitation.URL = "https://go.dev/doc/go1.24"
	m.Annotations[0].URLCitation.Title = "Go 1.24 Release Notes"
	return &llm.Response{Message: m}, nil
}
func (f *fakeSearchDoer) ChatStream(ctx context.Context, msgs []llm.Message, opt llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return f.Chat(ctx, msgs, opt)
}
func (f *fakeSearchDoer) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

func TestRegisterWebSearchGroundedAndCited(t *testing.T) {
	reg := CoreTools()
	f := &fakeSearchDoer{}
	RegisterWebSearch(reg, f, nil, nil, nil, "")
	tool, ok := reg.Get("web_search")
	if !ok {
		t.Fatal("web_search must be registered")
	}
	out, err := tool.Handler(context.Background(), map[string]any{"query": "when was Go 1.24 released"})
	if err != nil {
		t.Fatal(err)
	}
	if f.gotModel != llm.WebSearchModel {
		t.Errorf("web_search must use the grounded model %q, got %q", llm.WebSearchModel, f.gotModel)
	}
	if !strings.Contains(out, "February 11, 2025") {
		t.Error("answer must be included")
	}
	if !strings.Contains(out, "https://go.dev/doc/go1.24") || !strings.Contains(out, "Sources:") {
		t.Errorf("citations must be appended:\n%s", out)
	}
	// nil client → no replacement (keeps the default DDG tool, no panic).
	reg2 := CoreTools()
	RegisterWebSearch(reg2, nil, nil, nil, nil, "")
	if _, ok := reg2.Get("web_search"); !ok {
		t.Error("nil client must leave the default web_search in place")
	}
}

// A repeated query within a run is served from the cache — the model is called
// only once.
func TestWebSearchCacheDedupsQueries(t *testing.T) {
	reg := CoreTools()
	counting := &countingSearchDoer{}
	cache := NewSearchCache(time.Minute)
	RegisterWebSearch(reg, counting, cache, nil, nil, "")
	tool, _ := reg.Get("web_search")
	for i := 0; i < 3; i++ {
		if _, err := tool.Handler(context.Background(), map[string]any{"query": "  When was Go 1.24 released? "}); err != nil {
			t.Fatal(err)
		}
	}
	if counting.calls != 1 {
		t.Errorf("cache must dedup identical queries: model called %d times, want 1", counting.calls)
	}
	// A different query is a cache miss → a second call.
	tool.Handler(context.Background(), map[string]any{"query": "latest python version"})
	if counting.calls != 2 {
		t.Errorf("distinct query must miss the cache: calls=%d, want 2", counting.calls)
	}
}

type countingSearchDoer struct{ calls int }

func (c *countingSearchDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	c.calls++
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "answer"}}, nil
}
func (c *countingSearchDoer) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return c.Chat(ctx, m, o)
}
func (c *countingSearchDoer) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

// usageSearchDoer returns a canned response with a token split and cost.
type usageSearchDoer struct {
	calls int
	usage llm.Usage
}

func (u *usageSearchDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	u.calls++
	return &llm.Response{
		Message: llm.Message{Role: "assistant", Content: "answer"},
		Usage:   u.usage,
	}, nil
}
func (u *usageSearchDoer) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return u.Chat(ctx, m, o)
}
func (u *usageSearchDoer) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, nil
}

// A real Sonar call charges the run budget and emits exactly one llm/web_search
// event; a second identical query is a cache hit and adds nothing.
func TestWebSearchChargesAndEmitsOnce(t *testing.T) {
	const cost = 0.004
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	doer := &usageSearchDoer{usage: llm.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: 50, Cost: cost}}
	reg := CoreTools()
	RegisterWebSearch(reg, doer, NewSearchCache(time.Minute), bud, em, "")
	tool, _ := reg.Get("web_search")

	if _, err := tool.Handler(context.Background(), map[string]any{"query": "when was Go 1.24 released"}); err != nil {
		t.Fatal(err)
	}
	evs := em.byKindPhase("llm", "web_search")
	if len(evs) != 1 {
		t.Fatalf("llm/web_search events = %d, want 1", len(evs))
	}
	e := evs[0]
	if e.Model != llm.WebSearchModel {
		t.Errorf("event model = %q, want %q", e.Model, llm.WebSearchModel)
	}
	if e.PromptTokens != 40 || e.CompletionTokens != 10 || e.Tokens != 50 {
		t.Errorf("event tokens = %d (%d/%d), want 50 (40/10)", e.Tokens, e.PromptTokens, e.CompletionTokens)
	}
	if e.Cost != cost {
		t.Errorf("event cost = %v, want %v", e.Cost, cost)
	}
	if bud.CostUSD() != cost {
		t.Errorf("budget cost = %v, want %v", bud.CostUSD(), cost)
	}
	if bud.PromptTokens() != 40 || bud.CompletionTokens() != 10 {
		t.Errorf("budget split = %d/%d, want 40/10", bud.PromptTokens(), bud.CompletionTokens())
	}

	// Identical query → cache hit: no extra charge, no extra event.
	if _, err := tool.Handler(context.Background(), map[string]any{"query": "when was Go 1.24 released"}); err != nil {
		t.Fatal(err)
	}
	if doer.calls != 1 {
		t.Errorf("cache hit must not call the model: calls=%d, want 1", doer.calls)
	}
	if got := len(em.byKindPhase("llm", "web_search")); got != 1 {
		t.Errorf("cache hit must not emit: events=%d, want 1", got)
	}
	if bud.CostUSD() != cost {
		t.Errorf("cache hit must not charge: cost=%v, want %v", bud.CostUSD(), cost)
	}
}

// The task id passed to RegisterWebSearch is stamped on the emitted llm event so
// auxiliary web-search spend is attributable to the task that caused it.
func TestWebSearchEventCarriesTaskID(t *testing.T) {
	em := &recEmitter{}
	doer := &usageSearchDoer{usage: llm.Usage{PromptTokens: 10, TotalTokens: 10, Cost: 0.001}}
	reg := CoreTools()
	RegisterWebSearch(reg, doer, NewSearchCache(time.Minute), nil, em, "t7")
	tool, _ := reg.Get("web_search")

	if _, err := tool.Handler(context.Background(), map[string]any{"query": "go task id"}); err != nil {
		t.Fatal(err)
	}
	evs := em.byKindPhase("llm", "web_search")
	if len(evs) != 1 {
		t.Fatalf("llm/web_search events = %d, want 1", len(evs))
	}
	if evs[0].TaskID != "t7" {
		t.Errorf("event task id = %q, want %q", evs[0].TaskID, "t7")
	}
}

// A Sonar response with a non-positive total must be recorded as
// prompt+completion in the emitted event, matching the budget ledger.
func TestWebSearchNonPositiveTotalFallsBack(t *testing.T) {
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	doer := &usageSearchDoer{usage: llm.Usage{PromptTokens: 40, CompletionTokens: 10, TotalTokens: -50, Cost: 0.004}}
	reg := CoreTools()
	RegisterWebSearch(reg, doer, NewSearchCache(time.Minute), bud, em, "")
	tool, _ := reg.Get("web_search")
	if _, err := tool.Handler(context.Background(), map[string]any{"query": "go negative total"}); err != nil {
		t.Fatal(err)
	}
	evs := em.byKindPhase("llm", "web_search")
	if len(evs) != 1 {
		t.Fatalf("llm/web_search events = %d, want 1", len(evs))
	}
	if got := evs[0].Tokens; got != 50 {
		t.Errorf("event tokens = %d, want 50 (prompt+completion fallback)", got)
	}
	if got := bud.Tokens(); got != 50 {
		t.Errorf("budget tokens = %d, want 50", got)
	}
}

func TestWebSearchFailedResultsAreTracedAndRetried(t *testing.T) {
	em := &recEmitter{}
	bud := budget.New(0, 0, 0, 0)
	doer := &scriptDoer{fn: func(call int) (*llm.Response, error) {
		switch call {
		case 0:
			return nil, context.DeadlineExceeded
		case 1:
			return &llm.Response{Message: llm.Message{Content: "  "}, Usage: llm.Usage{Cost: 0.002}}, nil
		}
		return &llm.Response{Message: llm.Message{Content: "answer"}, Usage: llm.Usage{Cost: 0.003}}, nil
	}}
	a := &Agent{Registry: CoreTools(), Emit: em}
	RegisterWebSearch(a.Registry, doer, NewSearchCache(time.Minute), bud, em, "")
	for i, args := range []string{`{}`, `{"query":"q"}`, `{"query":"q"}`, `{"query":"q"}`} {
		got := a.dispatch(t.Context(), llm.ToolCall{Function: llm.FunctionCall{Name: "web_search", Arguments: args}})
		e := em.events[len(em.events)-1]
		wantErr := i < 3
		if e.Kind != "toolres" || e.Tool.Err != wantErr || strings.Contains(e.Text, " ERROR:") != wantErr || strings.HasPrefix(got.Content, "ERROR:") != wantErr {
			t.Errorf("call %d: trace %q, result %q", i, e.Text, got.Content)
		}
		if !wantErr && got.Content != "answer" {
			t.Errorf("retry got %q, want answer", got.Content)
		}
	}
	if doer.calls != 3 || bud.CostUSD() != 0.005 {
		t.Errorf("calls=%d spend=%v, want 3 calls and both responses charged", doer.calls, bud.CostUSD())
	}
}
