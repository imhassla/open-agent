package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/orchestrator"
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

func TestLiveQueuedInputCannotApprove(t *testing.T) {
	s, lv := newTestLive(t)
	s.setBusy(true)
	answers, done := s.approvalInput()
	defer done()
	for _, res := range []lineedit.Result{
		{Text: "all", Queued: true},
		{Text: "a", Queued: true},
		{Images: []lineedit.Image{{}}},
	} {
		lv.route(res)
		select {
		case in := <-answers:
			t.Fatalf("queued request answered the prompt with %q", in.text)
		default:
		}
		if got, ok := lv.takeBackQueued(); !ok || got.Text != res.Text || len(got.Images) != len(res.Images) {
			t.Fatalf("lost queued request: %+v", res)
		}
	}
	lv.route(lineedit.Result{Text: "r"})
	select {
	case in := <-answers:
		if in.text != "r" {
			t.Fatalf("answer = %q", in.text)
		}
	default:
		t.Fatal("the prompt stopped waiting for a real answer")
	}
}

func TestCanceledApprovalLeavesBufferedInputUnread(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, ask := range []func(context.Context, <-chan inputLine) approval{askEditApproval, askApproval} {
		for _, text := range []string{"", "a", "all"} {
			answers := linesFrom(text)
			if got := ask(ctx, answers); got != approveReject || len(answers) != 1 {
				t.Fatalf("canceled prompt with %q returned %v, remaining answers %d", text, got, len(answers))
			}
		}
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

// Compaction between auto rounds can push a chain past --max-cost; the next
// round must get a spent budget, not an unbounded one.
func TestChainCapNeverUnbounds(t *testing.T) {
	b := oneShotBudgetFor(options{maxCostUSD: chainCap(0.05, 0.0512)}, orchestrator.RoleCode)
	b.Charge(1000, 0.01)
	if ex, _ := b.Exhausted(); !ex {
		t.Fatal("a chain past its cap got an unbounded round")
	}
	if chainCap(0, 3) != 0 {
		t.Fatal("no cap must stay no cap")
	}
}

// Messages the turn read are kept for its history; ones it did not read run
// next; a prompt waiting when input ends gets the error, not a hang.
func TestLiveSteerBookkeeping(t *testing.T) {
	s, lv := newTestLive(t)
	s.setBusy(true)
	lv.route(lineedit.Result{Text: "use port 8080", Display: "use port 8080"})
	if got := lv.takeSteer(); len(got) != 1 {
		t.Fatalf("steer = %q", got)
	}
	lv.route(lineedit.Result{Text: "and log it", Display: "and log it"})
	if heard := lv.takeHeard(); len(heard) != 1 || heard[0] != "use port 8080" {
		t.Fatalf("heard = %q", heard)
	}
	if heard := lv.takeHeard(); heard != nil {
		t.Fatalf("heard twice: %q", heard)
	}
	s.setBusy(false)
	lv.unreadSteer()
	if r := lv.next(); r.res.Text != "and log it" {
		t.Fatalf("unread steer = %q, want it queued", r.res.Text)
	}
}

func TestCarryKeepsModel(t *testing.T) {
	for reason, want := range map[string]bool{"max_steps": true, "interrupted": true, "budget": true, "timeout": true,
		"repetition": false, "no_action": false, "stuck: bash 6× identical": false, "error: 502": false} {
		if carryKeepsModel(reason) != want {
			t.Errorf("carryKeepsModel(%q) = %v", reason, !want)
		}
	}
}
