package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/imhassla/open-agent/internal/lineedit"
)

// ttyInput is the single owner of an interactive stdin. While the line
// editor runs (editing=true) the terminal is in raw mode and every read goes
// to the editor as raw bytes; otherwise (a turn is running, the terminal is
// in cooked mode) reads are complete lines and go out as inputLine — the
// approval prompts and type-ahead keep working exactly as with the plain
// line pump.
type ttyInput struct {
	raw     chan []byte
	lines   chan inputLine
	editing atomic.Bool
	closed  atomic.Bool // stdin ended (set before the channels close)
}

func startTTYInput() *ttyInput {
	t := &ttyInput{raw: make(chan []byte, 256), lines: make(chan inputLine, 256)}
	go t.pump()
	return t
}

func (t *ttyInput) pump() {
	buf := make([]byte, 64*1024)
	var partial []byte
	for {
		n, err := os.Stdin.Read(buf)
		if n > 0 {
			chunk := append([]byte(nil), buf[:n]...)
			if t.editing.Load() {
				t.raw <- chunk
			} else {
				// Cooked mode delivers whole lines; a read that raced the switch
				// out of raw mode may end in "\r" (Enter without ICRNL).
				partial = append(partial, chunk...)
				for {
					i := strings.IndexAny(string(partial), "\r\n")
					if i < 0 {
						break
					}
					t.lines <- inputLine{text: string(partial[:i]) + "\n", at: time.Now()}
					partial = partial[i+1:]
				}
			}
		}
		if err != nil {
			if len(partial) > 0 {
				t.lines <- inputLine{text: string(partial), at: time.Now()}
			}
			t.closed.Store(true)
			t.lines <- inputLine{err: err, at: time.Now()}
			close(t.lines)
			close(t.raw)
			return
		}
	}
}

// newEditor builds the session's line editor over in.
func newEditor(in *ttyInput, color bool) *lineedit.Editor {
	return &lineedit.Editor{
		In: in.raw, Out: os.Stderr, Fd: int(os.Stdin.Fd()),
		Prompt: "› ", PromptStyle: "1", Color: color,
		Width:          termWidth,
		Height:         termHeight,
		History:        lineedit.OpenHistory(filepath.Join(homeDir(), ".open-agent", "input_history.jsonl"), 500),
		Complete:       completeSlash,
		ClipboardImage: lineedit.ClipboardImage,
	}
}

// slashCommands are the session's commands, for Tab completion.
var slashCommands = []string{
	"/ask", "/auto", "/code", "/cost", "/do", "/exit", "/family", "/help", "/manual", "/model",
	"/research", "/reset", "/rewind", "/route", "/show", "/skills", "/verbose",
}

func completeSlash(prefix string) []string {
	var out []string
	for _, c := range slashCommands {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	sort.Strings(out)
	return out
}
