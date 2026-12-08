package lineedit

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// run feeds the editor chunks (each its own read) and returns the result.
func run(t *testing.T, e *Editor, chunks ...string) (Result, error, string) {
	t.Helper()
	ch := make(chan []byte, len(chunks))
	for _, c := range chunks {
		ch <- []byte(c)
	}
	close(ch)
	var out strings.Builder
	e.In, e.Out, e.Fd = ch, &out, -1
	if e.Prompt == "" {
		e.Prompt = "› "
	}
	res, err := e.ReadLine("")
	return res, err, out.String()
}

func TestEditingKeys(t *testing.T) {
	cases := []struct {
		name   string
		chunks []string
		want   string
	}{
		{"plain", []string{"hello\r"}, "hello"},
		{"left + insert", []string{"helo", "\x1b[D", "l\r"}, "hello"},
		{"home/end", []string{"bc", "\x01", "a", "\x05", "d\r"}, "abcd"},
		{"backspace", []string{"abx", "\x7f", "c\r"}, "abc"},
		{"delete fwd", []string{"abxc", "\x1b[D\x1b[D", "\x1b[3~", "\r"}, "abc"},
		{"ctrl-w", []string{"foo bar", "\x17", "baz\r"}, "foo baz"},
		{"ctrl-u + yank", []string{"abc", "\x15", "x", "\x19\r"}, "xabc"},
		{"word left (alt-b)", []string{"one two", "\x1bb", "X\r"}, "one Xtwo"},
		{"ctrl-arrow word", []string{"one two", "\x1b[1;5D", "X\r"}, "one Xtwo"},
		{"backslash newline", []string{"a\\", "\r", "b\r"}, "a\nb"},
		{"alt-enter newline", []string{"a", "\x1b\r", "b\r"}, "a\nb"},
		{"kitty shift-enter", []string{"a", "\x1b[13;2u", "b\r"}, "a\nb"},
		{"up within lines", []string{"ab\ncd", "\x1b[A", "X\r"}, "abX\ncd"},
		{"utf8 split", []string{"при\xd0", "\xb2ет\r"}, "привет"},
		{"ctrl-c clears", []string{"junk", "\x03", "ok\r"}, "ok"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err, _ := run(t, &Editor{}, c.chunks...)
			if err != nil || res.Text != c.want {
				t.Fatalf("got %q err=%v, want %q", res.Text, err, c.want)
			}
		})
	}
}

func TestInterruptAndEOF(t *testing.T) {
	if _, err, _ := run(t, &Editor{}, "\x03"); !errors.Is(err, ErrInterrupt) {
		t.Fatalf("Ctrl-C on an empty line: %v", err)
	}
	if _, err, _ := run(t, &Editor{}, "\x04"); err != io.EOF {
		t.Fatalf("Ctrl-D on an empty line: %v", err)
	}
	if _, err, _ := run(t, &Editor{}, "abc"); err != io.EOF {
		t.Fatalf("closed input: %v", err)
	}
}

func TestPasteBecomesChip(t *testing.T) {
	big := "line1\nline2\nline3\n"
	res, err, out := run(t, &Editor{}, "fix this: ", pasteStart+big[:7], big[7:]+pasteEnd, " please\r")
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "fix this: "+big+" please" || res.Pastes != 1 {
		t.Fatalf("expanded text: %q (%d pastes)", res.Text, res.Pastes)
	}
	if !strings.Contains(out, "[Pasted text #1 +3 lines]") {
		t.Fatalf("chip not drawn: %q", out)
	}
	// Backspace removes the chip whole.
	res, _, _ = run(t, &Editor{}, pasteStart+"a\nb"+pasteEnd, "\x7f", "x\r")
	if res.Text != "x" {
		t.Fatalf("chip must delete as a unit: %q", res.Text)
	}
	// A short single-line paste is inline text.
	res, _, _ = run(t, &Editor{}, pasteStart+"short"+pasteEnd, "\r")
	if res.Text != "short" || res.Pastes != 0 {
		t.Fatalf("short paste: %q", res.Text)
	}
	// CRLF pastes are normalized.
	res, _, _ = run(t, &Editor{}, pasteStart+"a\r\nb"+pasteEnd, "\r")
	if res.Text != "a\nb" {
		t.Fatalf("crlf paste: %q", res.Text)
	}
}

func TestPastedImagePathAttaches(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "my shot.png")
	os.WriteFile(p, []byte("\x89PNG\r\n\x1a\nfake"), 0o644)
	res, err, out := run(t, &Editor{}, "what is this ", pasteStart+strings.ReplaceAll(p, " ", `\ `)+pasteEnd, "\r")
	if err != nil || len(res.Images) != 1 || res.Images[0].MIME != "image/png" || res.Text != "what is this [Image #1]" {
		t.Fatalf("got %+v err=%v", res, err)
	}
	if !strings.Contains(out, "[Image #1]") {
		t.Fatal("image chip not drawn")
	}
}

func TestClipboardImageCtrlV(t *testing.T) {
	e := &Editor{ClipboardImage: func() (Image, error) { return Image{MIME: "image/png", Data: []byte("x")}, nil }}
	res, _, _ := run(t, e, "see ", "\x16", "\r")
	if len(res.Images) != 1 || res.Text != "see [Image #1]" {
		t.Fatalf("got %+v", res)
	}
	e = &Editor{ClipboardImage: func() (Image, error) { return Image{}, errors.New("no image in the clipboard") }}
	_, _, out := run(t, e, "\x16", "x\r")
	if !strings.Contains(out, "no image in the clipboard") {
		t.Fatal("the error must show as a hint")
	}
}

// runTimed is run with the chunks sent gap apart, as typed.
func runTimed(t *testing.T, e *Editor, gap time.Duration, chunks ...string) (Result, error) {
	t.Helper()
	ch := make(chan []byte)
	go func() {
		for _, c := range chunks {
			ch <- []byte(c)
			time.Sleep(gap)
		}
		close(ch)
	}()
	e.In, e.Out, e.Fd = ch, io.Discard, -1
	return e.ReadLine("")
}

func TestHistoryNavigation(t *testing.T) {
	h := OpenHistory(filepath.Join(t.TempDir(), "h"), 10)
	h.Add("first")
	h.Add("second\nline")
	res, _, _ := run(t, &Editor{History: h}, "draft", "\x1b[1;5A", "\r")
	if res.Text != "second\nline" {
		t.Fatalf("Ctrl+Up recalls the last entry: %q", res.Text)
	}
	res, _, _ = run(t, &Editor{History: h}, "draft", "\x10", "\x10", "\x10", "\x0e", "\x0e", "\x0e", "\r")
	if res.Text != "draft" {
		t.Fatalf("Ctrl-N past the newest restores the draft: %q", res.Text)
	}
	reload := OpenHistory(h.path, 10)
	if e := reload.Entries(); len(e) != 3 || e[1] != "second\nline" {
		t.Fatalf("persisted: %q", e)
	}
}

func TestSlashCompletion(t *testing.T) {
	cmds := []string{"/model", "/manual", "/exit"}
	complete := func(p string) (out []string) {
		for _, c := range cmds {
			if strings.HasPrefix(c, p) {
				out = append(out, c)
			}
		}
		return
	}
	res, _, _ := run(t, &Editor{Complete: complete}, "/e", "\t", "\r")
	if res.Text != "/exit " {
		t.Fatalf("unique completion: %q", res.Text)
	}
	res, _, out := run(t, &Editor{Complete: complete}, "/m", "\t", "o\t", "\r")
	if res.Text != "/model " || !strings.Contains(out, "/model  /manual") {
		t.Fatalf("ambiguous completion: %q", res.Text)
	}
}

func TestLayoutWrapsByWidth(t *testing.T) {
	e := &Editor{Prompt: "› ", Width: func() int { return 12 }}
	e.buf = []rune("0123456789abcdef")
	e.pos = len(e.buf)
	e.tokens = map[rune]*token{}
	d := e.layout(12)
	if len(d.rows) != 2 || d.crow != 1 || d.ccol != 6 {
		t.Fatalf("wrap: rows=%q cursor=%d,%d", d.rows, d.crow, d.ccol)
	}
	e.buf = []rune("0123456789") // exactly fills the first row with the prompt
	e.pos = len(e.buf)
	d = e.layout(12)
	if d.crow != 1 || d.ccol != 0 {
		t.Fatalf("cursor after a full row goes to the next row: %d,%d", d.crow, d.ccol)
	}
}

// Live mode: Tab queues (but still completes a slash command), Shift-Left on
// an empty input takes the last queued input back, Esc goes to OnEsc, and the
// drawing goes to Render instead of the terminal.
func TestLiveModeHooks(t *testing.T) {
	var drawn [][]string
	e := &Editor{OnTab: func() bool { return true },
		Render: func(rows []string, _, _ int) { drawn = append(drawn, rows) }}
	res, err, out := run(t, e, "later", "\t")
	if err != nil || !res.Queued || res.Text != "later" {
		t.Fatalf("Tab: %+v err=%v", res, err)
	}
	if out != "" || len(drawn) == 0 {
		t.Fatalf("live editor wrote to Out (%q) or never rendered", out)
	}

	e = &Editor{OnTab: func() bool { return true }, Complete: func(string) []string { return []string{"/model"} }}
	if res, _, _ = run(t, e, "/mo", "\t", "\r"); res.Queued || res.Text != "/model " && res.Text != "/model" {
		t.Fatalf("Tab on a slash command must complete, got %+v", res)
	}

	e = &Editor{EditQueued: func() (Result, bool) { return Result{Text: "fix it"}, true }}
	if res, _, _ = run(t, e, "\x1b[1;2D", "!\r"); res.Text != "fix it!" {
		t.Fatalf("Shift-Left edit queued: %q", res.Text)
	}
	if res, _, _ = run(t, e, "ab", "\x1b[1;2D", "X\r"); res.Text != "aXb" {
		t.Fatalf("Shift-Left in text must move left: %q", res.Text)
	}

	escs := 0
	ch := make(chan []byte, 2)
	e = &Editor{OnEsc: func() bool { escs++; return true }, In: ch, Out: io.Discard, Fd: -1}
	ch <- []byte("\x1b")
	go func() { time.Sleep(150 * time.Millisecond); ch <- []byte("x\r") }()
	if res, _ := e.ReadLine(""); res.Text != "x" {
		t.Fatalf("after Esc: %q", res.Text)
	}
	if escs != 1 {
		t.Fatalf("OnEsc called %d times", escs)
	}

	e = &Editor{}
	res, _, _ = run(t, e, "\x1b[200~"+strings.Repeat("line\n", 30)+"\x1b[201~", "\r")
	if !strings.HasPrefix(res.Display, "[Pasted text #1") || strings.Count(res.Text, "\n") < 29 {
		t.Fatalf("Display %q / Text lines %d", res.Display, strings.Count(res.Text, "\n"))
	}
}

// A terminal with nothing to scroll (tmux, screen, Konsole/QTerminal with an
// empty scrollback) sends the mouse wheel as a burst of Up/Down keys: that
// must not walk the input history. Single presses, and two bunched together
// (a held key over SSH), still do.
// Ctrl-P twice walks two entries back; plain Up/Down never leave the input
// for the history (a terminal may send the mouse wheel as Up/Down), and
// inside a multi-line input they move the cursor between lines.
func TestPlainArrowsStayInTheInput(t *testing.T) {
	hist := func() *History {
		h := OpenHistory(filepath.Join(t.TempDir(), "h"), 10)
		h.Add("first")
		h.Add("second")
		return h
	}
	if res, _, _ := run(t, &Editor{History: hist()}, "draft", "\x10", "\x10", "\r"); res.Text != "first" {
		t.Fatalf("Ctrl-P twice = %q", res.Text)
	}
	if res, _, _ := run(t, &Editor{History: hist()}, "draft", "\x1b[1;5A", "\x1b[1;5B", "\r"); res.Text != "draft" {
		t.Fatalf("Ctrl+Up then Ctrl+Down = %q", res.Text)
	}
	res, _ := runTimed(t, &Editor{History: hist()}, 30*time.Millisecond, "draft", "\x1b[A", "\x1b[A", "\x1b[B", "\r")
	if res.Text != "draft" {
		t.Fatalf("plain Up/Down walked the history: %q", res.Text)
	}
	res, _ = runTimed(t, &Editor{History: hist()}, 30*time.Millisecond, "ab\x1b\rcd", "\x1b[A", "X", "\r")
	if res.Text != "abX\ncd" {
		t.Fatalf("Up inside a multi-line input = %q", res.Text)
	}
}

func TestWheelBurstIsNotHistory(t *testing.T) {
	h := OpenHistory(filepath.Join(t.TempDir(), "h"), 10)
	h.Add("first")
	h.Add("second")
	// A wheel burst inside a multi-line input does not move the cursor.
	res, _ := runTimed(t, &Editor{History: h}, 30*time.Millisecond, "l1\x1b\rl2\x1b\rl3", "\x1b[A\x1b[A\x1b[A", "X", "\r")
	if res.Text != "l1\nl2\nl3X" {
		t.Fatalf("a wheel burst moved the cursor: %q", res.Text)
	}
	res, _ = runTimed(t, &Editor{History: h}, 30*time.Millisecond, "draft", "\x1b[A\x1b[A\x1b[A", "\x1b[B\x1b[B\x1b[B\x1b[B\x1b[B", "\r")
	if res.Text != "draft" {
		t.Fatalf("wheel bursts changed the input to %q", res.Text)
	}
}

// runTimedThen sends burst gap apart, pauses as a person would, then sends last.
func runTimedThen(t *testing.T, e *Editor, gap time.Duration, burst []string, last string) (Result, error) {
	t.Helper()
	ch := make(chan []byte)
	go func() {
		for _, c := range burst {
			ch <- []byte(c)
			time.Sleep(gap)
		}
		time.Sleep(50 * time.Millisecond)
		ch <- []byte(last)
		close(ch)
	}()
	e.In, e.Out, e.Fd = ch, io.Discard, -1
	return e.ReadLine("")
}

func TestCtrlOExpandsWithoutTouchingInput(t *testing.T) {
	var calls []string
	e := &Editor{OnExpand: func(dir int, wrap bool) bool {
		calls = append(calls, fmt.Sprintf("%d/%v", dir, wrap))
		return true
	}}
	// Ctrl-O, ↑, ↓ walk the outputs; "x" leaves the mode and is typed; a
	// later ↑ is an ordinary key again (no expand).
	res, err, _ := run(t, e, "draft", "\x0f", "\x1b[A", "\x1b[B", "x", "\x1b[A", "\r")
	if err != nil || res.Text != "draftx" {
		t.Fatalf("text %q err %v, want draftx", res.Text, err)
	}
	if got := strings.Join(calls, " "); got != "-1/true -1/false 1/false" {
		t.Fatalf("OnExpand calls %q", got)
	}
}
