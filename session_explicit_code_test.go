package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestExplicitCodeTurn(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pin         orchestrator.Role
		interrupted bool
		command     string
		want        orchestrator.Role
	}{
		{"ask session", orchestrator.RoleAsk, false, "/code edit file", orchestrator.RoleCode},
		{"research session", orchestrator.RoleResearch, false, "/code edit file", orchestrator.RoleCode},
		{"explicit continue", orchestrator.RoleCode, true, "/code continue", orchestrator.RoleCode},
		{"ordinary continue", orchestrator.RoleCode, true, "continue", orchestrator.RoleResearch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			model := &recordModel{}
			s := &session{pin: tc.pin, opts: options{noStream: true}, deps: &orchestrator.Deps{Client: model, Tlog: telemetry.Open(t.TempDir() + "/trace")}}
			if tc.interrupted {
				s.carry = []llm.Message{{Role: "user", Content: "research topic"}}
				s.carryRole = orchestrator.RoleResearch
				s.carryReason = "interrupted"
			}
			if tc.command == "continue" {
				s.turn(tc.command)
			} else {
				s.slash(tc.command)
			}
			if s.lastRole != tc.want || s.pin != tc.pin || len(model.seen) == 0 {
				t.Fatalf("worker=%q pin=%q requests=%d, want worker=%q pin=%q", s.lastRole, s.pin, len(model.seen), tc.want, tc.pin)
			}
			if st, ok := loadSession(); !ok || st.Settings == nil || st.Settings.Pin != string(tc.pin) {
				t.Fatal("one-shot role changed saved settings")
			}
		})
	}
}
