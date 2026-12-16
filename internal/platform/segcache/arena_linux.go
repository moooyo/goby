//go:build linux

package segcache

import (
	"errors"
	"io"
	"os"
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

const (
	mfdCloexec        = 0x0001
	fallocFlKeepSize  = 0x01
	fallocFlPunchHole = 0x02
	maxSendfileChunk  = 4 << 20
)

func sysMemfdCreate() (uintptr, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 319, true
	case "arm64", "riscv64", "loong64":
		return 279, true
	case "arm":
		return 385, true
	case "386":
		return 356, true
	case "ppc64", "ppc64le":
		return 360, true
	case "s390x":
		return 350, true
	default:
		return 0, false
	}
}

var (
	memfdProbeOnce sync.Once
	memfdSupported bool
)

func createMemfdOSFile() (*os.File, bool) {
	nr, ok := sysMemfdCreate()
	if !ok {
		return nil, false
	}
	namePtr, err := syscall.BytePtrFromString("goby-arena")
	if err != nil {
		return nil, false
	}
	fd, _, errno := syscall.Syscall(nr, uintptr(unsafe.Pointer(namePtr)), uintptr(mfdCloexec), 0)
	if errno != 0 {
		return nil, false
	}
	return os.NewFile(fd, "goby-arena"), true
}

func arenaSupportsManagedZeroCopy() bool {
	memfdProbeOnce.Do(func() {
		if f, ok := createMemfdOSFile(); ok {
			_ = f.Close()
			memfdSupported = true
		}
	})
	return memfdSupported
}

func createArenaOSFile() (*os.File, error) {
	if f, ok := createMemfdOSFile(); ok {
		return f, nil
	}
	return createUnlinkedTempArena()
}

// punchArenaHole releases whole OS page-aligned interior ranges within
// [offset, offset+length) back to the kernel via FALLOC_FL_PUNCH_HOLE |
// FALLOC_FL_KEEP_SIZE without altering file size or touching boundary pages.
func punchArenaHole(f *os.File, offset, length int64) error {
	if f == nil || offset < 0 || length <= 0 {
		return nil
	}
	pageSize := int64(os.Getpagesize())
	if pageSize < 4096 {
		pageSize = 4096
	}
	alignedStart := (offset + pageSize - 1) &^ (pageSize - 1)
	alignedEnd := (offset + length) &^ (pageSize - 1)
	if alignedEnd <= alignedStart {
		return nil
	}
	err := syscall.Fallocate(int(f.Fd()), fallocFlKeepSize|fallocFlPunchHole, alignedStart, alignedEnd-alignedStart)
	runtime.KeepAlive(f)
	return err
}

// sendfileArenaRange transfers [offset, offset+length) from f directly into w
// via Linux sendfile(2) with an explicit &offset pointer whenever w implements
// syscall.Conn. Explicit offsets never mutate f's shared seek cursor, making
// concurrent transfers safe with zero /proc/self/fd open/close syscalls.
func sendfileArenaRange(w io.Writer, f *os.File, offset, length int64) (written int64, handled bool, err error) {
	sc, ok := w.(syscall.Conn)
	if !ok || f == nil {
		return 0, false, nil
	}
	rawConn, rerr := sc.SyscallConn()
	if rerr != nil {
		return 0, false, nil
	}

	inFD := int(f.Fd())
	defer runtime.KeepAlive(f)

	curOff := offset
	rem := length
	var sendErr error

	werr := rawConn.Write(func(outFD uintptr) bool {
		for rem > 0 {
			chunk := rem
			if chunk > maxSendfileChunk {
				chunk = maxSendfileChunk
			}
			n, serr := syscall.Sendfile(int(outFD), inFD, &curOff, int(chunk))
			if n > 0 {
				written += int64(n)
				rem -= int64(n)
			}
			if serr == syscall.EINTR {
				continue
			}
			if serr == syscall.EAGAIN || serr == syscall.EWOULDBLOCK {
				return false
			}
			if serr != nil {
				sendErr = serr
				return true
			}
			if n == 0 {
				sendErr = io.ErrUnexpectedEOF
				return true
			}
		}
		return true
	})

	if written == 0 && (errors.Is(sendErr, syscall.EINVAL) || errors.Is(sendErr, syscall.ENOSYS) || errors.Is(sendErr, syscall.EOPNOTSUPP)) {
		return 0, false, nil
	}
	if werr != nil {
		return written, true, werr
	}
	return written, true, sendErr
}
