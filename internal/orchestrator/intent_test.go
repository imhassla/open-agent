package orchestrator

import (
	"context"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

// TestHeuristicIntent locks the zero-model prefilter: clear questions → ask, concrete
// code changes → code-edit, multi-step goals → orchestrate; ambiguous → non-confident.
func TestHeuristicIntent(t *testing.T) {
	cases := []struct {
		msg       string
		want      Intent
		confident bool
	}{
		// confident questions
		{"what does selector.go do?", IntentAsk, true},
		{"explain the relay forwarding path", IntentAsk, true},
		{"how is the cache invalidated?", IntentAsk, true},
		// confident code-edits (mutation verb + code referent)
		{"fix the off-by-one in cidr.go", IntentCodeEdit, true},
		{"add a --json flag to the scanner package", IntentCodeEdit, true},
		{"rename Foo to Bar in selector.go", IntentCodeEdit, true},
		{"implement the `Reverse` function", IntentCodeEdit, true},
		// multi-step signals only LEAN orchestrate — the model decides (a pasted
		// traceback or "…, and add a test" is usually one code turn)
		{"rewrite the scanner as a worker pool", IntentOrchestrate, false},
		{"add a socks relay and then build a port scanner", IntentOrchestrate, false},
		{"migrate the service to gRPC", IntentOrchestrate, false},
		{"1. add config 2. add db 3. add api", IntentOrchestrate, false},
		{"fix this:\npanic: boom\nmain.go:12", IntentOrchestrate, false},
		{"fix the off-by-one in sum.go, and add a test", IntentOrchestrate, false},
		// a polite request is a request, not a question
		{"can you make the script in cli.py faster?", IntentCodeEdit, true},
		{"could you please add a --verbose flag to cli.py?", IntentCodeEdit, true},
		// Russian change verbs
		{"добавь в calc.go функцию Sub", IntentCodeEdit, true},
		{"можешь исправить тест в sum_test.go?", IntentCodeEdit, true},
		// non-confident leans (verb w/o referent → code lean; vague → ask lean)
		{"add a note about the limitation", IntentCodeEdit, false},
		{"the timeout handling", IntentAsk, false},
	}
	for _, c := range cases {
		got, conf := heuristicIntent(c.msg)
		if got != c.want || conf != c.confident {
			t.Errorf("heuristicIntent(%q) = (%s, %v), want (%s, %v)", c.msg, got, conf, c.want, c.confident)
		}
	}
}

// TestClassifyIntentConfidentSkipsModel: a confident heuristic returns without any
// model call (the doer would error if called).
func TestClassifyIntentConfidentSkipsModel(t *testing.T) {
	d := &Deps{Client: errDoer{}, Family: FamilyKimi, Routes: RoutesFor(FamilyKimi)}
	if got, _ := ClassifyIntent(context.Background(), d, "fix the bug in run.go", nil); got != IntentCodeEdit {
		t.Errorf("confident code-edit should skip the model, got %s", got)
	}
}

// TestClassifyIntentFallbackParsesLabel: an ambiguous message triggers the cheap-model
// call; the returned label is parsed.
func TestClassifyIntentFallbackParsesLabel(t *testing.T) {
	d := &Deps{Client: labelDoer{"orchestrate"}, Family: FamilyKimi, Routes: RoutesFor(FamilyKimi)}
	if got, _ := ClassifyIntent(context.Background(), d, "do the thing with the stuff", nil); got != IntentOrchestrate {
		t.Errorf("fallback should parse 'orchestrate', got %s", got)
	}
	// On a model error, fall back to the heuristic lean (ask for this vague input).
	d2 := &Deps{Client: errDoer{}, Family: FamilyKimi, Routes: RoutesFor(FamilyKimi)}
	if got, _ := ClassifyIntent(context.Background(), d2, "the stuff over there", nil); got != IntentAsk {
		t.Errorf("model error should fall back to the heuristic lean (ask), got %s", got)
	}
}

type errDoer struct{}

func (errDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return nil, context.DeadlineExceeded
}
func (errDoer) ChatStream(context.Context, []llm.Message, llm.ChatOptions, llm.StreamHandler) (*llm.Response, error) {
	return nil, context.DeadlineExceeded
}
func (errDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

type labelDoer struct{ label string }

func (l labelDoer) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: l.label}}, nil
}
func (l labelDoer) ChatStream(ctx context.Context, _ []llm.Message, _ llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return l.Chat(ctx, nil, llm.ChatOptions{})
}
func (labelDoer) Embed(context.Context, string, []string) ([][]float32, error) { return nil, nil }

// An unparseable cheap-model reply must still return the lean intent AND the
// call's usage, so the REPL charges the session for the spend.
func TestClassifyIntentUnparseableReturnsUsage(t *testing.T) {
	u := llm.Usage{PromptTokens: 20, CompletionTokens: 3, TotalTokens: 23, Cost: 0.0001}
	d := &Deps{Client: usageDoer{resp: &llm.Response{Message: llm.Message{Role: "assistant", Content: "???"}, Usage: u}}, Family: FamilyKimi, Routes: RoutesFor(FamilyKimi)}
	got, usage := ClassifyIntent(context.Background(), d, "the stuff over there", nil)
	if got != IntentAsk {
		t.Errorf("unparseable reply should return the heuristic lean (ask), got %s", got)
	}
	if usage.TotalTokens == 0 || usage.Cost == 0 {
		t.Errorf("unparseable reply must still return non-zero usage, got %+v", usage)
	}
}
