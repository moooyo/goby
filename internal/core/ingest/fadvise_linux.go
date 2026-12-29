//go:build linux && (amd64 || arm64 || riscv64 || loong64 || ppc64le || s390x)

package ingest

import (
	"io"
	"syscall"
)

const posixFadvRandom = 1

type rawConnProvider interface {
	SyscallConn() (syscall.RawConn, error)
}

// hintRandomAccessReader advises the Linux page cache (POSIX_FADV_RANDOM) not
// to trigger large sequential read-ahead on head/middle/tail fingerprint reads,
// avoiding multi-MiB SMB/CIFS read amplification during cold NAS library scans.
func hintRandomAccessReader(ra io.ReaderAt) {
	p, ok := ra.(rawConnProvider)
	if !ok {
		return
	}
	rc, err := p.SyscallConn()
	if err != nil {
		return
	}
	_ = rc.Control(func(fd uintptr) {
		_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, fd, 0, 0, posixFadvRandom, 0, 0)
	})
}
