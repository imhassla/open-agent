package orchestrator

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/imhassla/open-agent/internal/tools"
)

// ProjectProfile is a deterministic, zero-model survey of the directory the run
// executes in (the process cwd — where every acceptance command runs). It grounds
// the planner: before it, the planner saw only the goal text and guessed the
// ecosystem, which produced `go build ./... && go test ./...` for a Python
// project, `pytest` where pytest is not installed, and prose like
// "N/A - textual output only" as a shell command. The same profile then
// validates and repairs the acceptance commands the planner emits
// (groundPlan), so a guess the prompt did not prevent never reaches a worker.
type ProjectProfile struct {
	// Empty: no source/project files at all (a new project).
	Empty bool
	// Ecosystems detected from project markers / source files, in a stable
	// order ("go", "python", "node", "rust").
	Ecosystems []string
	// GoModule: a go.mod at cwd or an ancestor (go build ./... works).
	GoModule bool
	// PackageJSON / CargoToml: marker files at cwd.
	PackageJSON bool
	NPMTest     bool // package.json has a real "test" script
	CargoToml   bool
	// Python test layout.
	PythonTests     []string // test files (relative), bounded
	PythonTestStyle string   // "pytest" (plain test_ functions), "unittest", "mixed", or ""
	PytestAvailable bool     // `python3 -c "import pytest"` succeeds
	PytestBinary    bool     // a `pytest` executable is on PATH
	// Toolchains found on PATH.
	Tools []string
	// TestCommand is the canonical whole-suite command for this project ("" if
	// none can be derived). It always runs here as-is: nothing is installed.
	TestCommand string
	// TopLevel lists the top-level entries (dirs end in "/"), bounded.
	TopLevel []string
	// Map is a small structural symbol map (tools.RepoMap), bounded.
	Map string
	// Makefile has a test target.
	MakeTest bool
}

// probeProjectFn is the planner's probe hook (a var so tests can pin a profile
// instead of surveying the package directory they happen to run in).
var probeProjectFn = func() ProjectProfile { return ProbeProject(".") }

const (
	probeMaxFiles  = 4000 // stop walking after this many entries (huge trees)
	probeMaxDepth  = 4
	probeTopLevel  = 40
	probeMapBytes  = 1500
	probeTestFiles = 12
)

var (
	pytestOnce   sync.Map // python3 path → bool
	reUnittest   = regexp.MustCompile(`(?m)^\s*(import unittest|from unittest\b)|unittest\.TestCase`)
	reTestFunc   = regexp.MustCompile(`(?m)^def test\w*\(`)
	reMakeTest   = regexp.MustCompile(`(?m)^test\s*:`)
	probeSkipDir = map[string]bool{"node_modules": true, "vendor": true, "__pycache__": true, "venv": true,
		"dist": true, "build": true, "target": true}
)

// ProbeProject surveys root. It is cheap (a bounded walk + at most one short
// python3 subprocess, cached per interpreter) and never fails: an unreadable
// tree yields an Empty profile.
func ProbeProject(root string) ProjectProfile {
	var p ProjectProfile
	if root == "" {
		root = "."
	}
	if ents, err := os.ReadDir(root); err == nil {
		for _, e := range ents {
			n := e.Name()
			if strings.HasPrefix(n, ".") {
				continue
			}
			if e.IsDir() {
				n += "/"
			}
			p.TopLevel = append(p.TopLevel, n)
		}
	}
	sort.Strings(p.TopLevel)
	if len(p.TopLevel) > probeTopLevel {
		p.TopLevel = append(p.TopLevel[:probeTopLevel], "…")
	}

	p.GoModule = findUp(root, "go.mod")
	p.CargoToml = exists(filepath.Join(root, "Cargo.toml"))
	if b, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		p.PackageJSON = true
		var pj struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(b, &pj) == nil {
			if s := pj.Scripts["test"]; s != "" && !strings.Contains(s, "no test specified") {
				p.NPMTest = true
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "Makefile")); err == nil && reMakeTest.Match(b) {
		p.MakeTest = true
	}

	// Bounded walk: source-file census + Python test files.
	var goFiles, pyFiles, jsFiles, rsFiles, n int
	unittestFiles, funcFiles := 0, 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		n++
		if n > probeMaxFiles {
			return filepath.SkipAll
		}
		rel, _ := filepath.Rel(root, path)
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || probeSkipDir[d.Name()]) {
				return filepath.SkipDir
			}
			if strings.Count(rel, string(filepath.Separator)) >= probeMaxDepth {
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".go":
			goFiles++
		case ".py":
			pyFiles++
			base := d.Name()
			if strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") {
				if len(p.PythonTests) < probeTestFiles {
					p.PythonTests = append(p.PythonTests, filepath.ToSlash(rel))
				}
				if b, err := os.ReadFile(path); err == nil {
					if reUnittest.Match(b) {
						unittestFiles++
					}
					if reTestFunc.Match(b) {
						funcFiles++
					}
				}
			}
		case ".js", ".ts", ".mjs", ".tsx", ".jsx":
			jsFiles++
		case ".rs":
			rsFiles++
		}
		return nil
	})

	if p.GoModule || goFiles > 0 {
		p.Ecosystems = append(p.Ecosystems, "go")
	}
	if pyFiles > 0 || exists(filepath.Join(root, "pyproject.toml")) || exists(filepath.Join(root, "setup.py")) {
		p.Ecosystems = append(p.Ecosystems, "python")
	}
	if p.PackageJSON || jsFiles > 0 {
		p.Ecosystems = append(p.Ecosystems, "node")
	}
	if p.CargoToml || rsFiles > 0 {
		p.Ecosystems = append(p.Ecosystems, "rust")
	}
	p.Empty = len(p.TopLevel) == 0

	for _, t := range []string{"go", "python3", "node", "npm", "cargo", "make"} {
		if _, err := exec.LookPath(t); err == nil {
			p.Tools = append(p.Tools, t)
		}
	}
	if p.hasTool("python3") && (pyFiles > 0 || p.Empty) {
		p.PytestAvailable = pytestAvailable()
		_, err := exec.LookPath("pytest")
		p.PytestBinary = err == nil
	}
	switch {
	case unittestFiles > 0 && funcFiles > 0:
		p.PythonTestStyle = "mixed"
	case unittestFiles > 0:
		p.PythonTestStyle = "unittest"
	case funcFiles > 0:
		p.PythonTestStyle = "pytest"
	}
	p.TestCommand = p.deriveTestCommand()
	if !p.Empty && n <= probeMaxFiles {
		if m, err := tools.RepoMap(root, nil, probeMapBytes); err == nil && !strings.HasPrefix(m, "(no source") {
			p.Map = m
		}
	}
	return p
}

// pyFuncRunner runs every module-level test_* function of every test_*.py /
// *_test.py file in the tree with the standard library only — the pytest-style
// suite runner for a machine WITHOUT pytest (plain-assert functions; fixtures
// are not supported). It exits non-zero on the first failing test and prints a
// summary line, so it is a faithful acceptance gate. Virtualenvs, vendored and
// build trees are skipped (a venv/ would otherwise run its libraries' tests).
const pyFuncRunner = `python3 -c "import glob,importlib.util,os,sys,traceback;sys.path.insert(0,os.getcwd());fs=sorted(set(glob.glob('**/test_*.py',recursive=True)+glob.glob('**/*_test.py',recursive=True)));fs=[f for f in fs if not (set(f.split(os.sep)[:-1])&{'node_modules','vendor','venv','env','site-packages','dist','build','target','__pycache__'} or any(d.startswith('.') for d in f.split(os.sep)[:-1]))];n=0
for f in fs:
 s=importlib.util.spec_from_file_location(os.path.splitext(os.path.basename(f))[0],f);m=importlib.util.module_from_spec(s);sys.path.insert(0,os.path.dirname(os.path.abspath(f)));s.loader.exec_module(m)
 for k in sorted(vars(m)):
  v=getattr(m,k)
  if k.startswith('test') and callable(v) and not isinstance(v,type):
   n+=1
   try:v()
   except Exception:traceback.print_exc();print('FAILED',f,k);sys.exit(1)
print(n,'tests passed');sys.exit(0 if n else 1)"`

func (p ProjectProfile) hasTool(t string) bool {
	for _, x := range p.Tools {
		if x == t {
			return true
		}
	}
	return false
}

func (p ProjectProfile) has(eco string) bool {
	for _, e := range p.Ecosystems {
		if e == eco {
			return true
		}
	}
	return false
}

// deriveTestCommand picks the canonical whole-suite command for the dominant
// ecosystem. Go wins when a module exists (the gate machinery is Go-specialized
// and `go test ./...` is always valid there); Python uses pytest only when it is
// importable, else unittest / the stdlib function runner.
func (p ProjectProfile) deriveTestCommand() string {
	switch {
	case p.GoModule && p.hasTool("go"):
		return "go build ./... && go test ./..."
	case p.NPMTest && p.hasTool("npm"):
		return "npm test"
	case p.CargoToml && p.hasTool("cargo"):
		return "cargo test"
	case len(p.PythonTests) > 0 && p.hasTool("python3"):
		if p.PytestAvailable {
			return "python3 -m pytest -q"
		}
		switch p.PythonTestStyle {
		case "unittest":
			return "python3 -m unittest discover -v"
		case "mixed":
			return "python3 -m unittest discover -v && " + pyFuncRunner
		default:
			return pyFuncRunner
		}
	case p.MakeTest && p.hasTool("make"):
		return "make test"
	}
	return ""
}

// PromptBlock renders the profile for the planner prompt. Every line is a fact
// the acceptance commands must respect; the closing rules restate the two the
// trace corpus shows cheap planners break most.
func (p ProjectProfile) PromptBlock() string {
	var b strings.Builder
	b.WriteString("PROJECT CONTEXT (deterministic survey of the working directory where every task and acceptance command runs):\n")
	if p.Empty {
		b.WriteString("- the directory is EMPTY: this is a new project; use the toolchain of the language the goal names.\n")
	} else {
		eco := strings.Join(p.Ecosystems, ", ")
		if eco == "" {
			eco = "none detected (no source files)"
		}
		b.WriteString("- ecosystems: " + eco + "\n")
		b.WriteString("- top-level entries: " + strings.Join(p.TopLevel, " ") + "\n")
	}
	if !p.GoModule {
		b.WriteString("- NO go.mod: this is not a Go module — never use go build/go test unless a task creates the Go module.\n")
	}
	if len(p.PythonTests) > 0 {
		style := p.PythonTestStyle
		if style == "pytest" {
			style = "plain test_ functions (pytest style)"
		}
		b.WriteString("- python test files: " + strings.Join(p.PythonTests, " ") + " — " + style + "\n")
	}
	if p.has("python") || p.Empty {
		if p.PytestAvailable {
			b.WriteString("- pytest is installed — invoke it as `python3 -m pytest` (a bare `pytest` may not be on PATH).\n")
		} else {
			b.WriteString("- pytest is NOT installed (and nothing gets installed): keep tests as plain `def test_*` functions with bare asserts (no fixtures, no `import pytest`). Write such a suite's acceptance as exactly `python3 -m pytest -q`: here it is executed by a built-in stdlib runner of every test_ function. Never write your own test runner one-liner.\n")
		}
	}
	if len(p.Tools) > 0 {
		b.WriteString("- toolchains on PATH: " + strings.Join(p.Tools, ", ") + "\n")
	}
	if p.TestCommand != "" {
		cmd := p.TestCommand
		if strings.Contains(cmd, pyFuncRunner) {
			// The planner writes the portable spelling; groundPlan maps it to
			// the runner (the 700-byte body is noise in a prompt).
			cmd = strings.Replace(cmd, pyFuncRunner, "python3 -m pytest -q", 1)
		}
		b.WriteString("- the project's whole-suite test command: " + cmd + "\n")
		b.WriteString("  Use exactly this (or a narrower command of the SAME toolchain) as a code task's acceptance.\n")
	} else {
		b.WriteString("- no test runner detected: make the acceptance run the deliverable itself (e.g. python3 the_script.py, or a python3 -c assertion importing it).\n")
	}
	if p.Map != "" {
		b.WriteString("- source map (file: top symbols):\n")
		for _, ln := range strings.Split(p.Map, "\n") {
			b.WriteString("    " + ln + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// findUp reports whether name exists in dir or any ancestor.
func findUp(dir, name string) bool {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	for {
		if exists(filepath.Join(abs, name)) {
			return true
		}
		parent := filepath.Dir(abs)
		if parent == abs {
			return false
		}
		abs = parent
	}
}

// pytestAvailable reports whether python3 can import pytest, cached per
// interpreter path for the life of the process.
func pytestAvailable() bool {
	py, err := exec.LookPath("python3")
	if err != nil {
		return false
	}
	if v, ok := pytestOnce.Load(py); ok {
		return v.(bool)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ok := exec.CommandContext(ctx, py, "-c", "import pytest").Run() == nil
	pytestOnce.Store(py, ok)
	return ok
}
