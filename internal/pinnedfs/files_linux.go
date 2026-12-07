//go:build linux

package pinnedfs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func StatIdentity(stat unix.Stat_t) Identity {
	return Identity{Device: uint64(stat.Dev), Inode: stat.Ino}
}

func OwnedRegular(stat unix.Stat_t) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFREG && stat.Mode&07777 == 0600 && stat.Nlink == 1 && stat.Uid == uint32(os.Geteuid())
}

func OwnedDirectory(stat unix.Stat_t) bool {
	return stat.Mode&unix.S_IFMT == unix.S_IFDIR && stat.Mode&07777 == 0700 && stat.Nlink != 0 && stat.Uid == uint32(os.Geteuid())
}

func ValidDirectory(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != "/" && len(path) <= 4096 && !strings.ContainsAny(path, "\x00\\")
}

func TemporaryName(name string) bool {
	return strings.HasPrefix(name, ".next-") && ValidLowerHex(strings.TrimPrefix(name, ".next-"), 32)
}

// OpenDirectoryFD walks every ancestor of path without following symlinks and
// returns the open directory file descriptor and its stat metadata. When
// createLast is true, only the final component may be created (mode 0700) and
// its parent directory is always fsynced immediately after mkdirat.
func OpenDirectoryFD(ctx context.Context, path string, createLast bool, errUnsafe, errUnavailable error) (int, unix.Stat_t, error) {
	var stat unix.Stat_t
	const dirFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_NONBLOCK
	fd, err := unix.Open("/", dirFlags, 0)
	if err != nil {
		return -1, stat, errUnavailable
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	for index, part := range parts {
		if part == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			unix.Close(fd)
			return -1, stat, err
		}
		next, openErr := unix.Openat(fd, part, dirFlags, 0)
		if errors.Is(openErr, unix.ENOENT) && createLast && index == len(parts)-1 {
			if mkdirErr := unix.Mkdirat(fd, part, 0700); mkdirErr != nil && !errors.Is(mkdirErr, unix.EEXIST) {
				unix.Close(fd)
				return -1, stat, errUnavailable
			}
			if err := unix.Fsync(fd); err != nil {
				unix.Close(fd)
				return -1, stat, errUnavailable
			}
			next, openErr = unix.Openat(fd, part, dirFlags, 0)
		}
		unix.Close(fd)
		if openErr != nil {
			if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
				return -1, stat, errUnsafe
			}
			return -1, stat, errUnavailable
		}
		fd = next
	}
	if err := unix.Fstat(fd, &stat); err != nil {
		unix.Close(fd)
		return -1, stat, errUnavailable
	}
	return fd, stat, nil
}

// OpenRoot walks every ancestor without following symlinks. Only the last
// component may be created; existing ancestors are never chmodded or claimed.
func OpenRoot(ctx context.Context, path string, create bool, label string, errUnavailable error) (*os.File, Identity, error) {
	if !ValidDirectory(path) {
		return nil, Identity{}, errUnavailable
	}
	fd, stat, err := OpenDirectoryFD(ctx, path, create, errUnavailable, errUnavailable)
	if err != nil {
		return nil, Identity{}, err
	}
	if !OwnedDirectory(stat) {
		unix.Close(fd)
		return nil, Identity{}, errUnavailable
	}
	return os.NewFile(uintptr(fd), label), StatIdentity(stat), nil
}

func OpenRegular(directory *os.File, name string, flags int, errUnavailable error) (*os.File, unix.Stat_t, error) {
	var stat unix.Stat_t
	fd, err := unix.Openat(int(directory.Fd()), name, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return nil, stat, err
	}
	if err := unix.Fstat(fd, &stat); err != nil || !OwnedRegular(stat) {
		unix.Close(fd)
		return nil, stat, errUnavailable
	}
	return os.NewFile(uintptr(fd), name), stat, nil
}

func CheckNamed(directory *os.File, name string, expected Identity, isDirectory bool, errUnavailable error) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(int(directory.Fd()), name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return errUnavailable
	}
	if StatIdentity(stat) != expected {
		return errUnavailable
	}
	if isDirectory {
		if !OwnedDirectory(stat) {
			return errUnavailable
		}
	} else if !OwnedRegular(stat) {
		return errUnavailable
	}
	return nil
}

func ReadRegular(ctx context.Context, directory *os.File, name string, limit int64, errUnavailable error) ([]byte, TrackedFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, TrackedFile{}, err
	}
	file, stat, err := OpenRegular(directory, name, unix.O_RDONLY, errUnavailable)
	if errors.Is(err, unix.ENOENT) {
		return nil, TrackedFile{}, nil
	}
	if err != nil {
		return nil, TrackedFile{}, errUnavailable
	}
	defer file.Close()
	if stat.Size < 0 || stat.Size > limit {
		return nil, TrackedFile{}, errUnavailable
	}
	data := make([]byte, stat.Size)
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, TrackedFile{}, err
		}
		end := min(offset+32*1024, len(data))
		n, readErr := io.ReadFull(file, data[offset:end])
		offset += n
		if readErr != nil {
			return nil, TrackedFile{}, errUnavailable
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, TrackedFile{}, err
	}
	var extra [1]byte
	if n, err := file.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, TrackedFile{}, errUnavailable
	}
	var after unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &after); err != nil || !OwnedRegular(after) || StatIdentity(after) != StatIdentity(stat) || after.Size != stat.Size || after.Mtim != stat.Mtim || after.Ctim != stat.Ctim {
		return nil, TrackedFile{}, errUnavailable
	}
	if err := CheckNamed(directory, name, StatIdentity(stat), false, errUnavailable); err != nil {
		return nil, TrackedFile{}, err
	}
	return data, TrackedFile{Present: true, Identity: StatIdentity(stat), Digest: Digest(data)}, nil
}

func ListNames(directory *os.File, label string, maxEntries int, errUnavailable, errTooMany error) ([]string, error) {
	fd, err := unix.Openat(int(directory.Fd()), ".", unix.O_RDONLY|unix.O_CLOEXEC|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errUnavailable
	}
	file := os.NewFile(uintptr(fd), label)
	defer file.Close()
	names, err := file.Readdirnames(maxEntries + 1)
	if err != nil && err != io.EOF {
		return nil, errUnavailable
	}
	if len(names) > maxEntries {
		return nil, errTooMany
	}
	return names, nil
}

func RandomHex(numBytes int, errUnavailable error) (string, error) {
	if numBytes <= 0 {
		return "", errUnavailable
	}
	value := make([]byte, numBytes)
	if _, err := rand.Read(value); err != nil {
		return "", errUnavailable
	}
	return hex.EncodeToString(value), nil
}

func RandomHex16(errUnavailable error) (string, error) {
	return RandomHex(16, errUnavailable)
}

func WriteBytes(ctx context.Context, file *os.File, data []byte, syncFile func(*os.File) error, errUnavailable error) error {
	for offset := 0; offset < len(data); {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := file.Write(data[offset:min(offset+32*1024, len(data))])
		offset += n
		if err != nil || n == 0 {
			return errUnavailable
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := syncFile(file); err != nil {
		return errUnavailable
	}
	return nil
}

// UnlinkExact removes name from directory only if it is an owned regular file
// matching expected identity. When ignoreMissing is true, ENOENT succeeds.
func UnlinkExact(directory *os.File, name string, expected Identity, ignoreMissing bool, errUnavailable error) error {
	file, stat, err := OpenRegular(directory, name, unix.O_RDONLY, errUnavailable)
	if ignoreMissing && errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return errUnavailable
	}
	defer file.Close()
	if StatIdentity(stat) != expected {
		return errUnavailable
	}
	if err := unix.Unlinkat(int(directory.Fd()), name, 0); err != nil {
		return errUnavailable
	}
	return nil
}

// AvailableBytes returns the unprivileged free bytes on the filesystem of fd.
func AvailableBytes(fd int, errUnavailable error) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Fstatfs(fd, &stat); err != nil || stat.Bsize <= 0 || stat.Bavail > ^uint64(0)/uint64(stat.Bsize) {
		return 0, errUnavailable
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

// InspectInertRegular checks an unused temporary file without reading bytes
// that can never become store authority. It must not be used for a publication
// candidate or an authoritative file.
func InspectInertRegular(ctx context.Context, directory *os.File, name string, limit int64, errUnavailable error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	file, stat, err := OpenRegular(directory, name, unix.O_RDONLY, errUnavailable)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, errUnavailable
	}
	defer file.Close()
	if stat.Size < 0 || stat.Size > limit {
		return false, errUnavailable
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &after); err != nil || !OwnedRegular(after) || StatIdentity(after) != StatIdentity(stat) || after.Size != stat.Size || after.Mtim != stat.Mtim || after.Ctim != stat.Ctim {
		return false, errUnavailable
	}
	if err := CheckNamed(directory, name, StatIdentity(stat), false, errUnavailable); err != nil {
		return false, err
	}
	return true, nil
}
