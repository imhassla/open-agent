package main

import (
	"context"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

type captureSummaryInput struct {
	summarizeDoer
	input string
}

func (c *captureSummaryInput) Chat(ctx context.Context, msgs []llm.Message, opts llm.ChatOptions) (*llm.Response, error) {
	c.input = msgs[len(msgs)-1].Content
	return c.summarizeDoer.Chat(ctx, msgs, opts)
}

func TestSessionCompactionWholeTurns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pairs, size int
	}{
		{"few large messages", 2, 13000},
		{"oversized tail", 4, 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &captureSummaryInput{summarizeDoer: summarizeDoer{summary: "Earlier turns"}}
			s := &session{deps: &orchestrator.Deps{Client: d}}
			original := bigHistory(tc.pairs)
			for i := range original {
				original[i].Content += strings.Repeat("z", tc.size)
			}
			s.history = append([]llm.Message(nil), original...)
			s.compactHistory()
			if d.calls != 1 || historyChars(s.history) > historyBudget || len(s.history) < 3 {
				t.Fatalf("unexpected compaction: %d calls, %d messages", d.calls, len(s.history))
			}
			head := len(original) - len(s.history) + 1
			for i, m := range original {
				if strings.Contains(d.input, m.Content) != (i < head) {
					t.Errorf("incorrect summary boundary for message %d (%s)", i, m.Role)
				}
				if i >= head && s.history[i-head+1].Content != m.Content {
					t.Errorf("changed tail message %d", i)
				}
			}
		})
	}
}

func TestSessionCompactionWholeTurnsWithSkill(t *testing.T) {
	d := &summarizeDoer{summary: "Earlier turns"}
	s := &session{deps: &orchestrator.Deps{Client: d}, history: []llm.Message{
		{Role: "user", Content: "Review only."},
		{Role: "user", Name: "skill_context", Content: strings.Repeat("r", historyBudget)},
		{Role: "assistant", Content: "Reviewed."},
	}}
	s.compactHistory()
	if d.calls != 0 || len(s.history) != 2 || s.history[0].Content != "Review only." || s.history[1].Content != "Reviewed." {
		t.Fatal("a reloadable skill body displaced the only complete exchange")
	}
}
