package main

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

type capReaderModel struct {
	readerModel
	charge float64
}

func (m *capReaderModel) Chat(ctx context.Context, msgs []llm.Message, opts llm.ChatOptions) (*llm.Response, error) {
	r, err := m.readerModel.Chat(ctx, msgs, opts)
	if len(m.calls) == 1 {
		r.Usage.Cost = m.charge
	}
	return r, err
}

// At the exact cost and step caps, a previous message's spend must not
// create a tiny positive allowance for a fresh full-prompt completion.
func TestSessionCapAfterPriorSpend(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cap, charge float64
		wantCalls   int
	}{
		{"default", 0, 2, 1},
		{"custom", 0.02, 0.02, 1},
		{"custom rounded by budget", 0.0200000001, 0.02, 1},
		{"one nanodollar left", 0, 1.999999999, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			model := &capReaderModel{charge: tc.charge}
			s := &session{pin: orchestrator.RoleCode, cost: 0.002,
				deps: &orchestrator.Deps{Client: model, Tlog: telemetry.Open("test.jsonl")},
				opts: options{maxSteps: 1, noStream: true, autoCont: -1, maxCostSet: tc.cap != 0, maxCostUSD: tc.cap}}
			s.turn("inspect the project")
			if len(model.calls) != tc.wantCalls {
				t.Fatalf("got %d requests after charging $%v, want %d", len(model.calls), tc.charge, tc.wantCalls)
			}
		})
	}
}

func TestSessionOffersBudgetAfterPriorSpend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, lv := newTestLive(t)
		s.tty = &ttyInput{}
		s.render = newTestUI(discardWriter{})
		s.carry = []llm.Message{{Role: "user", Content: "task"}}
		s.carryRole, s.carryReason, s.cost = orchestrator.RoleCode, "max_steps", 2.002
		s.setBusy(true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan bool, 1)
		go func() { result <- s.offerMoreBudget(ctx, orchestrator.RoleCode, 0.002) }()
		synctest.Wait()
		lv.route(lineedit.Result{Text: "yes"})
		synctest.Wait()
		select {
		case ok := <-result:
			if !ok {
				t.Fatal("no new allowance offered at the exact cost cap")
			}
		default:
			t.Fatal("budget prompt did not accept the answer")
		}
	})
}
