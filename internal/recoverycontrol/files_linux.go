//go:build linux

package recoverycontrol

import (
	"context"
	"os"
	"strings"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

type trackedFile = pinnedfs.TrackedFile

func statIdentity(stat unix.Stat_t) identity { return pinnedfs.StatIdentity(stat) }
func ownedRegular(stat unix.Stat_t) bool     { return pinnedfs.OwnedRegular(stat) }
func ownedDirectory(stat unix.Stat_t) bool   { return pinnedfs.OwnedDirectory(stat) }
func validDirectory(path string) bool        { return pinnedfs.ValidDirectory(path) }
func temporaryName(name string) bool {
	return strings.HasPrefix(name, ".next-") && validHex(strings.TrimPrefix(name, ".next-"), 32)
}

func openRoot(ctx context.Context, path string, create bool) (*os.File, identity, error) {
	return pinnedfs.OpenRoot(ctx, path, create, "recovery control directory", ErrUnavailable)
}

func openRegular(directory *os.File, name string, flags int) (*os.File, unix.Stat_t, error) {
	return pinnedfs.OpenRegular(directory, name, flags, ErrUnavailable)
}

func namedIdentity(directory *os.File, name string, expected identity) error {
	return pinnedfs.CheckNamed(directory, name, expected, false, ErrUnavailable)
}

func readFile(ctx context.Context, directory *os.File, name string, limit int64) ([]byte, trackedFile, error) {
	return pinnedfs.ReadRegular(ctx, directory, name, limit, ErrUnavailable)
}

func directoryNames(directory *os.File) ([]string, error) {
	return pinnedfs.ListNames(directory, "recovery control directory listing", maxDirectoryEntries, ErrUnavailable, ErrRecoveryRequired)
}

func newID() (string, error) {
	return pinnedfs.RandomHex16(ErrUnavailable)
}

func (s *Store) write(ctx context.Context, file *os.File, data []byte) error {
	return pinnedfs.WriteBytes(ctx, file, data, s.syncFile, ErrUnavailable)
}

func (s *Store) checkFile(ctx context.Context, name string, expected trackedFile) error {
	_, actual, err := readFile(ctx, s.directory, name, maxRecordBytes)
	if err != nil {
		return err
	}
	if actual != expected {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) createTemporary(ctx context.Context, data []byte) (string, trackedFile, error) {
	if err := s.checkRoot(ctx); err != nil {
		return "", trackedFile{}, err
	}
	id, err := newID()
	if err != nil {
		return "", trackedFile{}, err
	}
	name := ".next-" + id
	file, stat, err := openRegular(s.directory, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return "", trackedFile{}, ErrUnavailable
	}
	defer file.Close()
	tracked := trackedFile{Present: true, Identity: statIdentity(stat), Digest: hash(data)}
	if err := s.write(ctx, file, data); err != nil {
		s.removeOwnedTemporary(name, tracked)
		return "", trackedFile{}, err
	}
	if err := namedIdentity(s.directory, name, tracked.Identity); err != nil {
		return "", trackedFile{}, err
	}
	return name, tracked, nil
}

// removeOwnedTemporary never scans for names to delete. Its identity must have
// been created by this exact call; process-restart debris remains untouched.
func (s *Store) removeOwnedTemporary(name string, expected trackedFile) {
	if !temporaryName(name) || !expected.Present || s.directory == nil {
		return
	}
	if namedIdentity(s.directory, name, expected.Identity) == nil {
		_ = unix.Unlinkat(int(s.directory.Fd()), name, 0)
	}
}

func (s *Store) publish(ctx context.Context, temporary string, candidate trackedFile, name string, expected trackedFile) (trackedFile, error) {
	if err := s.checkRoot(ctx); err != nil {
		return trackedFile{}, err
	}
	if err := s.checkFile(ctx, name, expected); err != nil {
		return trackedFile{}, err
	}
	if err := s.checkFile(ctx, temporary, candidate); err != nil {
		return trackedFile{}, err
	}
	if err := ctx.Err(); err != nil {
		return trackedFile{}, err
	}
	flags := uint(0)
	if !expected.Present {
		flags = unix.RENAME_NOREPLACE
	}
	if err := s.rename(int(s.directory.Fd()), temporary, int(s.directory.Fd()), name, flags); err != nil {
		return trackedFile{}, ErrUnavailable
	}
	// After rename the new record is already visible. A late cancellation
	// cannot authorize undoing it, and a failed sync is an uncertain outcome.
	if err := s.syncDirectory(s.directory); err != nil {
		s.degraded = true
		return candidate, ErrRecoveryRequired
	}
	if err := namedIdentity(s.directory, name, candidate.Identity); err != nil {
		s.degraded = true
		return candidate, ErrRecoveryRequired
	}
	return candidate, nil
}

func (s *Store) replace(ctx context.Context, name string, data []byte, expected trackedFile) (trackedFile, error) {
	temporary, candidate, err := s.createTemporary(ctx, data)
	if err != nil {
		return trackedFile{}, err
	}
	defer s.removeOwnedTemporary(temporary, candidate)
	return s.publish(ctx, temporary, candidate, name, expected)
}
