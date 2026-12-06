//go:build linux

package lifecycle

import (
	"context"
	"errors"
	"os"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

type trackedFile = pinnedfs.TrackedFile

func fileIdentity(stat unix.Stat_t) identity { return pinnedfs.StatIdentity(stat) }
func ownedRegular(stat unix.Stat_t) bool     { return pinnedfs.OwnedRegular(stat) }
func ownedDirectory(stat unix.Stat_t) bool   { return pinnedfs.OwnedDirectory(stat) }
func validDirectory(path string) bool        { return pinnedfs.ValidDirectory(path) }

func openRoot(ctx context.Context, path string, create bool) (*os.File, identity, error) {
	return pinnedfs.OpenRoot(ctx, path, create, "lifecycle directory", ErrUnavailable)
}

func openRegular(directory *os.File, name string, flags int) (*os.File, unix.Stat_t, error) {
	return pinnedfs.OpenRegular(directory, name, flags, ErrUnavailable)
}

func readRegular(ctx context.Context, directory *os.File, name string, limit int64) ([]byte, trackedFile, error) {
	return pinnedfs.ReadRegular(ctx, directory, name, limit, ErrUnavailable)
}

// inspectInertRegular checks an unused temporary file without reading bytes
// that can never become lifecycle authority. It must not be used for a
// publication candidate or an authoritative file.
func inspectInertRegular(ctx context.Context, directory *os.File, name string, limit int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	file, stat, err := openRegular(directory, name, unix.O_RDONLY)
	if errors.Is(err, unix.ENOENT) {
		return false, nil
	}
	if err != nil {
		return false, ErrUnavailable
	}
	defer file.Close()
	if stat.Size < 0 || stat.Size > limit {
		return false, ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var after unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &after); err != nil || !ownedRegular(after) || fileIdentity(after) != fileIdentity(stat) || after.Size != stat.Size || after.Mtim != stat.Mtim || after.Ctim != stat.Ctim {
		return false, ErrUnavailable
	}
	if err := checkNamed(directory, name, fileIdentity(stat), false); err != nil {
		return false, err
	}
	return true, nil
}

func checkNamed(directory *os.File, name string, expected identity, isDirectory bool) error {
	return pinnedfs.CheckNamed(directory, name, expected, isDirectory, ErrUnavailable)
}

func listNames(directory *os.File) ([]string, error) {
	return pinnedfs.ListNames(directory, "lifecycle directory listing", MaxGenerations+127, ErrUnavailable, ErrUnavailable)
}

func randomID() (string, error) {
	return pinnedfs.RandomHex16(ErrUnavailable)
}

func (s *Store) writeBytes(ctx context.Context, file *os.File, data []byte) error {
	return pinnedfs.WriteBytes(ctx, file, data, s.syncFile, ErrUnavailable)
}

// atomicWrite preserves both the candidate and the journal on uncertain
// publication. A failed directory fsync poisons this Store until it is reopened.
// The returned file is Present exactly when rename succeeded, even on error.
func (s *Store) atomicWrite(ctx context.Context, name string, data []byte, expected trackedFile) (trackedFile, error) {
	if err := s.checkTracked(ctx, name, expected); err != nil {
		return trackedFile{}, err
	}
	token, err := randomID()
	if err != nil {
		return trackedFile{}, err
	}
	temporary := ".next-" + token
	file, stat, err := openRegular(s.directory, temporary, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return trackedFile{}, ErrUnavailable
	}
	id := fileIdentity(stat)
	defer file.Close()
	published := false
	defer func() {
		if !published && checkNamed(s.directory, temporary, id, false) == nil {
			// This exact temporary inode belongs to this call. Failure to remove
			// it leaves inert debris, never a generation or manifest authority.
			_ = unix.Unlinkat(int(s.directory.Fd()), temporary, 0)
		}
	}()
	if err := s.writeBytes(ctx, file, data); err != nil {
		return trackedFile{}, err
	}
	if err := s.checkRoot(ctx); err != nil {
		return trackedFile{}, err
	}
	if err := s.checkTracked(ctx, name, expected); err != nil {
		return trackedFile{}, err
	}
	if err := checkNamed(s.directory, temporary, id, false); err != nil {
		return trackedFile{}, err
	}
	if err := ctx.Err(); err != nil {
		return trackedFile{}, err
	}
	flags := uint(0)
	if !expected.Present {
		flags = unix.RENAME_NOREPLACE
	}
	if err := unix.Renameat2(int(s.directory.Fd()), temporary, int(s.directory.Fd()), name, flags); err != nil {
		return trackedFile{}, ErrUnavailable
	}
	published = true
	result := trackedFile{Present: true, Identity: id, Digest: digest(data)}
	if err := s.syncDirectory(s.directory); err != nil {
		s.degraded = true
		return result, ErrRecoveryRequired
	}
	if err := checkNamed(s.directory, name, id, false); err != nil {
		s.degraded = true
		return result, ErrRecoveryRequired
	}
	return result, nil
}

func (s *Store) checkTracked(ctx context.Context, name string, expected trackedFile) error {
	_, actual, err := readRegular(ctx, s.directory, name, maxMetadataBytes)
	if err != nil {
		return err
	}
	if actual != expected {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) removeTracked(ctx context.Context, name string, expected trackedFile) error {
	if !expected.Present {
		return ErrConflict
	}
	if err := s.checkRoot(ctx); err != nil {
		return err
	}
	if err := s.checkTracked(ctx, name, expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(s.directory.Fd()), name, 0); err != nil {
		return ErrUnavailable
	}
	if err := s.syncDirectory(s.directory); err != nil {
		s.degraded = true
		return ErrRecoveryRequired
	}
	return nil
}
