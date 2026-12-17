package main

import (
	"context"
	"errors"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// The worker and the in-tool search use the same fake client. The search
// accounts for most of the bill and only charges the shared budget.
type sessionSearchModel struct {
	spendModel
	workers, searches int
	fail              bool
}

func (m *sessionSearchModel) Chat(_ context.Context, _ []llm.Message, opts llm.ChatOptions) (*llm.Response, error) {
	if opts.Model == llm.WebSearchModel {
		m.searches++
		return &llm.Response{Message: llm.Message{Role: "assistant", Content: "found"},
			Usage: llm.Usage{PromptTokens: 80, CompletionTokens: 20, Cost: 0.018}}, nil
	}
	m.workers++
	if m.workers == 1 {
		tc := llm.ToolCall{ID: "search", Type: "function"}
		tc.Function.Name, tc.Function.Arguments = "web_search", `{"query":"example"}`
		u := llm.Usage{PromptTokens: 8, CompletionTokens: 2, Cost: 0.002}
		u.PromptTokensDetails.CachedTokens = 5
		return &llm.Response{Message: llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{tc}}, Usage: u}, nil
	}
	if m.fail {
		return nil, errors.New("provider unavailable after paid search")
	}
	return &llm.Response{Message: llm.Message{Role: "assistant", Content: "Done."}}, nil
}

func TestSessionChargesToolSpend(t *testing.T) {
	for _, name := range []string{"success", "failure", "at cap", "side question"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			model := &sessionSearchModel{fail: name == "failure"}
			log := telemetry.Open("test.jsonl")
			s := &session{deps: &orchestrator.Deps{Client: model, Tlog: log}, pin: orchestrator.RoleCode, opts: options{noStream: true}}
			if name == "at cap" {
				s.opts.maxSteps, s.opts.autoCont = 1, 1
				s.opts.maxCostSet, s.opts.maxCostUSD = true, 0.02
			}
			if name == "side question" {
				s.slash("/ask look it up")
			} else {
				s.turn("look it up")
			}
			if model.searches != 1 || (name == "at cap" && model.workers != 1) {
				t.Errorf("worker calls %d, paid searches %d", model.workers, model.searches)
			}
			if s.cost != 0.02 || s.tokens != 110 {
				t.Errorf("session charged %d tokens, $%v, want 110 and $0.02", s.tokens, s.cost)
			}
			if st, ok := loadSession(); !ok || st.Cost != 0.02 || st.Tokens != 110 {
				t.Errorf("saved %d tokens, $%v", st.Tokens, st.Cost)
			}
			if name == "side question" {
				return
			}
			records, err := log.Recent(0, "code")
			if err != nil || len(records) != 1 {
				t.Fatalf("got %d telemetry records, want 1: %v", len(records), err)
			}
			r := records[0]
			if r.OK == model.fail || r.Steps != model.workers || r.Cost != 0.02 || r.Tokens != 110 ||
				r.CachedTokens != 5 || r.PromptTokens != 88 || r.CompletionTokens != 22 {
				t.Errorf("inconsistent telemetry: %+v", r)
			}
		})
	}
}
