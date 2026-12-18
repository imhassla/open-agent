// Command open-agent is a multi-model agentic CLI for coding and automation,
// talking to open-weight model families through OpenRouter.
//
// Run `open-agent` (or `open-agent code` / `open-agent ask`) with no prompt to
// enter an interactive session; pass a prompt for a one-shot run.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/config"
	"github.com/imhassla/open-agent/internal/dash"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/rating"
	"github.com/imhassla/open-agent/internal/skills"
	"github.com/imhassla/open-agent/internal/telemetry"
	"github.com/imhassla/open-agent/internal/tools"
	"github.com/imhassla/open-agent/internal/ui"
)

func main() {
	args := os.Args[1:]
	// Help only when it's the FIRST token (or the sole arg) — not when "help"/"-h"
	// happens to appear inside a prose request like `open-agent how do I get help`.
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		usage()
		return
	}
	// Inventory is offline and owns its flags, before config or model setup.
	if len(args) > 0 && args[0] == "skills" {
		os.Exit(runSkills(args[1:], os.Stdout, os.Stderr))
	}

	// `sandbox` owns its own flags (--env/--ephemeral/-- CMD) that the strict
	// top-level parser would reject, so route it on the RAW args first.
	if len(args) > 0 && args[0] == "sandbox" {
		runSandbox(args[1:], resolveEnvFile())
		return
	}

	// Parse flags and positionals in any order; the first positional is the
	// command, the rest is the prompt (so `-f grok ask "x"` works like `ask -f grok "x"`).
	// Unknown flags are a hard error (exit 2): a typo'd flag must never silently
	// become an LLM prompt — that costs money and returns garbage.
	opts, positional, perr := parseArgs(args)
	if perr != nil {
		fmt.Fprintln(os.Stderr, perr)
		fmt.Fprintln(os.Stderr, "run `open-agent --help` for usage")
		os.Exit(2)
	}
	if opts.version {
		fmt.Println(buildVersion())
		return
	}
	var cmd string
	if len(positional) > 0 {
		cmd = positional[0]
		positional = positional[1:]
	}
	// parseArgs permits flags before the verb. Route this form too, retaining
	// the original flags so the inventory parser can reject unrelated options.
	if cmd == "skills" {
		inventoryArgs := make([]string, 0, len(args)-1)
		removed := false
		for _, arg := range args {
			if !removed && arg == "skills" {
				removed = true
				continue
			}
			inventoryArgs = append(inventoryArgs, arg)
		}
		os.Exit(runSkills(inventoryArgs, os.Stdout, os.Stderr))
	}

	task := strings.TrimSpace(strings.Join(positional, " "))

	if cmd == "models" {
		listModels()
		return
	}
	if cmd == "version" {
		fmt.Println(buildVersion())
		return
	}
	if cmd == "runs" {
		listRuns()
		return
	}
	if cmd == "replay" {
		replayRun(task)
		return
	}
	if cmd == "show" {
		os.Exit(showRun(os.Stdout, task))
	}
	if cmd == "dashboard" {
		runDashboard(opts)
		return
	}

	// --json is a machine contract: exactly one JSON envelope on stdout. It implies
	// --no-stream and requires a non-interactive form (an explicit verb + prompt, or do).
	if opts.jsonOut {
		opts.noStream = true
		interactive := task == "" && opts.resume == ""
		known := cmd == "do" || cmd == "code" || cmd == "ask" || cmd == "research" || cmd == "chat"
		if !known || (interactive && cmd != "do") {
			fmt.Fprintln(os.Stderr, `--json requires an explicit command with a prompt: open-agent [code|ask|do] --json "<prompt>"`)
			os.Exit(2)
		}
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		fmt.Fprintln(os.Stderr, "set OPENROUTER_KEY in the environment or a .env file")
		os.Exit(1)
	}
	// User guardrail rules: global config-home file + project-local file, loaded
	// once before any worker exists. A config typo warns and skips — never aborts.
	if home, herr := os.UserHomeDir(); herr == nil {
		for _, lerr := range tools.LoadGuardrailRules([]string{
			filepath.Join(home, ".config", "open-agent", "guardrails"),
			filepath.Join(".open-agent", "guardrails"),
		}) {
			fmt.Fprintln(os.Stderr, "guardrails:", lerr, "(rule skipped)")
		}
	}
	family := orchestrator.Family(opts.family)
	if opts.family != "" && !orchestrator.KnownFamily(family) {
		fmt.Fprintf(os.Stderr, "unknown model family %q (known: %v)\n", opts.family, orchestrator.Families())
		os.Exit(1)
	}
	if opts.sandbox {
		if tools.DockerAvailable() {
			tools.SetSandbox(tools.DockerSandbox{Image: opts.sandboxImage})
			fmt.Fprintln(os.Stderr, "sandbox: docker (network off, resource-capped)")
		} else {
			fmt.Fprintln(os.Stderr, "warning: --sandbox set but docker not found on PATH; running bash on host")
		}
	}

	client := llm.New(cfg.OpenRouterKey, llm.WithConcurrency(8), llm.WithPriceRouting())
	// Best-effort: refresh pricing from the live OpenRouter catalog so cost
	// accounting is accurate for any routed model (not just the static table).
	prCtx, prCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = llm.RefreshPricing(prCtx, client)
	prCancel()
	// Fail fast on a pin to a slug the live catalog dropped (instead of a 404
	// mid-run); a no-op when the catalog fetch failed (everything counts as live).
	for _, pin := range [][2]string{{"--model", opts.model}, {"--plan-model", opts.planModel}} {
		if err := llm.CheckPinnedModel(pin[0], pin[1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	deps, err := orchestrator.NewDeps(client, family)
	if err != nil {
		fmt.Fprintln(os.Stderr, "init error:", err)
		os.Exit(1)
	}
	// The dynamic model router (#17) is ON by default: per (role, class) it picks the
	// model with the best learned pass-rate-per-dollar (warm-up → exploit), with the
	// active family as the cold-start prior. --no-route restores static per-family
	// selection. (PinFamily/bench and an explicit --model still bypass it.)
	deps.Routing = !opts.noRoute
	// --plan-model pins the orchestrator (planner) without touching worker
	// selection: a cheap reasoning model decomposes the goal, the ladder still
	// picks the best worker per task.
	deps.PlanModel = opts.planModel
	deps.PlanEffort = opts.planEffort
	deps.WorkerEffort = opts.effort

	// Opt-in MCP: load servers from the config and expose their tools to workers.
	// Skipped when this invocation routes to best-of-N (code --candidates ≥ 2
	// with a prompt, the exact condition checked below): the parent only
	// orchestrates candidate subprocesses there and never runs a worker itself,
	// and each candidate starts its own MCP servers — parent-side instances
	// would be started, never called, and reaped at exit.
	bestOfN := cmd == "code" && opts.candidates >= 2 && task != ""
	if opts.mcp != "" && !bestOfN {
		servers, err := tools.LoadMCPServers(opts.mcp)
		if err != nil {
			fmt.Fprintln(os.Stderr, "mcp config:", err)
		}
		if opts.mcpServers != "" {
			var missing []string
			servers, missing = tools.FilterMCPServers(servers, strings.Split(opts.mcpServers, ","))
			if len(missing) > 0 {
				fmt.Fprintf(os.Stderr, "mcp: --mcp-servers names not in %s: %s\n", opts.mcp, strings.Join(missing, ", "))
			}
		}
		for _, s := range servers {
			if opts.mcpLazy {
				s.Lazy = true
			}
			cl, err := tools.StartMCP(context.Background(), s)
			if err != nil {
				fmt.Fprintf(os.Stderr, "mcp %s: %v\n", s.Name, err)
				continue
			}
			deps.MCP = append(deps.MCP, cl)
			mode := ""
			if cl.Lazy {
				mode = ", lazy: exposed via " + s.Name + "__tools/__call"
			}
			fmt.Fprintf(os.Stderr, "mcp: %s (%d tools%s)\n", s.Name, len(cl.Tools()), mode)
		}
		// Reap the MCP servers on normal exit (Close cancels + waits). os.Exit paths
		// rely on the OS closing stdin → the server sees EOF and exits.
		defer func() {
			for _, cl := range deps.MCP {
				cl.Close()
			}
		}()
	}

	// `do` — autonomous multi-task orchestration (planner → DAG → parallel subagents).
	if cmd == "do" {
		if task == "" && opts.resume == "" {
			fmt.Fprintln(os.Stderr, `usage: open-agent do "<goal>"   (or: open-agent do --resume <run-id>)`)
			os.Exit(1)
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		runDo(ctx, deps, task, opts)
		return
	}

	// `bench` — execution-grounded self-eval over built-in fixtures.
	if cmd == "bench" {
		os.Exit(runBench(deps, opts, task))
	}

	// `self-review` — open-agent reviews its OWN code with a verified pipeline
	// (reviewer → adversarial verification → report). The positional after the
	// verb is an optional focus path (e.g. internal/rating).
	if cmd == "self-review" {
		runSelfReview(deps, opts, task)
		return
	}

	// `improve` — the automated review→fix→verify cycle: verified self-review
	// findings are fixed by code workers one by one, each gated by the full test
	// suite (failed gate = revert). Changes are left uncommitted for review.
	if cmd == "improve" {
		runImprove(deps, opts, task)
		return
	}

	// `schedule` — recurring jobs (add/list/remove/pause/resume/run daemon).
	if cmd == "schedule" {
		runSchedule(positional, opts)
		return
	}

	// Unified interactive session (#18). Everything that isn't a reserved tooling
	// subcommand (models/version/runs/replay/bench/do, handled above) lands here.
	switch cmd {
	case "code", "ask", "research", "chat":
		role := orchestrator.Role(cmd)
		if cmd == "chat" {
			role = orchestrator.RoleAsk
		}
		if task == "" && opts.resume == "" {
			runSession(deps, opts, "", role) // legacy verb w/o prompt → session pinned to the role
			return
		}
		if opts.resume != "" && opts.candidates >= 2 {
			fmt.Fprintln(os.Stderr, "--resume continues one run; it cannot be combined with --candidates")
			os.Exit(2)
		}
		// Best-of-N (#candidates ≥ 2, code only): N isolated candidate trees, N
		// subprocess workers on different families, verify each, apply the winner.
		if cmd == "code" && opts.candidates >= 2 {
			self, serr := os.Executable()
			if serr != nil {
				fmt.Fprintln(os.Stderr, "cannot locate own binary for candidate subprocesses:", serr)
				os.Exit(1)
			}
			os.Exit(runBestOfN(task, opts, self))
		}
		if opts.candidates >= 2 {
			fmt.Fprintln(os.Stderr, "note: --candidates only applies to the code verb; running normally")
		}
		runOneShot(deps, role, task, opts) // legacy verb WITH prompt → one-shot (back-compat)
	case "":
		if opts.resume != "" {
			fmt.Fprintln(os.Stderr, "--resume needs the run's verb: open-agent code --resume <run-id> (sessions resume with --continue)")
			os.Exit(2)
		}
		runSession(deps, opts, "", orchestrator.RoleCode) // bare → code session (/ask, /research inside)
	default:
		// Unrecognized first token → treat the whole positional as prose: seed the
		// session (on a non-TTY the seed runs then EOF exits — effectively a one-shot).
		runSession(deps, opts, strings.TrimSpace(cmd+" "+task), orchestrator.RoleCode)
	}
}

// endsWithNoWrite suppresses only the scripted apply reminder. It is
// not a permissions check. Match a complete final sentence so a scoped
// exception ("do not edit files in vendor") keeps the usual apply guard.
func endsWithNoWrite(task string) bool {
	task = strings.TrimRight(strings.TrimSpace(task), ".!")
	last := strings.TrimSpace(task[strings.LastIndexAny(task, ".!?\n")+1:])
	switch strings.ToLower(last) {
	case "do not edit files", "do not edit any files", "do not modify files", "do not modify any files",
		"leave files unchanged", "leave all files unchanged",
		"не меняй файлы", "не изменяй файлы", "не редактируй файлы", "файлы не меняй",
		"оставь файлы без изменений", "файлы должны остаться без изменений":
		return true
	}
	return false
}

// runOneShot keeps the back-compat `open-agent code|ask "<prompt>"` path: a
// single-role worker, run once, answer to stdout. (The interactive session is the
// primary surface now; this preserves scripted/CI usage.)
func runOneShot(deps *orchestrator.Deps, role orchestrator.Role, task string, opts options) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var preDirty map[string]bool
	if opts.jsonOut || role == orchestrator.RoleCode {
		preDirty = dirtySet(".") // files_changed, and the apply guard's "changed via bash" check
	}
	// --resume <run-id>: continue a one-shot run that was cut short, from its
	// full saved transcript (files read, edits made, test output) instead of
	// starting over — on the same model, so the unchanged prefix is cached.
	// Validated before anything is created: a rejected resume spends nothing.
	var carry *oneShotTranscript
	modelOverride := opts.model
	skipApplyReminder := endsWithNoWrite(task)
	goal := task // what the run is about: telemetry, router outcome, run dir
	if opts.resume != "" {
		c, cerr := loadOneShotTranscript(opts.resume)
		if cerr == nil && c.Role != string(role) {
			cerr = fmt.Errorf("run %s was a %s run, not %s", opts.resume, c.Role, role)
		}
		if cerr == nil && modelOverride == "" {
			modelOverride = c.Model
			cerr = llm.CheckPinnedModel("--resume model", c.Model)
		}
		if cerr != nil {
			fmt.Fprintln(os.Stderr, "--resume:", cerr)
			if opts.jsonOut {
				printEnvelope(resultEnvelope{OK: false, Error: "--resume: " + cerr.Error()})
			}
			os.Exit(2)
		}
		carry = &c
		goal = c.Goal
		if strings.TrimSpace(task) == "" {
			// A bare resume inherits the last instruction. Older transcripts
			// have only the goal. A new task sets its own reminder policy.
			skipApplyReminder = c.SkipApplyReminder || endsWithNoWrite(c.Goal)
			task = "Continue the task."
		} else if goal != "" {
			goal += " — " + task
		}
		if goal == "" {
			goal = task
		}
	}
	// One-shot runs get the same trace artifacts as `do` runs: a run dir with an
	// events.jsonl (steps, tool calls with arg digests, tool results) and a run_id
	// in the envelope — so an orchestrator can `open-agent replay <run_id>` a
	// worker that failed instead of guessing what it did.
	runID, runDir := ensureRunDir(newRunID(string(role) + " " + goal))
	if meta, merr := json.Marshal(runMeta{Goal: goal, Kind: string(role)}); merr == nil {
		_ = os.WriteFile(filepath.Join(runDir, "meta.json"), meta, 0o644)
	}
	prevEmit := deps.Emit
	// The terminal UI (cells + live status line) renders every human-facing
	// run; --json keeps stderr to plain progress lines.
	var pres *ui.Presenter
	progress := skillProgress(os.Stderr)
	if !opts.jsonOut {
		pres = newPresenter(opts, "open-agent show "+runID+" <#>")
		progress = pres.Emit
	}
	var stream io.Writer = os.Stdout
	if pres != nil {
		stream = pres.TextWriter()
	}
	sinks := []func(event.Event){event.StampRunID(runID, event.JSONLSink(filepath.Join(runDir, "events.jsonl"))), progress}
	if prevEmit != nil {
		sinks = append(sinks, prevEmit.Emit)
	}
	deps.Emit = event.NewBus(sinks...)
	defer func() { deps.Emit = prevEmit }()
	// Keep a handle on the budget: in-tool auxiliary spend (web_search,
	// code_consensus, semantic_recall embeddings) is charged ONLY to it, so the
	// true total cost is the budget's, not the worker's own TotalCost.
	bud := oneShotBudgetFor(opts, role)
	ag, err := orchestrator.BuildWorker(role, deps, orchestrator.Options{
		Request:       &skills.Request{Instructions: task, Context: os.Getenv(skills.GeneratedContextEnv)},
		ModelOverride: modelOverride, MaxSteps: opts.maxSteps, Verbose: opts.verbose && pres == nil,
		// Stream to stdout (not the default stderr) so the live output IS the
		// answer on stdout; the reprint below is then guarded on AnswerStreamed
		// to avoid the double-print a stderr stream + stdout reprint produced.
		Streaming: !opts.noStream, StreamOut: stream, Budget: bud,
		Class: orchestrator.ClassifyGoal(role, goal), // pick from the same fine bucket the outcome records into
		// One-shot code runs are scripted (often --json): a worker that only
		// DESCRIBES a change must be nudged to apply it, exactly like DAG code
		// tasks — a prose 'success' with zero edits was observed in the field.
		RequireApply:  role == orchestrator.RoleCode && !skipApplyReminder,
		ProgressNotes: pres.Interactive(),
		GuardRecovery: pres != nil, // a person watches; --json callers retry another model instead
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		if opts.jsonOut {
			printEnvelope(resultEnvelope{OK: false, Error: err.Error(), RunID: runID})
		}
		os.Exit(1)
	}
	if preDirty != nil {
		// A change made through bash (cat > f, sed -i, a generator script) is a
		// change: without this the apply guard nudged such runs to "write" it
		// again with edit_file — a wasted step, sometimes a spurious rewrite.
		ag.TreeChanged = func() bool { return len(changedSince(preDirty, dirtySet("."))) > 0 }
	}
	prompt := task
	if carry != nil {
		ag.LoadHistory(carry.Messages)
		prompt = agent.ContinuationNoteFor(carry.Reason) + task
		fmt.Fprintf(os.Stderr, "resuming run %s (%d messages of context)\n", opts.resume, len(carry.Messages))
	}
	if pres != nil {
		pres.BeginTurn()
	}
	res, runErr := ag.Run(ctx, prompt)
	// A run cut short (step/cost cap, error, interrupt) saves its full
	// transcript so `--resume <run-id>` continues it instead of restarting.
	resumable := false
	if runErr != nil || (res != nil && res.Stopped) {
		reason := ""
		if runErr != nil {
			reason = "error: " + truncate(runErr.Error(), 160)
		} else {
			reason = res.StopReason
		}
		resumable = saveOneShotTranscript(runDir, role, goal, reason, ag) == nil
	}
	// An empty answer is a failure, not a success with nothing in it (mirrors the
	// do-path's empty-terminal-artifact rule) — recorded as such so the #17 router
	// also learns from it.
	if runErr == nil && (res == nil || strings.TrimSpace(res.Answer) == "") {
		_, totalCost := oneShotTotals(ag, bud)
		runErr = fmt.Errorf("run produced an empty answer (%d steps, ~$%.4f spent)", stepsOf(res), totalCost)
	}
	// A run stopped from outside (Ctrl-C, the run's deadline) did not do its
	// job: the envelope must say ok=false / exit 1, or a caller following the
	// "exit 0 = done" contract takes the salvaged partial for a result. Budget
	// stops stay ok (documented partial-with-stop_reason). Wrapping
	// context.Canceled keeps user aborts out of the router's ratings below.
	if runErr == nil && res != nil && res.Stopped {
		switch res.StopReason {
		case "interrupted":
			runErr = fmt.Errorf("interrupted before it finished: %w", context.Canceled)
		case "timeout":
			runErr = fmt.Errorf("timed out before it finished: %w", context.DeadlineExceeded)
		case "no_action":
			runErr = fmt.Errorf("the model kept announcing its next step without taking it (%d steps)", stepsOf(res))
		case "repetition":
			// The model kept falling into a repetition loop: a model failure,
			// which the router's ratings should see.
			runErr = fmt.Errorf("the model's replies kept falling into a repetition loop (%d steps)", stepsOf(res))
		}
	}
	// Only attempted model steps train the router. Invalid skill requests fail
	// before execution; neither they nor user aborts establish model inadequacy.
	if ag.StepsTaken > 0 && !errors.Is(runErr, context.Canceled) {
		deps.RecordOneShotOutcome(role, goal, ag.Model, ag.TotalCost, runErr == nil)
	}
	// On a fatal error res is nil, but the agent still counted its loop iterations —
	// record those so telemetry shows how far the dead run got (not a misleading 0).
	steps := stepsOf(res)
	if steps == 0 {
		steps = ag.StepsTaken
	}
	totalTokens, totalCost := oneShotTotals(ag, bud)
	deps.Tlog.Record(telemetry.Record{
		Kind: string(role), Task: truncate(goal, 200), Model: ag.Model,
		Tokens: totalTokens, CachedTokens: ag.TotalCachedTokens, Cost: totalCost,
		OK: runErr == nil, ToolErrors: ag.ToolErrors, Steps: steps, Err: errStr(runErr),
	})
	if opts.jsonOut {
		env := resultEnvelope{OK: runErr == nil, Model: ag.Model, Steps: steps,
			Tokens: totalTokens, CostUSD: totalCost, Error: errStr(runErr),
			CachedTokens: ag.TotalCachedTokens, RunID: runID, Resumable: resumable,
			FilesChanged: changedSince(preDirty, dirtySet("."))}
		if res != nil {
			env.Answer = res.Answer
			env.StopReason = res.StopReason
			env.EditsApplied = res.EditsApplied
		}
		printEnvelope(env)
		if runErr != nil {
			os.Exit(1)
		}
		return
	}
	if res != nil && !res.AnswerStreamed && runErr == nil {
		io.WriteString(stream, strings.TrimRight(res.Answer, "\n")+"\n") // not live-streamed (--no-stream / salvaged partial)
	}
	stats := ui.Stats{Tokens: totalTokens, Cost: totalCost, Model: ag.Model}
	if res != nil && res.Stopped {
		stats.Note = strings.TrimSuffix("partial: "+res.StopReason, ": ")
	}
	pres.EndTurn(stats)
	if runErr != nil {
		fmt.Fprintln(os.Stderr, "error:", runErr)
	}
	if role == orchestrator.RoleResearch && runErr == nil {
		if p, e := tools.SaveReport("reports", task, res.Answer, time.Now()); e == nil {
			fmt.Fprintln(os.Stderr, "report saved:", p)
		}
	}
	if resumable {
		fmt.Fprintf(os.Stderr, "continue it with: open-agent %s --resume %s\n", role, runID)
	}
	if runErr != nil {
		os.Exit(1)
	}
}

// resultEnvelope is the --json machine contract: exactly one JSON object on stdout.
// ok=false ⇒ error is set and the process exits 1. cost_usd is the estimated spend.
// files_changed lists paths newly git-dirty since the run started (the worker's
// edits, for the caller to review); absent outside a git repo or when nothing changed.
// stop_reason, when set, means the answer is PARTIAL: a budget dimension ran out
// (max_steps/max_tokens/max_cost/wall_clock) or the completion was cut at the token
// cap ("length") — ok stays true because there is a usable (best-effort) answer.
type resultEnvelope struct {
	OK           bool     `json:"ok"`
	Answer       string   `json:"answer,omitempty"`
	Error        string   `json:"error,omitempty"`
	Model        string   `json:"model,omitempty"`
	RunID        string   `json:"run_id,omitempty"`
	Steps        int      `json:"steps"`
	Tokens       int      `json:"tokens"`
	CostUSD      float64  `json:"cost_usd"`
	FilesChanged []string `json:"files_changed,omitempty"`
	StopReason   string   `json:"stop_reason,omitempty"`
	EditsApplied int      `json:"edits_applied,omitempty"`
	CachedTokens int      `json:"cached_tokens,omitempty"`
	// Resumable: the run was cut short and saved its transcript; continue it
	// with `open-agent <verb> --resume <run_id> [instruction]`.
	Resumable bool `json:"resumable,omitempty"`
}

// dirtySet snapshots which paths git reports as changed in root (nil when root is
// not a git repo — callers then skip the files_changed diff entirely).
func dirtySet(root string) map[string]bool {
	st, err := tools.GitStatus(root)
	if err != nil {
		return nil
	}
	return parseDirty(st)
}

// parseDirty parses tools.GitStatus output ("XY path" lines, or "clean") into a
// path set. The two status chars + separating space are positional (a path may
// contain spaces), so the path is everything from byte 3 on.
func parseDirty(st string) map[string]bool {
	set := map[string]bool{}
	if st == "clean" || st == "" {
		return set
	}
	for _, ln := range strings.Split(st, "\n") {
		if len(ln) > 3 {
			set[ln[3:]] = true
		}
	}
	return set
}

// changedSince lists paths dirty in after but not in before, sorted — i.e. what
// this run touched. nil (not a repo) on either side → nil (unknown, not "none").
func changedSince(before, after map[string]bool) []string {
	if before == nil || after == nil {
		return nil
	}
	var out []string
	for p := range after {
		if !before[p] {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func printEnvelope(env resultEnvelope) {
	data, err := json.Marshal(env)
	if err != nil { // marshal of a plain struct can't realistically fail; keep the contract anyway
		fmt.Printf(`{"ok":false,"error":%q}`+"\n", err.Error())
		return
	}
	fmt.Println(string(data))
}

type options struct {
	model        string
	planModel    string
	reviewModel  string // improve: cross-family diff-review judge override
	changed      bool   // improve: focus = packages changed in the last 24h
	every        string // schedule: recurring interval (30m, 6h, daily)
	after        string // schedule: parent job id (chained job)
	cont         bool   // --continue: resume the previous interactive session
	family       string
	families     string
	mcp          string
	mcpServers   string // comma-separated subset of the config's servers to start
	mcpLazy      bool   // expose every MCP server through <name>__tools/__call meta tools
	resume       string
	sandbox      bool
	sandboxImage string
	verbose      bool
	maxSteps     int
	autoCont     int // session: extra rounds a code turn may take on its own after max_steps (-1 = default)
	maxTokens    int
	maxCostUSD   float64
	maxCostSet   bool // --max-cost was given (a session's default cap applies otherwise; 0 = none)
	deadline     time.Duration
	noStream     bool
	noRoute      bool
	auto         bool   // start the session hands-off (skip manual plan approval)
	dryRun       bool   // do: plan + cost estimate only, do not execute
	candidates   int    // code: best-of-N candidate runs (>=2 activates, capped at 4)
	jsonOut      bool   // machine-readable result envelope (one-shot + do)
	effort       string // --effort: worker reasoning effort ("" = provider default)
	planEffort   string // --plan-effort: planner reasoning effort
	version      bool   // --version (alias of the `version` subcommand)
	port         int
}

// parseArgs separates flags (in any position) from positional args. The caller
// treats the first positional as the command and the rest as the prompt.
// Unknown flags and missing/invalid flag values are errors — never positionals —
// so a typo can't silently turn into an LLM prompt. A literal "--" ends flag
// parsing (everything after it is positional, even if it starts with '-').
func parseArgs(args []string) (options, []string, error) {
	var o options
	o.autoCont = -1
	var positional []string
	// next returns the value of a flag or an error if it's missing.
	next := func(i *int, flag string) (string, error) {
		*i++
		if *i >= len(args) {
			return "", fmt.Errorf("missing value for %s", flag)
		}
		return args[*i], nil
	}
	nextEffort := func(i *int, flag string) (string, error) {
		v, err := next(i, flag)
		if err == nil && !slices.Contains(llm.ReasoningEfforts, v) {
			err = fmt.Errorf("%s %q: want one of %s", flag, v, strings.Join(llm.ReasoningEfforts, "|"))
		}
		return v, err
	}
	for i := 0; i < len(args); i++ {
		var err error
		switch args[i] {
		case "--":
			positional = append(positional, args[i+1:]...)
			return o, positional, nil
		case "-m", "--model":
			o.model, err = next(&i, args[i])
		case "--plan-model":
			o.planModel, err = next(&i, args[i])
		case "--effort":
			o.effort, err = nextEffort(&i, args[i])
		case "--plan-effort":
			o.planEffort, err = nextEffort(&i, args[i])
		case "--review-model":
			o.reviewModel, err = next(&i, args[i])
		case "--changed":
			o.changed = true
		case "--every":
			o.every, err = next(&i, args[i])
		case "--after":
			o.after, err = next(&i, args[i])
		case "--continue", "-c":
			o.cont = true
		case "-f", "--family":
			o.family, err = next(&i, args[i])
		case "--families":
			o.families, err = next(&i, args[i])
		case "--mcp":
			o.mcp, err = next(&i, args[i])
		case "--mcp-servers":
			o.mcpServers, err = next(&i, args[i])
		case "--mcp-lazy":
			o.mcpLazy = true
		case "--resume":
			o.resume, err = next(&i, args[i])
		case "--sandbox":
			o.sandbox = true
		case "--sandbox-image":
			o.sandboxImage, err = next(&i, args[i])
		case "-v", "--verbose":
			o.verbose = true
		case "--no-stream":
			o.noStream = true
		case "--no-route":
			o.noRoute = true
		case "--auto":
			o.auto = true
		case "--dry-run":
			o.dryRun = true
		case "--json":
			o.jsonOut = true
		case "--version":
			o.version = true
		case "--route":
			// Routing is on by default now; accepted as an explicit no-op for back-compat.
		case "--steps":
			var v string
			if v, err = next(&i, "--steps"); err == nil {
				if o.maxSteps, err = strconv.Atoi(v); err != nil || o.maxSteps < 0 {
					err = fmt.Errorf("invalid value %q for --steps", v)
				}
			}
		case "--auto-continue":
			var v string
			if v, err = next(&i, "--auto-continue"); err == nil {
				if strings.EqualFold(v, "nolim") {
					o.autoCont = autoContinueNoLimit
				} else if o.autoCont, err = strconv.Atoi(v); err != nil || o.autoCont < 0 {
					err = fmt.Errorf("invalid value %q for --auto-continue", v)
				}
			}
		case "--max-tokens":
			var v string
			if v, err = next(&i, "--max-tokens"); err == nil {
				if o.maxTokens, err = strconv.Atoi(v); err != nil || o.maxTokens < 0 {
					err = fmt.Errorf("invalid value %q for --max-tokens", v)
				}
			}
		case "--port":
			var v string
			if v, err = next(&i, "--port"); err == nil {
				if o.port, err = strconv.Atoi(v); err != nil {
					err = fmt.Errorf("invalid value %q for --port", v)
				}
			}
		case "--candidates":
			var v string
			if v, err = next(&i, "--candidates"); err == nil {
				if o.candidates, err = strconv.Atoi(v); err != nil || o.candidates < 1 {
					err = fmt.Errorf("invalid value %q for --candidates (want an integer >= 1)", v)
				}
			}
		case "--max-cost":
			var v string
			if v, err = next(&i, "--max-cost"); err == nil {
				if o.maxCostUSD, err = strconv.ParseFloat(v, 64); err != nil || !validCostLimit(v, o.maxCostUSD) {
					err = fmt.Errorf("invalid value %q for --max-cost (want 0 or a positive amount representable in nanodollars)", v)
				}
				o.maxCostSet = true
			}
		case "--deadline":
			var v string
			if v, err = next(&i, "--deadline"); err == nil {
				if o.deadline, err = time.ParseDuration(v); err != nil || o.deadline < 0 || (o.deadline == 0 && strings.ContainsAny(v, "123456789")) {
					err = fmt.Errorf("invalid value %q for --deadline (e.g. 10m, 1h30m)", v)
				}
			}
		default:
			if len(args[i]) > 1 && args[i][0] == '-' {
				err = fmt.Errorf("unknown flag %q (use \"--\" before a prompt that starts with '-')", args[i])
			} else {
				positional = append(positional, args[i])
			}
		}
		if err != nil {
			return o, nil, err
		}
	}
	return o, positional, nil
}

// Only an explicit zero may disable the cap. ParseFloat can silently
// underflow to zero, and the ledger stores rounded, signed nanodollars.
func validCostLimit(raw string, usd float64) bool {
	if usd == 0 {
		exponents := "eE"
		if strings.ContainsAny(raw, "xX") {
			exponents = "pP"
		}
		if i := strings.IndexAny(raw, exponents); i >= 0 {
			raw = raw[:i]
		}
		return !strings.ContainsAny(raw, "123456789abcdefABCDEF")
	}
	nanos := math.Round(usd * 1e9)
	return nanos >= 1 && nanos < 1<<63
}

// buildVersion reports the binary's version from the embedded build info: the
// module version (when installed via `go install module@version`) plus the VCS
// revision/time stamped by the Go toolchain. Zero pipeline, zero deps.
// devLabel is set via -ldflags "-X main.devLabel=dev" by `make dev` so a locally
// built binary is unmistakable in `version` output and never confused with the
// released (Homebrew) build.
var devLabel string

func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "open-agent (version unknown)"
	}
	ver := info.Main.Version
	if ver == "" || ver == "(devel)" {
		ver = "devel"
	}
	rev, dirty := "", ""
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			if len(s.Value) >= 12 {
				rev = s.Value[:12]
			} else {
				rev = s.Value
			}
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "+dirty"
			}
		}
	}
	name := "open-agent"
	if devLabel != "" {
		name += "-" + devLabel // e.g. "open-agent-dev" — a local build, not the release
	}
	out := name + " " + ver
	if rev != "" {
		out += " (" + rev + dirty + ")"
	}
	return out + " · " + info.GoVersion
}

// oneShotBudget builds a budget for a single-role run. It is NEVER nil: even with
// no token/cost/deadline ceiling the budget is still the ledger that in-tool
// auxiliary spend (web_search, code_consensus, semantic_recall embeddings) is
// charged to — a nil budget would drop that spend on the floor. Unset ceilings
// are unbounded (0), with the same default step cap as before.
func oneShotBudget(o options) *budget.Budget { return oneShotBudgetFor(o, "") }

// oneShotBudgetFor is oneShotBudget with the role's default step cap: a code
// turn gets agent.DefaultCodeMaxSteps (reading, editing and re-running tests
// takes more steps than answering), every other role agent.DefaultMaxSteps.
// An explicit --steps always wins.
func oneShotBudgetFor(o options, role orchestrator.Role) *budget.Budget {
	steps := o.maxSteps
	if steps <= 0 {
		// Same default as the budget-less path: a capped run (the documented
		// contract always passes --max-cost) used to silently get 12 steps.
		steps = agent.DefaultMaxSteps
		if role == orchestrator.RoleCode {
			steps = agent.DefaultCodeMaxSteps
		}
	}
	return budget.New(steps, o.maxTokens, o.maxCostUSD, o.deadline)
}

// oneShotTotals reports the TRUE total spend of a one-shot run: the shared
// budget's ledger when it is at least the worker's own numbers (auxiliary
// in-tool spend is charged only to the budget), else the worker's. The worker
// numbers are the floor — never report less than the worker itself reported.
func oneShotTotals(ag *agent.Agent, bud *budget.Budget) (tokens int, cost float64) {
	if ag == nil {
		if bud != nil {
			return int(bud.Tokens()), bud.CostUSD()
		}
		return 0, 0
	}
	tokens, cost = ag.TotalTokens, ag.TotalCost
	if bud != nil {
		// Each figure independently: the budget ledger keeps USD in micro-dollars
		// (truncated), so its cost can sit a hair BELOW the worker's float sum
		// even when it also holds auxiliary spend — picking both from one side
		// would then drop web_search/consensus tokens from the envelope.
		tokens = max(tokens, int(bud.Tokens()))
		cost = max(cost, bud.CostUSD())
	}
	return tokens, cost
}

func stepsOf(r *agent.Result) int {
	if r != nil {
		return r.Steps
	}
	return 0
}

func errStr(err error) string {
	if err != nil {
		return err.Error()
	}
	return ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

func usage() {
	fmt.Fprint(os.Stderr, `open-agent — multi-model, multi-family agentic CLI (coding + automation)

Usage:
  open-agent [command] [flags] [prompt...]

With a prompt → one-shot run. Without a prompt → interactive session.

Commands:
  do        Autonomous orchestration: plan a goal into a task DAG and run it across
            parallel, multi-model subagents (tasks routed to per-role models of the family)
  code      Coding agent
  research  Read-only web research with grounded, cited search
  ask       Plain chat, no tools
  models    List model families and their per-role models
  skills    Inspect local skills offline: skills list [--verbose] [--json]
  bench     Execution-grounded self-eval over built-in fixtures (use --families a,b)
  runs      List recorded do-runs (tasks, steps, cost) newest first
  replay    Replay a run's event trace + cache-hit summary: replay <run-id>
  show      Show a run's tool cells fully expanded: show <run-id> [cell#]
  improve   Review → fix → verify in one shot: improve [focus] (fixes stay uncommitted)
  schedule  Recurring jobs: schedule add --every 6h <verb> "task" · list · remove · run
  dashboard Local web observability over ~/.open-agent (--port, default 8787)
  self-review  Review this codebase for real defects (verified: reviewer + adversarial
            verification); optional focus path, e.g. self-review internal/rating
  sandbox   Run the agent as ROOT in a hardened throwaway container (isolated
            multi-environment sessions); see: open-agent sandbox
  version   Print build version (module version + VCS revision)
  (no command) → interactive code session

Flags:
  -f, --family <name>  Model family: lean (default — gpt-6-luna orchestrates at high
                       effort, deepseek-v4.1-flash-1214 executes at low), kimi, glm, google,
                       grok, deepseek, qwen, minimax, mistral, openai, tencent, xiaomi
                       (the family is the router's cold-start prior and the static
                       route set under --no-route)
  -m, --model <slug>   Override the model for a single-role run
  -v, --verbose        Show tool calls and token/cost summary
      --steps <n>      Max agent steps (default 50, code 100, a session's code turn 500 per round;
                       for "do", global budget default 150)
      --auto-continue <n>  Session: rounds a code turn resumes by itself after hitting the step cap
                       (default nolim: until the task is done and reported — see README;
                       N = at most N rounds, only while making progress; 0 = always stop)
      --max-tokens <n> Token ceiling (do/bench/one-shot; 0 = unbounded)
      --max-cost <usd> Cost ceiling in USD (do/bench/one-shot; 0 = unbounded); in a session
                       per message, default 2 — at the cap it offers to go on with as much again
      --deadline <dur> Wall-clock ceiling, e.g. 10m (do/bench/one-shot; 0 = none)
      --dry-run        do: print the plan + a ladder-based cost estimate, don't run
      --candidates <n> code: best-of-N — run n (2..4) candidate workers in parallel,
                       each in an ISOLATED throwaway checkout pinned to a different
                       model family (default rotation qwen,glm,minimax; --families
                       overrides it), verify each (go build+test when go.mod exists),
                       and git-apply only the winning diff onto the real tree
                       (which must be git-clean, and run from the repo root).
                       --max-cost is split evenly across the n candidates. Ties:
                       fewest changed lines, then cost. --sandbox forwards to
                       candidates (each mounts its own isolated tree); --mcp
                       forwards with the config path made absolute (each
                       candidate starts its OWN server instances, and MCP
                       side effects are SHARED across candidates — servers
                       are external processes, not part of the tree).
      --port <n>       Port for the dashboard command (default 8787)
      --families a,b   Families for the bench matrix (default: active family)
      --mcp <path>     Load MCP stdio servers from a config (e.g. .mcp.json) and
                       expose their tools to workers
      --mcp-servers a,b  Start only these servers from the --mcp config (per-task
                       selection; unknown names are reported, not ignored)
      --mcp-lazy       Expose EVERY MCP server through two meta tools
                       (<name>__tools lists/describes, <name>__call invokes) instead
                       of its whole catalog — ~300 tokens/server per request instead
                       of thousands. Per server: "lazy": true in the config.
      --plan-model <slug>  Pin the ORCHESTRATOR (planner) model for do without
                       changing worker selection — a cheap reasoning model plans,
                       the cost ladder still picks the best worker per task.
      --plan-effort <e>  Reasoning effort of the planner (minimal|low|medium|high);
                       pairs with --plan-model, e.g. a luna planner at high.
      --effort <e>     Reasoning effort of every worker (and of a one-shot run).
                       Models without a reasoning knob ignore both.
      --no-route      Disable the dynamic model router (ON by default) and use
                       static per-family selection. The router climbs a COST LADDER
                       per (role, class): cheapest models first, escalating to
                       pricier ones only when the learned pass-rate proves a rung
                       inadequate (failures recorded mid-run too). --model still wins.
      --no-stream      Disable token-by-token streaming
      --json           Print ONE machine-readable JSON envelope on stdout:
                       {ok, answer, error, model, run_id, steps, tokens, cost_usd,
                       files_changed, stop_reason}. files_changed lists paths newly
                       git-dirty since the run started (absent outside a git repo);
                       stop_reason set ⇒ the answer is partial (budget ran out, or
                       the completion was cut at the token cap: "length").
                       Implies --no-stream; requires an explicit verb + prompt (or do).
      --version        Print build version (same as the version subcommand)
      --               End of flags; the rest is the prompt (even if it starts with '-')

Unknown flags are an error (exit 2) — they are never sent to the model as prose.
Note: --max-cost is checked between agent steps, so one in-flight completion can
overshoot it. --max-tokens additionally clamps each request's max_tokens to the
remaining budget, so a single completion is cut off near the ceiling.

Examples:
  open-agent do "audit the HTTP client for concurrency bugs and propose fixes"
  open-agent code "add a --json flag"          # one-shot
  open-agent                                    # interactive session

In an interactive session, type /help for commands (including /family).
`)
}

func listModels() {
	for _, fam := range orchestrator.Families() {
		mark := ""
		if fam == orchestrator.DefaultFamily {
			mark = " (default)"
		}
		fmt.Printf("family %q%s:\n", fam, mark)
		routes := orchestrator.RoutesFor(fam)
		for _, role := range []orchestrator.Role{
			orchestrator.RoleCode, orchestrator.RoleAsk, orchestrator.RoleResearch,
			orchestrator.RolePlan, orchestrator.RoleJudge, orchestrator.RoleCheap,
		} {
			effort := ""
			if e := routes[role].Effort; e != "" {
				effort = "  @" + e
			}
			fmt.Printf("  %-9s %s%s\n", role, routes[role].Model, effort)
		}
	}
	// Fault profile: HOW models misuse tools in recent runs (recovered errors
	// inside successful runs included) — the dimension pass-rates cannot see.
	if recent, rerr := telemetry.Open("").Recent(50, ""); rerr == nil {
		if s := telemetry.FaultSummary(recent); s != "" {
			fmt.Printf("\nrecent tool-fault profile (last %d runs):\n%s\n", len(recent), s)
		}
	}
}

func runDashboard(opts options) {
	port := opts.port
	if port <= 0 {
		port = 8787
	}
	dataDir := filepath.Join(homeDir(), ".open-agent")
	rating.SeedIfAbsent(rating.DefaultPath()) // warm ladder for a fresh install
	srv := dash.New(dataDir)
	srv.LadderFn = func() any { return orchestrator.LadderSnapshot(rating.Open(rating.DefaultPath())) }
	srv.EstimateFn = func(planJSON []byte) any {
		est, err := orchestrator.EstimateStoredPlan(rating.Open(rating.DefaultPath()), planJSON)
		if err != nil {
			return nil
		}
		return est
	}
	fmt.Fprintf(os.Stderr, "dashboard: http://localhost:%d\n", port)
	if err := http.ListenAndServe(fmt.Sprintf(":%d", port), srv.Handler()); err != nil {
		fmt.Fprintln(os.Stderr, "dashboard error:", err)
		os.Exit(1)
	}
}
