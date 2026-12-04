//go:build !darwin && !linux

package lineedit

func (e *Editor) enterRaw() func() { return func() {} }

// EnterRaw is a no-op where raw mode is not supported.
func EnterRaw(fd int, out func(string)) func() { return func() {} }
