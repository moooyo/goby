//go:build linux

package segcache

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const mfdCloexec = 0x0001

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

func createArenaOSFile() (*os.File, error) {
	if nr, ok := sysMemfdCreate(); ok {
		if namePtr, err := syscall.BytePtrFromString("goby-arena"); err == nil {
			fd, _, errno := syscall.Syscall(nr, uintptr(unsafe.Pointer(namePtr)), uintptr(mfdCloexec), 0)
			if errno == 0 {
				return os.NewFile(fd, "goby-arena"), nil
			}
		}
	}
	return createUnlinkedTempArena()
}

// openIndependentArenaFD opens an independent kernel file description (with
// its own seek offset) referencing the same memfd or unlinked inode via
// /proc/self/fd so concurrent HTTP goroutines can invoke kernel sendfile(2)
// without colliding on the shared ArenaFile cursor.
func openIndependentArenaFD(f *os.File) (*os.File, bool) {
	if f == nil {
		return nil, false
	}
	fd := f.Fd()
	dup, err := os.Open(fmt.Sprintf("/proc/self/fd/%d", fd))
	runtime.KeepAlive(f)
	if err != nil {
		return nil, false
	}
	return dup, true
}
