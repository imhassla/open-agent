package orchestrator

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/memory"
	"github.com/imhassla/open-agent/internal/skills"
	"github.com/imhassla/open-agent/internal/telemetry"
)

// Options tune a single worker build.
type Options struct {
	Request          *skills.Request // nil: Send receives original user text; non-nil: retain its provenance separately
	InheritedRequest bool            // delegated workers retain intent but load parent bodies lazily
	ModelOverride    string
	MaxSteps         int
	Verbose          bool
	Streaming        bool
	StreamOut        io.Writer
	Budget           *budget.Budget // shared run budget (also charges in-tool sub-calls like code_consensus)

	// Class is the #17 rating bucket dimension for the worker-model PICK. "" (ClassAny)
	// → the bare role bucket (identical to pre-#17 per-role routing). Set by
	// DefaultRunner from the task's classified Task.Class; left "" for one-shot/spawn.
	Class TaskClass

	// RequireApply makes a code worker re-prompt itself if it tries to finish without
	// writing a change (the apply guard). Set ONLY by DefaultRunner for gated
	// orchestrator code tasks — NOT by the multi-turn REPL (where read-only/question
	// turns must not be nudged) nor by spawned/exploratory subagents.
	RequireApply bool
	// ProgressNotes asks a code worker for a one-line note before each tool
	// batch and a summary without re-pasted output — for a person watching the
	// interactive terminal UI only.
	ProgressNotes bool
	// Task is the turn's text when there is no skills Request (session turns):
	// memory recall uses it to inject relevant entries up front.
	Task string
	// GuardRecovery grants a tripped loop guard one recovery round before the
	// turn ends (agent.Agent.GuardRecovery) — for runs a person watches.
	GuardRecovery bool
	// Steer feeds messages the user sends during the turn (agent.Agent.Steer).
	Steer func() []string

	// ApproveEdit gates each write_file/edit_file through a diff-preview approval (P2).
	// Set ONLY by the interactive session in manual mode (single-threaded console).
	// MUST stay nil on the parallel DAG / one-shot / auto paths — and is mutually
	// exclusive with RequireApply (session sets ApproveEdit + leaves RequireApply off;
	// the DAG sets RequireApply + leaves ApproveEdit nil), so a rejected edit's
	// non-error result can never be miscounted by the apply guard.
	ApproveEdit ApproveFunc
	// ApproveCommand gates bash commands that are not plainly read-only
	// (agent.GateCommands) — the manual mode's counterpart of ApproveEdit for
	// changes made through the shell. nil → commands run ungated.
	ApproveCommand agent.CommandApproveFunc

	// TaskID is the task id stamped on in-tool llm events (web_search,
	// code_consensus, semantic_recall) so auxiliary spend is attributable.
	TaskID string
}

// ApproveFunc is the diff-approval callback (re-exported from agent so callers in
// package main reference orchestrator.ApproveFunc without importing internal/agent).
type ApproveFunc = agent.ApproveFunc

// goTools only work on Go code.
var goTools = []string{"go_symbols", "go_find_refs", "go_replace_func", "go_fmt", "go_eval"}

// goProject reports whether the working directory is Go code: a go.mod here
// or in a parent directory, or .go files here.
func goProject() bool {
	dir, err := os.Getwd()
	if err != nil {
		return true // unknown: keep the tools
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*.go")); len(m) > 0 {
		return true
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// RegistryFor builds the tool registry for a role. ask/cheap get plain chat
// (no tools); code gets the core tools + shared memory, plus
// code_consensus.
func RegistryFor(role Role, d *Deps, bud *budget.Budget, taskID string) *agent.Registry {
	if role == RoleCheap {
		return agent.NewRegistry() // bulk/compaction tier stays a pure, fast, tool-free call
	}
	if role == RoleAsk {
		// Ask can now SEARCH: the conversational tool set (web_search + web_fetch),
		// upgraded to grounded Sonar, plus shared memory recall. It stays out of the
		// coding tools — an ask turn answers, it doesn't build. The model calls a
		// tool only when the question needs current/external facts, so trivial
		// chat turns remain a single fast call.
		reg := agent.AskTools()
		agent.RegisterWebSearch(reg, d.Client, d.Search, bud, d.Emit, taskID)
		// Read-only workspace tools: "how many tests are in test_wc.py?" was
		// answered from stale dialog ("I have no tools to read files"). Reading
		// is still answering, not building.
		core := agent.CoreTools()
		for _, name := range []string{"read_file", "glob", "grep", "git_status", "git_log"} {
			if t, ok := core.Get(name); ok {
				reg.Register(t)
			}
		}
		if d.Mem != nil {
			agent.RegisterMemory(reg, d.Mem)
			agent.RegisterSemanticRecall(reg, d.Client, d.Mem, llm.ModelEmbed, bud, d.Emit, taskID)
		}
		// --mcp is an explicit user opt-in of external tools; an ask turn that
		// asks about a PDF/ticket/DB served by an MCP server must see them
		// (previously only the code/research path registered them).
		if len(d.MCP) > 0 {
			agent.RegisterMCPWithMemory(reg, d.MCP, d.Mem)
		}
		return reg
	}
	reg := agent.CoreTools()
	// Upgrade web_search from the scraped-DDG default to grounded, cited
	// OpenRouter (Sonar) search — far more relevant, and every source is returned.
	agent.RegisterWebSearch(reg, d.Client, d.Search, bud, d.Emit, taskID)
	if !goProject() {
		// Their schemas went out with every step of every task — about 2.5 KB of
		// prefix — and outside Go they can only fail (traces: <0.1% of calls).
		reg.Remove(goTools...)
	}
	if role == RoleResearch {
		// Read-only: research investigates and synthesizes, it must not mutate the
		// tree. Remove EVERY mutating tool — go_replace_func and go_fmt (write=true)
		// and apply_patch mutate just like write_file/edit_file.
		reg.Remove("write_file", "edit_file", "apply_patch", "go_replace_func", "go_fmt")
	}
	if d.Mem != nil {
		agent.RegisterMemory(reg, d.Mem)
		agent.RegisterSemanticRecall(reg, d.Client, d.Mem, llm.ModelEmbed, bud, d.Emit, taskID)
	}
	if len(d.MCP) > 0 {
		agent.RegisterMCPWithMemory(reg, d.MCP, d.Mem)
	}
	if role == RoleCode {
		judgeModel := d.crossFamilyJudgeModel()
		// Exclude the judge's own model from the generator pool so the judge never
		// grades a candidate from its own model (the cross-family invariant).
		agent.RegisterCoder(reg, d.Client, coderGenModels(d, judgeModel), judgeModel, bud, d.Emit, taskID)
	}
	return reg
}

// coderGenModels returns distinct coder model slugs across families (the active
// family first), excluding exclude (the judge model), so code_consensus draws
// candidates from several families and never from the judge's model. Falls back
// to the default coder slug.
//
// #17 routing seam (scaffold-only — NOT wired): a future increment could reorder
// this pool by d.Rating.Score so the strongest generators lead the best-of-N. Two
// hard constraints if ever wired: (1) the value of this pool is DIVERSITY — reorder,
// never trim, or best-of-N collapses; (2) the terminal guards below (exclude==judge
// filter, the PinFamily active-family branch, the ≥2-distinct fallback, and the
// never-empty llm.ModelCoder floor) MUST run AFTER any reorder, and the reorder MUST
// be gated on d.Routing (this function is currently routing-independent, so an
// ungated reorder would silently change non-routed and bench runs).
func coderGenModels(d *Deps, exclude string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(f Family) {
		m := RoutesFor(f)[RoleCode].Model
		if m == "" || m == exclude || seen[m] {
			return
		}
		seen[m] = true
		out = append(out, m)
	}
	if KnownFamily(d.Family) {
		add(d.Family)
	}
	if !d.singleFamily() { // pinned/free: only the active family's coder (no cross-family pool)
		for _, f := range Families() {
			add(f)
		}
	}
	if len(out) == 0 {
		out = []string{llm.ModelCoder}
	}
	return out
}

// BuildWorker constructs an *agent.Agent for a role, wiring the shared deps,
// the role's model/system/tools, and recent-run hints from telemetry.
func BuildWorker(role Role, d *Deps, o Options) (*agent.Agent, error) {
	rt, ok := d.route(role)
	if !ok {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	// Dynamic router (#17): an explicit override wins; else, when routing is on,
	// pick the best learned pass-rate-per-dollar model for this (role, class) with
	// rt.Model as the prior.
	model := d.pickModelWithBudget(role, o.Class, rt.Model, o.ModelOverride, o.Budget)
	maxSteps := rt.MaxSteps
	if o.MaxSteps > 0 {
		maxSteps = o.MaxSteps
	}

	// Per-model adaptive layer: lab-official prompt addendum + sampling for the
	// RESOLVED slug (the ladder may have substituted a different family's model
	// than the route prior). The addendum is a pure constant of (slug, role), so
	// the combined System stays byte-identical per model — cache-safe.
	addendum, samp := adaptiveForModel(model, role)

	// Telemetry hints go into a per-run Preamble (a first user turn), NOT into the
	// system prompt — keeping the system prefix byte-stable so the provider can
	// cache it across runs (hints vary run-to-run and would bust the cache).
	// The working directory is stated here too: traces show cheap models otherwise
	// hallucinate absolute paths (/home/user/…, /Users/…/project) and burn steps
	// on ENOENT round-trips.
	// The current date is stated because workers otherwise anchor on their
	// training cutoff: a traced research worker "verified" a 2024 Go release as
	// current in 2026, crafting confirmation-biased queries around its stale prior.
	// The date is unconditional — it does not depend on cwd, and losing it on a
	// Getwd failure would silently reintroduce training-cutoff anchoring.
	preamble := "Today's date: " + time.Now().Format("2006-01-02") + "."
	if cwd, err := os.Getwd(); err == nil {
		preamble += " Working directory: " + cwd +
			". Every file path you pass to tools must be RELATIVE to it (e.g. pipeline.go, sub/util.go) — never invent absolute paths."
	}
	if d.Tlog != nil {
		if recent, err := d.Tlog.Recent(20, string(role)); err == nil && len(recent) > 0 {
			// Fault-class hints are MODEL-targeted self-conditioning: the picked
			// model is told how it specifically misused tools in recent runs
			// (malformed JSON args, invented paths…) — failure modes that hide
			// inside successful runs and that pass-rates never surface.
			hints := append(telemetry.Hints(recent), telemetry.FaultHints(recent, model)...)
			if len(hints) > 0 {
				var sb strings.Builder
				if preamble != "" {
					sb.WriteString(preamble + "\n\n")
				}
				sb.WriteString("Lessons from recent runs (do not repeat these mistakes):")
				for _, h := range hints {
					sb.WriteString("\n- " + h)
				}
				preamble = sb.String()
			}
		}
	}

	compactModel := llm.ModelCheap
	if cr, ok := d.route(RoleCheap); ok {
		compactModel = cr.Model
	}

	// Diff-preview gate (P2): wrap write_file/edit_file so a manual session previews +
	// approves each edit before it writes. nil ApproveEdit → no-op (one-shot/DAG/auto
	// unchanged). Mutually exclusive with RequireApply by construction (see Options).
	reg := RegistryFor(role, d, o.Budget, o.TaskID)
	agent.RegisterWebFetch(reg, model)
	var catalog *skills.Catalog
	if role == RoleAsk || role == RoleCode || role == RoleResearch {
		catalog = discoverSkillCatalog()
		page, err := catalog.List("")
		if err != nil {
			return nil, err
		}
		data, err := json.Marshal(page)
		if err != nil {
			return nil, err
		}
		preamble += "\n\nLocal skills (metadata only):\n" + string(data) +
			"\nUse skills_list to page the catalog and skill_view to read relevant procedures before following them. " +
			"Named reads use bundle-relative paths; shell resources use the reported execution_dir (base_dir on the host). The task working directory stays unchanged. " +
			"Loading is a read, and preserves this role's capabilities and the user's task."
	}
	agent.GateEdits(reg, o.ApproveEdit)
	agent.GateCommands(reg, o.ApproveCommand)

	// Memory is consulted HERE, before the first call, instead of asking the model
	// to spend a step on memory_retrieve (traces: that call matched nothing in
	// 57/57 runs). Only entries relevant to the task cost prompt space; an empty
	// store gets a one-liner so the model still knows memory_store exists.
	system := rt.System + addendum
	if role == RoleCode && goProject() {
		system += codeGoHint
	}
	if role == RoleCode && d.Family != FamilyLean {
		system += consensusHint
	}
	if o.ProgressNotes && role == RoleCode {
		system += progressNotes
	}
	if d.Mem != nil {
		if note := memoryPrompt(d.Mem, workerTask(o)); note != "" {
			system += "\n\n" + note
		}
	}

	worker := &agent.Agent{
		Client: d.Client,
		// Apply guard (gated code tasks only): enforced via Options.RequireApply, which
		// DefaultRunner sets for orchestrator RoleCode tasks. The REPL and one-shot
		// leave it false so read-only/conversational turns are never nudged. Gated on
		// RoleCode too, so a non-code role (which lacks write tools) is never trapped.
		RequireApply:    o.RequireApply && role == RoleCode,
		NudgeNarration:  role == RoleCode,
		WrapUp:          role == RoleResearch || role == RoleAsk,
		VerifyEdits:     role == RoleCode,
		GuardRecovery:   o.GuardRecovery,
		Steer:           o.Steer,
		Model:           model,
		CompactModel:    compactModel,
		System:          system,
		Temperature:     samp.Temp,
		ReasoningEffort: cmp.Or(d.WorkerEffort, rt.Effort),
		TopP:            samp.TopP,
		TopK:            samp.TopK,
		Preamble:        preamble,
		Registry:        reg,
		MaxSteps:        maxSteps,
		Verbose:         o.Verbose,
		Streaming:       o.Streaming,
		StreamOut:       o.StreamOut,
		Emit:            d.Emit,
		Budget:          o.Budget,
	}
	if catalog != nil {
		worker.ConfigureSkills(catalog, o.Request, o.InheritedRequest)
	}
	return worker, nil
}

// workerTask returns the task text the worker will receive. A delegated request
// carries the original instructions; without one the task is the Run argument,
// which BuildWorker cannot see, so the prompt falls back to store-wide recall.
func workerTask(o Options) string {
	if o.Request != nil {
		return o.Request.Instructions
	}
	return o.Task
}

// memoryPrompt renders the memory section appended to a worker's system prompt.
// It replaces the old "call memory_retrieve at the start" instruction: the
// relevant entries are injected up front, so the model spends no step on an
// empty recall. An empty store gets a single memory_store sentence (no retrieve
// nudge); a non-empty store with no task-relevant hits gets only the availability
// sentence.
func memoryPrompt(mem *memory.Store, task string) string {
	all, err := mem.List("")
	if err != nil {
		return ""
	}
	if len(all) == 0 {
		return "You can call memory_store to save durable facts worth keeping for future sessions."
	}
	const available = "You can call memory_retrieve to search this store and memory_store to save durable facts worth keeping."
	entries := recallForTask(mem, task)
	if len(entries) == 0 {
		return available
	}
	var b strings.Builder
	b.WriteString("Relevant memory from earlier sessions:")
	for _, e := range entries {
		fmt.Fprintf(&b, "\n- %s: %s", e.Key, e.Value)
	}
	b.WriteString("\n" + available)
	return b.String()
}

// recallForTask looks up at most 5 stored entries relevant to the task: an entry
// matches when a task keyword occurs in its key/value/tags (the same substring
// ranking the memory_retrieve tool uses). It reads via List rather than Retrieve
// so building a worker never bumps hit counters or rewrites the store.
func recallForTask(mem *memory.Store, task string) []memory.Entry {
	kws := taskKeywords(task)
	if len(kws) == 0 {
		return nil
	}
	all, err := mem.List("")
	if err != nil {
		return nil
	}
	var out []memory.Entry
	for _, e := range all {
		hay := strings.ToLower(e.Key + " " + e.Value + " " + strings.Join(e.Tags, " "))
		for _, kw := range kws {
			if strings.Contains(hay, kw) {
				out = append(out, e)
				break
			}
		}
		if len(out) == 5 {
			break
		}
	}
	return out
}

// taskKeywords picks the distinct, lowercase words of the task worth searching
// memory for — long enough to be discriminative, minus the usual filler.
func taskKeywords(task string) []string {
	stop := map[string]bool{"the": true, "and": true, "that": true, "this": true, "with": true,
		"from": true, "into": true, "your": true, "when": true, "then": true, "only": true,
		"have": true, "must": true, "each": true, "keep": true, "file": true, "code": true}
	var out []string
	seen := map[string]bool{}
	for _, w := range strings.Fields(strings.ToLower(task)) {
		w = strings.Trim(w, "`.,:;()[]{}\"'")
		if len(w) < 5 || stop[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) == 8 {
			break
		}
	}
	return out
}
