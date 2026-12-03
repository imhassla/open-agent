package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
)

// A capped run (--max-cost without --steps) must get the same default step
// budget as an uncapped one; it used to be hard-wired to 12 here.
func TestOneShotBudgetDefaultSteps(t *testing.T) {
	b := oneShotBudget(options{maxCostUSD: 0.05})
	if b == nil {
		t.Fatal("cost cap should produce a budget")
	}
	for i := 0; i < agent.DefaultMaxSteps; i++ {
		if !b.Step() {
			t.Fatalf("budget exhausted at step %d, want %d", i+1, agent.DefaultMaxSteps)
		}
	}
	if b.Step() {
		t.Fatalf("budget allowed more than %d steps", agent.DefaultMaxSteps)
	}
	if b := oneShotBudget(options{}); b == nil {
		t.Fatal("no ceilings → still a budget (the aux-spend ledger), never nil")
	}
	b = oneShotBudget(options{maxCostUSD: 0.05, maxSteps: 3})
	for i := 0; i < 3; i++ {
		b.Step()
	}
	if b.Step() {
		t.Fatal("explicit --steps must win over the default")
	}
}

// No ceilings → the budget is still a real (unbounded) ledger, so in-tool aux
// spend is charged somewhere instead of being dropped on the floor.
func TestOneShotBudgetUnbounded(t *testing.T) {
	b := oneShotBudget(options{})
	if b == nil {
		t.Fatal("oneShotBudget(options{}) must never be nil")
	}
	b.ChargeUsage(0, 0, 0, 1.0)
	if ex, why := b.Exhausted(); ex {
		t.Fatalf("unbounded budget exhausted after $1.00: %s", why)
	}
}
