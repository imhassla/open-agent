package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

func TestSessionCompactionAvoidsWastedSummary(t *testing.T) {
	t.Run("reloadable bodies", func(t *testing.T) {
		d := &summarizeDoer{summary: "lossy"}
		turns := bigHistory(10)
		s := &session{deps: &orchestrator.Deps{Client: d}}
		for i, m := range turns {
			s.history = append(s.history, m)
			if i == 0 || i == 8 {
				s.history = append(s.history, llm.Message{Role: "user", Name: "skill_context", Content: strings.Repeat("r", 9000)})
			}
		}
		s.compactHistory()
		if d.calls != 0 || !reflect.DeepEqual(s.history, turns) {
			t.Fatalf("got %d summary calls and %d messages, want all %d conversational messages verbatim without a call", d.calls, len(s.history), len(turns))
		}
	})
	t.Run("no space for summary", func(t *testing.T) {
		d := &summarizeDoer{summary: "lossy"}
		s := &session{deps: &orchestrator.Deps{Client: d}, history: bigHistory(4)}
		tail := []llm.Message{{Role: "user", Content: "Stop"}, {Role: "assistant", Content: strings.Repeat("x", historyBudget-5)}}
		s.history = append(s.history, tail...)
		s.compactHistory()
		if d.calls != 0 || !reflect.DeepEqual(s.history, tail) {
			t.Fatalf("got %d calls and %d messages, want only the fully fitting final pair without a call", d.calls, len(s.history))
		}
	})
}
