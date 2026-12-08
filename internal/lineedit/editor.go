// Package lineedit is the interactive session's input line: a small raw-mode
// editor with cursor movement, multi-line input, history, slash-command
// completion, and paste handling in the style of modern agent CLIs — a large
// or multi-line paste collapses to a chip like "[Pasted text #1 +42 lines]"
// (its full text is what gets sent), and Ctrl-V attaches the clipboard's image
// as "[Image #1]". A chip is one unit in the buffer: the cursor steps over it
// and Backspace removes it whole.
//
// The terminal is in a cbreak-like mode only while a line is being edited
// (no echo, no line buffering, no signals — Ctrl-C arrives as a key), with
// output processing left on so the rest of the program prints normally.
package lineedit

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

var (
	activeMu      sync.Mutex
	activeRestore func()
)

func setActive(f func()) {
	activeMu.Lock()
	activeRestore = f
	activeMu.Unlock()
}

// Restore puts the terminal back into its normal mode if an editor is
// active — for exit paths that bypass ReadLine's own restore (os.Exit from a
// signal handler).
func Restore() {
	activeMu.Lock()
	f := activeRestore
	activeRestore = nil
	activeMu.Unlock()
	if f != nil {
		f()
	}
}

// ErrInterrupt is returned when Ctrl-C is pressed on an empty line.
var ErrInterrupt = errors.New("interrupt")

// Image is an attached picture.
type Image struct {
	MIME string
	Data []byte
}

// Result is a submitted input.
type Result struct {
	Text   string  // what to send: pasted text expanded, images as "[Image #N]"
	Images []Image // attached images, in [Image #N] order
	Pastes int     // collapsed pastes in the input
	// Display is the input as it was shown (chips as their labels), for
	// echoing it back without dumping a whole paste.
	Display string
	// Queued is set when Tab submitted it (OnTab): run it after the current
	// turn instead of now.
	Queued bool
}

// Editor reads one input at a time. Fields are set by the caller; the zero
// values of the optional ones are safe.
type Editor struct {
	In          <-chan []byte // raw stdin chunks (a single reader goroutine owns the fd)
	Out         io.Writer
	Prompt      string
	PromptStyle string // ANSI SGR code for the prompt ("" = plain)
	Color       bool
	Width       func() int
	Height      func() int // terminal rows (an input taller than this scrolls in a window)
	History     *History
	// Complete returns completions for a slash-command prefix ("/mo" → "/model").
	Complete func(prefix string) []string
	// ClipboardImage reads an image from the system clipboard (Ctrl-V).
	ClipboardImage func() (Image, error)
	// Fd is the terminal to switch into raw mode while editing (-1: don't).
	Fd int

	// Live mode: the editor is one part of a pinned bottom pane (see package
	// screen) and keeps running while a turn does.
	//
	// Render, when set, receives every drawing — rows (each at most Width
	// wide) and the caret's row and column — instead of the editor writing to
	// Out; a submitted input is not left on screen (the caller echoes it).
	Render func(rows []string, crow, ccol int)
	// OnClear handles Ctrl-L when set (the pane owner clears the screen).
	OnClear func()
	// OnSuspend handles Ctrl-Z when set: with the terminal in raw mode for
	// the whole session the key reaches the editor instead of the kernel.
	OnSuspend func()
	// OnTab, when set and true, makes Tab submit the input as Queued (Tab
	// still completes a slash command).
	OnTab func() bool
	// OnEsc handles Esc; it returns true when it used the key.
	OnEsc func() bool
	// OnExpand, when set, shows a collapsed output in full and reports
	// whether there was one: dir -1 the one before the last shown (the newest
	// when none was), +1 the one after it; wrap lets -1 go round from the
	// oldest to the newest. Ctrl-O calls it with -1 and wrap, then ↑/↓ step
	// with -1/+1 until another key.
	OnExpand func(dir int, wrap bool) bool
	// EditQueued, on Shift-Left or Alt-Up with an empty input, takes back the
	// most recently queued input to edit it again.
	EditQueued func() (Result, bool)

	buf       []rune
	pos       int
	tokens    map[rune]*token
	nextTok   rune
	pastes    int
	images    int
	cursorRow int
	hint      string
	expanding bool // after Ctrl-O: ↑/↓ walk collapsed outputs
	kill      []rune
	killTok   map[rune]*token // chips in the kill buffer (re-created on yank)
	histIdx   int
	draft     []rune
	pending   []byte
	pasteCont bool   // a bracketed paste timed out mid-way: its rest is still coming
	lastPaste *token // the chip a continued paste appends to
}

type token struct {
	label string
	text  string // pasted text (expanded on submit)
	img   *Image
	n     int // image number
}

// Tokens live in Unicode's supplementary private use area, one rune each.
const tokenBase = rune(0xF0000)

func (e *Editor) cols() int {
	if e.Width != nil {
		if w := e.Width(); w >= 4 {
			return w
		}
	}
	return 80
}

func (e *Editor) write(s string) { io.WriteString(e.Out, s) }

// ReadLine edits one input until Enter (Result), Ctrl-C on an empty line
// (ErrInterrupt) or Ctrl-D on an empty line / closed input (io.EOF). prefill
// seeds the buffer (text typed before the prompt appeared).
func (e *Editor) ReadLine(prefill string) (Result, error) {
	e.buf, e.pos, e.hint, e.cursorRow = []rune(prefill), len([]rune(prefill)), "", 0
	e.tokens, e.nextTok, e.pastes, e.images = map[rune]*token{}, tokenBase, 0, 0
	e.histIdx, e.draft, e.lastPaste = -1, nil, nil
	restore := e.enterRaw()
	defer restore()
	e.redraw()
	for {
		k, err := e.nextKey()
		if err != nil {
			e.finish()
			return Result{}, err
		}
		done, res, rerr := e.handle(k)
		if done {
			return res, rerr
		}
		e.redraw()
	}
}

// HasPending reports whether input bytes are left over from the last
// ReadLine (typed after its Enter) — they come before anything typed later.
func (e *Editor) HasPending() bool { return len(e.pending) > 0 }

// pasteWait bounds the wait for the rest of a bracketed paste; past it the
// text so far is taken as a paste and the rest still joins it (pasteCont).
const pasteWait = 5 * time.Second

// nextKey returns the next complete key, reading more input as needed.
func (e *Editor) nextKey() (key, error) {
	for {
		if e.pasteCont {
			if i := strings.Index(string(e.pending), pasteEnd); i >= 0 {
				text := string(e.pending[:i])
				e.pending = e.pending[i+len(pasteEnd):]
				e.pasteCont = false
				return key{kind: keyPaste, text: text, cont: true}, nil
			}
			select {
			case chunk, ok := <-e.In:
				if !ok {
					return key{}, io.EOF
				}
				e.pending = append(e.pending, chunk...)
			case <-time.After(pasteWait):
				text := string(e.pending)
				e.pending = nil
				return key{kind: keyPaste, text: text, cont: true}, nil
			}
			continue
		}
		if len(e.pending) > 0 {
			k, n, more := parseKey(e.pending, false)
			if !more {
				e.pending = e.pending[n:]
				if k.kind == keyUp || k.kind == keyDown {
					return e.arrowOrWheel(k), nil
				}
				return k, nil
			}
			// An incomplete sequence: wait briefly for its rest, else take it as is.
			select {
			case chunk, ok := <-e.In:
				if !ok {
					return key{}, io.EOF
				}
				e.pending = append(e.pending, chunk...)
				continue
			case <-time.After(e.escWait()):
				if strings.HasPrefix(string(e.pending), pasteStart) {
					// A paste paused for long: what arrived is a paste, and so
					// is the rest — never replay it as keys (its "\r" line
					// breaks would submit each line).
					text := string(e.pending[len(pasteStart):])
					e.pending = nil
					e.pasteCont = true
					return key{kind: keyPaste, text: text, partial: true}, nil
				}
				k, n, _ := parseKey(e.pending, true)
				if n == 0 {
					n = 1
				}
				e.pending = e.pending[n:]
				return k, nil
			}
		}
		chunk, ok := <-e.In
		if !ok {
			return key{}, io.EOF
		}
		e.pending = append(e.pending, chunk...)
	}
}

// A terminal that thinks there is nothing to scroll — tmux and screen (their
// own alternate screen), Konsole/QTerminal before the scrollback has any
// lines — turns the mouse wheel into Up/Down keys. Those come in bursts, a
// few milliseconds apart; key presses, even a held key repeating, come tens
// of milliseconds apart. A burst of at least wheelBurst Up/Down keys with
// gaps under wheelGap is read as the wheel and ignored, so scrolling never
// walks the input history. Two keys bunched together (a held key over a slow
// SSH link) are still keys.
const (
	wheelGap   = 12 * time.Millisecond
	wheelBurst = 3
)

// arrowOrWheel decides whether the Up/Down key k just read starts a wheel
// burst: it looks at the Up/Down keys right behind it, waiting up to
// wheelGap for each, and consumes them only when they make a burst.
func (e *Editor) arrowOrWheel(k key) key {
	count, off := 1, 0
	for {
		if off >= len(e.pending) {
			chunk, ok := e.waitChunk(wheelGap)
			if !ok {
				break
			}
			e.pending = append(e.pending, chunk...)
			continue
		}
		nk, n, more := parseKey(e.pending[off:], false)
		if more || (nk.kind != keyUp && nk.kind != keyDown) {
			break
		}
		off += n
		count++
	}
	if count >= wheelBurst {
		e.pending = e.pending[off:]
		return key{kind: keyWheel}
	}
	return k
}

// waitChunk reads the next input chunk, giving up after d (or at end of
// input, which the next read reports again).
func (e *Editor) waitChunk(d time.Duration) ([]byte, bool) {
	select {
	case chunk, ok := <-e.In:
		return chunk, ok
	case <-time.After(d):
		return nil, false
	}
}

// escWait is how long an incomplete sequence may wait for its rest: short for
// a lone ESC (the Esc key), long inside a bracketed paste (a big paste arrives
// in many reads).
func (e *Editor) escWait() time.Duration {
	p := string(e.pending)
	switch {
	case strings.HasPrefix(p, pasteStart):
		return pasteWait
	case len(p) < len(pasteStart) && strings.HasPrefix(pasteStart, p) && len(p) > 1:
		return time.Second // "\x1b[20" — likely a paste start split across reads
	case p[0] >= 0x80:
		return 500 * time.Millisecond // a UTF-8 rune split across reads
	}
	return 40 * time.Millisecond
}

func (e *Editor) handle(k key) (done bool, res Result, err error) {
	e.hint = ""
	if e.expanding {
		if (k.kind == keyUp || k.kind == keyDown) && e.OnExpand != nil {
			dir := -1
			if k.kind == keyDown {
				dir = +1
			}
			if !e.OnExpand(dir, false) {
				if dir < 0 {
					e.hint = "no earlier collapsed output"
				} else {
					e.hint = "no later collapsed output"
				}
			}
			if e.hint == "" {
				e.hint = expandHint
			}
			return false, Result{}, nil
		}
		if k.kind == keyWheel {
			e.hint = expandHint
			return false, Result{}, nil
		}
		e.expanding = false // any other key: back to editing, and it does its usual job
	}
	switch k.kind {
	case keyRune:
		e.insert(k.r)
	case keyEnter:
		if e.pos > 0 && e.buf[e.pos-1] == '\\' {
			e.buf[e.pos-1] = '\n' // "\" + Enter continues on a new line
			return false, Result{}, nil
		}
		return true, e.submit(), nil
	case keyNewline:
		e.insert('\n')
	case keyBackspace:
		if e.pos > 0 {
			e.removeRange(e.pos-1, e.pos)
		}
	case keyDelete:
		if e.pos < len(e.buf) {
			e.removeRange(e.pos, e.pos+1)
		}
	case keyLeft:
		if e.pos > 0 {
			e.pos--
		}
	case keyRight:
		if e.pos < len(e.buf) {
			e.pos++
		}
	case keyWordLeft:
		e.pos = e.wordLeft()
	case keyWordRight:
		e.pos = e.wordRight()
	case keyDeleteWordBack:
		e.cut(e.wordLeft(), e.pos)
	case keyDeleteWordFwd:
		e.cut(e.pos, e.wordRight())
	case keyHome:
		e.pos = e.lineStart(e.pos)
	case keyEnd:
		e.pos = e.lineEnd(e.pos)
	case keyUp:
		e.vertical(-1)
	case keyDown:
		e.vertical(+1)
	case keyHistPrev:
		e.historyStep(-1)
	case keyHistNext:
		e.historyStep(+1)
	case keyTab:
		if e.OnTab != nil && len(e.buf) > 0 && e.buf[0] != '/' && e.OnTab() {
			res := e.submit()
			res.Queued = true
			return true, res, nil
		}
		e.complete()
	case keyShiftLeft, keyAltUp:
		if len(e.buf) == 0 && e.EditQueued != nil {
			if q, ok := e.EditQueued(); ok {
				e.load(q)
				break
			}
		}
		if k.kind == keyShiftLeft {
			if e.pos > 0 {
				e.pos--
			}
		} else {
			e.vertical(-1)
		}
	case keyEsc:
		if e.OnEsc != nil {
			e.OnEsc()
		}
	case keyPaste:
		if k.cont && e.lastPaste != nil {
			e.lastPaste.text += normalizeNewlines(k.text)
			e.lastPaste.label = pasteLabel(e.lastPaste.n, e.lastPaste.text)
			break
		}
		e.paste(k.text, k.partial)
	case keyCtrl:
		return e.control(k.r)
	}
	return false, Result{}, nil
}

const expandHint = "↑/↓ earlier / later collapsed output · any other key to go back to typing"

func (e *Editor) control(c rune) (bool, Result, error) {
	switch c {
	case 'a':
		e.pos = e.lineStart(e.pos)
	case 'e':
		e.pos = e.lineEnd(e.pos)
	case 'b':
		if e.pos > 0 {
			e.pos--
		}
	case 'f':
		if e.pos < len(e.buf) {
			e.pos++
		}
	case 'p':
		e.historyStep(-1)
	case 'n':
		e.historyStep(+1)
	case 'k':
		end := e.lineEnd(e.pos)
		if end == e.pos && end < len(e.buf) {
			end++ // at a line's end: join with the next line
		}
		e.cut(e.pos, end)
	case 'u':
		e.cut(e.lineStart(e.pos), e.pos)
	case 'w':
		e.cut(e.wordLeft(), e.pos)
	case 'y':
		for _, r := range e.kill {
			if t, ok := e.killTok[r]; ok {
				c := *t // a fresh chip (the original may belong to an earlier input)
				e.addToken(&c)
				continue
			}
			e.insert(r)
		}
	case 'z':
		if e.OnSuspend != nil {
			e.OnSuspend()
		}
	case 'l':
		if e.OnClear != nil {
			e.OnClear()
			break
		}
		e.write("\x1b[H\x1b[2J")
		e.cursorRow = 0
	case 'c':
		if len(e.buf) > 0 {
			e.buf, e.pos = nil, 0 // first Ctrl-C clears the line
			return false, Result{}, nil
		}
		e.finish()
		return true, Result{}, ErrInterrupt
	case 'd':
		if len(e.buf) == 0 {
			e.finish()
			return true, Result{}, io.EOF
		}
		if e.pos < len(e.buf) {
			e.removeRange(e.pos, e.pos+1)
		}
	case 'v':
		e.pasteImageFromClipboard()
	case 'o':
		if e.OnExpand != nil {
			if e.OnExpand(-1, true) {
				e.expanding, e.hint = true, expandHint
			} else {
				e.hint = "no collapsed output yet"
			}
		}
	}
	return false, Result{}, nil
}

// load replaces the buffer with an input taken back for editing: its text,
// with each attached image as a chip again.
func (e *Editor) load(r Result) {
	e.buf, e.pos = nil, 0
	text := r.Text
	for i, img := range r.Images {
		label := fmt.Sprintf("[Image #%d]", i+1)
		before, after, _ := strings.Cut(text, label)
		for _, c := range before {
			e.insert(c)
		}
		e.addImage(img)
		text = after // "" when the label was gone: its text is all in already
	}
	for _, c := range text {
		e.insert(c)
	}
}

func (e *Editor) insert(r rune) {
	e.buf = append(e.buf, 0)
	copy(e.buf[e.pos+1:], e.buf[e.pos:])
	e.buf[e.pos] = r
	e.pos++
}

func (e *Editor) removeRange(from, to int) {
	e.buf = append(e.buf[:from], e.buf[to:]...)
	if e.pos > to {
		e.pos -= to - from
	} else if e.pos > from {
		e.pos = from
	}
}

// cut removes [from,to) into the kill buffer (Ctrl-Y yanks it back).
func (e *Editor) cut(from, to int) {
	if from >= to {
		return
	}
	e.kill = append([]rune(nil), e.buf[from:to]...)
	e.killTok = map[rune]*token{}
	for _, r := range e.kill {
		if t, ok := e.tokens[r]; ok {
			e.killTok[r] = t
		}
	}
	e.removeRange(from, to)
}

func (e *Editor) isWord(r rune) bool {
	if _, ok := e.tokens[r]; ok {
		return true
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func (e *Editor) wordLeft() int {
	i := e.pos
	for i > 0 && !e.isWord(e.buf[i-1]) {
		i--
	}
	for i > 0 && e.isWord(e.buf[i-1]) {
		i--
		if _, ok := e.tokens[e.buf[i]]; ok {
			break // a chip is a word of its own
		}
	}
	return i
}

func (e *Editor) wordRight() int {
	i := e.pos
	for i < len(e.buf) && !e.isWord(e.buf[i]) {
		i++
	}
	for i < len(e.buf) && e.isWord(e.buf[i]) {
		_, tok := e.tokens[e.buf[i]]
		i++
		if tok {
			break
		}
	}
	return i
}

func (e *Editor) lineStart(p int) int {
	for p > 0 && e.buf[p-1] != '\n' {
		p--
	}
	return p
}

func (e *Editor) lineEnd(p int) int {
	for p < len(e.buf) && e.buf[p] != '\n' {
		p++
	}
	return p
}

// vertical moves the cursor a logical line up/down keeping its column; past
// the first/last line it walks the history instead.
func (e *Editor) vertical(dir int) {
	start := e.lineStart(e.pos)
	col := e.pos - start
	// Up/Down never leave the input for the history (that is Ctrl+Up/Down,
	// Ctrl-P/N): a terminal may send the mouse wheel as Up/Down, and a
	// scroll must not replace what is being typed.
	if dir < 0 {
		if start == 0 {
			return
		}
		prevStart := e.lineStart(start - 1)
		e.pos = min(prevStart+col, start-1)
		return
	}
	end := e.lineEnd(e.pos)
	if end == len(e.buf) {
		return
	}
	nextStart := end + 1
	e.pos = min(nextStart+col, e.lineEnd(nextStart))
}

func (e *Editor) historyStep(dir int) {
	if e.History == nil {
		return
	}
	entries := e.History.Entries()
	if len(entries) == 0 {
		return
	}
	idx := e.histIdx
	if idx < 0 {
		if dir > 0 {
			return
		}
		e.draft = append([]rune(nil), e.buf...)
		idx = len(entries)
	}
	idx += dir
	switch {
	case idx < 0:
		return
	case idx >= len(entries):
		e.histIdx = -1
		e.buf = append([]rune(nil), e.draft...)
	default:
		e.histIdx = idx
		e.buf = []rune(entries[idx])
	}
	e.pos = len(e.buf)
}

func (e *Editor) complete() {
	if e.Complete == nil || len(e.buf) == 0 || e.buf[0] != '/' {
		return
	}
	word := string(e.buf[:e.pos])
	if strings.ContainsAny(word, " \n") {
		return
	}
	cands := e.Complete(word)
	switch len(cands) {
	case 0:
		e.hint = "no matching command"
	case 1:
		e.replacePrefix(word, cands[0]+" ")
	default:
		if p := commonPrefix(cands); len(p) > len(word) {
			e.replacePrefix(word, p)
		}
		e.hint = strings.Join(cands, "  ")
	}
}

func (e *Editor) replacePrefix(old, with string) {
	rest := e.buf[len([]rune(old)):]
	e.buf = append([]rune(with), rest...)
	e.pos = len([]rune(with))
}

func commonPrefix(ss []string) string {
	p := ss[0]
	for _, s := range ss[1:] {
		for !strings.HasPrefix(s, p) {
			p = p[:len(p)-1]
		}
	}
	return p
}

// pasteChipChars: a single-line paste longer than this becomes a chip.
const pasteChipChars = 800

func normalizeNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func pasteLabel(n int, text string) string {
	lines := strings.Count(strings.TrimRight(text, "\n"), "\n") + 1
	if lines == 1 {
		return fmt.Sprintf("[Pasted text #%d, %d chars]", n, len([]rune(text)))
	}
	return fmt.Sprintf("[Pasted text #%d +%d lines]", n, lines)
}

// paste inserts pasted text: an image path attaches the image; multi-line,
// long or partial (still arriving) text becomes a chip; a short line is
// typed in, minus control characters.
func (e *Editor) paste(text string, partial bool) {
	text = normalizeNewlines(text)
	if !partial {
		if img, ok := imageFromPath(text); ok {
			e.addImage(img)
			return
		}
	}
	if partial || strings.Contains(strings.TrimRight(text, "\n"), "\n") || len(text) > pasteChipChars {
		e.pastes++
		t := &token{label: pasteLabel(e.pastes, text), text: text, n: e.pastes}
		e.addToken(t)
		e.lastPaste = t
		return
	}
	for _, r := range strings.TrimRight(text, "\n") {
		if r == '\t' || !unicode.IsControl(r) {
			e.insert(r)
		}
	}
}

func (e *Editor) addToken(t *token) {
	r := e.nextTok
	e.nextTok++
	e.tokens[r] = t
	e.insert(r)
}

func (e *Editor) addImage(img Image) {
	e.images++
	e.addToken(&token{label: fmt.Sprintf("[Image #%d]", e.images), img: &img, n: e.images})
}

func (e *Editor) pasteImageFromClipboard() {
	if e.ClipboardImage == nil {
		e.hint = "image paste is not available here"
		return
	}
	img, err := e.ClipboardImage()
	if err != nil {
		e.hint = err.Error()
		return
	}
	e.addImage(img)
}

// imageExts are the image types a pasted (or dropped) file path attaches.
var imageExts = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// maxImageBytes bounds an attachment (providers reject larger payloads).
const maxImageBytes = 8 << 20

// imageFromPath reads text as a single image file path — what a terminal
// pastes when a file is dragged onto it (quoted, or with "\ "-escaped spaces).
func imageFromPath(text string) (Image, bool) {
	p := strings.TrimSpace(text)
	if p == "" || strings.Contains(p, "\n") {
		return Image{}, false
	}
	p = strings.Trim(p, `'"`)
	p = strings.ReplaceAll(p, `\ `, " ")
	if strings.HasPrefix(p, "file://") {
		p = strings.TrimPrefix(p, "file://")
		if u, err := url.PathUnescape(p); err == nil {
			p = u
		}
	}
	p = strings.ReplaceAll(p, `'\''`, "'")
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[2:])
		}
	}
	mime, ok := imageExts[strings.ToLower(filepath.Ext(p))]
	if !ok {
		return Image{}, false
	}
	fi, err := os.Stat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxImageBytes {
		return Image{}, false
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return Image{}, false
	}
	return Image{MIME: mime, Data: data}, true
}

// display is the buffer with chips shown as their labels.
func (e *Editor) display() string {
	var b strings.Builder
	for _, r := range e.buf {
		if t, ok := e.tokens[r]; ok {
			b.WriteString(t.label)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// submit leaves the input on screen and returns it with chips expanded.
func (e *Editor) submit() Result {
	e.finish()
	var b strings.Builder
	var res Result
	for _, r := range e.buf {
		t, ok := e.tokens[r]
		switch {
		case !ok:
			b.WriteRune(r)
		case t.img != nil:
			fmt.Fprintf(&b, "[Image #%d]", t.n)
			res.Images = append(res.Images, *t.img)
		default:
			b.WriteString(t.text)
			res.Pastes++
		}
	}
	res.Text = b.String()
	res.Display = e.display()
	if e.History != nil && strings.TrimSpace(res.Text) != "" && len(res.Images) == 0 {
		// Pasted text (logs, keys, configs) stays in memory, off the disk.
		e.History.add(res.Text, res.Pastes == 0)
	}
	return res
}
