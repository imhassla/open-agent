package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestSideAskPersistsSpendWithoutFolding(t *testing.T) {
	for _, name := range []string{"idle", "concurrent"} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			deps := &orchestrator.Deps{Client: &spendModel{tokens: 7, cost: 0.002}, Tlog: telemetry.Open("t.jsonl")}
			s := &session{deps: deps, opts: options{noStream: true}, render: newTestUI(discardWriter{}),
				tokens: 30, cost: 0.25, history: []llm.Message{{Role: "user", Content: "original"}},
				carry: []llm.Message{{Role: "user", Content: "unfinished"}}, carryRole: orchestrator.RoleCode, carryReason: "max_steps"}
			if err := saveSession(s); err != nil {
				t.Fatal(err)
			}
			if name == "concurrent" {
				s.sideAsk("side question", true)
				if st, ok := loadSession(); !ok || st.Tokens != 30 || st.Cost != 0.25 {
					t.Fatal("background answer changed the running turn's saved spend")
				}
				s.collectSideSpend()
			} else {
				s.slash("/ask side question")
			}
			s.collectSideSpend() // returning to the prompt cannot charge twice
			st, ok := loadSession()
			if !ok || st.Tokens != 37 || st.Cost != 0.252 || st.Tokens != s.tokens || st.Cost != s.cost {
				t.Fatalf("saved %d / %v, session %d / %v, want 37 / 0.252", st.Tokens, st.Cost, s.tokens, s.cost)
			}
			if len(st.History) != 1 || st.History[0].Content != "original" ||
				len(st.Carry) != 1 || st.Carry[0].Content != "unfinished" || st.CarryReason != "max_steps" {
				t.Fatalf("side question changed the saved dialog: %+v", st)
			}
		})
	}
}

func TestSideSpendPreservesUnresumedDialog(t *testing.T) {
	t.Chdir(t.TempDir())
	previous := &session{history: []llm.Message{{Role: "user", Content: "previous"}}, tokens: 50}
	if err := saveSession(previous); err != nil {
		t.Fatal(err)
	}
	fresh := &session{sideTokens: 7}
	fresh.collectSideSpend()
	st, ok := loadSession()
	if !ok || st.Tokens != 50 || len(st.History) != 1 || fresh.tokens != 7 {
		t.Fatalf("fresh side question overwrote a resumable dialog: %+v", st)
	}
}
