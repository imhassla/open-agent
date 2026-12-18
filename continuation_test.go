package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
	if err := saveOneShotTranscript(dir, orchestrator.RoleCode, "survey", res.StopReason, ag); err != nil {
		t.Fatal(err)
	}
	tr, err := loadOneShotTranscript("20261203-0000-x")
	if err != nil || tr.Role != "code" || tr.Goal != "survey" || tr.Reason != res.StopReason || !hasToolResult(tr.Messages, "c1") {
		t.Fatalf("round trip: %v %+v", err, tr.Role)
	}
	if !tr.SkipApplyReminder {
		t.Fatal("lost the disabled apply reminder on resume")
	}
	if _, err := loadOneShotTranscript("../etc"); err == nil {
		t.Fatal("path-like run ids must be rejected")
	}
}

type failingModel struct{}

func (failingModel) Chat(context.Context, []llm.Message, llm.ChatOptions) (*llm.Response, error) {
	return nil, fmt.Errorf("status 402: insufficient credits")
}
func (f failingModel) ChatStream(ctx context.Context, m []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return f.Chat(ctx, m, o)
}
func (failingModel) Embed(context.Context, string, []string) ([][]float32, error) {
	return nil, fmt.Errorf("no embed")
}

// A turn that failed before any tool ran has nothing to resume: no carry, so
// the next turn is classified normally and not told "your tool calls are above".
func TestFailedTurnWithoutToolsLeavesNoCarry(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	deps := &orchestrator.Deps{Client: failingModel{}, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true}}
	s.converse(context.Background(), orchestrator.RoleCode, "fix it")
	if len(s.carry) != 0 {
		t.Fatalf("carry = %d msgs after a step-1 failure, want none", len(s.carry))
	}
}

// writerModel writes a file once, then (before the continuation) keeps reading;
// on the continuation it answers immediately. A resumed turn whose carry already
// holds the write must NOT get the "you have not written any change" nudge.
type writerModel struct {
	readerModel
	nudged bool
}

func (m *writerModel) Chat(ctx context.Context, msgs []llm.Message, o llm.ChatOptions) (*llm.Response, error) {
	for _, x := range msgs {
		if x.Role == "user" && strings.Contains(x.Content, "not written any change") {
			m.nudged = true
		}
	}
	if len(m.calls) == 0 {
		m.calls = append(m.calls, msgs)
		tc := llm.ToolCall{ID: "w1"}
		tc.Function.Name = "write_file"
		tc.Function.Arguments = `{"path":"out.txt","content":"x"}`
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
	}
	return m.readerModel.Chat(ctx, msgs, o)
}
func (m *writerModel) ChatStream(ctx context.Context, msgs []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return m.Chat(ctx, msgs, o)
}

func TestResumedTurnKeepsCarriedApply(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &writerModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	ag, err := orchestrator.BuildWorker(orchestrator.RoleCode, deps, orchestrator.Options{MaxSteps: 2, RequireApply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res, _ := ag.Run(context.Background(), "write out.txt then survey"); res == nil || !res.Stopped {
		t.Fatal("expected a cut-short run")
	}
	carry := ag.Transcript()
	ag2, err := orchestrator.BuildWorker(orchestrator.RoleCode, deps, orchestrator.Options{RequireApply: true})
	if err != nil {
		t.Fatal(err)
	}
	ag2.LoadHistory(carry)
	if _, err := ag2.Run(context.Background(), agent.ContinuationNote+"continue"); err != nil {
		t.Fatal(err)
	}
	if model.nudged {
		t.Fatal("resumed turn got an apply nudge although its carry already wrote out.txt")
	}
}

// A code turn that runs out of steps while working resumes by itself (the
// same carried transcript a typed "continue" gets) and finishes in one user
// message; a round whose calls mostly failed stops and waits instead.
func TestSessionAutoContinuesProductiveTurn(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	for i := 1; i <= 10; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%d.txt", i)), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	model := &readerModel{}
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 3, autoCont: -1}}

	s.converse(context.Background(), orchestrator.RoleCode, "survey the files")
	if len(s.carry) != 0 {
		t.Fatal("the auto-continued turn should have finished and cleared the carry")
	}
	if got := s.history[len(s.history)-1].Content; got != "Finished." {
		t.Fatalf("last answer = %q, want the continued round's answer", got)
	}
	if got := s.history[len(s.history)-2].Content; got != autoContinueLine {
		t.Fatalf("auto round recorded as %q", got)
	}
}

// With a round count (--auto-continue N) only a productive round resumes.
func TestSessionDoesNotAutoContinueFailingTurn(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	model := &readerModel{} // every read_file targets a missing file
	deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 3, autoCont: 4}}

	s.converse(context.Background(), orchestrator.RoleCode, "survey the files")
	if len(s.carry) == 0 {
		t.Fatal("an error-dominated round must stop and keep its carry for the user")
	}
	if got := s.history[len(s.history)-2].Content; got != "survey the files" {
		t.Fatalf("unexpected extra round: last user line %q", got)
	}
}

// stubbornModel never finishes: every reply reads a file that does not exist.
type stubbornModel struct{ readerModel }

func (m *stubbornModel) Chat(_ context.Context, msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	tc := llm.ToolCall{ID: fmt.Sprintf("c%d", m.n)}
	tc.Function.Name = "read_file"
	tc.Function.Arguments = fmt.Sprintf(`{"path":"missing%d.txt"}`, m.n)
	return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}}, nil
}
func (m *stubbornModel) ChatStream(ctx context.Context, msgs []llm.Message, o llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return m.Chat(ctx, msgs, o)
}

// nolim resumes even a round that mostly failed — the default waits — and
// the chain ends when the model answers.
func TestSessionNoLimitContinuesUntilAnswer(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	deps := &orchestrator.Deps{Client: &readerModel{}, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 3, autoCont: autoContinueNoLimit}}

	s.converse(context.Background(), orchestrator.RoleCode, "survey the files")
	if len(s.carry) != 0 {
		t.Fatal("the nolim chain should have run to the answer and cleared the carry")
	}
	if got := s.history[len(s.history)-1].Content; got != "Finished." {
		t.Fatalf("last answer = %q, want the final report", got)
	}
}

// A nolim chain that makes no progress stops after maxIdleRounds rounds and
// keeps its carry for the user.
func TestSessionNoLimitStopsWhenIdle(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", home)
	deps := &orchestrator.Deps{Client: &stubbornModel{}, Tlog: telemetry.Open(home + "/t.jsonl")}
	s := &session{deps: deps, opts: options{noStream: true, maxSteps: 3, autoCont: autoContinueNoLimit}}

	s.converse(context.Background(), orchestrator.RoleCode, "survey the files")
	if len(s.carry) == 0 {
		t.Fatal("an idle nolim chain must stop with its carry kept")
	}
	rounds := 0
	for _, m := range s.history {
		if m.Role == "user" && (m.Content == "survey the files" || m.Content == autoContinueLine) {
			rounds++
		}
	}
	if rounds != maxIdleRounds {
		t.Fatalf("ran %d rounds, want %d", rounds, maxIdleRounds)
	}
}

// A plain `open-agent code` session: nolim rounds, a $2 cap per message;
// --max-cost given (0 included) replaces the cap.
func TestSessionDefaults(t *testing.T) {
	s := &session{opts: options{autoCont: -1}}
	if s.autoContinueRounds() != autoContinueNoLimit || s.messageCap() != sessionMaxCost {
		t.Fatalf("defaults: rounds %d cap %v, want nolim and %v", s.autoContinueRounds(), s.messageCap(), sessionMaxCost)
	}
	s.opts.maxCostSet = true
	if s.messageCap() != 0 {
		t.Fatalf("--max-cost 0 should remove the cap, got %v", s.messageCap())
	}
	o, _, err := parseArgs([]string{"--auto-continue", "nolim", "--max-cost", "5"})
	if err != nil || o.autoCont != autoContinueNoLimit || !o.maxCostSet || o.maxCostUSD != 5 {
		t.Fatalf("parseArgs: %+v %v", o, err)
	}
}

// Off a terminal the cost-cap question is never asked (piped input would
// answer it with the next request).
func TestOfferMoreBudgetNeedsTerminal(t *testing.T) {
	s := &session{opts: options{autoCont: -1}, carry: []llm.Message{{Role: "user", Content: "x"}},
		carryRole: orchestrator.RoleCode, carryReason: "max_cost", cost: 2.5}
	if s.offerMoreBudget(context.Background(), orchestrator.RoleCode, 0) {
		t.Fatal("offered more budget without a terminal")
	}
}
