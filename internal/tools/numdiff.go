package tools

import (
	"fmt"
	"strings"

	"github.com/sergi/go-diff/diffmatchpatch"
)

// numDiffContext is the unchanged lines kept around each change in NumberedDiff.
const numDiffContext = 2

// numDiffMaxLines caps NumberedDiff's body (the counts stay exact).
const numDiffMaxLines = 400

// NumberedDiff is a compact line diff for terminal display: one entry per line,
// "+N text" (added, N = new line number), "-N text" (removed, N = old line
// number), " N text" (context, new numbering) or "~" (a skipped unchanged run).
// It returns the body and the exact added/removed line counts.
func NumberedDiff(before, after string) (body string, added, removed int) {
	dmp := diffmatchpatch.New()
	a, b, lines := dmp.DiffLinesToChars(before, after)
	diffs := dmp.DiffCharsToLines(dmp.DiffMain(a, b, false), lines)

	var sb strings.Builder
	n := 0
	put := func(op byte, num int, text string) {
		if n >= numDiffMaxLines {
			return
		}
		n++
		if op == '~' {
			sb.WriteString("~\n")
			return
		}
		fmt.Fprintf(&sb, "%c%d %s\n", op, num, text)
	}
	oldNo, newNo := 1, 1
	for i, d := range diffs {
		ls := splitLines(d.Text)
		switch d.Type {
		case diffmatchpatch.DiffInsert:
			for _, l := range ls {
				put('+', newNo, l)
				newNo++
				added++
			}
		case diffmatchpatch.DiffDelete:
			for _, l := range ls {
				put('-', oldNo, l)
				oldNo++
				removed++
			}
		default:
			// Keep numDiffContext lines after the previous change and before the
			// next one; anything in between collapses to one "~".
			head, tail := i > 0, i < len(diffs)-1
			keep := make([]bool, len(ls))
			for j := range ls {
				keep[j] = (head && j < numDiffContext) || (tail && j >= len(ls)-numDiffContext)
			}
			gap := false
			for j, l := range ls {
				if keep[j] {
					put(' ', newNo+j, l)
					gap = false
				} else if !gap {
					put('~', 0, "")
					gap = true
				}
			}
			newNo += len(ls)
			oldNo += len(ls)
		}
	}
	return sb.String(), added, removed
}
