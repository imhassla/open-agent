package lineedit

import (
	"fmt"
	"strings"

	"github.com/imhassla/open-agent/internal/termwidth"
)

func strWidth(s string) int { return termwidth.String(s) }

// glyph is how one buffer rune is drawn: its text and column width. Nothing
// the terminal could act on is ever written raw — a control character shows
// as ^X, a C1 control as �, a tab as four spaces (recalled history and pasted
// code carry them; a raw ESC from history used to retitle/clear the screen).
func glyph(r rune, afterZWJ bool) (string, int) {
	switch {
	case r == '\t':
		return "    ", 4
	case r < 0x20:
		return "^" + string(r+0x40), 2
	case r == 0x7f:
		return "^?", 2
	case r >= 0x80 && r < 0xa0:
		return "�", 1
	case afterZWJ:
		return string(r), 0 // joins the previous emoji
	}
	return string(r), termwidth.Rune(r)
}

// drawing is a laid-out input: rows of styled text (never wider than the
// terminal) and the cursor's row/col.
type drawing struct {
	rows       []string
	crow, ccol int
}

// layout places the prompt and buffer on rows of width cols, wrapping by
// itself (so no terminal autowrap state is relied upon).
func (e *Editor) layout(cols int) drawing {
	d := drawing{crow: -1}
	var row strings.Builder
	col := 0
	newRow := func() {
		d.rows = append(d.rows, row.String())
		row.Reset()
		col = 0
	}
	put := func(text string, w int) {
		if col+w > cols && col > 0 {
			newRow()
		}
		row.WriteString(text)
		col += w
	}
	// cursorAt records the cursor on the next cell of width w (it is drawn
	// where that cell lands, i.e. on the next row when the cell wraps).
	cursorAt := func(w int) {
		if col+w > cols && col > 0 {
			d.crow, d.ccol = len(d.rows)+1, 0
		} else {
			d.crow, d.ccol = len(d.rows), col
		}
	}
	indent := strWidth(e.Prompt)
	put(e.style(e.PromptStyle, e.Prompt), indent)
	zwj := false
	for i, r := range e.buf {
		if r == '\n' {
			if i == e.pos {
				d.crow, d.ccol = len(d.rows), min(col, cols-1)
			}
			newRow()
			put(strings.Repeat(" ", indent), indent) // continuation indent
			zwj = false
			continue
		}
		if t, ok := e.tokens[r]; ok {
			lw := strWidth(t.label)
			if lw <= cols {
				if i == e.pos {
					cursorAt(lw)
				}
				put(e.style(tokenStyle, t.label), lw) // wraps as a unit
			} else {
				for j, lr := range t.label { // wider than the terminal: rune by rune
					g, w := glyph(lr, false)
					if i == e.pos && j == 0 {
						cursorAt(w)
					}
					put(e.style(tokenStyle, g), w)
				}
			}
			zwj = false
			continue
		}
		g, w := glyph(r, zwj)
		zwj = r == 0x200D
		if i == e.pos {
			cursorAt(max(w, 1))
		}
		put(g, w)
	}
	if d.crow < 0 { // cursor at the end
		if col >= cols {
			d.crow, d.ccol = len(d.rows)+1, 0
		} else {
			d.crow, d.ccol = len(d.rows), col
		}
	}
	d.rows = append(d.rows, row.String())
	if d.crow >= len(d.rows) {
		d.rows = append(d.rows, "") // the cursor opens the next row
	}
	return d
}

const (
	tokenStyle = "36" // cyan, like a chip
	hintStyle  = "2"  // dim
)

func (e *Editor) style(code, s string) string {
	if !e.Color || code == "" || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (e *Editor) screenRows() int {
	if e.Height != nil {
		if h := e.Height(); h >= 4 {
			return h
		}
	}
	return 24
}

// redraw repaints the input in place. An input taller than the screen is
// shown through a window around the cursor with "↑/↓ N more lines" markers —
// the cursor-up that returns to the input's first row cannot leave the screen,
// so drawing more rows than fit would scroll copies into the scrollback.
func (e *Editor) redraw() { e.paint(true) }

func (e *Editor) paint(window bool) {
	cols := e.cols()
	d := e.layout(cols)
	rows, crow, ccol := d.rows, d.crow, d.ccol
	if window {
		if avail := e.screenRows() - 1; len(rows) > avail {
			k := max(avail-2, 1) // content rows between the two markers
			top := min(max(crow-k/2, 0), len(rows)-k)
			view := []string{}
			if top > 0 {
				view = append(view, e.style(hintStyle, fmt.Sprintf("  ↑ %d more lines", top)))
			}
			view = append(view, rows[top:top+k]...)
			if below := len(rows) - (top + k); below > 0 {
				view = append(view, e.style(hintStyle, fmt.Sprintf("  ↓ %d more lines", below)))
			}
			crow -= top
			if top > 0 {
				crow++
			}
			rows = view
		}
	}
	if e.hint != "" {
		h := e.hint
		if strWidth(h) > cols-1 {
			h = string([]rune(h)[:max(cols-2, 1)]) + "…"
		}
		if crow == len(rows)-1 && rows[crow] == "" && len(rows) > 1 {
			// The cursor opened an empty row past a full one: keep it on the
			// input (last column) instead of on top of the hint.
			rows = rows[:len(rows)-1]
			crow, ccol = crow-1, cols-1
		}
		rows = append(rows, e.style(hintStyle, h))
	}
	if e.Render != nil {
		e.cursorRow = crow
		e.Render(rows, crow, ccol)
		return
	}
	var b strings.Builder
	if e.cursorRow > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", e.cursorRow)
	}
	b.WriteString("\r\x1b[J")
	b.WriteString(strings.Join(rows, "\r\n"))
	b.WriteString("\r") // also leaves a pending wrap at the right margin
	if up := len(rows) - 1 - crow; up > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", up)
	}
	if ccol > 0 {
		fmt.Fprintf(&b, "\x1b[%dC", ccol)
	}
	e.cursorRow = crow
	e.write(b.String())
}

// finish leaves the whole input (hint removed) in the scrollback and moves
// below it.
func (e *Editor) finish() {
	e.hint = ""
	if e.Render != nil {
		return // the caller echoes the input; the next ReadLine redraws
	}
	e.pos = len(e.buf)
	e.paint(false)
	e.write("\r\n")
	e.cursorRow = 0
}
