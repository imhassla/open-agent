package lineedit

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// keyKind names the keys the editor reacts to; plain text is keyRune.
type keyKind int

const (
	keyNone keyKind = iota
	keyRune
	keyEnter     // Enter / Return: submit
	keyNewline   // insert a line break: Ctrl-J, Alt-Enter, Shift-Enter (kitty / modifyOtherKeys)
	keyBackspace // Backspace / Ctrl-H
	keyDelete
	keyLeft
	keyRight
	keyUp
	keyDown
	keyHome
	keyEnd
	keyWordLeft
	keyWordRight
	keyDeleteWordBack
	keyDeleteWordFwd
	keyTab
	keyEsc
	keyPaste // bracketed paste; text in key.text
	keyCtrl  // other control keys; letter in key.r ('a'..'z')
	keyShiftLeft
	keyAltUp
	keyWheel    // a burst of Up/Down that is a mouse wheel, not key presses (arrowOrWheel)
	keyHistPrev // Ctrl+Up, Ctrl-P: the previous history entry
	keyHistNext // Ctrl+Down, Ctrl-N: the next history entry
)

type key struct {
	kind    keyKind
	r       rune   // keyRune: the rune; keyCtrl: the lower-case letter
	text    string // keyPaste: the pasted text
	partial bool   // keyPaste: the start of a paste whose rest is still coming
	cont    bool   // keyPaste: the rest of a paste that timed out (see pasteCont)
}

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// parseKey decodes ONE key from the front of b. It returns the key, the bytes
// consumed, and needMore=true when b holds only the start of a sequence (an
// escape sequence, a paste, or a UTF-8 rune split across reads). A lone ESC
// is ambiguous until more bytes arrive or a short timeout passes — the caller
// passes final=true for the timed-out case to read it as the Esc key.
func parseKey(b []byte, final bool) (k key, n int, needMore bool) {
	if len(b) == 0 {
		return key{}, 0, true
	}
	c := b[0]
	switch {
	case c == 0x1b:
		return parseEscape(b, final)
	case c == '\r':
		return key{kind: keyEnter}, 1, false
	case c == '\n':
		return key{kind: keyNewline}, 1, false
	case c == 0x7f || c == 0x08:
		return key{kind: keyBackspace}, 1, false
	case c == '\t':
		return key{kind: keyTab}, 1, false
	case c < 0x20:
		return key{kind: keyCtrl, r: rune('a' + c - 1)}, 1, false
	}
	if !utf8.FullRune(b) && !final {
		return key{}, 0, true
	}
	r, size := utf8.DecodeRune(b)
	return key{kind: keyRune, r: r}, size, false
}

func parseEscape(b []byte, final bool) (key, int, bool) {
	if len(b) == 1 {
		if final {
			return key{kind: keyEsc}, 1, false
		}
		return key{}, 0, true
	}
	s := string(b)
	if strings.HasPrefix(s, pasteStart) {
		end := strings.Index(s, pasteEnd)
		if end < 0 {
			return key{}, 0, true // the paste continues in the next read
		}
		return key{kind: keyPaste, text: s[len(pasteStart):end]}, end + len(pasteEnd), false
	}
	switch b[1] {
	case '[':
		if len(b) > 2 && b[2] == '[' { // Linux console F1–F5: ESC [ [ A..E
			if len(b) < 4 {
				if final {
					return key{kind: keyEsc}, 1, false
				}
				return key{}, 0, true
			}
			return key{kind: keyNone}, 4, false
		}
		// CSI: parameters/intermediates up to a final byte 0x40–0x7e.
		for i := 2; i < len(b); i++ {
			if b[i] >= 0x40 && b[i] <= 0x7e {
				return csiKey(string(b[2:i]), b[i]), i + 1, false
			}
		}
		if final {
			return key{kind: keyEsc}, 1, false
		}
		return key{}, 0, true
	case 'O':
		if len(b) < 3 {
			if final {
				return key{kind: keyEsc}, 1, false
			}
			return key{}, 0, true
		}
		switch b[2] {
		case 'c': // rxvt Ctrl-Right / Ctrl-Left
			return key{kind: keyWordRight}, 3, false
		case 'd':
			return key{kind: keyWordLeft}, 3, false
		}
		return csiKey("", b[2]), 3, false
	case '\r', '\n':
		return key{kind: keyNewline}, 2, false // Alt-Enter
	case 0x7f, 0x08:
		return key{kind: keyDeleteWordBack}, 2, false // Alt-Backspace
	case 'b', 'B':
		return key{kind: keyWordLeft}, 2, false
	case 'f', 'F':
		return key{kind: keyWordRight}, 2, false
	case 'd', 'D':
		return key{kind: keyDeleteWordFwd}, 2, false
	}
	// Alt+<other>: ignore the Alt, keep the key (so it is not lost).
	k, n, more := parseKey(b[1:], final)
	if more {
		return key{}, 0, true
	}
	if k.kind == keyUp { // ESC ESC [ A: Alt-Up (macOS terminals)
		k.kind = keyAltUp
	}
	return k, n + 1, false
}

// csiKey maps a CSI/SS3 sequence (params, final byte) to a key.
func csiKey(params string, final byte) key {
	mod := 1
	if i := strings.LastIndexByte(params, ';'); i >= 0 {
		mod, _ = strconv.Atoi(params[i+1:])
	}
	ctrlOrAlt := mod == 3 || mod == 5 || mod == 7 || mod == 9
	switch final {
	case 'A':
		switch mod {
		case 3:
			return key{kind: keyAltUp}
		case 5, 6:
			return key{kind: keyHistPrev}
		}
		return key{kind: keyUp}
	case 'B':
		if mod == 5 || mod == 6 {
			return key{kind: keyHistNext}
		}
		return key{kind: keyDown}
	case 'C':
		if ctrlOrAlt {
			return key{kind: keyWordRight}
		}
		return key{kind: keyRight}
	case 'D':
		if ctrlOrAlt {
			return key{kind: keyWordLeft}
		}
		if mod == 2 {
			return key{kind: keyShiftLeft}
		}
		return key{kind: keyLeft}
	case 'a': // rxvt Shift-arrows
		return key{kind: keyUp}
	case 'b':
		return key{kind: keyDown}
	case 'c':
		return key{kind: keyRight}
	case 'd':
		return key{kind: keyLeft}
	case 'H':
		return key{kind: keyHome}
	case 'F':
		return key{kind: keyEnd}
	case 'u': // kitty keyboard protocol: CSI <code>;<mod> u
		code, _ := strconv.Atoi(strings.SplitN(params, ";", 2)[0])
		if code == 13 {
			if mod > 1 {
				return key{kind: keyNewline} // Shift/Alt/Ctrl-Enter
			}
			return key{kind: keyEnter}
		}
		if code > 0 && code < 0x110000 && mod <= 2 && !unicode.IsControl(rune(code)) {
			return key{kind: keyRune, r: rune(code)}
		}
	case '~':
		first := strings.SplitN(params, ";", 2)[0]
		switch first {
		case "1", "7":
			return key{kind: keyHome}
		case "4", "8":
			return key{kind: keyEnd}
		case "3":
			if ctrlOrAlt {
				return key{kind: keyDeleteWordFwd}
			}
			return key{kind: keyDelete}
		case "27": // xterm modifyOtherKeys: CSI 27;<mod>;<code> ~
			parts := strings.Split(params, ";")
			if len(parts) == 3 && parts[2] == "13" {
				return key{kind: keyNewline}
			}
		}
	}
	return key{kind: keyNone}
}
