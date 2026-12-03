// Package ui renders an agent's work in the terminal as compact "cells" —
// one per action (a command run, a file edit, a batch of reads, a plan update)
// — instead of a raw stream: each cell shows a short preview and keeps its
// full content, which `/show N` (session) or `open-agent show <run> N`
// expands. On a TTY a single live status line (spinner, current action,
// elapsed time, interrupt hint) sits below the cells and is redrawn in place.
//
// No TUI framework: cells are appended to normal scrollback (copy, search and
// scroll keep working), and the status line is the only thing ever rewritten.
package ui

import (
	"regexp"
	"strings"

	"github.com/imhassla/open-agent/internal/termwidth"
)

// style applies ANSI attributes when color is on, and is a no-op otherwise
// (NO_COLOR, pipes, logs).
type style struct{ color bool }

func (s style) wrap(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

func (s style) bold(t string) string   { return s.wrap("1", t) }
func (s style) dim(t string) string    { return s.wrap("2", t) }
func (s style) red(t string) string    { return s.wrap("31", t) }
func (s style) green(t string) string  { return s.wrap("32", t) }
func (s style) accent(t string) string { return s.wrap("36", t) }
func (s style) strike(t string) string { return s.wrap("2;9", t) }

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-Z\\-_]`)

// clean makes tool-produced text safe and single-width-friendly for a cell:
// ANSI/OSC sequences and control characters are dropped (a tool's output must
// not be able to move the cursor or retitle the terminal), a tab becomes four
// spaces (one space flattened the indentation of Go/Makefile output).
func clean(s string) string {
	s = ansiRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\t", "    ")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			return -1
		}
		return r
	}, s)
}

// runeWidth is a rune's terminal column width (see internal/termwidth).
func runeWidth(r rune) int { return termwidth.Rune(r) }

// displayWidth is the column width of plain (ANSI-free) text.
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

// clip shortens plain text to at most n terminal columns, ending in "…" when cut.
func clip(s string, n int) string {
	if n < 1 {
		return ""
	}
	if displayWidth(s) <= n {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := runeWidth(r)
		if w+rw > n-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + "…"
}

// lines splits cleaned text into lines, dropping trailing blank lines.
func lines(s string) []string {
	s = strings.TrimRight(clean(s), "\n ")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
