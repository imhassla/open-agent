package llm

import (
	"hash/fnv"
	"strings"
	"unicode"
)

// FinishRepetition is the finish reason of a reply that fell into a
// repetition loop — the same lines or sentences over and over, as a weak model
// sometimes does deep into a long task ("Let me read the file. I'll run
// bash." ×300) until the output limit. Only calls that ask for it
// (ChatOptions.DetectLoops) are watched. A streamed reply is cut off as soon
// as the loop is plain; its Usage is then empty (the stream was abandoned
// before the provider's usage chunk) and its Content/Reasoning hold what
// arrived, for an estimate of the bill.
const FinishRepetition = "repetition"

// Loop detection works on segments: lines, and sentences within a line. The
// reply is looping when its last segments are one block of 1–maxLoopPeriod
// segments repeated at least minLoopRepeats times in a row and the repeats
// span at least minLoopSpan characters (a short block needs more repeats).
// Segments without two letters (a row of numbers, a brace, a table rule) are
// ignored. Inside a fenced code block, where quoted logs and data repeat
// lines legitimately, only a much longer run counts.
const (
	maxLoopPeriod   = 32
	minLoopRepeats  = 8
	minLoopSpan     = 400
	minFenceRepeats = 30
	minFenceSpan    = 2000
	loopWindow      = 512 // segments remembered
	maxSegment      = 4096
)

// loopDetector watches a reply as it arrives. The zero value is ready.
type loopDetector struct {
	cur    strings.Builder // the unfinished segment
	fenced bool            // inside a ``` or ~~~ block
	hashes []uint64
	sizes  []int
	fence  []bool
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
		if d.segmentEnds(c) {
			d.push(d.cur.String())
			d.cur.Reset()
			if d.looped {
				return true
			}
		}
	}
	return false
}

// segmentEnds reports whether the byte just added ends a segment: a newline,
// a space after . ! ?, a CJK full stop, or an overlong run without either.
func (d *loopDetector) segmentEnds(c byte) bool {
	b := d.cur.String()
	switch {
	case c == '\n', len(b) >= maxSegment:
		return true
	case (c == ' ' || c == '\t') && len(b) >= 2:
		p := b[len(b)-2]
		return p == '.' || p == '!' || p == '?'
	}
	return strings.HasSuffix(b, "。") || strings.HasSuffix(b, "！") || strings.HasSuffix(b, "？")
}

// isFence reports a fenced-code delimiter line: ``` or ~~~ and an optional
// info string, nothing else (an inline ```x``` is not one).
func isFence(seg string) bool {
	for _, f := range []string{"```", "~~~"} {
		if rest, ok := strings.CutPrefix(seg, f); ok {
			return !strings.Contains(rest, f[:1]) && !strings.ContainsAny(rest, " \t")
		}
	}
	return false
}

func (d *loopDetector) push(seg string) {
	seg = strings.TrimSpace(seg)
	if isFence(seg) {
		d.fenced = !d.fenced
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
	d.fence = append(d.fence, d.fenced)
	if len(d.hashes) > loopWindow {
		d.hashes = d.hashes[len(d.hashes)-loopWindow:]
		d.sizes = d.sizes[len(d.sizes)-loopWindow:]
		d.fence = d.fence[len(d.fence)-loopWindow:]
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
		repeats, span := minLoopRepeats, minLoopSpan
		if d.fence[n-1] {
			repeats, span = minFenceRepeats, minFenceSpan
		}
		repeats = max(repeats, (span+block-1)/block)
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

// Looping reports whether a whole reply ENDS in a repetition loop (the check
// a non-streamed reply gets after the fact; a reply that quotes a loop and
// then goes on to explain it is fine).
func Looping(text string) bool {
	var d loopDetector
	for _, line := range strings.SplitAfter(text+"\n", "\n") {
		for i := 0; i < len(line); i++ {
			d.cur.WriteByte(line[i])
			if d.segmentEnds(line[i]) {
				d.push(d.cur.String())
				d.cur.Reset()
			}
		}
	}
	return d.check()
}
