package lineedit

import (
	"fmt"
	"math/rand"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/imhassla/open-agent/internal/termwidth"
)

// vt is a minimal terminal: autowrap with a pending-wrap state, CR, LF with
// scrolling, CUU/CUF, ED (clear to end of screen), SGR ignored. Wide runes
// take two cells.
type vt struct {
	w, h    int
	cells   [][]string
	r, c    int
	pending bool
}

func newVT(w, h int) *vt {
	v := &vt{w: w, h: h}
	for i := 0; i < h; i++ {
		v.cells = append(v.cells, make([]string, w))
	}
	return v
}

func (v *vt) lf() {
	if v.r == v.h-1 {
		v.cells = append(v.cells[1:], make([]string, v.w))
	} else {
		v.r++
	}
}

var csiRe = regexp.MustCompile(`^\x1b\[([0-9;?]*)([A-Za-z])`)

func (v *vt) write(s string) {
	for len(s) > 0 {
		if m := csiRe.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			if n == 0 {
				n = 1
			}
			switch m[2] {
			case "A":
				v.r = max(v.r-n, 0)
				v.pending = false
			case "C":
				v.c = min(v.c+n, v.w-1)
				v.pending = false
			case "J":
				for c := v.c; c < v.w; c++ {
					v.cells[v.r][c] = ""
				}
				for r := v.r + 1; r < v.h; r++ {
					v.cells[r] = make([]string, v.w)
				}
			}
			s = s[len(m[0]):]
			continue
		}
		r, size := []rune(s)[0], len(string([]rune(s)[0]))
		s = s[size:]
		switch r {
		case '\r':
			v.c, v.pending = 0, false
			continue
		case '\n':
			v.lf()
			v.pending = false
			continue
		}
		w := termwidth.Rune(r)
		if w == 0 {
			continue
		}
		if v.pending || v.c+w > v.w {
			v.c, v.pending = 0, false
			v.lf()
		}
		v.cells[v.r][v.c] = string(r)
		if w == 2 {
			v.cells[v.r][v.c+1] = ""
		}
		v.c += w
		if v.c >= v.w {
			v.c, v.pending = v.w-1, true
		}
	}
}

func (v *vt) row(i int) string {
	var b strings.Builder
	for _, c := range v.cells[i] {
		b.WriteString(c)
	}
	return b.String()
}

var sgrRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// TestScreenFuzz types random keys (ASCII, Cyrillic, CJK, emoji, tabs,
// controls, newlines, chips, edits, moves) at several widths and checks after
// EVERY key that the emulated screen shows exactly the expected rows, nothing
// below them, and the cursor where layout says.
func TestScreenFuzz(t *testing.T) {
	alphabet := []string{"a", "b", "z", " ", "п", "ж", "日", "本", "🚀", "✅", "⭐", "😀", "\t", "x"}
	for _, cols := range []int{8, 13, 20, 23, 31, 40} {
		for seed := int64(1); seed <= 4; seed++ {
			rng := rand.New(rand.NewSource(seed*100 + int64(cols)))
			v := newVT(cols, 200)
			var out strings.Builder
			e := &Editor{Prompt: "› ", Width: func() int { return cols }, Height: func() int { return 200 }, Out: &out, Fd: -1}
			e.buf, e.tokens, e.nextTok = nil, map[rune]*token{}, tokenBase
			e.redraw()
			for step := 0; step < 160; step++ {
				switch k := rng.Intn(20); {
				case k < 11:
					for _, r := range alphabet[rng.Intn(len(alphabet))] {
						e.insert(r)
					}
				case k == 11:
					e.insert('\n')
				case k == 12:
					e.paste(strings.Repeat("line\n", 1+rng.Intn(3))+"end", false)
				case k == 13:
					e.paste(strings.Repeat("y", 30), true) // a chip label wider than narrow terminals
				case k == 14 && e.pos > 0:
					e.removeRange(e.pos-1, e.pos)
				case k == 15 && e.pos > 0:
					e.pos--
				case k == 16 && e.pos < len(e.buf):
					e.pos++
				case k == 17:
					e.vertical(-1)
				case k == 18:
					e.vertical(+1)
				default:
					e.pos = e.lineStart(e.pos)
				}
				out.Reset()
				e.redraw()
				v.write(out.String())
				d := e.layout(cols)
				start := v.r - e.cursorRow
				for i, want := range d.rows {
					want = strings.TrimRight(sgrRe.ReplaceAllString(want, ""), " ")
					if got := strings.TrimRight(v.row(start+i), " "); got != want {
						t.Fatalf("cols=%d seed=%d step=%d row %d:\n got %q\nwant %q\nbuf=%q", cols, seed, step, i, got, want, string(e.buf))
					}
				}
				for r := start + len(d.rows); r < v.h; r++ {
					if strings.TrimSpace(v.row(r)) != "" {
						t.Fatalf("cols=%d seed=%d step=%d: garbage row %d: %q", cols, seed, step, r-start, v.row(r))
					}
				}
				if start > 0 && strings.TrimSpace(v.row(start-1)) != "" {
					t.Fatalf("cols=%d seed=%d step=%d: stale row above the input: %q", cols, seed, step, v.row(start-1))
				}
				if v.r-start != d.crow || v.c != d.ccol {
					t.Fatalf("cols=%d seed=%d step=%d: cursor at %d,%d want %d,%d (buf=%q pos=%d)", cols, seed, step, v.r-start, v.c, d.crow, d.ccol, string(e.buf), e.pos)
				}
			}
		}
	}
}

func TestTallInputScrollsInAWindow(t *testing.T) {
	v := newVT(30, 10)
	var out strings.Builder
	e := &Editor{Prompt: "› ", Width: func() int { return 30 }, Height: func() int { return 10 }, Out: &out, Fd: -1}
	e.tokens, e.nextTok = map[rune]*token{}, tokenBase
	for i := 0; i < 40; i++ {
		for _, r := range fmt.Sprintf("line %02d\n", i) {
			e.insert(r)
		}
	}
	e.redraw()
	v.write(out.String())
	for i := 0; i < 40; i++ { // 41 lines: the buffer ends with a newline
		out.Reset()
		e.vertical(-1)
		e.redraw()
		v.write(out.String())
	}
	if e.lineStart(e.pos) != 0 || !strings.Contains(v.row(v.r), "line 00") {
		t.Fatalf("editing line 00 must be visible on the cursor row, got %q", v.row(v.r))
	}
	screen := ""
	for i := 0; i < v.h; i++ {
		screen += v.row(i) + "\n"
	}
	if !strings.Contains(screen, "↓ ") || strings.Count(screen, "line 00") != 1 {
		t.Fatalf("window markers / no duplicated rows:\n%s", screen)
	}
}

func TestControlsNeverReachTheTerminal(t *testing.T) {
	var out strings.Builder
	e := &Editor{Prompt: "› ", Out: &out, Fd: -1, Width: func() int { return 80 }}
	e.tokens, e.nextTok = map[rune]*token{}, tokenBase
	e.buf = []rune("x\x1b]0;PWNED\x07 \x1b[2J\u009b2J")
	e.pos = len(e.buf)
	e.redraw()
	if strings.Contains(out.String(), "\x1b]") || strings.Contains(out.String(), "\x07") || strings.Contains(out.String(), "\u009b") {
		t.Fatalf("raw control bytes written: %q", out.String())
	}
	if !strings.Contains(out.String(), "^[]0;PWNED^G") {
		t.Fatalf("controls must show as ^X: %q", out.String())
	}
}

func TestYankRecreatesChips(t *testing.T) {
	// cut a chip in one input, yank it in the next: the OLD text comes back,
	// and a new paste does not alias it.
	h := &Editor{}
	res, _, _ := run(t, h, pasteStart+"OLD1\nOLD2"+pasteEnd, "\x15", "\x03")
	_ = res
	res, _, _ = run(t, h, "\x19", pasteStart+"NEW1\nNEW2"+pasteEnd, "\r")
	if res.Text != "OLD1\nOLD2NEW1\nNEW2" {
		t.Fatalf("got %q", res.Text)
	}
}

func TestSplitPasteStartStaysAPaste(t *testing.T) {
	// "\x1b[20" then "0~…" a moment later: still one paste, its "\r" a line
	// break — not keys that would submit "abc" on its own.
	var out strings.Builder
	ch := make(chan []byte, 4)
	ch <- []byte("\x1b[20")
	go func() {
		time.Sleep(100 * time.Millisecond)
		ch <- []byte("0~abc\rdef" + pasteEnd)
		ch <- []byte("\r")
		close(ch)
	}()
	e := &Editor{In: ch, Out: &out, Fd: -1, Prompt: "› "}
	res, err := e.ReadLine("")
	if err != nil || res.Text != "abc\ndef" {
		t.Fatalf("split paste start: %q err=%v", res.Text, err)
	}
}
