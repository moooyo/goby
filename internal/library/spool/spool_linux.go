//go:build linux

package spool

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// OpenNoFollowFile opens path beneath root non-blocking without following symlinks.
func OpenNoFollowFile(root *os.Root, path string) (*os.File, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// FileIdentity formats the Linux "<dev>:<ino>" tuple from info, or "" if unavailable.
func FileIdentity(info os.FileInfo) string {
	if info == nil {
		return ""
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", uint64(stat.Dev), uint64(stat.Ino))
}

// FileChangeTime returns the Linux inode change time in Unix nanoseconds, or 0 if invalid.
func FileChangeTime(info os.FileInfo) int64 {
	if info == nil {
		return 0
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat == nil {
		return 0
	}
	return changeTimeNanoseconds(int64(stat.Ctim.Sec), int64(stat.Ctim.Nsec))
}

func changeTimeNanoseconds(seconds, nanoseconds int64) int64 {
	const (
		nanosecondsPerSecond int64 = 1_000_000_000
		maxInt64             int64 = 1<<63 - 1
		minInt64             int64 = -1 << 63
		maxSeconds                 = maxInt64 / nanosecondsPerSecond
		minSeconds                 = minInt64/nanosecondsPerSecond - 1
		minNanoseconds             = nanosecondsPerSecond + minInt64%nanosecondsPerSecond
	)
	if nanoseconds < 0 || nanoseconds >= nanosecondsPerSecond || seconds < minSeconds || seconds > maxSeconds {
		return 0
	}
	if seconds == maxSeconds && nanoseconds > maxInt64%nanosecondsPerSecond {
		return 0
	}
	if seconds == minSeconds {
		if nanoseconds < minNanoseconds {
			return 0
		}
		return minInt64 + (nanoseconds - minNanoseconds)
	}
	return seconds*nanosecondsPerSecond + nanoseconds
}

// CheckPrivateInfo verifies that info is privately owned by the current euid,
// has no symlink bit, exact 0700 (dir) or 0600 (regular, nlink==1) permissions.
func CheckPrivateInfo(info os.FileInfo, directory bool) error {
	value, ok := info.Sys().(*syscall.Stat_t)
	if !ok || value.Uid != uint32(os.Geteuid()) || info.Mode()&os.ModeSymlink != 0 ||
		directory && (!info.IsDir() || info.Mode().Perm() != 0700) ||
		!directory && (!info.Mode().IsRegular() || info.Mode().Perm() != 0600 || value.Nlink != 1) {
		return fmt.Errorf("%w: scan evidence inventory is not privately owned", ErrUnavailable)
	}
	return nil
}

// OpenSpoolFile opens a single private regular leaf beneath root using openat
// with O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC and verifies private ownership and identity.
func OpenSpoolFile(root *os.Root, name string, flags int) (*os.File, error) {
	if !ValidRawName(name) {
		return nil, ErrUnavailable
	}
	// os.Root resolves symlinks itself, including an ELOOP returned for an
	// O_NOFOLLOW open. A private record is exactly one leaf beneath this held
	// directory, so use openat directly to preserve the kernel's no-follow rule.
	directory, err := OpenNoFollowFile(root, ".")
	if err != nil {
		return nil, err
	}
	descriptor, err := unix.Openat(int(directory.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0o600)
	closeErr := directory.Close()
	if err != nil {
		return nil, errors.Join(err, closeErr)
	}
	file := os.NewFile(uintptr(descriptor), name)
	info, statErr := file.Stat()
	named, namedErr := root.Lstat(name)
	if closeErr != nil || statErr != nil || namedErr != nil || CheckPrivateInfo(info, false) != nil ||
		CheckPrivateInfo(named, false) != nil || !os.SameFile(info, named) {
		return nil, errors.Join(ErrUnavailable, closeErr, statErr, namedErr, file.Close())
	}
	return file, nil
}

// DirectoryIdentity reads an exportable Linux file handle (including inode generation)
// from an open directory descriptor via name_to_handle_at(AT_EMPTY_PATH).
func DirectoryIdentity(file *os.File) (Identity, bool, error) {
	handle, mountID, err := unix.NameToHandleAt(int(file.Fd()), "", unix.AT_EMPTY_PATH)
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return Identity{}, false, nil
	}
	if err != nil {
		return Identity{}, false, err
	}
	if mountID <= 0 || int64(mountID) > 1<<31-1 || handle.Type() <= 0 || handle.Size() < 1 || handle.Size() > 128 {
		return Identity{}, false, ErrUnavailable
	}
	return Identity{Kind: 1, MountID: int32(mountID), HandleType: handle.Type(), Bytes: string(handle.Bytes())}, true, nil
}

// RemoveLeaf unlinks a single leaf file beneath root.
func RemoveLeaf(root *os.Root, name string) error {
	return unlinkSpool(root, name, 0)
}

// RemoveDirectory unlinks an empty child directory beneath root.
func RemoveDirectory(root *os.Root, name string) error {
	return unlinkSpool(root, name, unix.AT_REMOVEDIR)
}

func unlinkSpool(root *os.Root, name string, flags int) (result error) {
	if !ValidRawName(name) {
		return ErrUnavailable
	}
	directory, err := OpenNoFollowFile(root, ".")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, directory.Close()) }()
	return unix.Unlinkat(int(directory.Fd()), name, flags)
}
