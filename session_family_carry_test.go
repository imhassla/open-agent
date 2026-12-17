package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestSessionFamilyCarry(t *testing.T) {
	const old = "test/cached-worker"
	for _, tc := range []struct{ name, command, pin, want string }{
		{"switch", "/family glm", "", orchestrator.RoutesFor("glm")[orchestrator.RoleCode].Model},
		{"restart", "-f glm", "", orchestrator.RoutesFor("glm")[orchestrator.RoleCode].Model},
		{"pinned", "/family glm", "test/override", "test/override"},
		{"same", "/family lean", "", old},
		{"query", "/family", "", old},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			model := &recordModel{}
			deps := &orchestrator.Deps{Client: model, Tlog: telemetry.Open(t.TempDir() + "/trace")}
			deps.UseFamily("lean")
			s := &session{deps: deps, pin: orchestrator.RoleCode, opts: options{noStream: true}, model: tc.pin, carryModel: old, carryRole: orchestrator.RoleCode, carryReason: "max_steps", carry: []llm.Message{{Role: "user", Content: "previous work"}}}
			if tc.command == "-f glm" {
				deps.UseFamily("glm")
				s.opts.family = "glm"
				s.restoreSettings(&sessionSettings{Family: "lean"}, s.pin)
			} else {
				s.recordCheckpoint(0, "", "baseline")
				s.slash(tc.command)
				if s.checkpoints[0].carryModel != s.carryModel {
					t.Fatal("rewind would restore a stale routing hint")
				}
			}
			s.turn("continue")
			if s.lastModel != tc.want {
				t.Errorf("selected %q, want %q", s.lastModel, tc.want)
			}
			if len(model.seen) > 0 {
				for _, m := range model.seen[0] {
					if m.Content == "previous work" {
						return
					}
				}
			}
			t.Fatal("lost carried transcript")
		})
	}
}
