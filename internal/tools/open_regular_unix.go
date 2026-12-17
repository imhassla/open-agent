//go:build unix

package tools

import (
	"os"
	"syscall"
)

// A regular path can be swapped for a FIFO between the lookup and open.
const regularReadFlags = os.O_RDONLY | syscall.O_NONBLOCK | syscall.O_NOCTTY
const regularWriteFlags = os.O_WRONLY | os.O_CREATE | syscall.O_NONBLOCK | syscall.O_NOCTTY
