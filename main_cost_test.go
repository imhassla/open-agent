package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/budget"
)

// oneShotTotals must report the shared budget's ledger when it is at least the
// worker's own numbers (aux in-tool spend is charged only to the budget), and
// fall back to the worker's numbers otherwise (the worker is the floor).
func TestOneShotTotals(t *testing.T) {
	// (i) budget charged more than the worker reported → budget wins.
	bud := budget.New(10, 0, 0, 0)
	bud.ChargeUsage(100, 50, 150, 0.01)
	ag := &agent.Agent{TotalCost: 0.004, TotalTokens: 100}
	if tok, cost := oneShotTotals(ag, bud); cost != 0.01 || tok != 150 {
		t.Errorf("budget-ledger case = (%d, %v), want (150, 0.01)", tok, cost)
	}

	// (ii) nil budget → agent values.
	if tok, cost := oneShotTotals(ag, nil); cost != 0.004 || tok != 100 {
		t.Errorf("nil budget case = (%d, %v), want (100, 0.004)", tok, cost)
	}

	// (iii) budget cost lower than agent cost → agent values (never report less
	// than the worker itself reported).
	low := budget.New(10, 0, 0, 0)
	low.ChargeUsage(0, 0, 0, 0.001)
	if tok, cost := oneShotTotals(ag, low); cost != 0.004 || tok != 100 {
		t.Errorf("budget-below-agent case = (%d, %v), want (100, 0.004)", tok, cost)
	}
}
