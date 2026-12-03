//go:build darwin || linux

package lineedit

import "golang.org/x/sys/unix"

// enterRaw puts the terminal into the editing mode — no echo, no line
// buffering, no signal keys (Ctrl-C/Ctrl-Z arrive as keys), CR not mapped to
// NL (so Enter and Ctrl-J differ) — keeping output processing ON, so text the
// program prints meanwhile still gets "\r\n". Bracketed paste is enabled for
// the duration. The returned func restores everything.
func (e *Editor) enterRaw() func() {
	if e.Fd < 0 {
		return func() {}
	}
	old, err := unix.IoctlGetTermios(e.Fd, ioctlGetTermios)
	if err != nil {
		return func() {}
	}
	t := *old
	t.Iflag &^= unix.ICRNL | unix.INLCR | unix.IGNCR | unix.IXON
	t.Lflag &^= unix.ECHO | unix.ICANON | unix.ISIG | unix.IEXTEN
	t.Cc[unix.VMIN] = 1
	t.Cc[unix.VTIME] = 0
	if unix.IoctlSetTermios(e.Fd, ioctlSetTermios, &t) != nil {
		return func() {}
	}
	e.write("\x1b[?2004h")
	restore := func() {
		e.write("\x1b[?2004l")
		_ = unix.IoctlSetTermios(e.Fd, ioctlSetTermios, old)
	}
	setActive(restore)
	return func() {
		setActive(nil)
		restore()
	}
}
