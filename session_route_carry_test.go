package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestSessionRoutingCarry(t *testing.T) {
	const old = "test/previous"
	fallback := orchestrator.RoutesFor("lean")[orchestrator.RoleCode].Model
	for _, tc := range []struct {
		name, command string
		routing       bool
		pin, want     string
	}{
		{"disable", "/route off", true, "", fallback},
		{"enable", "/route on", false, "", fallback},
		{"restart", "--no-route", true, "", fallback},
		{"already disabled", "/route off", false, "", old},
		{"same on restart", "--no-route", false, "", old},
		{"pinned", "/route off", true, "test/pin", "test/pin"},
		{"query", "/route", true, "", old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			deps := &orchestrator.Deps{Client: &recordModel{}, Tlog: telemetry.Open(t.TempDir() + "/trace"), Routing: tc.routing}
			deps.UseFamily("lean")
			s := &session{deps: deps, pin: orchestrator.RoleCode, opts: options{noStream: true}, model: tc.pin, carryModel: old, carryRole: orchestrator.RoleCode, carryReason: "max_steps", carry: []llm.Message{{Role: "user", Content: "previous"}}}
			if tc.command == "--no-route" {
				deps.Routing = false
				s.opts.noRoute = true
				s.restoreSettings(&sessionSettings{NoRoute: !tc.routing}, s.pin)
			} else {
				s.recordCheckpoint(0, "", "baseline")
				s.slash(tc.command)
				if s.checkpoints[0].carryModel != s.carryModel {
					t.Error("rewind would restore a stale hint")
				}
			}
			if len(s.carry) != 1 || s.carry[0].Content != "previous" {
				t.Fatal("lost carried transcript")
			}
			s.turn("continue")
			if s.lastModel != tc.want {
				t.Errorf("selected %q, want %q", s.lastModel, tc.want)
			}
		})
	}
}
