package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/skills"
	"github.com/imhassla/open-agent/internal/tools"
)

// improveResult is one finding's journey through the improve pipeline.
type improveResult struct {
	Finding  finding `json:"finding"`
	Fixed    bool    `json:"fixed"`
	Repaired bool    `json:"repaired"` // fixed only after the reviewer forced one repair round
	Reverted bool    `json:"reverted"` // fix applied but the test gate failed → rolled back
	Detail   string  `json:"detail"`
}

// runImprove is the automated review → fix → verify cycle as one verb:
// the verified self-review pipeline surfaces confirmed findings, a code worker
// fixes each one sequentially, and every fix must pass the project's test gate
// or it is rolled back. The tree must start git-clean so each fix is exactly
// one reviewable diff and a failed fix can be reverted without collateral.
// Publication-grade regression (the bench matrix) deliberately stays outside:
// that is `make preflight`'s job.
func runImprove(deps *orchestrator.Deps, opts options, focus string) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	start := time.Now()

	// Porcelain git, not go-git: tools.GitStatus reports gitignored-but-present
	// files (e.g. reports/) as untracked, which would falsely block improve on
	// any repo that has ever run self-review. improve already shells out to git
	// for the revert path, so the CLI dependency is not new.
	// BashExec substitutes "(command produced no output)" for an empty stdout
	// (a marker for model consumption) — for porcelain git that marker IS the
	// clean signal.
	if out, err := tools.BashExec(ctx, "git status --porcelain", 30); err != nil ||
		(strings.TrimSpace(out) != "" && out != "(command produced no output)") {
		fmt.Fprintln(os.Stderr, "improve requires a CLEAN git tree (each fix must be one reviewable, revertable diff); commit or stash first")
		os.Exit(2)
	}

	model := reviewerFor(deps, opts)
	bud := budget.New(0, opts.maxTokens, opts.maxCostUSD, opts.deadline)
	scope := "the whole codebase"
	if focus != "" {
		scope = focus
	}
	// --changed (the nightly-loop primitive): focus on the packages that
	// actually moved in the last 24h — where new defects live — instead of a
	// hand-picked scope. One review cycle over the whole list keeps the
	// clean-tree/uncommitted-fixes contract intact.
	if opts.changed {
		dirs := changedGoDirs(ctx)
		if len(dirs) == 0 {
			fmt.Println("improve --changed: no Go packages changed in the last 24h — nothing to review.")
			return
		}
		scope = "the packages changed in the last 24h: " + strings.Join(dirs, ", ") +
			" — review ONLY code in these directories, prioritizing the most recently modified files"
	}
	runID, restoreEvents := attachRunEvents(deps, "improve", scope)
	defer restoreEvents()
	fmt.Fprintf(os.Stderr, "improve: events -> replay %s\n", runID)
	arch, _ := tools.RepoMap(".", nil, 12000)
	if len(arch) > 8000 {
		arch = arch[:8000] + "\n…(truncated)"
	}

	// Phase 1+2: the SAME verified pipeline self-review uses (reviewer →
	// adversarial verification), on a child budget so fixes have headroom.
	reviewBud := bud
	if opts.maxCostUSD > 0 || opts.maxTokens > 0 {
		reviewBud = bud.Child(0, opts.maxTokens*50/100, opts.maxCostUSD*0.50, 0)
	}
	fmt.Fprintf(os.Stderr, "improve: reviewing %s with %s (verified pipeline)\n", scope, model)
	findings, _, _, forced := reviewPhase(ctx, deps.Client, model, reviewBud, scope, arch, true)
	if len(findings) == 0 {
		if forced {
			fmt.Println("improve: review INCONCLUSIVE (budget exhausted while reading — narrow the focus or raise --max-cost); nothing changed.")
		} else {
			fmt.Println("improve: no findings — nothing to fix.")
		}
		return
	}
	fmt.Fprintf(os.Stderr, "  %d candidate(s); adversarially verifying…\n", len(findings))
	var confirmed []finding
	for i, f := range findings {
		v := verifyFinding(ctx, deps.Client, model, bud, f, arch)
		mark := "✗ refuted "
		if v.Confirmed {
			mark = "✓ CONFIRMED"
			confirmed = append(confirmed, f)
		}
		fmt.Fprintf(os.Stderr, "  [%d/%d] %s %s:%s\n", i+1, len(findings), mark, f.File, f.Symbol)
	}
	if len(confirmed) == 0 {
		fmt.Println("improve: no findings survived verification — nothing to fix.")
		return
	}

	// Phase 3: one code worker per confirmed finding, sequential, each gated by
	// the project's test suite; a failing gate reverts THAT fix completely.
	results := make([]improveResult, 0, len(confirmed))
	fixed := 0
	// Accepted fixes are STAGED so the next fix is reviewed and reverted on its
	// own: field data — a later fix's revert wiped an already-accepted fix, and
	// a later reviewer flagged an accepted fix as "unrelated scope" so the repair
	// round deleted it. Unstaged again on the way out: improve leaves its changes
	// uncommitted (and unstaged) for the operator, as before.
	defer gitUnstageAll()
	for i, f := range confirmed {
		fmt.Fprintf(os.Stderr, "\n  fix [%d/%d] %s — %s\n", i+1, len(confirmed), f.File, truncate(f.Issue, 100))
		res := improveResult{Finding: f}
		task := fmt.Sprintf("Fix this verified defect. File: %s. Symbol: %s. Defect: %s. Suggested fix: %s. "+
			"Make the minimal targeted change, add or extend a focused test when the defect class allows one, "+
			"and verify by building and running the affected package's tests.", f.File, f.Symbol, f.Issue, f.Fix)
		ag, err := orchestrator.BuildWorker(orchestrator.RoleCode, deps, orchestrator.Options{
			MaxSteps: 14, Budget: bud, RequireApply: true,
			Class: orchestrator.ClassifyGoal(orchestrator.RoleCode, task),
			// Findings are generated context. Only the original human focus may
			// request a user-only procedure or grant named-helper eligibility.
			Request: &skills.Request{Instructions: focus, Context: task},
		})
		if err != nil {
			res.Detail = "worker build: " + err.Error()
			results = append(results, res)
			continue
		}
		ag.Label = "fix"
		if _, err := ag.Run(ctx, task); err != nil {
			res.Detail = "worker: " + err.Error()
			gitRevertAll()
			res.Reverted = true // set BEFORE append — improveResult is a value type
			results = append(results, res)
			continue
		}
		// Gate 1: the whole suite must stay green after each fix.
		if out, terr := tools.BashExec(ctx, "go build ./... && go test ./...", 300); terr != nil || strings.HasPrefix(out, "exit error:") {
			res.Detail = "test gate failed: " + truncate(out, 300)
			gitRevertAll()
			res.Reverted = true
			fmt.Fprintf(os.Stderr, "  ↩ reverted (gate failed)\n")
			results = append(results, res)
			continue
		}
		// Gate 2: deep, tool-using diff review. A green suite is necessary, never
		// sufficient — field data: gate-passing worker fixes carried regressions no
		// test sees (a stream silently turned into buffered replay; a lock released
		// mid-read) and fixes that were incomplete (3 of 6 sinks patched). The
		// reviewer reads the real code and greps for the rest of the defect class.
		reviewer := diffReviewerFor(model, opts.reviewModel, ag.Model)
		approve, issues := deepReviewDiff(ctx, deps.Client, reviewer, bud, f, collectFixDiff(ctx))
		if issues == errReviewerTampered {
			res.Detail = issues
			gitRevertAll()
			res.Reverted = true
			fmt.Fprintf(os.Stderr, "  ↩ reverted (reviewer touched the tree)\n")
			results = append(results, res)
			continue
		}
		if !approve {
			// One repair round on the SAME fixer (it still has the context of its
			// own change). Everything must then pass again from scratch: the test
			// gate and a fresh deep review of the re-collected diff.
			fmt.Fprintf(os.Stderr, "  ↻ diff review rejected — one repair round: %s\n", truncate(issues, 160))
			_, rerr := ag.Send(ctx, "A reviewer rejected your fix:\n"+issues+
				"\nAddress every point with minimal changes, then rebuild and rerun the affected tests.")
			if rerr != nil {
				res.Detail = "repair round failed: " + truncate(rerr.Error(), 300)
				gitRevertAll()
				res.Reverted = true
				results = append(results, res)
				continue
			}
			if out, terr := tools.BashExec(ctx, "go build ./... && go test ./...", 300); terr != nil || strings.HasPrefix(out, "exit error:") {
				res.Detail = "test gate failed after repair: " + truncate(out, 300)
				gitRevertAll()
				res.Reverted = true
				fmt.Fprintf(os.Stderr, "  ↩ reverted (gate failed after repair)\n")
				results = append(results, res)
				continue
			}
			approve, issues = deepReviewDiff(ctx, deps.Client, reviewer, bud, f, collectFixDiff(ctx))
			if !approve {
				res.Detail = "diff review rejected (after repair): " + truncate(issues, 300)
				gitRevertAll()
				res.Reverted = true
				fmt.Fprintf(os.Stderr, "  ↩ reverted (diff review after repair: %s)\n", truncate(issues, 120))
				results = append(results, res)
				continue
			}
			res.Repaired = true
		}
		res.Fixed = true
		fixed++
		if res.Repaired {
			fmt.Fprintf(os.Stderr, "  ✓ fixed (suite green, diff review passed after repair)\n")
		} else {
			fmt.Fprintf(os.Stderr, "  ✓ fixed (suite green, diff review passed)\n")
		}
		// An inconclusive gate fails OPEN (approve) but says so in issues; surface
		// that as Detail so the operator sees the gate did not really rule.
		if strings.TrimSpace(issues) != "" {
			res.Detail = truncate(issues, 300)
		}
		results = append(results, res)
		gitKeepAccepted()
	}

	// Summary. Changed files are left UNCOMMITTED for the operator to review —
	// improve proposes, the human (or the publishing ritual) disposes.
	fmt.Printf("\n# improve — %s\n\n%d confirmed finding(s), %d fixed, %d reverted · ~$%.4f · %s\n",
		scope, len(confirmed), fixed, len(confirmed)-fixed, bud.CostUSD(), time.Since(start).Round(time.Second))
	for _, r := range results {
		state := "reverted"
		if r.Fixed {
			state = "fixed"
			if r.Repaired {
				state = "fixed after repair"
			}
		}
		fmt.Printf("- [%s] %s (%s): %s\n", state, r.Finding.File, r.Finding.Symbol, truncate(r.Finding.Issue, 140))
		if r.Detail != "" {
			fmt.Printf("  · %s\n", truncate(r.Detail, 200))
		}
	}
	if st, err := tools.GitStatus("."); err == nil && st != "" && st != "clean" {
		fmt.Printf("\nchanged files (UNCOMMITTED — review with git diff):\n%s\n", st)
	}
}

// gitRevertAll discards the CURRENT fix — the improve loop's rollback for a fix
// that failed its gate. It restores the working tree to the index, where
// earlier accepted fixes are staged (gitKeepAccepted), and removes untracked
// files; staged new files survive. Safe because improve refuses to start dirty.
func gitRevertAll() {
	_, _ = tools.BashExec(context.Background(), "git checkout -- . && git clean -fd -e reports/", 60)
}

// gitKeepAccepted stages an accepted fix, so the next fix's diff (collectFixDiff
// reads working tree vs index) and revert cover only that next fix.
func gitKeepAccepted() {
	_, _ = tools.BashExec(context.Background(), "git add -A", 60)
}

// gitUnstageAll returns every accepted fix to plain uncommitted changes.
func gitUnstageAll() {
	_, _ = tools.BashExec(context.Background(), "git reset -q", 60)
}

// diffReviewerFor picks the model that gates a fix. The improve reviewer model
// (reviewerFor's `model`) reviews unless --review-model overrides it. A fixer
// never reviews itself: when the chosen reviewer's provider (the string before
// "/") matches the fixer's, a judge from another family is substituted.
func diffReviewerFor(reviewer, override, fixerModel string) string {
	if override != "" {
		return override // explicit operator intent beats the family heuristic
	}
	if reviewer != "" && strings.SplitN(reviewer, "/", 2)[0] != strings.SplitN(fixerModel, "/", 2)[0] {
		return reviewer
	}
	return crossFamilyJudgeFor(fixerModel)
}

// crossFamilyJudgeFor picks a judge model from a different family than the
// fixer, so the reviewer never grades its own family's work (the same
// invariant code_consensus enforces).
func crossFamilyJudgeFor(fixerModel string) string {
	fixerProvider := strings.SplitN(fixerModel, "/", 2)[0]
	for _, fam := range orchestrator.Families() {
		j := orchestrator.RoutesFor(fam)[orchestrator.RoleJudge].Model
		if j != "" && strings.SplitN(j, "/", 2)[0] != fixerProvider {
			return j
		}
	}
	return llm.ModelFlagship
}

// changedGoDirs lists directories containing .go files changed in the last 24h
// of commits (deduped, capped at 6 so the review focus stays reviewable).
func changedGoDirs(ctx context.Context) []string {
	out, err := tools.BashExec(ctx, "git log --since=24.hours --name-only --pretty=format:", 30)
	if err != nil || out == "(command produced no output)" {
		return nil
	}
	seen := map[string]bool{}
	var dirs []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, ".go") || strings.HasSuffix(line, "_test.go") {
			continue
		}
		d := filepath.Dir(line)
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
			if len(dirs) >= 6 {
				break
			}
		}
	}
	return dirs
}
