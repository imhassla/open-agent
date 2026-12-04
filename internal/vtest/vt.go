// Package vtest is a tiny terminal emulator for tests that check what a
// cursor-addressing renderer leaves on the screen.
package vtest

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/imhassla/open-agent/internal/termwidth"
)

// VT is a minimal terminal: autowrap with a pending-wrap state, CR, LF with
// scrolling, CUU/CUF, ED (clear to end of screen), SGR ignored. Wide runes
// take two cells.
type VT struct {
	W, H    int
	cells   [][]string
	R, C    int // cursor row and column
	pending bool
}

// New returns a blank w×h terminal.
func New(w, h int) *VT {
	v := &VT{W: w, H: h}
	for i := 0; i < h; i++ {
		v.cells = append(v.cells, make([]string, w))
	}
	return v
}

func (v *VT) lf() {
	if v.R == v.H-1 {
		v.cells = append(v.cells[1:], make([]string, v.W))
	} else {
		v.R++
	}
}

var csiRe = regexp.MustCompile(`^\x1b\[([0-9;?]*)([A-Za-z])`)

// Write interprets s.
func (v *VT) Write(s string) {
	for len(s) > 0 {
		if m := csiRe.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			if n == 0 {
				n = 1
			}
			switch m[2] {
			case "A":
				v.R = max(v.R-n, 0)
				v.pending = false
			case "C":
				v.C = min(v.C+n, v.W-1)
				v.pending = false
			case "J":
				for c := v.C; c < v.W; c++ {
					v.cells[v.R][c] = ""
				}
				for r := v.R + 1; r < v.H; r++ {
					v.cells[r] = make([]string, v.W)
				}
			}
			s = s[len(m[0]):]
			continue
		}
		r, size := []rune(s)[0], len(string([]rune(s)[0]))
		s = s[size:]
		switch r {
		case '\r':
			v.C, v.pending = 0, false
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
		if v.pending || v.C+w > v.W {
			v.C, v.pending = 0, false
			v.lf()
		}
		v.cells[v.R][v.C] = string(r)
		if w == 2 {
			v.cells[v.R][v.C+1] = ""
		}
		v.C += w
		if v.C >= v.W {
			v.C, v.pending = v.W-1, true
		}
	}
}

// Row is row i's text.
func (v *VT) Row(i int) string {
	var b strings.Builder
	for _, c := range v.cells[i] {
		b.WriteString(c)
	}
	return b.String()
}
