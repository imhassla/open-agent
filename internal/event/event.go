// Package event is a stdlib-only leaf: the structured event type and Emitter
// interface the agent and orchestrator emit through. Sinks (JSONL, live render)
// live in higher packages so this stays import-cycle-free.
package event

// Event is one structured observation from a run (a step, tool call, model call).
type Event struct {
	RunID  string
	TaskID string
	// Kind is the event category: "step" | "tool" | "model" | "plan" |
	// "task" | "llm" | ... The "llm" kind is a non-worker-step model call
	// (orchestrator/auxiliary) that carries Model, Tokens, CachedTokens,
	// Cost and Phase (plus TaskID when the call is task-scoped).
	Kind         string
	Model        string
	Step         int
	Tokens       int
	CachedTokens int // prompt tokens served from the provider cache (0 if unknown)
	Cost         float64
	Text         string
	// Phase is the role/phase label of an LLM call: "plan", "plan-judge",
	// "critic", "replan", "intent", "compact", ...
	Phase            string `json:",omitempty"`
	PromptTokens     int    `json:",omitempty"`
	CompletionTokens int    `json:",omitempty"`
	// Provider is the upstream OpenRouter routed a step to: prompt caches are
	// per provider, so a cache miss mid-run shows up as a provider change.
	Provider string `json:",omitempty"`
	// ElapsedMS is the measured wall-clock duration of the model call that
	// produced this event (0 on legacy traces that predate timing, or when the
	// call was never made). It measures only the provider round-trip, not tool
	// work, so replay can separate slow model calls from slow tools.
	ElapsedMS   int64  `json:",omitempty"`
	SkillName   string `json:",omitempty"` // skill load/read identity, never instruction contents
	SkillSource string `json:",omitempty"` // canonical SKILL.md path
	// Tool carries the full detail of a tool call on "tool" (start: CallID,
	// Name, Args) and "toolres" (end: Output, Err, Exit, DurMS, Diff) events,
	// and the live output chunk on "toolout" — what the terminal UI renders as
	// collapsible cells and `open-agent show` expands. Text stays the short
	// digest older readers (replay, trace analysis) rely on.
	Tool *ToolDetail `json:",omitempty"`
	TS   int64
}

// ToolDetail is the structured payload of a tool event. Large fields are
// capped by the producer (see agent.capDetail) so traces stay bounded.
type ToolDetail struct {
	CallID string `json:",omitempty"`
	Name   string `json:",omitempty"`
	Args   string `json:",omitempty"` // raw JSON arguments
	Output string `json:",omitempty"` // tool result (end) or live chunk (toolout)
	Err    bool   `json:",omitempty"` // the call failed (tool error, non-zero exit)
	Exit   int    `json:",omitempty"` // command exit status when known (bash)
	DurMS  int64  `json:",omitempty"`
	// Diff is a numbered line diff of the files a mutating call changed, one
	// line per entry: "F path" starts a file, then "+N text", "-N text",
	// " N text" (context) or "~" (skipped unchanged run). Added/Removed total it.
	Diff    string `json:",omitempty"`
	Added   int    `json:",omitempty"`
	Removed int    `json:",omitempty"`
	NewFile bool   `json:",omitempty"`
}

// Emitter receives events. Implementations must be safe for concurrent use.
type Emitter interface {
	Emit(Event)
}

// NopEmitter discards events.
type NopEmitter struct{}

func (NopEmitter) Emit(Event) {}
