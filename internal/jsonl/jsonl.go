// Package jsonl is a stdlib-only leaf that streams newline-delimited data
// (JSON Lines and friends) without ever buffering an unbounded line.
//
// Unlike bufio.Scanner it has no fixed token ceiling: lines up to a caller
// supplied limit are delivered intact, and anything longer is dropped on the
// floor while the reader keeps consuming bytes until the next newline. That
// keeps a single pathological line from either aborting the stream or blowing
// up memory.
package jsonl

import (
	"bufio"
	"io"
)

// DefaultMaxLine is the default maximum line length in bytes. Lines longer
// than this are skipped rather than buffered whole.
const DefaultMaxLine = 64 << 20

// readBufSize is the size of the bufio.Reader window. It is deliberately much
// smaller than DefaultMaxLine so that ordinary lines are served straight out
// of the reader's buffer with no copying.
const readBufSize = 64 << 10

// ForEachLine streams r line by line using a bufio.Reader (not bufio.Scanner),
// calling fn for every line in order, including blank lines. The line passed to
// fn has the trailing "\n" and an optional preceding "\r" removed; the slice is
// only valid during the call (callers copy if they keep it). If fn returns
// false, iteration stops early with a nil error.
//
// A line longer than maxLine bytes (DefaultMaxLine is used when maxLine <= 0)
// is discarded without being buffered whole: the remaining bytes are read and
// dropped until the next '\n', the line is counted in skipped, and fn is not
// called for it. A final line without a trailing newline is still delivered.
// Lines of any length up to maxLine are delivered intact.
//
// A read error other than io.EOF is returned as err; lines read before it were
// already delivered. EOF is not an error.
func ForEachLine(r io.Reader, maxLine int, fn func(line []byte) bool) (skipped int, err error) {
	if maxLine <= 0 {
		maxLine = DefaultMaxLine
	}

	br := bufio.NewReaderSize(r, readBufSize)

	// acc accumulates the pieces of a line that did not fit in the reader's
	// buffer. It is reused across lines so steady-state streaming does not
	// allocate per line.
	var acc []byte
	// dropping is set once the current line is known to exceed maxLine; from
	// then on its bytes are consumed and thrown away.
	dropping := false

	for {
		chunk, rerr := br.ReadSlice('\n')

		if rerr == bufio.ErrBufferFull {
			// The line continues past the reader's buffer.
			if !dropping {
				// Allow for the trailing "\r\n" so a line of exactly
				// maxLine content bytes is still delivered intact.
				if len(acc)+len(chunk) > maxLine+2 {
					dropping = true
					acc = acc[:0]
				} else {
					acc = append(acc, chunk...)
				}
			}
			continue
		}

		// chunk is the final piece of the current line (possibly empty when
		// the stream ends right after a newline).
		switch {
		case dropping:
			dropping = false
			acc = acc[:0]
			skipped++
		case len(chunk) > 0 || len(acc) > 0:
			line := chunk
			if len(acc) > 0 {
				acc = append(acc, chunk...)
				line = acc
			}
			line = trimEOL(line)
			if len(line) > maxLine {
				skipped++
			} else if !fn(line) {
				return skipped, nil
			}
			acc = acc[:0]
		}

		if rerr != nil {
			if rerr == io.EOF {
				return skipped, nil
			}
			return skipped, rerr
		}
	}
}

// trimEOL removes a trailing "\n" and, when it was preceded by one, the "\r"
// of a CRLF pair.
func trimEOL(b []byte) []byte {
	if n := len(b); n > 0 && b[n-1] == '\n' {
		b = b[:n-1]
		if n := len(b); n > 0 && b[n-1] == '\r' {
			b = b[:n-1]
		}
	}
	return b
}
