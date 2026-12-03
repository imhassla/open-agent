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
var acceptanceSpacingRe = regexp.MustCompile(`(^|[\s&|;(])(build|test|vet|run|install|fmt|-d|-f|-e|-s|-x|-r|ls|cat|cd|rm|mkdir)\./`)

// acceptanceSpacingRepl inserts exactly one space between the command word and
// the relative path it was glued to.
const acceptanceSpacingRepl = "${1}${2} ./"

// acceptanceInvertedRe matches a negated command followed by a status test that
// asserts a non-zero exit code, e.g. "! cmd; test $? -eq 2" or
// "! cmd; [ $? -eq 2 ]".
var acceptanceInvertedRe = regexp.MustCompile(`(^|[;&|]\s*|\n\s*)!\s*[^;\n]+;\s*(test\s+\$\?\s+-eq\s+[1-9]|\[\s+\$\?\s+-eq\s+[1-9])`)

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
	trimmed := strings.TrimSpace(acc)
	for strings.HasSuffix(trimmed, ";") {
		trimmed = strings.TrimSpace(strings.TrimSuffix(trimmed, ";"))
	}
	if strings.HasSuffix(trimmed, "|| true") ||
		strings.HasSuffix(trimmed, "|| :") ||
		strings.HasSuffix(trimmed, "|| exit 0") ||
		strings.Contains(acc, "&& false || true") ||
		strings.Contains(acc, "&& false ||true") {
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
