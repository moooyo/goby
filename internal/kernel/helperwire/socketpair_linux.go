//go:build linux

package helperwire

import "syscall"

// controlSocketType uses AF_UNIX SOCK_SEQPACKET on Linux so control frame
// headers and attached SCM_RIGHTS file descriptors preserve atomic kernel
// message boundaries with zero stream coalescing bugs.
const controlSocketType = syscall.SOCK_SEQPACKET

func isSeqPacketFD(fd int) bool {
	typ, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_TYPE)
	return err == nil && typ == syscall.SOCK_SEQPACKET
}
