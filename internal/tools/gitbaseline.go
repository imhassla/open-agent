package tools

import (
	"context"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
)

// RunWorktreeTestsOnBaselineCode implements TEST-DELTA FAIL_TO_PASS (the D12 gate):
// it runs the WORKTREE's test files (and test fixtures) against HEAD's NON-test
// PRODUCTION code — an isolated checkout of HEAD code plus only the change's test
// edits — and reports whether they FAIL there. This is the TEST-DELTA form of
// FAIL_TO_PASS, so it is satisfied by (a) a bugfix whose failing test is
// committed-red at HEAD, (b) a bugfix that writes its own repro
// test, and (c) a feature-add whose new test references not-yet-existing symbols
// (compile-fails on HEAD code) — while a change with NO distinguishing test (a vacuous
// feature-add, or a behavior-preserving refactor) stays GREEN on baseline, so the
// caller rejects it (refactors are routed past this gate by class).
//
// What is kept from the WORKTREE (not restored to HEAD): Go test files (*_test.go)
// AND testdata/ fixtures — so a test isn't spuriously red on the baseline merely
// because a NEW fixture it reads is absent (which would be a fixture-missing failure,
// not a code delta). Everything else (production code, configs) is restored to HEAD.
//
// SCOPE: tests are recognized per ecosystem by IsTestPath (Go *_test.go, Python
// test_*.py / *_test.py / conftest.py, JS/TS *.test.* / *_test.*, testdata/). It
// used to be Go-only: a Python feature-add then had its new test restored away
// with the code, stayed green on baseline and was false-rejected (observed live:
// a correct --json flag with a correct test failed verification twice and was
// replanned).
//
// The live tree is never mutated, each call is an isolated
// checkout (crash- and concurrency-safe), a clean tree is unestablished, and a flaky
// baseline (fail→pass on rerun) reports established=false so the caller falls back.
func RunWorktreeTestsOnBaselineCode(ctx context.Context, root, command string, timeoutSec int) (baselineFailed, established bool) {
	top, err := repoTop(root)
	if err != nil {
		return false, false
	}
	st, err := repoStatus(ctx, top)
	if err != nil {
		return false, false
	}
	// materializeWithChanges does NOT guard a clean tree; a clean tree has no
	// test-delta to gate against, so it is unestablished (caller falls back).
	if st.IsClean() {
		return false, false
	}
	// Checkout = HEAD code with production files restored to HEAD (so all production
	// code is the pre-change version), and the worktree's TEST files + testdata
	// fixtures applied (kept, not restored).
	dir, cleanup, ok := materializeWithChanges(root, func(p string) bool { return !IsTestPath(p) })
	if !ok {
		return false, false
	}
	defer cleanup()

	runDir := func() bool {
		out, err := BashExecDir(ctx, dir, command, timeoutSec)
		return err == nil && !strings.HasPrefix(out, "exit error:")
	}
	if runDir() {
		return false, true // tests pass against HEAD code → no test-delta (caller rejects)
	}
	// Confirm the failure is deterministic; a flip means a flaky baseline whose
	// FAIL_TO_PASS signal can't be trusted → unestablished (fall back).
	if runDir() {
		return false, false
	}
	return true, true
}

// GitLog returns the most recent commits (hash, date, subject).
func GitLog(root string, n int) (string, error) {
	if n <= 0 {
		n = 10
	}
	if root == "" {
		root = "."
	}
	out, err := gitRun(context.Background(), root, "log", "-z", "-n", strconv.Itoa(n),
		"--date=short", "--format=%H %ad %B")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, rec := range strings.Split(out, "\x00") {
		// "<hash> <YYYY-MM-DD> <raw message>"
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), " ", 3)
		if len(f) < 2 || len(f[0]) < 8 {
			continue
		}
		msg := ""
		if len(f) == 3 {
			msg = firstLine(f[2])
		}
		fmt.Fprintf(&b, "%s %s  %s\n", f[0][:8], f[1], msg)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// GitDirtyPaths preserves the exact repo-relative names from Git's NUL-separated
// status. The human-readable GitStatus listing cannot round-trip embedded newlines.
func GitDirtyPaths(root string) (map[string]bool, error) {
	top, err := repoTop(root)
	if err != nil {
		return nil, err
	}
	st, err := repoStatus(context.Background(), top)
	if err != nil {
		return nil, err
	}
	paths := make(map[string]bool, len(st))
	for p := range st {
		paths[p] = true
	}
	return paths, nil
}

// GitStatus lists changed files (staging+worktree status codes), or "clean".
func GitStatus(root string) (string, error) {
	top, err := repoTop(root)
	if err != nil {
		return "", err
	}
	st, err := repoStatus(context.Background(), top)
	if err != nil {
		return "", err
	}
	if st.IsClean() {
		return "clean", nil
	}
	paths := make([]string, 0, len(st))
	for p := range st {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var b strings.Builder
	for _, p := range paths {
		s := st[p]
		fmt.Fprintf(&b, "%c%c %s\n", s.Staging, s.Worktree, p)
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// GitBlame returns per-line authorship (commit, author email) of a file as
// committed at HEAD (optionally a line range).
func GitBlame(root, path string, start, end int) (string, error) {
	top, err := repoTop(root)
	if err != nil {
		return "", err
	}
	out, err := gitRun(context.Background(), top, "blame", "--line-porcelain", "HEAD", "--", path)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	var hash, author string
	ln := 0
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "\t") {
			// Content line: closes the current entry.
			if (start <= 0 || ln >= start) && (end <= 0 || ln <= end) {
				h := hash
				if len(h) > 8 {
					h = h[:8]
				}
				fmt.Fprintf(&b, "%s %-16s %d: %s\n", h, clip(author, 16), ln, line[1:])
			}
			hash, author = "", ""
			continue
		}
		if hash == "" {
			// Entry header: "<hash> <orig-line> <final-line> [<group-size>]".
			if f := strings.Fields(line); len(f) >= 3 {
				hash = f[0]
				ln, _ = strconv.Atoi(f[2])
			}
			continue
		}
		if m, ok := strings.CutPrefix(line, "author-mail "); ok {
			author = strings.TrimSuffix(strings.TrimPrefix(m, "<"), ">")
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i != -1 {
		return s[:i]
	}
	return s
}

// IsTestPath reports whether a repo-relative path is a test file or test
// fixture in any supported ecosystem.
func IsTestPath(p string) bool {
	return isGoTestFile(p) || isAnyTestFile(p) || isTestData(p) || path.Base(p) == "conftest.py"
}

// OnlyTestsChanged reports whether every uncommitted change under root is a
// test file or fixture (ran=false for a non-repo or a clean tree). A tests-only
// change has no production code delta, so FAIL_TO_PASS cannot apply to it.
func OnlyTestsChanged(root string) (only, ran bool) {
	top, err := repoTop(root)
	if err != nil {
		return false, false
	}
	st, err := repoStatus(context.Background(), top)
	if err != nil || st.IsClean() {
		return false, false
	}
	for p, fs := range st {
		if fs.unmodified() {
			continue
		}
		if !IsTestPath(p) {
			return false, true
		}
	}
	return true, true
}
