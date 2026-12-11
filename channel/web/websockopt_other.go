//go:build !windows

package web

import (
	"syscall"

	log "xbot/logger"
)

// setReuseAddr enables SO_REUSEADDR on a socket file descriptor.
// Skipped on Windows where SO_REUSEADDR has different semantics.
func setReuseAddr(fd uintptr) {
	if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		log.WithError(err).Debug("Failed to set SO_REUSEADDR on socket")
	}
}
