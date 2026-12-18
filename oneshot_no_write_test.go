package main

import (
	"testing"

	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/rating"
	"github.com/imhassla/open-agent/internal/telemetry"
)

func TestOneShotExplicitNoWrite(t *testing.T) {
	for _, tc := range []struct {
		task  string
		calls int
	}{
		{"Проверь файлы. Файлы должны остаться без изменений.", 1},
		{"Inspect the code. Do not modify files.", 1},
		{"Inspect the code.\nDO NOT EDIT ANY FILES!", 1},
		{"Implement this feature.", 2},
		{"Implement the check. Do not modify files in vendor.", 2},
		{"Print the phrase 'Do not modify files.' in a new file.", 2},
	} {
		t.Run(tc.task, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			model := &sessionSkillModel{}
			d := &orchestrator.Deps{Client: model, Tlog: telemetry.Open("test.jsonl"), Rating: rating.Open("ratings.json")}
			runOneShot(d, orchestrator.RoleCode, tc.task, options{jsonOut: true, noStream: true, maxSteps: 4, maxCostUSD: 2})
			if len(model.seen) != tc.calls {
				t.Errorf("got %d requests, want %d", len(model.seen), tc.calls)
			}
		})
	}
}
