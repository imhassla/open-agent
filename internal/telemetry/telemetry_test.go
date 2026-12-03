package telemetry

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRecentSurvivesOversizedRecord guards against the old 1 MiB bufio.Scanner
// cap: a record past the cap used to truncate everything after it.
func TestRecentSurvivesOversizedRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	var b strings.Builder
	write := func(r Record) {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	write(Record{Kind: "run", Task: "first"})
	write(Record{Kind: "run", Task: strings.Repeat("x", 2<<20+512<<10)}) // 2.5 MiB
	write(Record{Kind: "run", Task: "second"})
	write(Record{Kind: "other", Task: "third"})
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	l := Open(path)
	recs, err := l.Recent(0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 4 {
		t.Fatalf("got %d records, want 4", len(recs))
	}
	if recs[0].Task != "first" || recs[2].Task != "second" || recs[3].Task != "third" {
		t.Fatalf("unexpected records: %q %q %q", recs[0].Task, recs[2].Task, recs[3].Task)
	}

	// Last-n and kind filter semantics are unchanged.
	last, err := l.Recent(2, "run")
	if err != nil {
		t.Fatal(err)
	}
	if len(last) != 2 || len(last[0].Task) < 2<<20 || last[1].Task != "second" {
		t.Fatalf("Recent(2, run) = %d records, last task %q", len(last), last[len(last)-1].Task)
	}
	only, err := l.Recent(0, "other")
	if err != nil {
		t.Fatal(err)
	}
	if len(only) != 1 || only[0].Task != "third" {
		t.Fatalf("Recent(0, other) = %+v", only)
	}
}

// TestRecentSkipsMalformedAndBlank keeps the old tolerance for junk lines.
func TestRecentSkipsMalformedAndBlank(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	good, _ := json.Marshal(Record{Kind: "run", Task: "ok"})
	data := "\nnot json\n" + string(good) + "\n"
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	recs, err := Open(path).Recent(0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Task != "ok" {
		t.Fatalf("records = %+v", recs)
	}
}

// TestRecentSkippedCountsOversizedLine writes a line past jsonl.DefaultMaxLine
// (64 MiB) between two good records and checks the skipped count is surfaced.
func TestRecentSkippedCountsOversizedLine(t *testing.T) {
	if testing.Short() {
		t.Skip("writes a >64 MiB line")
	}
	path := filepath.Join(t.TempDir(), "runs.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	writeRec := func(r Record) {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bw.Write(append(line, '\n')); err != nil {
			t.Fatal(err)
		}
	}
	writeRec(Record{Kind: "run", Task: "before"})
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	for i := 0; i < 65; i++ { // 65 MiB > 64 MiB default cap
		if _, err := bw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.WriteByte('\n'); err != nil {
		t.Fatal(err)
	}
	writeRec(Record{Kind: "run", Task: "after"})
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	recs, skipped, err := Open(path).RecentSkipped(0, "")
	if err != nil {
		t.Fatal(err)
	}
	if skipped != 1 {
		t.Fatalf("skipped = %d, want 1", skipped)
	}
	if len(recs) != 2 || recs[0].Task != "before" || recs[1].Task != "after" {
		t.Fatalf("records = %+v", recs)
	}
}
