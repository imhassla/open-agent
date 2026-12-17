package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestSessionFailedContinuationRetainsCorrection(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	deps := &orchestrator.Deps{Client: &readerModel{}, Tlog: telemetry.Open("t.jsonl")}
	s := &session{deps: deps, pin: orchestrator.RoleCode, opts: options{noStream: true, maxSteps: 1}}
	s.turn("inspect the project and change the config")
	if !hasToolResult(s.carry, "c1") {
		t.Fatal("first turn did not save tool context")
	}
	const correction = "Do not change the config. Only explain what you found."
	deps.Client = failingModel{}
	s.turn(correction)
	st, ok := loadSession()
	if !ok || !hasToolResult(st.Carry, "c1") {
		t.Fatal("provider failure lost prior tool results")
	}
	model := &recordModel{}
	deps.Client = model
	s.turn("продолжай")
	if len(model.seen) == 0 {
		t.Fatal("no continuation request")
	}
	for name, messages := range map[string][]llm.Message{"saved": st.Carry, "sent": model.seen[0]} {
		count := 0
		for _, message := range messages {
			if message.Role == "user" && strings.Contains(message.Content, correction) {
				count++
			}
		}
		if count != 1 {
			t.Errorf("%s context contains correction %d times, want once", name, count)
		}
	}
}

func TestSessionNoStaleCarryAfterOversizeContinuation(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPEN_AGENT_NO_ELIDE", "1")
	model := &readerModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open("t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 1}}
	s.converse(context.Background(), orchestrator.RoleCode, "inspect the files")
	if !hasToolResult(s.carry, "c1") {
		t.Fatal("no initial carry")
	}
	// The old transcript fits. Adding one tool exchange exceeds the limit.
	data, err := json.Marshal(s.carry)
	if err != nil {
		t.Fatal(err)
	}
	s.carry[0].Content += strings.Repeat("x", agent.MaxCarryBytes-len(data)-10)
	// An interrupted turn prompts readerModel to use a tool again.
	s.carryReason = "interrupted"
	s.converse(context.Background(), orchestrator.RoleCode, "continue")
	if model.n < 2 {
		t.Fatal("expected new tool activity")
	}
	if len(s.carry) != 0 && !hasToolResult(s.carry, "c2") {
		t.Fatal("old context replaced newer tool activity that could not fit")
	}
}
