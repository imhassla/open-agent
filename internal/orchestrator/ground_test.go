package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imhassla/open-agent/internal/llm"
)

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProbeProjectGoModule(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"go.mod": "module x\n", "calc.go": "package x\nfunc Add(a, b int) int { return a + b }\n"})
	p := ProbeProject(dir)
	if !p.GoModule || !p.has("go") || p.Empty {
		t.Fatalf("go module not detected: %+v", p)
	}
	if p.TestCommand != "go build ./... && go test ./..." {
		t.Fatalf("TestCommand = %q", p.TestCommand)
	}
	if strings.Contains(p.PromptBlock(), "NO go.mod") {
		t.Fatal("prompt claims no go.mod for a Go module")
	}
}

func TestProbeProjectPython(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"wc.py":      "def count(s):\n    return len(s.split())\n",
		"test_wc.py": "from wc import count\n\ndef test_count():\n    assert count('a b') == 2\n",
	})
	p := ProbeProject(dir)
	if p.GoModule || !p.has("python") || p.PythonTestStyle != "pytest" || len(p.PythonTests) != 1 {
		t.Fatalf("python project not profiled: %+v", p)
	}
	block := p.PromptBlock()
	if !strings.Contains(block, "NO go.mod") || !strings.Contains(block, "test_wc.py") {
		t.Fatalf("prompt block missing facts:\n%s", block)
	}
	if p.PytestAvailable {
		if p.TestCommand != "python3 -m pytest -q" {
			t.Fatalf("TestCommand = %q", p.TestCommand)
		}
		return
	}
	if p.TestCommand != pyFuncRunner {
		t.Fatalf("without pytest the stdlib runner is the suite command, got %q", p.TestCommand)
	}
	if !strings.Contains(block, "pytest is NOT installed") || strings.Contains(block, "import glob") || !strings.Contains(block, "command: python3 -m pytest -q") {
		t.Fatalf("prompt block must state pytest is missing and elide the runner body:\n%s", block)
	}
}

func TestProbeProjectUnittestAndEmpty(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"calc.py":      "def add(a, b):\n    return a + b\n",
		"test_calc.py": "import unittest\nfrom calc import add\n\nclass T(unittest.TestCase):\n    def test_add(self):\n        self.assertEqual(add(1, 2), 3)\n",
	})
	p := ProbeProject(dir)
	if p.PythonTestStyle != "unittest" {
		t.Fatalf("style = %q", p.PythonTestStyle)
	}
	if !p.PytestAvailable && p.TestCommand != "python3 -m unittest discover -v" {
		t.Fatalf("TestCommand = %q", p.TestCommand)
	}
	empty := ProbeProject(t.TempDir())
	if !empty.Empty || !strings.Contains(empty.PromptBlock(), "EMPTY") {
		t.Fatalf("empty dir not reported: %+v", empty)
	}
}

// TestPyFuncRunner executes the stdlib runner: it must pass a green suite, fail
// a red one, and fail when there are no tests at all.
func TestPyFuncRunner(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	run := func(files map[string]string) error {
		dir := t.TempDir()
		writeFiles(t, dir, files)
		cmd := exec.Command("bash", "-c", pyFuncRunner)
		cmd.Dir = dir
		return cmd.Run()
	}
	if err := run(map[string]string{"m.py": "X = 1\n", "test_m.py": "from m import X\n\ndef test_x():\n    assert X == 1\n"}); err != nil {
		t.Fatalf("green suite failed: %v", err)
	}
	if err := run(map[string]string{"tests/test_m.py": "def test_x():\n    assert 1 == 2\n"}); err == nil {
		t.Fatal("red suite passed")
	}
	if err := run(map[string]string{"m.py": "X = 1\n"}); err == nil {
		t.Fatal("no tests must not pass")
	}
	if err := lintAcceptance(pyFuncRunner); err != nil {
		t.Fatalf("runner fails the acceptance lint: %v", err)
	}
}

func TestAcceptanceIsProse(t *testing.T) {
	prose := []string{
		"N/A - textual output only",
		"Manual verification: the answer is a single integer matching the count",
		"The response requests both the missing prior context and the desired continuation",
		"Verify the output manually.",
	}
	for _, a := range prose {
		if !acceptanceIsProse(a) {
			t.Errorf("prose not detected: %q", a)
		}
	}
	commands := []string{
		"go build ./... && go test ./...",
		"python3 -m unittest discover -v",
		"pytest -q test_wc.py",
		"CI=1 go test ./...",
		"test -s out.txt && grep -q ok out.txt",
		"[ -f a ] && ./run.sh",
		"export CI=1; make test",
		"somecli --check",
		"! grep -q TODO main.go",
	}
	for _, a := range commands {
		if acceptanceIsProse(a) {
			t.Errorf("command flagged as prose: %q", a)
		}
	}
}

var pyProfile = ProjectProfile{Ecosystems: []string{"python"}, Tools: []string{"python3"},
	PythonTests: []string{"test_wc.py"}, PythonTestStyle: "pytest", TestCommand: pyFuncRunner}

func TestGroundPlanRepairsAcceptance(t *testing.T) {
	p := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleCode, Goal: "Produce the user-facing clarification message", Acceptance: "N/A - textual output only"},
		{ID: "t2", Role: RoleCode, Goal: "Add a --json flag to wc.py", Acceptance: "Manual verification: run it"},
		{ID: "t3", Role: RoleCode, Goal: "Implement the --json flag with a test", Acceptance: "go build ./... && go test ./..."},
		{ID: "t4", Role: RoleCode, Goal: "Add pytest tests in test_wc.py", Acceptance: "pytest -q test_wc.py"},
		{ID: "t5", Role: RoleCode, Goal: "Wire the UI", Acceptance: "npm test"},
		{ID: "t6", Role: RoleCode, Goal: "Fix wc.py", Acceptance: "python3 -m unittest discover"},
	}}
	notes := groundPlan(p, pyProfile)
	got := map[string]Task{}
	for _, tk := range p.Tasks {
		got[tk.ID] = tk
	}
	if got["t1"].Role != RoleAsk || got["t1"].Acceptance != "" {
		t.Errorf("prose text task: %+v", got["t1"])
	}
	if got["t2"].Role != RoleCode || got["t2"].Acceptance != "" {
		t.Errorf("prose acceptance on a file task must drop the command but keep the role: %+v", got["t2"])
	}
	if got["t3"].Acceptance != pyFuncRunner {
		t.Errorf("go acceptance in a python project not replaced: %q", got["t3"].Acceptance)
	}
	if got["t4"].Acceptance != pyFuncRunner {
		t.Errorf("pytest without pytest not replaced: %q", got["t4"].Acceptance)
	}
	if got["t5"].Acceptance != pyFuncRunner {
		t.Errorf("npm acceptance without package.json: %q", got["t5"].Acceptance)
	}
	if got["t6"].Acceptance != "python3 -m unittest discover" {
		t.Errorf("valid acceptance changed: %q", got["t6"].Acceptance)
	}
	if len(notes) != 5 {
		t.Errorf("notes = %v", notes)
	}
}

func TestGroundPlanKeepsLegitimateToolchains(t *testing.T) {
	empty := ProjectProfile{Empty: true, Tools: []string{"go", "python3"}}
	p := &Plan{Goal: "Create a Go module with stack.go", Tasks: []Task{
		{ID: "t1", Role: RoleCode, Goal: "Create go.mod and stack.go with tests", Acceptance: "go build ./... && go test ./..."},
	}}
	groundPlan(p, empty)
	if p.Tasks[0].Acceptance != "go build ./... && go test ./..." {
		t.Fatalf("go acceptance for a task creating the module was dropped: %q", p.Tasks[0].Acceptance)
	}
	goProf := ProjectProfile{GoModule: true, Ecosystems: []string{"go"}, Tools: []string{"go"}, TestCommand: "go build ./... && go test ./..."}
	p = &Plan{Goal: "g", Tasks: []Task{{ID: "t1", Role: RoleCode, Goal: "add Div", Acceptance: "go test ./..."}}}
	if notes := groundPlan(p, goProf); len(notes) != 0 || p.Tasks[0].Acceptance != "go test ./..." {
		t.Fatalf("valid go acceptance changed: %v %q", notes, p.Tasks[0].Acceptance)
	}
	// pytest in an empty dir without pytest, task names a python test → runner.
	p = &Plan{Goal: "g", Tasks: []Task{{ID: "t1", Role: RoleCode, Goal: "Create fizzbuzz.py and test_fizzbuzz.py", Acceptance: "python3 -m pytest -q"}}}
	groundPlan(p, empty)
	if p.Tasks[0].Acceptance != pyFuncRunner {
		t.Fatalf("pytest in empty python project: %q", p.Tasks[0].Acceptance)
	}
}

func TestModulePytest(t *testing.T) {
	prof := ProjectProfile{PytestAvailable: true, Ecosystems: []string{"python"}}
	for in, want := range map[string]string{
		"pytest -q test_wc.py":                 "python3 -m pytest -q test_wc.py",
		"python3 -m pytest -q":                 "python3 -m pytest -q",
		"cd sub && pytest -x && pytest tests/": "cd sub && python3 -m pytest -x && python3 -m pytest tests/",
		"python3 -m unittest discover":         "python3 -m unittest discover",
	} {
		if got := modulePytest(in, prof); got != want {
			t.Errorf("modulePytest(%q) = %q, want %q", in, got, want)
		}
	}
	prof.PytestBinary = true
	if got := modulePytest("pytest -q", prof); got != "pytest -q" {
		t.Errorf("binary on PATH must keep bare pytest: %q", got)
	}
}

func TestCollapseAskChain(t *testing.T) {
	p := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleAsk, Goal: "Identify the exact reply requested"},
		{ID: "t2", Role: RoleAsk, Goal: "Return the reply", Deps: []string{"t1"}, OutputFormat: "plain text"},
	}}
	if !collapseAskChain(p, "Reply exactly: noted") {
		t.Fatal("linear ask chain not collapsed")
	}
	if len(p.Tasks) != 1 || p.Tasks[0].Goal != "Reply exactly: noted" || p.Tasks[0].Role != RoleAsk || p.Tasks[0].OutputFormat != "plain text" {
		t.Fatalf("collapsed plan = %+v", p.Tasks)
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	par := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleAsk, Goal: "pros of A"}, {ID: "t2", Role: RoleAsk, Goal: "pros of B"},
		{ID: "t3", Role: RoleAsk, Goal: "compare", Deps: []string{"t1", "t2"}},
	}}
	if collapseAskChain(par, "compare A and B") || len(par.Tasks) != 3 {
		t.Fatal("parallel ask plan must be kept")
	}
	mixed := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleCode, Goal: "write a.py"}, {ID: "t2", Role: RoleAsk, Goal: "summarize", Deps: []string{"t1"}},
	}}
	if collapseAskChain(mixed, "g") {
		t.Fatal("plan with a code task must be kept")
	}
}

func TestPruneReadOnlyInvestigateTask(t *testing.T) {
	// The live json-flag plan: a non-terminal "locate … and report" code task,
	// scoped read-only by the planner, whose worker wrote scratch-note-*.md.
	p := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleCode, Goal: "Locate the existing CLI entry point that computes and prints counts, determine how flags are parsed, and report the file paths",
			Boundaries: "Read-only inspection plus optionally a scratch note; DO NOT modify any source file"},
		{ID: "t2", Role: RoleCode, Goal: "Implement the --json flag with a test", Deps: []string{"t1"}},
	}}
	pruneRedundantTasks(p)
	if len(p.Tasks) != 1 || p.Tasks[0].ID != "t2" || len(p.Tasks[0].Deps) != 0 {
		t.Fatalf("read-only survey task not pruned: %+v", p.Tasks)
	}
	// A real task that merely must not modify EXISTING files survives.
	keep := &Plan{Goal: "g", Tasks: []Task{
		{ID: "t1", Role: RoleCode, Goal: "Create titlecase.go implementing TitleCase", Boundaries: "do not modify existing files"},
		{ID: "t2", Role: RoleCode, Goal: "Add a CLI flag using TitleCase", Deps: []string{"t1"}},
	}}
	pruneRedundantTasks(keep)
	if len(keep.Tasks) != 2 {
		t.Fatalf("real task pruned: %+v", keep.Tasks)
	}
}

// promptCapture records the planner prompt so a test can assert what the
// planner was shown.
type promptCapture struct {
	countingDoer
	user string
}

func (c *promptCapture) Chat(ctx context.Context, m []llm.Message, o llm.ChatOptions) (*llm.Response, error) {
	c.mu.Lock()
	if len(m) > 1 {
		c.user = m[1].Content
	}
	c.mu.Unlock()
	return c.countingDoer.Chat(ctx, m, o)
}

func TestAdaptiveConsensusSkipsFanOutForSmallPlans(t *testing.T) {
	prev := probeProjectFn
	probeProjectFn = func() ProjectProfile { return pyProfile }
	t.Cleanup(func() { probeProjectFn = prev })

	js := `{"goal":"g","tasks":[{"id":"t1","goal":"Add a --json flag to wc.py with a test","role":"code","deps":[],"acceptance":"go build ./... && go test ./..."}]}`
	cd := &promptCapture{countingDoer: countingDoer{inner: planDoer{json: js}}}
	d := testDeps(t, cd)
	d.Family = FamilyKimi
	// Not atomic (sequencing conjunction) → the old path fanned out to 3 planners.
	p, err := MakePlanConsensus(context.Background(), d, "Add a --json flag to the CLI and then add a test covering it", 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cd.calls != 1 {
		t.Fatalf("a 1-task primary plan must not fan out: %d planner calls", cd.calls)
	}
	if !strings.Contains(cd.user, "PROJECT CONTEXT") || !strings.Contains(cd.user, "NO go.mod") {
		t.Fatalf("planner prompt lacks the project context:\n%s", cd.user)
	}
	if p.Tasks[0].Acceptance != pyFuncRunner {
		t.Fatalf("plan not grounded: %q", p.Tasks[0].Acceptance)
	}

	big := `{"goal":"g","tasks":[{"id":"t1","goal":"write a.py","role":"code","deps":[]},{"id":"t2","goal":"write b.py","role":"code","deps":[]},{"id":"t3","goal":"write c.py using a and b","role":"code","deps":["t1","t2"]}]}`
	cd2 := &countingDoer{inner: planDoer{json: big}}
	d2 := testDeps(t, cd2)
	d2.Family = FamilyKimi
	if _, err := MakePlanConsensus(context.Background(), d2, "Add a, then b, then c", 3, nil); err != nil {
		t.Fatal(err)
	}
	if cd2.calls < 3 {
		t.Fatalf("a multi-part plan must still get consensus: %d calls", cd2.calls)
	}
}

// TestDualGateTestsOnlyChange: adding tests for EXISTING behavior has no code
// delta, so the gate must not demand FAIL_TO_PASS — except for a bugfix, where a
// tests-only "fix" is exactly what the gate exists to reject.
func TestDualGateTestsOnlyChange(t *testing.T) {
	for _, tool := range []string{"git", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " not on PATH")
		}
	}
	dir := t.TempDir()
	t.Chdir(dir)
	writeFiles(t, dir, map[string]string{
		"wc.py":      "def count(s):\n    return len(s.split())\n",
		"test_wc.py": "from wc import count\n\ndef test_count():\n    assert count('a b') == 2\n",
	})
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.email=a@b", "-c", "user.name=a", "commit", "-q", "-m", "init"}} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	writeFiles(t, dir, map[string]string{"test_wc.py": "from wc import count\n\ndef test_count():\n    assert count('a b') == 2\n\ndef test_empty():\n    assert count('') == 0\n"})
	v := DualGateVerifier{RepoRoot: dir, TimeoutSec: 60}
	task := Task{ID: "t1", Role: RoleCode, Goal: "Add tests in test_wc.py", Acceptance: pyFuncRunner, Class: ClassCodegen}
	if got := v.Verify(context.Background(), task, Artifact{}); !got.Pass {
		t.Fatalf("tests-only change rejected: %+v", got)
	}
	task.Class = ClassBugfix
	if got := v.Verify(context.Background(), task, Artifact{}); got.Pass {
		t.Fatal("a bugfix that only edits tests must stay under the test-delta gate")
	}
}
