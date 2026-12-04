// Package screen pins a live region — the "pane": a plan, a status line, the
// input editor — to the bottom of the terminal while the program's output
// scrolls above it, so the user can keep typing while a turn runs.
//
// Everything the program prints goes through Write (Capture points os.Stdout
// and os.Stderr at it). Whole lines are committed to the scrollback above the
// pane; the unfinished tail of the output (a streamed answer mid-sentence, a
// prompt waiting for an answer) is drawn as the pane's first rows until its
// newline arrives. The pane itself is redrawn in place on every change: the
// cursor goes back to the pane's first row, clears to the end of the screen
// and draws again — the same scheme the line editor uses, so it never relies
// on scroll regions or on knowing the cursor's absolute position.
package screen

import (
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/termwidth"
)

// Pane is the live region's content for one draw.
type Pane struct {
	Rows []string // styled rows, each at most cols columns wide
	// CursorRow/CursorCol place the terminal cursor (the editor's caret);
	// CursorRow < 0 hides the cursor.
	CursorRow, CursorCol int
}

// Screen owns the terminal's bottom region. Safe for concurrent use.
type Screen struct {
	mu     sync.Mutex
	out    io.Writer
	width  func() int
	height func() int
	pane   func(cols, rows int) Pane

	partial   string // output after the last newline, drawn above the pane
	widths    []int  // display widths of the rows drawn last time
	cursorRow int    // drawn row the cursor is on
	cursorCol int
	lastCols  int
	closed    bool
	paused    bool // Suspend: output goes up as plain lines, no pane

	dirty chan struct{}
	stop  chan struct{}
	done  chan struct{}

	restoreCapture func()
	capMu          sync.RWMutex
	capW           *os.File // the capture pipe's write end while Capture is on
}

// New draws pane under the output written to it, on out (the terminal).
// width/height report the terminal size; pane builds the live region for a
// terminal cols wide with at most rows rows.
func New(out io.Writer, width, height func() int, pane func(cols, rows int) Pane) *Screen {
	s := &Screen{out: out, width: width, height: height, pane: pane,
		dirty: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	go s.painter()
	return s
}

// minFrame spaces out repaints asked for with Invalidate (a spinner tick, a
// keystroke burst): at most one per frame.
const minFrame = 16 * time.Millisecond

func (s *Screen) painter() {
	defer close(s.done)
	for {
		select {
		case <-s.stop:
			return
		case <-s.dirty:
			s.Refresh()
			select {
			case <-s.stop:
				return
			case <-time.After(minFrame):
			}
		}
	}
}

// Invalidate asks for a repaint soon, without blocking.
func (s *Screen) Invalidate() {
	select {
	case s.dirty <- struct{}{}:
	default:
	}
}

// Refresh repaints the pane now.
func (s *Screen) Refresh() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.draw("")
	}
}

// maxPartial is the size past which an unterminated output line is moved to
// the scrollback row by row.
const maxPartial = 2 << 10

// Write commits whole lines of p above the pane and keeps the rest as the
// pane's leading partial row.
func (s *Screen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return s.out.Write(p)
	}
	text := s.partial + string(p)
	committed := ""
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		committed, s.partial = text[:i+1], text[i+1:]
	} else {
		s.partial = text
	}
	// Keep the partial line short, or every write re-wraps all of it: a
	// progress bar rewritten with "\r" shows only its last state (a "\r" at
	// the very end may be half of "\r\n", so it stays), and a line too long
	// for one screen moves its full rows to the scrollback.
	if i := strings.LastIndexByte(s.partial[:max(len(s.partial)-1, 0)], '\r'); i >= 0 {
		s.partial = s.partial[i+1:]
	}
	if len(s.partial) > maxPartial {
		rows := Wrap(s.partial, s.cols())
		committed += strings.Join(rows[:len(rows)-1], "\n") + "\n"
		s.partial = rows[len(rows)-1]
	}
	s.draw(committed)
	return len(p), nil
}

// Clear empties the screen (Ctrl-L) and redraws the pane at the top.
func (s *Screen) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	io.WriteString(s.out, "\x1b[H\x1b[2J")
	s.widths, s.cursorRow, s.cursorCol = nil, 0, 0
	s.draw("")
}

// Suspend erases the pane and shows the cursor before the program stops
// (Ctrl-Z); output meanwhile is written plainly. Resume draws the pane again
// wherever the cursor is then.
func (s *Screen) Suspend() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.paused {
		return
	}
	io.WriteString(s.out, s.erase(s.cols())+"\x1b[?25h")
	s.widths, s.cursorRow, s.cursorCol, s.paused = nil, 0, 0, true
}

// Resume ends Suspend.
func (s *Screen) Resume() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || !s.paused {
		return
	}
	s.paused = false
	s.draw("")
}

// Close erases the pane, leaves any unfinished output line in the
// scrollback, restores a captured stdout/stderr, and makes Write a plain
// pass-through.
func (s *Screen) Close() {
	if s.restoreCapture != nil {
		s.restoreCapture()
		s.restoreCapture = nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	var b strings.Builder
	b.WriteString(s.erase(s.cols()))
	if s.partial != "" {
		b.WriteString(s.partial)
		b.WriteString("\x1b[0m\r\n")
		s.partial = ""
	}
	b.WriteString("\x1b[?25h")
	io.WriteString(s.out, b.String())
	s.closed = true
	s.mu.Unlock()
	close(s.stop)
	<-s.done
}

func (s *Screen) cols() int {
	if s.width != nil {
		if w := s.width(); w >= 8 {
			return w
		}
	}
	return 80
}

func (s *Screen) rows() int {
	if s.height != nil {
		if h := s.height(); h >= 4 {
			return h
		}
	}
	return 24
}

// erase moves to the first row of the drawn region and clears to the end of
// the screen. After a resize the terminal has re-wrapped the drawn rows to
// the new width (modern terminals reflow), so the distance back up is
// counted in rows of the new width.
func (s *Screen) erase(cols int) string {
	up := s.cursorRow
	if cols != s.lastCols && s.lastCols > 0 {
		up = 0
		for i := 0; i < s.cursorRow && i < len(s.widths); i++ {
			up += max(1, (s.widths[i]+cols-1)/cols)
		}
		up += s.cursorCol / cols
	}
	if up > 0 {
		return fmt.Sprintf("\x1b[%dA\r\x1b[J", up)
	}
	return "\r\x1b[J"
}

// draw erases the region, writes committed output, and draws the partial
// line and the pane, leaving the cursor where the pane asks.
func (s *Screen) draw(committed string) {
	if s.paused {
		io.WriteString(s.out, strings.ReplaceAll(strings.ReplaceAll(committed, "\r\n", "\n"), "\n", "\x1b[0m\r\n"))
		return
	}
	cols, maxRows := s.cols(), s.rows()-1
	var b strings.Builder
	b.WriteString("\x1b[?2026h") // synchronized update: no flicker where supported
	b.WriteString(s.erase(cols))
	if committed != "" {
		b.WriteString(strings.ReplaceAll(strings.ReplaceAll(committed, "\r\n", "\n"), "\n", "\x1b[0m\r\n"))
	}
	paneRows := max(maxRows-1, 1)
	p := Pane{CursorRow: -1}
	if s.pane != nil {
		p = s.pane(cols, paneRows)
	}
	if len(p.Rows) > paneRows { // a pane that ignored its budget: keep its bottom
		cut := len(p.Rows) - paneRows
		p.Rows = p.Rows[cut:]
		p.CursorRow -= cut
	}
	var rows []string
	if s.partial != "" {
		pr := Wrap(lastLine(s.partial), cols)
		if room := maxRows - len(p.Rows); len(pr) > room {
			pr = pr[len(pr)-max(room, 0):]
		}
		if len(pr) > 0 {
			pr[len(pr)-1] += "\x1b[0m"
		}
		rows = append(rows, pr...)
	}
	partialRows := len(rows)
	rows = append(rows, p.Rows...)

	crow, ccol, hide := 0, 0, false
	switch {
	case p.CursorRow >= 0 && p.CursorRow < len(p.Rows):
		crow, ccol = partialRows+p.CursorRow, min(p.CursorCol, cols-1)
	case len(rows) > 0:
		crow, ccol = len(rows)-1, min(Width(rows[len(rows)-1]), cols-1)
		hide = true
	default:
		hide = true
	}
	s.widths = s.widths[:0]
	for _, r := range rows {
		s.widths = append(s.widths, Width(r))
	}
	if len(rows) > 0 {
		b.WriteString(strings.Join(rows, "\r\n"))
		b.WriteString("\r")
		if up := len(rows) - 1 - crow; up > 0 {
			fmt.Fprintf(&b, "\x1b[%dA", up)
		}
		if ccol > 0 {
			fmt.Fprintf(&b, "\x1b[%dC", ccol)
		}
	}
	if hide {
		b.WriteString("\x1b[?25l")
	} else {
		b.WriteString("\x1b[?25h")
	}
	b.WriteString("\x1b[?2026l")
	s.cursorRow, s.cursorCol, s.lastCols = crow, ccol, cols
	io.WriteString(s.out, b.String())
}

// lastLine is what a terminal would show of a line that was rewritten with
// carriage returns (a progress bar): the text after the last "\r".
func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// Capture points os.Stdout, os.Stderr and the log package at the screen
// through one pipe (one pipe keeps stdout and stderr in the order they were
// written). Close undoes it after draining what is still in the pipe.
func (s *Screen) Capture() error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = w, w
	s.capMu.Lock()
	s.capW = w
	s.capMu.Unlock()
	log.SetOutput(w)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		buf := make([]byte, 32*1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				s.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	s.restoreCapture = func() {
		os.Stdout, os.Stderr = oldOut, oldErr
		log.SetOutput(oldErr)
		s.capMu.Lock()
		s.capW = nil
		w.Close()
		s.capMu.Unlock()
		select {
		case <-drained:
		case <-time.After(time.Second):
		}
		r.Close()
	}
	return nil
}

// Writer writes into the capture pipe while Capture is on — in order with
// everything else printed — and straight to the screen after Close, so a
// late write (a turn still streaming when the session quits) is not lost on
// a closed pipe.
func (s *Screen) Writer() io.Writer { return capWriter{s} }

type capWriter struct{ s *Screen }

func (c capWriter) Write(p []byte) (int, error) {
	c.s.capMu.RLock()
	w := c.s.capW
	if w != nil {
		defer c.s.capMu.RUnlock()
		return w.Write(p)
	}
	c.s.capMu.RUnlock()
	return c.s.Write(p)
}

// Width is the display width of a styled string (escape sequences take no
// columns).
func Width(s string) int {
	w := 0
	forGlyphs(s, func(_ string, gw int) { w += gw })
	return w
}

// Wrap splits a styled string into rows at most cols wide; escape sequences
// are kept (zero width) so a style carries on to the next row.
func Wrap(s string, cols int) []string {
	var rows []string
	var row strings.Builder
	col := 0
	forGlyphs(s, func(g string, w int) {
		if w > 0 && col+w > cols && col > 0 {
			rows = append(rows, row.String())
			row.Reset()
			col = 0
		}
		row.WriteString(g)
		col += w
	})
	return append(rows, row.String())
}

// Clip cuts a styled string to at most n columns, adding "…" when it cut.
func Clip(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if Width(s) <= n {
		return s
	}
	var b strings.Builder
	col := 0
	forGlyphs(s, func(g string, w int) {
		if w == 0 {
			b.WriteString(g)
			return
		}
		if col+w > n-1 {
			return
		}
		b.WriteString(g)
		col += w
	})
	return b.String() + "…\x1b[0m"
}

// forGlyphs walks s calling fn with each escape sequence (width 0) or
// printable rune and its width. Other control characters are dropped and a
// tab becomes spaces, so nothing drawn moves the cursor on its own.
func forGlyphs(s string, fn func(g string, w int)) {
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			n := escLen(s[i:])
			fn(s[i:i+n], 0)
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		switch {
		case r == '\t':
			fn("    ", 4)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
		default:
			fn(string(r), termwidth.Rune(r))
		}
	}
}

// escLen is the length of the escape sequence at the start of s (CSI, OSC,
// or a two-byte escape); a sequence cut off by the end of s takes the rest.
func escLen(s string) int {
	if len(s) < 2 {
		return len(s)
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			if s[i] >= 0x40 && s[i] <= 0x7e {
				return i + 1
			}
		}
		return len(s)
	case ']':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return 2
}
