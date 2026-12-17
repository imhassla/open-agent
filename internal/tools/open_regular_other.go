//go:build !unix

package tools

import "os"

const regularReadFlags = os.O_RDONLY
const regularWriteFlags = os.O_WRONLY | os.O_CREATE
