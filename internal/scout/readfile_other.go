//go:build !unix

package scout

// Without unix FIFOs there is nothing for an open to wait on.
const openNonblock = 0
