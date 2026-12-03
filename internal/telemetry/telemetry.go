// Package telemetry records each agent run to a JSONL log and derives
// prompt hints from recent failures (mirrors the parent agent_telemetry.py).
package telemetry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/imhassla/open-agent/internal/jsonl"
)

type Record struct {
	TS               int64    `json:"ts"`
	Kind             string   `json:"kind"`
	Task             string   `json:"task"`
	Model            string   `json:"model"`
	Steps            int      `json:"steps"`
	Tokens           int      `json:"tokens"`
	PromptTokens     int      `json:"prompt_tokens,omitempty"`
	CompletionTokens int      `json:"completion_tokens,omitempty"`
	CachedTokens     int      `json:"cached_tokens,omitempty"`
	Cost             float64  `json:"cost"`
	OK               bool     `json:"ok"`
	Err              string   `json:"err,omitempty"`
	ToolErrors       []string `json:"tool_errors,omitempty"`
}

type Log struct {
	mu   sync.Mutex
	path string
}

// Open returns a telemetry log. Empty path defaults to
// ~/.open-agent/telemetry/runs.jsonl.
func Open(path string) *Log {
	if path == "" {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, ".open-agent", "telemetry", "runs.jsonl")
	}
	return &Log{path: path}
}

// Record appends one run record as a JSON line.
func (l *Log) Record(r Record) error {
	if r.TS == 0 {
		r.TS = time.Now().Unix()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

// Recent returns up to n most-recent records, optionally filtered by kind.
// Oversized lines skipped by the reader are reported once per process on
// stderr; use RecentSkipped to observe the count programmatically.
func (l *Log) Recent(n int, kind string) ([]Record, error) {
	recs, skipped, err := l.RecentSkipped(n, kind)
	if skipped > 0 {
		skippedWarnOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "telemetry: skipped %d oversized line(s) in %s\n", skipped, l.path)
		})
	}
	return recs, err
}

// skippedWarnOnce ensures the oversized-line warning is written at most once
// per process, no matter how many times Recent is called.
var skippedWarnOnce sync.Once

// RecentSkipped is Recent but also returns the number of oversized lines the
// reader dropped.
func (l *Log) RecentSkipped(n int, kind string) ([]Record, int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()

	// When n > 0 keep only a rolling window of the last n matching records so
	// memory stays bounded regardless of how large the telemetry history is.
	var all []Record
	start := 0 // ring-buffer start, meaningful once the window has wrapped
	// Oversized records are skipped by the reader (no fixed 1 MiB ceiling);
	// blank/malformed lines are ignored as before.
	skipped, err := jsonl.ForEachLine(f, 0, func(line []byte) bool {
		var r Record
		if json.Unmarshal(line, &r) != nil {
			return true
		}
		if kind != "" && r.Kind != kind {
			return true
		}
		if n > 0 {
			if len(all) < n {
				all = append(all, r)
			} else {
				all[start] = r
				start = (start + 1) % n
			}
			return true
		}
		all = append(all, r)
		return true
	})
	if err != nil {
		return nil, skipped, err
	}
	if n > 0 && len(all) == n && start != 0 {
		// Rotate the ring buffer so records are returned oldest-first.
		ordered := make([]Record, 0, n)
		ordered = append(ordered, all[start:]...)
		ordered = append(ordered, all[:start]...)
		all = ordered
	}
	return all, skipped, nil
}
