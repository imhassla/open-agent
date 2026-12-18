package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// Each call succeeds, but the worker ignores the loop warning and keeps
// reading exactly the same file. End the test if a fourth round starts.
type repeatReadModel struct {
	sessionSkillModel
	resumes, calls int
}

func (m *repeatReadModel) Chat(_ context.Context, msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
	m.calls++
	if last := msgs[len(msgs)-1]; last.Role == "user" && strings.HasSuffix(last.Content, autoContinueLine) {
		m.resumes++
	}
	if m.resumes >= maxIdleRounds || m.calls > 100 {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Unexpected continuation."}}, nil
	}
	tc := llm.ToolCall{ID: fmt.Sprintf("c%d", m.calls)}
	tc.Function.Name = "read_file"
	tc.Function.Arguments = `{"path":"same.txt"}`
	return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
}

func TestSessionStopsRepeatedSuccessfulReads(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if err := os.WriteFile("same.txt", []byte("unchanged"), 0644); err != nil {
		t.Fatal(err)
	}
	m := &repeatReadModel{}
	s := &session{deps: &orchestrator.Deps{Client: m, Tlog: telemetry.Open("test.jsonl")}, opts: options{noStream: true, autoCont: -1}}
	s.converse(t.Context(), orchestrator.RoleCode, "inspect same.txt")
	if m.resumes != maxIdleRounds-1 || len(s.carry) == 0 || !strings.HasPrefix(s.carryReason, "stuck: read_file") {
		t.Fatalf("after %d calls got %d resumes and carry reason %q, want %d resumes with saved loop context", m.calls, m.resumes, s.carryReason, maxIdleRounds-1)
	}
}

func TestSessionGuardIdleProgress(t *testing.T) {
	for _, reason := range []string{"no_action", "repetition", "stuck: repeated read"} {
		s := &session{opts: options{autoCont: -1}, carry: []llm.Message{{Role: "user", Content: "inspect"}}, carryRole: orchestrator.RoleCode, idleRounds: maxIdleRounds - 1}
		r := &agent.Result{Stopped: true, StopReason: reason, Steps: 8}
		if s.shouldAutoContinue(t.Context(), orchestrator.RoleCode, r, 0, 2, 0) {
			t.Errorf("%s reset idle count without progress", reason)
		}
		r.EditsApplied = 1
		if !s.shouldAutoContinue(t.Context(), orchestrator.RoleCode, r, 0, 2, 0) || s.idleRounds != 0 {
			t.Errorf("%s ignored applied edit", reason)
		}
	}
}
