package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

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
	phases                  map[string]phaseStat    // cost by phase: "workers" plus each "llm" event Phase
	providers               map[string]providerStat // model calls grouped by serving provider

	editProgress
}

// phaseStat is the spend of one phase of a run (calls, tokens, USD).
type phaseStat struct {
	calls, tokens int
	cost          float64
}

// providerStat is the measured model work of one serving provider: call count,
// summed wall-clock duration of the calls that reported timing, spend, and the
// prompt/cached token totals behind the cached share. Parallel calls each add
// their own duration, so elapsedMS is total model time, not wall-clock span.
type providerStat struct {
	calls, measured            int
	elapsedMS                  int64
	cost                       float64
	promptTokens, cachedTokens int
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
	provider := e.Provider
	if provider == "" {
		provider = "unknown" // legacy traces and calls without an upstream name
	}
	if st.providers == nil {
		st.providers = map[string]providerStat{}
	}
	pr := st.providers[provider]
	pr.calls++
	if e.ElapsedMS > 0 {
		pr.measured++
		pr.elapsedMS += e.ElapsedMS
	}
	pr.cost += e.Cost
	if e.PromptTokens > 0 {
		pr.promptTokens += e.PromptTokens
		pr.cachedTokens += e.CachedTokens
	}
	st.providers[provider] = pr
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

// fmtModelTime renders a measured model duration compactly: 850ms, 1.2s,
// 2m 05s, 1h 02m 03s. Zero (unmeasured/legacy) renders as an em dash.
func fmtModelTime(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	d := time.Duration(ms) * time.Millisecond
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", ms)
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh %02dm %02ds", int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60)
	}
}

// providerSummary renders the per-provider model-time table (slowest measured
// model time first, then cost, then name), or "" when the trace has no
// cost-bearing events. Legacy events without ElapsedMS show "—" (or a "*"
// suffix when only some of a provider's calls were measured); events without a
// Provider are grouped under "unknown".
func (st runStats) providerSummary() string {
	if len(st.providers) == 0 {
		return ""
	}
	names := make([]string, 0, len(st.providers))
	for n := range st.providers {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := st.providers[names[i]], st.providers[names[j]]
		if a.elapsedMS != b.elapsedMS {
			return a.elapsedMS > b.elapsedMS
		}
		if a.cost != b.cost {
			return a.cost > b.cost
		}
		return names[i] < names[j]
	})
	var b strings.Builder
	fmt.Fprintf(&b, "by provider:\n  %-16s %6s %10s %10s %13s\n", "PROVIDER", "CALLS", "MODEL TIME", "COST", "PROMPT CACHED")
	partial := false
	for _, n := range names {
		ps := st.providers[n]
		model := "—"
		if ps.measured > 0 {
			model = fmtModelTime(ps.elapsedMS)
			if ps.measured < ps.calls {
				model += "*"
				partial = true
			}
		}
		cached := "—"
		if ps.promptTokens > 0 {
			cached = fmt.Sprintf("%.0f%%", float64(ps.cachedTokens)/float64(ps.promptTokens)*100)
		}
		fmt.Fprintf(&b, "  %-16s %6d %10s %10.4f %13s\n", n, ps.calls, model, ps.cost, cached)
	}
	if partial {
		b.WriteString("  * timing unavailable for some calls\n")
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

// traceEvent decodes a trace line without materializing the large ToolDetail
// payload. Shadow Event.Tool to keep only status fields for replay.
type traceEvent struct {
	event.Event
	Tool struct {
		Err  bool
		Exit int
	}
}

// scanEventsSkipped aggregates a run's events.jsonl trace and also reports how
// many oversized lines the reader skipped.
func scanEventsSkipped(path string) (runStats, int) {
	return scanRunTrace(path, nil)
}

func scanRunTrace(path string, reader *bufio.Reader) (runStats, int) {
	var st runStats
	f, err := os.Open(path)
	if err != nil {
		return st, 0
	}
	defer f.Close()
	var src io.Reader = f
	if reader != nil {
		reader.Reset(f)
		src = reader
	}
	// Oversized lines are skipped by the reader (counted, not fatal) and read
	// errors are ignored: a trace is best-effort aggregation.
	skipped, _ := jsonl.ForEachLine(src, 0, func(line []byte) bool {
		var e traceEvent
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		switch e.Kind {
		case "step", "llm":
			st.addCost(e.Event)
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
	listRunsTo(runsDirPath(), os.Stdout, os.Stderr)
}

// listRunsTo is listRuns with explicit directory and output streams, so tests
// can exercise it offline against a synthetic history.
func listRunsTo(dir string, out, errw io.Writer) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		fmt.Fprintln(errw, "no runs found in", dir)
		return
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() {
			ids = append(ids, e.Name())
		}
	}
	if len(ids) == 0 {
		fmt.Fprintln(errw, "no runs found in", dir)
		return
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids))) // timestamp-prefixed → newest first
	fmt.Fprintf(out, "%-22s %5s %6s %10s  %s\n", "RUN", "TASKS", "STEPS", "COST", "GOAL")
	// Keep the original ordering even when the newest trace is the slowest.
	type summary struct {
		goal                   string
		ntasks, steps, skipped int
		cost                   float64
	}
	summaries := make([]summary, len(ids))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(4, len(ids)) {
		wg.Go(func() {
			// Reuse the JSONL read buffer across sessions on this worker.
			reader := bufio.NewReaderSize(nil, 64<<10)
			for i := range jobs {
				rd := filepath.Join(dir, ids[i])
				row := &summaries[i]
				if p, err := loadPlan(filepath.Join(rd, "plan.json")); err == nil {
					row.goal, row.ntasks = p.Goal, len(p.Tasks)
				} else if m, err := loadMeta(filepath.Join(rd, "meta.json")); err == nil {
					row.goal, row.ntasks = "["+m.Kind+"] "+m.Goal, 1
				}
				row.goal = truncate(row.goal, 56)
				st, skipped := scanRunTrace(filepath.Join(rd, "events.jsonl"), reader)
				row.steps, row.cost, row.skipped = st.steps, st.cost, skipped
			}
		})
	}
	for i := range ids {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	totalSkipped, runsSkipped := 0, 0
	for i, s := range summaries {
		if s.skipped > 0 {
			totalSkipped += s.skipped
			runsSkipped++
		}
		fmt.Fprintf(out, "%-22s %5d %6d %10.4f  %s\n", ids[i], s.ntasks, s.steps, s.cost, s.goal)
	}
	if totalSkipped > 0 {
		fmt.Fprintf(errw, "warning: skipped %d oversized trace line(s) across %d run(s)\n", totalSkipped, runsSkipped)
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
	codeRun := false
	if p, err := loadPlan(filepath.Join(rd, "plan.json")); err == nil {
		fmt.Printf("run %s — %d tasks\ngoal: %s\n\n", id, len(p.Tasks), p.Goal)
	} else if m, merr := loadMeta(filepath.Join(rd, "meta.json")); merr == nil {
		codeRun = m.Kind == "code"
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
	fmt.Printf("\n[%d steps · %d tok · %d cached (%.0f%% of all tokens) · ~$%.4f]\n", st.steps, st.tokens, st.cached, ratio, st.cost)
	if codeRun {
		fmt.Println(st.editSummary())
	}
	if sum := st.phaseSummary(); sum != "" {
		fmt.Print(sum)
	}
	if sum := st.providerSummary(); sum != "" {
		fmt.Print(sum)
	}
}

// traceExtra returns the optional provider, cached/prompt token and measured
// elapsed-time suffix for a step or llm trace line, or "" when none is
// available. Legacy events without timing simply omit the duration.
func traceExtra(e event.Event) string {
	var extra string
	if e.Provider != "" {
		extra = " · " + e.Provider
	}
	if e.PromptTokens > 0 {
		extra += fmt.Sprintf(" · %d/%d cached", e.CachedTokens, e.PromptTokens)
	} else if e.CachedTokens > 0 {
		extra += fmt.Sprintf(" · %d cached", e.CachedTokens)
	}
	if e.ElapsedMS > 0 {
		extra += " · " + fmtModelTime(e.ElapsedMS)
	}
	return extra
}

// renderTrace streams a run's events.jsonl from r, printing each event to w as
// its line is read (never buffering the whole trace), and returns the same
// aggregation scanEvents computes. Oversized lines are skipped by the reader;
// a read error or any skipped line is reported once on stderr.
func renderTrace(r io.Reader, w io.Writer, path string) runStats {
	var st runStats
	skipped, err := jsonl.ForEachLine(r, 0, func(line []byte) bool {
		var e traceEvent
		if json.Unmarshal(line, &e) != nil {
			return true
		}
		switch e.Kind {
		case "plan":
			fmt.Fprintf(w, "  plan %s [%s] %s\n", e.TaskID, e.Model, e.Text)
		case "code_summary":
			fmt.Fprintf(w, "  %s\n", e.Text)
		case "step":
			st.observeEdit(e.Event)
			st.addCost(e.Event)
			fmt.Fprintf(w, "  step %d (%s · %d tok · ~$%.4f%s)\n", e.Step, e.Model, e.Tokens, e.Cost, traceExtra(e.Event))
		case "llm":
			st.addCost(e.Event)
			who := e.Phase
			if e.TaskID != "" {
				who += " " + e.TaskID
			}
			fmt.Fprintf(w, "  llm  %s (%s · %d tok · ~$%.4f%s)\n", who, e.Model, e.Tokens, e.Cost, traceExtra(e.Event))
		case "skill_load", "skill_read":
			(&sessionRenderer{w: w}).Emit(e.Event)
		case "tool":
			fmt.Fprintf(w, "    → %s\n", e.Text)
		case "toolres":
			st.observeEdit(e.Event)
			// Errors are the interesting part of a trace; successful results are
			// one quiet line so the timeline stays scannable.
			// A completed shell tool can still have a nonzero command exit.
			// The size summary alone says "bash ok" in those traces.
			if e.Tool.Err && strings.HasPrefix(e.Text, "bash ok ") {
				if e.Tool.Exit != 0 {
					fmt.Fprintf(w, "    ✗ bash failed (exit %d)\n", e.Tool.Exit)
				} else {
					fmt.Fprintln(w, "    ✗ bash failed")
				}
			} else if e.Tool.Err || strings.Contains(e.Text, " ERROR: ") {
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

// One accumulator per user request, including its automatic continuations.
// Freeze totals before the step containing the first successful explicit edit.
// Step numbers may restart at one on a new worker.
type editProgress struct {
	total, beforeEdit                phaseStat
	firstEditTool                    string
	promptTokens, cachedPromptTokens int
}

func (st *editProgress) observeEdit(e event.Event) {
	if e.TaskID != "" {
		return
	}
	if e.Kind == "step" {
		if st.firstEditTool == "" {
			st.beforeEdit = st.total
		}
		st.total.calls++
		st.total.cost += e.Cost
		if e.PromptTokens > 0 {
			st.promptTokens += e.PromptTokens
			st.cachedPromptTokens += e.CachedTokens
		}
		return
	}
	if e.Kind != "toolres" || st.firstEditTool != "" || st.total.calls == 0 {
		return
	}
	tool, result, _ := strings.Cut(e.Text, " ")
	status, _, _ := strings.Cut(result, " ")
	if status != "ok" {
		return
	}
	switch tool {
	case "write_file", "edit_file", "apply_patch", "go_replace_func":
		st.firstEditTool = tool
	}
}

func (st editProgress) workerSummary() string {
	line := fmt.Sprintf("Worker steps %d · ~$%.4f", st.total.calls, st.total.cost)
	if st.promptTokens > 0 {
		line += fmt.Sprintf(" · %.0f%% prompt cached", 100*float64(st.cachedPromptTokens)/float64(st.promptTokens))
	}
	return line + " · " + st.editSummary()
}

func (st editProgress) editSummary() string {
	if st.firstEditTool == "" {
		return "No successful explicit edit recorded"
	}
	return fmt.Sprintf("Before first explicit edit (%s) · steps %d · ~$%.4f", st.firstEditTool, st.beforeEdit.calls, st.beforeEdit.cost)
}

// oneShotTranscript is a cut-short one-shot run's full conversation, saved as
// transcript.json in its run dir for `<verb> --resume <run-id>`.
type oneShotTranscript struct {
	SkipApplyReminder bool          `json:"skip_apply_reminder,omitempty"`
	Role              string        `json:"role"`
	Goal              string        `json:"goal"` // the original task, so a resume records what the run is about
	Model             string        `json:"model"`
	Reason            string        `json:"reason,omitempty"` // why the run stopped (agent.ContinuationNoteFor)
	Messages          []llm.Message `json:"messages"`
}

func saveOneShotTranscript(runDir string, role orchestrator.Role, goal, reason string, ag *agent.Agent) error {
	msgs := ag.Transcript()
	if len(msgs) == 0 {
		return errors.New("nothing to carry")
	}
	data, err := json.Marshal(oneShotTranscript{
		Role: string(role), Goal: goal, Model: ag.Model, Reason: reason, Messages: msgs,
		SkipApplyReminder: role == orchestrator.RoleCode && !ag.RequireApply,
	})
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
