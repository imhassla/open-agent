package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
)

// Large tool arguments survive output elision. Interrupt another turn after
// loading them and verify the real save/load/continue path still works.
func TestLongSessionResume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("OPEN_AGENT_NO_ELIDE", "")
	t.Chdir(t.TempDir())
	const task = "Implement the requested change"
	const steer = agent.SteerNote + "Keep the existing API"
	prior := []llm.Message{{Role: "user", Content: task}}
	for i := range 24 {
		id := fmt.Sprintf("old%d", i)
		if i == 10 {
			prior = append(prior, llm.Message{Role: "user", Content: steer})
		}
		args, _ := json.Marshal(map[string]string{"path": "test", "content": strings.Repeat("тест\n", 3000)})
		call := llm.ToolCall{ID: id, Function: llm.FunctionCall{Name: "write_file", Arguments: string(args)}}
		prior = append(prior, llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{call}}, llm.Message{Role: "tool", ToolCallID: id, Content: "ok"})
	}
	deps := &orchestrator.Deps{Client: &readerModel{}}
	worker := func() *agent.Agent {
		a, err := orchestrator.BuildWorker(orchestrator.RoleCode, deps, orchestrator.Options{MaxSteps: 2})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := worker()
	a.LoadHistory(prior)
	r, err := a.Send(context.Background(), "check changes")
	if err != nil || r == nil || !r.Stopped {
		t.Fatalf("expected step cap: %v %v", r, err)
	}
	id, dir := ensureRunDir("test-long-session")
	if err := saveOneShotTranscript(dir, orchestrator.RoleCode, task, r.StopReason, a); err != nil {
		t.Fatal(err)
	}
	tr, err := loadOneShotTranscript(id)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(tr.Messages)
	if len(data) > agent.MaxCarryBytes || !hasToolResult(tr.Messages, "c2") || hasToolResult(tr.Messages, "old0") {
		t.Fatalf("bad saved history (%d bytes)", len(data))
	}
	var users []string
	for _, m := range tr.Messages {
		if m.Role == "user" && (m.Content == task || m.Content == steer || m.Content == "check changes") {
			users = append(users, m.Content)
		}
	}
	if strings.Join(users, "|") != task+"|"+steer+"|check changes" {
		t.Fatal("user messages lost or reordered")
	}
	next := worker()
	next.LoadHistory(tr.Messages)
	r, err = next.Send(context.Background(), agent.ContinuationNoteFor(tr.Reason)+"continue")
	if err != nil || r.Answer != "Finished." {
		t.Fatalf("resume: %v %v", r, err)
	}
}

func BenchmarkLongSession(b *testing.B) {
	b.Setenv("HOME", b.TempDir())
	b.Chdir(b.TempDir())
	const model = "test/large"
	llm.SetContextLength(model, 1000000)
	defer llm.SetContextLength(model, 0)
	prior := []llm.Message{{Role: "user", Content: strings.Repeat("очень длинный текст\n", 10000)}}
	b.ReportAllocs()
	for b.Loop() {
		a := &agent.Agent{Client: &historyModel{}, Model: model, Registry: agent.NewRegistry(), MaxSteps: 40}
		a.LoadHistory(prior)
		r, err := a.Send(context.Background(), "run")
		if err != nil || r.Steps != 40 {
			b.Fatalf("wrong run: %v %v", r, err)
		}
	}
}

type historyModel struct{ readerModel }

func (m *historyModel) Chat(ctx context.Context, msgs []llm.Message, opt llm.ChatOptions) (*llm.Response, error) {
	r, err := m.readerModel.Chat(ctx, msgs, opt)
	r.Usage.PromptTokens = 100000
	r.Message.ToolCalls[0].Function.Name = fmt.Sprintf("missing_%d", m.n)
	return r, err
}
