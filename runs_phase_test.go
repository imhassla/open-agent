package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScanEventsPhaseSummary: llm events count toward the run total and the
// cost-by-phase table lists workers first, then phases by descending cost.
func TestScanEventsPhaseSummary(t *testing.T) {
	trace := strings.Join([]string{
		`{"Kind":"llm","Phase":"plan","Model":"m","Tokens":1000,"Cost":0.003}`,
		`{"Kind":"step","Model":"w","Step":1,"Tokens":500,"Cost":0.001}`,
		`{"Kind":"step","Model":"w","Step":2,"Tokens":500,"Cost":0.001}`,
		`{"Kind":"llm","Phase":"critic","Model":"j","Tokens":300,"Cost":0.0005}`,
		`{"Kind":"llm","Phase":"plan-judge","Model":"j","Tokens":300,"Cost":0.0015}`,
		`{"Kind":"tool","Text":"x"}`,
	}, "\n") + "\n"
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(trace), 0o644); err != nil {
		t.Fatal(err)
	}
	st := scanEvents(path)
	if st.steps != 2 {
		t.Errorf("steps = %d, want 2 (llm events are not worker steps)", st.steps)
	}
	if want := 0.007; st.cost < want-1e-9 || st.cost > want+1e-9 {
		t.Errorf("cost = %v, want %v", st.cost, want)
	}
	sum := st.phaseSummary()
	order := []string{"workers", "plan ", "plan-judge", "critic"}
	last := -1
	for _, name := range order {
		i := strings.Index(sum, name)
		if i < 0 || i < last {
			t.Fatalf("phase %q missing or out of order in:\n%s", name, sum)
		}
		last = i
	}
	if (runStats{}).phaseSummary() != "" {
		t.Error("empty trace should print no phase table")
	}
}
