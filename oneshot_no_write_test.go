package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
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

func TestOneShotResumeApplyReminder(t *testing.T) {
	for _, tc := range []struct {
		goal, followup string
		calls          int
	}{
		{"Inspect. Do not modify files.", "", 1},
		{"Inspect. Do not modify files.", "Now fix the bug.", 2},
		{"Fix the bug.", "", 2},
		{"Fix the bug.", "Do not modify files.", 1},
	} {
		t.Run(tc.goal+"/"+tc.followup, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("HOME", t.TempDir())
			id, dir := ensureRunDir("paused")
			data, err := json.Marshal(oneShotTranscript{Role: "code", Goal: tc.goal, Messages: []llm.Message{{Role: "user", Content: tc.goal}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "transcript.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			model := &sessionSkillModel{}
			d := &orchestrator.Deps{Client: model, Tlog: telemetry.Open("test.jsonl"), Rating: rating.Open("ratings.json")}
			runOneShot(d, orchestrator.RoleCode, tc.followup, options{resume: id, jsonOut: true, noStream: true, maxSteps: 4, maxCostUSD: 2})
			if len(model.seen) != tc.calls {
				t.Errorf("got %d requests, want %d", len(model.seen), tc.calls)
			}
		})
	}
}

func TestOneShotResumeSavedSkipApplyReminder(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	id, dir := ensureRunDir("paused")
	data, err := json.Marshal(oneShotTranscript{
		Role:              "code",
		Goal:              "Inspect the project",
		SkipApplyReminder: true,
		Messages:          []llm.Message{{Role: "user", Content: "Inspect the project"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "transcript.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	model := &sessionSkillModel{}
	d := &orchestrator.Deps{Client: model, Tlog: telemetry.Open("test.jsonl"), Rating: rating.Open("ratings.json")}
	runOneShot(d, orchestrator.RoleCode, "", options{resume: id, jsonOut: true, noStream: true, maxSteps: 4, maxCostUSD: 2})
	if len(model.seen) != 1 {
		t.Errorf("got %d requests, want 1", len(model.seen))
	}
}
