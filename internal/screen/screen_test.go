package screen

import (
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/vtest"
)

type termBuf struct{ v *vtest.VT }

func (t termBuf) Write(p []byte) (int, error) { t.v.Write(string(p)); return len(p), nil }

// expected is what the terminal must show: every committed line wrapped at
// cols, then the partial line, then the pane.
func expected(committed []string, partial string, pane []string, cols int) []string {
	var rows []string
	for _, l := range committed {
		rows = append(rows, Wrap(l, cols)...)
	}
	if partial != "" {
		rows = append(rows, Wrap(partial, cols)...)
	}
	return append(rows, pane...)
}

// TestScreenKeepsPaneUnderOutput writes random output (partial lines, line
// breaks, wide runes) under a pane that changes height, and checks after
// every write that the scrollback holds exactly the committed lines, the
// pane sits right under them, nothing is left below, and the cursor is on
// the pane's caret.
func TestScreenKeepsPaneUnderOutput(t *testing.T) {
	alphabet := []string{"a", "b", " ", "ж", "日", "🚀", "\n", "\n", "xyz", "\x1b[2mdim\x1b[0m"}
	for _, cols := range []int{10, 17, 40} {
		for seed := int64(1); seed <= 5; seed++ {
			rng := rand.New(rand.NewSource(seed*31 + int64(cols)))
			v := vtest.New(cols, 400)
			paneRows := []string{"› hi"}
			s := New(termBuf{v}, func() int { return cols }, func() int { return 400 }, func(int, int) Pane {
				return Pane{Rows: paneRows, CursorRow: len(paneRows) - 1, CursorCol: 2}
			})
			var committed []string
			cur := ""
			for step := 0; step < 150; step++ {
				var chunk strings.Builder
				for n := rng.Intn(4) + 1; n > 0; n-- {
					chunk.WriteString(alphabet[rng.Intn(len(alphabet))])
				}
				if rng.Intn(5) == 0 {
					n := rng.Intn(4) + 1
					paneRows = nil
					for i := range n {
						paneRows = append(paneRows, fmt.Sprintf("row%d", i))
					}
				}
				s.Write([]byte(chunk.String()))
				for _, r := range chunk.String() {
					if r == '\n' {
						committed = append(committed, cur)
						cur = ""
					} else {
						cur += string(r)
					}
				}
				want := expected(committed, cur, paneRows, cols)
				for i, w := range want {
					if got := strings.TrimRight(v.Row(i), " "); got != strings.TrimRight(stripSGR(w), " ") {
						t.Fatalf("cols=%d seed=%d step=%d row %d = %q, want %q", cols, seed, step, i, got, stripSGR(w))
					}
				}
				for r := len(want); r < v.H; r++ {
					if strings.TrimSpace(v.Row(r)) != "" {
						t.Fatalf("cols=%d seed=%d step=%d: garbage row %d: %q", cols, seed, step, r, v.Row(r))
					}
				}
				if wantR := len(want) - 1; v.R != wantR || v.C != 2 {
					t.Fatalf("cols=%d seed=%d step=%d: cursor %d,%d want %d,2", cols, seed, step, v.R, v.C, wantR)
				}
			}
			s.Close()
		}
	}
}

// A partial line too long for the rows left above the pane shows its tail.
func TestScreenClipsTallPartial(t *testing.T) {
	v := vtest.New(10, 6)
	s := New(termBuf{v}, func() int { return 10 }, func() int { return 6 }, func(int, int) Pane {
		return Pane{Rows: []string{"p1", "p2"}, CursorRow: 1, CursorCol: 0}
	})
	defer s.Close()
	s.Write([]byte(strings.Repeat("abcdefghij", 6) + "END"))
	if got := strings.TrimSpace(v.Row(v.R)); got != "p2" {
		t.Fatalf("cursor row %q, want the pane's last row", got)
	}
	if got := strings.TrimSpace(v.Row(v.R - 2)); got != "END" {
		t.Fatalf("partial tail = %q, want END right above the pane", got)
	}
}

func TestWrapAndClip(t *testing.T) {
	if got := Wrap("\x1b[1mabcdef\x1b[0m", 4); len(got) != 2 || stripSGR(got[1]) != "ef" {
		t.Fatalf("Wrap = %q", got)
	}
	if got := stripSGR(Clip("日本語テキスト", 7)); got != "日本語…" {
		t.Fatalf("Clip = %q", got)
	}
	if w := Width("\x1b]8;;http://x\x07link\x1b]8;;\x07"); w != 4 {
		t.Fatalf("Width with OSC = %d", w)
	}
}

func stripSGR(s string) string {
	var b strings.Builder
	forGlyphs(s, func(g string, w int) {
		if w > 0 {
			b.WriteString(g)
		}
	})
	return b.String()
}

// A huge line without a newline and a long progress bar stay cheap: the
// partial line is kept short, and what the screen shows is unchanged.
func TestScreenLongPartialStaysShort(t *testing.T) {
	pane := func(int, int) Pane { return Pane{Rows: []string{"› "}, CursorRow: 0, CursorCol: 2} }
	fast := New(io.Discard, func() int { return 40 }, func() int { return 30 }, pane)
	start := time.Now()
	for i := 0; i < 4096; i++ {
		fast.Write([]byte(fmt.Sprintf("\rprogress %d%%", i)))
	}
	for i := 0; i < 4096; i++ {
		fast.Write([]byte(strings.Repeat("y", 128)))
	}
	if len(fast.partial) > maxPartial+128 {
		t.Fatalf("partial grew to %d bytes", len(fast.partial))
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
	fast.Close()

	v := vtest.New(40, 30)
	s := New(termBuf{v}, func() int { return 40 }, func() int { return 30 }, pane)
	defer s.Close()
	for i := 0; i < 50; i++ {
		s.Write([]byte(fmt.Sprintf("\rprogress %d%%", i)))
	}
	s.Write([]byte("\n"))
	for i := 0; i < 40; i++ {
		s.Write([]byte(strings.Repeat("y", 128)))
	}
	s.Write([]byte("\nend\n"))
	if got := strings.TrimSpace(v.Row(v.R - 1)); got != "end" {
		t.Fatalf("row above the pane = %q", got)
	}
	if got := strings.TrimSpace(v.Row(v.R - 2)); got != strings.Repeat("y", 40) {
		t.Fatalf("wrapped tail row = %q", got)
	}
	for r := 0; r < v.R; r++ {
		if strings.HasPrefix(v.Row(r), "progress") {
			if got := strings.TrimSpace(v.Row(r)); got != "progress 49%" {
				t.Fatalf("progress row = %q", got)
			}
		}
	}
}
