//go:build linux

package media

import "syscall"

const (
	backgroundProcessNice = 15

	ioprioWhoProcess = 1
	ioprioWhoPgrp    = 2
	ioprioClassShift = 13
	ioprioClassBE    = 2
	ioprioClassIdle  = 3
)

func ioprioValue(class, data int) uintptr {
	return uintptr((class << ioprioClassShift) | data)
}

// lowerBackgroundProcessPriority lowers CPU (nice +15) and I/O (idle, falling
// back to best-effort level 7) scheduling priority for background media
// subprocesses so interactive browsing, image decoding, and live playback
// transcoding preempt background analysis. All calls are best-effort so
// restricted sandboxes never break process startup.
func lowerBackgroundProcessPriority(pid int) {
	if pid <= 0 {
		return
	}
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, pid, backgroundProcessNice)
	_ = syscall.Setpriority(syscall.PRIO_PGRP, pid, backgroundProcessNice)
	setBackgroundIOPriority(ioprioWhoProcess, pid)
	setBackgroundIOPriority(ioprioWhoPgrp, pid)
}

func setBackgroundIOPriority(which uintptr, target int) {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_IOPRIO_SET, which, uintptr(target), ioprioValue(ioprioClassIdle, 0)); errno != 0 {
		_, _, _ = syscall.RawSyscall(syscall.SYS_IOPRIO_SET, which, uintptr(target), ioprioValue(ioprioClassBE, 7))
	}
}
