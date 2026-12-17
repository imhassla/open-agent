package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/telemetry"
	"github.com/imhassla/open-agent/internal/ui"
)

func TestCodeSessionEditStatsAcrossRoundsAndTurns(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if err := os.WriteFile("f1.txt", []byte("text"), 0600); err != nil {
		t.Fatal(err)
	}
	const path = "trace.jsonl"
	var footer bytes.Buffer
	deps := &orchestrator.Deps{Client: &writerModel{}, Tlog: telemetry.Open("log.jsonl"), Emit: event.NewBus(event.JSONLSink(path))}
	s := &session{deps: deps, pin: orchestrator.RoleCode, render: ui.New(ui.Options{Out: io.Discard, Err: &footer}), opts: options{noStream: true, maxSteps: 2, autoCont: -1}}
	s.turn("write then inspect")
	if s.lastCode.total.calls != 3 || s.lastCode.firstEditTool != "write_file" || !strings.Contains(footer.String(), "first edit at step 1") {
		t.Fatalf("%+v %s", s.lastCode, footer.String())
	}
	footer.Reset()
	deps.Client = &spendModel{tokens: 4, cost: 0.004}
	s.turn("explain")
	if s.lastCode.total.calls != 1 || s.lastCode.firstEditTool != "" || strings.Contains(footer.String(), "first edit") {
		t.Fatalf("stale progress %+v %s", s.lastCode, footer.String())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	st := renderTrace(bytes.NewReader(data), &out, path)
	if st.steps != 4 || st.cost != s.cost || strings.Count(out.String(), "Before first explicit edit") != 1 || strings.Count(out.String(), "No successful explicit edit") != 1 {
		t.Fatalf("summary or spend mismatch: %s %+v", out.String(), st)
	}
}

func TestSessionWorkerSummary(t *testing.T) {
	var p editProgress
	for _, e := range []event.Event{
		{Kind: "step", Step: 1, Cost: 0.01, PromptTokens: 100, CachedTokens: 0},
		{Kind: "user", Text: "steer"},
		{Kind: "step", TaskID: "child", Cost: 1, PromptTokens: 200},
		{Kind: "toolres", TaskID: "child", Text: "write_file ok"},
		{Kind: "llm", Phase: "compact", Cost: 2},
		{Kind: "step", Step: 1, Cost: 0.02, PromptTokens: 900, CachedTokens: 800},
		{Kind: "toolres", Text: "edit_file ok"},
	} {
		p.observeEdit(e)
	}
	want := "Worker steps 2 · ~$0.0300 · 80% prompt cached · Before first explicit edit (edit_file) · steps 1 · ~$0.0100"
	if got := p.workerSummary(); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
