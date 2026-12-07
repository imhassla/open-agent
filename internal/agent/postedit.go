package agent

import (
	"context"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/imhassla/open-agent/internal/tools"
)

// postEditVerify runs a fast, in-process sanity check after a SUCCESSFUL
// mutating tool call and returns a short note to append to the tool result the
// model sees (empty when there's nothing to surface). It is strictly
// best-effort: any internal failure yields "" so a successful edit is NEVER
// turned into an error — the note is a plain advisory, never the load-bearing
// "ERROR:" prefix (which routes into ToolErrors and is what the apply-guard
// counts).
//
// Two layers, in order:
//
//  1. Parse check (always): an edit that leaves a .go file UNPARSEABLE (a bad
//     edit_file splice, unbalanced braces in a write_file), or a .py/.js file
//     with a syntax error (python compile() / node --check). Parse-only, not
//     gofmt: a valid-but-unformatted file is intentionally silent, so the hook
//     never nudges toward a whole-file reformat that would churn an otherwise
//     surgical diff. When the parse check fails, its note is returned ALONE —
//     type-level diagnostics on an unparseable file would be redundant noise.
//
//  2. LSP advisory (parse-clean files only): error-severity diagnostics from a
//     language server that is ALREADY warm in this process, catching what a
//     parse can't (undefined identifiers, wrong argument counts). Warm-only
//     with a hard 2s cap, so the hot path never pays a cold start; the first
//     supported edit of a run triggers an async warm-up instead (see
//     lspAdvisory). Any LSP failure/timeout is silent, and the note stays
//     advisory — mid-multi-file-change diagnostics can be transient (refs to a
//     file the worker will create next). OPEN_AGENT_NO_LSP_HOOK=1 disables
//     this layer entirely.
//
// Tools that already validate their own output (go_replace_func, go_fmt) are
// skipped.
func (a *Agent) postEditVerify(name string, tool Tool, args map[string]any) string {
	if !a.RequireApply && !a.VerifyEdits {
		return "" // only code workers edit files; ask/synthesizer roles are untouched
	}
	if !tool.Applies || (tool.AppliesWhen != nil && !tool.AppliesWhen(args)) {
		return "" // not a mutating call
	}
	switch name {
	case "go_replace_func", "go_fmt", "apply_patch":
		return "" // already parse-validated by the tool itself (apply_patch folds its own [verify:] notes)
	}
	path := argPath(args, "path", "file", "filename", "filepath")
	switch {
	case strings.HasSuffix(path, ".go"):
		if err := tools.CheckGoSyntax(path); err != nil {
			// CheckGoSyntax errors on a readable-but-unparseable file; a read error
			// (file removed/unreadable) is indistinguishable here and equally
			// best-effort — either way the worker is told the file isn't valid Go.
			// Worded without "this edit" attribution: under concurrent same-step
			// writes the on-disk state may not be solely this call's doing.
			return "\n[verify: " + path + " is not valid Go after this step — " +
				truncate(strings.ReplaceAll(err.Error(), "\n", " "), 200) +
				" — fix it before moving on]"
		}
	case hasAnySuffix(path, ".py", ".js", ".mjs", ".cjs"):
		// Subprocess parse check (python compile() / node --check) — same
		// best-effort contract: a missing interpreter or infra failure is
		// silent; only a real syntax diagnosis surfaces.
		if err := tools.CheckPyJSSyntax(path); err != nil {
			return "\n[verify: " + path + " has a syntax error after this step — " +
				truncate(strings.ReplaceAll(err.Error(), "\n", " "), 200) +
				" — fix it before moving on]"
		}
	default:
		return ""
	}
	if !a.RequireApply {
		// Interactive sessions get the parse check only: the LSP advisory
		// boots a language server that would live for the whole session and
		// can block an edit for up to 2s once warm.
		return ""
	}
	return a.lspAdvisory(path)
}

// Seams for lspAdvisory so unit tests never spawn or query a real language
// server; production code leaves them at the tools defaults.
var (
	lspWarmup   = tools.StartLSPWarmup
	lspWarmDiag = tools.LSPWarmDiagnostics
)

// lspAdvisory returns an advisory note with ERROR-severity diagnostics for a
// parse-clean edited file, but ONLY when a language server for that language is
// already warm in-process — a cold start would blow the hook's latency budget,
// so the cold path skips silently after firing an async warm-up (making the
// server warm for LATER edits in the run). Hard 2s cap on the warm query; at
// most 3 diagnostics surface; every failure mode is silent (best-effort).
func (a *Agent) lspAdvisory(path string) string {
	if os.Getenv("OPEN_AGENT_NO_LSP_HOOK") == "1" {
		return "" // kill-switch: no warm-up, no query
	}
	// Async + idempotent: boots the server once per language per process, in a
	// background goroutine; no-op when already warm/booting/failed/uninstalled.
	lspWarmup(path)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	sum, ok := lspWarmDiag(ctx, path, 3)
	if !ok || sum == "" {
		return "" // not warm yet, infra failure, or clean — all silent
	}
	return "\n[verify: lsp reports errors in " + path + " — " +
		truncate(sum, 300) +
		" — advisory: may be transient while a multi-file change is in flight]"
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suf := range suffixes {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

// scriptPathRe finds source-file paths named in a shell command — the files a
// `sed -i` or a `python - <<EOF … open(p, "w")` script may rewrite.
var scriptPathRe = regexp.MustCompile(`[\w./-]+\.(?:go|py|js|mjs|cjs)\b`)

// scriptTargets snapshots the mtimes of the existing source files a bash
// command names, so scriptEditVerify can tell which ones it changed. Models
// edit by script as well as by edit_file (traces: a third of deepseek's edits),
// and those edits skipped every check. nil when there is nothing to watch.
func (a *Agent) scriptTargets(name string, args map[string]any) map[string]time.Time {
	if name != "bash" || (!a.RequireApply && !a.VerifyEdits) {
		return nil
	}
	var m map[string]time.Time
	for _, p := range scriptPathRe.FindAllString(argStr(args, "command"), 20) {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			if m == nil {
				m = map[string]time.Time{}
			}
			m[p] = st.ModTime()
		}
	}
	return m
}

// scriptEditVerify parse-checks the files from scriptTargets that the command
// actually modified — the same check edit_file gets, so a script that breaks
// a file is caught on this step. Paths relative to a directory the command
// cd'd into are not resolved: best-effort, silent when unsure.
func scriptEditVerify(targets map[string]time.Time) string {
	paths := make([]string, 0, len(targets))
	for p := range targets {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	var notes strings.Builder
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil || !st.ModTime().After(targets[p]) {
			continue
		}
		var cerr error
		if strings.HasSuffix(p, ".go") {
			cerr = tools.CheckGoSyntax(p)
		} else {
			cerr = tools.CheckPyJSSyntax(p)
		}
		if cerr != nil {
			notes.WriteString("\n[verify: this command changed " + p + " and it now has a syntax error — " +
				truncate(strings.ReplaceAll(cerr.Error(), "\n", " "), 200) + " — fix it before moving on]")
		}
	}
	return notes.String()
}
