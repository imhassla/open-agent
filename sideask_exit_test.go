package main

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

type exitingAskModel struct {
	spendModel
	started chan context.Context
	release chan struct{}
}

func (m *exitingAskModel) Chat(ctx context.Context, msgs []llm.Message, _ llm.ChatOptions) (*llm.Response, error) {
	m.started <- ctx
	if msgs[len(msgs)-1].Content == "stuck" {
		<-m.release
	} else {
		select {
		case <-ctx.Done():
		case <-m.release:
		}
	}
	return &llm.Response{Usage: llm.Usage{TotalTokens: 7, Cost: 0.002}}, context.Canceled
}

func (m *exitingAskModel) ChatStream(ctx context.Context, msgs []llm.Message, opts llm.ChatOptions, _ llm.StreamHandler) (*llm.Response, error) {
	return m.Chat(ctx, msgs, opts)
}

func TestLiveExitCancelsSideAsksAndSavesSpend(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		s, lv := newTestLive(t)
		model := &exitingAskModel{started: make(chan context.Context, 2), release: make(chan struct{})}
		defer close(model.release)
		s.deps = &orchestrator.Deps{Client: model, Tlog: telemetry.Open("t.jsonl")}
		s.render = newTestUI(discardWriter{})
		s.setBusy(true)
		for _, question := range []string{"responsive", "stuck"} {
			lv.route(lineedit.Result{Text: "/ask " + question})
		}
		synctest.Wait()
		if len(model.started) != 2 {
			t.Fatalf("started %d side questions, want two", len(model.started))
		}
		start := time.Now()
		if !s.slash("/exit") {
			t.Fatal("exit refused")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("exit waited %s for an unresponsive client", elapsed)
		}
		for i := 0; i < 2; i++ {
			if ctx := <-model.started; ctx.Err() != context.Canceled {
				t.Errorf("side call still running after exit: %v", ctx.Err())
			}
		}
		st, ok := loadSession()
		if !ok || st.Tokens != 7 || st.Cost != 0.002 || len(st.History) != 0 {
			t.Fatalf("interrupted call's usage not preserved: %+v", st)
		}
	})
}
