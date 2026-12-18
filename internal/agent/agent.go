// Package agent implements a ReAct-style agentic loop over Kimi tool calling.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
)

type Agent struct {
	Client          llm.Doer // interface so tests/orchestrator can inject a fake or share one client
	Model           string
	CompactModel    string  // cheap model used for context compaction (family-specific; "" = default)
	Label           string  // task/run label stamped on emitted events (for observability)
	Temperature     float64 // lab-recommended sampling (0 = provider default; <0 = explicit 0.0)
	TopP            float64 // 0 = provider default
	ReasoningEffort string  // "" = provider default; see llm.ChatOptions.ReasoningEffort
	TopK            int     // 0 = provider default
	System          string
	Preamble        string                       // per-run context (e.g. telemetry hints) injected as the first user turn, NOT into the cached system prefix
	PrepareInput    func(string) (string, error) // optional task reference context; preserves original input separately
	Registry        *Registry
	MaxSteps        int
	Verbose         bool
	Streaming       bool           // stream assistant text live
	StreamOut       io.Writer      // where streamed text goes (nil = os.Stderr)
	Emit            event.Emitter  // optional structured-event sink (nil = discard)
	Budget          *budget.Budget // optional shared run budget (nil = derive from MaxSteps, DefaultMaxSteps when 0)
	JSONObject      bool           // force response_format=json_object (provider-enforced valid JSON; used by tool-free finalizers)

	// RequireApply makes the loop refuse to "complete" a task that GENERATED code
	// without WRITING it: set true only for code workers (by BuildWorker). When the
	// worker tries to finish without a successful write_file/edit_file, it gets one
	// bounded nudge to apply (or to confirm no change is needed). Off for every other
	// role, so prose-answering ask/synthesizer tasks are untouched.
	RequireApply bool
	// NudgeNarration re-prompts a reply that only announces its next step
	// ("Let me read the file.") without a tool call, instead of taking it as
	// the answer (maxNarrationNudges; then a "no_action" partial). Code role.
	NudgeNarration bool
	// WrapUp makes a gathering role finish with a report instead of running
	// out of budget mid-search: at wrapUpPressure of the budget it is told to
	// stop gathering and write it, and a run whose steps, cost or tokens ran
	// out anyway gets one last call that writes it from what was gathered
	// (finalReport). Research and ask roles.
	WrapUp bool
	// VerifyEdits runs the post-edit checks (parse check, LSP advisory) after
	// every file mutation, like RequireApply does — for code workers that are
	// not apply-gated: the interactive session, where nothing else would
	// notice a broken file until the tests run (if they run). Code role.
	VerifyEdits bool

	// GuardRecovery gives a tripped loop guard ONE recovery round per Send: the
	// model is told which loop it is in and the guard state is reset, and only a
	// second trip ends the turn. Set for runs a person watches (session turns,
	// non-JSON one-shots), where an abort means "the work just stopped"; scripted
	// and DAG workers keep the immediate abort, whose caller retries another model.
	GuardRecovery bool
	// Steer, when set, is polled before every model call for messages the
	// user sent while the turn runs; each joins the conversation as a user
	// message, so the next step already takes it into account.
	Steer func() []string

	// Attach are images for the NEXT Send's user message (consumed by it).
	Attach []llm.ImagePart

	// TreeChanged, when set, reports whether the working tree changed during
	// the run by any means — the apply guard then counts a change made through
	// bash (which it cannot attribute to a mutating tool) as applied.
	TreeChanged func() bool

	TotalCost         float64
	TotalTokens       int
	TotalCachedTokens int      // prompt tokens served from the provider cache (cost visibility)
	ToolErrors        []string // tool results that came back as errors, for telemetry

	msgs []llm.Message // persistent conversation history (multi-turn)
	// carriedApplied: LoadHistory saw a successful mutating tool result in the
	// prior transcript (a resumed cut-short turn that already wrote its edits),
	// so the next Send starts with applied=true instead of nudging the model to
	// "write a change" it already wrote. Consumed by that Send.
	carriedApplied bool
	// toolResultsThisSend counts tool results appended during the current Send —
	// whether the turn did any work worth carrying over (see Transcript).
	toolResultsThisSend int
	applied             bool // RequireApply: a mutating tool succeeded this Send (per-worker, unambiguous)
	declinedEdit        bool // a manual refusal must not trigger a demand to write again
	applyNudges         int  // RequireApply: nudges issued this Send (bounded by maxApplyNudges)
	repeatMu            sync.Mutex
	repeats             map[string]repeatRec // (tool+args) → last result fingerprint (loop-wander guard)
	abortReason         string               // set by the repeat guard when a loop is beyond nudging; the step loop returns a partial
	noopEdits           int                  // consecutive no-op edit calls (3 abort the run; a real mutation resets)
	stuck               map[string]stuckRec  // tool → consecutive identical ERROR text despite CHANGED args
	streamMu            sync.Mutex           // serializes live tool-output writes (concurrent dispatch)
	todoMu              sync.Mutex
	todos               []todoItem // in-task plan (todo_write); surfaced as "remaining plan" on a partial run
	emptyNudges         int        // empty-answer re-prompts issued this Send (bounded to 1)
	poisonNudges        int        // poisoned-tool-call recoveries this Send (bounded to 1)
	guardRecoveries     int        // GuardRecovery rounds used this Send (bounded to 1)
	sendInput           string     // the current Send's user message (thisSend finds where the Send began)
	lastPromptTokens    int        // prompt tokens of the last billed step (chargeCutOff's estimate base)
	lastPromptCost      float64    // its prompt-side cost
	billedPrefix        int        // unchanged messages in the last billed request
	lastWire            int        // lazy fallback when a rewrite breaks that prefix
	compactStep         int        // step of the last proactive compaction (spacing, see nearWindow)
	PreferProvider      string     // Optional initial upstream hint. Updated on each billed step with a known provider.
	lengthRetries       int        // max_tokens-truncation retries this Send (bounded by maxLengthRetries)
	loopRetries         int        // replies dropped for a repetition loop this Send (bounded by maxLoopRetries)
	loopWarm            bool       // the step being retried after a loop samples at loopRetryTemp
	narrationNudges     int        // "you said it but did not do it" re-prompts this Send (bounded by maxNarrationNudges)
	wrapNoted           bool       // WrapUp's "stop gathering" note was sent this Send
	editsApplied        int        // successful mutating tool calls this Send (envelope observability)

	skillMu        sync.Mutex
	skillMemory    skillMemory   // reference context mirrored from the transcript, never an activation database
	skillTurn      []llm.Message // named context and reads from the current turn for session folding
	skillExecution string        // current turn mappings, kept separate from historical bodies

	// StepsTaken counts loop iterations of the LAST Send, surviving a fatal error
	// (a nil Result) — so telemetry records how far a dead run actually got instead
	// of a misleading 0.
	StepsTaken int
}

// maxApplyNudges bounds the apply reminder so a genuine no-change code task is
// never trapped: after this many nudges the loop completes normally.
const maxApplyNudges = 1

// maxLengthRetries bounds how often one Send re-issues a step whose completion
// was truncated at max_tokens; maxCompletionTokens caps the doubled allowance.
const (
	maxLengthRetries    = 2
	maxCompletionTokens = 32768
)

// maxLoopRetries bounds how often one Send re-issues a step whose reply fell
// into a repetition loop; a retry samples at no less than loopRetryTemp
// (greedy decoding is what tends to fall into a loop and stay there).
const (
	maxLoopRetries = 2
	loopRetryTemp  = 0.7
)

// loopNote replaces a reply that fell into a repetition loop. The reply
// itself is dropped: left in the history it is an example the model copies.
const loopNote = "(your previous reply got stuck repeating the same sentences, so it was cut off and discarded. " +
	"Do not announce what you are going to do — make the tool call now, or give the final answer if the task is done.)"

// truncatedUnusable reports a completion cut at max_tokens that carries nothing
// the loop can act on: tool calls (their arguments may be cut mid-JSON) or an
// empty answer. Truncated non-empty TEXT is kept — it is a real, partial answer.
func truncatedUnusable(finish string, msg llm.Message) bool {
	if finish != "length" {
		return false
	}
	return len(msg.ToolCalls) > 0 || dsmlInvokeRe.MatchString(msg.Content) || strings.TrimSpace(stripThink(msg.Content)) == ""
}

// DefaultMaxSteps bounds a single-role run when neither --steps nor a shared
// budget sets a step cap. Was 12: a real document/MCP workflow needs ~3-4 tool
// calls per page (--max-cost still bounds spend). Every path that derives a
// step budget must use this constant — main.go's capped-run path once kept its
// own 12 and silently truncated MCP workflows under the documented --max-cost
// contract.
const DefaultMaxSteps = 50

// DefaultCodeMaxSteps is the one-shot/session default for code turns: a real
// edit reads several files, edits, runs the tests and fixes what they show, and
// 50 steps cut such turns off mid-work. Spend stays bounded by --max-cost and
// runaway loops by the repeat/stuck guards, so a higher step cap only lets
// productive work finish.
const DefaultCodeMaxSteps = 100

// LoadHistory seeds the conversation from a prior transcript before the first Send,
// re-establishing the invariant Send/compact rely on: msgs[0] is the system prompt, an
// optional Preamble is the next user turn, then the prior user/assistant turns. The
// unified session (#18) owns one canonical transcript and uses this to carry context
// across the ephemeral per-turn worker it builds for each turn's intent/role.
func (a *Agent) LoadHistory(prior []llm.Message) {
	a.clearPromptEstimate()
	a.restoreSkillMemory(prior)
	a.msgs = make([]llm.Message, 0, len(prior)+2)
	a.msgs = append(a.msgs, llm.Message{Role: "system", Content: a.System})
	if a.Preamble != "" {
		a.msgs = append(a.msgs, llm.Message{Role: "user", Content: a.Preamble})
	}
	a.msgs = append(a.msgs, prior...)
	a.todoMu.Lock()
	a.todos = nil
	for i := len(prior) - 1; i >= 0; i-- {
		m := prior[i]
		switch {
		case m.Role == "tool" && m.Name == "todo_write":
		case m.Role == "user" && m.Name == summaryWithPlan && strings.HasPrefix(m.Content, summaryPrefix):
			// A later tool result wins. Only the final, agent-appended
			// checklist is authoritative, even if the model quoted a plan.
			at := strings.LastIndex(m.Content, "\n\n"+remainingPlanHeader+"\n")
			if at < 0 {
				continue
			}
			m.Content = m.Content[at+2:]
		default:
			continue
		}
		if items, ok := parseRenderedTodos(m.Content); ok {
			a.todos = items
			break
		}
	}
	a.todoMu.Unlock()
	a.carriedApplied = false
	var batch []llm.ToolCall
	for _, m := range prior {
		if m.Role != "tool" {
			batch = m.ToolCalls
			continue
		}
		if a.Registry == nil || strings.HasPrefix(m.Content, "ERROR:") {
			continue
		}
		if t, ok := a.Registry.Get(m.Name); ok && t.Applies && !declinedEditResult(m.Content) {
			if t.AppliesWhen == nil {
				a.carriedApplied = true
				break
			}
			// Match by ID within this batch. Read-only go_fmt and MCP calls
			// must stay read-only on resume, even with reordered results.
			for _, tc := range batch {
				if tc.ID == m.ToolCallID && tc.Function.Name == m.Name && t.AppliesWhen(toolArgs(tc)) {
					a.carriedApplied = true
					return
				}
			}
		}
	}
}

// Spawn creates a child worker that shares this agent's client and emitter but
// has a fresh conversation, its own model/system/registry, and streaming
// disabled (children must not interleave on a shared writer). Sampling params
// (Temperature/TopP/TopK) are deliberately NOT copied: they are per-model
// lab-official values chosen by the orchestrator's adaptive layer, and this
// package cannot recompute them for the child's model (import direction) — a
// child gets provider defaults, the safe fallback. Production spawns go
// through BuildWorker, which applies the adaptive layer to the child's slug.
func (a *Agent) Spawn(model, system string, reg *Registry) *Agent {
	return &Agent{
		Client:       a.Client,
		Model:        model,
		CompactModel: a.CompactModel,
		System:       system,
		Registry:     reg,
		MaxSteps:     a.MaxSteps,
		Verbose:      a.Verbose,
		Emit:         a.Emit,
		Budget:       a.Budget, // share the global run budget
	}
}

func (a *Agent) emit(e event.Event) {
	if a.Emit != nil {
		a.Emit.Emit(e)
	}
}

type Result struct {
	Answer         string
	Steps          int
	TotalCost      float64
	TotalTokens    int
	AnswerStreamed bool   // true if Answer was already streamed to StreamOut
	Stopped        bool   // true if the run hit a budget limit before a final answer
	StopReason     string // budget dimension that stopped it (max_steps, max_tokens, ...), or "no_summary"
	EditsApplied   int    // successful mutating tool calls (write/edit/…) during the run
	Applied        bool   // RequireApply: a mutating tool succeeded this run (recorded for telemetry/checkpoint inspection; the verifier's no-op backstop gates on treeClean, NOT this)
}

// Reset clears conversation history (keeps config), starting a fresh session.
func (a *Agent) Reset() {
	a.skillMu.Lock()
	a.skillMemory = skillMemory{}
	a.skillTurn = nil
	a.skillExecution = ""
	a.skillMu.Unlock()
	a.clearPromptEstimate()
	a.msgs = nil
	a.ToolErrors = nil
	a.applied = false
	a.carriedApplied = false
	a.declinedEdit = false
	a.applyNudges = 0
	a.emptyNudges = 0
	a.repeatMu.Lock()
	a.repeats = nil // a fresh session has no earlier calls to be "repeats" of
	a.stuck = nil   // nor earlier identical errors to count toward the stuck guard
	a.abortReason = ""
	a.noopEdits = 0
	a.repeatMu.Unlock()
}

func (a *Agent) streamOut() io.Writer {
	if a.StreamOut != nil {
		return a.StreamOut
	}
	return os.Stderr
}

// Run is a one-shot convenience over Send.
func (a *Agent) Run(ctx context.Context, task string) (*Result, error) {
	return a.Send(ctx, task)
}

// Send appends a user message to the conversation, runs the ReAct loop until
// the model answers or final_answer fires, and returns the result. History is
// retained across calls so the agent has full context on the next turn.
func (a *Agent) Send(ctx context.Context, userInput string) (*Result, error) {
	inputContext := ""
	if a.PrepareInput != nil {
		var err error
		inputContext, err = a.PrepareInput(userInput)
		if err != nil {
			return nil, err
		}
	}
	if len(a.msgs) == 0 {
		// System stays byte-identical across runs so the provider can cache the
		// prefix; per-run hints go in a separate first user turn (Preamble).
		a.msgs = append(a.msgs, llm.Message{Role: "system", Content: a.System})
		if a.Preamble != "" {
			a.msgs = append(a.msgs, llm.Message{Role: "user", Content: a.Preamble})
		}
	}
	// Reused workers replace transient mappings instead of retaining stale paths
	// on every Send. PrepareInput still returns the complete current context.
	for i := len(a.msgs) - 1; i >= 0; i-- {
		if a.msgs[i].Name == "skill_execution" || a.msgs[i].Name == "skill_reminder" {
			a.beforeHistoryEdit(i)
		}
		if a.msgs[i].Name == "skill_execution" {
			a.msgs = append(a.msgs[:i], a.msgs[i+1:]...)
		}
	}
	inputContext = strings.TrimSuffix(inputContext, a.skillExecution)
	if a.skillExecution != "" {
		a.msgs = append(a.msgs, llm.Message{Role: "user", Name: "skill_execution", Content: a.skillExecution})
	}
	if inputContext != "" {
		a.msgs = append(a.msgs, llm.Message{Role: "user", Name: "skill_context", Content: inputContext})
	}
	// Each reminder already contains the full original-instruction history.
	// Retain one current copy rather than every obsolete prefix.
	a.msgs = WithSkillReminder(a.msgs, a.skillReminder())
	a.msgs = append(a.msgs, llm.Message{Role: "user", Content: userInput, Images: a.Attach})
	a.Attach = nil
	a.sendInput = userInput

	// Per-Send apply tracking (RequireApply). Reset each turn so a multi-turn REPL
	// judges each turn independently; a no-op for one-shot orchestrator workers.
	// A resumed transcript that already wrote its edits starts applied.
	a.applied = a.carriedApplied
	a.carriedApplied = false
	a.toolResultsThisSend = 0
	a.declinedEdit = false
	a.applyNudges = 0
	a.emptyNudges = 0
	a.poisonNudges = 0
	a.guardRecoveries = 0
	a.lengthRetries = 0
	a.loopRetries = 0
	a.compactStep = 0
	a.loopWarm = false
	a.narrationNudges = 0
	a.wrapNoted = false
	a.editsApplied = 0
	a.StepsTaken = 0
	// Loop-guard state is per-Send too: a guard that fired on an earlier turn
	// (abortReason) must not make every later turn return a partial the moment it
	// dispatches a tool, and a no-op streak must not carry toward the 3-abort
	// threshold across turns.
	a.repeatMu.Lock()
	a.abortReason = ""
	a.noopEdits = 0
	// Repeat/stuck history too: a reused worker (improve, selfreview) must not
	// abort on its FIRST identical call of a new Send because an earlier Send
	// made it twice — nor report "since step N" in another Send's numbering.
	a.repeats, a.stuck = nil, nil
	a.repeatMu.Unlock()

	opts := llm.ChatOptions{Model: a.Model, Temperature: a.Temperature, TopP: a.TopP, TopK: a.TopK,
		Tools: a.Registry.Defs(), MaxTokens: llm.EffortMaxTokens(8192, a.ReasoningEffort), JSONObject: a.JSONObject,
		ReasoningEffort: a.ReasoningEffort, DetectLoops: true}

	bud := a.Budget
	if bud == nil {
		ms := a.MaxSteps
		if ms == 0 {
			ms = DefaultMaxSteps
		}
		bud = budget.New(ms, 0, 0, 0)
	}

	step := 0
	for {
		// Budget gate: on exhaustion return the best partial result, never (nil,error).
		if !bud.Step() {
			_, reason := bud.Exhausted()
			if reason == "max_steps" {
				if r := a.finalReport(ctx, bud, opts, reason, step); r != nil {
					return r, nil
				}
			}
			return a.partial(reason, step), nil
		}
		step++
		a.StepsTaken = step
		if a.Steer != nil {
			for _, m := range a.Steer() {
				a.msgs = append(a.msgs, llm.Message{Role: "user", Content: SteerNote + m})
				a.emit(event.Event{Kind: "user", TaskID: a.Label, Text: m})
			}
		}
		if a.WrapUp && step > 1 {
			if rem, bounded := bud.CostHeadroom(); bounded && rem < reportReserve*(rem+bud.CostUSD()) {
				if r := a.finalReport(ctx, bud, opts, "max_cost", step); r != nil {
					return r, nil
				}
			}
		}
		if a.WrapUp && !a.wrapNoted && bud.Pressure() >= wrapUpPressure {
			a.wrapNoted = true
			a.msgs = append(a.msgs, llm.Message{Role: "user", Content: wrapUpNote})
			a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "wrap-up"})
		}

		callOpts := opts
		var stop string
		callOpts.MaxTokens, stop = completionBudget(bud, a.Model, opts.MaxTokens)
		if stop != "" {
			return a.partial(stop, step), nil
		}

		if a.loopWarm && callOpts.Temperature < loopRetryTemp {
			callOpts.Temperature = loopRetryTemp
		}
		// Compact before the window is full, not after the provider rejects
		// the request: some endpoints cut the middle out silently instead,
		// and a 400 at step 200 of a long task costs a wasted call first.
		if a.nearWindow(callOpts.MaxTokens) && (a.compactStep == 0 || step-a.compactStep >= 3) {
			a.compactStep = step
			if a.compact(ctx, bud) == nil {
				a.lastPromptTokens = 0 // stale until the next step bills the smaller prompt
				a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "proactive-compact"})
			}
			// Even a rejected summary can consume the remaining allowance.
			callOpts.MaxTokens, stop = completionBudget(bud, a.Model, opts.MaxTokens)
			if stop != "" {
				return a.partial(stop, step), nil
			}
		}
		callOpts.PreferProvider = a.PreferProvider
		resp, elapsed, err := a.chat(ctx, callOpts)
		if err != nil {
			a.chargeCutOff(resp, bud, step, elapsed)
			var ae *llm.APIError
			switch {
			case ctx.Err() != nil:
				return a.interruptedStream(ctx.Err(), resp, step), nil
			case errors.As(err, &ae) && ae.Kind == llm.ErrContextLength:
				// Context overflow: compact older turns and retry once. If it still
				// overflows (or compaction fails), salvage the best partial answer
				// rather than discarding all work.
				cerr := a.compact(ctx, bud)
				if ctx.Err() != nil {
					return a.interruptedStream(ctx.Err(), nil, step), nil
				}
				callOpts.MaxTokens, stop = completionBudget(bud, a.Model, opts.MaxTokens)
				if stop != "" {
					return a.partial(stop, step), nil
				}
				if cerr != nil {
					return a.partial("context_length", step), nil
				}
				resp, elapsed, err = a.chat(ctx, callOpts)
				if err != nil {
					a.chargeCutOff(resp, bud, step, elapsed)
					if ctx.Err() != nil {
						return a.interruptedStream(ctx.Err(), resp, step), nil
					}
					return a.partial("context_length", step), nil
				}
			case errors.As(err, &ae) && poisonedToolCall(ae) && a.poisonNudges < 1 && a.dropLastToolExchange():
				// The provider rejected the HISTORY itself — typically a weak model
				// emitted one oversized/malformed tool call (a whole 30KB file in a
				// single write_file) and every subsequent request now 400s. Dropping
				// the poisoned exchange and steering the model toward incremental
				// edits salvages the run instead of losing all prior work. Bounded
				// to once per Send; if it happens again, fail for real.
				a.poisonNudges++
				a.msgs = append(a.msgs, llm.Message{Role: "user", Content: "(your previous tool call was rejected by the provider as invalid or too large, and has been removed — retry with SMALL incremental edits: create or modify large files in parts, at most ~150 lines per tool call)"})
				continue
			default:
				return nil, fmt.Errorf("step %d: %w", step, err)
			}
		}

		// A reply stuck in a loop: a streamed one was abandoned before the
		// provider's usage chunk, so its cost is estimated like a cut-off one.
		looped := resp.FinishReason == llm.FinishRepetition
		a.loopWarm = looped
		if looped && resp.Usage == (llm.Usage{}) {
			a.chargeCutOff(resp, bud, step, elapsed)
			if r := a.onLoop(step); r != nil {
				return r, nil
			}
			continue
		}

		stepCost := a.chargeUsage(resp, bud, step, elapsed)
		// The prompt part of this step's real bill — the best estimate of the
		// next step's prompt if that one is cut off mid-stream (chargeCutOff).
		a.lastPromptTokens = resp.Usage.PromptTokens
		a.billedPrefix = len(a.msgs)
		if resp.Provider != "" {
			a.PreferProvider = resp.Provider // where the freshest cache is (a fallback moves it)
		}
		a.lastPromptCost = max(stepCost-llm.CostUSD(a.Model, 0, resp.Usage.CompletionTokens), 0)

		if looped {
			if r := a.onLoop(step); r != nil {
				return r, nil
			}
			continue
		}

		msg := resp.Message
		msg.Role = "assistant"

		// Cut at max_tokens with nothing usable: tool calls whose arguments are
		// truncated, or no text at all (a reasoning model that spent the whole
		// allowance thinking). Executing a truncated call is worse than useless,
		// so drop the message and retry the step with a doubled allowance — it
		// persists for the rest of the Send, since this model evidently needs it.
		// The cost clamp above still bounds every call.
		if truncatedUnusable(resp.FinishReason, msg) {
			if a.lengthRetries >= maxLengthRetries || opts.MaxTokens >= maxCompletionTokens {
				return a.partial("length", step), nil
			}
			a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "retrying after truncated completion"})
			a.lengthRetries++
			opts.MaxTokens = min(opts.MaxTokens*2, maxCompletionTokens)
			a.msgs = append(a.msgs, llm.Message{Role: "user", Content: "(your previous reply was cut off at the output limit before it finished and has been discarded — keep your reasoning brief and write large files in parts, at most ~150 lines per tool call)"})
			continue
		}

		if len(msg.ToolCalls) == 0 && strings.Contains(msg.Content, dsmlMark) {
			if text, calls, ok := dsmlCalls(msg.Content, a.Registry.soleRequiredParam); ok {
				for i := range calls {
					calls[i].ID = fmt.Sprintf("dsml_%d_%d", step, i+1)
				}
				msg.Content, msg.ToolCalls = text, calls
				a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "dsml-tool-calls"})
			}
		}
		a.msgs = append(a.msgs, msg)
		sanitizeToolCallArgs(&a.msgs[len(a.msgs)-1])
		if strings.TrimSpace(msg.Content) != "" {
			// Display marker: the model said something here. The terminal UI
			// ends an "Explored" batch at it, and a replay of the trace must see
			// it to number cells like the live run (the text itself isn't traced).
			a.emit(event.Event{Kind: "say", TaskID: a.Label, Model: a.Model})
		}

		// Direct textual answer (no tool calls). finish_reason "length" means the
		// provider cut the completion at max_tokens (incl. our budget clamp) — the
		// answer is REAL but truncated; surface that instead of passing it off as
		// complete (Stopped/StopReason are how callers and the --json envelope see it).
		if len(msg.ToolCalls) == 0 {
			if a.needApplyNudge() {
				a.nudgeApply()
				continue
			}
			// "Let me read the file." with no tool call does nothing; taken
			// as the answer it ends the turn, and folded into the session it
			// is an example the model copies on every later "continue".
			if a.NudgeNarration && resp.FinishReason != "length" && announcesAction(msg.Content) {
				if a.narrationNudges >= maxNarrationNudges {
					return a.partial("no_action", step), nil
				}
				a.narrationNudges++
				a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "narration-nudge"})
				a.msgs = append(a.msgs, llm.Message{Role: "user", Content: narrationNote})
				continue
			}
			// An empty answer (e.g. a reasoning model that spent the whole message
			// inside <think>) is not a success — re-prompt once for the actual text
			// rather than returning "" as a completed run.
			if strings.TrimSpace(stripThink(msg.Content)) == "" && a.emptyNudges < 1 {
				a.emptyNudges++
				a.msgs = append(a.msgs, llm.Message{Role: "user",
					Content: "Your last message was empty. Reply with the final answer text."})
				continue
			}
			truncated := resp.FinishReason == "length"
			r := &Result{
				Answer:         stripThink(msg.Content),
				Steps:          step,
				TotalCost:      a.TotalCost,
				TotalTokens:    a.TotalTokens,
				AnswerStreamed: a.Streaming,
				Applied:        a.applied,
				Stopped:        truncated,
				EditsApplied:   a.editsApplied,
			}
			if truncated {
				r.StopReason = "length"
			}
			a.salvageNoSummary(r)
			return r, nil
		}

		// final_answer ends the loop. Answer every tool call in this message so
		// the history stays valid (each tool_call needs a tool result) for the
		// next turn.
		final, isFinal := finalAnswer(msg.ToolCalls)
		if isFinal && !batchedWithWork(msg.ToolCalls) {
			// A final_answer with an empty answer (missing/mistyped key, empty string)
			// is a malformed finish, not a result: answer the tool call with an error
			// and keep looping (once) so the model can re-emit its actual answer.
			retry := strings.TrimSpace(final) == "" && a.emptyNudges < 1
			ack := "ok"
			if retry {
				ack = "ERROR: final_answer got an empty 'answer' — call it again with the full answer text in the 'answer' string argument"
			}
			// Only final_answer gets the acknowledgement. A batched todo_write
			// still updates the plan and must leave a restorable tool result.
			results, alias := a.dispatchAll(ctx, msg.ToolCalls)
			for i := range results {
				if results[i].Name == "final_answer" {
					results[i].Content = ack
					continue
				}
				a.toolResultsThisSend++
				if alias[i] == i && strings.HasPrefix(results[i].Content, "ERROR:") {
					a.ToolErrors = append(a.ToolErrors, results[i].Content)
				}
			}
			a.msgs = append(a.msgs, results...)
			if retry {
				a.emptyNudges++
				continue
			}
			// Tool results are appended above (history must stay valid) BEFORE the
			// apply nudge, so a no-apply finish is re-prompted rather than accepted.
			if a.needApplyNudge() {
				a.nudgeApply()
				continue
			}
			r := &Result{
				Answer:       final,
				Steps:        step,
				TotalCost:    a.TotalCost,
				TotalTokens:  a.TotalTokens,
				Applied:      a.applied,
				EditsApplied: a.editsApplied,
			}
			a.salvageNoSummary(r)
			return r, nil
		}

		results, alias := a.dispatchAll(ctx, msg.ToolCalls)
		for i, res := range results {
			// History needs a reply for every ID. Count only calls that ran.
			if alias[i] != i {
				continue
			}
			if strings.HasPrefix(res.Content, "ERROR:") {
				a.ToolErrors = append(a.ToolErrors, res.Content)
				continue
			}
			// Per-worker apply signal: a SUCCESSFUL result from a mutating tool. Read
			// from the registry (name-agnostic) so it can't drift from the tool set. For
			// a conditionally-mutating tool (go_fmt), AppliesWhen refines the static flag
			// against THIS call's args (results[i] ⟷ msg.ToolCalls[i] by construction),
			// so a real reformat counts but a read-only format does not.
			if t, ok := a.Registry.Get(res.Name); ok && t.Applies {
				if declinedEditResult(res.Content) {
					a.declinedEdit = true
					continue
				}
				if t.AppliesWhen == nil || t.AppliesWhen(toolArgs(msg.ToolCalls[i])) {
					a.applied = true
					a.editsApplied++
				}
			}
		}
		a.msgs = append(a.msgs, results...)
		a.toolResultsThisSend += len(results)
		// Preserve tool history, then stop before a loop guard or an exhausted
		// step budget can mask a user interruption or trigger auto-continuation.
		if err := ctx.Err(); err != nil {
			return a.interruptedStream(err, nil, step), nil
		}
		a.repeatMu.Lock()
		abort := a.abortReason
		a.repeatMu.Unlock()
		if abort != "" {
			if a.GuardRecovery && a.guardRecoveries < 1 {
				a.guardRecoveries++
				a.repeatMu.Lock()
				a.abortReason, a.repeats, a.stuck, a.noopEdits = "", nil, nil, 0
				a.repeatMu.Unlock()
				a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "loop guard: " + abort + " — asking the model to change approach"})
				a.msgs = append(a.msgs, llm.Message{Role: "user", Content: guardRecoveryNote(abort)})
				continue
			}
			a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "aborting: " + abort})
			return a.partial(abort, step), nil
		}
	}
}

// completionBudget bounds a single request, including summaries and retries
// within the same step. Input spend is only known after the call. Keep a
// 16-token floor while headroom remains: smaller values can cause provider
// 400s that look like context overflow and trigger unnecessary compaction.
func completionBudget(bud *budget.Budget, model string, limit int) (int, string) {
	if bud == nil {
		return limit, ""
	}
	if over, reason := bud.Exhausted(); over {
		return 0, reason
	}
	return completionHeadroom(bud, model, limit)
}

// The final report can run one call past the step cap. The remaining token
// and cost limits still apply, including those inherited from a parent.
func completionHeadroom(bud *budget.Budget, model string, limit int) (int, string) {
	if tokens, bounded := bud.TokenHeadroom(); bounded {
		if tokens == 0 {
			return 0, "max_tokens"
		}
		limit = int(min(int64(limit), max(tokens, 16)))
	}
	if usd, bounded := bud.CostHeadroom(); bounded {
		if usd == 0 {
			return 0, "max_cost"
		}
		if price := llm.OutputPricePerToken(model); price > 0 {
			limit = int(min(float64(limit), max(usd/price, 16)))
		}
	}
	return limit, ""
}

// chargeUsage records the provider's bill even if the stream subsequently failed.
func (a *Agent) chargeUsage(resp *llm.Response, bud *budget.Budget, step int, elapsed time.Duration) float64 {
	stepCost := resp.Usage.Cost
	if stepCost == 0 {
		stepCost = llm.CostUSD(a.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	stepTokens := resp.Usage.EffectiveTotal()
	a.TotalCost += stepCost
	a.TotalTokens += stepTokens
	a.TotalCachedTokens += resp.Usage.CachedTokens()
	bud.ChargeUsage(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens, stepCost)
	a.emit(event.Event{Kind: "step", TaskID: a.Label, Model: a.Model, Step: step, Tokens: stepTokens,
		PromptTokens: resp.Usage.PromptTokens, CompletionTokens: resp.Usage.CompletionTokens,
		CachedTokens: resp.Usage.CachedTokens(), Cost: stepCost, Provider: resp.Provider,
		ElapsedMS: elapsed.Milliseconds()})
	return stepCost
}

// chargeCutOff estimates a generation interrupted before its usage chunk.
// Reuse the last prompt bill for the cached prefix and approximate output at
// four bytes per token. An empty stream alone is no evidence of generation.
func (a *Agent) chargeCutOff(resp *llm.Response, bud *budget.Budget, step int, elapsed time.Duration) {
	if resp == nil {
		return
	}
	if resp.Usage.EffectiveTotal() > 0 || resp.Usage.Cost > 0 {
		a.chargeUsage(resp, bud, step, elapsed)
		return
	}
	m := resp.Message
	chars := len(m.Content) + len(m.Reasoning)
	for _, tc := range m.ToolCalls {
		chars += len(tc.Function.Name) + len(tc.Function.Arguments)
	}
	if chars == 0 {
		return
	}
	completion := chars/4 + 1
	prompt, cost := a.lastPromptTokens, a.lastPromptCost
	if prompt == 0 {
		prompt = wireBytes(a.msgs) / 4
		cost = llm.CostUSD(a.Model, prompt, 0)
	}
	cost += llm.CostUSD(a.Model, 0, completion)
	a.TotalCost += cost
	a.TotalTokens += prompt + completion
	bud.ChargeUsage(prompt, completion, prompt+completion, cost)
	a.emit(event.Event{Kind: "step", TaskID: a.Label, Model: a.Model, Step: step, Tokens: prompt + completion,
		PromptTokens: prompt, CompletionTokens: completion, Cost: cost, Text: "estimated: cut off mid-response", Provider: resp.Provider,
		ElapsedMS: elapsed.Milliseconds()})
}

func (a *Agent) clearPromptEstimate() {
	a.lastPromptTokens, a.lastPromptCost = 0, 0
	a.billedPrefix, a.lastWire = 0, 0
}

// beforeHistoryEdit saves the original size only when removing or replacing
// messages from the billed prefix. Appends need no bookkeeping.
func (a *Agent) beforeHistoryEdit(i int) {
	if i < a.billedPrefix {
		a.lastWire = wireBytes(a.msgs[:a.billedPrefix])
		a.billedPrefix = 0
	}
}

func (a *Agent) promptGrowth() int {
	n := a.billedPrefix
	if n == 0 {
		return max(wireBytes(a.msgs)-a.lastWire, 0)
	}
	if n == len(a.msgs) {
		return 0
	}
	// The suffix replaces its two array brackets with a single leading comma.
	return wireBytes(a.msgs[n:]) - 1
}

// compactAt is the share of the model's context window past which the next
// request is compacted first (prompt plus the completion allowance).
const compactAt = 0.8

// nearWindow reports whether the next request would fill more than compactAt
// of the model's context window: the last billed prompt (the provider's own
// count) plus what the history grew by since, at ~3 bytes per token. False
// when the window or the last count is unknown.
func (a *Agent) nearWindow(maxTokens int) bool {
	window := llm.ContextLength(a.Model)
	if window <= 0 || a.lastPromptTokens <= 0 {
		return false
	}
	est := a.lastPromptTokens + a.promptGrowth()/3 + maxTokens
	return float64(est) > compactAt*float64(window)
}

// onLoop drops a reply that fell into a repetition loop and re-issues the
// step with a note, sampled warmer (loopWarm); past maxLoopRetries it ends
// the Send with a partial instead.
func (a *Agent) onLoop(step int) *Result {
	a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "repetition-loop"})
	if a.loopRetries >= maxLoopRetries {
		return a.partial("repetition", step)
	}
	a.loopRetries++
	if n := len(a.msgs); n == 0 || a.msgs[n-1].Content != loopNote {
		a.msgs = append(a.msgs, llm.Message{Role: "user", Content: loopNote})
	}
	return nil
}

// partial builds a Result when the budget is exhausted before a final answer,
// salvaging the best available text so work is never silently discarded.
func (a *Agent) partial(reason string, steps int) *Result {
	ans, fromAssistant := a.bestPartialAnswer()
	if reason == "interrupted" && !fromAssistant {
		// The person who pressed Ctrl-C watched the last tool run; echoing its
		// output (a whole file, a test log) back as the "answer" is noise — and
		// it would be folded into the session transcript as one.
		ans = "(interrupted before a final answer)"
	}
	// Surface what's left of the in-task plan so an interrupted/budget-exhausted
	// run tells the operator (and the next --continue turn) what remains. This is
	// appended text, so it is NOT the streamed content — reprint is fine.
	a.todoMu.Lock()
	left := remainingPlan(a.todos)
	a.todoMu.Unlock()
	if left != "" {
		ans = strings.TrimRight(ans, "\n") + "\n\n" + left
		fromAssistant = false // the appended plan wasn't streamed; let the caller print
	}
	return &Result{
		Answer:       ans,
		Steps:        steps,
		TotalCost:    a.TotalCost,
		TotalTokens:  a.TotalTokens,
		Stopped:      true,
		StopReason:   reason,
		Applied:      a.applied,
		EditsApplied: a.editsApplied,
		// If the salvaged text is the last assistant message and we were streaming,
		// it has already been written to StreamOut — don't let the caller reprint it.
		AnswerStreamed: fromAssistant && a.Streaming,
	}
}

// interruptedStream handles caller cancellation or deadline expiry only.
// Provider timeouts can also unwrap to DeadlineExceeded and remain errors.
// Preserve visible output for continuation without replaying unfinished tools
// or private reasoning from the cut-off response.
func (a *Agent) interruptedStream(cause error, resp *llm.Response, step int) *Result {
	if resp != nil {
		if text := stripThink(resp.Message.Content); text != "" {
			a.msgs = append(a.msgs, llm.Message{Role: "assistant", Content: text})
		}
	}
	if errors.Is(cause, context.Canceled) {
		return a.partial("interrupted", step)
	}
	return a.partial("timeout", step)
}

// bestPartialAnswer returns the best salvageable text and whether it came from an
// assistant message (vs a synthesized tool-output fallback).
//
// Only the current Send counts: with a loaded history (every session turn) an
// earlier turn's answer would otherwise be returned — and folded into the
// transcript — as this turn's.
func (a *Agent) bestPartialAnswer() (string, bool) {
	msgs := a.thisSend()
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			// A reasoning-only tool call has no visible answer to salvage.
			if text := stripThink(msgs[i].Content); text != "" {
				return text, true
			}
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "tool" && strings.TrimSpace(msgs[i].Content) != "" {
			// Capped: the answer is folded into the session history, which a
			// 64 KB command output would push into a paid compaction every
			// round (the full output stays in the carried transcript).
			return "(stopped before a final answer; last tool output below)\n\n" + truncate(msgs[i].Content, 4000), false
		}
	}
	return "(stopped before producing any output)", false
}

// thisSend returns the messages after the current Send's user message. A
// compaction that folded that message into its summary starts the Send at
// the summary. Indexes are not kept: compaction and skill reminders reshape
// a.msgs mid-Send.
func (a *Agent) thisSend() []llm.Message {
	for i := len(a.msgs) - 1; i >= 0; i-- {
		m := a.msgs[i]
		if m.Role == "user" && (m.Content == a.sendInput || strings.HasPrefix(m.Content, "[Summary of earlier context]")) {
			return a.msgs[i+1:]
		}
	}
	return nil
}

// chat performs one worker model call (streaming or non-streaming) and returns
// how long the provider call took, so step events can separate model time from
// tool time. The duration covers the whole call, including stream consumption.
func (a *Agent) chat(ctx context.Context, opts llm.ChatOptions) (*llm.Response, time.Duration, error) {
	start := time.Now()
	if !a.Streaming {
		resp, err := a.Client.Chat(ctx, a.requestMessages(), opts)
		return resp, time.Since(start), err
	}
	wrote := false
	out := a.streamOut()
	resp, err := a.Client.ChatStream(ctx, a.requestMessages(), opts, func(s string) {
		wrote = true
		fmt.Fprint(out, s)
	})
	if wrote {
		fmt.Fprintln(out)
	}
	return resp, time.Since(start), err
}

// toolArgs best-effort-parses a tool call's JSON arguments (nil on empty/garbage) so
// the apply-guard can evaluate a conditionally-mutating tool's AppliesWhen predicate
// off the same wire bytes dispatch parsed.
func toolArgs(tc llm.ToolCall) map[string]any {
	s := strings.TrimSpace(tc.Function.Arguments)
	if s == "" {
		return nil
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(s), &m)
	return m
}

// toolStreamWriter returns a writer that renders a tool's live output to the
// agent's stream target, each line dim-prefixed so it reads as tool progress
// (not the model's answer), and mutex-guarded so concurrent tool calls in one
// step keep their lines intact.
// toolStreamWriter forwards a streaming tool's live output as "toolout"
// events (display-only; the JSONL trace skips them) so the terminal UI can show
// progress without the raw stream flooding the screen.
func (a *Agent) toolStreamWriter(callID string) io.Writer {
	return writerFunc(func(p []byte) (int, error) {
		a.emit(event.Event{Kind: "toolout", TaskID: a.Label, Model: a.Model,
			Tool: &event.ToolDetail{CallID: callID, Output: string(p)}})
		return len(p), nil
	})
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// dispatchAll runs one step's tool calls concurrently except for ordered
// plan updates, preserving result order. Calls
// that are identical within the step (same tool, same canonical arguments) run
// ONCE and share the result under each call's own id: cheap workers emit the
// same lookup twice in parallel (observed: deepseek issuing wordcraft
// list_commands twice in one step — 154 KB of reference entering the context
// twice, and an MCP server doing the work twice).
func (a *Agent) dispatchAll(ctx context.Context, calls []llm.ToolCall) ([]llm.Message, []int) {
	results := make([]llm.Message, len(calls))
	alias := dedupeToolCalls(calls)
	var wg sync.WaitGroup
	for i, tc := range calls {
		if alias[i] != i {
			continue
		}
		// A final_answer batched with work must wait until the model
		// has seen the results of that work.
		if tc.Function.Name == "final_answer" {
			results[i] = llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: premature}
			continue
		}
		// Plan updates replace each other. Apply them in transcript order
		// so the live plan agrees with the last result on resume.
		if tc.Function.Name == "todo_write" {
			results[i] = a.dispatch(ctx, tc)
			continue
		}
		wg.Add(1)
		go func(i int, tc llm.ToolCall) {
			defer wg.Done()
			results[i] = a.dispatch(ctx, tc)
		}(i, tc)
	}
	wg.Wait()
	for i := range calls {
		if j := alias[i]; j != i {
			r := results[j]
			r.ToolCallID = calls[i].ID
			// Keep one complete copy of large reads in the batch. The
			// duplicate still needs its own tool reply for API pairing.
			if r.Name == "read_file" && len(r.Content) > elideMinBytes && !strings.HasPrefix(r.Content, "ERROR:") {
				r.Content = fmt.Sprintf("[same read_file result as call #%d in this batch]", j+1)
			}
			results[i] = r
		}
	}
	return results, alias
}

// batchedWithWork reports whether a step that calls final_answer also makes
// calls other than bookkeeping (todo_write).
func batchedWithWork(calls []llm.ToolCall) bool {
	for _, tc := range calls {
		if n := tc.Function.Name; n != "final_answer" && n != "todo_write" {
			return true
		}
	}
	return false
}

// premature is the reply to a final_answer that came in the same step as
// other work, which has just been run.
const premature = "not accepted yet: the other tool calls in this step were run just now — check their results above, " +
	"then call final_answer again on its own"

// dedupeToolCalls maps each call to the index of the first identical call in the
// slice (itself when unique). Arguments compare canonically (key order and
// whitespace don't matter); unparseable arguments compare as raw text.
func dedupeToolCalls(calls []llm.ToolCall) []int {
	alias := make([]int, len(calls))
	if len(calls) < 2 {
		return alias
	}
	first := make(map[string]int, len(calls))
	var lastPlan string
	for i, tc := range calls {
		key := tc.Function.Name + "\x00" + canonicalArgs(tc.Function.Arguments)
		if tc.Function.Name == "todo_write" && key != lastPlan {
			// A -> B -> A must restore A. Only collapse a repeated plan
			// if no other plan update intervened.
			delete(first, lastPlan)
			lastPlan = key
		}
		if j, ok := first[key]; ok {
			alias[i] = j
			continue
		}
		first[key] = i
		alias[i] = i
	}
	return alias
}

func canonicalArgs(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return strings.TrimSpace(raw)
	}
	b, err := json.Marshal(v) // map keys marshal sorted
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return string(b)
}

// toolRun collects what one dispatched call produced for its "toolres" event:
// the short trace note, the raw result shown to the UI, and failure state.
type toolRun struct {
	note   string
	output string
	err    bool
}

// dispatch runs one tool call and brackets it with exactly one "tool" (start)
// and one "toolres" (end) event carrying the full call detail — the terminal
// UI renders cells from them and `open-agent show` expands them later. For a
// mutating tool the touched files are snapshotted before and diffed after.
func (a *Agent) dispatch(ctx context.Context, tc llm.ToolCall) llm.Message {
	if a.Verbose {
		fmt.Fprintf(os.Stderr, "  → %s(%s)\n", tc.Function.Name, truncate(tc.Function.Arguments, 140))
	}
	// The trace carries WHAT was called (arg digest), not just the tool name —
	// an orchestrator replaying a failed run needs to see which file/command/range
	// each step touched to diagnose where the worker went wrong.
	a.emit(event.Event{Kind: "tool", TaskID: a.Label, Model: a.Model,
		Text: tc.Function.Name + "(" + argDigest(tc.Function.Arguments) + ")",
		Tool: &event.ToolDetail{CallID: tc.ID, Name: tc.Function.Name, Args: capDetail(tc.Function.Arguments, maxDetailArgs)}})
	start := time.Now()
	snaps := a.snapshotEditTargets(tc)
	var run toolRun
	msg := a.dispatchSafely(ctx, tc, &run)
	if errors.Is(ctx.Err(), context.Canceled) {
		// Without this a command killed by Ctrl-C reads like any failure, and a
		// continued turn re-runs it — straight back into what the user stopped.
		msg.Content += "\n" + interruptedToolNote
	}
	det := &event.ToolDetail{CallID: tc.ID, Name: tc.Function.Name, Output: capDetail(run.output, maxDetailOutput),
		Err: run.err, DurMS: time.Since(start).Milliseconds()}
	if strings.HasPrefix(run.output, "exit error:") && tc.Function.Name == "bash" {
		// Non-zero exit, or killed by a signal (cancel, OOM, segfault).
		det.Err = true
		det.Exit, _ = commandExit(run.output)
	}
	if len(snaps) > 0 && !run.err {
		det.Diff, det.Added, det.Removed, det.NewFile = diffSnapshots(snaps)
	}
	a.emit(event.Event{Kind: "toolres", TaskID: a.Label, Model: a.Model, Text: run.note, Tool: det})
	return msg
}

// dispatchSafely is dispatchCall with a tool's panic turned into that call's
// error: the tool runs on its own goroutine, where a panic would kill the
// whole process — mid-session, with the terminal still in raw mode.
func (a *Agent) dispatchSafely(ctx context.Context, tc llm.ToolCall, run *toolRun) (msg llm.Message) {
	defer func() {
		if p := recover(); p != nil {
			text := fmt.Sprintf("ERROR: the %s tool crashed (%v) — a bug in the tool, not in your call; get the result another way", tc.Function.Name, p)
			run.err, run.note, run.output = true, tc.Function.Name+" crashed", text
			// Keep the full panic in the trace, but bound retries like other tool failures.
			msg = llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name,
				Content: a.guardResult(tc.Function.Name, tc.Function.Arguments, text)}
		}
	}()
	return a.dispatchCall(ctx, tc, run)
}

func (a *Agent) dispatchCall(ctx context.Context, tc llm.ToolCall, run *toolRun) llm.Message {
	reply := func(s string) llm.Message {
		return llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Function.Name, Content: s}
	}
	fail := func(note, output string) {
		run.note, run.output, run.err = note, output, true
	}

	tool, ok := a.Registry.Get(tc.Function.Name)
	if !ok {
		// Name the real tools: models hallucinate plausible names (go_build) and
		// a bare "unknown tool" costs a blind retry. Traced like any tool error.
		msg := fmt.Sprintf("ERROR: unknown tool %q; available tools: %s", tc.Function.Name, strings.Join(a.Registry.Names(), ", "))
		fail(tc.Function.Name+" ERROR: unknown tool", msg)
		return reply(a.guardResult(tc.Function.Name, tc.Function.Arguments, msg))
	}

	var args map[string]any
	if s := strings.TrimSpace(tc.Function.Arguments); s != "" {
		if err := json.Unmarshal([]byte(s), &args); err != nil {
			msg := fmt.Sprintf("ERROR: could not parse arguments JSON: %v", err)
			fail(tc.Function.Name+" ERROR: bad arguments JSON", msg)
			return reply(a.guardResult(tc.Function.Name, tc.Function.Arguments, msg))
		}
	}

	// No-op edit guard: an edit_file whose old_string == new_string, or an
	// apply_patch whose search and replace are identical, changes nothing. Weak
	// workers emit these over and over, burning steps while the tree stays clean,
	// so detect it BEFORE the handler runs: nothing is written, the model is told
	// why, and three such calls abort the task as a partial.
	if noopMsg := noopEditMessage(tc.Function.Name, args); noopMsg != "" {
		a.recordNoopEdit()
		fail(tc.Function.Name+" ERROR: no-op edit", noopMsg)
		return reply(a.guardResult(tc.Function.Name, tc.Function.Arguments, noopMsg))
	}

	// todo_write is DISPATCH-intercepted: it mutates the worker's in-task plan, so
	// it needs agent state the registry closure can't reach. The rendered list is
	// returned as the tool result, so the plan lives in the conversation (survives
	// compaction and --continue). The "tool" event already fired above; we add the
	// "toolres" event (like every other tool) so replay shows the result / errors.
	if tc.Function.Name == "todo_write" {
		items, hadEntries, ok := parseTodos(args)
		toolErr := ""
		switch {
		case !ok:
			toolErr = "ERROR: todo_write needs a 'todos' array of {content, status} items (status: pending|in_progress|done)"
		case hadEntries && len(items) == 0:
			// A garbage call (entries all unparseable) must NOT wipe the plan.
			toolErr = "ERROR: todo_write got no valid items — each needs a non-empty 'content'; the existing plan is unchanged"
		}
		if toolErr != "" {
			fail("todo_write "+toolErr, toolErr)
			return reply(a.guardResult("todo_write", tc.Function.Arguments, toolErr))
		}
		a.todoMu.Lock()
		a.todos = items
		a.todoMu.Unlock()
		rendered := renderTodos(items)
		run.note, run.output = fmt.Sprintf("todo_write ok %d items", len(items)), rendered
		out := a.guardResult("todo_write", tc.Function.Arguments, rendered)
		// LoadHistory restores the last successful plan from the result.
		// Keep the loop guard, but never replace a plan with its suppression stub.
		if !strings.HasPrefix(out, rendered) {
			return reply(rendered)
		}
		return reply(out)
	}

	// Prefer the streaming variant on a streaming turn so long commands (bash)
	// show live progress instead of appearing frozen until they finish. The live
	// writer is line-prefixed + mutex-guarded so concurrent tool calls in one
	// step don't garble each other.
	var res string
	var err error
	scripted := a.scriptTargets(tc.Function.Name, args)
	if tool.Stream != nil && a.Streaming {
		res, err = tool.Stream(ctx, args, a.toolStreamWriter(tc.ID))
	} else {
		res, err = tool.Handler(ctx, args)
	}
	if err != nil {
		// Tool errors are the diagnostic gold in a trace: record them verbatim
		// (truncated) so replay shows WHY a worker burned steps.
		errText := fmt.Sprintf("ERROR: %v", err)
		// A command that timed out still printed results until then (a
		// scan's hosts so far): dropping them wastes the whole run. The loop
		// guards fingerprint the error alone — partial output differs on
		// every retry and would hide a command that times out every time.
		partial := ""
		if strings.TrimSpace(res) != "" {
			partial = "\n--- output before the error ---\n" + res
		}
		fail(tc.Function.Name+" ERROR: "+truncate(err.Error(), 160), errText+partial)
		// noteStuck sees the RAW error (its fingerprint must not include
		// noteRepeat's changing "#N suppressed" text); noteRepeat then dedups
		// byte-identical calls on top.
		out := a.guardResult(tc.Function.Name, tc.Function.Arguments, errText)
		if strings.HasPrefix(out, errText) {
			out += partial
		}
		return reply(out)
	}
	if tool.Applies && declinedEditResult(res) {
		run.note, run.output = tc.Function.Name+" declined", res
		// Keep counting repeated calls, but never replace a refusal with a
		// generic duplicate stub. The apply guard and resumed history need it.
		a.guardResult(tc.Function.Name, tc.Function.Arguments, res)
		return reply(res)
	}
	// Result size feeds token-bloat diagnosis (an oversized read shows up here).
	// Informational web tools also record a short PREVIEW: research-quality
	// failures (stale/hallucinated facts) are undiagnosable from a byte count.
	resNote := fmt.Sprintf("%s ok %dch", tc.Function.Name, len(res))
	if tc.Function.Name == "web_search" || tc.Function.Name == "web_fetch" {
		resNote += " | " + truncate(strings.ReplaceAll(res, "\n", " "), 160)
	}
	run.note, run.output = resNote, res
	// File contents and successful command output can start with the
	// reserved error prefix. Keep the trace verbatim, but disambiguate
	// these data before the loop guards and ToolErrors inspect them.
	if (tc.Function.Name == "read_file" || tc.Function.Name == "bash") && strings.HasPrefix(res, "ERROR:") {
		res = "[" + tc.Function.Name + " output]\n" + res
	}
	// Post-edit verify hook: after a code worker successfully writes a .go file,
	// append a fast gofmt-parse finding so a syntax-breaking edit is caught on
	// this step. Best-effort and appended to res BEFORE noteRepeat so the note is
	// part of the fingerprint (an identical edit+finding still de-dupes).
	if note := a.postEditVerify(tc.Function.Name, tool, args); note != "" {
		res += note
	}
	if note := scriptEditVerify(scripted); note != "" {
		res += note
	}
	if tool.Applies && (tool.AppliesWhen == nil || tool.AppliesWhen(args)) {
		// A real mutation landed: the no-op streak (consecutive by intent) is over.
		a.repeatMu.Lock()
		a.noopEdits = 0
		a.repeatMu.Unlock()
	}
	return reply(a.guardResult(tc.Function.Name, tc.Function.Arguments, res))
}

// noopEditMessage returns the model-facing error when an edit call would change
// nothing (edit_file: old_string == new_string; apply_patch: any item's search ==
// replace), and "" when the call is a real edit. An empty old_string/search
// counts as NOT a no-op: that is a different error (the handler reports it).
func noopEditMessage(name string, args map[string]any) string {
	switch name {
	case "edit_file":
		if old := argStr(args, "old_string"); old != "" && old == argStr(args, "new_string") {
			return "ERROR: no-op edit: old_string and new_string are identical, so nothing would change. " +
				"The file is NOT modified. Re-read the file and make a real change, or call final_answer if the work is already done."
		}
	case "apply_patch":
		edits, err := parsePatchEdits(args)
		if err != nil {
			return "" // a malformed patch is the handler's error to report
		}
		// Only a batch of NOTHING but no-op blocks is a no-op call: the tool
		// skips a no-op block inside a real batch and applies the rest.
		noop := len(edits) > 0
		for _, e := range edits {
			if e.Search == "" || e.Search != e.Replace {
				noop = false
			}
		}
		if noop {
			return "ERROR: no-op edit: every block has identical search and replace, so nothing would change. " +
				"The file is NOT modified. Re-read the file and make a real change, or call final_answer if the work is already done."
		}
	}
	return ""
}

// recordNoopEdit counts a rejected no-op edit (repeatMu guards it, like the
// other loop guards) and aborts the run at 3: a worker that keeps resubmitting
// edits that change nothing is stuck, and each attempt costs a model round-trip
// while the tree stays clean.
func (a *Agent) recordNoopEdit() {
	a.repeatMu.Lock()
	defer a.repeatMu.Unlock()
	a.noopEdits++
	if a.noopEdits >= 3 && a.abortReason == "" {
		a.abortReason = "stuck: 3 no-op edits (old_string == new_string) — the worker keeps submitting edits that change nothing"
	}
}

// repeatRec remembers one (tool, args) call's result fingerprint, the step it
// was last seen, the original step when first seen, and how many identical repeats have occurred.
type repeatRec struct {
	sum        uint64
	step       int
	originStep int
	repeats    int
	turn       int // assistant turn (ordinal in msgs) that made the call
}

// noteRepeat handles repeated calls with byte-identical results: traces show
// cheap workers re-running the same glob/run_tests up to 5× in one run, paying
// a full model round-trip each time to relearn an unchanged result. First
// repeat gets an advisory note; from the second repeat on, the duplicated
// payload is SUPPRESSED entirely — an advisory alone did not break the loop in
// the field, and re-sending an unchanged payload both feeds the loop and bloats
// the context. Only literally-unchanged results are touched: re-running tests
// after an edit yields new output, a fresh fingerprint, and a clean pass-through.
// guardResult applies both loop guards to a RAW tool result. Both fingerprint
// the raw text: the stuck nudge carries a running count, so feeding its output
// into noteRepeat (as this once did) made every identical failing call look
// new — no suppression, no circuit breaker, 113 identical doc_open calls in the
// field. An identical repeat outranks the stuck nudge (same args, same result:
// there is nothing to "re-read literally", only to stop).
func (a *Agent) guardResult(name, rawArgs, raw string) string {
	stuck := a.noteStuck(name, raw)
	if out, repeated := a.noteRepeat(name, rawArgs, raw); repeated {
		return out
	}
	return stuck
}

func (a *Agent) noteRepeat(name, rawArgs, res string) (string, bool) {
	h := fnv.New64a()
	h.Write([]byte(res))
	sum := h.Sum64()
	// Match the within-step deduplication rule across steps too. Changes
	// to JSON formatting alone must not reset the loop guard.
	key := name + "\x00" + canonicalArgs(rawArgs)
	a.repeatMu.Lock()
	defer a.repeatMu.Unlock()
	if a.repeats == nil {
		a.repeats = map[string]repeatRec{}
	}
	prev, seen := a.repeats[key]
	turn := assistantTurns(a.msgs)
	// The earlier result is no longer in the request (elided to a stub that
	// says "re-run the tool"): re-running it is what the model was told to
	// do, not a loop.
	if seen && !a.keepToolResults() && len(res) > elideMinBytes && prev.turn <= elideCutTurns(a.msgs) {
		seen = false
	}
	if !seen || prev.sum != sum {
		a.repeats[key] = repeatRec{sum: sum, step: a.StepsTaken, originStep: a.StepsTaken, turn: turn}
		return res, false
	}
	rec := repeatRec{sum: sum, step: a.StepsTaken, originStep: prev.originStep, repeats: prev.repeats + 1, turn: turn}
	a.repeats[key] = rec
	if rec.repeats == 1 {
		return res + "\n[note: this exact call already returned this identical result — do not repeat it; act on the result you already have]", true
	}
	// Beyond nudging: a worker that has made the same call with the same result
	// this many times is not going to recover (observed: codestral calling
	// doc_open on an unreadable file 113 times until the step cap — $0.08 of
	// nothing). End the task as a partial so the orchestrator's retry can bring
	// a different model instead of burning the rest of the budget here.
	if rec.repeats+1 >= repeatAbortCalls && a.abortReason == "" {
		a.abortReason = fmt.Sprintf("stuck: %s was called %d times with identical arguments and got the identical result every time (since step %d)", name, rec.repeats+1, prev.originStep)
	}
	// Suppression must PRESERVE the ERROR: prefix — downstream, that prefix is
	// what routes a result into ToolErrors and, critically, what keeps a
	// repeatedly-FAILING mutating call from being miscounted by the apply guard
	// as a successful edit.
	prefix := ""
	if strings.HasPrefix(res, "ERROR:") {
		prefix = "ERROR: "
	}
	return prefix + fmt.Sprintf("[identical result #%d suppressed — this exact call has returned the same output every time since step %d; NOTHING has changed. Stop repeating it and take a different action toward the goal.]",
		rec.repeats+1, prev.originStep), true
}

// repeatAbortCalls is the number of equivalent (tool, args) calls with a
// byte-identical result after which the loop gives up on the task. With 4: call
// 1 runs normally, call 2 gets the advisory note, call 3 is suppressed, call 4
// aborts the task as a partial (the advisory nudge still comes first).
//
// Replayed offline over 946 traced task attempts (2026-12-03): 4 fires on 5
// attempts — 3 that never finished (saving 126 calls, incl. the 113-call
// doc_open loop at its 6th call) and 2 that recovered late from a genuine loop
// (identical glob / identical write_file error 4×). 3 fires 13× (9 recovered);
// 6 fires 3× but lets the loops run 2 calls longer.
const repeatAbortCalls = 4

// stuckRec tracks, per tool, how many times in a row the SAME error text came
// back while the arguments kept changing — the blind spot of noteRepeat, which
// only sees byte-identical calls.
type stuckRec struct {
	sum   uint64
	count int
}

// stuckThreshold is how many consecutive identical errors (with differing
// arguments) trigger the stronger nudge.
const stuckThreshold = 3

// stuckAbortCount: the same error this many times in a row (arguments varying)
// ends the task as a partial — the nudge did not land, and a worker was seen
// burning 103 steps on gridcraft set_cell/format_range argument errors. With 6
// the stuckThreshold (3) nudge still comes first, three more identical failures
// later the run is aborted. The same offline replay found no traced attempt
// where any value from 5 to 8 changes the outcome, so 6 stays the conservative
// choice until field data says otherwise.
const stuckAbortCount = 6

// noteStuck handles the loop noteRepeat cannot: a worker that re-issues a
// failing call with a DIFFERENT argument each time but gets the identical error
// back (traced live: a weak model tried doc_split six times varying only
// max_mb against "pass exactly one of every/before/bookmarks/max_mb"). From the
// third consecutive identical error the note tells the model to read the error
// literally instead of trying another value. The ERROR: prefix stays in place
// — the note is appended, so ToolErrors routing and the apply guard are
// unaffected. A success or a different error resets the counter.
func (a *Agent) noteStuck(name, res string) string {
	a.repeatMu.Lock()
	defer a.repeatMu.Unlock()
	if a.stuck == nil {
		a.stuck = map[string]stuckRec{}
	}
	if !strings.HasPrefix(res, "ERROR:") {
		delete(a.stuck, name)
		return res
	}
	h := fnv.New64a()
	h.Write([]byte(res))
	sum := h.Sum64()
	rec := a.stuck[name]
	if rec.sum != sum {
		a.stuck[name] = stuckRec{sum: sum, count: 1}
		return res
	}
	rec.count++
	a.stuck[name] = rec
	if rec.count >= stuckAbortCount && a.abortReason == "" {
		a.abortReason = fmt.Sprintf("stuck: %s returned the same error %d times in a row while the arguments kept changing", name, rec.count)
	}
	if rec.count < stuckThreshold {
		return res
	}
	return res + fmt.Sprintf("\n[note: %s has returned this SAME error %d times in a row even though you changed the arguments each time — "+
		"the error message itself states what is wrong; re-read it literally and change THAT, do not retry with another value]", name, rec.count)
}

// argDigest compresses a tool call's raw JSON arguments into a short, readable
// summary for the event trace: scalar values are kept (truncated), bulky payloads
// (content, old_string, …) are reduced to their length. Never fails — a parse
// error just yields a truncated raw string.
func argDigest(rawJSON string) string {
	var m map[string]any
	if json.Unmarshal([]byte(rawJSON), &m) != nil || len(m) == 0 {
		return truncate(strings.TrimSpace(rawJSON), 80)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if len(v) > 48 {
				// Identifying keys (paths, URLs, names) keep their TAIL — a
				// trace showing "path:99ch" can't tell WHICH file was touched.
				switch k {
				case "path", "file", "url", "name", "pattern":
					start := len(v) - 45
					for start < len(v) && !utf8.RuneStart(v[start]) {
						start++
					}
					parts = append(parts, k+"=…"+v[start:])
				default:
					parts = append(parts, fmt.Sprintf("%s:%dch", k, len(v)))
				}
			} else {
				parts = append(parts, k+"="+v)
			}
		case float64:
			parts = append(parts, fmt.Sprintf("%s=%g", k, v))
		case bool:
			parts = append(parts, fmt.Sprintf("%s=%t", k, v))
		default:
			parts = append(parts, k+"=…")
		}
	}
	return truncate(strings.Join(parts, " "), 160)
}

// needApplyNudge reports whether the worker is trying to complete a code task
// without having written any change, and still has a nudge left. Pure + bounded.
func (a *Agent) needApplyNudge() bool {
	if !a.RequireApply || a.applied || a.declinedEdit || a.applyNudges >= maxApplyNudges {
		return false
	}
	if a.TreeChanged != nil && a.TreeChanged() {
		a.applied = true
		return false
	}
	return true
}

// nudgeApply re-prompts the worker to APPLY its change (rather than just describe
// it), as a user turn — keeping the cached system/tool prefix byte-stable. Bounded
// by maxApplyNudges; the text gives an explicit escape for a genuine no-change task.
func (a *Agent) nudgeApply() {
	a.applyNudges++
	a.emit(event.Event{Kind: "task", TaskID: a.Label, Text: "apply-nudge"})
	a.msgs = append(a.msgs, llm.Message{Role: "user", Content: applyNudgeText})
}

const applyNudgeText = "You have not written any change to disk yet — you only described or generated code. " +
	"A task is NOT complete until the change is on disk: apply it now with edit_file (preferred) or write_file. " +
	"Do NOT re-run code_consensus — apply the code you already produced. " +
	"EXCEPTION: if you have VERIFIED the goal is already satisfied (the required change exists and the tests/" +
	"acceptance pass), call final_answer saying exactly that — NEVER revert, delete, or redo existing working " +
	"code just to have something to write."

func finalAnswer(calls []llm.ToolCall) (string, bool) {
	for _, tc := range calls {
		if tc.Function.Name == "final_answer" {
			var args map[string]any
			_ = json.Unmarshal([]byte(tc.Function.Arguments), &args)
			if ans, _ := args["answer"].(string); ans != "" {
				return ans, true
			}
			// Salvage a mistyped schema: if the args hold exactly one non-empty
			// string (e.g. {"text": ...} or {"final_answer": ...}), that's the answer.
			var sole string
			for _, v := range args {
				if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
					if sole != "" {
						sole = "" // ambiguous: two string fields — don't guess
						break
					}
					sole = s
				}
			}
			return sole, true
		}
	}
	return "", false
}

// salvageNoSummary rewrites an EMPTY answer on a run that DID apply edits into an
// explicit success-without-summary: the work is on disk (files_changed proves it),
// so reporting it as a failure would poison the model's rating for a harness
// reason, not a quality one — the dashboard experiment showed exactly that
// false-negative benching a healthy cheap model. stop_reason "no_summary" tells
// the caller the prose is missing, not the work.
func (a *Agent) salvageNoSummary(r *Result) {
	if strings.TrimSpace(r.Answer) != "" || a.editsApplied == 0 {
		return
	}
	r.Answer = fmt.Sprintf("(applied %d edit(s); the worker emitted no final summary)", a.editsApplied)
	if r.StopReason == "" {
		r.StopReason = "no_summary"
	}
}

// sanitizeToolCallArgs repairs, IN THE STORED HISTORY ONLY, tool calls whose
// Arguments are not valid JSON. Weak models occasionally emit truncated or
// unbalanced argument strings; the dispatch layer correctly errors on them, but
// the malformed assistant message would stay in the conversation and some
// providers then 400 EVERY subsequent request ("invalid request error") — a
// dead run at the very next step (observed twice in the field with
// qwen3-coder-next). Dispatch still sees the original string, so the model
// gets the corrective parse-error reply.
func sanitizeToolCallArgs(msg *llm.Message) {
	repaired := false
	for i, tc := range msg.ToolCalls {
		raw := strings.TrimSpace(tc.Function.Arguments)
		if raw == "" || json.Valid([]byte(raw)) {
			continue
		}
		if !repaired {
			// The stored message shares its call slice with the pending dispatch.
			msg.ToolCalls = slices.Clone(msg.ToolCalls)
		}
		fixed, _ := json.Marshal(map[string]string{"_malformed_args": truncate(raw, 400)})
		msg.ToolCalls[i].Function.Arguments = string(fixed)
		repaired = true
	}
	// A repaired message is no longer the model's verbatim output — captured
	// reasoning paired with it would violate the provider's "sequence must match
	// the original request" contract (signed/encrypted blocks may be validated)
	// and could 400 every subsequent request. Dropping reasoning is the
	// documented-safe direction.
	if repaired {
		msg.Reasoning = ""
		msg.ReasoningDetails = nil
	}
}

// poisonedToolCall reports whether an API error means the conversation HISTORY
// was rejected because of a tool call already in it (OpenRouter/provider 400s
// like `invalid tool call provided in messages[17].tool_calls[0]: too long`,
// `too many tool calls`, or the generic `invalid request error` some providers
// return for a malformed call in history) — retrying the same history can never
// succeed. The generic phrase can also cover non-history 400s; the recovery is
// bounded to one exchange-drop per Send, so a misfire costs one retry.
func poisonedToolCall(ae *llm.APIError) bool {
	if ae.Status != 400 && ae.Status != 200 {
		return false
	}
	body := strings.ToLower(ae.Body)
	return strings.Contains(body, "invalid tool call") || strings.Contains(body, "too many tool calls") ||
		strings.Contains(body, "invalid request error")
}

// dropLastToolExchange removes the most recent assistant message that carries
// tool calls PLUS every tool-result message after it, restoring a history the
// provider will accept again. Returns false when there is no such exchange.
func (a *Agent) dropLastToolExchange() bool {
	for i := len(a.msgs) - 1; i >= 0; i-- {
		if a.msgs[i].Role == "assistant" && len(a.msgs[i].ToolCalls) > 0 {
			a.beforeHistoryEdit(i)
			kept := a.msgs[:i]
			for j := i + 1; j < len(a.msgs); j++ {
				if a.msgs[j].Role != "tool" {
					kept = append(kept, a.msgs[j])
				}
			}
			a.msgs = kept
			return true
		}
	}
	return false
}

// Only leading reasoning blocks are hidden. A literal closing tag in an
// explanation must not erase the answer and trigger an empty-answer retry.
// An unfinished leading block has no visible text yet.
func stripThink(s string) string {
	s = strings.TrimSpace(s)
	for strings.HasPrefix(s, "<think>") {
		_, rest, _ := strings.Cut(s, "</think>")
		s = strings.TrimSpace(rest)
	}
	return s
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
