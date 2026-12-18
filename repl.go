package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/imhassla/open-agent/internal/agent"
	"github.com/imhassla/open-agent/internal/event"
	"github.com/imhassla/open-agent/internal/lineedit"
	"github.com/imhassla/open-agent/internal/llm"
	"github.com/imhassla/open-agent/internal/orchestrator"
	"github.com/imhassla/open-agent/internal/skills"
	"github.com/imhassla/open-agent/internal/telemetry"
	"github.com/imhassla/open-agent/internal/tools"
	"github.com/imhassla/open-agent/internal/ui"
)

// session is the unified interactive loop (#18): ONE persistent conversation, where
// each turn is auto-routed by intent (ask / code-edit / orchestrate) — or forced by a
// pin. It owns the canonical transcript and spins up an EPHEMERAL role-appropriate
// worker per turn (so each turn gets its tuned system prompt + the #17-picked model),
// seeding it from the transcript and folding the result back.
type session struct {
	deps   *orchestrator.Deps
	opts   options
	lines  <-chan inputLine // single-owner stdin pump (see startInputPump)
	render *ui.Presenter    // terminal UI: cells, status line, /show expansions
	// lastModel is the model of the turn's last worker (footer).
	lastModel string
	color     bool          // ANSI dim on the prompt/announce lines (TTY + NO_COLOR unset)
	history   []llm.Message // user/assistant pairs (summary-fold)
	// carry is the FULL transcript (tool calls + results) of the last turn when
	// it was cut short (step/cost cap, error, Ctrl-C); the next turn of the same
	// role continues from it instead of from the folded dialog, so it does not
	// re-read every file. A full rewind restores the checkpoint's carry.
	carry       []llm.Message
	carryRole   orchestrator.Role
	carryReason string            // why the carried turn stopped (agent.ContinuationNoteFor)
	goal        string            // the request a run of "continue" turns is working on (see converseRound)
	carryModel  string            // the model the carried turn ran on (continuing keeps it: see converseRound)
	idleRounds  int               // nolim: unproductive auto rounds in a row (see shouldAutoContinue)
	pin         orchestrator.Role // "" = auto-classify each turn; else force this role
	manual      bool              // manual-first plan-approval gate (orchestrate turns)
	model       string            // model override ("" = #17 router / family default)
	tokens      int
	cost        float64
	lastRun     string

	cpStore     *checkpointStore // shadow-git working-tree snapshots (nil until runSession inits it)
	checkpoints []checkpoint     // per-turn snapshots, for /rewind

	// pending holds lines typed while a turn was running that an approval
	// prompt drained (holdTypeahead): they are the user's next requests, not
	// answers to a prompt they had not seen yet. The prompt loop runs them first.
	pending []inputLine

	tty    *ttyInput        // interactive stdin owner (nil for piped input)
	editor *lineedit.Editor // the prompt's line editor (nil for piped input)
	images []lineedit.Image // images attached to the request being handled

	intMu      sync.Mutex
	cancelTurn context.CancelFunc // the running turn's cancel (nil when idle)
	canceledAt time.Time          // when Ctrl-C canceled the running turn
	idleIntAt  time.Time          // last Ctrl-C at the idle prompt
	busy       bool               // a submitted line is being handled (not waiting at the prompt)
	preCancel  bool               // Ctrl-C while busy before the turn's context existed
	busyFlag   atomic.Bool        // busy, readable without intMu
	live       *live              // the pinned input pane (nil: classic prompt)

	lastCode                editProgress // last interactive code request, including automatic continuations
	turnNote                string
	warmModel, warmProvider string            // in-memory cache hint for successive code workers
	traceID                 string            // run id of this session's events.jsonl trace
	lastRole                orchestrator.Role // role of the last conversational turn ("continue" resumes it)
	orchestrating           atomic.Bool       // an orchestrated run is in progress (its cost is traced in its own run)

	// Spend of /ask side questions answered while a turn ran: added to
	// tokens/cost at the prompt, so a running chain's cost cap ignores it.
	sideMu     sync.Mutex
	sideTokens int
	sideCost   float64
	sideCtx    context.Context
	sideCancel context.CancelFunc
	sideActive int
	sideDone   chan struct{}
}

// dim wraps s with the ANSI dim sequence only when color is enabled (interactive
// TTY, NO_COLOR unset), so piped/non-TTY output stays clean.
func (s *session) dim(text string) string {
	if s.color {
		return "\x1b[2m" + text + "\x1b[0m"
	}
	return text
}

// inputLine is one line read by the stdin pump (ReadString keeps the trailing "\n";
// callers TrimSpace). err is set (and the channel then closed) on EOF/read error.
type inputLine struct {
	text   string
	err    error
	pasted int       // lines merged into this input (coalescePaste); 0/1 = typed
	edited bool      // came from the line editor (complete as submitted)
	at     time.Time // when the pump read it (coalescePaste measures gaps on arrival)
}

// holdTypeahead moves lines the user typed while the turn was running out of
// the input pump before a prompt reads its answer. Without it the first such
// line ("and add tests too") became the answer to the next "apply this
// edit?" prompt — anything but "a"/Enter REJECTS — so typing ahead silently
// rejected the agent's edits and stopped the work, and the line was lost.
func (s *session) holdTypeahead() {
	for {
		select {
		case in, ok := <-s.lines:
			if !ok {
				return
			}
			s.pending = append(s.pending, in)
			if in.err != nil {
				return
			}
			if t := strings.TrimSpace(in.text); t != "" {
				fmt.Fprintf(os.Stderr, "%s\n", s.dim("(kept for after this turn: "+truncate(t, 60)+")"))
			}
		case <-time.After(30 * time.Millisecond):
			return
		}
	}
}

// nextLine is the prompt loop's read: held type-ahead first, then the pump.
func (s *session) nextLine() (inputLine, bool) {
	if len(s.pending) > 0 {
		in := s.pending[0]
		s.pending = s.pending[1:]
		if in.err == nil {
			fmt.Fprintln(os.Stderr, strings.TrimSpace(in.text))
		}
		return in, true
	}
	in, ok := <-s.lines
	return in, ok
}

// visionFallback is used for a turn with images when the routed model has no
// image input.
const visionFallback = llm.OpenAILuna

// A fresh worker needs a vision model even when the only images are in carry.
func (s *session) attachImages(w *agent.Agent, round int, continuing bool) {
	carried := continuing && slices.ContainsFunc(s.carry, func(msg llm.Message) bool {
		return len(msg.Images) > 0
	})
	// Automatic rounds already have the pasted images on the original
	// message unless compaction dropped it. A manual follow-up can add more.
	if round == 0 || !carried {
		for _, img := range s.images {
			w.Attach = append(w.Attach, llm.ImagePart{MIME: img.MIME, Data: img.Data})
		}
	}
	if !carried && len(w.Attach) == 0 {
		return
	}
	if !llm.SupportsImages(w.Model) {
		s.render.Printf("%s", s.dim(fmt.Sprintf("(%s does not take images — using %s for this turn)", w.Model, visionFallback)))
		w.Model = visionFallback
	}
}

// errIdleInterrupt marks a Ctrl-C at the editor's empty prompt (handled).
var errIdleInterrupt = errors.New("idle interrupt")

// editInput reads the next request with the line editor: type-ahead from
// the last turn first, then an edited line. Ctrl-C on an empty line explains
// how to quit, twice within 2s quits.
func (s *session) editInput() (inputLine, bool) {
	// Bytes typed right after the last Enter (still in the editor) came
	// before anything typed in cooked mode during the turn: run them first.
	if !s.editor.HasPending() {
		s.drainLines()
		if len(s.pending) > 0 {
			in, ok := s.nextLine()
			if ok && in.err == nil && s.editor.History != nil && strings.TrimSpace(in.text) != "" {
				s.editor.History.Add(strings.TrimSpace(in.text)) // ↑ finds type-ahead too
			}
			return in, ok
		}
	}
	fmt.Fprintf(os.Stderr, "\n%s\n", s.dim(statusLine(s.deps, s.pin, s.manual, s.model, s.tokens, s.cost)))
	s.tty.editing.Store(true)
	res, err := s.editor.ReadLine("")
	s.tty.editing.Store(false)
	switch {
	case errors.Is(err, lineedit.ErrInterrupt):
		if time.Since(s.idleIntAt) < 2*time.Second {
			return inputLine{err: io.EOF}, true
		}
		s.idleIntAt = time.Now()
		fmt.Fprintln(os.Stderr, s.dim("(Ctrl-C again to quit, or /exit)"))
		return inputLine{err: errIdleInterrupt}, true
	case err != nil:
		return inputLine{err: err}, true
	}
	s.images = res.Images
	in := inputLine{text: res.Text, at: time.Now()}
	if res.Pastes > 0 || strings.Contains(res.Text, "\n") {
		in.pasted = 2 // not a slash command, already complete (no "press Enter")
		in.edited = true
	}
	return in, true
}

// drainLines moves lines typed during the last turn (cooked mode) into
// pending without waiting for a prompt.
func (s *session) drainLines() {
	for {
		select {
		case in, ok := <-s.lines:
			if !ok {
				return
			}
			s.pending = append(s.pending, in)
			if in.err != nil {
				return
			}
		case <-time.After(30 * time.Millisecond):
			return
		}
	}
}

// setBusy marks the session as handling a submitted line (true) or waiting at
// the prompt (false); a new line starts with no Ctrl-C pending.
func (s *session) setBusy(b bool) {
	s.intMu.Lock()
	s.busy = b
	s.busyFlag.Store(b)
	if b {
		s.canceledAt, s.preCancel = time.Time{}, false
	}
	s.intMu.Unlock()
}

// quit ends the process from the signal goroutine. MCP servers run in their
// own process group (they must survive the terminal's Ctrl-C), so they are
// closed here rather than left to notice stdin EOF — a wrapper script that
// ignores EOF would be orphaned.
func (s *session) quit() {
	s.closeLive()
	lineedit.Restore()
	if s.traceID != "" {
		fmt.Fprintf(os.Stderr, "%s\n", s.dim("trace: open-agent show "+s.traceID))
	}
	done := make(chan struct{})
	go func() {
		for _, cl := range s.deps.MCP {
			cl.Close()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	os.Exit(130)
}

// turnContext returns the context for one turn, canceled by Ctrl-C (see
// handleInterrupts), and the func that ends the turn.
func (s *session) turnContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	s.intMu.Lock()
	s.cancelTurn = cancel
	if s.preCancel {
		// Ctrl-C landed after Enter but before the turn began (checkpoint
		// snapshot, intent routing): it was meant for this turn.
		s.preCancel = false
		cancel()
	}
	s.intMu.Unlock()
	return ctx, func() {
		s.intMu.Lock()
		s.cancelTurn = nil
		s.intMu.Unlock()
		cancel()
	}
}

// handleInterrupts owns SIGINT for the whole session. During a turn Ctrl-C
// cancels it; if the turn is still running 3s after that (a tool that ignores
// cancellation), another Ctrl-C quits. At the idle prompt the first Ctrl-C
// only explains how to quit and a second within 2s quits — before, a Ctrl-C
// that landed just after the turn it was meant for had already ended (users
// press it repeatedly) killed the whole session.
func (s *session) handleInterrupts() {
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-term // killed or the terminal closed: leave the tty usable
		s.closeLive()
		lineedit.Restore()
		os.Exit(143)
	}()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	go func() {
		for range ch {
			s.interrupt()
		}
	}()
}

// interrupt is one Ctrl-C (the signal, or the key/Esc in a live session).
func (s *session) interrupt() {
	now := time.Now()
	s.intMu.Lock()
	defer s.intMu.Unlock()
	switch {
	case (s.cancelTurn != nil || s.busy) && s.canceledAt.IsZero():
		s.canceledAt = now
		if s.cancelTurn != nil {
			s.cancelTurn()
		} else {
			s.preCancel = true
		}
	case s.cancelTurn != nil || s.busy:
		if now.Sub(s.canceledAt) > 3*time.Second {
			fmt.Fprintln(os.Stderr, "\n(the turn did not stop — quitting)")
			s.quit()
		}
		// else: still stopping — the first Ctrl-C is being handled
	case now.Sub(s.idleIntAt) < 2*time.Second:
		fmt.Fprintln(os.Stderr, "\nbye")
		s.quit()
	case s.live != nil:
		s.idleIntAt = now
		fmt.Fprintln(os.Stderr, s.dim("(Ctrl-C again to quit, or /exit)"))
	default:
		s.idleIntAt = now
		fmt.Fprint(os.Stderr, "\n"+s.dim("(Ctrl-C again to quit, or /exit)")+"\n› ")
	}
}

// isBusy reports whether a submitted line is being handled. Lock-free: the
// live pane asks while drawing, which interrupt (holding intMu) can wait on.
func (s *session) isBusy() bool { return s.busyFlag.Load() }

// startInputPump launches the SINGLE goroutine that owns os.Stdin, emitting one
// inputLine per line and closing the channel after the first error/EOF. Every reader
// (the main prompt loop and the plan/edit approval prompts) consumes from this one
// channel — so there is never a second goroutine blocked on stdin. That is what makes
// a ctx-canceled (Ctrl-C) approval read safe: it just stops selecting on the channel;
// no orphaned reader survives to steal bytes from the next prompt.
func startInputPump() <-chan inputLine {
	raw := make(chan inputLine, 256)
	go func() {
		r := bufio.NewReader(os.Stdin)
		for {
			text, err := r.ReadString('\n')
			raw <- inputLine{text: text, err: err, at: time.Now()}
			if err != nil {
				close(raw)
				return
			}
		}
	}()
	if !stdinIsTTY() {
		return raw // piped input is line-oriented by design: one line, one request
	}
	return coalescePaste(raw, pasteGap)
}

// pasteGap: lines arriving closer together than this are one paste. A person
// cannot press Enter twice within it; a terminal paste delivers every line at
// once.
const pasteGap = 25 * time.Millisecond

// coalescePaste merges lines that ARRIVED within gap of each other into ONE
// input. Without it a pasted multi-line block (a stack trace, a spec) became
// one request PER LINE: each ran as its own turn after the current one
// finished, re-entering the work again and again — which looked like the agent
// looping on its own.
//
// Gaps are measured on arrival (inputLine.at), not on read: lines typed one
// by one while a turn runs queue up and are read back-to-back afterwards, yet
// stay separate requests. A paste that starts with "/" (a path, an error line
// like "/usr/bin/env: …") is still one paste; the prompt loop only treats a
// single typed line as a slash command.
func coalescePaste(raw <-chan inputLine, gap time.Duration) <-chan inputLine {
	out := make(chan inputLine)
	go func() {
		defer close(out)
		var held *inputLine // read from raw but not part of the current input
		for {
			var in inputLine
			if held != nil {
				in, held = *held, nil
			} else {
				var ok bool
				if in, ok = <-raw; !ok {
					return
				}
			}
			if in.err != nil {
				out <- in
				return
			}
			merged, last := in, in
			merged.pasted = 1
			for {
				wait := time.Until(last.at.Add(gap))
				if wait < 0 {
					wait = 0
				}
				var nx inputLine
				var ok bool
				select {
				case nx, ok = <-raw:
				case <-time.After(wait):
				}
				if !ok {
					break // gap elapsed, or raw closed (its EOF is read next round)
				}
				if nx.at.Sub(last.at) >= gap {
					held = &nx
					break
				}
				merged.text += nx.text
				merged.pasted++
				last = nx
				if nx.err != nil {
					merged.err = nil
					out <- merged
					out <- inputLine{err: nx.err}
					return
				}
			}
			out <- merged
		}
	}()
	return out
}

// runSession enters the unified session. pin pre-selects a role (legacy `code`/
// `ask` without a prompt); "" means auto-classify. seed, if non-empty, is
// processed as the first turn (prose typed as `open-agent <prose>`).
func runSession(deps *orchestrator.Deps, opts options, seed string, pin orchestrator.Role) {
	// --resume is `do`-only; a session always plans the typed goal fresh.
	opts.resume = ""
	s := &session{
		deps: deps, opts: opts,
		render: newPresenter(opts, "/show <#>"), color: colorEnabled(),
		// Manual gate only when stdin is interactive — a non-TTY (piped/CI) session
		// would EOF the [y/n/a] prompt and silently reject everything.
		pin: pin, manual: !opts.auto && stdinIsTTY(), model: opts.model,
	}
	// An interactive terminal gets the line editor (cursor keys, history,
	// paste chips, Ctrl-V images); piped input keeps the plain line pump.
	if liveEnabled() && s.startLive() == nil {
		// The pinned pane: input stays open during turns (see live.go).
		defer s.closeLive()
	} else if stdinIsTTY() && isTerminal(os.Stderr) && os.Getenv("OPEN_AGENT_PLAIN_INPUT") == "" {
		s.tty = startTTYInput()
		s.lines = coalescePaste(s.tty.lines, pasteGap)
		s.editor = newEditor(s.tty, s.color)
	} else {
		s.lines = startInputPump()
	}
	// The session's renderer must be live BEFORE the first worker is built (BuildWorker
	// captures deps.Emit); orchestrate turns swap in a JSONL-teeing bus for the run.
	deps.Emit = s.render
	// Every session leaves a trace, like one-shot runs: the tool calls, results
	// and loop-guard events of a misbehaving long session are otherwise gone
	// when it ends. `open-agent show <id>` replays it.
	if id, dir := ensureRunDir(newRunID("session")); dir != "" {
		if meta, err := json.Marshal(runMeta{Goal: "interactive session", Kind: "session"}); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0o644)
		}
		trace := event.StampRunID(id, event.JSONLSink(filepath.Join(dir, "events.jsonl")))
		deps.Emit = event.NewBus(func(e event.Event) {
			if s.orchestrating.Load() {
				// An orchestrated run keeps its own trace and books its spend
				// there; the session trace records its cells (so `show` numbers
				// them like the live /show) but not its cost a second time.
				e.Cost = 0
			}
			trace(e)
		}, s.render.Emit)
		s.traceID = id
	}

	// --continue resumes the previous dialog: the transcript and running spend are
	// restored from ./.open-agent/session.json in the CURRENT directory (written
	// after every turn) — so it resumes THIS project's dialog. Copy the project
	// dir (or its .open-agent/) to another machine to continue there.
	if opts.cont {
		if st, ok := loadSession(); ok {
			s.history = st.History
			s.tokens, s.cost = st.Tokens, st.Cost
			s.carry, s.carryRole, s.carryReason, s.goal, s.carryModel = st.Carry, orchestrator.Role(st.CarryRole), st.CarryReason, st.Goal, st.CarryModel
			s.restoreSettings(st.Settings, pin)
			fmt.Fprintf(os.Stderr, "continuing previous session (%d exchange(s), ~$%.4f so far)\n", len(st.History)/2, st.Cost)
		} else {
			fmt.Fprintln(os.Stderr, "--continue: no previous session found; starting fresh")
		}
	}

	s.reconcileSkillMounts()

	// Checkpoints: a shadow-git snapshot store so /rewind can undo the code AND
	// conversation to before any turn without touching the user's git. Best-effort
	// — a disabled store just makes /rewind explain why.
	sweepOldCheckpoints(14*24*time.Hour, time.Now())
	s.cpStore = newCheckpointStore()
	s.snapshotBaseline()
	s.handleInterrupts()

	// Chrome (banner, status prompt, announce, bye) goes to STDERR so stdout carries
	// only the answer — a piped `open-agent "<prose>"` is then a clean one-shot.
	fmt.Fprintf(os.Stderr, "open-agent — interactive session (family: %s, router: %s)\n", deps.Family, onOff(deps.Routing))
	fmt.Fprintln(os.Stderr, "Type a task for the code agent. /ask <q> side question · /research <q> · /help · /exit (or Ctrl-D)")

	if strings.TrimSpace(seed) != "" {
		s.setBusy(true)
		s.checkpointTurn()
		s.turn(seed)
	}
	for {
		s.setBusy(false)
		s.collectSideSpend()
		if s.live != nil {
			// After busy is off, so nothing typed from here on becomes a
			// steer: messages no turn read (sent during a slash command, or
			// after the agent's last step) run next as their own requests.
			s.live.unreadSteer()
		}
		s.images = nil
		var in inputLine
		var ok bool
		if s.live != nil {
			s.live.setFooter(statusLine(deps, s.pin, s.manual, s.model, s.tokens, s.cost))
			r := s.live.next()
			// A side answer may have arrived while we waited for input.
			// Include it before /cost, exit or the next turn's budget starts.
			s.collectSideSpend()
			ok = true
			in = inputLine{text: r.res.Text, err: r.err, edited: true, at: time.Now()}
			if r.err == nil {
				s.images = r.res.Images
				if r.res.Pastes > 0 || strings.Contains(r.res.Text, "\n") {
					in.pasted = 2
				}
				if !r.echoed && strings.TrimSpace(r.res.Text) != "" {
					s.live.echo(r.res.Display)
				}
			}
		} else if s.editor != nil {
			in, ok = s.editInput()
			if ok && in.err == errIdleInterrupt {
				continue
			}
		} else {
			fmt.Fprintf(os.Stderr, "\n%s\n› ", s.dim(statusLine(deps, s.pin, s.manual, s.model, s.tokens, s.cost)))
			in, ok = s.nextLine()
		}
		if !ok || in.err != nil { // EOF / Ctrl-D / read error → end the session
			s.stopSideAsks()
			fmt.Println()
			break
		}
		if in.pasted > 1 && !in.edited {
			// A paste never submits by itself: its last line is often still
			// in the terminal's line editor (copied without a trailing
			// newline) and would otherwise arrive later as a separate request.
			// The next Enter completes and sends it.
			fmt.Fprint(os.Stderr, s.dim(fmt.Sprintf("(pasted %d lines — press Enter to send)", in.pasted)))
			if nx, ok := s.nextLine(); ok && nx.err == nil {
				in.text += nx.text
			}
			fmt.Fprintln(os.Stderr)
		}
		line := strings.TrimSpace(in.text)
		if line == "" {
			continue
		}
		s.setBusy(true)
		if strings.HasPrefix(line, "/") && in.pasted <= 1 {
			if s.slash(line) {
				break
			}
			switch strings.Fields(line)[0] {
			case "/auto", "/manual", "/route", "/model", "/family", "/code", "/verbose":
				s.saveSessionMetadata()
			}
			continue
		}
		s.checkpointTurn()
		s.turn(line)
	}
	s.closeLive()
	fmt.Fprintf(os.Stderr, "\nbye — session used %d tokens (~$%.4f)\n", s.tokens, s.cost)
	if s.traceID != "" {
		fmt.Fprintf(os.Stderr, "%s\n", s.dim("trace: open-agent show "+s.traceID))
	}
}

// foldHistory appends a turn's exchange and bounds the transcript: when it exceeds a
// character budget the oldest exchanges are SUMMARIZED into a compact leading note
// (compactHistory) rather than dropped, so a long dialog keeps its early context while
// the full history isn't re-sent (and re-billed) to every ephemeral worker.
const historyBudget = 48000 // ~12k tokens of transcript; well under any model's window

func (s *session) foldHistory(user, assistant string, spent float64, skillContext ...llm.Message) {
	s.history = append(s.history, llm.Message{Role: "user", Content: user})
	s.history = append(s.history, skillContext...)
	s.history = append(s.history, llm.Message{Role: "assistant", Content: assistant})
	// Replace cumulative reminders before budgeting, so old copies cannot force
	// early compaction of instruction bodies and conversation turns.
	s.history = agent.WithSkillReminder(s.history, agent.WorkflowContext(s.history))
	if historyChars(s.history) > historyBudget {
		// Never start another paid call after the message has spent its
		// allowance. Keep the latest turns with the local fallback.
		if cap := s.messageCap(); cap > 0 && spent >= cap {
			s.dropOldestToBudget()
		} else {
			s.compactHistory()
		}
	}
	s.reconcileSkillMounts()
	// Persist after every turn so the dialog survives a restart/update and can be
	// resumed with --continue. Best-effort: a write failure never breaks the turn.
	_ = saveSession(s)
}

// Reconciliation belongs to the session owner, never an ephemeral worker.
func (s *session) reconcileSkillMounts() {
	if err := agent.ReconcileSkillHistory(s.history); err != nil {
		fmt.Fprintf(os.Stderr, "skills: %s\n", skills.TerminalText(err.Error()))
	}
}

func historyChars(h []llm.Message) int {
	n := 0
	for _, m := range h {
		n += len(m.Content)
	}
	return n
}

// compactHistory keeps the most recent exchanges and SUMMARIZES the older prefix
// into a single leading note (chaining any prior summary), so a long dialog
// keeps its early context instead of dropping it. Best-effort: if the cheap
// summarizer fails or returns nothing, it falls back to the old drop behavior so
// a turn never wedges on a failing model.
func (s *session) compactHistory() {
	reminder := agent.WorkflowContext(s.history)
	if reminder != "" {
		s.history = agent.WithSkillReminder(s.history, "")
		defer func() {
			s.history = agent.WithSkillReminder(trimTranscript(s.history, historyBudget-len(reminder)), reminder)
		}()
	}
	// If dropping reloadable bodies suffices, keep every conversation turn
	// verbatim and avoid sending the older exchanges to the summarizer.
	limit := historyBudget - len(reminder)
	conversation := 0
	for _, m := range s.history {
		if m.Name != "skill_context" {
			conversation += len(m.Content)
		}
	}
	if conversation <= limit || len(s.history) <= 2 {
		s.history = trimTranscript(s.history, limit)
		return
	}
	const summaryHeader = "[Summary of earlier conversation]\n"
	// Split at a complete turn before summarizing. Otherwise the reply to
	// the last summarized question can fall outside both the summary and
	// the retained tail.
	// Count up to six conversational messages. Reloadable skill bodies
	// can be trimmed separately and must not displace the latest request.
	cut, remaining, messages := len(s.history), limit, 6
	for i := len(s.history) - 1; i > 0 && messages > 0; i-- {
		m := s.history[i]
		if m.Name == "skill_context" {
			continue
		}
		remaining -= len(m.Content)
		if remaining < 0 {
			if cut == len(s.history) && reminder == "" {
				// Even the latest turn alone overflows. Keep its boundaries
				// in ordinary chat. Active workflows still need the summary
				// so rejected oversized input cannot crowd out continuation.
				s.history = trimTranscript(s.history, limit)
				return
			}
			break
		}
		messages--
		if m.Role == "user" && m.Name == "" {
			// The last exchange fits, but even the summary header would
			// crowd it out. The summary would be discarded immediately.
			if cut == len(s.history) && remaining <= len(summaryHeader) {
				s.history = trimTranscript(s.history, limit)
				return
			}
			cut = i
		}
	}
	if cut == len(s.history) && remaining >= 0 && messages > 0 {
		s.dropOldestToBudget()
		return
	}
	head, tail := s.history[:cut], s.history[cut:]

	summary, tokens, cost, err := s.summarize(head)
	// The API call happened regardless of the result — charge it always.
	s.tokens += tokens
	s.cost += cost
	if err != nil || strings.TrimSpace(summary) == "" {
		s.dropOldestToBudget() // best-effort fallback: never wedge on a bad model
		return
	}
	rebuilt := make([]llm.Message, 0, len(tail)+1)
	rebuilt = append(rebuilt, llm.Message{Role: "user", Content: summaryHeader + summary})
	rebuilt = append(rebuilt, tail...)
	// Use the same whole-turn trimming as the fallback. If the summary
	// crowds out the last exchange, the newer instructions take priority.
	s.history = trimTranscript(rebuilt, historyBudget)
	if len(s.history) == 0 && len(rebuilt[0].Content) <= historyBudget {
		// No complete turn fits. Retain the summary if possible.
		s.history = rebuilt[:1]
	}
}

// dropOldestToBudget trims oldest pairs until under budget — the pre-summarization
// behavior, used as the never-wedge fallback and for un-summarizable histories.
func (s *session) dropOldestToBudget() {
	reminder := agent.WorkflowContext(s.history)
	s.history = agent.WithSkillReminder(trimTranscript(agent.WithSkillReminder(s.history, ""), historyBudget-len(reminder)), reminder)
}

// Folded transcripts contain reference messages as well as user/answer pairs.
// Drop reloadable bodies first, then whole oldest turns; reserve the deterministic
// reminder instead of depending on the summarizer to retain invocation policy.
func trimTranscript(history []llm.Message, limit int) []llm.Message {
	for historyChars(history) > limit && len(history) > 0 {
		body := -1
		for i, m := range history {
			if m.Name == "skill_context" {
				body = i
				break
			}
		}
		if body >= 0 {
			history = append(history[:body], history[body+1:]...)
			continue
		}
		// Preserve both ends of a large paste and leave room for the
		// reply, including interruption notes.
		if len(history) == 2 && history[0].Role == "user" && history[1].Role == "assistant" {
			const requestGap = "\n[... middle of request omitted ...]\n"
			const replyGap = "\n[... middle of reply omitted ...]\n"
			if limit >= 2*(len(requestGap)+utf8.UTFMax) {
				request, reply := history[0].Content, history[1].Content
				reserve := min(len(reply), limit/2)
				if len(request)+len(replyGap) < limit {
					// A near-limit request may leave room for the gap but
					// only a few bytes of the interruption note. Reserve
					// 128 bytes per reply boundary, or the whole short reply.
					reserve = min(reserve, len(replyGap)+2*128)
				}
				history[0].Content = trimMiddle(request, limit-reserve, requestGap)
				history[1].Content = trimMiddle(reply, limit-len(history[0].Content), replyGap)
				return history
			}
		}
		start := 0
		if len(history) > 1 && strings.HasPrefix(history[0].Content, "[Summary") {
			start = 1
		}
		end := start + 1
		for end < len(history) && !(history[end].Role == "user" && history[end].Name == "") {
			end++
		}
		if start == 1 && end == len(history) {
			history = history[1:]
			continue
		}
		history = append(history[:start], history[end:]...)
	}
	return history
}

// trimMiddle keeps both boundaries within a byte budget larger than gap.
func trimMiddle(text string, limit int, gap string) string {
	if len(text) <= limit {
		return text
	}
	available := limit - len(gap)
	left, right := available/2, len(text)-(available-available/2)
	for left > 0 && !utf8.RuneStart(text[left]) {
		left--
	}
	for right < len(text) && !utf8.RuneStart(text[right]) {
		right++
	}
	return text[:left] + gap + text[right:]
}

// summarize compresses the given messages into a dense note via the cheap model
// (a one-shot, tool-free call — the session transcript is plain text pairs). A
// fresh bounded context is used so a per-turn Ctrl-C doesn't kill the summary.
// Returns the summary plus the (tokens, cost) spent — cost falls back to the
// per-token estimate when the provider omits it, so summary spend is never $0.
func (s *session) summarize(msgs []llm.Message) (summary string, tokens int, cost float64, err error) {
	var sb strings.Builder
	for _, m := range msgs {
		if strings.TrimSpace(m.Content) == "" {
			continue
		}
		fmt.Fprintf(&sb, "%s: %s\n", m.Role, m.Content)
	}
	if sb.Len() == 0 {
		return "", 0, 0, nil
	}
	model := s.deps.CheapModel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	resp, err := s.deps.Client.Chat(ctx, []llm.Message{
		{Role: "system", Content: agent.SummarizeSystemPrompt},
		{Role: "user", Content: sb.String()},
	}, llm.ChatOptions{Model: model, MaxTokens: 2048})
	if err != nil {
		return "", 0, 0, err
	}
	c := resp.Usage.Cost
	if c == 0 {
		c = llm.CostUSD(model, resp.Usage.PromptTokens, resp.Usage.CompletionTokens)
	}
	if resp.FinishReason == "length" {
		// Keep recent complete turns via compactHistory's bounded fallback.
		return "", resp.Usage.EffectiveTotal(), c, fmt.Errorf("session summary hit the output limit")
	}
	return agent.VisibleSummary(resp.Message.Content), resp.Usage.EffectiveTotal(), c, nil
}

// snapshotBaseline records the pre-session working-tree state as checkpoint 0,
// so /rewind can return even the user's uncommitted starting state.
func (s *session) snapshotBaseline() {
	if s.cpStore == nil || !s.cpStore.enabled {
		return
	}
	if sha, err := s.cpStore.snapshot("baseline"); err == nil {
		s.recordCheckpoint(0, sha, "baseline")
	}
}

func (s *session) recordCheckpoint(turn int, sha, label string) {
	s.checkpoints = append(s.checkpoints, checkpoint{
		turn: turn, sha: sha, label: label, tokens: s.tokens, cost: s.cost,
		history: cloneHistory(s.history), goal: s.goal, lastRole: s.lastRole,
		carry: cloneHistory(s.carry), carryRole: s.carryRole, carryReason: s.carryReason, carryModel: s.carryModel,
	})
}

// cloneHistory copies the transcript so a checkpoint's snapshot is immune to
// later foldHistory trimming/appends.
func cloneHistory(h []llm.Message) []llm.Message {
	if len(h) == 0 {
		return nil
	}
	return append([]llm.Message(nil), h...)
}

// checkpointTurn snapshots the tree + transcript position BEFORE a turn runs, so
// /rewind can undo that turn's file edits and conversation.
func (s *session) checkpointTurn() {
	if s.cpStore == nil || !s.cpStore.enabled {
		return
	}
	n := len(s.checkpoints)
	sha, err := s.cpStore.snapshot(fmt.Sprintf("before turn %d", n))
	if err != nil {
		return
	}
	// NOT front-trimmed: turn number must equal the slice index so /rewind <n>
	// maps to s.checkpoints[n].
	s.recordCheckpoint(n, sha, fmt.Sprintf("turn %d", n))
}

// rewind handles the /rewind command: list checkpoints, or restore to one.
// Usage: /rewind [N] [code|chat]. No N → list. N → restore both axes by default;
// "code" restores only files, "chat" only the conversation.
func (s *session) rewind(arg string) {
	if s.cpStore == nil || !s.cpStore.enabled {
		why := "checkpoints unavailable"
		if s.cpStore != nil && s.cpStore.why != "" {
			why = s.cpStore.why
		}
		fmt.Fprintln(os.Stderr, "/rewind:", why)
		return
	}
	fields := strings.Fields(arg)
	if len(fields) == 0 {
		if len(s.checkpoints) <= 1 {
			fmt.Println("no checkpoints yet — take a turn first")
			return
		}
		fmt.Println("checkpoints (rewind to BEFORE a turn with /rewind <n>):")
		for i := 1; i < len(s.checkpoints); i++ {
			cp := s.checkpoints[i]
			stat := s.cpStore.diffStatVsNow(cp.sha)
			if stat != "" {
				stat = " — since then: " + stat
			}
			fmt.Printf("  %d  before turn %d  (~$%.4f spent by then)%s\n", cp.turn, cp.turn, cp.cost, stat)
		}
		return
	}
	n, err := strconv.Atoi(fields[0])
	if err != nil || n < 0 || n >= len(s.checkpoints) {
		fmt.Fprintf(os.Stderr, "/rewind: no checkpoint %q (see /rewind for the list)\n", fields[0])
		return
	}
	axis := "both"
	if len(fields) > 1 {
		axis = strings.ToLower(fields[1])
	}
	if len(fields) > 2 || (axis != "code" && axis != "chat" && axis != "both") {
		fmt.Fprintln(os.Stderr, "usage: /rewind [N [code|chat|both]]")
		return
	}
	cp := s.checkpoints[n]

	if axis == "code" || axis == "both" {
		if err := s.cpStore.restore(cp.sha); err != nil {
			fmt.Fprintln(os.Stderr, "/rewind: file restore failed:", err)
			return
		}
	}
	if axis == "chat" || axis == "both" {
		// Restore the exact transcript snapshot — compaction-proof (a stored
		// length would be wrong after foldHistory trims the oldest pairs).
		s.history = cloneHistory(cp.history)
		s.goal, s.lastRole = cp.goal, cp.lastRole
		s.warmModel, s.warmProvider = "", ""
		// Spend is NOT rewound: the tokens were paid for whatever is undone.
	}
	if axis == "both" {
		s.carry = cloneHistory(cp.carry)
		s.carryRole, s.carryReason, s.carryModel = cp.carryRole, cp.carryReason, cp.carryModel
		// Both axes were undone. Release the discarded transcripts too.
		clear(s.checkpoints[n+1:])
		s.checkpoints = s.checkpoints[:n+1]
	} else {
		// Neither transcript is reliable when only files or dialog changed.
		// Keep the checkpoint list so the other axis can still be restored.
		s.dropCarry()
	}
	_ = saveSession(s)
	s.reconcileSkillMounts()
	switch axis {
	case "code":
		fmt.Fprintf(os.Stderr, "rewound FILES to before turn %d (conversation kept)\n", n)
	case "chat":
		fmt.Fprintf(os.Stderr, "rewound CONVERSATION to before turn %d (files kept)\n", n)
	default:
		fmt.Fprintf(os.Stderr, "rewound files + conversation to before turn %d\n", n)
	}
}

// traceUser records the user's message in the session trace (the UI ignores
// the event), so a replay shows what each run of tool calls was answering.
func (s *session) traceUser(line string) {
	if s.deps.Emit != nil {
		s.deps.Emit.Emit(event.Event{Kind: "user", Text: truncate(line, 500)})
	}
}

// restoreSettings re-applies the saved /command state on --continue. What
// this invocation states explicitly wins: a flag (-m, -f, --no-route, --auto)
// or a legacy role verb (`open-agent code`).
func (s *session) restoreSettings(st *sessionSettings, pin orchestrator.Role) {
	// A carried model is a cache hint. Explicit changes to the family
	// or routing policy must let the new routes choose the worker.
	if (s.opts.family != "" && (st == nil || st.Family != s.opts.family)) ||
		(s.opts.noRoute && (st == nil || !st.NoRoute)) {
		s.clearCarryModel()
	}
	if st == nil {
		return
	}
	if pin == "" {
		s.pin = orchestrator.Role(st.Pin)
	}
	if st.Auto {
		s.manual = false
	}
	if s.opts.model == "" && st.Model != "" {
		s.model = st.Model
	}
	if s.opts.family == "" && st.Family != "" && orchestrator.KnownFamily(orchestrator.Family(st.Family)) && orchestrator.Family(st.Family) != s.deps.Family {
		s.deps.UseFamily(orchestrator.Family(st.Family))
	}
	if !s.opts.noRoute && st.NoRoute {
		s.deps.Routing = false
	}
	if st.Verbose {
		s.render.SetVerbose(true)
	}
}

// /rewind restores the transcript but keeps current settings. Clear the
// previous routing hint in checkpoints as well as on this turn.
func (s *session) clearCarryModel() {
	s.carryModel = ""
	for i := range s.checkpoints {
		s.checkpoints[i].carryModel = ""
	}
}

// dropCarry forgets a cut-short turn's transcript (the next turn starts from
// the folded dialog).
func (s *session) dropCarry() { s.carry, s.carryRole, s.carryReason, s.carryModel = nil, "", "", "" }

// beginTurn starts the UI's turn (status line) and returns the func that ends
// it with this turn's spend in the footer.
func (s *session) beginTurn() func() {
	tok0, cost0 := s.tokens, s.cost
	s.lastModel, s.turnNote = "", ""
	s.render.BeginTurn()
	return func() {
		s.render.EndTurn(ui.Stats{Tokens: s.tokens - tok0, Cost: s.cost - cost0, Model: s.lastModel, Note: s.turnNote})
	}
}

// turn routes one user message: resolve intent (pin or classify) → converse (ask/code)
// or orchestrate. A per-turn Ctrl-C aborts just this turn.
func (s *session) turn(line string) {
	s.turnWithRole(line, "")
}

// A slash command can select a worker for this turn only. Keep the session
// pin intact while the worker runs and saves the dialog.
func (s *session) turnWithRole(line string, explicit orchestrator.Role) {
	s.traceUser(line)
	ctx, done := s.turnContext()
	defer done()
	if ctx.Err() != nil {
		s.render.Printf("%s", s.dim("(canceled before it started)"))
		return
	}
	defer s.beginTurn()()
	if explicit != "" {
		s.converse(ctx, explicit, line)
		return
	}
	// "continue" after a cut-short /research resumes the research, not a code turn.
	if len(s.carry) > 0 && s.carryRole != s.pin && reContinue.MatchString(line) {
		s.converse(ctx, s.carryRole, line)
		return
	}
	if s.pin != "" {
		s.converse(ctx, s.pin, line)
		return
	}
	// The previous turn was cut short: a follow-up ("continue", "and the
	// tests?", a correction) belongs to that worker with its context —
	// whatever a classifier would make of the short line on its own (it sent
	// "continue" to the planner, which had no context and failed). /do still
	// forces a planned run.
	if len(s.carry) > 0 {
		s.converse(ctx, s.carryRole, line)
		return
	}
	// A bare "continue" resumes whatever the last turn was doing.
	if reContinue.MatchString(line) {
		role := s.lastRole
		if role == "" {
			role = orchestrator.RoleCode
		}
		s.converse(ctx, role, line)
		return
	}
	intent, usage := orchestrator.ClassifyIntent(ctx, s.deps, line, s.history)
	s.tokens += usage.EffectiveTotal()
	s.cost += usage.Cost
	switch {
	case intent == orchestrator.IntentOrchestrate:
		s.orchestrate(ctx, line)
	case intent == orchestrator.IntentCodeEdit:
		s.converse(ctx, orchestrator.RoleCode, line)
	default:
		s.converse(ctx, orchestrator.RoleAsk, line)
	}
}

// reContinue matches a bare "continue" in English or Russian.
var reContinue = regexp.MustCompile(`(?i)^\s*(ok[,.]?\s*|ок[,.]?\s*|давай[,.]?\s*)?(continue|go on|keep going|resume|carry on|продолжай|продолжи|продолжить|продолжаем|дальше|давай дальше)\s*[.!]*\s*$`)

// converse runs a single conversational turn (ask or code-edit) on an ephemeral
// worker seeded from the transcript, then folds the exchange back into history.
func (s *session) converse(ctx context.Context, role orchestrator.Role, line string) {
	if role == orchestrator.RoleCode {
		s.lastCode = editProgress{}
		defer s.finishCodeTurn()
	}
	chainStart := s.cost
	s.idleRounds = 0
	// A loop, not recursion: a --auto-continue nolim chain may run hundreds
	// of rounds, and each recursive frame kept its round's worker alive.
	for round := 0; ; round++ {
		if !s.converseRound(ctx, role, line, round, chainStart) {
			if !s.offerMoreBudget(ctx, role, chainStart) {
				return
			}
			chainStart, s.idleRounds = s.cost, 0
		}
		line = autoContinueLine
	}
}

// finishCodeTurn records one summary per request. A live correction also
// emits a user event, so replay cannot infer boundaries from user lines.
func (s *session) finishCodeTurn() {
	p := s.lastCode
	if p.total.calls == 0 {
		return
	}
	if p.firstEditTool != "" {
		s.turnNote = fmt.Sprintf("first edit at step %d", p.beforeEdit.calls+1)
	}
	if s.deps.Emit != nil {
		s.deps.Emit.Emit(event.Event{Kind: "code_summary", Text: p.workerSummary()})
	}
}

// offerMoreBudget asks, when a code message stopped at its cost cap with its
// work carried, whether to go on with as much again; yes resumes it where it
// stopped. Only with the terminal's line editor (s.tty): piped input would
// answer it with the next request.
func (s *session) offerMoreBudget(ctx context.Context, role orchestrator.Role, chainStart float64) bool {
	limit := s.messageCap()
	spent := s.messageSpent(chainStart)
	if role != orchestrator.RoleCode || limit <= 0 || ctx.Err() != nil || s.tty == nil ||
		len(s.carry) == 0 || s.carryRole != role ||
		(s.carryReason != "max_cost" && spent < limit) {
		return false
	}
	s.render.Pause()
	defer s.render.Resume()
	answers, done := s.promptInput(func(text string) bool {
		_, recognized := budgetAnswer(text)
		return recognized
	})
	defer done()
	fmt.Fprintf(os.Stderr, "cost limit reached: $%.2f spent on this message. Continue with another $%.2f? [y/N]: ", spent, limit)
	select {
	case <-ctx.Done():
		return false
	case in, ok := <-answers:
		if !ok || in.err != nil || ctx.Err() != nil {
			return false
		}
		if yes, _ := budgetAnswer(in.text); yes {
			s.render.Printf("%s", s.dim(fmt.Sprintf("(continuing where it stopped, with another $%.2f)", limit)))
			return true
		}
	}
	return false
}

// budgetAnswer keeps live routing and the spending decision in sync without
// extending the answers that can approve edits, commands or plans.
func budgetAnswer(text string) (yes, recognized bool) {
	text = strings.TrimSpace(text)
	switch strings.ToLower(text) {
	case "y", "yes", "д", "да":
		return true, true
	case "н", "нет":
		return false, true
	}
	return false, isAnswer(text)
}

// sessionCodeSteps is a session code turn's step cap per round when --steps
// is not given: a round ends in an automatic continuation anyway, and a
// larger round keeps more of the work in one prompt-cached transcript.
const sessionCodeSteps = 500

// sessionMaxCost is a session message's cost cap when --max-cost is not
// given. At the cap the session offers to go on with as much again (see
// converse); --max-cost 0 removes it.
const sessionMaxCost = 2.0

// autoContinueNoLimit is --auto-continue nolim, the default: no round limit — the chain
// ends when the model finishes with its answer (the report), on Esc/Ctrl-C,
// at --max-cost, or after maxIdleRounds rounds in a row without progress.
// Besides the step cap it also resumes a round the model cut short (a
// repetition loop, narration without action, a full context, an API error).
const autoContinueNoLimit = math.MaxInt32

// maxIdleRounds limits consecutive rounds that hit loop guards or mostly
// failed their tool calls without applying an edit.
const maxIdleRounds = 3

// autoContinueLine is the user line recorded for a round the session started
// itself.
const autoContinueLine = "continue (auto: the previous round stopped before the task was done)"

func (s *session) autoContinueRounds() int {
	if s.opts.autoCont >= 0 {
		return s.opts.autoCont
	}
	return autoContinueNoLimit
}

// messageCap is the cost cap of one session message (all its rounds): the
// --max-cost given, else sessionMaxCost. 0 = none.
func (s *session) messageCap() float64 {
	if s.opts.maxCostSet {
		if s.opts.maxCostUSD > 0 {
			return max(1, math.Round(s.opts.maxCostUSD*1e9)) / 1e9
		}
		return s.opts.maxCostUSD
	}
	return sessionMaxCost
}

// Match the shared budget's nanodollar precision. Subtracting session
// totals can otherwise leave a phantom allowance (2.002 - 0.002 < 2)
// that chainCap would turn into a fresh request instead of a prompt.
func (s *session) messageSpent(start float64) float64 {
	return math.Round((s.cost-start)*1e9) / 1e9
}

// shouldAutoContinue reports whether a round that just finished may be resumed
// without asking: a code turn that ran out of STEPS (not cost, tokens, time,
// a loop guard or a Ctrl-C), still has its transcript to carry, and was doing
// real work — it applied an edit, or most of its tool calls succeeded. A round
// that mostly hit errors waits for the user instead of burning another budget.
// Under nolim (autoContinueNoLimit) any stop short of the answer continues,
// except the user's and the budget's, until maxIdleRounds idle rounds in a row.
// res is nil when the round ended in an error.
func (s *session) shouldAutoContinue(ctx context.Context, role orchestrator.Role, res *agent.Result, toolErrors, round int, spent float64) bool {
	if role != orchestrator.RoleCode || ctx.Err() != nil || len(s.carry) == 0 || s.carryRole != role || round >= s.autoContinueRounds() {
		return false
	}
	if c := s.messageCap(); c > 0 && spent >= c {
		return false
	}
	productive := res != nil && (res.EditsApplied > 0 || toolErrors*2 < res.Steps)
	if s.autoContinueRounds() != autoContinueNoLimit {
		return res != nil && res.Stopped && res.StopReason == "max_steps" && productive
	}
	if res != nil {
		switch {
		case !res.Stopped:
			return false // finished: the answer is the report
		case res.StopReason == "interrupted", res.StopReason == "max_cost", res.StopReason == "max_tokens",
			res.StopReason == "wall_clock", res.StopReason == "timeout":
			return false
		case res.StopReason == "no_action", res.StopReason == "repetition", strings.HasPrefix(res.StopReason, "stuck:"):
			// A loop can have zero tool errors (e.g. identical successful
			// reads). Only edits made this round reset the idle counter.
			productive = res.EditsApplied > 0
		}
	}
	if productive {
		s.idleRounds = 0
	} else {
		s.idleRounds++
	}
	return s.idleRounds < maxIdleRounds
}

// converseRound is one round of converse; round > 0 is an automatic
// continuation of a round that hit its step cap. chainStart is the session
// cost before round 0, so --max-cost bounds the whole user message, not each
// round.
// carryKeepsModel reports whether a turn that stopped for reason should be
// continued on the same model: yes when it ran out of room (steps, budget,
// time) or was interrupted, no when the model itself failed.
func carryKeepsModel(reason string) bool {
	switch {
	case reason == "repetition", reason == "no_action", strings.HasPrefix(reason, "stuck"), strings.HasPrefix(reason, "error"):
		return false
	}
	return true
}

// chainCap is what is left of --max-cost for the next round of a chain that
// has spent spent. Never <= 0 for a set cap: that would mean "no cap".
func chainCap(maxCost, spent float64) float64 {
	if maxCost <= 0 {
		return maxCost
	}
	return max(maxCost-spent, 1e-9)
}

// messageOptions applies the same session cap to a conversation round
// and to the shared planner/worker budget of an interactive /do.
func (s *session) messageOptions(spent float64) options {
	opts := s.opts
	opts.maxCostUSD = chainCap(s.messageCap(), spent)
	return opts
}

func (s *session) converseRound(ctx context.Context, role orchestrator.Role, line string, round int, chainStart float64) (again bool) {
	s.reconcileSkillMounts()
	opts := s.messageOptions(s.messageSpent(chainStart))
	if role == orchestrator.RoleCode && opts.maxSteps <= 0 {
		opts.maxSteps = sessionCodeSteps
	}
	// The goal is the request the work started from. "continue" (typed, or
	// an auto round) and a follow-up inside a carried turn keep it: recall,
	// routing class and the continued prompt use it rather than the word
	// "continue", and compaction keeps it verbatim (it is in the request).
	willContinue := len(s.carry) > 0 && s.carryRole == role
	if !willContinue && line != autoContinueLine && !reContinue.MatchString(line) {
		s.goal = line
	}
	task := line
	if s.goal != "" && (willContinue || line == autoContinueLine || reContinue.MatchString(line)) {
		task = s.goal
	}
	// Continuing a carried turn stays on its model: a router re-pick changes
	// the system prompt, so the whole carried transcript misses the prompt
	// cache and is billed in full again, every round of a long task. A turn
	// that stopped because the model failed (a loop, a guard, an error) is
	// left to the router, which may pick a better one.
	model := s.model
	if model == "" && willContinue && s.carryModel != "" && carryKeepsModel(s.carryReason) {
		model = s.carryModel
	}
	w, err := orchestrator.BuildWorker(role, s.deps, orchestrator.Options{
		ModelOverride: model, MaxSteps: opts.maxSteps,
		Streaming: !s.opts.noStream, StreamOut: s.render.TextWriter(), Budget: oneShotBudgetFor(opts, role),
		ApproveEdit:    s.editApprover(ctx, role), // P2 diff-preview gate (manual code-edit turns only)
		ApproveCommand: s.commandApprover(ctx),    // manual mode: shell commands that may change things
		Class:          orchestrator.ClassifyGoal(role, task),
		ProgressNotes:  s.render.Interactive(),
		GuardRecovery:  true,
		Task:           task, // relevant memory is injected up front, not fetched with a step
		Steer:          s.steerHook(),
	})
	if err != nil {
		s.render.Printf("error: %v", err)
		return false
	}
	s.attachImages(w, round, willContinue)
	s.lastModel = w.Model
	s.lastRole = role
	prompt := line
	prevCarry := s.carry
	continuing := len(s.carry) > 0 && s.carryRole == role
	if continuing {
		w.LoadHistory(s.carry)
		prompt = agent.ContinuationNoteFor(s.carryReason) + line
		if s.goal != "" && s.goal != line {
			prompt = agent.ContinuationNoteFor(s.carryReason) + "Task being continued: " + truncate(s.goal, 600) + "\n\n" + line
		}
		s.render.Printf("%s", s.dim("(using the previous turn's saved context)"))
	} else {
		w.LoadHistory(s.history)
	}
	s.dropCarry()
	if s.opts.verbose {
		s.render.Printf("%s", s.dim(fmt.Sprintf("[%s · %s]", role, w.Model)))
	}
	// Each round constructs a fresh worker. Reuse the most recent upstream
	// only for the same code model. The client still enforces price and health.
	if role == orchestrator.RoleCode {
		if w.Model == s.warmModel {
			w.PreferProvider = s.warmProvider
		}
		// Serialize parallel tool results while preserving the UI and trace.
		if w.Emit != nil {
			w.Emit = event.NewBus(s.lastCode.observeEdit, w.Emit.Emit)
		} else {
			w.Emit = event.NewBus(s.lastCode.observeEdit)
		}
	}
	images := w.Attach
	res, rerr := w.Send(ctx, prompt)
	if role == orchestrator.RoleCode {
		s.warmModel, s.warmProvider = w.Model, w.PreferProvider
	}
	if s.live != nil {
		if heard := s.live.takeHeard(); len(heard) > 0 {
			line += "\n\n(added while the turn ran: " + strings.Join(heard, " / ") + ")"
		}
	}
	// Only tool-using roles carry: an ask turn gathers nothing to resume, and a
	// carried ask role would capture a follow-up the classifier sends to code.
	if role != orchestrator.RoleAsk && (rerr != nil || (res != nil && res.Stopped)) {
		t := w.Transcript()
		if len(t) == 0 && continuing && !w.HasToolResults() {
			// A failed first request can still contain a user correction.
			// The next worker reads carry instead of the folded history.
			t = prevCarry
			if len(images) > 0 || (line != autoContinueLine && !reContinue.MatchString(line)) {
				t = append(t, llm.Message{Role: "user", Content: line, Images: images})
				t = append(t, w.SkillHistory()...)
				t = agent.WithSkillReminder(t, agent.WorkflowContext(t))
				if data, err := json.Marshal(t); err != nil || len(data) > agent.MaxCarryBytes {
					t = nil
				}
			}
		}
		if len(t) > 0 {
			s.carry, s.carryRole, s.carryModel = t, role, w.Model
			if rerr != nil {
				s.carryReason = "error: " + truncate(rerr.Error(), 160)
			} else {
				s.carryReason = res.StopReason
			}
		}
	}
	// Search and other in-tool calls charge only the round's shared budget.
	// Include them before deciding to continue and before foldHistory saves
	// the session, even if a later model request failed.
	tokens, cost := oneShotTotals(w, w.Budget)
	s.tokens += tokens
	s.cost += cost
	s.deps.Tlog.Record(telemetry.Record{
		Kind: string(role), Task: truncate(line, 200), Model: w.Model,
		Steps: w.StepsTaken, Tokens: tokens, Cost: cost, CachedTokens: w.TotalCachedTokens,
		PromptTokens: int(w.Budget.PromptTokens()), CompletionTokens: int(w.Budget.CompletionTokens()),
		OK: rerr == nil, Err: errStr(rerr), ToolErrors: w.ToolErrors,
	})
	if rerr != nil {
		s.render.Printf("error: %v", rerr)
		// Record the interrupted/failed turn in the transcript so a follow-up
		// ("continue…") has context. Without this the turn vanished and the next
		// message hit a worker with no memory of it — producing a do-nothing stub.
		s.foldHistory(line, fmt.Sprintf("(this turn did not complete: %s — its work above may be partial)", truncate(rerr.Error(), 120)), s.messageSpent(chainStart), w.SkillHistory()...)
		if s.autoContinueRounds() == autoContinueNoLimit && s.shouldAutoContinue(ctx, role, nil, len(w.ToolErrors), round, s.messageSpent(chainStart)) {
			s.render.Printf("%s", s.dim(fmt.Sprintf("(nolim: the round failed — trying again, round %d; Ctrl-C stops it)", round+2)))
			return true
		}
		return false
	}
	if !res.AnswerStreamed {
		io.WriteString(s.render.TextWriter(), strings.TrimRight(res.Answer, "\n")+"\n")
	}
	if role == orchestrator.RoleResearch {
		if p, e := tools.SaveReport("reports", line, res.Answer, time.Now()); e == nil {
			s.render.Printf("report saved: %s", p)
		}
	}
	// An interrupted/partial turn (Ctrl-C, budget, length) is folded with a
	// marker so the next turn knows it was cut short and can resume deliberately.
	answer := res.Answer
	auto := s.shouldAutoContinue(ctx, role, res, len(w.ToolErrors), round, s.messageSpent(chainStart))
	if auto {
		if s.autoContinueRounds() == autoContinueNoLimit {
			s.render.Printf("%s", s.dim(fmt.Sprintf("(nolim: round %d stopped (%s) before the task was done — continuing on its own; Ctrl-C stops it)", round+1, res.StopReason)))
		} else {
			s.render.Printf("%s", s.dim(fmt.Sprintf("(step limit reached while making progress — continuing on its own, round %d/%d; Ctrl-C stops it)", round+1, s.autoContinueRounds())))
		}
		answer += fmt.Sprintf("\n\n(note: this round stopped (%s) before the task was done; the session continued it automatically)", res.StopReason)
	} else if res.Stopped {
		reason := res.StopReason
		if reason == "" {
			reason = "stopped"
		}
		// The folded note is history every later turn reads: a standing "continue
		// from here" kept pulling the model back into work the user had
		// interrupted or moved on from. It states what happened, nothing more.
		if reason == "interrupted" && len(s.carry) > 0 {
			s.render.Printf("%s", s.dim("(turn interrupted — your next message keeps its context; say \"continue\" to resume it)"))
			answer += "\n\n(note: the user interrupted this turn before it finished)"
		} else if reason == "interrupted" {
			s.render.Printf("%s", s.dim("(turn interrupted)"))
			answer += "\n\n(note: the user interrupted this turn before it finished)"
		} else if len(s.carry) > 0 {
			s.render.Printf("%s", s.dim(fmt.Sprintf("(turn stopped: %s — partial; type a follow-up (e.g. \"continue\") to resume with saved context)", reason)))
			answer += fmt.Sprintf("\n\n(note: this turn stopped early (%s); its work may be incomplete)", reason)
		} else {
			// Nothing carried (no tool ran, or the transcript outgrew
			// MaxCarryBytes): a follow-up starts from the conversation summary.
			s.render.Printf("%s", s.dim(fmt.Sprintf("(turn stopped: %s — partial; a follow-up starts from the conversation so far, not the turn's full context)", reason)))
			answer += fmt.Sprintf("\n\n(note: this turn stopped early (%s); its work may be incomplete)", reason)
		}
	}
	s.foldHistory(line, answer, s.messageSpent(chainStart), w.SkillHistory()...)
	// Re-check after the fold: compacting the history charges the session,
	// and a round whose remaining cap is spent would run unbounded (a budget
	// of <= 0 means no cap). Esc during the fold stops here too.
	if c := s.messageCap(); auto && ctx.Err() == nil && (c <= 0 || s.messageSpent(chainStart) < c) {
		return true
	}
	return false
}

// orchestrate runs a multi-step goal as one super-turn: plan → (manual gate) → execute
// → fold the terminal deliverable back into the conversation as one assistant turn.
func (s *session) orchestrate(ctx context.Context, line string) {
	if len(s.images) > 0 {
		s.render.Printf("%s", s.dim("(images are not passed to a planned run — ask about them in a single turn)"))
	}
	s.lastRole = orchestrator.RoleCode // a "continue" afterwards picks the work up as code
	s.orchestrating.Store(true)
	defer s.orchestrating.Store(false)
	s.dropCarry() // a planned run starts from the dialog, not a cut-short worker
	s.reconcileSkillMounts()
	var references strings.Builder
	for _, message := range s.history {
		if message.Name == "skill_context" {
			references.WriteString(message.Content + "\n")
		}
	}
	// The planner started without the dialog; a request that refers back to it
	// ("add a --json flag to it", "and the tests") was planned blind. The
	// recent exchange goes in as reference context — not into the
	// instructions, whose wording decides the single-plan fast path.
	request := skills.Request{Instructions: line, WorkflowContext: agent.WorkflowContext(s.history), ReferenceContext: references.String() + dialogContext(s.history)}
	// Planning and the approval gate print plain lines and read input: no live
	// status line under them.
	s.render.Pause()
	plan, bb, runID, dir, bud, err := buildOrResumePlanRequest(ctx, s.deps, request, s.messageOptions(0))
	// Include paid planning attempts even on failure, before saving the turn.
	charge := func() { s.tokens += int(bud.Tokens()); s.cost += bud.CostUSD() }
	if err == nil && ctx.Err() != nil {
		// Ctrl-C during planning: the planner fell back to a one-task plan,
		// which must not be offered for approval (or run) as if it were real.
		s.render.Resume()
		s.render.Printf("%s", s.dim("(planning interrupted)"))
		charge()
		s.foldHistory(line, "(note: the user interrupted planning before any task ran)", bud.CostUSD())
		return
	}
	if err != nil {
		s.render.Resume()
		charge()
		reminder, reminderErr := agent.RememberSkillInstruction(request.WorkflowContext, line)
		err = errors.Join(err, reminderErr)
		fmt.Fprintln(os.Stderr, err)
		s.foldHistory(line, fmt.Sprintf("(planning failed: %v)", err), bud.CostUSD(), agent.WithSkillReminder(nil, reminder)...)
		return
	}
	s.lastRun = runID

	printPlan(os.Stderr, plan)
	if s.manual {
		answers, done := s.approvalInput()
		choice := askApproval(ctx, answers)
		done()
		switch choice {
		case approveReject:
			fmt.Fprintln(os.Stderr, "(skipped)")
			charge()
			s.foldHistory(line, "(plan skipped by the user)", bud.CostUSD(), planningSkillHistory(plan, s.history)...)
			return
		case approveAuto:
			s.manual = false // hands-off for the rest of the session
		}
	}
	// The run prints its own progress, heartbeat and rollup to stderr: cells
	// keep flowing, the live status line stays off until it is done.
	s.render.StatusOff()
	s.render.Resume()
	// The session bus (trace + UI), so the run's cells land in the session
	// trace too and `show <session> N` numbers them like the live /show.
	var sink event.Emitter = s.render
	if s.deps.Emit != nil {
		sink = s.deps.Emit
	}
	s.goal = line
	terminal, runErr := executePlan(ctx, s.deps, plan, bb, dir, runID, bud, sink)
	s.render.StatusOn()
	var folded string
	switch {
	case runErr != nil && ctx.Err() != nil:
		folded = fmt.Sprintf("(note: the user interrupted this planned run (%s) before it finished; its completed tasks' changes are on disk)", runID)
		s.render.Printf("%s", s.dim("(run interrupted)")) // executePlan printed the resume command
	case runErr != nil:
		// A failed orchestration must be distinguishable from a quiet success in
		// both the console and the folded transcript the next turns build on.
		folded = fmt.Sprintf("(orchestration FAILED: %v)", runErr)
		s.render.Printf("%s", folded)
	case terminal != "":
		io.WriteString(s.render.TextWriter(), strings.TrimRight(terminal, "\n")+"\n")
		folded = terminal
	default:
		folded = "(orchestrated run produced no terminal output)"
	}
	charge()
	s.foldHistory(line, folded, bud.CostUSD(), planningSkillHistory(plan, s.history)...)
}

// dialogContext renders the last few user/assistant messages (skill blocks
// excluded) as a context note for a planned run, bounded to ~3k chars.
func dialogContext(history []llm.Message) string {
	var parts []string
	size := 0
	for i := len(history) - 1; i >= 0 && len(parts) < 6; i-- {
		m := history[i]
		if m.Name != "" || (m.Role != "user" && m.Role != "assistant") || strings.TrimSpace(m.Content) == "" {
			continue
		}
		p := m.Role + ": " + truncate(strings.TrimSpace(m.Content), 600)
		if size+len(p) > 3000 {
			break
		}
		parts = append([]string{p}, parts...)
		size += len(p)
	}
	if len(parts) == 0 {
		return ""
	}
	return "\n\n(Context — the conversation before this request, most recent last; use it to resolve references, do not redo finished work:\n" +
		strings.Join(parts, "\n") + ")"
}

func planningSkillHistory(plan *orchestrator.Plan, prior []llm.Message) []llm.Message {
	if plan.Request == nil || plan.Request.WorkflowContext == "" {
		return nil
	}
	// Carry the new named blocks; older bodies already belong to prior history.
	var old strings.Builder
	for _, m := range prior {
		if m.Name == "skill_context" {
			old.WriteString(m.Content + "\n")
		}
	}
	reference := strings.TrimPrefix(plan.Request.ReferenceContext, old.String())
	var history []llm.Message
	if reference != "" {
		history = append(history, llm.Message{Role: "user", Name: "skill_context", Content: reference})
	}
	return agent.WithSkillReminder(history, plan.Request.WorkflowContext)
}

// commandApprover returns the manual mode's gate for bash commands that are
// not plainly read-only (agent.ReadOnlyCommand), and go_replace_func
// (agent.GateCommands): what would run is shown and
// [a]pply/[r]eject/a[l]l asked, like an edit. nil outside manual mode. "all"
// (here or at an edit prompt) goes hands-off for both for the rest of the
// session.
func (s *session) commandApprover(ctx context.Context) agent.CommandApproveFunc {
	if !s.manual {
		return nil
	}
	return func(cmd string) bool {
		if ctx.Err() != nil {
			return false
		}
		if !s.manual {
			return true // an "all" earlier in this turn
		}
		s.render.Pause()
		defer s.render.Resume()
		fmt.Fprintf(os.Stderr, "%s\n", s.dim("may change files — needs your approval:"))
		for _, l := range strings.Split(strings.TrimRight(cmd, "\n"), "\n") {
			fmt.Fprintf(os.Stderr, "  │ %s\n", stripControl(l)) // model text: no escape sequences to the terminal
		}
		answers, done := s.approvalInput()
		choice := askChoice(ctx, answers, "run it? [a]pply / [r]eject / a[l]l (a): ")
		done()
		switch choice {
		case approveReject:
			return false
		case approveAuto:
			s.manual = false
		}
		return true
	}
}

// stripControl drops control characters (ESC sequences included) from text
// the model wrote, before it is printed raw.
func stripControl(t string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, t)
}

// editApprover returns the P2 diff-preview gate for a turn: nil unless the session is
// in MANUAL mode AND this is a code-edit turn (RoleCode). The closure renders each
// proposed edit's diff to stderr and reads [a]pply/[r]eject/a[l]l; "all" goes
// hands-off for the rest of the session (mirrors the plan gate). The turn ctx is
// captured so a Ctrl-C mid-prompt aborts the read and REJECTS (fail-safe) rather than
// hanging — and never applies the edit the user was trying to abort.
func (s *session) editApprover(ctx context.Context, role orchestrator.Role) orchestrator.ApproveFunc {
	if !s.manual || role != orchestrator.RoleCode {
		return nil
	}
	autoAll := false
	return func(path, diff string) bool {
		if ctx.Err() != nil {
			// The turn is being stopped: a second edit queued in the same step
			// must not print its diff and a prompt that is already answered.
			return false
		}
		s.render.Pause()
		defer s.render.Resume()
		fmt.Fprint(os.Stderr, colorizeDiff(diff, s.color)) // always show the diff (transparency)
		if autoAll || !s.manual {                          // "all" here or at a command prompt
			return true
		}
		answers, done := s.approvalInput()
		choice := askEditApproval(ctx, answers)
		done()
		switch choice {
		case approveReject:
			return false
		case approveAuto:
			autoAll = true
			s.manual = false // hands-off for the rest of the session
			return true
		default:
			return true
		}
	}
}

// askEditApproval reads [a]pply/[r]eject/a[l]l from the session input pump. Bare
// Enter / a / y → apply; l / all → apply-all (hands-off); r / n / anything else →
// reject. A canceled ctx (Ctrl-C) or EOF → reject (fail-safe — disk untouched).
func askEditApproval(ctx context.Context, lines <-chan inputLine) approval {
	return askChoice(ctx, lines, "apply this edit? [a]pply / [r]eject / a[l]l (a): ")
}

// askChoice shows prompt and reads one answer with askEditApproval's rules.
func askChoice(ctx context.Context, lines <-chan inputLine, prompt string) approval {
	if ctx.Err() != nil {
		return approveReject
	}
	fmt.Fprint(os.Stderr, prompt)
	select {
	case <-ctx.Done():
		return approveReject
	case in, ok := <-lines:
		// A ready answer can win the select even when Ctrl-C also fired.
		if !ok || in.err != nil || ctx.Err() != nil {
			return approveReject
		}
		switch strings.ToLower(strings.TrimSpace(in.text)) {
		case "", "a", "y", "yes", "apply":
			return approveYes
		case "l", "all":
			return approveAuto
		default:
			return approveReject
		}
	}
}

type approval int

const (
	approveYes approval = iota
	approveReject
	approveAuto
)

// askApproval reads ONE line from the session input pump. Bare Enter / y → approve;
// a → approve + hands-off; n / unrecognized → reject. A canceled ctx (Ctrl-C) or
// EOF/Ctrl-D → reject (safe bail — the plan does not run).
func askApproval(ctx context.Context, lines <-chan inputLine) approval {
	if ctx.Err() != nil {
		return approveReject
	}
	fmt.Fprint(os.Stderr, "run this plan? [y]es / [n]o / [a]uto (y): ")
	select {
	case <-ctx.Done():
		return approveReject
	case in, ok := <-lines:
		if !ok || in.err != nil || ctx.Err() != nil {
			return approveReject
		}
		switch strings.ToLower(strings.TrimSpace(in.text)) {
		case "", "y", "yes":
			return approveYes
		case "a", "auto":
			return approveAuto
		default:
			return approveReject // n/no AND any unrecognized input → fail-safe (don't run)
		}
	}
}

// sideAskMaxCost caps one /ask answer.
const sideAskMaxCost = 0.05

// sideContextLocked is shared by all background questions. Hold sideMu.
func (s *session) sideContextLocked() context.Context {
	if s.sideCtx == nil {
		s.sideCtx, s.sideCancel = context.WithCancel(context.Background())
	}
	return s.sideCtx
}

// Register before launching so exit cannot miss a queued goroutine.
func (s *session) startSideAsk(question string) {
	s.sideMu.Lock()
	defer s.sideMu.Unlock()
	if s.sideContextLocked().Err() != nil {
		return
	}
	if s.sideActive == 0 {
		s.sideDone = make(chan struct{})
	}
	s.sideActive++
	go func() {
		s.sideAsk(question, true)
		s.sideMu.Lock()
		s.sideActive--
		if s.sideActive == 0 {
			close(s.sideDone)
		}
		s.sideMu.Unlock()
	}()
}

// Cancel all /ask calls together. Give interrupted workers a single shared
// grace period to report their usage, even if a client ignores cancellation.
func (s *session) stopSideAsks() {
	s.sideMu.Lock()
	s.sideContextLocked()
	s.sideCancel()
	done := s.sideDone
	s.sideMu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}
	s.collectSideSpend()
}

// sideAsk answers a side question (/ask) outside the project's dialog: a
// fresh ask worker without the transcript, whose exchange is not folded into
// it and leaves a carried turn as it was. concurrent = a turn is running: the
// worker's events stay out of that turn's cells and its spend is collected at
// the next prompt (collectSideSpend).
func (s *session) sideAsk(question string, concurrent bool) {
	d := *s.deps
	d.Emit = event.NopEmitter{}
	opts := s.opts
	opts.maxCostUSD = sideAskMaxCost
	w, err := orchestrator.BuildWorker(orchestrator.RoleAsk, &d, orchestrator.Options{
		ModelOverride: s.model, Budget: oneShotBudgetFor(opts, orchestrator.RoleAsk),
	})
	if err != nil {
		s.render.Printf("/ask: %v", err)
		return
	}
	var ctx context.Context
	var done func()
	if concurrent {
		s.sideMu.Lock()
		parent := s.sideContextLocked()
		s.sideMu.Unlock()
		ctx, done = context.WithTimeout(parent, 5*time.Minute)
	} else {
		ctx, done = s.turnContext()
		defer s.beginTurn()()
		s.lastModel = w.Model
	}
	defer done()
	res, err := w.Send(ctx, question)
	tokens, cost := oneShotTotals(w, w.Budget)
	s.sideMu.Lock()
	s.sideTokens += tokens
	s.sideCost += cost
	s.sideMu.Unlock()
	if concurrent && ctx.Err() == context.Canceled {
		return
	}
	if !concurrent {
		s.collectSideSpend()
	}
	switch {
	case err != nil:
		s.render.Printf("/ask: %v", err)
	case concurrent:
		s.render.Printf("%s\n%s", s.dim("btw › "+truncate(question, 80)), strings.TrimRight(res.Answer, "\n"))
	default:
		s.render.Printf("%s", strings.TrimRight(res.Answer, "\n"))
	}
}

// collectSideSpend adds the /ask spend gathered so far to the session's.
func (s *session) collectSideSpend() {
	s.sideMu.Lock()
	tokens, cost := s.sideTokens, s.sideCost
	s.sideTokens, s.sideCost = 0, 0
	s.sideMu.Unlock()
	if tokens == 0 && cost == 0 {
		return
	}
	s.tokens += tokens
	s.cost += cost
	// /ask never folds history, so there may be no later save before exit.
	s.saveSessionMetadata()
}

// A side question or settings command (even just /model to inspect the
// default) in a fresh session must not erase an unresumed dialog. A real
// turn or explicit /reset still saves the new session directly.
func (s *session) saveSessionMetadata() {
	if !s.opts.cont && len(s.history) == 0 && len(s.carry) == 0 {
		if prev, ok := loadSession(); ok && (len(prev.History) > 0 || len(prev.Carry) > 0) {
			return
		}
	}
	_ = saveSession(s)
}

// slash handles a /command; returns true if the session should quit.
func (s *session) slash(line string) bool {
	fields := strings.Fields(line)
	cmd := fields[0]
	arg := strings.TrimSpace(strings.TrimPrefix(line, cmd))
	switch cmd {
	case "/exit", "/quit", "/q":
		s.stopSideAsks()
		return true
	case "/help", "/?":
		printSessionHelp(s.editor != nil, s.live != nil)
	case "/skills":
		runSkillInventory(fields[1:], os.Stdout, os.Stderr, false)
	case "/reset":
		s.history = nil
		s.warmModel, s.warmProvider = "", ""
		s.dropCarry()
		s.goal = ""
		s.reconcileSkillMounts()
		_ = saveSession(s)
		fmt.Println("(conversation history cleared)")
	case "/rewind":
		s.rewind(arg)
	case "/cost":
		fmt.Printf("session: %d tokens, ~$%.4f\n", s.tokens, s.cost)
		if p := s.lastCode; p.total.calls > 0 {
			fmt.Println("Last code request · " + p.workerSummary())
		}
	case "/show":
		n, err := strconv.Atoi(strings.TrimPrefix(strings.TrimSpace(arg), "#"))
		if arg == "" {
			n, err = s.render.LastCell(), nil
		}
		full, ok := s.render.Cell(n)
		switch {
		case s.render.LastCell() == 0:
			fmt.Fprintln(os.Stderr, "/show: no cells yet")
		case err != nil || !ok:
			fmt.Fprintf(os.Stderr, "/show <#>: cells #1–#%d this session (older ones are not kept)\n", s.render.LastCell())
		default:
			fmt.Println(full)
		}
	case "/verbose":
		s.render.SetVerbose(!s.render.Verbose())
		fmt.Printf("verbose cells: %s\n", onOff(s.render.Verbose()))
	case "/auto":
		s.manual = false
		fmt.Println("auto mode: plans run without approval")
	case "/manual":
		s.manual = true
		fmt.Println("manual mode: plans require approval before running")
	case "/route":
		switch strings.ToLower(arg) {
		case "on", "off":
			enabled := strings.EqualFold(arg, "on")
			if enabled != s.deps.Routing {
				s.clearCarryModel()
				s.deps.Routing = enabled
			}
			fmt.Println("dynamic router:", onOff(enabled))
		case "":
			fmt.Println("dynamic router:", onOff(s.deps.Routing))
		default:
			fmt.Println("usage: /route [on|off]")
		}
	case "/model":
		if arg == "" {
			if s.model == "" {
				fmt.Println("model: (router/family default)")
			} else {
				fmt.Println("model:", s.model)
			}
		} else {
			s.model = arg
			fmt.Println("model override set to", arg)
		}
	case "/family":
		if arg == "" {
			fmt.Printf("family: %s (available: %v)\n", s.deps.Family, orchestrator.Families())
		} else if !orchestrator.KnownFamily(orchestrator.Family(arg)) {
			fmt.Printf("unknown family %q (available: %v)\n", arg, orchestrator.Families())
		} else {
			if orchestrator.Family(arg) != s.deps.Family {
				s.clearCarryModel()
			}
			s.deps.UseFamily(orchestrator.Family(arg))
			fmt.Printf("switched to family %s\n", s.deps.Family)
		}
	case "/code":
		if arg != "" {
			s.checkpointTurn()
			s.turnWithRole(arg, orchestrator.RoleCode)
		} else if s.pin != orchestrator.RoleCode {
			s.pin = orchestrator.RoleCode
			fmt.Println("intent: code")
		} else {
			fmt.Println("intent: code (the session's default)")
		}
	case "/ask":
		if arg == "" {
			fmt.Println("usage: /ask <question> — a side question outside the project: no dialog context, not added to it")
		} else {
			s.sideAsk(arg, false)
		}
	case "/research":
		if arg == "" {
			fmt.Println("usage: /research <question> — research in this directory; the report is saved to ./reports")
		} else {
			s.traceUser(line)
			s.checkpointTurn()
			ctx, done := s.turnContext()
			end := s.beginTurn()
			s.converse(ctx, orchestrator.RoleResearch, arg)
			end()
			done()
		}
	case "/do", "/orchestrate":
		if arg == "" {
			fmt.Println("usage: /do <goal>")
		} else {
			s.traceUser(line)
			s.checkpointTurn()
			ctx, done := s.turnContext()
			end := s.beginTurn()
			s.orchestrate(ctx, arg)
			end()
			done()
		}
	default:
		// A single bare /token that names no known skill is almost certainly a
		// command typo (/hlep): restore the old discoverability hint instead of
		// spending a checkpoint + model turn on it (review F5). Multi-word lines
		// and known skill names still route to the turn as instructions.
		if len(fields) == 1 {
			name := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(cmd, "/"), "skill:"), "/")
			if _, err := skills.DiscoverCurrent().Resolve(name); err != nil {
				fmt.Fprintf(os.Stderr, "unknown command %s — /help lists commands, /skills lists skills\n", cmd)
				return false
			}
		}
		s.checkpointTurn()
		s.turn(line)
	}
	return false
}

func printSessionHelp(editor, live bool) {
	fmt.Print(`commands:
  (just type)               a code turn: the agent works in this directory
  /code [task]              run one coding task, or switch to code mode without a task
  /ask <question>           side question outside the project: no dialog context, not added to it;
                            works while a turn runs (the answer prints when ready)
  /research <question>      research (web + this directory, read-only); report saved to ./reports
  /do <goal>                force an orchestrated multi-task run
  /auto | /manual           hands-off, or require approval — plans [y/n/a] and (manual)
                            each code edit shows a diff to [a]pply/[r]eject/a[l]l (default)
  /route [on|off]           show or toggle the #17 dynamic model router
  /model [slug]             show or set a model override
  /family [name]            show or switch the model family
  /reset                    clear conversation history
  /rewind [n] [code|chat]   undo to before turn n — files + conversation (or one axis); no n lists checkpoints
  /skills [--verbose]       list current skills and discovery diagnostics (no model call)
  /show [#]                 expand a collapsed cell (command + full output, full diff); no # = last
  /verbose                  toggle fully expanded cells
  /cost                     session spend and last code request
  /help                     this help
  /exit                     quit (Ctrl-D also works)
`)
	if !editor {
		return
	}
	fmt.Print(`
input line:
  ←/→ Home/End (Ctrl-A/E)   move; Alt/Ctrl+←/→ by word; ↑/↓ between lines
  Ctrl+↑/↓ or Ctrl-P/N      earlier / later messages (history)
  Enter                     send; "\" + Enter, Alt+Enter or Ctrl-J add a new line
  Ctrl-W / Ctrl-U / Ctrl-K  delete word / to line start / to line end (Ctrl-Y pastes it back)
  Tab                       complete a /command
  paste                     multi-line or long text becomes [Pasted text #N +L lines]
  Ctrl-V                    attach the clipboard's image as [Image #N] (or paste/drag an image path)
  Ctrl-C                    clear the line; on an empty line twice to quit
`)
	if !live {
		return
	}
	fmt.Print(`
while a turn runs (the input stays open under the output):
  Enter                     tell the running agent now — it reads the message before its next step
  Tab                       queue the message for after the turn
  Shift+← / Alt+↑           (empty input) take the last queued message back to edit it
  Esc / Ctrl-C              stop the turn
  Ctrl-O                    show the last collapsed output in full; then ↑/↓ earlier / later ones
  OPEN_AGENT_LIVE=0         environment switch back to the classic prompt
`)
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
