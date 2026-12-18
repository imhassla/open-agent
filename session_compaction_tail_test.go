package main

import (
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

func TestSessionCompactionKeepsLatestFittingTurn(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	s := &session{deps: &orchestrator.Deps{Client: &summarizeDoer{summary: "old instructions"}}}
	s.history = []llm.Message{
		{Role: "user", Content: "modify the files"},
		{Role: "assistant", Content: "Which files?"},
	}
	const request = "Stop. No changes. Review only."
	answer := strings.Repeat("x", historyBudget-len(request)-1)
	s.foldHistory(request, answer, 0)
	st, ok := loadSession()
	if !ok || len(st.History) != 2 || st.History[0].Content != request || st.History[1].Content != answer {
		t.Fatalf("lost latest exchange during compaction, saved %d messages (%d bytes)", len(st.History), historyChars(st.History))
	}
}

func TestSessionCompactionKeepsOversizedFollowup(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	for _, oversizedReply := range []bool{false, true} {
		d := &summarizeDoer{summary: "Earlier instructions only"}
		s := &session{deps: &orchestrator.Deps{Client: d}, history: bigHistory(1)}
		request, reply := "Review only.", "Stopped."
		paste := strings.Repeat("界", historyBudget)
		if oversizedReply {
			reply = "First line\n" + paste + reply
		} else {
			request += paste + "Do not edit."
		}
		s.foldHistory(request, reply, 0)
		st, ok := loadSession()
		if !ok || len(st.History) != 2 || historyChars(st.History) > historyBudget || d.calls != 0 {
			t.Errorf("oversized reply=%v: saved %d messages, %d summary calls", oversizedReply, len(st.History), d.calls)
			continue
		}
		q, a := st.History[0].Content, st.History[1].Content
		if !strings.HasPrefix(q, "Review only.") || !strings.HasSuffix(a, "Stopped.") ||
			oversizedReply && (q != request || !strings.HasPrefix(a, "First line")) ||
			!oversizedReply && (a != reply || !strings.HasSuffix(q, "Do not edit.")) {
			t.Error("lost the latest instructions or response")
		}
	}
}

func TestSessionCompactionVisibleSummary(t *testing.T) {
	model := &summarizeDoer{summary: "<think>internal</think> carry this"}
	s := &session{deps: &orchestrator.Deps{Client: model}}
	input := []llm.Message{{Role: "user", Content: "   "}}
	if got, _, _, err := s.summarize(input); err != nil || got != "" || model.calls != 0 {
		t.Errorf("empty transcript: %q %v, %d calls", got, err, model.calls)
	}
	input[0].Content = "real request"
	if got, tokens, _, err := s.summarize(input); err != nil || got != "carry this" || tokens == 0 {
		t.Errorf("summary: %q %v, tokens %d", got, err, tokens)
	}
}
