//go:build linux

package media

import (
	"context"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestLowerBackgroundProcessPriorityAppliesNiceAndIOPrioOnlyToBackground(t *testing.T) {
	// On Linux, syscall.Getpriority returns the raw kernel value (20 - nice),
	// whereas syscall.Setpriority takes the POSIX nice value (-20..19).
	readNice := func(pid int) int {
		t.Helper()
		raw, err := syscall.Getpriority(syscall.PRIO_PROCESS, pid)
		if err != nil {
			t.Fatalf("read nice for pid %d: %v", pid, err)
		}
		return 20 - raw
	}
	parentNice := readNice(0)
	wantNice := backgroundProcessNice
	if parentNice > wantNice {
		wantNice = parentNice
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Background process should receive nice +15 and idle (or BE/7) I/O priority.
	bgCmd := exec.CommandContext(WithBackgroundProcess(ctx), "/bin/sh", "-c", "sleep 2")
	bgProc, err := startMediaProcess(WithBackgroundProcess(ctx), bgCmd)
	if err != nil {
		t.Fatalf("start background process: %v", err)
	}
	bgPID := bgCmd.Process.Pid
	gotNice := readNice(bgPID)
	prio, _, errno := syscall.RawSyscall(syscall.SYS_IOPRIO_GET, ioprioWhoProcess, uintptr(bgPID), 0)
	_ = bgProc.Close()

	if gotNice != wantNice {
		t.Fatalf("background nice = %d, want %d", gotNice, wantNice)
	}
	if errno == 0 {
		class := int(prio >> ioprioClassShift)
		level := int(prio & ((1 << ioprioClassShift) - 1))
		if class != ioprioClassIdle && !(class == ioprioClassBE && level == 7) {
			t.Fatalf("background ioprio = class %d level %d, want idle (3) or BE/7", class, level)
		}
	}

	// Foreground process must keep the parent's nice value.
	fgCmd := exec.CommandContext(ctx, "/bin/sh", "-c", "sleep 2")
	fgProc, err := startMediaProcess(ctx, fgCmd)
	if err != nil {
		t.Fatalf("start foreground process: %v", err)
	}
	fgNice := readNice(fgCmd.Process.Pid)
	_ = fgProc.Close()
	if fgNice != parentNice {
		t.Fatalf("foreground nice = %d, want parent %d", fgNice, parentNice)
	}
}
