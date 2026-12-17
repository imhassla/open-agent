package main

import (
	"context"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

type sessionProviderModel struct {
	spendModel
	got []string
}

func (m *sessionProviderModel) Chat(ctx context.Context, msgs []llm.Message, opt llm.ChatOptions) (*llm.Response, error) {
	m.got = append(m.got, opt.PreferProvider)
	r, err := m.spendModel.Chat(ctx, msgs, opt)
	r.Provider = []string{"A", "B", "C", "D", "E"}[len(m.got)-1]
	return r, err
}

func TestSessionProviderContinuity(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	m := &sessionProviderModel{}
	s := &session{deps: &orchestrator.Deps{Client: m, Tlog: telemetry.Open(t.TempDir() + "/trace")}, opts: options{noStream: true}, model: llm.DeepSeekCoder}
	send := func() { s.converse(context.Background(), orchestrator.RoleCode, "inspect") }
	send()
	send()
	send()
	s.slash("/reset")
	send()
	s.model = "test/other"
	send()
	for i, want := range []string{"", "A", "B", "", ""} {
		if m.got[i] != want {
			t.Errorf("message %d: preferred %q, want %q", i+1, m.got[i], want)
		}
	}
}
