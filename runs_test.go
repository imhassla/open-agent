package main

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/event"
)

// writeEvents marshals events as JSONL into path.
func writeEvents(t *testing.T, path string, evs ...event.Event) {
	t.Helper()
	var b strings.Builder
	for _, e := range evs {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestScanEventsSurvivesOversizedLine guards against the old bufio.Scanner
// behaviour: one line past the 1 MiB cap used to silently truncate the rest of
// the trace. Both step events must be aggregated.
func TestScanEventsSurvivesOversizedLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	huge := strings.Repeat("x", 2<<20+512<<10) // 2.5 MiB
	writeEvents(t, path,
		event.Event{Kind: "step", Step: 1, Tokens: 100, CachedTokens: 40, Cost: 0.01},
		event.Event{Kind: "step", Step: 2, Text: huge, Tokens: 200, CachedTokens: 60, Cost: 0.02},
		event.Event{Kind: "step", Step: 3, Tokens: 300, CachedTokens: 80, Cost: 0.03},
	)
	st := scanEvents(path)
	if st.steps != 3 {
		t.Fatalf("steps = %d, want 3", st.steps)
	}
	if st.tokens != 600 || st.cached != 180 {
		t.Fatalf("tokens/cached = %d/%d, want 600/180", st.tokens, st.cached)
	}
	if diff := st.cost - 0.06; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("cost = %v, want 0.06", st.cost)
	}
}

// TestScanEventsCountsBothStepsAroundGarbageLine is the same shape with a
// non-JSON oversized line in the middle (parse errors are skipped, not fatal).
func TestScanEventsCountsBothStepsAroundGarbageLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	var b strings.Builder
	first, _ := json.Marshal(event.Event{Kind: "step", Step: 1, Tokens: 10, Cost: 0.1})
	b.Write(first)
	b.WriteByte('\n')
	b.WriteString(strings.Repeat("g", 2<<20+512<<10))
	b.WriteByte('\n')
	second, _ := json.Marshal(event.Event{Kind: "step", Step: 2, Tokens: 20, Cost: 0.2})
	b.Write(second)
	b.WriteByte('\n')
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	st := scanEvents(path)
	if st.steps != 2 || st.tokens != 30 {
		t.Fatalf("stats = %+v, want steps=2 tokens=30", st)
	}
}

// TestRenderTraceStreams asserts renderTrace emits an event's line before the
// writer has produced the next one — i.e. it streams rather than slurping the
// whole trace first.
func TestRenderTraceStreams(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	done := make(chan runStats, 1)
	go func() {
		st := renderTrace(inR, outW, "trace.jsonl")
		outW.Close()
		done <- st
	}()

	line, err := json.Marshal(event.Event{Kind: "step", Step: 1, Model: "m", Tokens: 5, Cost: 0.001})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inW.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}

	// The first event's output must arrive while the writer is still blocked
	// (no further bytes, no EOF).
	got := make(chan string, 1)
	go func() {
		br := bufio.NewReader(outR)
		s, _ := br.ReadString('\n')
		got <- s
	}()
	select {
	case s := <-got:
		if !strings.Contains(s, "step 1") {
			t.Fatalf("first line = %q, want a step line", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("renderTrace did not stream the first event before EOF")
	}

	inW.Close()
	select {
	case st := <-done:
		if st.steps != 1 || st.tokens != 5 {
			t.Fatalf("stats = %+v, want steps=1 tokens=5", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("renderTrace did not finish after EOF")
	}
	io.Copy(io.Discard, outR)
}
