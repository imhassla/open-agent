package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/event"
)

type rig struct {
	p        *Presenter
	out, err bytes.Buffer
	clock    time.Time
	n        int
}

func newRig(tty, verbose bool) *rig {
	r := &rig{clock: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	r.p = New(Options{Out: &r.out, Err: &r.err, TTY: tty, Verbose: verbose, Width: func() int { return 80 },
		Hint: "/show <#>", now: func() time.Time { return r.clock }})
	return r
}

// tool emits a matching start/end event pair.
func (r *rig) tool(name string, args map[string]any, d event.ToolDetail) {
	r.n++
	id := fmt.Sprintf("c%d", r.n)
	raw, _ := json.Marshal(args)
	r.p.Emit(event.Event{Kind: "tool", Tool: &event.ToolDetail{CallID: id, Name: name, Args: string(raw)}})
	d.CallID, d.Name = id, name
	r.p.Emit(event.Event{Kind: "toolres", Tool: &d})
}

func TestCellsCollapsedPlain(t *testing.T) {
	r := newRig(false, false)
	r.p.BeginTurn()
	r.tool("glob", map[string]any{"pattern": "*.py"}, event.ToolDetail{Output: "calc.py\nt.py"})
	r.tool("read_file", map[string]any{"path": "t.py"}, event.ToolDetail{Output: "x"})
	r.tool("read_file", map[string]any{"path": "calc.py"}, event.ToolDetail{Output: "y"})
	r.tool("bash", map[string]any{"command": "python3 t.py"}, event.ToolDetail{Err: true, Exit: 1, DurMS: 120,
		Output: "exit error: exit status 1\n--- output ---\nTraceback (most recent call last):\n  File \"t.py\", line 2\n    assert add(2,3)==5\n  more\n  more2\nAssertionError"})
	r.tool("edit_file", map[string]any{"path": "calc.py"}, event.ToolDetail{Added: 1, Removed: 1,
		Diff: "F calc.py\n 1 def add(a, b):\n-2     return a - b\n+2     return a + b\n"})
	r.tool("bash", map[string]any{"command": "ls -la"}, event.ToolDetail{DurMS: 1500, Output: "a\nb\nc\nd\ne\nf"})
	r.tool("todo_write", map[string]any{"todos": []any{
		map[string]any{"content": "find bug", "status": "done"},
		map[string]any{"content": "fix", "status": "in_progress"},
		map[string]any{"content": "verify", "status": "pending"}}}, event.ToolDetail{})
	r.tool("final_answer", map[string]any{"answer": "x"}, event.ToolDetail{})
	r.clock = r.clock.Add(14 * time.Second)
	r.p.EndTurn(Stats{Tokens: 27706, Cost: 0.0003, Model: "deepseek/deepseek-v4.1-flash"})

	want := `• Explored
  └ List *.py
    Read t.py, calc.py  #1
• Ran python3 t.py ✗ exit 1
  └ … +2 lines
        assert add(2,3)==5
      more
      more2
    AssertionError  #2
• Edited calc.py (+1 -1)
  └ 2 -    return a - b
    2 +    return a + b
• Ran ls -la · 1.5s
  └ a
    b
    c
    … +3 lines  #4
• Plan · 1/3 done
  └ ✔ find bug
    ▸ fix
    □ verify
─ Worked 14s · 8 tools · 27.7k tok · $0.0003 · deepseek-v4.1-flash · expand: /show <#>
`
	if got := r.err.String(); got != want {
		gl, wl := strings.Split(got, "\n"), strings.Split(want, "\n")
		for i := range min(len(gl), len(wl)) {
			if gl[i] != wl[i] {
				t.Errorf("line %d: got %q want %q", i, gl[i], wl[i])
			}
		}
		t.Fatalf("cells:\n%s\nwant:\n%s", got, want)
	}
	if full, ok := r.p.Cell(2); !ok || !strings.Contains(full, "Traceback") || !strings.HasPrefix(full, "$ python3 t.py") || !strings.HasSuffix(full, "\n✗ exit 1 · 120ms") {
		t.Fatalf("cell #2 expansion = %q", full)
	}
	if full, _ := r.p.Cell(3); !strings.Contains(full, "1  def add(a, b):") {
		t.Fatalf("edit expansion lacks context: %q", full)
	}
}

func TestVerboseExpandsAndTTYDecoratesText(t *testing.T) {
	r := newRig(true, true)
	r.p.BeginTurn()
	io := r.p.TextWriter()
	io.Write([]byte("\n\nLooking at the"))
	io.Write([]byte(" failing test.\nNext line.\n\n\n"))
	r.tool("bash", map[string]any{"command": "seq 6"}, event.ToolDetail{Output: "1\n2\n3\n4\n5\n6"})
	r.p.EndTurn(Stats{})
	if got, want := r.out.String(), "• Looking at the failing test.\n  Next line.\n"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
	plain := ansiRe.ReplaceAllString(r.err.String(), "")
	if !strings.Contains(plain, "    6\n") || strings.Contains(plain, "+3 lines") {
		t.Fatalf("verbose cell must show all output:\n%s", plain)
	}
}

func TestToolOutputIsSanitized(t *testing.T) {
	r := newRig(false, false)
	r.tool("bash", map[string]any{"command": "evil"}, event.ToolDetail{Output: "ok\x1b]0;pwned\x07\x1b[2J done"})
	if strings.Contains(r.err.String(), "\x1b") {
		t.Fatalf("escape sequences leaked: %q", r.err.String())
	}
}

func TestDAGTagsAndLiveTail(t *testing.T) {
	r := newRig(true, false)
	r.p.BeginTurn()
	raw, _ := json.Marshal(map[string]any{"command": "go test ./..."})
	r.p.Emit(event.Event{Kind: "tool", TaskID: "t2", Tool: &event.ToolDetail{CallID: "x", Name: "bash", Args: string(raw)}})
	r.p.Emit(event.Event{Kind: "toolout", TaskID: "t2", Tool: &event.ToolDetail{CallID: "x", Output: "ok  pkg/a 0.1s\nok  pkg/b"}})
	r.p.mu.Lock()
	r.p.redraw()
	r.p.mu.Unlock()
	status := ansiRe.ReplaceAllString(r.err.String(), "")
	if !strings.Contains(status, "[t2] Running go test ./...") || !strings.Contains(status, "│ ok  pkg/b") {
		t.Fatalf("status line = %q", status)
	}
	r.p.Emit(event.Event{Kind: "toolres", TaskID: "t2", Tool: &event.ToolDetail{CallID: "x", Name: "bash", Output: "ok"}})
	r.p.EndTurn(Stats{})
	if !strings.Contains(ansiRe.ReplaceAllString(r.err.String(), ""), "[t2] • Ran go test ./...") {
		t.Fatalf("cell not tagged:\n%s", r.err.String())
	}
}

func TestRejectedEditIsNotShownAsSuccess(t *testing.T) {
	r := newRig(false, false)
	r.tool("edit_file", map[string]any{"path": "calc.py"}, event.ToolDetail{
		Output: "The user REJECTED this edit to calc.py; it was NOT written to disk and the file is unchanged."})
	if got := r.err.String(); got != "• Edit rejected calc.py (not written)\n" {
		t.Fatalf("got %q", got)
	}
}

// Replay (events only) must number cells exactly like the live run, where
// streamed text also ends an Explored batch: the agent's "say" marker carries
// that boundary into the trace.
func TestReplayNumberingMatchesLive(t *testing.T) {
	script := func(r *rig, withText bool) {
		r.tool("bash", map[string]any{"command": "ls"}, event.ToolDetail{Output: "a\nb\nc\nd\ne"})
		r.tool("read_file", map[string]any{"path": "a.go"}, event.ToolDetail{Output: "x"})
		if withText {
			r.p.TextWriter().Write([]byte("Now look at b."))
		}
		r.p.Emit(event.Event{Kind: "say"})
		r.tool("read_file", map[string]any{"path": "b.go"}, event.ToolDetail{Output: "y"})
		r.tool("bash", map[string]any{"command": "go test"}, event.ToolDetail{Output: "1\n2\n3\n4\n5"})
		r.p.Flush()
	}
	live, replay := newRig(true, false), newRig(false, false)
	live.p.BeginTurn()
	script(live, true)
	script(replay, false)
	if live.p.LastCell() != 4 || replay.p.LastCell() != 4 {
		t.Fatalf("cells live=%d replay=%d, want 4 each", live.p.LastCell(), replay.p.LastCell())
	}
	for i := 1; i <= 4; i++ {
		a, _ := live.p.Cell(i)
		b, _ := replay.p.Cell(i)
		if a != b {
			t.Fatalf("cell #%d differs:\nlive   %q\nreplay %q", i, a, b)
		}
	}
	live.p.EndTurn(Stats{})
}

// A note streamed before a tool batch must not suppress the status line for
// the whole batch.
func TestStatusLineReturnsAfterNote(t *testing.T) {
	r := newRig(true, false)
	r.p.BeginTurn()
	r.p.TextWriter().Write([]byte("I'll run the tests."))
	raw, _ := json.Marshal(map[string]any{"command": "go test ./..."})
	r.p.Emit(event.Event{Kind: "tool", Tool: &event.ToolDetail{CallID: "x", Name: "bash", Args: string(raw)}})
	if !strings.Contains(ansiRe.ReplaceAllString(r.err.String(), ""), "Running go test ./...") {
		t.Fatalf("no status line after the note: %q", r.err.String())
	}
	r.p.EndTurn(Stats{})
}

func TestArgumentsAreSanitized(t *testing.T) {
	r := newRig(true, false)
	r.p.BeginTurn()
	r.tool("read_file", map[string]any{"path": "a\x1b]52;c;cHduZWQ=\x07.go"}, event.ToolDetail{Output: "x"})
	r.tool("edit_file", map[string]any{"path": "b\x1b[2J.go"}, event.ToolDetail{Added: 1,
		Diff: "F b\x1b[2J.go\n+1 x\n"})
	r.p.EndTurn(Stats{})
	plain := ansiRe.ReplaceAllString(r.err.String(), "")
	for _, bad := range []string{"\x1b", "\x07", "]52;"} {
		if strings.Contains(plain, bad) || strings.Contains(r.err.String(), "]52;") {
			t.Fatalf("unsanitized %q in output: %q", bad, r.err.String())
		}
	}
	for i := 1; i <= r.p.LastCell(); i++ {
		if full, _ := r.p.Cell(i); strings.ContainsAny(full, "\x1b\x07") {
			t.Fatalf("cell #%d expansion unsanitized: %q", i, full)
		}
	}
}

func TestLiveOutputIsBoundedAndHandlesCR(t *testing.T) {
	c := &call{}
	c.addOutput(strings.Repeat("x", 1<<20))
	if len(c.partial) > maxPartial {
		t.Fatalf("partial grew to %d bytes", len(c.partial))
	}
	c.addOutput("\r 10%\r 50%\r 90%")
	if got := strings.TrimSpace(c.partial); got != "90%" {
		t.Fatalf("progress-bar tail = %q, want the latest frame", got)
	}
}

func TestStatusLineNeverWiderThanTerminal(t *testing.T) {
	r := newRig(true, false)
	r.p.o.Width = func() int { return 60 }
	r.p.BeginTurn()
	r.clock = r.clock.Add(2 * time.Hour)
	raw, _ := json.Marshal(map[string]any{"command": "make " + strings.Repeat("全", 40)})
	r.p.Emit(event.Event{Kind: "tool", Tool: &event.ToolDetail{CallID: "x", Name: "bash", Args: string(raw)}})
	r.p.Emit(event.Event{Kind: "toolout", Tool: &event.ToolDetail{CallID: "x", Output: strings.Repeat("y", 200) + "\n"}})
	r.p.mu.Lock()
	r.p.redraw()
	r.p.mu.Unlock()
	for _, frame := range strings.Split(r.err.String(), "\r\x1b[K") {
		if w := displayWidth(ansiRe.ReplaceAllString(frame, "")); w > 59 {
			t.Fatalf("status frame is %d columns on a 60-column terminal: %q", w, frame)
		}
	}
	r.p.EndTurn(Stats{})
}

func TestPausedCellsWaitForResume(t *testing.T) {
	r := newRig(false, false)
	r.p.Pause()
	r.tool("bash", map[string]any{"command": "true"}, event.ToolDetail{})
	if r.err.Len() != 0 {
		t.Fatalf("cell printed into a prompt: %q", r.err.String())
	}
	r.p.Resume()
	if !strings.Contains(r.err.String(), "• Ran true") {
		t.Fatalf("queued cell not printed on resume: %q", r.err.String())
	}
}

func TestSignalKilledCommandIsAFailure(t *testing.T) {
	r := newRig(false, false)
	r.tool("bash", map[string]any{"command": "sleep 100"}, event.ToolDetail{Err: true,
		Output: "exit error: signal: killed\n--- output ---\n"})
	if !strings.Contains(r.err.String(), "• Ran sleep 100 ✗ killed") {
		t.Fatalf("got %q", r.err.String())
	}
}

func TestBinaryAndTruncatedDiff(t *testing.T) {
	r := newRig(false, false)
	r.tool("write_file", map[string]any{"path": "out.pdf"}, event.ToolDetail{Diff: "F out.pdf\n!binary\n"})
	r.tool("edit_file", map[string]any{"path": "a.go"}, event.ToolDetail{Added: 1, Diff: "F a.go\n+1 x\n~\n…[truncated]\n"})
	got := r.err.String()
	if !strings.Contains(got, "• Edited out.pdf (binary)") || strings.Contains(got, "â") || strings.Contains(got, "truncated") {
		t.Fatalf("got %q", got)
	}
}

// Streamed text wraps at word boundaries with the hanging indent: no word is
// split across lines, and no line is wider than the terminal.
func TestStreamedTextWrapsAtWords(t *testing.T) {
	r := newRig(true, false)
	r.p.o.Width = func() int { return 24 }
	r.p.BeginTurn()
	w := r.p.TextWriter()
	for _, chunk := range []string{"Created notes.txt with num", "bers one to three, then ran ", "the command which printed them."} {
		w.Write([]byte(chunk))
	}
	r.p.EndTurn(Stats{})
	words := map[string]bool{}
	for _, l := range strings.Split(strings.TrimRight(r.out.String(), "\n"), "\n") {
		if displayWidth(l) > 23 {
			t.Fatalf("line wider than the terminal: %q", l)
		}
		if !strings.HasPrefix(l, "• ") && !strings.HasPrefix(l, "  ") {
			t.Fatalf("line without the hanging indent: %q", l)
		}
		for _, f := range strings.Fields(strings.TrimPrefix(l, "• ")) {
			words[f] = true
		}
	}
	for _, want := range []string{"numbers", "command", "printed"} {
		if !words[want] {
			t.Fatalf("%q was split across lines:\n%s", want, r.out.String())
		}
	}
}

func TestExpandPrevWalksCollapsedCells(t *testing.T) {
	r := newRig(false, false)
	if r.p.Expand(-1, true) {
		t.Fatal("nothing collapsed yet, but ExpandPrev printed something")
	}
	r.p.BeginTurn()
	r.tool("bash", map[string]any{"command": "seq 1 9\necho two-line command"}, event.ToolDetail{Output: "1\n2\n3\n4\n5\n6\n7\n8\n9"})
	r.tool("bash", map[string]any{"command": "true"}, event.ToolDetail{Output: "ok"})
	r.tool("bash", map[string]any{"command": "seq 10 19"}, event.ToolDetail{Output: "10\n11\n12\n13\n14\n15\n16\n17\n18\n19"})
	expand := func() string {
		r.err.Reset()
		if !r.p.Expand(-1, true) {
			t.Fatal("ExpandPrev found no collapsed cell")
		}
		return r.err.String()
	}
	if got := expand(); !strings.HasPrefix(got, "── #3 ──\n$ seq 10 19\n10\n") || !strings.Contains(got, "\n19\n") {
		t.Fatalf("first Ctrl-O should show #3 in full, got:\n%s", got)
	}
	if got := expand(); !strings.Contains(got, "$ seq 1 9\n  echo two-line command\n1\n") || !strings.Contains(got, "\n9\n") {
		t.Fatalf("second Ctrl-O should show #1 (whole command, all output), got:\n%s", got)
	}
	if got := expand(); !strings.HasPrefix(got, "── #3 ──") {
		t.Fatalf("past the oldest it should wrap to the newest, got:\n%s", got)
	}
	r.tool("bash", map[string]any{"command": "seq 20 29"}, event.ToolDetail{Output: "20\n21\n22\n23\n24\n25\n26\n27\n28\n29"})
	if got := expand(); !strings.HasPrefix(got, "── #4 ──") {
		t.Fatalf("a new collapsed cell should be shown first, got:\n%s", got)
	}
	// ↑/↓ after Ctrl-O: step without wrapping.
	if !r.p.Expand(-1, false) || !r.p.Expand(-1, false) {
		t.Fatal("↑ should reach #3 and then #1")
	}
	if r.p.Expand(-1, false) {
		t.Fatal("↑ past the oldest must not wrap")
	}
	r.err.Reset()
	if !r.p.Expand(+1, false) || !strings.HasPrefix(r.err.String(), "── #3 ──") {
		t.Fatalf("↓ after #1 should show #3, got:\n%s", r.err.String())
	}
	if !r.p.Expand(+1, false) || r.p.Expand(+1, false) {
		t.Fatal("↓ should reach #4 and stop there")
	}
}
