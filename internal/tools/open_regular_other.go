//go:build !unix

package tools

import "os"

const regularReadFlags = os.O_RDONLY
