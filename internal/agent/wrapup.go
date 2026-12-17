package agent

import (
	"context"
	"strings"

	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/llm"
)

// wrapUpPressure is the share of the budget (steps, cost or tokens, whichever
// is closest to its cap) at which a WrapUp role is told to stop gathering.
// Research traces: a deepseek run on a broad question kept searching until
// the cap and ended with no report at all (the last search result, or one
// sentence announcing the next search).
const wrapUpPressure = 0.7

const wrapUpNote = "(budget check: about 70% of this task's budget is used. Stop gathering — no new searches or " +
	"fetches unless one specific fact the answer needs is still missing. Write the final report now and call final_answer.)"

const finalReportNote = "(the budget for this task is spent: no more tool calls. Write the final report now from what " +
	"you already gathered, in the language of the user's request — answer the question directly, cite the source URLs " +
	"you used, and say plainly what you could not verify. Reply with the report as plain text.)"

// reportReserve is the share of a cost cap kept for the report: a WrapUp
// run with less than this left writes it now (finalReport), while the call
// still fits under --max-cost — a cap the run must never exceed.
const reportReserve = 0.15

// finalReport is WrapUp's last call: the model writes the report from the
// transcript instead of the run ending on its last tool output. reason is
// "max_steps" when the steps ran out (one call past the step cap; no money
// cap is crossed) or "max_cost" when the cost cap is about to be reached
// (reportReserve). nil when WrapUp is off or the call yields no text (the
// caller then goes on or salvages a partial as before).
func (a *Agent) finalReport(ctx context.Context, opts llm.ChatOptions, reason string, step int) *Result {
	if !a.WrapUp || ctx.Err() != nil {
		return nil
	}
	switch reason {
	case "max_steps", "max_cost":
	default:
		return nil
	}
	a.msgs = append(a.msgs, llm.Message{Role: "user", Content: finalReportNote})
	a.emit(event.Event{Kind: "task", TaskID: a.Label, Model: a.Model, Text: "final-report"})
	resp, elapsed, err := a.chat(ctx, opts)
	if err != nil || resp == nil {
		return nil
	}
	cost := resp.Usage.Cost
	if cost == 0 {
		cost = llm.CostUSD(a.Model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	a.TotalCost += cost
	a.TotalTokens += resp.Usage.EffectiveTotal()
	a.TotalCachedTokens += resp.Usage.CachedTokens()
	if a.Budget != nil {
		a.Budget.ChargeUsage(resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.TotalTokens, cost)
	}
	a.emit(event.Event{Kind: "step", TaskID: a.Label, Model: a.Model, Step: step + 1, Tokens: resp.Usage.EffectiveTotal(),
		PromptTokens: resp.Usage.PromptTokens, CompletionTokens: resp.Usage.CompletionTokens,
		CachedTokens: resp.Usage.CachedTokens(), Cost: cost, Provider: resp.Provider,
		ElapsedMS: elapsed.Milliseconds()})

	msg := resp.Message
	msg.Role = "assistant"
	text := strings.TrimSpace(stripThink(msg.Content))
	streamed := a.Streaming && text != ""
	calls := msg.ToolCalls
	if len(calls) == 0 && strings.Contains(text, dsmlMark) {
		if t, c, ok := dsmlCalls(text, a.Registry.soleRequiredParam); ok {
			text, calls, streamed = t, c, false
		}
	}
	if ans, ok := finalAnswer(calls); ok && strings.TrimSpace(ans) != "" {
		text, streamed = ans, false
	}
	if text == "" {
		return nil
	}
	// Recorded as a plain answer (no tool calls) so a carried transcript
	// stays well-formed.
	a.msgs = append(a.msgs, llm.Message{Role: "assistant", Content: text})
	return &Result{
		Answer:         text,
		Steps:          step,
		TotalCost:      a.TotalCost,
		TotalTokens:    a.TotalTokens,
		Stopped:        true,
		StopReason:     reason,
		Applied:        a.applied,
		EditsApplied:   a.editsApplied,
		AnswerStreamed: streamed,
	}
}
