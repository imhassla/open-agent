package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/ui"
)

func TestLiveBudgetAnswers(t *testing.T) {
	for _, tc := range []struct {
		text string
		yes  bool
	}{{" Да ", true}, {"д", true}, {"нет", false}, {"Н", false}, {"yes", true}, {"", false}, {"all", false}} {
		t.Run(tc.text, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, lv := newTestLive(t)
				s.tty = &ttyInput{}
				s.render = ui.New(ui.Options{Out: io.Discard, Err: io.Discard})
				s.carry = []llm.Message{{Role: "user", Content: "task"}}
				s.carryRole, s.carryReason, s.cost = orchestrator.RoleCode, "max_cost", 2
				s.setBusy(true)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				result := make(chan bool, 1)
				go func() { result <- s.offerMoreBudget(ctx, orchestrator.RoleCode, 0) }()
				synctest.Wait()
				lv.route(lineedit.Result{Text: "да", Queued: true})
				if q, ok := lv.takeBackQueued(); !ok || q.Text != "да" {
					t.Fatal("Tab must queue even a budget answer")
				}
				lv.route(lineedit.Result{Text: tc.text})
				synctest.Wait()
				select {
				case got := <-result:
					if got != tc.yes {
						t.Errorf("continued = %v, want %v", got, tc.yes)
					}
				default:
					t.Error("budget prompt still waiting")
				}
				if got := lv.takeSteer(); len(got) != 0 {
					t.Errorf("answer would run as a separate task: %q", got)
				}
			})
		})
	}
}

func TestLiveBudgetAnswerCannotApproveEdit(t *testing.T) {
	s, lv := newTestLive(t)
	s.setBusy(true)
	answers, done := s.approvalInput()
	defer done()
	lv.route(lineedit.Result{Text: "да"})
	select {
	case <-answers:
		t.Fatal("budget-only answer reached an approval prompt")
	default:
	}
	if got := lv.takeSteer(); len(got) != 1 || got[0] != "да" {
		t.Fatalf("lost message: %q", got)
	}
}

// A pipe smaller than the echo holds route in its first terminal write.
// The turn must already be able to collect the message at this point.
func TestLiveSteerPublishedBeforeEcho(t *testing.T) {
	s, lv := newTestLive(t)
	s.setBusy(true)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	old := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = old }()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer w.Close()
		lv.route(lineedit.Result{Text: "late", Display: strings.Repeat("abcdefgh\n", 1<<18)})
	}()
	_, err = io.ReadFull(r, make([]byte, 1))
	s.setBusy(false)
	got := lv.takeSteer()
	io.Copy(io.Discard, r)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "late" {
		t.Fatalf("turn ended during echo without seeing the message: %q", got)
	}
}
