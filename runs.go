package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/jsonl"
)

func runsDirPath() string { return filepath.Join(homeDir(), ".open-agent", "runs") }

// runMeta describes a one-shot (code/ask/research) run's directory — the
// single-worker counterpart of a do-run's plan.json.
type runMeta struct {
	Goal string `json:"goal"`
	Kind string `json:"kind"`
}

// ensureRunDir creates a fresh directory for a run id, de-duplicating with a
// numeric suffix when two runs land in the same minute with the same slug
// (otherwise their event traces silently interleave in one file).
func ensureRunDir(id string) (string, string) {
	_ = os.MkdirAll(runsDirPath(), 0o755)
	base := id
	for i := 2; ; i++ {
		dir := filepath.Join(runsDirPath(), id)
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			return id, dir
		} else if os.IsExist(err) {
			id = fmt.Sprintf("%s-%d", base, i)
			continue
		}
		// Non-IsExist error (e.g. permission denied) — print warning but return
		// the directory path anyway; callers treat traces as best-effort and
		// must not crash.
		fmt.Fprintf(os.Stderr, "warning: run dir %s: %v (trace disabled)\n", dir, err)
		return id, dir
	}
}

func loadMeta(path string) (runMeta, error) {
	var m runMeta
	data, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(data, &m)
}

type runStats struct {
	steps, tokens, cached   int
	cost                    float64
	tasksStarted, tasksDone int
}

// scanEvents aggregates a run's events.jsonl trace.
func scanEvents(path string) runStats {
	var st runStats
	f, err := os.Open(path)
	if err != nil {
		return st
	}
	defer f.Close()
	// Oversized lines are skipped by the reader (counted, not fatal) and read
	// errors are ignored: a trace is best-effort aggregation.
	_, _ = jsonl.ForEachLine(f, 0, func(line []byte) bool {
		var e event.Event
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		switch e.Kind {
		case "step":
			st.steps++
			st.tokens += e.Tokens
			st.cached += e.CachedTokens
			st.cost += e.Cost
		case "task":
			switch e.Text {
			case "start":
				st.tasksStarted++
			case "done":
				st.tasksDone++
			}
		}
		return true
	})
	return st
}

// listRuns prints recorded runs (newest first) with task count and cost/steps
// parsed from each run's event trace — read-only over artifacts `do` already writes.
func listRuns() {
	dir := runsDirPath()
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "no runs found in", dir)
		return
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	if len(ids) == 0 {
		fmt.Fprintln(os.Stderr, "no runs found in", dir)
		return
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids))) // timestamp-prefixed → newest first
	fmt.Printf("%-22s %5s %6s %10s  %s\n", "RUN", "TASKS", "STEPS", "COST", "GOAL")
	for _, id := range ids {
		rd := filepath.Join(dir, id)
		goal, ntasks := "", 0
		if p, err := loadPlan(filepath.Join(rd, "plan.json")); err == nil {
			goal, ntasks = p.Goal, len(p.Tasks)
		} else if m, merr := loadMeta(filepath.Join(rd, "meta.json")); merr == nil {
			goal, ntasks = "["+m.Kind+"] "+m.Goal, 1
		}
		st := scanEvents(filepath.Join(rd, "events.jsonl"))
		fmt.Printf("%-22s %5d %6d %10.4f  %s\n", id, ntasks, st.steps, st.cost, truncate(goal, 56))
	}
}

// replayRun re-streams a run's event trace as a readable timeline plus a summary
// with the prompt-cache hit ratio.
func replayRun(id string) {
	if id == "" {
		fmt.Fprintln(os.Stderr, "usage: open-agent replay <run-id>  (see: open-agent runs)")
		os.Exit(1)
	}
	rd := filepath.Join(runsDirPath(), id)
	if p, err := loadPlan(filepath.Join(rd, "plan.json")); err == nil {
		fmt.Printf("run %s — %d tasks\ngoal: %s\n\n", id, len(p.Tasks), p.Goal)
	} else if m, merr := loadMeta(filepath.Join(rd, "meta.json")); merr == nil {
		fmt.Printf("run %s — one-shot %s\ngoal: %s\n\n", id, m.Kind, m.Goal)
	}
	f, err := os.Open(filepath.Join(rd, "events.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no trace for run", id, "-", err)
		os.Exit(1)
	}
	defer f.Close()
	st := renderTrace(f, os.Stdout, filepath.Join(rd, "events.jsonl"))
	ratio := 0.0
	if st.tokens > 0 {
		ratio = float64(st.cached) / float64(st.tokens) * 100
	}
	fmt.Printf("\n[%d steps · %d tok · %d cached (%.0f%%) · ~$%.4f]\n", st.steps, st.tokens, st.cached, ratio, st.cost)
}

// renderTrace streams a run's events.jsonl from r, printing each event to w as
// its line is read (never buffering the whole trace), and returns the same
// aggregation scanEvents computes. Oversized lines are skipped by the reader;
// a read error or any skipped line is reported once on stderr.
func renderTrace(r io.Reader, w io.Writer, path string) runStats {
	var st runStats
	skipped, err := jsonl.ForEachLine(r, 0, func(line []byte) bool {
		var e event.Event
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		switch e.Kind {
		case "plan":
			fmt.Fprintf(w, "  plan %s [%s] %s\n", e.TaskID, e.Model, e.Text)
		case "step":
			st.steps++
			st.tokens += e.Tokens
			st.cached += e.CachedTokens
			st.cost += e.Cost
			fmt.Fprintf(w, "  step %d (%s · %d tok · ~$%.4f)\n", e.Step, e.Model, e.Tokens, e.Cost)
		case "skill_load", "skill_read":
			(&sessionRenderer{w: w}).Emit(e)
		case "tool":
			fmt.Fprintf(w, "    → %s\n", e.Text)
		case "toolres":
			// Errors are the interesting part of a trace; successful results are
			// one quiet line so the timeline stays scannable.
			if strings.Contains(e.Text, " ERROR: ") {
				fmt.Fprintf(w, "    ✗ %s\n", e.Text)
			} else {
				fmt.Fprintf(w, "      %s\n", e.Text)
			}
		case "task":
			switch e.Text {
			case "start":
				fmt.Fprintf(w, "  ▶ %s (%s)\n", e.TaskID, e.Model)
			case "done":
				fmt.Fprintf(w, "  ✓ %s (%d tok · ~$%.4f)\n", e.TaskID, e.Tokens, e.Cost)
			default:
				fmt.Fprintf(w, "    · %s: %s\n", e.TaskID, e.Text)
			}
		}
		return true
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: trace %s: read error: %v\n", path, err)
	}
	if skipped > 0 {
		fmt.Fprintf(os.Stderr, "warning: trace %s: skipped %d oversized line(s)\n", path, skipped)
	}
	return st
}
