//go:build linux && (amd64 || arm64 || riscv64 || loong64 || ppc64le || s390x)

package mediaplane

import (
	"os"
	"syscall"
)

const (
	posixFadvRandom     = 1
	posixFadvSequential = 2
)

// hintFileAccess advises the Linux page cache on the freshly opened per-request
// POSIX file descriptor (POSIX_FADV_RANDOM for small bounded Range probes to
// avoid SMB/CIFS sequential read-ahead amplification, POSIX_FADV_SEQUENTIAL for
// full/large sequential streams and downloads).
func hintFileAccess(f *os.File, advice fileAccessAdvice) {
	var posixAdvice uintptr
	switch advice {
	case fileAdviceRandom:
		posixAdvice = posixFadvRandom
	case fileAdviceSequential:
		posixAdvice = posixFadvSequential
	default:
		return
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, fd, 0, 0, posixAdvice, 0, 0)
	})
}
