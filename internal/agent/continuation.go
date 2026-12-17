package agent

import (
	"encoding/json"
	"strings"

	"github.com/imhassla/open-agent/internal/llm"
)

// ContinuationNote prefixes the user message that resumes a carried-over
// transcript, so the model picks up where it stopped instead of re-surveying.
const ContinuationNote = "(Continuing the previous turn, which was cut short. Your earlier tool calls and their results are above — " +
	"do not re-read files you already have unless you changed them since; pick up from the last unfinished step.)\n\n"

// ContinuationNoteFor is the resume prefix for a transcript cut short for
// reason — a Result.StopReason, or "error: …" for a turn that failed. Only a
// budget stop (steps, cost, length) means "pick up where you stopped": after a
// Ctrl-C the user's next message decides what happens (it is often a
// correction), and after a loop-guard stop resuming the last step is exactly
// the loop. Telling the model to continue in those cases kept it re-entering
// the work the user had just interrupted, turn after turn.
func ContinuationNoteFor(reason string) string {
	switch {
	case reason == "interrupted":
		return "(The user interrupted your previous turn (Ctrl-C) before it finished. Its tool calls and results are above — " +
			"use them instead of re-reading files you already have. Act on the user's message below: it may continue, change " +
			"or cancel that work, so resume the earlier work only if the message asks for it, and never re-run a command marked " +
			"[interrupted] unchanged unless asked.)\n\n"
	case strings.HasPrefix(reason, "stuck"):
		return "(Your previous turn was stopped by the loop guard — " + reason + ". Its tool calls and results are above. " +
			"Do NOT repeat that action: re-read the files involved to see their CURRENT content, then take a different approach.)\n\n"
	case reason == "no_action":
		return "(Your previous turn ended with you announcing a step without taking it. Its tool calls and results are above. " +
			"Take that step now with a tool call — do not describe it first.)\n\n"
	case reason == "repetition":
		return "(Your previous turn was stopped because your replies kept repeating the same sentences instead of acting. " +
			"Its tool calls and results are above. Do not describe what you are about to do — make the next tool call directly.)\n\n"
	case strings.HasPrefix(reason, "error"):
		return "(Your previous turn failed (" + reason + "). Its tool calls and results are above; files you edited may have " +
			"changed since you read them, so re-read a file before editing it again.)\n\n"
	}
	return ContinuationNote
}

// interruptedToolNote is appended to the result of a tool call that was
// running when the turn was canceled.
const interruptedToolNote = "[interrupted: the turn was stopped (Ctrl-C or cancellation) while this call was running — it may not have finished]"

// guardRecoveryNote is the one recovery round GuardRecovery grants.
func guardRecoveryNote(reason string) string {
	return "(loop guard: " + reason + ". Stop repeating it. Re-read the files involved to see their CURRENT content and take a " +
		"different approach. If something outside your control blocks you, call final_answer and say what blocks you.)"
}

// ForgetCarriedApplied makes edits in a loaded transcript not count as this
// worker's own applied change (a verify-retry must change something).
func (a *Agent) ForgetCarriedApplied() { a.carriedApplied = false }

// MaxCarryBytes bounds the JSON message array carried into a new worker.
const MaxCarryBytes = 512 * 1024

// HasToolResults distinguishes a failed first request from a completed
// tool batch whose transcript is too large to carry into another turn.
func (a *Agent) HasToolResults() bool { return a.toolResultsThisSend > 0 }

// Transcript copies completed exchanges without the system prompt or preamble.
// If stubbing old tool output is insufficient, preserve user messages and
// a recent suffix containing the latest complete tool batch. Return nil when
// no tool ran, the minimum context cannot fit, or shortening is disabled
// and the original context exceeds the limit.
func (a *Agent) Transcript() []llm.Message {
	skip := 0
	if len(a.msgs) > 0 && a.msgs[0].Role == "system" {
		skip = 1
		if a.Preamble != "" && len(a.msgs) > 1 && a.msgs[1].Role == "user" && a.msgs[1].Content == a.Preamble {
			skip = 2
		}
	}
	if !a.HasToolResults() {
		// The turn failed or stopped before any tool ran (provider error at step
		// 1, an answer cut at max_tokens): there is no gathered context to carry,
		// and "your earlier tool calls are above" would be false.
		return nil
	}
	msgs := wellFormedPrefix(a.msgs[skip:])
	if len(msgs) == 0 {
		return nil
	}
	if wireBytes(msgs) > MaxCarryBytes {
		if elideDisabled() {
			return nil
		}
		msgs = elideOldToolResults(msgs)
		if wireBytes(msgs) > MaxCarryBytes {
			return boundedTranscriptFallback(msgs)
		}
	}
	out := make([]llm.Message, len(msgs))
	copy(out, msgs)
	return out
}

// wireBytes is the serialized size of msgs — Content alone misses tool-call
// arguments (whole files for write_file) and replayed reasoning.
func wireBytes(msgs []llm.Message) int {
	data, err := json.Marshal(msgs)
	if err != nil {
		return MaxCarryBytes + 1
	}
	return len(data)
}

// wellFormedPrefix returns the longest prefix of msgs in which every assistant
// tool call is followed by a tool result for each of its call IDs.
func wellFormedPrefix(msgs []llm.Message) []llm.Message {
	end := len(msgs)
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			continue
		}
		want := make(map[string]bool, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			want[tc.ID] = true
		}
		j := i + 1
		for ; j < len(msgs) && msgs[j].Role == "tool"; j++ {
			delete(want, msgs[j].ToolCallID)
		}
		if len(want) > 0 {
			end = i
			break
		}
		i = j - 1
	}
	return msgs[:end]
}

// SteerNote prefixes a message the user sent while the turn was running.
const SteerNote = "(The user sent this while you were working. Take it into account from now on — it may add to, " +
	"correct or redirect the task; if it asks a question, answer it in your final answer.)\n\n"
