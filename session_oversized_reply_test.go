package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSessionKeepsOversizedReply(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const request = "Review only. Do not edit."
	const tail = "last visible line\n\n(note: the user interrupted this turn before it finished)"
	reply := "first visible line\n" + strings.Repeat("界", historyBudget) + tail
	s := &session{}
	s.foldHistory(request, reply, 0)
	st, ok := loadSession()
	if !ok || len(st.History) != 2 || st.History[0].Content != request || st.History[1].Role != "assistant" || historyChars(st.History) > historyBudget {
		t.Fatalf("lost exchange or exceeded limit: %d messages, %d bytes", len(st.History), historyChars(st.History))
	}
	got := st.History[1].Content
	if !strings.HasPrefix(got, "first visible line") || !strings.Contains(got, "omitted") || !strings.HasSuffix(got, tail) || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatal("lost reply boundary, interruption marker, or UTF-8 integrity")
	}
}
