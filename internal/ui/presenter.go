package ui

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/imhassla/open-agent/internal/event"
)

// Options configure a Presenter.
type Options struct {
	Out     io.Writer // the assistant's text (stdout: the answer stays pipeable)
	Err     io.Writer // cells, status line, footer (stderr)
	TTY     bool      // a terminal: animate the status line, decorate streamed text
	Color   bool      // ANSI styling (TTY and NO_COLOR unset)
	Verbose bool      // cells fully expanded
	// Width reports the terminal width in columns (0/nil → 100).
	Width func() int
	// Hint is how a user expands a cell, shown in the footer when some cell
	// was collapsed: "/show <#>" in a session, "open-agent show <run> <#>".
	Hint string
	// Live, when set, receives the status line and the pinned plan whenever
	// they change instead of the presenter drawing a status line itself: a
	// live pane (package screen) shows them under the scrolling output.
	// Called with the presenter's lock held: it must not call back into it.
	Live func(status string, plan []string)
	// InterruptHint is the status line's "how to stop" note.
	InterruptHint string
	now           func() time.Time
}

// maxKeptCells bounds the full expansions a long session keeps for /show.
const maxKeptCells = 500

// maxPartial bounds the live output kept per running command (status tail).
const maxPartial = 1024

// Presenter turns agent events and streamed text into terminal cells. It is
// safe for concurrent use (parallel tool calls and DAG workers emit at once).
// A nil *Presenter is a valid "no UI": every method is a no-op.
//
// Cell numbering is a pure function of the event stream (tool events plus the
// "say" marker the agent emits for every model message with text), so
// `open-agent show` replaying events.jsonl numbers cells exactly as the live
// run did.
type Presenter struct {
	o  Options
	st style
	mu sync.Mutex

	calls  map[string]*call         // in-flight tool calls by call id
	groups map[string][]exploreItem // open Explored batch per task
	cells  map[int]string           // full expansion by cell id
	nextID int
	hidden bool // some printed cell was collapsed (→ footer hint)
	// collapsed lists the ids of cells printed collapsed, oldest first;
	// expandAt is the one ExpandPrev showed last (0: none since the newest).
	collapsed []int
	expandAt  int

	// streamed assistant text
	textOpen    bool
	atLineStart bool
	pendingNL   int
	wroteText   bool            // the current message has visible text
	col         int             // display column on the current text line (TTY)
	word        strings.Builder // the word being streamed, held until it is known to fit
	wordW       int

	// status line
	turnStart time.Time
	active    bool
	paused    bool     // an interactive prompt owns the terminal: no status, cells queued
	statusOff bool     // someone else prints freely (a planned run): no status line
	queued    []string // cell lines printed while paused
	drawn     bool
	frame     int
	stop      chan struct{}
	tools     int      // tool calls finished this turn
	plan      []string // the turn's latest plan, pinned in a live pane
}

// New builds a Presenter.
func New(o Options) *Presenter {
	if o.now == nil {
		o.now = time.Now
	}
	if o.InterruptHint == "" {
		o.InterruptHint = "ctrl+c to interrupt"
	}
	return &Presenter{o: o, st: style{color: o.Color}, calls: map[string]*call{},
		groups: map[string][]exploreItem{}, cells: map[int]string{}}
}

// Interactive reports whether the presenter drives a terminal (TTY mode).
func (p *Presenter) Interactive() bool { return p != nil && p.o.TTY }

func (p *Presenter) width() int {
	w := 100
	if p.o.Width != nil {
		if n := p.o.Width(); n > 0 {
			w = n
		}
	}
	return max(w, 40)
}

// rawWidth is the real terminal width (no floor) for the status line, which
// must never wrap.
func (p *Presenter) rawWidth() int {
	if p.o.Width != nil {
		if n := p.o.Width(); n > 0 {
			return n
		}
	}
	return 100
}

// SetVerbose switches between collapsed and fully expanded cells.
func (p *Presenter) SetVerbose(v bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.o.Verbose = v
	p.mu.Unlock()
}

// Verbose reports whether cells print fully expanded.
func (p *Presenter) Verbose() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.o.Verbose
}

// Cell returns the full content of a printed cell.
func (p *Presenter) Cell(id int) (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.cells[id]
	return s, ok
}

// Expand prints the full content of a collapsed cell and reports whether
// there was one: dir -1 is the one before the cell it showed last (the newest
// when it has shown none since the newest was printed), +1 the one after it.
// With wrap, -1 past the oldest goes round to the newest.
func (p *Presenter) Expand(dir int, wrap bool) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []int
	for _, c := range p.collapsed {
		if _, ok := p.cells[c]; ok {
			ids = append(ids, c)
		}
	}
	id := 0
	switch {
	case dir < 0:
		for i := len(ids) - 1; i >= 0; i-- {
			if p.expandAt == 0 || ids[i] < p.expandAt {
				id = ids[i]
				break
			}
		}
		if id == 0 && wrap && len(ids) > 0 {
			id = ids[len(ids)-1]
		}
	case p.expandAt != 0:
		for _, c := range ids {
			if c > p.expandAt {
				id = c
				break
			}
		}
	}
	if id == 0 {
		return false
	}
	p.expandAt = id
	ls := []string{p.st.dim(fmt.Sprintf("── #%d ──", id))}
	ls = append(ls, strings.Split(p.cells[id], "\n")...)
	p.printLines(append(ls, p.st.dim(fmt.Sprintf("── end of #%d ──", id)))...)
	return true
}

// LastCell is the highest cell id printed so far (0 = none).
func (p *Presenter) LastCell() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nextID
}

// Emit is the event sink: tool start/output/end, message markers, DAG task
// and skill events.
func (p *Presenter) Emit(e event.Event) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch e.Kind {
	case "say":
		// The model said something: an Explored batch before it is complete.
		// (Live, streamed text already flushed it; this keeps replay identical
		// and covers non-streamed turns.)
		p.flushAll()
	case "tool":
		if e.Tool == nil {
			return
		}
		p.closeText() // the note before a tool batch is done; the status line returns
		p.calls[e.Tool.CallID] = &call{id: e.Tool.CallID, name: clean(e.Tool.Name), task: clean(e.TaskID),
			args: parseArgs(e.Tool.Args), rawArgs: e.Tool.Args, start: p.o.now()}
		p.redraw()
	case "toolout":
		if e.Tool == nil {
			return
		}
		if c := p.calls[e.Tool.CallID]; c != nil {
			c.addOutput(e.Tool.Output)
		}
	case "toolres":
		if e.Tool == nil {
			return
		}
		c := p.calls[e.Tool.CallID]
		delete(p.calls, e.Tool.CallID)
		if c == nil {
			c = &call{id: e.Tool.CallID, name: clean(e.Tool.Name), task: clean(e.TaskID), args: map[string]any{}}
		}
		p.finish(c, e.Tool)
	case "task":
		task := clean(e.TaskID)
		p.flushGroup(task)
		switch e.Text {
		case "start":
			p.printLines(p.st.dim(fmt.Sprintf("▶ %s (%s)", task, clean(e.Model))))
		case "done":
			p.printLines(p.st.dim(fmt.Sprintf("✓ %s · %d tok · $%.4f", task, e.Tokens, e.Cost)))
		case "narration-nudge":
			p.printLines(p.st.dim("· announced a step without taking it — asked to act"))
		case "repetition-loop":
			p.printLines(p.st.dim("· the reply got stuck repeating itself — cut off and dropped"))
		default:
			p.printLines(p.st.dim("· " + task + ": " + clip(clean(e.Text), p.width()-6)))
		}
	case "skill_load", "skill_read":
		p.printLines(p.st.dim("✓ " + clip(clean(e.Text), p.width()-4)))
	}
}

// addOutput keeps the newest line of a running command's live output for the
// status line. A carriage return (progress bars) counts as a line break, and
// at most maxPartial bytes of an unterminated line are kept, so output without
// newlines can't grow this without bound.
func (c *call) addOutput(chunk string) {
	c.partial += strings.ReplaceAll(chunk, "\r", "\n")
	if i := strings.LastIndexByte(c.partial, '\n'); i >= 0 {
		done := strings.TrimRight(c.partial[:i], "\n")
		if j := strings.LastIndexByte(done, '\n'); j >= 0 {
			done = done[j+1:]
		}
		if t := strings.TrimSpace(clean(tailBytes(done, maxPartial))); t != "" {
			c.tail = t
		}
		c.partial = c.partial[i+1:]
	}
	c.partial = tailBytes(c.partial, maxPartial)
}

// tailBytes keeps the last n bytes of s, starting on a rune boundary.
func tailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for i := 0; i < len(s) && i < 4; i++ {
		if s[i]&0xC0 != 0x80 {
			return s[i:]
		}
	}
	return s
}

// finish renders a completed tool call: lookups join the open Explored batch,
// everything else flushes that batch and prints its own cell.
func (p *Presenter) finish(c *call, d *event.ToolDetail) {
	p.tools++
	if hiddenTools[c.name] {
		return
	}
	if exploreTools[c.name] {
		p.groups[c.task] = append(p.groups[c.task], describeExplore(c, d))
		p.redraw()
		return
	}
	p.flushGroup(c.task)
	w := p.width() - displayWidth(taskTag(c.task))
	var o cellOut
	switch {
	case c.name == "bash":
		o = renderRan(p.st, c, d, w, p.o.Verbose)
	case c.name == "todo_write" && !d.Err:
		o = renderPlan(p.st, c, w)
		p.plan = pinnedPlan(p.st, planItems(c), p.width(), 5)
		p.redraw()
	case d.Diff != "" || isEditTool(c.name):
		o = renderEdited(p.st, c, d, w, p.o.Verbose)
	default:
		_, args, _ := strings.Cut(eventDigest(c), "(")
		o = renderGeneric(p.st, c, d, "("+args, w, p.o.Verbose)
	}
	p.emitCell(c.task, o)
}

// eventDigest is a compact "name(k=v …)" of a call's scalar args.
func eventDigest(c *call) string {
	keys := make([]string, 0, len(c.args))
	for k := range c.args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		switch v := c.args[k].(type) {
		case string:
			if len(v) > 40 || strings.Contains(v, "\n") {
				parts = append(parts, k+"=…")
			} else {
				parts = append(parts, k+"="+v)
			}
		case float64, bool:
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	return c.name + "(" + strings.Join(parts, " ") + ")"
}

var editTools = map[string]bool{"write_file": true, "edit_file": true, "apply_patch": true, "go_replace_func": true, "go_fmt": true}

func isEditTool(name string) bool { return editTools[name] }

func taskTag(task string) string {
	if task == "" {
		return ""
	}
	return "[" + task + "] "
}

// emitCell numbers a cell, stores its expansion, and prints its preview with
// the "#id" hint when something was collapsed.
func (p *Presenter) emitCell(task string, o cellOut) {
	p.nextID++
	id := p.nextID
	p.cells[id] = o.full
	delete(p.cells, id-maxKeptCells)
	pre := o.preview
	if o.truncated && !p.o.Verbose && len(pre) > 0 {
		pre = append([]string{}, pre...)
		last := len(pre) - 1
		pre[last] += p.st.dim(fmt.Sprintf("  #%d", id))
		p.hidden = true
		p.collapsed = append(p.collapsed, id)
		if len(p.collapsed) > maxKeptCells {
			p.collapsed = p.collapsed[1:]
		}
		p.expandAt = 0
	}
	if tag := taskTag(task); tag != "" {
		for i := range pre {
			pre[i] = p.st.dim(tag) + pre[i]
		}
	}
	p.printLines(pre...)
}

func (p *Presenter) flushGroup(task string) {
	items := p.groups[task]
	if len(items) == 0 {
		return
	}
	delete(p.groups, task)
	p.emitCell(task, renderExplored(p.st, items, p.width()-displayWidth(taskTag(task)), p.o.Verbose))
}

func (p *Presenter) flushAll() {
	tasks := make([]string, 0, len(p.groups))
	for t := range p.groups {
		tasks = append(tasks, t)
	}
	sort.Strings(tasks)
	for _, t := range tasks {
		p.flushGroup(t)
	}
}

// printLines writes whole lines to Err, closing any open text message and
// keeping the status line below them. While an interactive prompt owns the
// terminal (paused) the lines are queued and printed on Resume.
func (p *Presenter) printLines(ls ...string) {
	if p.paused {
		p.queued = append(p.queued, ls...)
		return
	}
	p.closeText()
	p.clearStatus()
	for _, l := range ls {
		fmt.Fprintln(p.o.Err, l)
	}
	p.redraw()
}

// --- streamed assistant text -------------------------------------------------

// TextWriter is where the agent streams its text: notes between tool calls and
// the final answer. On a TTY each message becomes a "• " block with a hanging
// indent; otherwise the text passes through untouched (clean pipes).
func (p *Presenter) TextWriter() io.Writer {
	if p == nil {
		return io.Discard
	}
	return textWriter{p}
}

type textWriter struct{ p *Presenter }

func (t textWriter) Write(b []byte) (int, error) {
	p := t.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.textOpen {
		if strings.TrimSpace(string(b)) == "" && !p.o.TTY {
			_, err := p.o.Out.Write(b)
			return len(b), err
		}
		if strings.TrimSpace(string(b)) != "" {
			// Visible text starts a message: what was explored before it is done.
			p.flushAll()
			p.clearStatus()
			p.textOpen, p.atLineStart, p.pendingNL, p.wroteText = true, true, 0, false
		}
	}
	if !p.o.TTY {
		_, err := p.o.Out.Write(b)
		return len(b), err
	}
	if !p.textOpen {
		return len(b), nil // leading whitespace of a message not yet started
	}
	var sb strings.Builder
	width := p.rawWidth() - 1
	for _, r := range string(b) {
		if r == '\n' {
			if p.wroteText {
				p.flushWord(&sb, width)
				p.pendingNL++
			}
			continue
		}
		if r == '\r' {
			continue
		}
		if !p.wroteText && unicode.IsSpace(r) {
			continue
		}
		if p.pendingNL > 0 {
			sb.WriteString(strings.Repeat("\n", min(p.pendingNL, 2)))
			p.pendingNL = 0
			p.atLineStart = true
		}
		if p.atLineStart {
			if !p.wroteText {
				sb.WriteString("• ")
			} else {
				sb.WriteString("  ")
			}
			p.atLineStart, p.col = false, 2
		}
		p.wroteText = true
		// Wrap at word boundaries with the hanging indent: a word is held
		// until a space or line break shows where it ends, then goes on this
		// line if it fits, else on the next.
		if r == ' ' || r == '\t' {
			p.flushWord(&sb, width)
			if p.col+1 >= width {
				sb.WriteString("\n  ")
				p.col = 2
			} else {
				sb.WriteRune(r)
				p.col += runeWidth(r)
			}
			continue
		}
		p.word.WriteRune(r)
		p.wordW += runeWidth(r)
		if p.wordW >= width-2 { // longer than a line (a URL): let it break where it must
			p.flushWord(&sb, width)
		}
	}
	_, err := io.WriteString(p.o.Out, sb.String())
	return len(b), err
}

// flushWord writes the held word, first breaking the line when it would
// not fit.
func (p *Presenter) flushWord(sb *strings.Builder, width int) {
	if p.wordW == 0 && p.word.Len() == 0 {
		return
	}
	if p.col+p.wordW > width && p.col > 2 {
		sb.WriteString("\n  ")
		p.col = 2
	}
	sb.WriteString(p.word.String())
	p.col += p.wordW
	if width > 0 && p.col > width {
		p.col %= width
	}
	p.word.Reset()
	p.wordW = 0
}

// closeText ends the current streamed message on its own line.
func (p *Presenter) closeText() {
	if !p.textOpen {
		return
	}
	p.textOpen = false
	if !p.o.TTY {
		return
	}
	if p.word.Len() > 0 {
		var sb strings.Builder
		p.flushWord(&sb, p.rawWidth()-1)
		io.WriteString(p.o.Out, sb.String())
	}
	if p.wroteText {
		io.WriteString(p.o.Out, "\n")
	}
	p.pendingNL, p.wroteText, p.atLineStart = 0, false, true
}

// --- turn lifecycle and status line -----------------------------------------

// BeginTurn starts the live status line (TTY only).
func (p *Presenter) BeginTurn() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeText()
	p.turnStart, p.active, p.tools, p.hidden, p.plan = p.o.now(), true, 0, false, nil
	p.paused, p.statusOff = false, false // a turn that ended inside a prompt must not stay paused
	if p.o.TTY && p.stop == nil {
		p.stop = make(chan struct{})
		go p.tick(p.stop)
	}
	p.redraw()
}

func (p *Presenter) tick(stop chan struct{}) {
	t := time.NewTicker(120 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.mu.Lock()
			p.frame++
			p.redraw()
			p.mu.Unlock()
		}
	}
}

// Stats is what the footer reports for a turn.
type Stats struct {
	Tokens int
	Cost   float64
	Model  string
	Note   string // e.g. "partial: max_steps"
}

// EndTurn flushes pending cells, stops the status line and prints the footer.
func (p *Presenter) EndTurn(s Stats) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
	p.flushQueued()
	p.flushAll()
	p.closeText()
	p.clearStatus()
	p.active, p.plan = false, nil
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
	p.redraw() // a live pane drops the status line and the plan
	parts := []string{"Worked " + fmtElapsed(p.o.now().Sub(p.turnStart))}
	if p.tools > 0 {
		parts = append(parts, fmt.Sprintf("%d %s", p.tools, plural(p.tools, "tool", "tools")))
	}
	if s.Tokens > 0 {
		parts = append(parts, fmtTokens(s.Tokens))
	}
	parts = append(parts, fmt.Sprintf("$%.4f", s.Cost))
	if s.Model != "" {
		parts = append(parts, shortModel(s.Model))
	}
	line := "─ " + strings.Join(parts, " · ")
	if s.Note != "" {
		line += " · " + s.Note
	}
	if p.hidden && p.o.Hint != "" {
		line += " · expand: " + p.o.Hint
	}
	fmt.Fprintln(p.o.Err, p.st.dim(line))
}

func fmtTokens(n int) string {
	if n >= 1000 {
		return fmt.Sprintf("%.1fk tok", float64(n)/1000)
	}
	return fmt.Sprintf("%d tok", n)
}

func shortModel(m string) string {
	if _, after, ok := strings.Cut(m, "/"); ok {
		return after
	}
	return m
}

// Flush prints any pending Explored batch and closes open text (the end of a
// replayed trace, or of a turn driven outside BeginTurn/EndTurn).
func (p *Presenter) Flush() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushAll()
	p.closeText()
}

// Pause hands the terminal to an interactive prompt: the status line is
// cleared and cells finishing meanwhile (parallel tool calls) are queued
// instead of printed into the prompt. Resume prints them and restores the line.
func (p *Presenter) Pause() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushAll()
	p.closeText()
	p.clearStatus()
	p.paused = true
	p.redraw()
}

func (p *Presenter) Resume() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
	p.flushQueued()
	p.redraw()
}

func (p *Presenter) flushQueued() {
	if len(p.queued) == 0 {
		return
	}
	q := p.queued
	p.queued = nil
	p.printLines(q...)
}

// StatusOff hides the live status line while other code prints to the
// terminal directly (a planned run's progress and rollup); cells still print.
// StatusOn brings it back.
func (p *Presenter) StatusOff() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clearStatus()
	p.statusOff = true
	p.redraw()
}

func (p *Presenter) StatusOn() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.statusOff = false
	p.redraw()
}

// Printf writes a plain line (chrome, notices) above the status line.
func (p *Presenter) Printf(format string, a ...any) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.printLines(strings.TrimRight(fmt.Sprintf(format, a...), "\n"))
}

var spinner = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

func (p *Presenter) clearStatus() {
	if p.o.Live != nil {
		return // the pane keeps the status line out of the output's way
	}
	if p.drawn {
		io.WriteString(p.o.Err, "\r\x1b[K")
		p.drawn = false
	}
}

// redraw repaints the status line in place: spinner, what is happening now,
// elapsed time and the interrupt hint, then the newest line of a running
// command's output. Never while text is mid-stream, a prompt is open or
// someone else owns the terminal; never wider than the terminal (a wrapped
// status line can't be cleared with \r and would spam the scrollback).
func (p *Presenter) redraw() {
	if p.o.Live != nil {
		line := ""
		if p.active && !p.paused && !p.statusOff {
			line = p.statusLine()
		}
		p.o.Live(line, p.plan)
		return
	}
	if !p.o.TTY || !p.active || p.paused || p.statusOff || p.textOpen {
		return
	}
	if line := p.statusLine(); line != "" {
		io.WriteString(p.o.Err, "\r\x1b[K"+line)
		p.drawn = true
	}
}

// statusLine is the spinner, what is happening, elapsed time and the
// interrupt hint, then the newest line of a running command's output; ""
// when the terminal is too narrow for it.
func (p *Presenter) statusLine() string {
	avail := p.rawWidth() - 1
	elapsed := fmtElapsed(p.o.now().Sub(p.turnStart))
	hint := " (" + elapsed + " · " + p.o.InterruptHint + ")"
	if displayWidth(hint)+12 > avail {
		hint = " (" + elapsed + ")"
	}
	label := clip(p.activity(), avail-2-displayWidth(hint))
	used := 2 + displayWidth(label) + displayWidth(hint)
	if used > avail {
		return "" // too narrow to say anything useful
	}
	line := p.st.accent(spinner[p.frame%len(spinner)]) + " " + label + p.st.dim(hint)
	if tail := p.runningTail(); tail != "" && avail-used > 12 {
		line += p.st.dim("  │ " + clip(tail, avail-used-4))
	}
	return line
}

// activity names what the agent is doing right now.
func (p *Presenter) activity() string {
	var running []*call
	for _, c := range p.calls {
		if !hiddenTools[c.name] {
			running = append(running, c)
		}
	}
	sort.Slice(running, func(i, j int) bool { return running[i].start.Before(running[j].start) })
	// Name the one real action; lookups running beside it are just "exploring".
	var acting []*call
	for _, c := range running {
		if !exploreTools[c.name] {
			acting = append(acting, c)
		}
	}
	switch {
	case len(acting) == 1:
		return taskTag(acting[0].task) + describeRunning(acting[0])
	case len(acting) > 1:
		return fmt.Sprintf("Running %d tools", len(acting))
	case len(running) > 0 || len(p.groups) > 0:
		return "Exploring"
	}
	return "Thinking"
}

func describeRunning(c *call) string {
	switch {
	case c.name == "bash":
		cmd := strings.SplitN(argString(c.args, "command", "cmd"), "\n", 2)[0]
		return "Running " + cmd
	case exploreTools[c.name]:
		return "Exploring"
	case isEditTool(c.name):
		return "Editing " + argString(c.args, "path", "file", "filename", "filepath")
	case c.name == "todo_write":
		return "Planning"
	}
	return "Calling " + c.name
}

func (p *Presenter) runningTail() string {
	var newest *call
	for _, c := range p.calls {
		if c.name == "bash" && (newest == nil || c.start.After(newest.start)) {
			newest = c
		}
	}
	if newest == nil {
		return ""
	}
	if t := strings.TrimSpace(clean(newest.partial)); t != "" {
		return t
	}
	return newest.tail
}
