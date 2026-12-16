//go:build linux

package gpupool

import (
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

func createSlabOSFile() (*os.File, error) {
	if nr, ok := sysMemfdCreate(); ok {
		if namePtr, err := syscall.BytePtrFromString("goby-cpu-slab"); err == nil {
			fd, _, errno := syscall.Syscall(nr, uintptr(unsafe.Pointer(namePtr)), uintptr(mfdCloexec), 0)
			if errno == 0 {
				return os.NewFile(fd, "goby-cpu-slab"), nil
			}
		}
	}
	return createUnlinkedTempSlab()
}
