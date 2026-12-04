package main

import (
	"io"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/screen"
)

func newTestLive(t *testing.T) (*session, *live) {
	t.Helper()
	s := &session{}
	lv := &live{s: s, wake: make(chan struct{}, 1)}
	lv.scr = screen.New(io.Discard, func() int { return 80 }, func() int { return 24 }, lv.pane)
	t.Cleanup(lv.scr.Close)
	s.live = lv
	return s, lv
}

// While a turn runs, Enter goes to the agent, Tab / slash commands to the
// queue; idle input goes to the main loop; a pending approval takes only an
// answer — a request typed at that moment is not read as "reject".
func TestLiveRouting(t *testing.T) {
	s, lv := newTestLive(t)

	lv.route(lineedit.Result{Text: "hello", Display: "hello"})
	if r := lv.next(); r.res.Text != "hello" {
		t.Fatalf("idle input: %+v", r)
	}

	s.setBusy(true)
	lv.route(lineedit.Result{Text: "use port 8080", Display: "use port 8080"})
	lv.route(lineedit.Result{Text: "then deploy", Display: "then deploy", Queued: true})
	lv.route(lineedit.Result{Text: "/cost", Display: "/cost"})
	if got := lv.takeSteer(); len(got) != 1 || got[0] != "use port 8080" {
		t.Fatalf("steer = %q", got)
	}
	if q, ok := lv.takeBackQueued(); !ok || q.Text != "/cost" {
		t.Fatalf("take back = %+v %v", q, ok)
	}

	answers, done := s.approvalInput()
	lv.route(lineedit.Result{Text: "and add tests", Display: "and add tests"})
	lv.route(lineedit.Result{Text: "a", Display: "a"})
	select {
	case in := <-answers:
		if in.text != "a" {
			t.Fatalf("answer = %q", in.text)
		}
	default:
		t.Fatal("the answer did not reach the prompt")
	}
	done()
	select {
	case in := <-answers:
		t.Fatalf("a finished prompt got another answer: %q", in.text)
	default:
	}
	if got := lv.takeSteer(); len(got) != 1 || got[0] != "and add tests" {
		t.Fatalf("a request typed at the prompt must still reach the agent: %q", got)
	}

	lv.route(lineedit.Result{Text: "late", Display: "late"})
	s.setBusy(false)
	lv.unreadSteer()
	if r := lv.next(); r.res.Text != "late" || !r.echoed {
		t.Fatalf("unread steer must run next (already echoed): %+v", r)
	}
	if r := lv.next(); r.res.Text != "then deploy" {
		t.Fatalf("queued message: %+v", r)
	}
}

func TestWordWrap(t *testing.T) {
	got := wordWrap("Explain in about 80 words what a goroutine is", 20)
	for _, r := range got {
		if screen.Width(r) > 20 {
			t.Fatalf("row too wide: %q", r)
		}
	}
	if len(got) != 3 || got[0] != "Explain in about 80" {
		t.Fatalf("wordWrap = %q", got)
	}
	if got := wordWrap(strings.Repeat("x", 25), 10); len(got) != 3 {
		t.Fatalf("long word = %q", got)
	}
}
