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
