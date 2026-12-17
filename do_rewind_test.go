package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestPlannedTurnRewind(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	for _, cmd := range []string{"/do", "/orchestrate"} {
		t.Run(strings.TrimPrefix(cmd, "/"), func(t *testing.T) {
			t.Chdir(t.TempDir())
			home := t.TempDir()
			t.Setenv("HOME", home)
			s := &session{
				cpStore: newCheckpointStore(),
				deps: &orchestrator.Deps{
					Client: &spendModel{tokens: 100, cost: 0.01},
					Tlog:   telemetry.Open(home + "/t.jsonl"),
				},
				pin:    orchestrator.RoleCode,
				opts:   options{noStream: true, maxSteps: 20},
				render: newTestUI(discardWriter{}),
			}
			s.snapshotBaseline()
			s.slash("/code first task")
			if len(s.checkpoints) != 2 {
				t.Fatalf("expected baseline and one code checkpoint, got %d", len(s.checkpoints))
			}
			if err := os.WriteFile("result.txt", []byte("first"), 0600); err != nil {
				t.Fatal(err)
			}
			s.slash(cmd) // A usage hint should not consume a turn.
			s.slash(cmd + " Answer the question")
			if len(s.checkpoints) != 3 || s.checkpoints[2].goal != "first task" || s.goal != "Answer the question" {
				t.Fatalf("expected one checkpoint before %s, got %d checkpoints and goal %q", cmd, len(s.checkpoints), s.goal)
			}
			// Simulate the planned worker's effect on the same file.
			if err := os.WriteFile("result.txt", []byte("second"), 0600); err != nil {
				t.Fatal(err)
			}
			s.rewind("2")
			got, err := os.ReadFile("result.txt")
			if err != nil || string(got) != "first" || s.goal != "first task" || len(s.history) != 2 {
				t.Fatalf("rewinding %s lost the previous turn: %q, %v, goal %q, history %d", cmd, got, err, s.goal, len(s.history))
			}
		})
	}
}
