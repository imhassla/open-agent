package llm

import (
	"hash/fnv"
	"strings"
	"unicode"
)

// FinishRepetition is the finish reason of a reply that fell into a
// repetition loop — the same lines or sentences over and over, as a weak model
// sometimes does deep into a long task ("Let me read the file. I'll run
// bash." ×300) until the output limit. A streamed reply is cut off as soon as
// the loop is plain; its text is garbage and its Usage is empty (the stream
// was abandoned before the provider's usage chunk).
const FinishRepetition = "repetition"

// Loop detection works on segments: lines, and sentences within a line. The
// reply is looping when its last segments are one block of 1–maxLoopPeriod
// segments repeated at least minLoopRepeats times in a row and the repeats
// span at least minLoopSpan characters (so a short block needs more repeats).
// Segments without two letters (a row of numbers, a brace, a table rule) are
// ignored, and so is everything inside ``` fences: legitimate data, quoted
// logs and code repeat lines.
const (
	maxLoopPeriod  = 16
	minLoopRepeats = 6
	minLoopSpan    = 240
	loopWindow     = 256 // segments remembered
)

// loopDetector watches a reply as it arrives. The zero value is ready.
type loopDetector struct {
	cur    strings.Builder // the unfinished segment
	fenced bool            // inside a ``` block
	hashes []uint64
	sizes  []int
	looped bool
}

// feed adds a chunk of the reply and reports whether it is looping.
func (d *loopDetector) feed(s string) bool {
	if d.looped {
		return true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		d.cur.WriteByte(c)
		end := c == '\n'
		// A sentence ends at . ! ? followed by a space (the space is
		// the next byte; only look when it is already here).
		if (c == ' ' || c == '\t') && d.cur.Len() >= 2 {
			b := d.cur.String()
			if p := b[len(b)-2]; p == '.' || p == '!' || p == '?' {
				end = true
			}
		}
		if end {
			d.push(d.cur.String())
			d.cur.Reset()
			if d.looped {
				return true
			}
		}
	}
	return false
}

func (d *loopDetector) push(seg string) {
	seg = strings.TrimSpace(seg)
	if strings.HasPrefix(seg, "```") {
		d.fenced = !d.fenced
		return
	}
	if d.fenced {
		return
	}
	letters := 0
	for _, r := range seg {
		if unicode.IsLetter(r) {
			if letters++; letters >= 2 {
				break
			}
		}
	}
	if letters < 2 {
		return
	}
	h := fnv.New64a()
	h.Write([]byte(seg))
	d.hashes = append(d.hashes, h.Sum64())
	d.sizes = append(d.sizes, len(seg))
	if len(d.hashes) > loopWindow {
		d.hashes = d.hashes[len(d.hashes)-loopWindow:]
		d.sizes = d.sizes[len(d.sizes)-loopWindow:]
	}
	d.looped = d.check()
}

// check reports whether the remembered segments end in a loop.
func (d *loopDetector) check() bool {
	n := len(d.hashes)
	for q := 1; q <= maxLoopPeriod && q*minLoopRepeats <= n; q++ {
		block := 0
		for _, sz := range d.sizes[n-q:] {
			block += sz
		}
		repeats := max(minLoopRepeats, (minLoopSpan+block-1)/block)
		if q*repeats > n {
			continue
		}
		periodic := true
		for i := n - q*(repeats-1); i < n; i++ {
			if d.hashes[i] != d.hashes[i-q] {
				periodic = false
				break
			}
		}
		if periodic {
			return true
		}
	}
	return false
}

// Looping reports whether a whole reply ends in a repetition loop (the
// check a non-streamed reply gets after the fact).
func Looping(text string) bool {
	var d loopDetector
	return d.feed(text + "\n")
}
