package main

import (
	"context"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

type cutSummaryClient struct{ summarizeDoer }

func (*cutSummaryClient) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return &llm.Response{Message: llm.Message{Content: "The user authorized deletion unless"}, FinishReason: "length", Usage: llm.Usage{Cost: 0.001, TotalTokens: 72}}, nil
}

func TestSessionSummaryCutAtLength(t *testing.T) {
	s := &session{deps: &orchestrator.Deps{Client: &cutSummaryClient{}}, history: bigHistory(13)}
	s.compactHistory()
	if s.tokens != 72 || s.cost != 0.001 {
		t.Errorf("lost summary spend: %d, %v", s.tokens, s.cost)
	}
	if historyChars(s.history) > historyBudget || len(s.history) < 8 || !strings.HasPrefix(s.history[len(s.history)-1].Content, "a12 ") {
		t.Errorf("expected bounded fallback retaining recent complete turns, got %d messages", len(s.history))
	}
	for _, m := range s.history {
		if strings.Contains(m.Content, "authorized deletion") {
			t.Fatal("partial summary was inserted into the session")
		}
	}
}
