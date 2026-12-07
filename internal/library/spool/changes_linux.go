//go:build linux

package spool

import (
	"errors"
	"os"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// ChangeTracker tracks directory mutation notifications for one spool pass.
type ChangeTracker interface {
	Watch(*os.File) error
	Check() error
	Close() error
}

// DirectoryChanges owns one non-blocking Linux inotify queue scoped to a single
// spool pass. Registration attempts consume the frozen directory/root allowance;
// any queued event permanently invalidates the pass.
type DirectoryChanges struct {
	mu          sync.Mutex
	descriptor  int
	remaining   int
	unavailable bool
}

// NewChangeTracker creates a bounded Linux inotify tracker for one pass.
func NewChangeTracker(limit int) (ChangeTracker, error) {
	if limit < 1 || limit > 131072+MaxRoots {
		return nil, ErrBudget
	}
	descriptor, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, errors.Join(ErrUnavailable, err)
	}
	return &DirectoryChanges{descriptor: descriptor, remaining: limit}, nil
}

// NewDirectoryChangesWithDescriptor wraps an existing non-blocking read FD
// (intended for deterministic pipe-based queue tests).
func NewDirectoryChangesWithDescriptor(descriptor, limit int) *DirectoryChanges {
	return &DirectoryChanges{descriptor: descriptor, remaining: limit}
}

// Watch registers an inotify watch on the already-open directory descriptor.
func (changes *DirectoryChanges) Watch(directory *os.File) error {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	if err := changes.checkLocked(); err != nil {
		return err
	}
	if changes.remaining == 0 {
		changes.unavailable = true
		return ErrBudget
	}
	var filesystem unix.Statfs_t
	if err := unix.Fstatfs(int(directory.Fd()), &filesystem); err != nil || !LocalNotificationFilesystem(int64(filesystem.Type)) {
		changes.unavailable = true
		return errors.Join(ErrUnavailable, err)
	}
	changes.remaining--
	// The magic link names the already-held directory. There is no reopen by
	// a media pathname and no recursive traversal. File contents are still
	// proven by the immutable membership/stat records, not by this queue.
	const mask = unix.IN_ONLYDIR | unix.IN_ATTRIB | unix.IN_MODIFY | unix.IN_CLOSE_WRITE |
		unix.IN_CREATE | unix.IN_DELETE | unix.IN_DELETE_SELF | unix.IN_MOVE_SELF |
		unix.IN_MOVED_FROM | unix.IN_MOVED_TO | unix.IN_UNMOUNT
	_, err := unix.InotifyAddWatch(changes.descriptor, "/proc/self/fd/"+strconv.Itoa(int(directory.Fd())), mask)
	if err != nil {
		changes.unavailable = true
		return errors.Join(ErrUnavailable, err)
	}
	return changes.checkLocked()
}

// Check verifies that no mutation, overflow, or unmount events have been queued.
func (changes *DirectoryChanges) Check() error {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	return changes.checkLocked()
}

func (changes *DirectoryChanges) checkLocked() error {
	if changes.unavailable || changes.descriptor < 0 {
		return ErrUnavailable
	}
	// Any queued byte invalidates the whole pass. In particular, overflow,
	// IN_IGNORED and unmount are never confused with an empty clean queue.
	// No drain/rearm can turn an uncertain pass back into deletion authority.
	var event [unix.SizeofInotifyEvent + unix.NAME_MAX + 1]byte
	for attempt := 0; attempt < 4; attempt++ {
		n, err := unix.Read(changes.descriptor, event[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if n <= 0 && errors.Is(err, unix.EAGAIN) {
			return nil
		}
		changes.unavailable = true
		return errors.Join(ErrUnavailable, err)
	}
	changes.unavailable = true
	return ErrUnavailable
}

// LocalNotificationFilesystem reports whether filesystem magic kind supports
// trustworthy local inotify change history. Network and overlay filesystems
// return false so catalog entries are conservatively retained.
func LocalNotificationFilesystem(kind int64) bool {
	switch kind {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	default:
		return false
	}
}

// Close closes the inotify descriptor and marks the tracker unavailable.
func (changes *DirectoryChanges) Close() error {
	changes.mu.Lock()
	defer changes.mu.Unlock()
	if changes.descriptor < 0 {
		return nil
	}
	descriptor := changes.descriptor
	changes.descriptor = -1
	changes.unavailable = true
	return unix.Close(descriptor)
}
