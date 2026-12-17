package agent

import (
	"fmt"
	"os"
	"strings"

	"github.com/imhassla/open-agent/internal/llm"
)

const (
	// elideKeepTurns is the number of newest assistant turns whose tool results
	// are always kept verbatim.
	elideKeepTurns = 4
	// elideChunk quantises how many old turns become eligible at a time, so the
	// request prefix only changes once every elideChunk steps (cache friendly).
	elideChunk = 4
	// elideMinBytes is the size below which a tool result is not worth stubbing.
	elideMinBytes = 2048
)

// stubPrefix marks a tool result that has already been replaced by a stub.
const stubPrefix = "[earlier "

// elideMinContext is the total number of bytes of message Content below which
// nothing is elided. Elision invalidates the cached prompt prefix, so it only
// pays for itself in long sessions; on short/medium transcripts the cache
// break costs more than the bytes saved. Since transcripts only grow, once the
// gate is crossed it stays open. It is a var (not a const) so tests can lower
// it.
//
// Evidence for 160 KB (2026-12-03): live A/B runs showed elision making medium
// sessions MORE expensive, while an offline billing replay of 1038 traced
// sessions under a perfect prefix cache showed at most ~2% token savings even
// with no gate (cache at 10% of input price) — so the live loss is behavioral
// (stubbed results get re-read), not billing. No traced session reached 160 KB
// (3 reached 80 KB): the gate keeps elision as a safety valve for rare huge
// transcripts and out of ordinary runs.
var elideMinContext = 160 * 1024

// contextBytes returns the total number of bytes of message Content in msgs.
func contextBytes(msgs []llm.Message) int {
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
	}
	return total
}

// Keep the cached prefix stable on Flash 1214. Replacing earlier results
// caused repeated reads on long coding tasks. Window compaction and the
// separate size limit on saved transcripts still apply.
func (a *Agent) keepToolResults() bool {
	return a.Model == llm.DeepSeekCoder && os.Getenv("OPEN_AGENT_NO_ELIDE") != "0"
}

func (a *Agent) requestMessages() []llm.Message {
	if a.keepToolResults() {
		return a.msgs
	}
	return elideOldToolResults(a.msgs)
}

// elideDisabled is the runtime kill-switch check (read per call so tests can
// flip it with t.Setenv and long-lived daemons honor a restart-free env change
// from a wrapper script).
func elideDisabled() bool {
	return os.Getenv("OPEN_AGENT_NO_ELIDE") == "1"
}

// elideCutTurns is how many of the oldest assistant turns have their large
// tool results elided in the next request (0 = none: the context is under
// elideMinContext, too few turns, or elision is off).
func elideCutTurns(msgs []llm.Message) int {
	if elideDisabled() || contextBytes(msgs) < elideMinContext {
		return 0
	}
	assistants := assistantTurns(msgs)
	if assistants <= elideKeepTurns+elideChunk-1 {
		return 0
	}
	return max(((assistants-elideKeepTurns)/elideChunk)*elideChunk, 0)
}

func assistantTurns(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

// elideOldToolResults returns a request-ready copy of msgs in which old, large
// tool results are replaced by short stubs. It never mutates msgs or its
// elements and never touches system, user or assistant messages.
//
// Only the oldest assistant turns are eligible, in quantised jumps of
// elideChunk, so an elided result is always elided identically on every later
// request: the stub text depends solely on the original message, and the
// eligible set only grows in chunks of elideChunk turns. This keeps the
// request prefix stable enough for prompt caching.
func elideOldToolResults(msgs []llm.Message) []llm.Message {
	if elideDisabled() {
		return msgs
	}

	cutTurns := elideCutTurns(msgs)
	if cutTurns <= 0 {
		return msgs
	}

	// cut is the index of the (cutTurns+1)-th assistant message.
	cut := -1
	seen := 0
	for i, m := range msgs {
		if m.Role == "assistant" {
			seen++
			if seen == cutTurns+1 {
				cut = i
				break
			}
		}
	}
	if cut < 0 {
		return msgs
	}

	// The stub names the call it replaces, so the model can re-run exactly
	// that call (the same read_file range) rather than guess.
	// Call IDs are local to the assistant batch. A later step may reuse
	// the same ID for a different call, even when earlier stubs are cached.
	args := map[string]string{}
	var out []llm.Message
	for i := 0; i < cut; i++ {
		m := msgs[i]
		if m.Role == "assistant" {
			clear(args)
			for _, tc := range m.ToolCalls {
				args[tc.ID] = tc.Function.Arguments
			}
			continue
		}
		if m.Role != "tool" || len(m.Content) <= elideMinBytes {
			continue
		}
		if m.Name == "todo_write" || m.Name == "final_answer" {
			continue
		}
		if len(m.Content) >= len(stubPrefix) && m.Content[:len(stubPrefix)] == stubPrefix {
			continue
		}
		if out == nil {
			out = make([]llm.Message, len(msgs))
			copy(out, msgs)
		}
		// LoadHistory uses these prefixes to distinguish a successful
		// mutation from a failed or declined one. Never invite a retry of
		// a rejected edit or discard the fact that the tool failed.
		switch {
		case strings.HasPrefix(m.Content, "ERROR:"):
			out[i].Content = fmt.Sprintf("%.200s… [remaining output elided]", m.Content)
			continue
		case strings.HasPrefix(m.Content, rejectedPrefix):
			out[i].Content = rejectMsg("[path elided]")
			continue
		case strings.HasPrefix(m.Content, commandRejectMsg):
			out[i].Content = commandRejectMsg
			continue
		}
		name := m.Name
		if name == "" {
			name = "tool"
		}
		call := ""
		if a := strings.TrimSpace(args[m.ToolCallID]); a != "" && a != "{}" {
			call = " (it was called with " + truncate(a, 200) + ")"
		}
		out[i].Content = fmt.Sprintf("[earlier %s output elided, %d bytes — re-run the tool if you need it%s]", name, len(m.Content), call)
	}

	if out == nil {
		return msgs
	}
	return out
}
