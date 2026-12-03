//go:build !darwin && !linux

package lineedit

func (e *Editor) enterRaw() func() { return func() {} }
