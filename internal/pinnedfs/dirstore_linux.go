//go:build linux

package pinnedfs

import (
	"context"
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// DirStoreConfig defines the fixed filenames, limits, labels, and error
// sentinels for a dual-locked pinned directory store.
type DirStoreConfig struct {
	DirLabel            string
	ListingLabel        string
	MarkerName          string
	LockName            string
	MaxMetadataBytes    int64
	MaxCheckBytes       int64
	MaxDirEntries       int
	ErrInvalid          error
	ErrBusy             error
	ErrUnavailable      error
	ErrRecoveryRequired error
	ErrTooManyEntries   error
}

// DirStoreOpenHooks supplies store-specific marker validation, dm/LVM device
// rebinding, and initial file creation during OpenDirStore.
type DirStoreOpenHooks struct {
	ParseMarker  func(data []byte) (lockIdentity Identity, err error)
	RebindMarker func(newLock Identity) ([]byte, error)
	InitNew      func(ctx context.Context, ds *DirStore, trackCreated func(name string, file TrackedFile)) (markerData []byte, err error)
}

// DirStore encapsulates the shared dual-flock, owner-marker verification,
// context-aware serialization gate, root integrity checking, and atomic
// Renameat2 publication machinery shared by pinned-directory stores.
type DirStore struct {
	cfg           DirStoreConfig
	Gate          chan struct{}
	Path          string
	Directory     *os.File
	DirectoryID   Identity
	Lock          *os.File
	LockID        Identity
	MarkerFile    TrackedFile
	Closed        bool
	Degraded      bool
	SyncFile      func(*os.File) error
	SyncDirectory func(*os.File) error
	Rename        func(int, string, int, string, uint) error
}

// OpenDirStore opens or initializes a pinned directory store under dual
// non-blocking flocks (root directory + registered lock file), verifies or
// publishes the owner marker, and rebinds the marker's lock device number if
// dm/LVM device numbering changed across a host reboot.
func OpenDirStore(ctx context.Context, path string, cfg DirStoreConfig, hooks DirStoreOpenHooks) (*DirStore, error) {
	if !ValidDirectory(path) {
		return nil, cfg.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, id, err := OpenRoot(ctx, path, true, cfg.DirLabel, cfg.ErrUnavailable)
	if err != nil {
		return nil, err
	}
	ds := &DirStore{
		cfg:           cfg,
		Gate:          make(chan struct{}, 1),
		Path:          path,
		Directory:     root,
		DirectoryID:   id,
		SyncFile:      func(file *os.File) error { return file.Sync() },
		SyncDirectory: func(file *os.File) error { return file.Sync() },
		Rename:        unix.Renameat2,
	}
	ds.Gate <- struct{}{}
	success := false
	created := make(map[string]TrackedFile)
	trackCreated := func(name string, file TrackedFile) {
		if file.Present {
			created[name] = file
		}
	}
	defer func() {
		if !success {
			// Only an unpublished initial claim can remove the exact inodes
			// created by this call while the root flock is held. A process
			// crash has no such in-memory ownership proof.
			if len(created) > 0 {
				_, actualMarker, readErr := ReadRegular(context.Background(), root, cfg.MarkerName, cfg.MaxMetadataBytes, cfg.ErrUnavailable)
				if readErr == nil && !actualMarker.Present {
					for name, file := range created {
						if CheckNamed(root, name, file.Identity, false, cfg.ErrUnavailable) == nil {
							_ = unix.Unlinkat(int(root.Fd()), name, 0)
						}
					}
					_ = root.Sync()
				}
			}
			_ = ds.CloseDescriptors()
		}
	}()
	if err := unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, cfg.ErrBusy
		}
		return nil, cfg.ErrUnavailable
	}
	data, markerFile, err := ReadRegular(ctx, root, cfg.MarkerName, cfg.MaxMetadataBytes, cfg.ErrUnavailable)
	if err != nil {
		return nil, err
	}
	rebindMarker := false
	if markerFile.Present {
		lockIdentity, err := hooks.ParseMarker(data)
		if err != nil {
			return nil, err
		}
		ds.MarkerFile = markerFile
		file, stat, err := OpenRegular(root, cfg.LockName, unix.O_RDWR, cfg.ErrUnavailable)
		if err != nil || stat.Size != 0 || uint64(stat.Dev) != ds.DirectoryID.Device || stat.Ino != lockIdentity.Inode {
			if file != nil {
				file.Close()
			}
			return nil, cfg.ErrUnavailable
		}
		ds.Lock = file
		ds.LockID = StatIdentity(stat)
		rebindMarker = lockIdentity.Device != ds.DirectoryID.Device
	} else {
		names, err := ds.ListNames()
		if err != nil {
			return nil, err
		}
		if len(names) != 0 {
			return nil, cfg.ErrRecoveryRequired
		}
		file, stat, err := OpenRegular(root, cfg.LockName, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, cfg.ErrUnavailable)
		if err != nil {
			return nil, cfg.ErrUnavailable
		}
		ds.Lock = file
		ds.LockID = StatIdentity(stat)
		trackCreated(cfg.LockName, TrackedFile{Present: true, Identity: ds.LockID})
	}
	if err := unix.Flock(int(ds.Lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, cfg.ErrBusy
		}
		return nil, cfg.ErrUnavailable
	}
	if !ds.MarkerFile.Present {
		if err := ds.Lock.Sync(); err != nil {
			return nil, cfg.ErrUnavailable
		}
		markerData, err := hooks.InitNew(ctx, ds, trackCreated)
		if err != nil {
			return nil, err
		}
		written, err := ds.Replace(ctx, cfg.MarkerName, markerData, TrackedFile{})
		if err != nil {
			return nil, err
		}
		ds.MarkerFile = written
	} else if rebindMarker {
		// Linux dm/LVM device numbers can change across host reboots while
		// preserving the same lock inode inside the pinned root directory.
		markerData, err := hooks.RebindMarker(ds.LockID)
		if err != nil {
			return nil, err
		}
		written, err := ds.Replace(ctx, cfg.MarkerName, markerData, ds.MarkerFile)
		if err != nil {
			return nil, err
		}
		ds.MarkerFile = written
	}
	success = true
	return ds, nil
}

// Enter acquires the context-aware serialization gate and rejects closed or
// degraded stores.
func (s *DirStore) Enter(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-s.Gate:
	}
	if err := ctx.Err(); err != nil {
		s.Leave()
		return err
	}
	if s.Closed {
		s.Leave()
		return s.cfg.ErrUnavailable
	}
	if s.Degraded {
		s.Leave()
		return s.cfg.ErrRecoveryRequired
	}
	return nil
}

// Leave releases the serialization gate.
func (s *DirStore) Leave() { s.Gate <- struct{}{} }

// CheckRoot verifies that the pinned directory path, open directory inode,
// registered lock file, both process flocks, and the published owner marker
// remain intact.
func (s *DirStore) CheckRoot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.Closed || s.Directory == nil || s.Lock == nil {
		return s.cfg.ErrUnavailable
	}
	root, id, err := OpenRoot(ctx, s.Path, false, s.cfg.DirLabel, s.cfg.ErrUnavailable)
	if err != nil {
		return err
	}
	root.Close()
	if id != s.DirectoryID {
		return s.cfg.ErrUnavailable
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(s.Directory.Fd()), &stat); err != nil || !OwnedDirectory(stat) || StatIdentity(stat) != s.DirectoryID {
		return s.cfg.ErrUnavailable
	}
	if err := CheckNamed(s.Directory, s.cfg.LockName, s.LockID, false, s.cfg.ErrUnavailable); err != nil {
		return err
	}
	if err := unix.Fstat(int(s.Lock.Fd()), &stat); err != nil || !OwnedRegular(stat) || StatIdentity(stat) != s.LockID || stat.Size != 0 {
		return s.cfg.ErrUnavailable
	}
	if err := unix.Flock(int(s.Directory.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return s.cfg.ErrUnavailable
	}
	if err := unix.Flock(int(s.Lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return s.cfg.ErrUnavailable
	}
	if s.MarkerFile.Present {
		return s.CheckTracked(ctx, s.cfg.MarkerName, s.MarkerFile)
	}
	return nil
}

// CheckTracked verifies that name in the root directory matches expected
// presence, inode identity, and SHA-256 digest.
func (s *DirStore) CheckTracked(ctx context.Context, name string, expected TrackedFile) error {
	_, actual, err := ReadRegular(ctx, s.Directory, name, s.cfg.MaxCheckBytes, s.cfg.ErrUnavailable)
	if err != nil {
		return err
	}
	if actual != expected {
		return s.cfg.ErrUnavailable
	}
	return nil
}

// ListNames returns all entry basenames in the pinned root directory.
func (s *DirStore) ListNames() ([]string, error) {
	return ListNames(s.Directory, s.cfg.ListingLabel, s.cfg.MaxDirEntries, s.cfg.ErrUnavailable, s.cfg.ErrTooManyEntries)
}

// CreateTemporary creates, writes, and fsyncs an owned ".next-<hex>" candidate
// file inside the pinned root directory.
func (s *DirStore) CreateTemporary(ctx context.Context, data []byte) (string, TrackedFile, error) {
	if err := s.CheckRoot(ctx); err != nil {
		return "", TrackedFile{}, err
	}
	id, err := RandomHex16(s.cfg.ErrUnavailable)
	if err != nil {
		return "", TrackedFile{}, err
	}
	name := ".next-" + id
	file, stat, err := OpenRegular(s.Directory, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, s.cfg.ErrUnavailable)
	if err != nil {
		return "", TrackedFile{}, s.cfg.ErrUnavailable
	}
	defer file.Close()
	tracked := TrackedFile{Present: true, Identity: StatIdentity(stat), Digest: Digest(data)}
	if err := WriteBytes(ctx, file, data, s.SyncFile, s.cfg.ErrUnavailable); err != nil {
		s.RemoveOwnedTemporary(name, tracked)
		return "", TrackedFile{}, err
	}
	if err := CheckNamed(s.Directory, name, tracked.Identity, false, s.cfg.ErrUnavailable); err != nil {
		return "", TrackedFile{}, err
	}
	return name, tracked, nil
}

// RemoveOwnedTemporary unlinks name only when it is a temporary basename still
// matching expected's exact inode identity. Process-restart debris is untouched.
func (s *DirStore) RemoveOwnedTemporary(name string, expected TrackedFile) {
	if !TemporaryName(name) || !expected.Present || s.Directory == nil {
		return
	}
	if CheckNamed(s.Directory, name, expected.Identity, false, s.cfg.ErrUnavailable) == nil {
		_ = unix.Unlinkat(int(s.Directory.Fd()), name, 0)
	}
}

// Publish atomically renames temporary onto name using Renameat2 (with
// RENAME_NOREPLACE when expected is absent) and fsyncs the root directory.
// The returned TrackedFile is Present iff rename succeeded, even when a
// subsequent directory fsync or verification fails and poisons the store.
func (s *DirStore) Publish(ctx context.Context, temporary string, candidate TrackedFile, name string, expected TrackedFile) (TrackedFile, error) {
	if err := s.CheckRoot(ctx); err != nil {
		return TrackedFile{}, err
	}
	if err := s.CheckTracked(ctx, name, expected); err != nil {
		return TrackedFile{}, err
	}
	if err := s.CheckTracked(ctx, temporary, candidate); err != nil {
		return TrackedFile{}, err
	}
	if err := ctx.Err(); err != nil {
		return TrackedFile{}, err
	}
	flags := uint(0)
	if !expected.Present {
		flags = unix.RENAME_NOREPLACE
	}
	if err := s.Rename(int(s.Directory.Fd()), temporary, int(s.Directory.Fd()), name, flags); err != nil {
		return TrackedFile{}, s.cfg.ErrUnavailable
	}
	// After rename the new file is already visible. A late cancellation cannot
	// authorize undoing it, and a failed sync leaves an uncertain outcome.
	if err := s.SyncDirectory(s.Directory); err != nil {
		s.Degraded = true
		return candidate, s.cfg.ErrRecoveryRequired
	}
	if err := CheckNamed(s.Directory, name, candidate.Identity, false, s.cfg.ErrUnavailable); err != nil {
		s.Degraded = true
		return candidate, s.cfg.ErrRecoveryRequired
	}
	return candidate, nil
}

// Replace writes data to a temporary file and atomically publishes it to name.
func (s *DirStore) Replace(ctx context.Context, name string, data []byte, expected TrackedFile) (TrackedFile, error) {
	if err := s.CheckTracked(ctx, name, expected); err != nil {
		return TrackedFile{}, err
	}
	temporary, candidate, err := s.CreateTemporary(ctx, data)
	if err != nil {
		return TrackedFile{}, err
	}
	defer s.RemoveOwnedTemporary(temporary, candidate)
	return s.Publish(ctx, temporary, candidate, name, expected)
}

// RemoveTracked verifies root and tracked file identity, unlinks name, and
// fsyncs the root directory.
func (s *DirStore) RemoveTracked(ctx context.Context, name string, expected TrackedFile, errConflict error) error {
	if !expected.Present {
		return errConflict
	}
	if err := s.CheckRoot(ctx); err != nil {
		return err
	}
	if err := s.CheckTracked(ctx, name, expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Unlinkat(int(s.Directory.Fd()), name, 0); err != nil {
		return s.cfg.ErrUnavailable
	}
	if err := s.SyncDirectory(s.Directory); err != nil {
		s.Degraded = true
		return s.cfg.ErrRecoveryRequired
	}
	return nil
}

// Close waits for any in-flight gated operation and releases both locks.
// It is safe to call concurrently or repeatedly.
func (s *DirStore) Close() error {
	<-s.Gate
	defer s.Leave()
	if s.Closed {
		return nil
	}
	s.Closed = true
	return s.CloseDescriptors()
}

// CloseDescriptors closes the lock and directory descriptors without waiting on Gate.
func (s *DirStore) CloseDescriptors() error {
	var result error
	if s.Lock != nil {
		result = errors.Join(result, s.Lock.Close())
		s.Lock = nil
	}
	if s.Directory != nil {
		result = errors.Join(result, s.Directory.Close())
		s.Directory = nil
	}
	return result
}
