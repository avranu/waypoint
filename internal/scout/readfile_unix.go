//go:build unix

package scout

import "syscall"

const openNonblock = syscall.O_NONBLOCK
