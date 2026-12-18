package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSessionKeepsOversizedRequest(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const note = "(note: the user interrupted planning before any task ran)"
	for _, reply := range []string{note, "start of reply" + strings.Repeat("界", historyBudget) + note} {
		s := &session{}
		s.foldHistory("Review only.\n"+strings.Repeat("🧪", historyBudget)+"\nDo not write.", reply, 0)
		st, ok := loadSession()
		if !ok || len(st.History) != 2 || historyChars(st.History) > historyBudget {
			t.Fatalf("saved %d messages, %d bytes", len(st.History), historyChars(st.History))
		}
		q, a := st.History[0].Content, st.History[1].Content
		if !utf8.ValidString(q+a) || strings.ContainsRune(q+a, utf8.RuneError) || !strings.HasPrefix(q, "Review only.") || !strings.HasSuffix(q, "Do not write.") || !strings.Contains(q, "omitted") {
			t.Error("lost request boundaries or split a rune")
		}
		if reply == note && a != note || !strings.HasSuffix(a, note) || reply != note && (!strings.HasPrefix(a, "start of reply") || !strings.Contains(a, "omitted")) {
			t.Error("lost response or interruption note")
		}
	}
}

func TestSessionNearLimitRequestKeepsInterruption(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const note = "(note: the user interrupted this turn before it finished)"
	const head, tail = "Inspect.", "No edits."
	for _, reply := range []string{note, "Partial result" + strings.Repeat("界", historyBudget) + note} {
		s := &session{}
		s.foldHistory(head+strings.Repeat("x", historyBudget-40-len(head)-len(tail))+tail, reply, 0)
		st, ok := loadSession()
		if !ok || len(st.History) != 2 || historyChars(st.History) > historyBudget {
			t.Fatalf("saved %d messages, %d bytes", len(st.History), historyChars(st.History))
		}
		q, a := st.History[0].Content, st.History[1].Content
		if !strings.HasPrefix(q, head) || !strings.HasSuffix(q, tail) || !strings.HasSuffix(a, note) ||
			(reply == note && a != note) || (reply != note && !strings.HasPrefix(a, "Partial result")) {
			t.Errorf("lost request or interruption marker, saved reply %.150q", a)
		}
	}
}
