//go:build linux

package media

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	conventionalRetirementTimeout  = 5 * time.Second
	conventionalProcessCensusLimit = 32768
	conventionalPidfdPollSlice     = 50 * time.Millisecond
)

type conventionalProcessIdentity struct {
	pid, group, session, parent int
	start                       uint64
}

type conventionalProcessCapture func(*exec.Cmd) (conventionalProcessIdentity, int, error)

func isASCIIFieldSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func parsePositivePIDBytes(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	const maxInt = int(^uint(0) >> 1)
	const maxIntU64 = uint64(maxInt)
	var n uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if n > (maxIntU64-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	if n == 0 {
		return 0, false
	}
	return int(n), true
}

func parseStatInt(b []byte) (int, bool) {
	if len(b) == 0 {
		return 0, false
	}
	neg := false
	i := 0
	if b[0] == '-' {
		neg = true
		i = 1
	} else if b[0] == '+' {
		i = 1
	}
	if i >= len(b) {
		return 0, false
	}
	const maxInt = int(^uint(0) >> 1)
	limit := uint64(maxInt)
	if neg {
		limit++
	}
	var n uint64
	for ; i < len(b); i++ {
		ch := b[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if n > (limit-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	if neg {
		if n == uint64(maxInt)+1 {
			return -maxInt - 1, true
		}
		return -int(n), true
	}
	return int(n), true
}

func parseStatUint64(b []byte) (uint64, bool) {
	if len(b) == 0 {
		return 0, false
	}
	var n uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if n > (math.MaxUint64-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
}

func parseConventionalProcessStat(pid int, data []byte) (conventionalProcessIdentity, byte, error) {
	if len(data) > 8192 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	end := -1
	for i := len(data) - 2; i >= 0; i-- {
		if data[i] == ')' && data[i+1] == ' ' {
			end = i
			break
		}
	}
	if end < 0 {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	rest := data[end+2:]
	identity := conventionalProcessIdentity{pid: pid}
	var state byte
	pos := 0
	for fieldIndex := 0; fieldIndex <= 19; fieldIndex++ {
		for pos < len(rest) && isASCIIFieldSpace(rest[pos]) {
			pos++
		}
		if pos >= len(rest) {
			return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
		}
		start := pos
		for pos < len(rest) && !isASCIIFieldSpace(rest[pos]) {
			pos++
		}
		token := rest[start:pos]
		var ok bool
		switch fieldIndex {
		case 0:
			if len(token) != 1 {
				return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
			}
			state = token[0]
		case 1:
			identity.parent, ok = parseStatInt(token)
			if !ok {
				return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
			}
		case 2:
			identity.group, ok = parseStatInt(token)
			if !ok {
				return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
			}
		case 3:
			identity.session, ok = parseStatInt(token)
			if !ok {
				return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
			}
		case 19:
			identity.start, ok = parseStatUint64(token)
			if !ok || identity.start == 0 {
				return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
			}
		}
	}
	return identity, state, nil
}

func openatReadOnlyCloexec(dirFD int, nulTerminatedPath []byte) (int, error) {
	for {
		fd, _, errno := syscall.Syscall6(
			unix.SYS_OPENAT,
			uintptr(dirFD),
			uintptr(unsafe.Pointer(&nulTerminatedPath[0])),
			uintptr(unix.O_RDONLY|unix.O_CLOEXEC),
			0, 0, 0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return -1, errno
		}
		return int(fd), nil
	}
}

func readFullStat(fd int, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := unix.Read(fd, buf[total:])
		if err != nil {
			if err == unix.EINTR {
				continue
			}
			return total, err
		}
		if n == 0 {
			break
		}
		total += n
	}
	return total, nil
}

func readConventionalProcessIdentityAt(procFD, pid int, name, pathBuf, statBuf []byte) (conventionalProcessIdentity, byte, error) {
	if len(name)+len("/stat")+1 > len(pathBuf) {
		return conventionalProcessIdentity{}, 0, ErrProcessRetirementUnknown
	}
	n := copy(pathBuf, name)
	n += copy(pathBuf[n:], "/stat")
	pathBuf[n] = 0
	fd, err := openatReadOnlyCloexec(procFD, pathBuf[:n+1])
	if err != nil {
		return conventionalProcessIdentity{}, 0, err
	}
	readN, readErr := readFullStat(fd, statBuf)
	_ = syscall.Close(fd)
	if readErr != nil {
		return conventionalProcessIdentity{}, 0, readErr
	}
	return parseConventionalProcessStat(pid, statBuf[:readN])
}

func readConventionalProcessIdentity(pid int) (conventionalProcessIdentity, byte, error) {
	var pathBuf [64]byte
	p := append(pathBuf[:0], "/proc/"...)
	p = strconv.AppendInt(p, int64(pid), 10)
	p = append(p, "/stat\x00"...)
	fd, err := openatReadOnlyCloexec(unix.AT_FDCWD, p)
	if err != nil {
		return conventionalProcessIdentity{}, 0, err
	}
	var statBuf [8193]byte
	readN, readErr := readFullStat(fd, statBuf[:])
	_ = syscall.Close(fd)
	if readErr != nil {
		return conventionalProcessIdentity{}, 0, readErr
	}
	return parseConventionalProcessStat(pid, statBuf[:readN])
}

func captureConventionalProcess(command *exec.Cmd) (conventionalProcessIdentity, int, error) {
	return captureConventionalProcessWith(command, openConventionalProcessPin, readConventionalProcessIdentity)
}

func openConventionalProcessPin(pid int) (int, error) {
	descriptor, _, errno := syscall.Syscall(unix.SYS_PIDFD_OPEN, uintptr(pid), 0, 0)
	if errno != 0 {
		return -1, errno
	}
	return int(descriptor), nil
}

func captureConventionalProcessWith(command *exec.Cmd, openPin func(int) (int, error), readIdentity func(int) (conventionalProcessIdentity, byte, error)) (conventionalProcessIdentity, int, error) {
	pin, pinErr := openPin(command.Process.Pid)
	identity, _, err := readIdentity(command.Process.Pid)
	if err != nil || identity.pid != identity.group || identity.parent != os.Getpid() {
		return identity, pin, errors.Join(ErrProcessRetirementUnknown, pinErr, err)
	}
	if pinErr != nil {
		return identity, -1, errors.Join(ErrProcessRetirementUnknown, pinErr)
	}
	current, _, err := readIdentity(identity.pid)
	if err != nil || current != identity {
		return identity, pin, ErrProcessRetirementUnknown
	}
	return identity, pin, nil
}

func duplicateConventionalProcessHandle(process *os.Process) (int, error) {
	var duplicateErr error
	pin := -1
	err := process.WithHandle(func(handle uintptr) {
		pin, duplicateErr = unix.FcntlInt(handle, unix.F_DUPFD_CLOEXEC, 0)
	})
	if err != nil {
		return -1, err
	}
	if duplicateErr != nil {
		return -1, duplicateErr
	}
	return pin, nil
}

func retryConventionalProcessCapture(owner *conventionalMediaProcessOwner) error {
	if owner.process.command.ProcessState != nil {
		return ErrProcessRetirementUnknown
	}
	if owner.pin < 0 && owner.identity.start == 0 {
		// Both initial captures can fail under descriptor pressure. The exact
		// exec-owned handle survives that failure while Wait remains fenced.
		// Duplicate it without reopening a numeric PID or claiming a new child.
		// Profiles without an original Go handle remain unknown; the missing
		// epoch never permits the numeric-PID fallback below.
		pin, err := duplicateConventionalProcessHandle(owner.process.command.Process)
		if err != nil {
			return errors.Join(ErrProcessRetirementUnknown, err)
		}
		// Keep this pin even if fdinfo or stat still fails. Later retries use
		// the same owned handle and do not consume another descriptor.
		owner.pin = pin
	}
	if owner.pin >= 0 {
		file, err := os.Open("/proc/self/fdinfo/" + strconv.Itoa(owner.pin))
		if err != nil {
			return err
		}
		data, readErr := io.ReadAll(io.LimitReader(file, 8193))
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || len(data) > 8192 {
			return ErrProcessRetirementUnknown
		}
		matched := false
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "Pid:" {
				matched = fields[1] == strconv.Itoa(owner.process.command.Process.Pid)
			}
		}
		if !matched {
			return ErrProcessRetirementUnknown
		}
		identity, _, err := readConventionalProcessIdentity(owner.process.command.Process.Pid)
		if err != nil || identity.pid != identity.group || identity.parent != os.Getpid() {
			return ErrProcessRetirementUnknown
		}
		if owner.identity.start != 0 && owner.identity != identity {
			return ErrProcessRetirementUnknown
		}
		owner.identity = identity
		return nil
	}
	// Reopening a missing pin requires the original already captured epoch.
	// A bare numeric PID from a failed initial metadata capture is insufficient.
	if owner.identity.start == 0 {
		return ErrProcessRetirementUnknown
	}
	identity, pin, err := captureConventionalProcess(owner.process.command)
	if err != nil || identity != owner.identity {
		closeConventionalProcessPin(pin)
		return ErrProcessRetirementUnknown
	}
	owner.pin = pin
	return nil
}

func closeConventionalProcessPin(pin int) {
	if pin >= 0 {
		_ = syscall.Close(pin)
	}
}

func cancelConventionalProcess(identity conventionalProcessIdentity, pin int) error {
	if pin < 0 || identity.pid <= 0 {
		return ErrProcessRetirementUnknown
	}
	current, _, err := readConventionalProcessIdentity(identity.pid)
	if err != nil || current != identity {
		return ErrProcessRetirementUnknown
	}
	// The direct leader is still unreaped and both its kernel pin and exact
	// identity remain owned. This numeric group cannot be reused before Wait.
	if err := syscall.Kill(-identity.group, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return errors.Join(ErrProcessRetirementUnknown, err)
	}
	return nil
}

func conventionalLeaderWaitable(identity conventionalProcessIdentity) (bool, error) {
	var information [16]uint64
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, 1, uintptr(identity.pid), uintptr(unsafe.Pointer(&information[0])),
			syscall.WEXITED|syscall.WNOWAIT|syscall.WNOHANG, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return false, errors.Join(ErrProcessRetirementUnknown, errno)
		}
		return *(*int32)(unsafe.Pointer(&information[2])) == int32(identity.pid), nil
	}
}

func conventionalLiveGroupMembers(identity conventionalProcessIdentity) (int, error) {
	procFD, err := unix.Open("/proc", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer unix.Close(procFD)
	var (
		direntBuf [8192]byte
		pathBuf   [64]byte
		statBuf   [8193]byte
	)
	const (
		reclenOffset = unsafe.Offsetof(unix.Dirent{}.Reclen)
		nameOffset   = unsafe.Offsetof(unix.Dirent{}.Name)
	)
	count, entries := 0, 0
	for {
		n, readErr := unix.ReadDirent(procFD, direntBuf[:])
		if readErr == unix.EINTR {
			continue
		}
		if readErr != nil {
			return 0, readErr
		}
		if n <= 0 {
			return count, nil
		}
		for off := 0; off < n; {
			if off+int(nameOffset) > n {
				return 0, ErrProcessRetirementUnknown
			}
			reclen := int(*(*uint16)(unsafe.Pointer(&direntBuf[off+int(reclenOffset)])))
			if reclen <= int(nameOffset) || off+reclen > n {
				return 0, ErrProcessRetirementUnknown
			}
			rawName := direntBuf[off+int(nameOffset) : off+reclen]
			off += reclen
			nameLen := bytes.IndexByte(rawName, 0)
			if nameLen < 0 {
				nameLen = len(rawName)
			}
			name := rawName[:nameLen]
			if nameLen == 0 || (nameLen == 1 && name[0] == '.') || (nameLen == 2 && name[0] == '.' && name[1] == '.') {
				continue
			}
			entries++
			if entries > conventionalProcessCensusLimit {
				return 0, ErrProcessRetirementUnknown
			}
			pid, ok := parsePositivePIDBytes(name)
			if !ok || pid == identity.pid {
				continue
			}
			member, state, err := readConventionalProcessIdentityAt(procFD, pid, name, pathBuf[:], statBuf[:])
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return 0, err
			}
			if member.group == identity.group && member.session == identity.session {
				if state != 'Z' && state != 'X' {
					count++
					continue
				}
				// A terminal group leader alone does not prove that every thread
				// released its shared descriptor table. Inspect the actual task
				// group before accepting a zombie as a closed source reader.
				live, err := conventionalTerminalGroupThreadsLive(pid)
				if err != nil {
					return 0, err
				}
				if live {
					count++
				}
			}
		}
	}
}

func conventionalTerminalGroupThreadsLive(pid int) (bool, error) {
	directory, err := os.Open("/proc/" + strconv.Itoa(pid) + "/task")
	if err != nil {
		if _, _, currentErr := readConventionalProcessIdentity(pid); errors.Is(currentErr, os.ErrNotExist) || errors.Is(currentErr, syscall.ESRCH) {
			return false, nil
		}
		return false, errors.Join(ErrProcessRetirementUnknown, err)
	}
	defer directory.Close()
	entries := 0
	for {
		names, readErr := directory.Readdirnames(128)
		for _, name := range names {
			entries++
			if entries > 1024 {
				return false, ErrProcessRetirementUnknown
			}
			tid, err := strconv.Atoi(name)
			if err != nil || tid <= 0 {
				return false, ErrProcessRetirementUnknown
			}
			_, state, err := readConventionalProcessIdentity(tid)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return false, err
			}
			if state != 'Z' && state != 'X' {
				return true, nil
			}
		}
		if readErr == io.EOF {
			return false, nil
		}
		if readErr != nil {
			return false, readErr
		}
	}
}

func fenceConventionalProcess(identity conventionalProcessIdentity, pin int) error {
	if pin < 0 || identity.pid <= 0 {
		return ErrProcessRetirementUnknown
	}
	deadline := time.Now().Add(conventionalRetirementTimeout)
	for {
		current, _, err := readConventionalProcessIdentity(identity.pid)
		if err != nil || current != identity {
			return ErrProcessRetirementUnknown
		}
		waitable, err := conventionalLeaderWaitable(identity)
		if err != nil {
			return err
		}
		if waitable {
			if err := cancelConventionalProcess(identity, pin); err != nil {
				return err
			}
			members, err := conventionalLiveGroupMembers(identity)
			if err != nil {
				return errors.Join(ErrProcessRetirementUnknown, err)
			}
			if members == 0 {
				return nil
			}
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("%w: actual process group remains live", ErrProcessRetirementUnknown)
		}
		if !waitable {
			wait := remaining
			if wait > conventionalPidfdPollSlice {
				wait = conventionalPidfdPollSlice
			}
			timeoutMS := int(wait / time.Millisecond)
			if timeoutMS <= 0 {
				timeoutMS = 1
			}
			fds := [1]unix.PollFd{{Fd: int32(pin), Events: unix.POLLIN}}
			_, pollErr := unix.Poll(fds[:], timeoutMS)
			if pollErr != nil && pollErr != unix.EINTR {
				return errors.Join(ErrProcessRetirementUnknown, pollErr)
			}
			if fds[0].Revents&unix.POLLNVAL != 0 {
				return ErrProcessRetirementUnknown
			}
			continue
		}
		time.Sleep(time.Millisecond)
	}
}
