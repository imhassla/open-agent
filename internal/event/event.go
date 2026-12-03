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
	SkillName        string `json:",omitempty"` // skill load/read identity, never instruction contents
	SkillSource      string `json:",omitempty"` // canonical SKILL.md path
	TS               int64
}

// Emitter receives events. Implementations must be safe for concurrent use.
type Emitter interface {
	Emit(Event)
}

// NopEmitter discards events.
type NopEmitter struct{}

func (NopEmitter) Emit(Event) {}
