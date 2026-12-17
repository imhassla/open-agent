package main

import (
	"os/exec"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestFullRewindResumesInterruptedResearch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Chdir(t.TempDir())
	home := t.TempDir()
	t.Setenv("HOME", home)
	model := &recordModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, pin: orchestrator.RoleCode, opts: options{noStream: true}, cpStore: newCheckpointStore()}
	s.snapshotBaseline()

	// Before the next turn, research has an unfinished transcript with a
	// result that the folded dialog does not contain.
	s.goal, s.lastRole = "research a topic", orchestrator.RoleResearch
	s.history = []llm.Message{mkMsg("user", s.goal), mkMsg("assistant", "(interrupted)")}
	call := llm.ToolCall{ID: "search-1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "web_search", "{}"
	s.carry = []llm.Message{
		mkMsg("user", s.goal),
		{Role: "assistant", ToolCalls: []llm.ToolCall{call}},
		{Role: "tool", Name: "web_search", ToolCallID: call.ID, Content: "previous findings"},
	}
	s.carryRole, s.carryReason, s.carryModel = s.lastRole, "interrupted", llm.DeepSeekCoder
	s.checkpointTurn()
	if len(s.checkpoints) != 2 {
		t.Fatalf("missing checkpoints: %s", s.cpStore.why)
	}
	s.tokens, s.cost = 456, 0.25
	s.dropCarry()
	s.goal, s.lastRole = "another task", orchestrator.RoleCode
	for _, axis := range []string{"chat", "code"} {
		s.rewind("1 " + axis)
		if len(s.carry) != 0 {
			t.Fatalf("%s-only rewind revived tool results", axis)
		}
	}
	s.slash("/rewind 1")
	st, ok := loadSession()
	if !ok || !hasToolResult(st.Carry, call.ID) || st.CarryRole != string(orchestrator.RoleResearch) ||
		st.CarryReason != "interrupted" || st.CarryModel != llm.DeepSeekCoder {
		t.Error("full rewind did not persist interrupted research context")
	}
	if st.Tokens != 456 || st.Cost != 0.25 {
		t.Errorf("rewind altered spend: %d / %f", st.Tokens, st.Cost)
	}
	s.turn("продолжай")
	if s.lastRole != orchestrator.RoleResearch || len(model.seen) == 0 || !hasToolResult(model.seen[0], call.ID) {
		t.Fatalf("continued with role %q or lost the earlier search result", s.lastRole)
	}
}
