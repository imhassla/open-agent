package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
)

// compactKeepRecent is how many trailing messages to preserve verbatim.
const compactKeepRecent = 6

// SummarizeSystemPrompt is the shared instruction for compressing a transcript
// into a dense note — used by the agent-loop compaction and the interactive
// session's summary-fold so both worded identically.
const SummarizeSystemPrompt = "Summarize the following agent transcript into a compact, " +
	"information-dense note that preserves all decisions, facts discovered, file paths, commands " +
	"run and their outcomes, and any open threads. Start with the user's goal and what remains to do; " +
	"list the files read and the files edited (with line ranges and what changed), noting that their " +
	"text is no longer in context: re-read the exact range before editing any of them again. " +
	"Be concise but lossless on load-bearing detail."

// summaryPrefix opens the message a compaction leaves in place of the turns
// it summarized.
const summaryPrefix = "[Summary of earlier context]\n"

// Only a summary with an agent-appended checklist may restore plan state.
const summaryWithPlan = "summary_with_plan"

// compactModel is the cheap model used to summarize (family-specific when set).
func (a *Agent) compactModel() string {
	if a.CompactModel != "" {
		return a.CompactModel
	}
	return llm.ModelCheap
}

// compact summarizes older conversation turns into a single message via the cheap
// model, preserving the system prompt and the most recent turns. It only ever
// removes COMPLETE turns and never splits a tool_call from its tool_result (which
// would make the next request 400): the kept tail is walked back so it never
// starts on an orphaned tool message.
func (a *Agent) compact(ctx context.Context, bud *budget.Budget) error {
	if len(a.msgs) < compactKeepRecent+3 {
		return nil // too short to bother
	}

	// The preamble (date, working directory, fault hints) must SURVIVE compaction
	// verbatim: summarizing it away silently re-enables the exact failure modes it
	// exists to prevent (hallucinated absolute paths, training-cutoff anchoring)
	// for every step after the first compaction of a long run.
	head := 1 // system
	if a.Preamble != "" && len(a.msgs) > 1 && a.msgs[1].Role == "user" && a.msgs[1].Content == a.Preamble {
		head = 2 // system + preamble
	}

	keepFrom := len(a.msgs) - compactKeepRecent
	for keepFrom > head && a.msgs[keepFrom].Role == "tool" {
		keepFrom-- // never start the tail on a tool result (its tool_call must precede it)
	}
	if keepFrom <= head {
		return nil
	}

	middle := a.msgs[head:keepFrom]
	if len(middle) == 0 {
		return nil
	}

	// NOTE: compaction rebuilds the middle as plain text, so any captured
	// reasoning fields (Message.Reasoning/ReasoningDetails — the MiniMax
	// interleaved-thinking replay, see internal/llm/reasoning.go) are dropped
	// for the summarized turns. That is acceptable: replay matters most for the
	// live tool-calling tail, which is kept verbatim.
	// Preserve the latest matching request, including image-only turns.
	// A repeated prompt can carry a different attachment each time. If the
	// current request is already in the tail, keep no older copy of it.
	var task *llm.Message
	for i := len(a.msgs) - 1; i >= head; i-- {
		m := &a.msgs[i]
		if m.Role == "user" && m.Content == a.sendInput {
			if i < keepFrom {
				task = m
			}
			break
		}
	}
	var sb strings.Builder
	for i, m := range middle {
		if &middle[i] == task {
			continue
		}
		content := m.Content
		if len(m.ToolCalls) > 0 {
			names := make([]string, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				names = append(names, tc.Function.Name)
			}
			content = "(called tools: " + strings.Join(names, ", ") + ") " + content
		}
		if strings.TrimSpace(content) == "" {
			continue
		}
		limit := 2000
		if strings.HasPrefix(content, summaryPrefix) {
			limit = 12000 // an earlier compaction's summary: cut to 2000 it loses most of the run
		}
		fmt.Fprintf(&sb, "%s: %s\n", m.Role, truncate(content, limit))
	}

	// The current task may be the only message between preamble and tail.
	if sb.Len() == 0 {
		return nil
	}

	limit, stop := completionBudget(bud, a.compactModel(), 2048)
	if stop != "" {
		return fmt.Errorf("compaction budget exhausted: %s", stop)
	}
	resp, err := a.Client.Chat(ctx, []llm.Message{
		{Role: "system", Content: SummarizeSystemPrompt},
		{Role: "user", Content: sb.String()},
	}, llm.ChatOptions{Model: a.compactModel(), MaxTokens: limit})
	if err != nil {
		return err
	}

	// Account for the summarization call against totals and the shared budget —
	// compaction is the long-run path and its spend must not escape the ceiling.
	cost := resp.Usage.Cost
	if cost == 0 {
		cost = llm.CostUSD(a.compactModel(), resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	total := resp.Usage.EffectiveTotal()
	a.TotalCost += cost
	a.TotalTokens += total
	if bud != nil {
		bud.ChargeUsage(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens, cost)
	}
	a.emit(event.Event{Kind: "llm", Phase: "compact", TaskID: a.Label, Model: a.compactModel(),
		Tokens: total, PromptTokens: resp.Usage.PromptTokens,
		CompletionTokens: resp.Usage.CompletionTokens, CachedTokens: resp.Usage.CachedTokens(), Cost: cost})

	// A nonempty prefix can still omit crucial instructions. Charge the
	// generation above but keep the original messages on truncation.
	if resp.FinishReason == "length" {
		return fmt.Errorf("compaction produced a truncated summary")
	}
	summary := VisibleSummary(resp.Message.Content)
	if summary == "" {
		return fmt.Errorf("compaction produced an empty summary")
	}

	note := llm.Message{Role: "user", Content: summaryPrefix + summary}
	if plan := remainingPlan(a.todos); plan != "" {
		note.Name = summaryWithPlan
		note.Content += "\n\n" + plan
	}

	compacted := make([]llm.Message, 0, head+2+compactKeepRecent)
	compacted = append(compacted, a.msgs[:head]...) // system (+ preamble, verbatim)
	if task != nil {
		compacted = append(compacted, *task)
	}
	compacted = append(compacted, note)
	tail := append([]llm.Message(nil), a.msgs[keepFrom:]...)
	// Compaction fires because context is under pressure; replayed reasoning
	// (MiniMax interleaved thinking) can run thousands of tokens per assistant
	// turn, so keep it ONLY on the last assistant message of the tail — the live
	// step the lab's replay mandate is really about — and drop it from earlier
	// tail turns to cap post-compaction context growth.
	lastAssistant := -1
	for i := len(tail) - 1; i >= 0; i-- {
		if tail[i].Role == "assistant" {
			lastAssistant = i
			break
		}
	}
	for i := range tail {
		if i != lastAssistant {
			tail[i].Reasoning = ""
			tail[i].ReasoningDetails = nil
		}
	}
	compacted = append(compacted, tail...)
	a.clearPromptEstimate()
	a.msgs = WithSkillReminder(compacted, a.skillReminder())
	// Results the repeat guard remembers are gone from the context now:
	// reading them again is not a loop.
	a.repeatMu.Lock()
	a.repeats = nil
	a.repeatMu.Unlock()
	return nil
}

// VisibleSummary removes leading reasoning blocks from a summary before
// it becomes user context. An unfinished block has no visible answer.
func VisibleSummary(content string) string {
	summary := strings.TrimSpace(content)
	for strings.HasPrefix(summary, "<think>") {
		_, rest, _ := strings.Cut(summary, "</think>")
		summary = strings.TrimSpace(rest)
	}
	return summary
}
