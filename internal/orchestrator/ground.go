package orchestrator

import (
	"os/exec"
	"regexp"
	"strings"
)

// groundPlan validates every code task's acceptance against the project
// profile and repairs what the planner got wrong, deterministically:
//
//   - PROSE ("N/A - textual output only", "Manual verification: …") is not a
//     command: it is dropped. When the task also shows no sign of writing files,
//     it was never a code task — it becomes an "ask" task (otherwise the no-op
//     gate fails it for not writing anything, and the apply-nudge pushes the
//     worker into writing junk like scratch-note-*.md to get past it).
//   - WRONG ECOSYSTEM (go test in a tree with no go.mod and no Go in the task,
//     pytest where pytest is not installed, npm/cargo without their manifests) is
//     replaced by the project's own test command when one fits, else dropped.
//     A broken acceptance is NOT harmless even though the verifier later falls
//     back to the critic: the worker sees "make `pytest …` pass" in its prompt and
//     games it (adds requirements.txt / a temporary pyproject.toml, rewrites the
//     tests to unittest) — observed live.
//
// It returns one human-readable note per change (for the trace).
func groundPlan(p *Plan, prof ProjectProfile) []string {
	if p == nil {
		return nil
	}
	var notes []string
	for i := range p.Tasks {
		t := &p.Tasks[i]
		if t.Role != RoleCode {
			continue
		}
		acc := strings.TrimSpace(t.Acceptance)
		if acc == "" {
			continue
		}
		taskText := t.Goal + " " + t.OutputFormat
		if acceptanceIsProse(acc) {
			t.Acceptance = ""
			note := "task " + t.ID + ": acceptance is prose, not a command — dropped"
			if !taskWritesFiles(taskText) {
				t.Role = RoleAsk
				note += "; no file deliverable → role ask"
			}
			notes = append(notes, note)
			continue
		}
		if fixed := modulePytest(acc, prof); fixed != acc {
			t.Acceptance, acc = fixed, fixed
			notes = append(notes, "task "+t.ID+": bare pytest is not on PATH — invoked as python3 -m pytest")
		}
		if reason := ecosystemMismatch(acc, taskText+" "+p.Goal, prof); reason != "" {
			repl := replacementAcceptance(acc, taskText, prof)
			t.Acceptance = repl
			if repl == "" {
				notes = append(notes, "task "+t.ID+": "+reason+" — acceptance dropped (critic gate)")
			} else {
				notes = append(notes, "task "+t.ID+": "+reason+" — replaced with the project's test command")
			}
		}
	}
	return notes
}

// shellWords are builtins/keywords that may legitimately start an acceptance.
var shellWords = map[string]bool{
	"test": true, "[": true, "[[": true, "!": true, "(": true, "{": true, "if": true, "for": true,
	"while": true, "export": true, "cd": true, "set": true, "true": true, "false": true, ":": true,
	"echo": true, "printf": true, "command": true, "env": true, "exec": true, "eval": true, "case": true,
	"source": true, ".": true, "builtin": true, "timeout": true, "until": true, "time": true,
}

var reEnvAssign = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// acceptanceIsProse reports whether acc is natural language rather than a shell
// command: its first word is neither a shell builtin/keyword, a path, nor a
// program on PATH ("N/A", "Manual", "The", "Verify:" …).
func acceptanceIsProse(acc string) bool {
	fields := strings.Fields(acc)
	for len(fields) > 0 && reEnvAssign.MatchString(fields[0]) {
		fields = fields[1:] // leading VAR=value assignments
	}
	if len(fields) == 0 {
		return false
	}
	w := strings.TrimLeft(fields[0], "({!")
	if w == "" {
		return false
	}
	if shellWords[w] || strings.HasPrefix(w, "./") || strings.HasPrefix(w, "/") || strings.HasPrefix(w, "~") || strings.HasPrefix(w, "$") {
		return false
	}
	if strings.HasSuffix(w, ":") || strings.HasSuffix(w, ".") || strings.HasSuffix(w, ",") {
		return true // "Manual verification:", "Done." — sentence punctuation
	}
	if _, err := exec.LookPath(w); err == nil {
		return false
	}
	// Not on PATH. A project-local tool a task may create is invoked by path
	// (handled above), so an unknown bare word is prose — unless it reads like a
	// CLI invocation of a tool that is merely absent here (a lower-case command
	// name followed by flags/paths/operators, or a very short command): the
	// ecosystem check and the runtime Broken fallback handle those.
	if reCmdName.MatchString(w) {
		if len(fields) <= 2 {
			return false
		}
		for _, f := range fields[1:] {
			if strings.HasPrefix(f, "-") || strings.Contains(f, "/") || f == "&&" || f == "||" || f == "|" || f == ";" {
				return false
			}
		}
	}
	return true
}

var reCmdName = regexp.MustCompile(`^[a-z][a-z0-9_.+-]*$`)

var (
	reGoCmd     = regexp.MustCompile(`(^|[\s;&|(])go\s+(build|test|vet|run)\b`)
	rePytestCmd = regexp.MustCompile(`(^|[\s;&|(])(pytest\b|python3?\s+-m\s+pytest\b)`)
	reNpmCmd    = regexp.MustCompile(`(^|[\s;&|(])(npm|yarn|pnpm|npx)\s`)
	reCargoCmd  = regexp.MustCompile(`(^|[\s;&|(])cargo\s+(build|test|run|check)\b`)
	reMentionGo = regexp.MustCompile(`(?i)(\.go\b|\bgo\.mod\b|\bgo module\b|\bgolang\b|\bin go\b|\bgo package\b)`)
	reMentionJS = regexp.MustCompile(`(?i)(package\.json|\bnode(\.js)?\b|\bnpm\b|\.m?js\b|\.tsx?\b|javascript|typescript)`)
	reMentionRS = regexp.MustCompile(`(?i)(cargo|\brust\b|\.rs\b)`)
)

// ecosystemMismatch returns why acc cannot run in this project ("" when it can).
// text is the task (and plan) text: a task that CREATES the ecosystem (a new Go
// module, a package.json) legitimately uses its toolchain.
func ecosystemMismatch(acc, text string, prof ProjectProfile) string {
	switch {
	case reGoCmd.MatchString(acc) && !prof.GoModule && !reMentionGo.MatchString(text):
		return "go toolchain acceptance in a project with no go.mod"
	case rePytestCmd.MatchString(acc) && !prof.PytestAvailable:
		return "pytest acceptance but pytest is not installed"
	case reNpmCmd.MatchString(acc) && !prof.PackageJSON && !reMentionJS.MatchString(text):
		return "npm acceptance in a project with no package.json"
	case reCargoCmd.MatchString(acc) && !prof.CargoToml && !reMentionRS.MatchString(text):
		return "cargo acceptance in a project with no Cargo.toml"
	}
	return ""
}

var reBarePytest = regexp.MustCompile(`(^|[\s;&|(])pytest\b`)

// modulePytest rewrites a bare `pytest` command to `python3 -m pytest` when
// pytest is importable but has no executable on PATH (a user-site install: the
// module exists, the console script is not on PATH, and `pytest …` exits 127).
func modulePytest(acc string, prof ProjectProfile) string {
	if !prof.PytestAvailable || prof.PytestBinary {
		return acc
	}
	var b strings.Builder
	last := 0
	for _, m := range reBarePytest.FindAllStringSubmatchIndex(acc, -1) {
		start := m[3] // end of the separator group = start of "pytest"
		if strings.HasSuffix(strings.TrimRight(acc[:start], " \t"), "-m") {
			continue // already "python3 -m pytest"
		}
		b.WriteString(acc[last:start])
		b.WriteString("python3 -m pytest")
		last = start + len("pytest")
	}
	b.WriteString(acc[last:])
	return b.String()
}

var rePyTestMention = regexp.MustCompile(`(?i)(test_\w*\.py|\w+_test\.py|pytest|unit ?tests?\b|\btests?\b)`)

// replacementAcceptance picks the project's own test command for a mismatched
// acceptance, or "" (critic gate) when nothing fits. The project command only
// replaces a command of a DIFFERENT toolchain when it actually runs something
// here; a pytest command without pytest becomes the stdlib function runner when
// the task is about Python tests.
func replacementAcceptance(acc, taskText string, prof ProjectProfile) string {
	if rePytestCmd.MatchString(acc) && prof.has("python") || rePytestCmd.MatchString(acc) && prof.Empty {
		if prof.TestCommand != "" && !rePytestCmd.MatchString(prof.TestCommand) && !reGoCmd.MatchString(prof.TestCommand) {
			return prof.TestCommand
		}
		if rePyTestMention.MatchString(taskText) && prof.hasTool("python3") {
			return pyFuncRunner
		}
		return ""
	}
	if prof.TestCommand != "" && ecosystemMismatch(prof.TestCommand, "", prof) == "" {
		return prof.TestCommand
	}
	return ""
}

var (
	reFileExt     = regexp.MustCompile(`(?i)\b[\w./-]+\.(go|py|js|ts|tsx|jsx|rs|java|rb|c|h|cpp|cs|sh|json|ya?ml|toml|md|txt|csv|html|css|sql|pdf|docx|xlsx|pptx|png|svg)\b`)
	reWriteVerbFs = regexp.MustCompile(`(?i)\b(write|create|edit|modify|add|implement|fix|refactor|rename|delete|remove|update|change|patch|generate|save|build)\b`)
)

// taskWritesFiles reports whether a task's text shows it produces or edits
// files (a file name, or a mutation verb). Conservative toward "yes": only a
// task with neither stays eligible for the code→ask demotion.
func taskWritesFiles(text string) bool {
	return reFileExt.MatchString(text) || reWriteVerbFs.MatchString(text) || impliesFileOutput(text)
}

// collapseAskChain folds a plan made ONLY of tool-less "ask" tasks arranged as
// a single linear chain into one ask task carrying the original goal. Ask
// workers have no tools, so a chain of them is one model answering in several
// paid hops — "Reply exactly: noted" became identify-the-reply → return-it ($0.02
// and two critic calls). Plans with parallel branches are kept (they may be
// genuinely independent sub-questions).
func collapseAskChain(p *Plan, goal string) bool {
	if p == nil || len(p.Tasks) < 2 {
		return false
	}
	roots := 0
	for _, t := range p.Tasks {
		if t.Role != RoleAsk || len(t.Deps) > 1 {
			return false
		}
		if len(t.Deps) == 0 {
			roots++
		}
	}
	if roots != 1 {
		return false
	}
	// Linear: every task has at most one dependent.
	dependents := map[string]int{}
	for _, t := range p.Tasks {
		for _, d := range t.Deps {
			dependents[d]++
			if dependents[d] > 1 {
				return false
			}
		}
	}
	last := p.Tasks[len(p.Tasks)-1]
	for _, t := range p.Tasks {
		if t.ID == p.Terminal() {
			last = t
		}
	}
	g := strings.TrimSpace(goal)
	if g == "" {
		g = p.Goal
	}
	p.Tasks = []Task{{ID: "t1", Goal: g, Role: RoleAsk, OutputFormat: last.OutputFormat, Boundaries: last.Boundaries}}
	return true
}
