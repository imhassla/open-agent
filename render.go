package main

import (
	"strconv"

	"fmt"
	"github.com/imhassla/open-agent/internal/ui"
	"golang.org/x/sys/unix"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/skills"
)

// colorizeDiff ANSI-colors a unified diff (green +, red -, cyan header) when color is
// on; otherwise returns it unchanged. Trailing-newline-stable.
func colorizeDiff(diff string, color bool) string {
	if !color {
		return diff
	}
	lines := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	for i, ln := range lines {
		switch {
		case strings.HasPrefix(ln, "+++") || strings.HasPrefix(ln, "---"):
			lines[i] = "\x1b[36m" + ln + "\x1b[0m"
		case strings.HasPrefix(ln, "+"):
			lines[i] = "\x1b[32m" + ln + "\x1b[0m"
		case strings.HasPrefix(ln, "-"):
			lines[i] = "\x1b[31m" + ln + "\x1b[0m"
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

// sessionRenderer turns the orchestrator/agent event stream into dim, line-oriented
// progress in the interactive session (#18). It is append-only (no ANSI cursor math):
// foreground ask/code turns are single-threaded (stream text, THEN tool lines), and
// orchestrate workers are non-streaming, so only serialized line-events flow here.
// Implements event.Emitter.
type sessionRenderer struct {
	mu    sync.Mutex
	w     io.Writer
	color bool
}

func newSessionRenderer(w io.Writer) *sessionRenderer {
	return &sessionRenderer{w: w, color: colorEnabled()}
}

func (r *sessionRenderer) Emit(ev event.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch ev.Kind {
	case "tool":
		tag := ""
		if ev.TaskID != "" { // a DAG sub-agent's tool call — attribute it
			tag = "[" + ev.TaskID + "] "
		}
		r.dim("  " + tag + "⚙ " + ev.Text)
	case "skill_load", "skill_read":
		tag := ""
		if ev.TaskID != "" {
			tag = "[" + skills.TerminalText(ev.TaskID) + "] "
		}
		r.dim("  " + tag + "✓ " + skills.TerminalText(ev.Text))
	case "task":
		switch ev.Text {
		case "start":
			r.dim(fmt.Sprintf("  ▶ %s (%s)", ev.TaskID, ev.Model))
		case "done":
			r.dim(fmt.Sprintf("  ✓ %s (%d tok · ~$%.4f)", ev.TaskID, ev.Tokens, ev.Cost))
		default: // verify-failed / replan / gate sub-statuses
			r.dim("    · " + ev.TaskID + ": " + ev.Text)
		}
		// "step" events are suppressed live (too noisy); they remain in events.jsonl.
	}
}

func (r *sessionRenderer) dim(s string) {
	if r.color {
		fmt.Fprintf(r.w, "\x1b[2m%s\x1b[0m\n", s)
	} else {
		fmt.Fprintln(r.w, s)
	}
}

// colorEnabled is true when stdout is a terminal and NO_COLOR is unset (stdlib only).
func colorEnabled() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	fi, err := termOut().Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// liveTerm is the real terminal while a live session has pointed os.Stdout
// and os.Stderr at its pane (package screen); nil otherwise.
var liveTerm *os.File

// termOut is the terminal the program prints to.
func termOut() *os.File {
	if liveTerm != nil {
		return liveTerm
	}
	return os.Stdout
}

// termFiles are the files to ask for the terminal's size.
func termFiles() []*os.File {
	if liveTerm != nil {
		return []*os.File{liveTerm}
	}
	return []*os.File{os.Stderr, os.Stdout}
}

// stdinIsTTY reports whether stdin is an interactive terminal. A non-TTY session
// (piped / CI) must not enable the manual approval gate — its prompts would EOF and
// silently reject every plan/edit.
func stdinIsTTY() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// statusLine is the dim one-line prompt header: family · router · mode · intent-pin ·
// session totals. Append-only (survives scrollback; no conflict with line input).
func statusLine(deps *orchestrator.Deps, pin orchestrator.Role, manual bool, model string, tokens int, cost float64) string {
	router := "off"
	if deps.Routing {
		router = "on"
	}
	mode := "auto"
	if manual {
		mode = "manual"
	}
	intent := "auto"
	if pin != "" {
		intent = string(pin)
	}
	modelSeg := ""
	if model != "" { // an active --model / /model override
		modelSeg = " · model " + model
	}
	return fmt.Sprintf("[%s · router %s · %s · %s%s · %dtok · $%.4f]", deps.Family, router, mode, intent, modelSeg, tokens, cost)
}

// skillProgress preserves one-shot stdout while sharing the interactive renderer.
func skillProgress(w io.Writer) func(event.Event) {
	r := newSessionRenderer(w)
	return func(ev event.Event) {
		if ev.Kind == "skill_load" || ev.Kind == "skill_read" {
			r.Emit(ev)
		}
	}
}

// newPresenter builds the terminal UI for a human-facing run: animated status
// line and decorated text only when both streams are a terminal (stdout piped
// to a file must stay the bare answer), color under the usual NO_COLOR rule.
func newPresenter(opts options, hint string) *ui.Presenter {
	tty := isTerminal(os.Stdout) && isTerminal(os.Stderr)
	return ui.New(ui.Options{Out: os.Stdout, Err: os.Stderr, TTY: tty,
		Color: tty && os.Getenv("NO_COLOR") == "", Verbose: opts.verbose,
		Width: termWidth, Hint: hint})
}

func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// termWidth is the terminal's column count (stderr, then stdout), else
// $COLUMNS, else 0 (the presenter's default).
// termHeight is the terminal's row count (0 when unknown).
func termHeight() int {
	for _, f := range termFiles() {
		if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Row > 0 {
			return int(ws.Row)
		}
	}
	n, _ := strconv.Atoi(os.Getenv("LINES"))
	return n
}

func termWidth() int {
	for _, f := range termFiles() {
		if ws, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ); err == nil && ws.Col > 0 {
			return int(ws.Col)
		}
	}
	n, _ := strconv.Atoi(os.Getenv("COLUMNS"))
	return n
}
