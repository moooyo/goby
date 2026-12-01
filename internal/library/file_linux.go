//go:build linux

package library

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// A renamed directory entry might become a FIFO between ReadDir and Open.
// O_NONBLOCK prevents that entry from indefinitely occupying a scan worker.
func openScanFile(root *os.Root, path string) (*os.File, error) {
	return root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

func fileIdentity(info os.FileInfo) string {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", uint64(stat.Dev), uint64(stat.Ino))
}

func parseFileIdentity(identity string) (uint64, uint64, bool) {
	devStr, inoStr, ok := strings.Cut(identity, ":")
	if !ok || devStr == "" || inoStr == "" {
		return 0, 0, false
	}
	dev, err := strconv.ParseUint(devStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	ino, err := strconv.ParseUint(inoStr, 10, 64)
	if err != nil || ino == 0 {
		return 0, 0, false
	}
	return dev, ino, true
}

// samePersistedFileIdentity compares a live file opened beneath a verified
// library root against a catalog-persisted "<dev>:<ino>" string. Linux CIFS,
// NFS, and LVM/dm mounts can assign a new ephemeral st_dev across host reboots
// or remounts while preserving the filesystem inode (e.g. CIFS serverino),
// file size, mtime, and ctime. Callers still enforce exact live os.SameFile
// checks within a single open/read sequence.
func samePersistedFileIdentity(info os.FileInfo, persisted string) bool {
	if info == nil || persisted == "" {
		return false
	}
	actual := fileIdentity(info)
	if actual == "" {
		return false
	}
	if actual == persisted {
		return true
	}
	actualDev, actualIno, ok1 := parseFileIdentity(actual)
	persistedDev, persistedIno, ok2 := parseFileIdentity(persisted)
	if !ok1 || !ok2 || actualDev == 0 || persistedDev == 0 {
		return false
	}
	return actualIno == persistedIno
}

// stableFileIdentity strips the boot-ephemeral st_dev prefix from a persisted
// "<dev>:<ino>" identity so validators (ETag) and durable derivative cache
// tokens remain stable across host reboots and CIFS remounts.
func stableFileIdentity(identity string) string {
	dev, ino, ok := parseFileIdentity(identity)
	if !ok || dev == 0 {
		return identity
	}
	return "ino:" + strconv.FormatUint(ino, 10)
}
