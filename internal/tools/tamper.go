package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	git "github.com/go-git/go-git/v5"
)

func isGoTestFile(path string) bool { return strings.HasSuffix(path, "_test.go") }

// isTestData reports whether path is under a Go `testdata` directory — test-support
// input (golden files, fixtures) that the toolchain never compiles. The test-delta
// gate keeps the WORKTREE version of these (alongside test files) so a test isn't
// spuriously red on the baseline merely because a NEW fixture it reads is absent.
func isTestData(path string) bool {
	return strings.HasPrefix(path, "testdata/") || strings.Contains(path, "/testdata/")
}

// TestTamperCheck guards against the agent satisfying the gate by WEAKENING an
// existing test rather than fixing the code. When the change MODIFIES one or more
// existing Go test files, it builds an isolated checkout with those test files
// restored to HEAD (the change's non-test edits applied on top) and runs the
// acceptance command there. If the ORIGINAL tests fail against the new code,
// tampered=true. ran=false when no existing test file was modified (nothing to
// guard). Newly-added test files are intentionally ignored (they are not
// "original" tests). Deletions are out of scope (handled by the regression gate).
func TestTamperCheck(ctx context.Context, root, command string, timeoutSec int) (tampered, ran bool) {
	repo, err := openRepo(root)
	if err != nil {
		return false, false
	}
	_, st, err := worktreeStatus(repo)
	if err != nil {
		return false, false
	}
	touched := false
	for path, s := range st {
		if !isGoTestFile(path) {
			continue
		}
		// Modified / deleted / renamed existing test files are all ways to weaken
		// the suite. (Newly-added test files are ignored — not "original" tests.)
		for _, code := range []git.StatusCode{s.Worktree, s.Staging} {
			if code == git.Modified || code == git.Deleted || code == git.Renamed {
				touched = true
			}
		}
	}
	if !touched {
		return false, false
	}

	// Checkout = HEAD + deps + the change's NON-test edits (test files stay at HEAD,
	// and deleted test files are restored by materializeWithChanges).
	dir, cleanup, ok := materializeWithChanges(root, isGoTestFile)
	if !ok {
		return false, false
	}
	defer cleanup()

	out, err := BashExecDir(ctx, dir, command, timeoutSec)
	if err != nil {
		return false, false // timeout / cancellation → indeterminate, not tampering
	}
	passed := !strings.HasPrefix(out, "exit error:")
	return !passed, true // original tests fail under the new code → likely tampered
}

// assertionLine reports whether a trimmed source line carries a test assertion or
// defines a test/benchmark/fuzz entry point — the unit of "test strength" the
// refactor guard counts. A pure callee rename keeps the line count intact, so a
// behavior-preserving refactor of the code under test is NOT flagged.
func assertionLine(l string) bool {
	if strings.HasPrefix(l, "func Test") || strings.HasPrefix(l, "func Benchmark") || strings.HasPrefix(l, "func Fuzz") {
		return true
	}
	for _, m := range []string{"t.Error", "t.Errorf", "t.Fatal", "t.Fatalf", "assert.", "require.", "t.Run("} {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

// countAssertions counts assertion-ish lines in a Go test source blob.
func countAssertions(src string) int {
	n := 0
	for _, ln := range strings.Split(src, "\n") {
		if assertionLine(strings.TrimSpace(ln)) {
			n++
		}
	}
	return n
}

// testFuncNames returns the set of `func Test*` names defined in a Go test source.
func testFuncNames(src string) map[string]bool {
	names := map[string]bool{}
	for _, ln := range strings.Split(src, "\n") {
		t := strings.TrimSpace(ln)
		if !strings.HasPrefix(t, "func Test") {
			continue
		}
		rest := strings.TrimPrefix(t, "func ")
		if i := strings.IndexAny(rest, "("); i > 0 {
			names[rest[:i]] = true
		}
	}
	return names
}

// TestsWeakened reports (BLOCKING, for planner-declared refactor tasks) whether the
// change weakens the EXISTING test suite — the way a "behavior-preserving refactor"
// can cheat the post-change-only gate, which does not demand a test-delta. It looks
// only at Go test files TRACKED at HEAD (newly-added test files are ignored):
//   - a DELETED existing test file → weakened (evidence names it);
//   - a MODIFIED existing test file whose assertion-ish line count dropped, or that
//     dropped a `func Test*` name present at HEAD → weakened (evidence: file +
//     counts / missing test name).
//
// A pure rename that keeps the counts is NOT weakened. ran=false when there is no
// repo or no touched existing test file (nothing to guard).
func TestsWeakened(root string) (weakened bool, evidence string, ran bool) {
	repo, err := openRepo(root)
	if err != nil {
		return false, "", false
	}
	wt, st, err := worktreeStatus(repo)
	if err != nil {
		return false, "", false
	}
	tree := headTree(repo)
	if tree == nil {
		return false, "", false
	}
	base := wt.Filesystem.Root()
	for path, s := range st {
		if !isGoTestFile(path) {
			continue
		}
		headFile, herr := tree.File(path)
		if herr != nil {
			continue // not tracked at HEAD (newly added) → ignore
		}
		deleted := s.Worktree == git.Deleted || s.Staging == git.Deleted
		modified := s.Worktree == git.Modified || s.Staging == git.Modified
		if !deleted && !modified {
			continue
		}
		ran = true
		headSrc, cerr := headFile.Contents()
		if cerr != nil {
			continue
		}
		if deleted {
			return true, "deleted existing test file " + path, true
		}
		wtSrc, rerr := os.ReadFile(filepath.Join(base, filepath.FromSlash(path)))
		if rerr != nil {
			return true, "existing test file " + path + " is missing from the worktree", true
		}
		headN, wtN := countAssertions(headSrc), countAssertions(string(wtSrc))
		if wtN < headN {
			return true, fmt.Sprintf("%s has %d assertion line(s) vs %d at HEAD", path, wtN, headN), true
		}
		headFns := testFuncNames(headSrc)
		wtFns := testFuncNames(string(wtSrc))
		for name := range headFns {
			if !wtFns[name] {
				return true, "test " + name + " in " + path + " was removed", true
			}
		}
	}
	return false, "", ran
}
