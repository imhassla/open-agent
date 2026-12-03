package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/imhassla/open-agent/internal/event"
)

// writeOversizedTrace writes a trace with two good step events around one line
// longer than jsonl.DefaultMaxLine (64 MiB). The huge line is streamed through
// a bufio.Writer in chunks so the test never holds 65 MiB in memory at once.
func writeOversizedTrace(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	bw := bufio.NewWriterSize(f, 1<<20)

	writeEvent := func(e event.Event) {
		line, merr := json.Marshal(e)
		if merr != nil {
			t.Fatal(merr)
		}
		if _, werr := bw.Write(line); werr != nil {
			t.Fatal(werr)
		}
		if werr := bw.WriteByte('\n'); werr != nil {
			t.Fatal(werr)
		}
	}

	writeEvent(event.Event{Kind: "step", Step: 1, Tokens: 10, Cost: 0.1})

	// One line of 65 MiB — past the 64 MiB default cap, so the reader drops it.
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = 'x'
	}
	for written := 0; written < 65<<20; written += len(chunk) {
		if _, werr := bw.Write(chunk); werr != nil {
			t.Fatal(werr)
		}
	}
	if werr := bw.WriteByte('\n'); werr != nil {
		t.Fatal(werr)
	}

	writeEvent(event.Event{Kind: "step", Step: 2, Tokens: 20, Cost: 0.2})

	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
}

// TestScanEventsSkippedCountsOversizedLine asserts scanEventsSkipped reports the
// oversized line the reader dropped while still aggregating the good events
// around it.
func TestScanEventsSkippedCountsOversizedLine(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a 65 MiB trace")
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	writeOversizedTrace(t, path)

	st, skipped := scanEventsSkipped(path)
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1", skipped)
	}
	if st.steps != 2 || st.tokens != 30 {
		t.Fatalf("stats = %+v, want steps=2 tokens=30", st)
	}

	// The thin wrapper must keep the same aggregation.
	if got := scanEvents(path); got.steps != 2 || got.tokens != 30 {
		t.Fatalf("scanEvents stats = %+v, want steps=2 tokens=30", got)
	}
}
