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
	if oneShotBudget(options{}) != nil {
		t.Fatal("no ceilings → nil budget (agent derives from MaxSteps)")
	}
	b = oneShotBudget(options{maxCostUSD: 0.05, maxSteps: 3})
	for i := 0; i < 3; i++ {
		b.Step()
	}
	if b.Step() {
		t.Fatal("explicit --steps must win over the default")
	}
}
