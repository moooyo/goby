//go:build linux

package segcache

import (
	"errors"
	"io"
	"os"
	"runtime"
	"strconv"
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

func sysCopyFileRange() (uintptr, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return 326, true
	case "arm64", "riscv64", "loong64":
		return 285, true
	case "arm":
		return 391, true
	case "386":
		return 377, true
	case "ppc64", "ppc64le":
		return 379, true
	case "s390x":
		return 375, true
	default:
		return 0, false
	}
}

func copyFileRangeAt(dst *os.File, dstOff int64, src *os.File, srcOff, length int64) error {
	if dst == nil || src == nil {
		return os.ErrClosed
	}
	if length <= 0 {
		return nil
	}
	nr, ok := sysCopyFileRange()
	if !ok {
		return preadPwriteCopyRangeAt(dst, dstOff, src, srcOff, length)
	}
	inFD := src.Fd()
	outFD := dst.Fd()
	defer runtime.KeepAlive(src)
	defer runtime.KeepAlive(dst)

	inOff := srcOff
	outOff := dstOff
	rem := length
	for rem > 0 {
		chunk := rem
		if chunk > maxSendfileChunk {
			chunk = maxSendfileChunk
		}
		r1, _, errno := syscall.Syscall6(
			nr,
			inFD,
			uintptr(unsafe.Pointer(&inOff)),
			outFD,
			uintptr(unsafe.Pointer(&outOff)),
			uintptr(chunk),
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			switch errno {
			case syscall.EXDEV, syscall.ENOSYS, syscall.EINVAL, syscall.EOPNOTSUPP, syscall.EPERM:
				return preadPwriteCopyRangeAt(dst, outOff, src, inOff, rem)
			default:
				return errno
			}
		}
		n := int64(r1)
		if n == 0 {
			if rem == length {
				return preadPwriteCopyRangeAt(dst, outOff, src, inOff, rem)
			}
			return io.ErrUnexpectedEOF
		}
		rem -= n
	}
	return nil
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
// via Linux sendfile(2). When w directly implements syscall.Conn, it invokes
// syscall.Sendfile with an explicit &offset pointer (zero /proc/self/fd
// syscalls). Otherwise, when w implements io.ReaderFrom (e.g. Go net/http's
// *http.response, *obs.StatusResponseWriter, or *throttledResponseWriter), it
// opens an independent read-only file description via /proc/self/fd/<fd>,
// seeks to offset, and delegates to rf.ReadFrom(&io.LimitedReader{...}) so
// Go's net/http invokes kernel sendfile(2) without clobbering f's shared seek
// offset across concurrent readers.
func sendfileArenaRange(w io.Writer, f *os.File, offset, length int64) (written int64, handled bool, err error) {
	if f == nil {
		return 0, false, nil
	}
	if sc, ok := w.(syscall.Conn); ok {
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

	if canUseReaderFromSendfile(w) {
		rf := w.(io.ReaderFrom)
		var pathBuf [48]byte
		procPath := append(pathBuf[:0], "/proc/self/fd/"...)
		procPath = strconv.AppendUint(procPath, uint64(f.Fd()), 10)
		dup, oerr := os.OpenFile(string(procPath), os.O_RDONLY, 0)
		runtime.KeepAlive(f)
		if oerr != nil {
			return 0, false, nil
		}
		defer func() { _ = dup.Close() }()

		if _, serr := dup.Seek(offset, io.SeekStart); serr != nil {
			return 0, false, nil
		}
		n, rerr := rf.ReadFrom(&io.LimitedReader{R: dup, N: length})
		if rerr == nil && n < length {
			return n, true, io.ErrUnexpectedEOF
		}
		return n, true, rerr
	}

	return 0, false, nil
}
