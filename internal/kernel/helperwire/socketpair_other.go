//go:build !linux

package helperwire

import "syscall"

// controlSocketType uses AF_UNIX SOCK_STREAM on non-Linux platforms (e.g. macOS)
// where AF_UNIX SOCK_SEQPACKET is unavailable.
const controlSocketType = syscall.SOCK_STREAM

func isSeqPacketFD(_ int) bool {
	return false
}
