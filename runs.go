package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/jsonl"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/ui"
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
	phases                  map[string]phaseStat // cost by phase: "workers" plus each "llm" event Phase
}

// phaseStat is the spend of one phase of a run (calls, tokens, USD).
type phaseStat struct {
	calls, tokens int
	cost          float64
}

// addCost folds one cost-bearing event into the totals and the per-phase map:
// "step" events are the workers' model calls, "llm" events are every other call
// (plan, plan-judge, critic, replan, intent, compact, web_search, consensus-*).
// It reports whether e was cost-bearing.
func (st *runStats) addCost(e event.Event) bool {
	phase := "workers"
	switch e.Kind {
	case "step":
		st.steps++
	case "llm":
		phase = e.Phase
		if phase == "" {
			phase = "other"
		}
	default:
		return false
	}
	st.tokens += e.Tokens
	st.cached += e.CachedTokens
	st.cost += e.Cost
	if st.phases == nil {
		st.phases = map[string]phaseStat{}
	}
	ps := st.phases[phase]
	ps.calls++
	ps.tokens += e.Tokens
	ps.cost += e.Cost
	st.phases[phase] = ps
	return true
}

// phaseSummary renders the cost-by-phase table (workers first, then phases by
// descending cost), or "" when the trace has no cost-bearing events.
func (st runStats) phaseSummary() string {
	if len(st.phases) == 0 {
		return ""
	}
	names := make([]string, 0, len(st.phases))
	for n := range st.phases {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if (names[i] == "workers") != (names[j] == "workers") {
			return names[i] == "workers"
		}
		if ci, cj := st.phases[names[i]].cost, st.phases[names[j]].cost; ci != cj {
			return ci > cj
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	fmt.Fprintf(&b, "cost by phase:\n  %-14s %6s %9s %10s %6s\n", "PHASE", "CALLS", "TOKENS", "COST", "SHARE")
	for _, n := range names {
		ps := st.phases[n]
		share := 0.0
		if st.cost > 0 {
			share = ps.cost / st.cost * 100
		}
		fmt.Fprintf(&b, "  %-14s %6d %9d %10.4f %5.0f%%\n", n, ps.calls, ps.tokens, ps.cost, share)
	}
	return b.String()
}

// scanEvents aggregates a run's events.jsonl trace, discarding the count of
// oversized lines the reader skipped. Callers that want that count use
// scanEventsSkipped.
func scanEvents(path string) runStats {
	st, _ := scanEventsSkipped(path)
	return st
}

// scanEventsSkipped aggregates a run's events.jsonl trace and also reports how
// many oversized lines the reader skipped.
func scanEventsSkipped(path string) (runStats, int) {
	var st runStats
	f, err := os.Open(path)
	if err != nil {
		return st, 0
	}
	defer f.Close()
	// Oversized lines are skipped by the reader (counted, not fatal) and read
	// errors are ignored: a trace is best-effort aggregation.
	skipped, _ := jsonl.ForEachLine(f, 0, func(line []byte) bool {
		var e event.Event
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		switch e.Kind {
		case "step", "llm":
			st.addCost(e)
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
	return st, skipped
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
	totalSkipped, runsSkipped := 0, 0
	for _, id := range ids {
		rd := filepath.Join(dir, id)
		goal, ntasks := "", 0
		if p, err := loadPlan(filepath.Join(rd, "plan.json")); err == nil {
			goal, ntasks = p.Goal, len(p.Tasks)
		} else if m, merr := loadMeta(filepath.Join(rd, "meta.json")); merr == nil {
			goal, ntasks = "["+m.Kind+"] "+m.Goal, 1
		}
		st, skipped := scanEventsSkipped(filepath.Join(rd, "events.jsonl"))
		if skipped > 0 {
			totalSkipped += skipped
			runsSkipped++
		}
		fmt.Printf("%-22s %5d %6d %10.4f  %s\n", id, ntasks, st.steps, st.cost, truncate(goal, 56))
	}
	if totalSkipped > 0 {
		fmt.Fprintf(os.Stderr, "warning: skipped %d oversized trace line(s) across %d run(s)\n", totalSkipped, runsSkipped)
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
	if sum := st.phaseSummary(); sum != "" {
		fmt.Print(sum)
	}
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
			st.addCost(e)
			fmt.Fprintf(w, "  step %d (%s · %d tok · ~$%.4f)\n", e.Step, e.Model, e.Tokens, e.Cost)
		case "llm":
			st.addCost(e)
			who := e.Phase
			if e.TaskID != "" {
				who += " " + e.TaskID
			}
			fmt.Fprintf(w, "  llm  %s (%s · %d tok · ~$%.4f)\n", who, e.Model, e.Tokens, e.Cost)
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

// oneShotTranscript is a cut-short one-shot run's full conversation, saved as
// transcript.json in its run dir for `<verb> --resume <run-id>`.
type oneShotTranscript struct {
	Role     string        `json:"role"`
	Goal     string        `json:"goal"` // the original task, so a resume records what the run is about
	Model    string        `json:"model"`
	Reason   string        `json:"reason,omitempty"` // why the run stopped (agent.ContinuationNoteFor)
	Messages []llm.Message `json:"messages"`
}

func saveOneShotTranscript(runDir string, role orchestrator.Role, goal, reason string, ag *agent.Agent) error {
	msgs := ag.Transcript()
	if len(msgs) == 0 {
		return errors.New("nothing to carry")
	}
	data, err := json.Marshal(oneShotTranscript{Role: string(role), Goal: goal, Model: ag.Model, Reason: reason, Messages: msgs})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(runDir, "transcript.json"), data, 0o600)
}

func loadOneShotTranscript(runID string) (oneShotTranscript, error) {
	var t oneShotTranscript
	if runID == "" || strings.ContainsAny(runID, `/\`) || strings.HasPrefix(runID, ".") {
		return t, fmt.Errorf("invalid run id %q", runID)
	}
	data, err := os.ReadFile(filepath.Join(runsDirPath(), runID, "transcript.json"))
	if err != nil {
		return t, fmt.Errorf("run %s has no saved transcript (only runs cut short can be resumed)", runID)
	}
	if err := json.Unmarshal(data, &t); err != nil || len(t.Messages) == 0 {
		return t, fmt.Errorf("run %s: unreadable transcript", runID)
	}
	return t, nil
}

// showRun re-renders a run's tool cells from its trace: every cell fully
// expanded, or just cell N (the "#N" a collapsed cell printed). It returns the
// process exit code.
func showRun(w io.Writer, arg string) int {
	fields := strings.Fields(arg)
	if len(fields) == 0 || len(fields) > 2 {
		fmt.Fprintln(os.Stderr, "usage: open-agent show <run-id> [cell#]   (see: open-agent runs)")
		return 2
	}
	id := fields[0]
	if strings.ContainsAny(id, `/\`) || strings.HasPrefix(id, ".") {
		fmt.Fprintf(os.Stderr, "invalid run id %q\n", id)
		return 2
	}
	cell := 0
	if len(fields) == 2 {
		n, err := strconv.Atoi(strings.TrimPrefix(fields[1], "#"))
		if err != nil || n < 1 {
			fmt.Fprintf(os.Stderr, "invalid cell number %q\n", fields[1])
			return 2
		}
		cell = n
	}
	f, err := os.Open(filepath.Join(runsDirPath(), id, "events.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "no trace for run", id)
		return 1
	}
	defer f.Close()
	// Same presenter, same event order → the same cell numbering as the live run.
	o := ui.Options{Out: io.Discard, Err: io.Discard, Verbose: cell == 0}
	if cell == 0 {
		o.Err = w
		o.Color = isTerminal(os.Stdout) && os.Getenv("NO_COLOR") == ""
		o.Width = termWidth
	}
	p := ui.New(o)
	_, _ = jsonl.ForEachLine(f, 0, func(line []byte) bool {
		var e event.Event
		if json.Unmarshal(line, &e) == nil {
			p.Emit(e)
		}
		return true
	})
	p.Flush()
	if p.LastCell() == 0 {
		fmt.Fprintf(os.Stderr, "run %s has no tool cells (traces before cell detail: open-agent replay %s)\n", id, id)
		return 1
	}
	if cell == 0 {
		return 0
	}
	full, ok := p.Cell(cell)
	if !ok {
		fmt.Fprintf(os.Stderr, "run %s has cells #1–#%d\n", id, p.LastCell())
		return 1
	}
	fmt.Fprintln(w, full)
	return 0
}
