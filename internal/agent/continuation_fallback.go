package agent

import (
	"encoding/json"

	"github.com/imhassla/open-agent/internal/llm"
)

// omittedHistoryNote is the synthetic user message inserted by the bounded
// fallback when earlier exchanges had to be dropped. It tells the model that
// history is missing without asserting that any omitted action succeeded.
const omittedHistoryNote = "(Earlier exchanges were omitted to fit the saved history limit. " +
	"Verify current state before relying on or repeating earlier actions.)"

// Reserve all user messages, then walk backward until the next non-user
// message would overflow the serialized limit. Only commit cuts between
// complete exchanges. Each message is sized at most once.
func boundedTranscriptFallback(msgs []llm.Message) []llm.Message {
	notice := llm.Message{Role: "user", Content: omittedHistoryNote}
	remaining := MaxCarryBytes - wireBytes([]llm.Message{notice})
	reserve := func(m llm.Message) bool {
		b, err := json.Marshal(m)
		remaining -= len(b) + 1 // comma separating this message from the rest
		return err == nil && remaining >= 0
	}
	for _, m := range msgs {
		if m.Role == "user" && !reserve(m) {
			return nil
		}
	}
	start := -1
	haveBatch := false
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == "user" {
			continue
		}
		if !reserve(m) {
			break
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			haveBatch = true
		}
		if haveBatch && m.Role != "tool" {
			start = i
		}
	}
	if start < 0 {
		return nil
	}
	var out []llm.Message
	for _, m := range msgs[:start] {
		if m.Role == "user" {
			out = append(out, m)
		}
	}
	out = append(out, notice)
	return append(out, msgs[start:]...)
}
