package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"

	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/screen"
	"github.com/imhassla/open-agent/internal/ui"
)

// live is the session's pinned input pane: the line editor stays at the
// bottom of the terminal and keeps taking input while a turn runs, with the
// turn's plan and status line above it and its output scrolling above that.
// A message typed during a turn either goes to the running agent (Enter: it
// reads it before its next step) or waits for the turn to end (Tab); Shift-Left
// takes the last queued message back to edit it; Esc stops the turn.
type live struct {
	s       *session
	scr     *screen.Screen
	unRaw   func()
	rawMu   sync.Mutex // unRaw, rawOff (Ctrl-Z swaps raw mode off and on)
	rawOff  bool       // closeLive ran: never take raw mode again
	term    *os.File
	closing sync.Once

	mu           sync.Mutex
	edRows       []string // the editor's latest drawing
	edRow        int
	edCol        int
	status       string   // the presenter's status line ("" when idle)
	plan         []string // the turn's pinned plan
	footer       string   // the idle footer (session status)
	answer       chan inputLine
	acceptAnswer func(string) bool
	queue        []liveRequest // messages waiting for the turn to end
	steer        []string      // messages for the running agent, not yet read
	heard        []string      // steer messages the running turn has read (folded into its history)
	wake         chan struct{}
}

// liveRequest is one submitted input.
type liveRequest struct {
	res    lineedit.Result
	err    error
	echoed bool // already shown in the output (a steer the turn did not read)
}

// liveEnabled reports whether this session gets the live pane: an
// interactive terminal on stdin, stdout and stderr, not turned off.
func liveEnabled() bool {
	return stdinIsTTY() && isTerminal(os.Stdout) && isTerminal(os.Stderr) &&
		os.Getenv("OPEN_AGENT_PLAIN_INPUT") == "" && os.Getenv("OPEN_AGENT_LIVE") != "0"
}

// startLive switches the session to the live pane: raw mode for the whole
// session, all output through the pane, the editor running in its own
// goroutine. It replaces s.render (the presenter feeds the pane).
func (s *session) startLive() error {
	term := os.Stderr
	lv := &live{s: s, wake: make(chan struct{}, 1)}
	lv.scr = screen.New(term, termWidth, termHeight, lv.pane)
	if err := lv.scr.Capture(); err != nil {
		lv.scr.Close()
		return err
	}
	liveTerm = term
	lv.term = term
	lv.unRaw = lineedit.EnterRaw(int(os.Stdin.Fd()), func(x string) { io.WriteString(term, x) })
	s.live = lv

	s.tty = startTTYInput()
	s.tty.editing.Store(true)
	ed := newEditor(s.tty, s.color)
	ed.Fd, ed.Out = -1, io.Discard
	ed.Height = func() int { return max(termHeight()-8, 4) }
	ed.Render = lv.setEditor
	ed.OnClear = lv.scr.Clear
	ed.OnSuspend = lv.suspend
	ed.OnTab = s.isBusy
	ed.OnEsc = func() bool {
		if s.isBusy() {
			s.interrupt()
			return true
		}
		return false
	}
	ed.EditQueued = lv.takeBackQueued
	ed.OnExpand = func(dir int, wrap bool) bool { return s.render.Expand(dir, wrap) }
	s.editor = ed

	out := lv.scr.Writer()
	s.render = ui.New(ui.Options{Out: out, Err: out, TTY: true, Color: s.color,
		Verbose: s.opts.verbose, Width: termWidth, Hint: "ctrl-o or /show <#>",
		Live: lv.setStatus, InterruptHint: "esc to interrupt"})

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	go func() {
		defer s.restoreOnPanic()
		for range winch {
			lv.scr.Invalidate()
		}
	}()
	go lv.inputLoop()
	return nil
}

// closeLive puts the terminal back: the pane erased, output back on the real
// stdout/stderr, raw mode off. Safe to call more than once and from any
// goroutine (quit, a signal).
func (s *session) closeLive() {
	lv := s.live
	if lv == nil {
		return
	}
	lv.closing.Do(func() {
		lv.scr.Close()
		liveTerm = nil
		lv.rawMu.Lock()
		lv.unRaw()
		lv.rawOff = true
		lv.rawMu.Unlock()
	})
}

// restoreOnPanic gives the terminal back before a panic on one of the live
// session's goroutines ends the program: otherwise the shell is left in raw
// mode (no echo, no line editing) with the cursor hidden.
func (s *session) restoreOnPanic() {
	if p := recover(); p != nil {
		s.closeLive()
		panic(p)
	}
}

// suspend is Ctrl-Z: raw mode keeps the kernel from stopping the program on
// the key, so it puts the terminal back, stops itself the way the key would,
// and takes the terminal again once the shell resumes it (fg).
func (lv *live) suspend() {
	lv.rawMu.Lock()
	defer lv.rawMu.Unlock()
	if lv.rawOff {
		return
	}
	lv.scr.Suspend()
	lv.unRaw()
	_ = syscall.Kill(syscall.Getpid(), syscall.SIGTSTP) // returns once continued
	lv.unRaw = lineedit.EnterRaw(int(os.Stdin.Fd()), func(x string) { io.WriteString(lv.term, x) })
	lv.scr.Resume()
}

// --- pane --------------------------------------------------------------------

func (lv *live) setEditor(rows []string, crow, ccol int) {
	lv.mu.Lock()
	lv.edRows, lv.edRow, lv.edCol = append(lv.edRows[:0], rows...), crow, ccol
	lv.mu.Unlock()
	lv.scr.Refresh()
}

// setStatus is the presenter's Live hook (called under its lock).
func (lv *live) setStatus(status string, plan []string) {
	lv.mu.Lock()
	lv.status, lv.plan = status, plan
	lv.mu.Unlock()
	lv.scr.Invalidate()
}

func (lv *live) setFooter(f string) {
	lv.mu.Lock()
	lv.footer = f
	lv.mu.Unlock()
	lv.scr.Invalidate()
}

// pane lays out, top to bottom: the pinned plan, the status line, queued
// messages, a rule, the editor, and a footer of key hints (during a turn) or
// the session status (idle). The editor, rule and footer always show; the
// rest takes what rows are left, the status line first.
func (lv *live) pane(cols, maxRows int) screen.Pane {
	lv.mu.Lock()
	ed := append([]string(nil), lv.edRows...)
	edRow, edCol := lv.edRow, lv.edCol
	status, plan, footer := lv.status, lv.plan, lv.footer
	asking := lv.answer != nil
	queued := make([]string, 0, len(lv.queue))
	for _, q := range lv.queue {
		if q.err == nil {
			queued = append(queued, q.res.Display)
		}
	}
	lv.mu.Unlock()
	if len(ed) == 0 {
		ed = []string{lv.style("1", "› ")}
	}
	busy := lv.s.isBusy()
	st := func(code, t string) string { return lv.style(code, screen.Clip(t, cols-1)) }

	switch {
	case asking:
		footer = "answer the question above · enter alone takes the default · esc stops the turn"
	case busy && lv.s.orchestrating.Load():
		footer = "enter/tab: queue for after the run · esc: stop it"
	case busy:
		footer = "enter: tell the agent now · tab: queue for after · ⇧← edit queued · esc: stop"
	}
	room := maxRows - len(ed) - 2
	var top []string
	if status != "" && room > 0 {
		top = append(top, screen.Clip(status, cols-1))
		room--
	}
	if len(queued) > 0 && room > 0 {
		n := min(len(queued), 3, room)
		var qr []string
		if n < len(queued) { // one row tells how many more there are
			n = max(n-1, 0)
			qr = append(qr, st("2", fmt.Sprintf("  ↳ %d more queued", len(queued)-n)))
		}
		for _, q := range queued[len(queued)-n:] {
			first, _, multi := strings.Cut(q, "\n")
			if multi {
				first += " …"
			}
			qr = append(qr, st("2", "  ↳ queued: "+first))
		}
		top = append(top, qr...)
		room -= len(qr)
	}
	if len(plan) > 0 && room > 1 {
		ps := plan
		if len(ps) > room-1 {
			ps = ps[:room-1]
		}
		var pr []string
		for _, p := range ps {
			pr = append(pr, screen.Clip(p, cols-1))
		}
		top = append(append(pr, ""), top...)
	}
	rows := top
	rows = append(rows, lv.style("2", strings.Repeat("─", cols)))
	edStart := len(rows)
	rows = append(rows, ed...)
	rows = append(rows, st("2", footer))
	return screen.Pane{Rows: rows, CursorRow: edStart + edRow, CursorCol: edCol}
}

func (lv *live) style(code, t string) string {
	if !lv.s.color || t == "" {
		return t
	}
	return "\x1b[" + code + "m" + t + "\x1b[0m"
}

// --- input -------------------------------------------------------------------

// inputLoop runs the editor for the whole session and routes each input.
func (lv *live) inputLoop() {
	defer lv.s.restoreOnPanic()
	for {
		res, err := lv.s.editor.ReadLine("")
		switch {
		case errors.Is(err, lineedit.ErrInterrupt):
			lv.s.interrupt()
			continue
		case err != nil: // Ctrl-D on an empty input, or stdin closed
			if errors.Is(err, io.EOF) && lv.s.isBusy() && !lv.s.tty.closed.Load() {
				continue // Ctrl-D mid-turn: not a request to quit the session
			}
			lv.mu.Lock()
			if ch := lv.answer; ch != nil { // a prompt waiting for an answer that cannot come
				lv.answer = nil
				ch <- inputLine{err: err}
			}
			lv.mu.Unlock()
			lv.enqueue(liveRequest{err: err})
			return
		}
		lv.route(res)
	}
}

// route sends a submitted input where it belongs: the approval prompt that
// is waiting, the main loop (idle), the running agent (Enter) or the queue
// (Tab, a planned run, a slash command, images).
func (lv *live) route(res lineedit.Result) {
	text := strings.TrimSpace(res.Text)
	lv.mu.Lock()
	// Tab queues a request even when its text looks like an approval.
	if ch := lv.answer; ch != nil && !res.Queued && len(res.Images) == 0 && lv.acceptAnswer(text) {
		lv.answer = nil
		lv.mu.Unlock()
		fmt.Fprintln(os.Stderr, res.Text) // ends the prompt's line
		ch <- inputLine{text: res.Text}
		return
	}
	if text == "" && len(res.Images) == 0 {
		lv.mu.Unlock()
		return
	}
	s := lv.s
	switch {
	case !s.isBusy():
		lv.mu.Unlock()
		lv.enqueue(liveRequest{res: res})
	case strings.HasPrefix(text, "/ask ") && len(res.Images) == 0:
		lv.mu.Unlock()
		// A side question does not wait for the turn (nor steer it).
		lv.echo(res.Display)
		go s.sideAsk(strings.TrimSpace(strings.TrimPrefix(text, "/ask")), true)
	case res.Queued || s.orchestrating.Load() || strings.HasPrefix(text, "/") || len(res.Images) > 0:
		lv.mu.Unlock()
		lv.enqueue(liveRequest{res: res})
	default:
		// Keep the busy check and append atomic with unreadSteer. Echo can
		// block long enough for the main loop to finish the turn and sleep.
		lv.steer = append(lv.steer, res.Text)
		lv.mu.Unlock()
		lv.echo(res.Display)
		fmt.Fprintln(os.Stderr, s.dim("  (sent to the running turn — the agent reads it before its next step)"))
	}
}

// isAnswer reports whether text answers an approval prompt. Anything else
// typed while a prompt waits is a message, routed as usual — a request typed
// at the wrong moment must not become a "reject".
func isAnswer(text string) bool {
	switch strings.ToLower(text) {
	case "", "a", "y", "yes", "apply", "r", "n", "no", "reject", "l", "all", "auto":
		return true
	}
	return false
}

func (lv *live) enqueue(r liveRequest) {
	lv.mu.Lock()
	lv.queue = append(lv.queue, r)
	lv.mu.Unlock()
	select {
	case lv.wake <- struct{}{}:
	default:
	}
	lv.scr.Invalidate()
}

// next is the main loop's read: the oldest queued input, else the next one
// submitted.
func (lv *live) next() liveRequest {
	for {
		lv.mu.Lock()
		if len(lv.queue) > 0 {
			r := lv.queue[0]
			lv.queue = lv.queue[1:]
			lv.mu.Unlock()
			lv.scr.Invalidate()
			return r
		}
		lv.mu.Unlock()
		<-lv.wake
	}
}

// takeBackQueued is the editor's EditQueued: the newest queued message,
// removed from the queue.
func (lv *live) takeBackQueued() (lineedit.Result, bool) {
	lv.mu.Lock()
	defer lv.mu.Unlock()
	for i := len(lv.queue) - 1; i >= 0; i-- {
		if lv.queue[i].err == nil {
			r := lv.queue[i].res
			lv.queue = append(lv.queue[:i], lv.queue[i+1:]...)
			return r, true
		}
	}
	return lineedit.Result{}, false
}

// takeSteer is the running agent's Steer hook.
func (lv *live) takeSteer() []string {
	lv.mu.Lock()
	defer lv.mu.Unlock()
	out := lv.steer
	lv.steer = nil
	lv.heard = append(lv.heard, out...)
	return out
}

// takeHeard returns the steer messages the turn read, for its history: the
// carried transcript has them, but the folded dialog that later turns see
// would otherwise keep only the request that started it.
func (lv *live) takeHeard() []string {
	lv.mu.Lock()
	defer lv.mu.Unlock()
	out := lv.heard
	lv.heard = nil
	return out
}

// unreadSteer moves messages the turn ended without reading to the front
// of the queue: they run next, as their own requests.
func (lv *live) unreadSteer() {
	lv.mu.Lock()
	left := lv.steer
	lv.steer = nil
	if len(left) > 0 {
		front := make([]liveRequest, 0, len(left)+len(lv.queue))
		for _, m := range left {
			front = append(front, liveRequest{res: lineedit.Result{Text: m, Display: m}, echoed: true})
		}
		lv.queue = append(front, lv.queue...)
	}
	lv.mu.Unlock()
	if len(left) > 0 {
		fmt.Fprintln(os.Stderr, lv.s.dim(fmt.Sprintf("(the turn ended before it read %d message(s) — running them next)", len(left))))
	}
}

// echo shows a submitted message in the output, as the user's turn.
func (lv *live) echo(display string) {
	var b strings.Builder
	b.WriteString("\n")
	first := true
	for _, line := range strings.Split(strings.TrimRight(display, "\n"), "\n") {
		for _, l := range wordWrap(line, termWidth()-3) {
			if first {
				b.WriteString(lv.style("1;36", "› ") + l + "\n")
				first = false
			} else {
				b.WriteString("  " + l + "\n")
			}
		}
	}
	io.WriteString(os.Stderr, b.String())
}

// answerInput registers an approval prompt as the next input's destination;
// done unregisters it (and ends the prompt's line if nothing answered it).
func (lv *live) answerInput(accept func(string) bool) (<-chan inputLine, func()) {
	ch := make(chan inputLine, 1)
	lv.mu.Lock()
	lv.answer = ch
	lv.acceptAnswer = accept
	lv.mu.Unlock()
	lv.scr.Invalidate()
	return ch, func() {
		lv.mu.Lock()
		unanswered := lv.answer == ch
		if unanswered {
			lv.answer = nil
		}
		lv.mu.Unlock()
		if unanswered {
			fmt.Fprintln(os.Stderr)
		}
		lv.scr.Invalidate()
	}
}

// approvalInput is where an approval prompt reads its answer: the live
// pane's next input, or (classic prompt) the line pump after setting aside
// lines typed during the turn.
func (s *session) approvalInput() (<-chan inputLine, func()) {
	return s.promptInput(isAnswer)
}

func (s *session) promptInput(accept func(string) bool) (<-chan inputLine, func()) {
	if s.live != nil {
		return s.live.answerInput(accept)
	}
	s.holdTypeahead()
	return s.lines, func() {}
}

// steerHook is the worker's Steer: messages typed during a live turn.
func (s *session) steerHook() func() []string {
	if s.live == nil {
		return nil
	}
	return s.live.takeSteer
}

// wordWrap breaks a line into rows of at most width columns at spaces (a
// word longer than a row is split).
func wordWrap(line string, width int) []string {
	if width < 10 {
		width = 10
	}
	var rows []string
	cur, curW := "", 0
	for _, w := range strings.Split(line, " ") {
		ww := screen.Width(w)
		switch {
		case cur == "" && curW == 0:
			cur, curW = w, ww
		case curW+1+ww <= width:
			cur, curW = cur+" "+w, curW+1+ww
		default:
			rows = append(rows, cur)
			cur, curW = w, ww
		}
		for curW > width { // one word wider than a row
			parts := screen.Wrap(cur, width)
			rows = append(rows, parts[:len(parts)-1]...)
			cur = parts[len(parts)-1]
			curW = screen.Width(cur)
		}
	}
	return append(rows, cur)
}
