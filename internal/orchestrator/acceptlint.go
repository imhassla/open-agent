package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// acceptanceSpacingRe matches a command word from a small allow-list that is
// glued to a following relative path ("./..."), e.g. "go build./..." or
// "test -d./bench". The word must start the string or follow whitespace, '&',
// '|', ';' or '(' so that paths like "a/./b" and URLs are left alone.
var acceptanceSpacingRe = regexp.MustCompile(`(^|[\s&|;(])(build|test|vet|run|install|fmt|-d|-f|-e|-s|-x|-r|ls|cat|cd|rm|mkdir|grep|find|diff|wc|node|python3|npm|cargo|pytest)\./`)

// acceptanceSpacingRepl inserts exactly one space between the command word and
// the relative path it was glued to.
const acceptanceSpacingRepl = "${1}${2} ./"

// acceptanceInvertedRe matches a negated command followed by a status test that
// asserts a non-zero exit code, e.g. "! cmd; test $? -eq 2" or
// "! cmd; [ $? -eq 2 ]".
var acceptanceInvertedRe = regexp.MustCompile(`(^|[;&|]\s*|\n\s*)!\s*[^;\n]+;\s*(test\s+\$\?\s+-eq\s+[1-9]|\[\s+\$\?\s+-eq\s+[1-9])`)

// stripShellComments removes a trailing '#' comment from each line. A '#' starts
// a comment only when it begins a word (at line start or after whitespace) and
// is not inside single or double quotes. Backslash escapes are honored outside
// single quotes, so "\\#" stays literal.
func stripShellComments(s string) string {
	lines := strings.Split(s, "\n")
	for li, line := range lines {
		var b strings.Builder
		single, double, esc := false, false, false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if esc {
				esc = false
				b.WriteByte(c)
				continue
			}
			if c == '\\' && !single {
				esc = true
				b.WriteByte(c)
				continue
			}
			if single {
				if c == '\'' {
					single = false
				}
				b.WriteByte(c)
				continue
			}
			if double {
				if c == '"' {
					double = false
				}
				b.WriteByte(c)
				continue
			}
			switch c {
			case '\'':
				single = true
			case '"':
				double = true
			case '#':
				if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
					lines[li] = b.String()
					goto nextLine
				}
			}
			b.WriteByte(c)
		}
		lines[li] = b.String()
	nextLine:
	}
	return strings.Join(lines, "\n")
}

// splitShellTop splits s on the bytes for which isSep returns true, skipping
// separators that occur inside single or double quotes. Escapes outside single
// quotes are honored.
func splitShellTop(s string, isSep func(i int, c byte) bool) []string {
	var parts []string
	start := 0
	single, double, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' && !single {
			esc = true
			continue
		}
		if single {
			if c == '\'' {
				single = false
			}
			continue
		}
		if double {
			if c == '"' {
				double = false
			}
			continue
		}
		switch c {
		case '\'':
			single = true
		case '"':
			double = true
		default:
			if isSep(i, c) {
				parts = append(parts, s[start:i])
				start = i + 1
			}
		}
	}
	return append(parts, s[start:])
}

// lastUnquotedDoublePipe returns the index of the last unquoted "||" in s, or
// -1 when there is none.
func lastUnquotedDoublePipe(s string) int {
	idx := -1
	single, double, esc := false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if esc {
			esc = false
			continue
		}
		if c == '\\' && !single {
			esc = true
			continue
		}
		if single {
			if c == '\'' {
				single = false
			}
			continue
		}
		if double {
			if c == '"' {
				double = false
			}
			continue
		}
		switch c {
		case '\'':
			single = true
		case '"':
			double = true
		case '|':
			if i+1 < len(s) && s[i+1] == '|' {
				idx = i
			}
		}
	}
	return idx
}

// trimStatement removes surrounding whitespace and stray separator bytes so
// that parts produced by splitting on "&&" or ";" compare cleanly.
func trimStatement(s string) string {
	return strings.Trim(s, " \t\r\n;&")
}

// vacuousFragments are the statement/pipeline tails that make an acceptance
// command pass unconditionally.
var vacuousFragments = map[string]bool{
	"true":          true,
	":":             true,
	"exit 0":        true,
	"/bin/true":     true,
	"/usr/bin/true": true,
	"builtin true":  true,
	"command true":  true,
}

// vacuousTail reports whether the last meaningful line of acc is a vacuous
// (always-passing) shell tail.
func vacuousTail(acc string) bool {
	stripped := stripShellComments(acc)
	lines := strings.Split(stripped, "\n")
	line := ""
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) != "" {
			line = lines[i]
			break
		}
	}
	tail := strings.TrimSpace(line)
	for {
		trimmed := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(tail), ";"))
		if trimmed == tail {
			break
		}
		tail = trimmed
	}
	if tail == "" {
		return false
	}

	// Rule 1: an OR-list fallback whose whole remainder is a vacuous command.
	if i := lastUnquotedDoublePipe(tail); i >= 0 {
		rest := strings.Join(strings.Fields(tail[i+2:]), " ")
		if vacuousFragments[rest] {
			return true
		}
	}

	// Rule 2: the last statement is a vacuous command ("cmd; true", "cmd & true").
	// Only a lone '&' (background) separates statements: "&&" keeps the left
	// side's status ("go test ./... && true" fails when the tests fail), and
	// '&' inside a redirection ("2>&1", "&>out") is not a separator.
	stmts := splitShellTop(tail, func(i int, c byte) bool {
		if c == ';' || c == '\n' {
			return true
		}
		if c != '&' {
			return false
		}
		prev, next := byte(0), byte(0)
		if i > 0 {
			prev = tail[i-1]
		}
		if i+1 < len(tail) {
			next = tail[i+1]
		}
		return prev != '&' && next != '&' && prev != '>' && prev != '<' && next != '>'
	})
	lastStmt := ""
	for i := len(stmts) - 1; i >= 0; i-- {
		if s := trimStatement(stmts[i]); s != "" {
			lastStmt = s
			break
		}
	}
	if vacuousFragments[strings.Join(strings.Fields(lastStmt), " ")] {
		return true
	}

	// Rule 2b: the last statement is an AND-list made only of commands that
	// cannot fail ("…; test -d . && ls >/dev/null" was a live planner acceptance:
	// whatever precedes the ';' is discarded, and the rest always exits 0).
	if allTriviallyTrue(lastStmt) {
		return true
	}

	// Rule 3: the last pipeline stage of the last statement is vacuous and there
	// is more than one stage ("cmd | true").
	stages := splitShellTop(lastStmt, func(i int, c byte) bool {
		if c != '|' {
			return false
		}
		if i+1 < len(lastStmt) && lastStmt[i+1] == '|' {
			return false
		}
		if i > 0 && lastStmt[i-1] == '|' {
			return false
		}
		return true
	})
	if len(stages) > 1 {
		last := strings.Join(strings.Fields(trimStatement(stages[len(stages)-1])), " ")
		if last == "true" || last == ":" || last == "/bin/true" {
			return true
		}
		// Rule 4: a pipeline fed by a constant ("printf '%s\n' noted | grep -qx
		// noted" was a live acceptance): its result never depends on the work.
		if constantProducer(stages[0]) {
			return true
		}
	}
	return false
}

// constantProducer reports whether a pipeline stage prints a literal: echo or
// printf with no expansion ($, backtick) and no redirection reading a file.
func constantProducer(stage string) bool {
	f := strings.Fields(trimStatement(stage))
	if len(f) == 0 || (f[0] != "echo" && f[0] != "printf") {
		return false
	}
	return !strings.ContainsAny(stage, "$`<")
}

// allTriviallyTrue reports whether every "&&"-joined part of stmt is a command
// that always succeeds: echo/printf/pwd/true/:, a bare "ls" of the current
// directory, or "test -d ." / "[ -d . ]". Redirections are ignored.
func allTriviallyTrue(stmt string) bool {
	if strings.Contains(stmt, "|") {
		return false // pipelines and OR-lists are handled by rules 1 and 3
	}
	parts := strings.Split(stmt, "&&")
	for _, part := range parts {
		var words []string
		for _, w := range strings.Fields(trimStatement(part)) {
			if strings.HasPrefix(w, ">") || strings.HasPrefix(w, "2>") || strings.HasPrefix(w, "1>") || strings.HasPrefix(w, "&>") {
				continue
			}
			words = append(words, w)
		}
		if len(words) == 0 {
			return false
		}
		switch words[0] {
		case "echo", "printf", "pwd", "true", ":":
			continue
		case "ls":
			for _, a := range words[1:] {
				if a != "." && !strings.HasPrefix(a, "-") {
					return false
				}
			}
			continue
		case "test":
			if strings.Join(words, " ") == "test -d ." {
				continue
			}
		case "[":
			if strings.Join(words, " ") == "[ -d . ]" {
				continue
			}
		}
		return false
	}
	return true
}

// repairAcceptanceSpacing fixes the common planner typo where a shell command
// word is glued to a following relative path ("go build./... && go test./bench").
// It only touches the allow-listed command words, and it repeats until the
// string is stable (bounded to 5 iterations) so that overlapping matches such as
// "test -d./a && test -f./b" are all repaired.
func repairAcceptanceSpacing(acc string) string {
	for i := 0; i < 5; i++ {
		fixed := acceptanceSpacingRe.ReplaceAllString(acc, acceptanceSpacingRepl)
		if fixed == acc {
			return acc
		}
		acc = fixed
	}
	return acc
}

// lintAcceptance rejects acceptance commands that cannot prove a task was done.
// It returns nil for empty input and for commands that look sound. Checks run in
// a fixed order: vacuous (always-passing) commands, inverted status checks, then
// shell syntax validation via "bash -n" (skipped when bash is unavailable).
func lintAcceptance(acc string) error {
	if strings.TrimSpace(acc) == "" {
		return nil
	}

	// (a) Vacuous: the command always passes.
	normalised := strings.Join(strings.Fields(acc), " ")
	if vacuousTail(acc) ||
		strings.Contains(normalised, "&& false || true") ||
		strings.Contains(normalised, "&& false ||true") {
		return errors.New("acceptance always passes (trailing '|| true'); it must fail when the task is not done")
	}

	// (b) Inverted: a negated command whose non-zero status is asserted.
	if acceptanceInvertedRe.MatchString(acc) {
		return errors.New("acceptance inverts a command's status (! cmd; test $? ...); use a plain command that exits 0 on success")
	}

	// (c) Syntactically invalid shell.
	if err := checkAcceptanceShell(acc); err != nil {
		return err
	}
	return nil
}

// checkAcceptanceShell runs "bash -n" with the acceptance on stdin. A missing
// bash binary means the check is skipped (nil). A non-zero exit yields a
// descriptive error carrying the first line of stderr.
func checkAcceptanceShell(acc string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "bash", "-n")
	cmd.Stdin = strings.NewReader(acc)
	var stderr strings.Builder
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err == nil {
		return nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil
	}
	if ctx.Err() == context.DeadlineExceeded {
		return nil // inconclusive: never reject on a slow checker
	}
	msg := strings.TrimSpace(stderr.String())
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	if msg == "" {
		msg = err.Error()
	}
	return fmt.Errorf("acceptance is not valid shell: %s", msg)
}
