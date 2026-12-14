package main

import (
	"context"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// recordModel answers "Done." and keeps every request's messages.
type recordModel struct {
	spendModel
	seen [][]llm.Message
}

func (d *recordModel) Chat(ctx context.Context, msgs []llm.Message, opts llm.ChatOptions) (*llm.Response, error) {
	d.seen = append(d.seen, msgs)
	return d.spendModel.Chat(ctx, msgs, opts)
}
func (d *recordModel) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return d.Chat(ctx, m, o)
}

// /ask is a side question: the model does not see the project dialog, the
// exchange is not added to it, a cut-short code turn stays resumable, and
// its spend is charged to the session.
func TestSideAskStaysOutOfTheDialog(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &recordModel{spendModel: spendModel{tokens: 10, cost: 0.001}}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}, render: newTestUI(discardWriter{}), pin: orchestrator.RoleCode}
	s.history = []llm.Message{{Role: "user", Content: "secret project dialog"}, {Role: "assistant", Content: "ok"}}
	s.carry, s.carryRole, s.carryReason = []llm.Message{{Role: "user", Content: "carried"}}, orchestrator.RoleCode, "max_steps"

	if s.slash("/ask what is a monad?") {
		t.Fatal("/ask ended the session")
	}
	if len(model.seen) == 0 {
		t.Fatal("/ask made no model call")
	}
	for _, m := range model.seen[0] {
		if strings.Contains(m.Content, "secret project dialog") || strings.Contains(m.Content, "carried") {
			t.Fatalf("/ask saw the project dialog: %q", m.Content)
		}
	}
	if len(s.history) != 2 {
		t.Fatalf("/ask was folded into the dialog: %d messages", len(s.history))
	}
	if len(s.carry) != 1 || s.carryRole != orchestrator.RoleCode {
		t.Fatal("/ask dropped the carried code turn")
	}
	if s.tokens != 10 || s.cost != 0.001 {
		t.Fatalf("/ask spend = %d tok / %f, want 10 / 0.001", s.tokens, s.cost)
	}
}

// A concurrent /ask (typed while a turn runs) books its spend at the next
// prompt, not into the running chain's cost.
func TestConcurrentSideAskSpendWaitsForPrompt(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &spendModel{tokens: 7, cost: 0.002}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}, render: newTestUI(discardWriter{})}

	s.sideAsk("btw?", true)
	if s.cost != 0 {
		t.Fatalf("concurrent /ask charged the running turn: $%f", s.cost)
	}
	s.collectSideSpend()
	if s.tokens != 7 || s.cost != 0.002 {
		t.Fatalf("collected spend = %d / %f, want 7 / 0.002", s.tokens, s.cost)
	}
}

// /research runs a research turn and folds it into the dialog (its findings
// are context for the code turns that follow).
func TestResearchSlashRunsResearchTurn(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &recordModel{spendModel: spendModel{tokens: 5, cost: 0.001}}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}, render: newTestUI(discardWriter{}), pin: orchestrator.RoleCode}

	s.slash("/research which Go version added range over func?")
	if s.lastRole != orchestrator.RoleResearch {
		t.Fatalf("last role = %q, want research", s.lastRole)
	}
	if !strings.Contains(model.seen[0][0].Content, "research agent") {
		t.Fatal("/research did not use the research prompt")
	}
	if len(s.history) != 2 || !strings.Contains(s.history[0].Content, "range over func") {
		t.Fatalf("research turn not in the dialog: %+v", s.history)
	}
	if s.pin != orchestrator.RoleCode {
		t.Fatalf("/research changed the session's mode to %q", s.pin)
	}
}
