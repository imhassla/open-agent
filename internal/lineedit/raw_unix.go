//go:build darwin || linux

package lineedit

import "golang.org/x/sys/unix"

// enterRaw puts the terminal into the editing mode — no echo, no line
// buffering, no signal keys (Ctrl-C/Ctrl-Z arrive as keys), CR not mapped to
// NL (so Enter and Ctrl-J differ) — keeping output processing ON, so text the
// program prints meanwhile still gets "\r\n". Bracketed paste is enabled for
// the duration. The returned func restores everything.
func (e *Editor) enterRaw() func() {
	return enterRaw(e.Fd, e.write)
}

// EnterRaw switches fd into the editing mode for as long as the caller keeps
// editors running over it without their own mode switches (Fd -1) — a live
// session edits during turns too, and toggling the mode between inputs would
// echo keys typed in the gap. out receives the bracketed-paste switches.
func EnterRaw(fd int, out func(string)) func() { return enterRaw(fd, out) }

func enterRaw(fd int, write func(string)) func() {
	if fd < 0 {
		return func() {}
	}
	old, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil {
		return func() {}
	}
	t := *old
	t.Iflag &^= unix.ICRNL | unix.INLCR | unix.IGNCR | unix.IXON
	t.Lflag &^= unix.ECHO | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if unix.IoctlSetTermios(fd, ioctlSetTermios, &t) != nil {
		return func() {}
	}
	write("\x1b[?2004h")
	restore := func() {
		write("\x1b[?2004l")
		_ = unix.IoctlSetTermios(fd, ioctlSetTermios, old)
	}
	setActive(restore)
	return func() {
		setActive(nil)
		restore()
	}
}
