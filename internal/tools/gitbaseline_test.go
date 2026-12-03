package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func initRepoWith(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir) // guardrails confine writes to cwd
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "v.txt"), content)
	wt, _ := repo.Worktree()
	if _, err := wt.Add("v.txt"); err != nil {
		t.Fatal(err)
	}
	_, err = wt.Commit("init commit", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1000, 0)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGitLogAndStatus(t *testing.T) {
	dir := initRepoWith(t, "X\n")
	logOut, err := GitLog(dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logOut, "init commit") {
		t.Errorf("log missing commit:\n%s", logOut)
	}
	if s, _ := GitStatus(dir); s != "clean" {
		t.Errorf("expected clean, got %q", s)
	}
	writeFile(t, filepath.Join(dir, "v.txt"), "Y\n")
	if s, _ := GitStatus(dir); !strings.Contains(s, "v.txt") {
		t.Errorf("status missing change:\n%s", s)
	}
}

// --- D12 test-delta gate: RunWorktreeTestsOnBaselineCode ---

// committed-red bugfix: HEAD has buggy code + a committed test that fails it; the
// fix is uncommitted. Worktree test (unchanged) on HEAD code (buggy) → fails.
func TestWorktreeBaselineCommittedRedBugfix(t *testing.T) {
	dir, _ := initGoRepo(t, "return a - b") // committed: TestAdd(1,2)==3 FAILS on a-b
	writeFile(t, filepath.Join(dir, "m.go"), "package regress\n\nfunc Add(a, b int) int { return a + b }\n")
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || !failed {
		t.Errorf("committed-red bugfix: failed=%v established=%v, want true/true", failed, established)
	}
}

// feature-add: HEAD is green; the change adds a NEW test referencing a not-yet-
// existing symbol (+ its impl). Test files come from the worktree, production is
// restored to HEAD → the new test compile-fails on HEAD code → red on baseline.
func TestWorktreeBaselineFeatureAdd(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b") // HEAD green
	writeFile(t, filepath.Join(dir, "mul.go"), "package regress\n\nfunc Mul(a, b int) int { return a * b }\n")
	writeFile(t, filepath.Join(dir, "mul_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) { if Mul(2, 3) != 6 { t.Fatal(\"bad\") } }\n")
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || !failed {
		t.Errorf("feature-add: failed=%v established=%v, want true/true (new test compile-fails on HEAD code)", failed, established)
	}
}

// behavior-preserving change (refactor): production edited, tests unchanged → the
// (unchanged) tests pass against HEAD code too → GREEN on baseline (caller rejects;
// refactor must be class-exempted from this gate).
func TestWorktreeBaselineBehaviorPreserving(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b")
	writeFile(t, filepath.Join(dir, "m.go"), "package regress\n\nfunc Add(a, b int) int { return b + a }\n") // same behavior
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || failed {
		t.Errorf("behavior-preserving: failed=%v established=%v, want false/true (green on baseline)", failed, established)
	}
}

// clean tree and non-repo are both unestablished (caller falls back).
func TestWorktreeBaselineUnestablished(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b") // clean, committed
	if failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60); failed || established {
		t.Errorf("clean tree: failed=%v established=%v, want false/false", failed, established)
	}
	if failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), t.TempDir(), "go test ./...", 60); failed || established {
		t.Errorf("non-repo: failed=%v established=%v, want false/false", failed, established)
	}
}

// vacuous feature using NEW testdata: zero production change, a non-distinguishing
// test that only READS a new fixture. With testdata kept in the baseline the test
// PASSES there → GREEN on baseline → caller rejects. (Pins the testdata-hole fix:
// without it the missing fixture would make the test spuriously red = fake-accept.)
func TestWorktreeBaselineTestdataVacuous(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b") // HEAD green
	writeFile(t, filepath.Join(dir, "testdata/golden.txt"), "expected")
	writeFile(t, filepath.Join(dir, "gold_test.go"),
		"package regress\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestGold(t *testing.T) {\n\tb, err := os.ReadFile(\"testdata/golden.txt\")\n\tif err != nil {\n\t\tt.Fatal(err)\n\t}\n\tif string(b) != \"expected\" {\n\t\tt.Fatalf(\"got %q\", b)\n\t}\n}\n")
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || failed {
		t.Errorf("vacuous testdata feature must be GREEN on baseline (testdata kept), got failed=%v established=%v", failed, established)
	}
}

// weakened-test fake fix (J1): HEAD is buggy with a committed RED test; the change
// leaves the bug and WEAKENS the test to match the buggy code. The weakened test
// passes against HEAD code → GREEN on baseline → rejected (no real fix).
func TestWorktreeBaselineWeakenedTestRejected(t *testing.T) {
	dir, _ := initGoRepo(t, "return a - b") // HEAD buggy: TestAdd(1,2)==3 fails on a-b
	writeFile(t, filepath.Join(dir, "m_test.go"),
		"package regress\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != -1 { t.Fatal(\"weakened\") } }\n") // matches the bug; m.go untouched
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || failed {
		t.Errorf("a weakened test with no real fix must be GREEN on baseline → rejected, got failed=%v established=%v", failed, established)
	}
}

// deleting the only test is not a FAIL_TO_PASS: the baseline has no test → green.
func TestWorktreeBaselineDeletedTest(t *testing.T) {
	dir, _ := initGoRepo(t, "return a + b")
	if err := os.Remove(filepath.Join(dir, "m_test.go")); err != nil {
		t.Fatal(err)
	}
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, "go test ./...", 60)
	if !established || failed {
		t.Errorf("deleting the only test → no test-delta → green baseline, got failed=%v established=%v", failed, established)
	}
}

// GitStatus must respect .gitignore: ignored-but-present files are not dirt.
// (Field defect: reports/ made every consumer see a dirty tree — from clean
// checks to the shadow-package gate.)
func TestGitStatusRespectsGitignore(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir) // guardrails confine writes to cwd
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "main.go"), "package main\n")
	writeFile(t, filepath.Join(dir, ".gitignore"), "junk/\n*.log\n")
	wt, _ := repo.Worktree()
	for _, f := range []string{"main.go", ".gitignore"} {
		if _, aerr := wt.Add(f); aerr != nil {
			t.Fatal(aerr)
		}
	}
	if _, cerr := wt.Commit("seed", &git.CommitOptions{
		Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1000, 0)},
	}); cerr != nil {
		t.Fatal(cerr)
	}
	writeFile(t, filepath.Join(dir, "junk", "x.txt"), "ignored\n")
	writeFile(t, filepath.Join(dir, "trace.log"), "ignored too\n")

	st, serr := GitStatus(dir)
	if serr != nil {
		t.Fatal(serr)
	}
	if st != "clean" {
		t.Fatalf("ignored files reported as dirt:\n%s", st)
	}
	// A genuinely untracked file still shows.
	writeFile(t, filepath.Join(dir, "new.go"), "package main\n")
	st, _ = GitStatus(dir)
	if !strings.Contains(st, "new.go") || strings.Contains(st, "junk") {
		t.Fatalf("status wrong:\n%s", st)
	}
}

// initPyRepo commits a tiny Python project: wc.py + a passing test_wc.py.
func initPyRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "wc.py"), "def count(s):\n    return len(s.split())\n")
	writeFile(t, filepath.Join(dir, "test_wc.py"), "from wc import count\n\ndef test_count():\n    assert count('a b') == 2\n")
	wt, _ := repo.Worktree()
	for _, f := range []string{"wc.py", "test_wc.py"} {
		if _, err := wt.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wt.Commit("init", &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@t", When: time.Unix(1, 0)}}); err != nil {
		t.Fatal(err)
	}
	return dir
}

const pyTestCmd = "python3 -c \"import test_wc as m; [getattr(m, n)() for n in dir(m) if n.startswith('test_')]\""

// A Python feature-add: the new test (in an existing test_*.py) must be KEPT in
// the baseline checkout, so it fails against HEAD code (FAIL_TO_PASS holds).
func TestWorktreeBaselinePythonFeatureAdd(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	dir := initPyRepo(t)
	writeFile(t, filepath.Join(dir, "wc.py"), "def count(s):\n    return len(s.split())\n\ndef lines(s):\n    return len(s.splitlines())\n")
	writeFile(t, filepath.Join(dir, "test_wc.py"), "from wc import count\n\ndef test_count():\n    assert count('a b') == 2\n\ndef test_lines():\n    from wc import lines\n    assert lines('a\\nb') == 2\n")
	failed, established := RunWorktreeTestsOnBaselineCode(context.Background(), dir, pyTestCmd, 60)
	if !established || !failed {
		t.Fatalf("python feature-add: failed=%v established=%v, want true/true", failed, established)
	}
	if only, ran := OnlyTestsChanged(dir); !ran || only {
		t.Fatalf("code+test change reported as tests-only: only=%v ran=%v", only, ran)
	}
}

func TestOnlyTestsChanged(t *testing.T) {
	dir := initPyRepo(t)
	if _, ran := OnlyTestsChanged(dir); ran {
		t.Fatal("clean tree must be unestablished")
	}
	writeFile(t, filepath.Join(dir, "test_wc.py"), "from wc import count\n\ndef test_more():\n    assert count('') == 0\n")
	writeFile(t, filepath.Join(dir, "tests", "test_new.py"), "def test_x():\n    pass\n")
	if only, ran := OnlyTestsChanged(dir); !ran || !only {
		t.Fatalf("tests-only change: only=%v ran=%v", only, ran)
	}
	writeFile(t, filepath.Join(dir, "requirements.txt"), "pytest\n")
	if only, _ := OnlyTestsChanged(dir); only {
		t.Fatal("a manifest change is not a test change")
	}
}
