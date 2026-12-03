package ui

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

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
	now  func() time.Time
}

// A nil *Presenter is a valid "no UI": every method is a no-op.
//
// Presenter turns agent events and streamed text into terminal cells. It is
// safe for concurrent use (parallel tool calls and DAG workers emit at once).
type Presenter struct {
	o  Options
	st style
	mu sync.Mutex

	calls  map[string]*call         // in-flight tool calls by call id
	groups map[string][]exploreItem // open Explored batch per task
	cells  map[int]string           // full expansion by cell id
	nextID int
	hidden bool // some printed cell was collapsed (→ footer hint)

	// streamed assistant text
	textOpen    bool
	atLineStart bool
	pendingNL   int
	wroteText   bool // the current message has visible text

	// status line
	turnStart time.Time
	active    bool
	paused    bool
	drawn     bool
	frame     int
	stop      chan struct{}
	tools     int // tool calls finished this turn
}

// New builds a Presenter.
func New(o Options) *Presenter {
	if o.now == nil {
		o.now = time.Now
	}
	return &Presenter{o: o, st: style{color: o.Color}, calls: map[string]*call{},
		groups: map[string][]exploreItem{}, cells: map[int]string{}}
}

func (p *Presenter) width() int {
	w := 100
	if p.o.Width != nil {
		if n := p.o.Width(); n > 0 {
			w = n
		}
	}
	return max(w, 40)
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

// LastCell is the highest cell id printed so far (0 = none).
func (p *Presenter) LastCell() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.nextID
}

// Emit is the event sink: tool start/output/end, DAG task and skill events.
func (p *Presenter) Emit(e event.Event) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	switch e.Kind {
	case "tool":
		if e.Tool == nil {
			return
		}
		p.calls[e.Tool.CallID] = &call{id: e.Tool.CallID, name: e.Tool.Name, task: e.TaskID,
			args: parseArgs(e.Tool.Args), rawArgs: e.Tool.Args, start: p.o.now()}
		p.redraw()
	case "toolout":
		if e.Tool == nil {
			return
		}
		if c := p.calls[e.Tool.CallID]; c != nil {
			c.partial += e.Tool.Output
			if i := strings.LastIndexByte(c.partial, '\n'); i >= 0 {
				done := strings.TrimRight(c.partial[:i], "\n")
				if j := strings.LastIndexByte(done, '\n'); j >= 0 {
					done = done[j+1:]
				}
				if t := strings.TrimSpace(clean(done)); t != "" {
					c.tail = t
				}
				c.partial = c.partial[i+1:]
			}
		}
	case "toolres":
		if e.Tool == nil {
			return
		}
		c := p.calls[e.Tool.CallID]
		delete(p.calls, e.Tool.CallID)
		if c == nil {
			c = &call{id: e.Tool.CallID, name: e.Tool.Name, task: e.TaskID, args: map[string]any{}}
		}
		p.finish(c, e.Tool)
	case "task":
		p.flushGroup(e.TaskID)
		switch e.Text {
		case "start":
			p.printLines(p.st.dim(fmt.Sprintf("▶ %s (%s)", e.TaskID, e.Model)))
		case "done":
			p.printLines(p.st.dim(fmt.Sprintf("✓ %s · %d tok · $%.4f", e.TaskID, e.Tokens, e.Cost)))
		default:
			p.printLines(p.st.dim("· " + e.TaskID + ": " + clip(clean(e.Text), p.width()-6)))
		}
	case "skill_load", "skill_read":
		p.printLines(p.st.dim("✓ " + clip(clean(e.Text), p.width()-4)))
	}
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
	w := p.width() - len(taskTag(c.task))
	var o cellOut
	switch {
	case c.name == "bash":
		o = renderRan(p.st, c, d, w, p.o.Verbose)
	case c.name == "todo_write" && !d.Err:
		o = renderPlan(p.st, c, w)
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
	pre := o.preview
	if o.truncated && !p.o.Verbose && len(pre) > 0 {
		pre = append([]string{}, pre...)
		last := len(pre) - 1
		pre[last] += p.st.dim(fmt.Sprintf("  #%d", id))
		p.hidden = true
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
	p.emitCell(task, renderExplored(p.st, items, p.width()-len(taskTag(task)), p.o.Verbose))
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
// keeping the status line below them.
func (p *Presenter) printLines(ls ...string) {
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
	if !p.o.TTY {
		if !p.textOpen {
			p.flushAll()
			p.textOpen = true
		}
		_, err := p.o.Out.Write(b)
		return len(b), err
	}
	if !p.textOpen {
		p.flushAll()
		p.clearStatus()
		p.textOpen, p.atLineStart, p.pendingNL, p.wroteText = true, true, 0, false
	}
	var sb strings.Builder
	for _, r := range string(b) {
		if r == '\n' {
			if p.wroteText {
				p.pendingNL++
			}
			continue
		}
		if r == '\r' {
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
			p.atLineStart = false
		}
		sb.WriteRune(r)
		p.wroteText = true
	}
	_, err := io.WriteString(p.o.Out, sb.String())
	return len(b), err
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
	p.turnStart, p.active, p.tools, p.hidden = p.o.now(), true, 0, false
	p.paused = false // a turn that ended inside a prompt must not stay paused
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
	p.flushAll()
	p.closeText()
	p.clearStatus()
	p.active = false
	if p.stop != nil {
		close(p.stop)
		p.stop = nil
	}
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

// Flush prints any pending Explored batch (end of a replayed trace).
func (p *Presenter) Flush() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.flushAll()
	p.closeText()
}

// Pause hides the status line for an interactive prompt; Resume restores it.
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
}

func (p *Presenter) Resume() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.paused = false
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
	if p.drawn {
		io.WriteString(p.o.Err, "\r\x1b[K")
		p.drawn = false
	}
}

// redraw repaints the status line in place: spinner, what is happening now,
// elapsed time and the interrupt hint, then the newest line of a running
// command's output. Never while text is mid-stream or a prompt is open.
func (p *Presenter) redraw() {
	if !p.o.TTY || !p.active || p.paused || p.textOpen {
		return
	}
	label := p.activity()
	elapsed := fmtElapsed(p.o.now().Sub(p.turnStart))
	line := p.st.accent(spinner[p.frame%len(spinner)]) + " " + label + p.st.dim(" ("+elapsed+" · ctrl+c to interrupt)")
	plainLen := len([]rune(label)) + len(elapsed) + 26
	if tail := p.runningTail(); tail != "" && p.width()-plainLen > 12 {
		line += p.st.dim("  │ " + clip(tail, p.width()-plainLen-5))
	}
	if !p.st.color {
		line = clip(ansiRe.ReplaceAllString(line, ""), p.width()-1)
	}
	io.WriteString(p.o.Err, "\r\x1b[K"+line)
	p.drawn = true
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
	w := p.width() / 2
	// Name the one real action; lookups running beside it are just "exploring".
	var acting []*call
	for _, c := range running {
		if !exploreTools[c.name] {
			acting = append(acting, c)
		}
	}
	switch {
	case len(acting) == 1:
		return clip(taskTag(acting[0].task)+describeRunning(acting[0]), w)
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
