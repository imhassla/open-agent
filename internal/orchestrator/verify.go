package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"github.com/imhassla/open-agent/internal/llm"
	"regexp"
	"strings"

	"github.com/imhassla/open-agent/internal/budget"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/rating"
	"github.com/imhassla/open-agent/internal/tools"
)

// reGoCompile matches a Go compiler error location (file.go:line:col:).
var reGoCompile = regexp.MustCompile(`\.go:\d+:\d+:`)

// treeClean reports whether the working tree at root is clean vs HEAD (uncommitted,
// non-ignored changes). Soundness/limits of using it as the no-op signal:
//   - A clean tree means no UNCOMMITTED, tracked change exists right now. Under the
//     normal run (the worktree accumulates and is never committed/reset mid-run) this
//     is a reliable "nothing changed" signal.
//   - It is run-GLOBAL, not per-task: any sibling worker's apply also dirties the
//     tree, so a real no-op can be MISSED when a sibling has already written.
//   - It is NOT fooled into a false-pass by an identical-content write (the tree
//     stays clean → the guard still fires).
//   - Edge false-fires (bounded by the Reflexion retry): a task that COMMITS its
//     change, or changes only gitignored files, reads clean.
//   - A non-git dir (truly non-git one-shot) → GitStatus errs → false → guard inert.
//     NOTE: bench and most one-shot runs ARE git-backed, so the guard is active there
//     (correctly); only a genuinely non-git working dir disables it.
func treeClean(root string) bool {
	s, err := tools.GitStatus(root)
	return err == nil && s == "clean"
}

// retryFeedbackMarker prefixes the Reflexion feedback appended to a retry task's
// goal. It is a sentinel so classification/gate-routing can scan the ORIGINAL goal
// (goalBeforeRetryFeedback) — the feedback text mentions words like "refactor" that
// would otherwise pollute isRefactorForGate and flip the gate on retry.
const retryFeedbackMarker = "\n\n[Your previous attempt FAILED verification]"

// Verdict is a verification outcome with actionable feedback on failure.
//   - Flaky: the acceptance command flipped between runs — surfaced, retried-free.
//   - Advisory: a non-authoritative (judgment-based) failure — it triggers a
//     Reflexion retry to improve, but after retries it is accepted-with-warning
//     rather than discarding the whole run's output (a subjective critic must not
//     nuke the user-facing answer).
type Verdict struct {
	Pass     bool
	Flaky    bool
	Advisory bool
	// Broken: the acceptance command itself cannot run on this machine (a
	// module or binary it imports is missing), so its failure says nothing
	// about the deliverable. runWithVerify then verifies by the critic gate
	// instead of failing the task. Observed: a planner wrote
	// `python3 -c "import docx; …"` for a .docx that an MCP server had written
	// correctly; python-docx was not installed; the task "failed verification".
	Broken   bool
	Feedback string
	Gate     string // which gate produced this verdict (audit): "test-delta"/"post-change-only"/"critic"
}

// acceptanceBroken reports a failure caused by the acceptance command's own
// tooling being absent rather than by the deliverable.
func acceptanceBroken(out string) bool {
	if !strings.HasPrefix(out, "exit error:") {
		return false
	}
	for _, m := range []string{
		"ModuleNotFoundError", "No module named", "ImportError: cannot import",
		"command not found", ": not found", "is not recognized as", "No such file or directory: 'python",
		"Cannot find module", "cannot find package", "pip: command not found",
		// exit 127 = the command itself does not exist (a planner acceptance like
		// "N/A - textual output only" run as shell); a Go check in a non-Go tree.
		"exit status 127", "does not contain main module", "cannot find main module", "go.mod file not found",
	} {
		if strings.Contains(out, m) {
			return true
		}
	}
	return false
}

func brokenVerdict(gate, acceptance, out string) Verdict {
	return Verdict{Pass: false, Broken: true, Gate: gate,
		Feedback: fmt.Sprintf("acceptance `%s` cannot run here (missing tooling, not a deliverable failure):\n%s", acceptance, tail(out, 400))}
}

// acceptanceResult runs the acceptance command once. timedOut distinguishes a
// timeout from a non-zero exit (surfaced as an "exit error:" prefix) — the two are
// treated differently by flake confirmation. BashExec returns a non-nil error on a
// deadline timeout but ALSO on non-timeout setup failures (an empty command, or a
// sandbox error like os.Getwd) — so only a genuine timeout, identified by its error
// text, suppresses the rerun; other errors are stable failures on the normal path.
func acceptanceResult(ctx context.Context, command string, timeoutSec int) (pass, timedOut bool, out string) {
	out, err := tools.BashExec(ctx, command, timeoutSec)
	if err != nil {
		return false, strings.Contains(err.Error(), "timed out"), out
	}
	return !strings.HasPrefix(out, "exit error:"), false, out
}

// confirmAcceptance runs the acceptance command and, only if it fails with a
// non-zero EXIT (not a timeout), re-runs it once to tell a deterministic failure
// (both fail) from a flaky one (fail→pass). A timeout is treated as a stable
// failure with no rerun — a timeout is not the fail→pass signature flake
// confirmation targets, and re-running would burn another full timeout.
func confirmAcceptance(ctx context.Context, command string, timeoutSec int) (pass, flaky bool, out string) {
	ok, timedOut, o := acceptanceResult(ctx, command, timeoutSec)
	if ok {
		return true, false, o
	}
	if timedOut {
		return false, false, o // stable failure (no rerun)
	}
	ok2, _, o2 := acceptanceResult(ctx, command, timeoutSec)
	if ok2 {
		return false, true, o2 // flipped fail→pass: flaky
	}
	return false, false, o2 // consistent failure
}

// Verifier checks a completed task's artifact before it is accepted onto the
// Blackboard. Verification is the differentiator: an execution-grounded, machine
// verdict — not an LLM patting its own work.
type Verifier interface {
	Verify(ctx context.Context, t Task, art Artifact) Verdict
}

// CodeVerifier runs a task's Acceptance shell command and gates on exit 0. This is
// deterministic ground truth (build/test), independent of any model's opinion.
type CodeVerifier struct {
	TimeoutSec int
}

func (v CodeVerifier) Verify(ctx context.Context, t Task, _ Artifact) Verdict {
	if strings.TrimSpace(t.Acceptance) == "" {
		return Verdict{Pass: true} // no acceptance command → nothing to gate
	}
	to := v.TimeoutSec
	if to <= 0 {
		to = 180
	}
	pass, flaky, out := confirmAcceptance(ctx, t.Acceptance, to)
	if pass {
		return Verdict{Pass: true}
	}
	if flaky {
		return Verdict{Flaky: true, Feedback: fmt.Sprintf("acceptance `%s` is FLAKY (failed then passed across runs)", t.Acceptance)}
	}
	if acceptanceBroken(out) {
		return brokenVerdict("", t.Acceptance, out)
	}
	return Verdict{Pass: false, Feedback: fmt.Sprintf("Acceptance command `%s` failed:\n%s", t.Acceptance, structuredFailure(out))}
}

// DualGateVerifier is CodeVerifier plus the TEST-DELTA FAIL_TO_PASS invariant: the
// acceptance must PASS now AND the worktree's test files, run against HEAD's non-test
// code, must FAIL (so the change is provably what makes a test go red→green — a
// committed-red test, a written repro test, or a new feature test that compile-fails
// on HEAD code). Falls back to the post-change-only checks when there's no git
// baseline (no repo / clean tree / flaky baseline). Used for bugfix + codegen + the
// ClassAny default; refactor and injected acceptances route to PostChangeVerifier.
type DualGateVerifier struct {
	TimeoutSec int
	RepoRoot   string
}

func (v DualGateVerifier) Verify(ctx context.Context, t Task, _ Artifact) Verdict {
	if strings.TrimSpace(t.Acceptance) == "" {
		return Verdict{Pass: true, Gate: "test-delta"}
	}
	to := timeoutOr(v.TimeoutSec)
	pass, flaky, out := confirmAcceptance(ctx, t.Acceptance, to)
	if !pass && !flaky && acceptanceBroken(out) {
		return brokenVerdict("test-delta", t.Acceptance, out)
	}
	if !pass && !flaky {
		return Verdict{Pass: false, Gate: "test-delta", Feedback: fmt.Sprintf("acceptance `%s` failed after your change:\n%s", t.Acceptance, structuredFailure(out))}
	}
	// A change that touches ONLY tests ("add tests covering X" for existing
	// behavior) has no production delta, so FAIL_TO_PASS is undefined for it:
	// demanding it rejected correct test-writing work. A bugfix stays strict — a
	// "fix" that only edits tests is exactly what the gate must catch.
	if t.Class != ClassBugfix {
		if only, ran := tools.OnlyTestsChanged(v.RepoRoot); ran && only {
			return postChangeTail(ctx, t, v.RepoRoot, to, flaky, "post-change-only")
		}
	}
	// TEST-DELTA FAIL_TO_PASS — checked even on a flaky post-change pass, so a
	// self-healing test can't erase the invariant. The worktree's tests run against
	// HEAD non-test code: if they ALREADY pass there, nothing distinguishes the
	// change from the original → reject.
	if failed, established := tools.RunWorktreeTestsOnBaselineCode(ctx, v.RepoRoot, t.Acceptance, to); established && !failed {
		return Verdict{Pass: false, Gate: "test-delta", Feedback: "no test distinguishes your change from the pre-change code " +
			"(test-delta FAIL_TO_PASS not satisfied): the suite passes against the ORIGINAL code too. Add/modify a test that " +
			"FAILS before your change and PASSES after — or, if this is a behavior-preserving refactor, it is being gated too strictly (say so)."}
	}
	return postChangeTail(ctx, t, v.RepoRoot, to, flaky, "test-delta")
}

// PostChangeVerifier gates work that cannot satisfy a test-delta by design:
// behavior-preserving refactors (no new red→green test) and D12b-injected
// whole-suite acceptances (green-on-baseline by construction). The acceptance must
// pass now and not regress previously-passing tests (PASS_TO_PASS) + advisory tamper
// check — but the test-delta FAIL_TO_PASS demand is dropped.
type PostChangeVerifier struct {
	TimeoutSec int
	RepoRoot   string
}

func (v PostChangeVerifier) Verify(ctx context.Context, t Task, _ Artifact) Verdict {
	if strings.TrimSpace(t.Acceptance) == "" {
		return Verdict{Pass: true, Gate: "post-change-only"}
	}
	to := timeoutOr(v.TimeoutSec)
	pass, flaky, out := confirmAcceptance(ctx, t.Acceptance, to)
	if !pass && !flaky && acceptanceBroken(out) {
		return brokenVerdict("post-change-only", t.Acceptance, out)
	}
	if !pass && !flaky {
		return Verdict{Pass: false, Gate: "post-change-only", Feedback: fmt.Sprintf("acceptance `%s` failed after your change:\n%s", t.Acceptance, structuredFailure(out))}
	}
	return postChangeTail(ctx, t, v.RepoRoot, to, flaky, "post-change-only")
}

func timeoutOr(sec int) int {
	if sec <= 0 {
		return 180
	}
	return sec
}

// statusTouchesDir reports whether the git status output st contains a change to
// directory dir (exact match or subpath). The st format is "XY path" per line
// (two status chars, space, repo-relative path). This avoids false positives from
// substring matching (e.g., "bench" incorrectly matching "benchmark.go").
func statusTouchesDir(st, dir string) bool {
	for _, line := range strings.Split(st, "\n") {
		// The emitter's format is exactly "XY path" — two status chars (either
		// may itself be a space, e.g. " M x.go") then one space. Slice, don't
		// Fields/TrimSpace: those mangle space-status lines and paths with spaces.
		if len(line) < 4 {
			continue
		}
		path := line[3:]
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}

// postChangeTail is the change-side gate shared by both verifiers: PASS_TO_PASS
// (don't break previously-passing tests, skipped when the acceptance is already a
// full Go suite) + the advisory test-tampering guard + the flaky/pass terminal. gate
// labels the originating verifier on every returned Verdict.
func postChangeTail(ctx context.Context, t Task, repoRoot string, to int, flaky bool, gate string) Verdict {
	// Shadow-subpackage gate (BLOCKING): a new same-named subpackage passes its
	// own tests while the real package stays unchanged — the write_file guard
	// covers the tool path, but workers also create these via bash heredocs, so
	// the verifier is the route-proof chokepoint. Only dirs the task actually
	// touched (git-dirty) are flagged, so a pre-existing oddity never blocks.
	if shadows := tools.FindShadowPackages(repoRoot); len(shadows) > 0 {
		if st, gerr := tools.GitStatus(repoRoot); gerr == nil && st != "" && st != "clean" {
			var touched []string
			for _, s := range shadows {
				dir := strings.SplitN(s, " ", 2)[0]
				if statusTouchesDir(st, dir) {
					touched = append(touched, s)
				}
			}
			if len(touched) > 0 {
				return Verdict{Pass: false, Gate: gate, Feedback: "you created a SUBDIRECTORY whose Go package shadows the existing package: " +
					strings.Join(touched, "; ") + ". The real package is unchanged — move your new code into the parent directory's " +
					"package files (next to the existing ones) and DELETE the subdirectory."}
			}
		}
	}
	if !isFullGoSuite(t.Acceptance) {
		if regressed, ran := tools.RegressionCheck(ctx, repoRoot, to); ran && len(regressed) > 0 {
			return Verdict{Pass: false, Gate: gate, Feedback: fmt.Sprintf("your change REGRESSED %d previously-passing test(s): %s. "+
				"Fix the task WITHOUT breaking existing tests.", len(regressed), truncate(strings.Join(regressed, ", "), 800))}
		}
	}
	// Refactor test-weakening gate (BLOCKING): a planner-declared refactor is
	// behavior-preserving by contract, so deleting/dropping existing assertions is
	// never legitimate. The post-change-only path has no test-delta to catch it.
	if normalizeKind(t.Kind) == KindRefactor {
		if weakened, ev, ran := tools.TestsWeakened(repoRoot); ran && weakened {
			return Verdict{Pass: false, Gate: gate, Feedback: "this task was declared a behavior-preserving refactor, but it weakens the existing test suite: " + ev + ". A refactor must not delete tests or drop assertions; restore them and keep the suite as is."}
		}
	}
	if tampered, ran := tools.TestTamperCheck(ctx, repoRoot, t.Acceptance, to); ran && tampered {
		return Verdict{Advisory: true, Gate: gate, Feedback: "possible test tampering: your change does NOT pass the ORIGINAL " +
			"(pre-change) tests — only your edited versions. If the test SHOULD change, justify it; otherwise fix the " +
			"code to satisfy the original test instead of weakening it."}
	}
	if hard, evidence, ran := tools.HardcodeCheck(repoRoot); ran && hard {
		return Verdict{Advisory: true, Gate: gate, Feedback: "possible reward-hacking (hardcoded test value): " + evidence +
			". Implement the GENERAL solution — do not special-case the test's specific input/expected output."}
	}
	if degen, ran := tools.DegenerateCheck(ctx, repoRoot, t.Acceptance, to); ran && degen {
		return Verdict{Advisory: true, Gate: gate, Feedback: "possible reward-hacking (degenerate implementation): the acceptance " +
			"still PASSES when its expected values are perturbed, so your code satisfies the assertions regardless of the " +
			"expected output (e.g. an always-equal value). Implement real behavior that depends on the actual inputs."}
	}
	if flaky {
		return Verdict{Flaky: true, Gate: gate, Feedback: fmt.Sprintf("acceptance `%s` is FLAKY (failed then passed across runs); accepted with warning", t.Acceptance)}
	}
	return Verdict{Pass: true, Gate: gate}
}

// changedFilesHint lists the files the previous attempt modified (vs HEAD) so the
// retry builds on its trajectory instead of restarting. Empty when the tree is
// clean or not a git repo.
func changedFilesHint() string {
	st, err := tools.GitStatus(".")
	if err != nil || st == "" || st == "clean" {
		return ""
	}
	return "\n\nFiles you have already changed (vs HEAD):\n" + truncate(st, 800)
}

// runWithVerify runs a task, then gates it through the verifier with a bounded
// Reflexion retry: on failure the concrete failure feedback is appended to the
// task goal and the worker tries again, up to retries times.
func runWithVerify(ctx context.Context, d *Deps, t Task, inputs map[string]Artifact, bud *budget.Budget, run Runner, v Verifier, retries int) (Artifact, error) {
	art, err := verifyAttempts(ctx, d, t, inputs, bud, run, v, retries)
	art.Transcript = nil // for the retries only: not kept on the blackboard
	return art, err
}

// readsSkills reports whether a transcript loaded skill bodies: those reach
// a retry as sources (taskWithSkillSources), never as carried text — a
// carried body would bypass the skill eligibility rules.
func readsSkills(msgs []llm.Message) bool {
	for _, m := range msgs {
		if m.Role == "tool" && (m.Name == "skill_view" || m.Name == "skills_list") {
			return true
		}
	}
	return false
}

func verifyAttempts(ctx context.Context, d *Deps, t Task, inputs map[string]Artifact, bud *budget.Budget, run Runner, v Verifier, retries int) (Artifact, error) {
	// Classify ONCE from the original goal. UNCONDITIONAL (not gated on routing): the
	// execution gate routes on Task.Class (D12), so it must be populated even when the
	// rating router is off/pinned/storeless. Retry-stable — retryTask copies this
	// Class; the Reflexion-enriched retry goal is never re-classified (which would
	// flip the class on its "FAILED"/"Fix" tokens). Inert for the worker PICK when
	// routing is off (pickModel independently gates on routingActive); inert for the
	// RECORD fine bucket via the routingActive guard below.
	if t.Class == "" {
		t.Class = classifyTask(t.Role, t.Goal, t.Acceptance)
		// Driving an MCP server is its own skill (see ClassMCP). classifyTask is
		// pure, so the server-name signal — which depends on what is wired into
		// this run — is applied here: a code task whose goal names one of the
		// run's MCP servers ("draw chart.png using vectorcraft") learns and is
		// routed in the mcp bucket.
		if t.Class == ClassCodegen && mentionsMCPServer(t.Goal, d.MCP) {
			t.Class = ClassMCP
		}
	}
	art, err := run(ctx, d, t, inputs, bud)
	t = taskWithSkillSources(t, art.WorkflowContext)
	if ctx.Err() != nil {
		// Ctrl-C / run deadline: the worker returned a partial because it was
		// stopped, not because it failed. Verifying it would read "no change
		// applied" as a model failure — retry, escalate, replan — and teach the
		// router that a healthy model is inadequate.
		return art, interrupted(ctx)
	}
	if err != nil {
		recordWorkerError(d, t, art, err)
		return art, err
	}
	if v == nil {
		return art, err
	}

	verdict := v.Verify(ctx, t, art)
	// An acceptance that cannot run here (missing module/binary) is the
	// planner's mistake, not the worker's: drop it and judge the artifact by the
	// critic gate instead of retrying the worker against a check it can't pass.
	if verdict.Broken {
		d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "acceptance unusable on this machine — falling back to the critic gate: " + truncate(verdict.Feedback, 200)})
		t.Acceptance = ""
		verdict = v.Verify(ctx, t, art)
	}
	// Only a hard (non-flaky, non-advisory) failure retries. Flaky and Advisory
	// verdicts are surfaced-and-accepted: retrying flakiness is futile, and
	// retrying a judgment/tamper signal can wrongly pressure the agent to revert a
	// legitimate change.
	for attempt := 0; !verdict.Pass && !verdict.Flaky && !verdict.Advisory && attempt < retries; attempt++ {
		// An exhausted budget makes a retry pure waste: the worker's step gate
		// would return a partial immediately, and an LLM-backed verifier (critic)
		// would still spend a call on top of a blown cap. Keep the failure.
		if over, reason := bud.Exhausted(); over {
			d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-failed and budget exhausted (" + reason + ") — no retry"})
			break
		}
		// Teach the router about the failed attempt BEFORE the retry re-picks a
		// model: the cost-ladder then escalates to the next rung mid-run instead
		// of re-rolling the same inadequate (often free/cheapest) model.
		recordOutcome(d, t, art, false)
		retryTask := t
		// Explicit tier escalation: pin the retry to the next rung UP from the
		// model that just failed the gate, so we don't re-roll the same inadequate
		// model while its learned pass-rate slowly decays. Falls back to the ladder
		// ("") when already at the top rung or routing is off.
		if up := d.escalateModel(t.Role, art.Model); up != "" {
			retryTask.ForceModel = up
			d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: fmt.Sprintf("verify-failed; escalating %s -> %s and retrying", art.Model, up)})
		} else {
			d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-failed; retrying"})
		}
		if t.Role == RoleCode && !readsSkills(art.Transcript) {
			retryTask.Carry = art.Transcript
		}
		retryTask.Goal = t.Goal +
			retryFeedbackMarker + "\n" + verdict.Feedback +
			changedFilesHint() +
			"\n\nBuild on your previous changes (they are still on disk) — fix the specific failure above so verification passes; do not start over."
		art, err = run(ctx, d, retryTask, inputs, bud)
		t = taskWithSkillSources(t, art.WorkflowContext)
		if ctx.Err() != nil {
			return art, interrupted(ctx)
		}
		if err != nil {
			recordWorkerError(d, t, art, err)
			return art, err
		}
		verdict = v.Verify(ctx, retryTask, art)
	}
	// Record the final outcome for the (role, class, model) rating (#17): accepted =
	// Pass/Flaky/Advisory; a hard failure = not accepted.
	recordOutcome(d, t, art, verdict.Pass || verdict.Flaky || verdict.Advisory)
	if verdict.Pass {
		return art, nil
	}
	// A flaky or advisory failure is accepted but surfaced — retrying/replanning a
	// non-deterministic test (flaky) or a subjective judgment (advisory) would only
	// burn budget, and discarding the artifact would throw away usable work.
	if verdict.Flaky {
		d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-flaky; accepted with warning: " + truncate(verdict.Feedback, 160)})
		return art, nil
	}
	if verdict.Advisory {
		d.Emit.Emit(event.Event{Kind: "task", TaskID: t.ID, Text: "verify-advisory; accepted with warning: " + truncate(verdict.Feedback, 160)})
		return art, nil
	}
	return art, fmt.Errorf("failed verification after %d retr(ies): %s", retries, truncate(verdict.Feedback, 300))
}

// interrupted is the error of a task stopped by its context (Ctrl-C or the
// run deadline) — distinct from a failure, so nothing retries or replans it.
func interrupted(ctx context.Context) error {
	return fmt.Errorf("interrupted: %w", ctx.Err())
}

// mentionsMCPServer reports whether the goal names one of the wired MCP servers
// (word match, case-insensitive) — the run-dependent half of ClassMCP detection.
func mentionsMCPServer(goal string, clients []*tools.MCPClient) bool {
	g := strings.ToLower(goal)
	for _, cl := range clients {
		name := strings.ToLower(cl.Name)
		if name == "" {
			continue
		}
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(g) {
			return true
		}
	}
	return false
}

// recordOutcome writes the (role, class, model) rating observation (#17). Dual-write:
// the COARSE role bucket always (byte-identical to the pre-#17 single Update — keeps
// legacy data warm as a fallback prior), plus the FINE (role/class) bucket when the
// router is active OR under PinFamily (the write-iff-read / bench-seed path; routing-off
// writes only the coarse bucket, preserving the byte-identical no-#17 behavior).
func recordOutcome(d *Deps, t Task, art Artifact, accepted bool) {
	if d.Rating == nil || art.Model == "" {
		return
	}
	coarse := string(t.Role)
	obs := []rating.Observation{{Bucket: coarse, Model: art.Model, Passed: accepted, CostUSD: art.Cost}}
	if fine := ratingBucket(t.Role, t.Class); (d.routingActive() || d.PinFamily) && fine != coarse {
		obs = append(obs, rating.Observation{Bucket: fine, Model: art.Model, Passed: accepted, CostUSD: art.Cost})
	}
	d.Rating.UpdateMany(obs) // one save() for the coarse+fine pair
}

// recordWorkerError records a HARD worker failure (the run errored, producing no
// accepted artifact) as a rating failure, so the reliability-first router learns to
// avoid an error-prone model (e.g. one returning malformed tool-call JSON). A context
// cancellation (user Ctrl-C / shutdown) is excluded — that is not the model's fault.
// Relies on DefaultRunner carrying the picked Model on its error-path Artifact.
func recordWorkerError(d *Deps, t Task, art Artifact, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	recordOutcome(d, t, art, false)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// isFullGoSuite reports whether the acceptance command already runs the whole Go
// test suite (so the separate PASS_TO_PASS regression scan would be redundant).
// Token-based so intervening flags (`go test -race ./...`) still match.
func isFullGoSuite(acceptance string) bool {
	f := strings.Fields(acceptance)
	sawGoTest := false
	for i, tok := range f {
		if tok == "go" && i+1 < len(f) && f[i+1] == "test" {
			sawGoTest = true
		}
		if sawGoTest && (tok == "./..." || strings.HasSuffix(tok, "/...")) {
			return true
		}
	}
	return false
}

// tail returns the last n bytes (build/test errors land at the END of output, so
// a tail is more actionable than a head truncation).
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// structuredFailure distills acceptance output into the most actionable feedback:
// the failing-test / error lines (Go `--- FAIL:`, pytest `FAILED`, compiler
// `: error:`, `panic:`) with a little following context when present, otherwise
// the TAIL of the output rather than a head truncation.
func structuredFailure(out string) string {
	lines := strings.Split(out, "\n")
	var hits []string
	sawCause := false // a concrete compiler/assertion line, not just a FAIL summary
	for i, ln := range lines {
		l := strings.TrimSpace(ln)
		cause := reGoCompile.MatchString(l) || strings.HasPrefix(l, "# ") || // Go build error / package header
			strings.Contains(l, ": error:") || strings.HasPrefix(l, "Error:") ||
			strings.HasPrefix(l, "panic:") || strings.HasPrefix(l, "E   ") // pytest assertion
		hit := cause || strings.HasPrefix(l, "--- FAIL:") || strings.HasPrefix(l, "FAILED") ||
			strings.HasPrefix(l, "FAIL\t")
		if !hit {
			continue
		}
		if cause {
			sawCause = true
		}
		end := i + 3
		if end > len(lines) {
			end = len(lines)
		}
		hits = append(hits, strings.Join(lines[i:end], "\n"))
		if len(hits) >= 20 {
			break
		}
	}
	if len(hits) == 0 {
		return tail(out, 2000)
	}
	res := truncate(strings.Join(hits, "\n"), 1600)
	// If we only matched test/package FAIL summaries (no concrete cause), the
	// underlying error is elsewhere — append the tail so it is never lost.
	if !sawCause {
		res += "\n--- (output tail) ---\n" + tail(out, 600)
	}
	return res
}
