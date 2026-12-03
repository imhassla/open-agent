package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/skills"
)

// noOpFailureMarker is the stable prefix of noChangeFeedback as it appears in a
// task's final verification error.
const noOpFailureMarker = "your change was never written to disk"

// maxReplanDepth bounds how deep a failed task may be re-decomposed. One level is
// the meaningful case (try a different decomposition once); deeper recursion is a
// budget/latency sink with sharply diminishing returns.
const maxReplanDepth = 1

// Replanner produces an alternative plan for a task that has exhausted its
// verification retries, given the concrete failure feedback. Returning an error
// (or nil plan) means "could not replan" — the caller keeps the original failure.
type Replanner func(ctx context.Context, d *Deps, t Task, failure string, bud *budget.Budget) (*Plan, error)

// DefaultReplanner asks the planner to decompose the failed task a DIFFERENT
// way, feeding back why the previous approach failed. It uses t.Goal verbatim
// (the caller enriches it with the prerequisite context + contract via
// buildTaskPrompt). The original acceptance is NOT injected into the sub-plan —
// the caller re-asserts it on the final result, so both the sub-plan's own gates
// and the original contract hold.
func DefaultReplanner(ctx context.Context, d *Deps, t Task, failure string, bud *budget.Budget) (*Plan, error) {
	goal := replanningGoal(t, failure)
	request := skills.Request{}
	if t.Request != nil {
		request = *t.Request
	}
	catalog := discoverSkillCatalog()
	prepared, err := agent.PrepareSkillContinuation(catalog, request)
	if err != nil {
		return nil, err
	}
	request = prepared.Request
	reference, err := planningRequestText(goal, request, prepared.Context)
	if err != nil {
		return nil, err
	}
	prepared.EmitLoads(d.Emit, t.ID)
	rt, _ := d.route(RolePlan)
	prof := probeProjectFn()
	p, err := makePlanGrounded(ctx, d.Client, rt, goal, bud, d.Emit, "replan", t.ID, reference, prof)
	if err != nil {
		p = singleTaskPlan(goal)
	} else {
		finishPlan(p, goal, reference, prof, d.Emit)
	}
	p.Request = &request
	return p, nil
}

func replanningGoal(t Task, failure string) string {
	return "A previous attempt to accomplish the following task FAILED verification. " +
		"Take a genuinely DIFFERENT approach (different decomposition, tools, or strategy).\n\n" +
		"TASK:\n" + t.Goal +
		"\n\nWHY THE PREVIOUS ATTEMPT FAILED:\n" + failure
}

// runTaskWithReplan runs a task through the verifier (with Reflexion retries) and,
// if it still fails and a replanner is configured within the depth budget,
// escalates: it re-decomposes the task into a sub-plan, runs that sub-plan with a
// nested runCore (sharing the run budget), then re-asserts the ORIGINAL task's
// acceptance on the synthesized result before accepting it.
func runTaskWithReplan(ctx context.Context, d *Deps, t Task, inputs map[string]Artifact, bud *budget.Budget, run Runner, cfg RunConfig, retries int, sem chan struct{}, depth int) (Artifact, error) {
	art, err := runWithVerify(ctx, d, t, inputs, bud, run, cfg.Verifier, retries)
	t = taskWithSkillSources(t, art.WorkflowContext)
	if err == nil || ctx.Err() != nil || cfg.Replanner == nil || depth >= maxReplanDepth {
		return art, err
	}
	if over, _ := bud.Exhausted(); over {
		return art, err // no budget left to try an alternative
	}
	// A task whose every attempt (including the escalated retry) wrote NOTHING
	// is not a decomposition problem: a sub-plan hands the same goal to the
	// worker pool, which has already failed to apply anything, including on
	// the escalated retry. (Trace corpus: 23 replans, 2 accepted; the one that
	// followed a no-op failed.)
	if strings.Contains(err.Error(), noOpFailureMarker) {
		d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-exhausted on a no-op (nothing written); not replanning"})
		return art, err
	}

	d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-exhausted; replanning"})
	// Enrich the goal with the prerequisite context + contract the original worker
	// saw, so the sub-plan isn't under-specified.
	enriched := t
	enriched.Goal = buildTaskPrompt(t, inputs)
	// Complete owned reminders before the replanner sees them, then carry that
	// same source identity into its children. Never trust model-generated request
	// fields, and do not discard provenance from an actual instruction reload.
	var continuation agent.PreparedSkillRequest
	if enriched.Request != nil && enriched.Request.WorkflowContext != "" {
		catalog := discoverSkillCatalog()
		prepared, perr := agent.PrepareSkillContinuation(catalog, *enriched.Request)
		if perr != nil {
			return art, errors.Join(err, fmt.Errorf("replanning failed: %w", perr))
		}
		if _, perr := planningRequestText(replanningGoal(enriched, err.Error()), prepared.Request, prepared.Context); perr != nil {
			return art, errors.Join(err, fmt.Errorf("replanning failed: %w", perr))
		}
		continuation = prepared
		enriched.Request = &prepared.Request
	}
	continuation.EmitLoads(d.Emit, t.ID)
	sub, perr := cfg.Replanner(ctx, d, enriched, err.Error(), bud)
	if perr != nil {
		return art, errors.Join(err, fmt.Errorf("replanning failed: %w", perr))
	}
	if sub == nil || len(sub.Tasks) == 0 {
		return art, err
	}
	if verr := sub.Validate(); verr != nil {
		return art, err // never hand a degenerate plan to the executor
	}
	sub.Request = enriched.Request // sub-plans cannot invent original user instructions
	nestTaskIDs(sub, t.ID)

	// Free our worker slot while the nested run executes, so the replan draws from
	// the SAME bounded pool instead of adding to it. Re-acquire before returning so
	// the caller's deferred release stays balanced. runCore waits for its workers,
	// so the slot we released is free again the instant it returns (no deadlock).
	if sem != nil {
		<-sem
	}
	subBB := NewBlackboard("")
	subErr := runCore(ctx, d, sub, subBB, bud, cfg, sem, depth+1)
	if sem != nil {
		sem <- struct{}{}
	}
	if sub.Request != nil {
		art.WorkflowContext = agent.MergeSkillSources(art.WorkflowContext, sub.Request.WorkflowContext)
	}
	if subErr != nil {
		return art, err // replan failed → keep the original failure
	}

	final, ok := subBB.GetArtifact(sub.Terminal())
	if !ok {
		return art, err
	}
	final.TaskID, final.Role = t.ID, t.Role
	if sub.Request != nil {
		final.WorkflowContext = agent.MergeSkillSources(sub.Request.WorkflowContext, final.WorkflowContext)
	}
	// Fold the whole sub-plan's spend into the lifted artifact so per-task/per-role
	// cost attribution isn't under-reported (the budget ledger already had it).
	final.Tokens, final.Cost = 0, 0
	for _, a := range subBB.Snapshot() {
		final.Tokens += a.Tokens
		final.Cost += a.Cost
	}

	// Re-assert the original task's acceptance on the replanned result: the
	// sub-plan may have satisfied its own (planner-generated) gates without
	// actually meeting the original contract.
	if cfg.Verifier != nil {
		v := cfg.Verifier.Verify(ctx, t, final)
		if v.Broken {
			// Same rule as runWithVerify: an acceptance that cannot run here is
			// the planner's mistake — judge the result by the critic gate.
			d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "acceptance unusable on this machine — falling back to the critic gate: " + truncate(v.Feedback, 200)})
			t.Acceptance = ""
			v = cfg.Verifier.Verify(ctx, t, final)
		}
		if !v.Pass && !v.Flaky && !v.Advisory {
			return art, fmt.Errorf("replan did not satisfy original acceptance: %s", truncate(v.Feedback, 200))
		}
	}
	d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "replan-accepted"})
	return final, nil
}

// nestTaskIDs prefixes a sub-plan's task ids with the parent task's id
// ("t2/t1"), so the trace, progress line and failure messages of a replanned
// task cannot be mistaken for the outer plan's tasks (a replanned "t1" used to
// show up as a second run of the real t1).
func nestTaskIDs(sub *Plan, parent string) {
	ren := make(map[string]string, len(sub.Tasks))
	for _, t := range sub.Tasks {
		ren[t.ID] = parent + "/" + t.ID
	}
	for i := range sub.Tasks {
		sub.Tasks[i].ID = ren[sub.Tasks[i].ID]
		for j, dep := range sub.Tasks[i].Deps {
			if n, ok := ren[dep]; ok {
				sub.Tasks[i].Deps[j] = n
			}
		}
	}
}
