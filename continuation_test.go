package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// readerModel keeps calling read_file until the conversation contains a user
// message with agent.ContinuationNote, then answers. It records every request
// so a test can see what context the continuing worker was given.
type readerModel struct {
	mu    sync.Mutex
	n     int
	calls [][]llm.Message
}

func (m *readerModel) Chat(_ context.Context, msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, msgs)
	last := msgs[len(msgs)-1]
	if last.Role == "user" && strings.HasPrefix(last.Content, agent.ContinuationNote) {
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Finished."}}, nil
	}
	m.n++
	tc := llm.ToolCall{ID: fmt.Sprintf("c%d", m.n)}
	tc.Function.Name = "read_file"
	tc.Function.Arguments = fmt.Sprintf(`{"path":"f%d.txt"}`, m.n)
	return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
}
func (m *readerModel) ChatStream(ctx context.Context, msgs []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return m.Chat(ctx, msgs, o)
}
func (m *readerModel) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, fmt.Errorf("no embed")
}

func hasToolResult(msgs []llm.Message, id string) bool {
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID == id {
			return true
		}
	}
	return false
}

// A turn cut short by the step cap is continued with its full transcript —
// the next worker sees the tool results it already had (no re-reading) — and
// the carry survives a restart via session.json.
func TestSessionContinuesCutShortTurnWithFullContext(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &readerModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 3}}

	s.converse(context.Background(), orchestrator.RoleCode, "survey the files")
	if len(s.carry) == 0 || s.carryRole != orchestrator.RoleCode {
		t.Fatalf("cut-short turn left no carry (role %q)", s.carryRole)
	}
	st, ok := loadSession()
	if !ok || len(st.Carry) != len(s.carry) || st.CarryRole != "code" {
		t.Fatalf("carry not persisted for --continue: %d msgs, role %q", len(st.Carry), st.CarryRole)
	}

	before := len(model.calls)
	s.converse(context.Background(), orchestrator.RoleCode, "continue")
	first := model.calls[before]
	if !hasToolResult(first, "c1") || !hasToolResult(first, "c2") {
		t.Fatal("continuing turn did not receive the earlier tool results")
	}
	if len(s.carry) != 0 {
		t.Fatal("a completed turn must clear the carry")
	}
	if got := s.history[len(s.history)-2].Content; got != "continue" {
		t.Fatalf("folded user line = %q, want the raw line (no continuation note)", got)
	}
}

// A different role, or /reset, must not inherit a carried transcript.
func TestCarryIsDroppedOnRoleChange(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &readerModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 2}}
	s.converse(context.Background(), orchestrator.RoleCode, "survey")
	if len(s.carry) == 0 {
		t.Fatal("expected a carry")
	}
	before := len(model.calls)
	s.converse(context.Background(), orchestrator.RoleAsk, "what is go?")
	if hasToolResult(model.calls[before], "c1") {
		t.Fatal("an ask turn must start from the folded dialog, not the code transcript")
	}
}

func TestOneShotTranscriptRoundTrip(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_, dir := ensureRunDir("20261203-0000-x")
	model := &readerModel{}
	deps := &orchestrator.Deps{Client: model}
	ag, err := orchestrator.BuildWorker(orchestrator.RoleCode, deps, orchestrator.Options{MaxSteps: 2})
	if err != nil {
		t.Fatal(err)
	}
	res, _ := ag.Run(context.Background(), "survey")
	if res == nil || !res.Stopped {
		t.Fatal("expected a cut-short run")
	}
	if err := saveOneShotTranscript(dir, orchestrator.RoleCode, ag); err != nil {
		t.Fatal(err)
	}
	tr, err := loadOneShotTranscript("20261203-0000-x")
	if err != nil || tr.Role != "code" || !hasToolResult(tr.Messages, "c1") {
		t.Fatalf("round trip: %v %+v", err, tr.Role)
	}
	if _, err := loadOneShotTranscript("../etc"); err == nil {
		t.Fatal("path-like run ids must be rejected")
	}
}
