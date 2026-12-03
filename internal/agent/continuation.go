package agent

import (
	"encoding/json"

	"github.com/imhassla/open-agent/internal/llm"
)

// ContinuationNote prefixes the user message that resumes a carried-over
// transcript, so the model picks up where it stopped instead of re-surveying.
const ContinuationNote = "(Continuing the previous turn, which was cut short. Your earlier tool calls and their results are above — " +
	"do not re-read files you already have unless you changed them since; pick up from the last unfinished step.)\n\n"

// MaxCarryBytes bounds a carried-over transcript (see Transcript). Past this a
// continuation falls back to the folded dialog: re-sending a huge transcript
// costs more than re-reading the few files the next turn actually needs.
const MaxCarryBytes = 512 * 1024

// Transcript returns the worker's full conversation after its system prompt and
// preamble — every user turn, assistant message and tool result — ready to be
// fed to LoadHistory of a fresh worker of the same role. It is how a turn cut
// short by the step/cost cap is CONTINUED instead of restarted: the next worker
// sees the files it already read and the edits it already made, so it does not
// re-read the tree, and the unchanged prefix hits the provider's prompt cache.
//
// The tail is trimmed to a well-formed point: an assistant tool call whose
// results are not all present (an interrupt mid-tool) is dropped together with
// its partial results, since providers reject unanswered tool calls. Returns
// nil when the current Send ran no tool (nothing gathered worth carrying) or
// the serialized transcript exceeds MaxCarryBytes.
func (a *Agent) Transcript() []llm.Message {
	skip := 0
	if len(a.msgs) > 0 && a.msgs[0].Role == "system" {
		skip = 1
		if a.Preamble != "" && len(a.msgs) > 1 && a.msgs[1].Role == "user" && a.msgs[1].Content == a.Preamble {
			skip = 2
		}
	}
	if a.toolResultsThisSend == 0 {
		// The turn failed or stopped before any tool ran (provider error at step
		// 1, an answer cut at max_tokens): there is no gathered context to carry,
		// and "your earlier tool calls are above" would be false.
		return nil
	}
	msgs := wellFormedPrefix(a.msgs[skip:])
	if len(msgs) == 0 || wireBytes(msgs) > MaxCarryBytes {
		return nil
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
