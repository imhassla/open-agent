package lineedit

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

func TestHistoryNavigation(t *testing.T) {
	h := OpenHistory(filepath.Join(t.TempDir(), "h"), 10)
	h.Add("first")
	h.Add("second\nline")
	res, _, _ := run(t, &Editor{History: h}, "draft", "\x1b[A", "\r")
	if res.Text != "second\nline" {
		t.Fatalf("up recalls the last entry: %q", res.Text)
	}
	res, _, _ = run(t, &Editor{History: h}, "draft", "\x1b[A", "\x1b[A", "\x1b[A", "\x1b[B", "\x1b[B", "\x1b[B", "\r")
	if res.Text != "draft" {
		t.Fatalf("down past the newest restores the draft: %q", res.Text)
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
	out, crow, ccol, erow, _ := e.layout(12)
	if erow != 1 || crow != 1 || ccol != 6 || strings.Count(out, "\r\n") != 1 {
		t.Fatalf("wrap: rows=%d cursor=%d,%d out=%q", erow, crow, ccol, out)
	}
	e.buf = []rune("0123456789") // exactly fills the first row with the prompt
	e.pos = len(e.buf)
	_, crow, ccol, _, _ = e.layout(12)
	if crow != 1 || ccol != 0 {
		t.Fatalf("cursor after a full row goes to the next row: %d,%d", crow, ccol)
	}
}
