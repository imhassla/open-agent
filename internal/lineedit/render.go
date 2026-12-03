package lineedit

import (
	"fmt"
	"strings"
	"unicode"
)

// runeWidth is a rune's terminal column width: 0 for combining marks and
// format characters, 2 for East Asian wide/fullwidth and emoji, else 1.
func runeWidth(r rune) int {
	switch {
	case r < 0x20 || r == 0x7f:
		return 0
	case unicode.In(r, unicode.Mn, unicode.Me, unicode.Cf):
		return 0
	case r >= 0x1100 && r <= 0x115F, r >= 0x2E80 && r <= 0xA4CF && r != 0x303F,
		r >= 0xAC00 && r <= 0xD7A3, r >= 0xF900 && r <= 0xFAFF, r >= 0xFE30 && r <= 0xFE4F,
		r >= 0xFF00 && r <= 0xFF60, r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x1F300 && r <= 0x1F64F, r >= 0x1F900 && r <= 0x1F9FF,
		r >= 0x20000 && r <= 0x3FFFD:
		return 2
	}
	return 1
}

func strWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

// cell is one drawn unit: a rune of the buffer, or one rune of a token's
// label (all of a label's cells share the token's buffer index).
type cell struct {
	text  string // what to write (may carry ANSI styling)
	width int
	idx   int  // buffer index this cell belongs to
	brk   bool // a line break in the buffer (not drawn)
}

// layout places the prompt and buffer on terminal rows of width cols. It
// returns the text to write (with explicit "\r\n" at every wrap and break,
// so no terminal autowrap state is relied upon), the row/col of buffer
// position pos, and the row/col where writing ends.
func (e *Editor) layout(cols int) (out string, curRow, curCol, endRow, endCol int) {
	var b strings.Builder
	row, col := 0, 0
	curRow, curCol = -1, -1
	put := func(text string, w int) {
		if col+w > cols && col > 0 {
			b.WriteString("\r\n")
			row, col = row+1, 0
		}
		b.WriteString(text)
		col += w
	}
	prompt := e.Prompt
	put(e.style(e.PromptStyle, prompt), strWidth(prompt))
	for i, r := range e.buf {
		if i == e.pos {
			if col >= cols {
				curRow, curCol = row+1, 0
			} else {
				curRow, curCol = row, col
			}
		}
		if r == '\n' {
			b.WriteString("\r\n")
			row, col = row+1, 0
			put(strings.Repeat(" ", strWidth(prompt)), strWidth(prompt)) // continuation indent
			continue
		}
		if t, ok := e.tokens[r]; ok {
			label := e.style(tokenStyle, t.label)
			// A label wraps as a unit when it fits on a fresh row.
			if lw := strWidth(t.label); col+lw > cols && col > 0 && lw <= cols {
				b.WriteString("\r\n")
				row, col = row+1, 0
				if i == e.pos {
					curRow, curCol = row, 0
				}
			}
			put(label, strWidth(t.label))
			continue
		}
		put(string(r), runeWidth(r))
	}
	if curRow < 0 { // cursor at the end
		if col >= cols {
			curRow, curCol = row+1, 0
		} else {
			curRow, curCol = row, col
		}
	}
	if e.hint != "" {
		b.WriteString("\r\n")
		row = row + 1
		h := e.hint
		if strWidth(h) > cols-1 {
			h = string([]rune(h)[:max(cols-2, 1)]) + "…"
		}
		b.WriteString(e.style(hintStyle, h))
		col = strWidth(h)
	}
	return b.String(), curRow, curCol, row, col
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

// redraw repaints the whole input in place: back to its first row, clear to
// the end of the screen, write, then park the cursor.
func (e *Editor) redraw() {
	cols := e.cols()
	var b strings.Builder
	if e.cursorRow > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", e.cursorRow)
	}
	b.WriteString("\r\x1b[J")
	out, crow, ccol, erow, ecol := e.layout(cols)
	b.WriteString(out)
	if crow > erow {
		// The cursor sits just past a full last row: open that row.
		b.WriteString("\r\n")
		erow, ecol = crow, 0
	} else if ecol >= cols {
		b.WriteString("\r") // leave the pending-wrap state at the right margin
		ecol = 0
	}
	if up := erow - crow; up > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", up)
	}
	b.WriteString("\r")
	if ccol > 0 {
		fmt.Fprintf(&b, "\x1b[%dC", ccol)
	}
	_ = ecol
	e.cursorRow = crow
	e.write(b.String())
}

// finish leaves the drawn input in the scrollback (hint removed) and moves
// below it.
func (e *Editor) finish() {
	e.hint = ""
	e.pos = len(e.buf)
	e.redraw()
	e.write("\r\n")
	e.cursorRow = 0
}
