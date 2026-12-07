//go:build linux

package diagnostics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/pinnedfs"
	"golang.org/x/sys/unix"
)

const (
	markerName       = ".goby-diagnostics.json"
	lockName         = ".goby-diagnostics.lock"
	maxManifestBytes = 128 << 10
	maxDirectorySize = 4096
)

type identity = pinnedfs.Identity

type entry struct {
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	ID       identity  `json:"identity"`
	Closed   bool      `json:"closed"`
	Size     int64     `json:"size"`
	Deleting bool      `json:"deleting,omitempty"`
}

type manifest struct {
	Version int     `json:"version"`
	Token   string  `json:"token"`
	Files   []entry `json:"files"`
}

// Store owns a dedicated directory and an exclusive process lock. All path
// operations below are relative to its pinned directory descriptor. Files are
// readable only after matching their persisted device/inode registration.
type Store struct {
	mu           sync.Mutex
	cfg          Config
	directory    *os.File
	directoryDev uint64
	lock         *os.File
	lockID       identity
	markerID     identity
	registry     manifest
	active       *os.File
	activeName   string
	activeSize   int64
	activeDay    string
	degraded     bool
	closed       bool
	closeDone    chan struct{}
	closeErr     error
	readers      map[*Snapshot]struct{}
	now          func() time.Time
	write        func(*os.File, []byte) (int, error)
	syncFile     func(*os.File) error
	freeBytes    func(int) (uint64, error)

	writerMu     sync.Mutex
	writeQueue   []*diagnosticWrite
	queuedBytes  int
	queueChanged chan struct{}
	writeStop    chan struct{}
	writerDone   chan struct{}
}

// Open never imports arbitrary existing logs. A new directory must be empty;
// a reused directory must contain a valid ownership marker and registry.
func Open(config Config) (*Store, error) {
	cfg := config.WithDefaults()
	if !validConfig(cfg) {
		return nil, ErrInvalid
	}
	directory, directoryDev, err := openDirectory(cfg.Directory)
	if err != nil {
		return nil, ErrUnavailable
	}
	s := &Store{
		cfg: cfg, directory: directory, directoryDev: directoryDev, readers: make(map[*Snapshot]struct{}),
		now: time.Now, write: func(f *os.File, p []byte) (int, error) { return f.Write(p) },
		syncFile: func(f *os.File) error { return f.Sync() }, freeBytes: availableBytes,
	}
	success := false
	defer func() {
		if !success {
			s.closeDescriptors()
		}
	}()
	if err := s.acquireLock(); err != nil {
		return nil, err
	}
	if err := s.loadRegistry(); err != nil {
		return nil, err
	}
	if err := s.recoverFiles(); err != nil {
		return nil, err
	}
	if err := s.pruneLocked(s.now().UTC(), true); err != nil {
		return nil, err
	}
	if err := s.createActiveLocked(s.now().UTC()); err != nil {
		return nil, err
	}
	s.startWriter()
	success = true
	return s, nil
}

func validConfig(c Config) bool {
	return filepath.IsAbs(c.Directory) && filepath.Clean(c.Directory) == c.Directory && c.Directory != "/" &&
		c.MaxFileBytes >= MaxRecordBytes && c.MaxFileBytes <= MaxReadBytes && c.MaxFiles >= 1 && c.MaxFiles <= 256 &&
		c.RetentionDays >= 1 && c.RetentionDays <= 365 && c.MinFreeBytes > 0 && c.MinFreeBytes <= 1<<40
}

func openDirectory(path string) (*os.File, uint64, error) {
	dir, id, err := pinnedfs.OpenRoot(context.Background(), path, true, "diagnostics directory", ErrUnavailable)
	if err != nil {
		return nil, 0, err
	}
	return dir, id.Device, nil
}

func (s *Store) openFile(name string, flags int) (*os.File, unix.Stat_t, error) {
	var stat unix.Stat_t
	if !validBasename(name) {
		return nil, stat, ErrInvalid
	}
	return pinnedfs.OpenRegular(s.directory, name, flags, ErrUnavailable)
}

func ownedRegular(stat unix.Stat_t) bool    { return pinnedfs.OwnedRegular(stat) }
func fileIdentity(stat unix.Stat_t) identity { return pinnedfs.StatIdentity(stat) }

func validBasename(name string) bool {
	return name != "" && len(name) <= 160 && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func (s *Store) acquireLock() error {
	file, stat, err := s.openFile(lockName, unix.O_RDWR|unix.O_CREAT)
	if err != nil || stat.Size != 0 {
		if file != nil {
			file.Close()
		}
		return ErrUnavailable
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ErrBusy
		}
		return ErrUnavailable
	}
	s.lock = file
	s.lockID = fileIdentity(stat)
	return nil
}

func (s *Store) directoryNames() ([]string, error) {
	return pinnedfs.ListNames(s.directory, "diagnostics directory listing", maxDirectorySize, ErrUnavailable, ErrUnavailable)
}

func (s *Store) loadRegistry() error {
	file, stat, err := s.openMarkerForLoad()
	if errors.Is(err, unix.ENOENT) {
		names, err := s.directoryNames()
		if err != nil {
			return err
		}
		for _, name := range names {
			if name != lockName {
				return ErrUnavailable
			}
		}
		token, err := randomToken(16)
		if err != nil {
			return ErrUnavailable
		}
		s.registry = manifest{Version: 1, Token: token, Files: []entry{}}
		return s.persistRegistryLocked()
	}
	if err != nil {
		return ErrUnavailable
	}
	defer file.Close()
	if stat.Size < 1 || stat.Size > maxManifestBytes {
		return ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(file, maxManifestBytes+1))
	if err != nil || len(data) > maxManifestBytes {
		return ErrUnavailable
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&s.registry); err != nil || decoder.Decode(new(any)) != io.EOF {
		return ErrUnavailable
	}
	if s.registry.Version != 1 || !hexToken(s.registry.Token, 32) || len(s.registry.Files) > 256 {
		return ErrUnavailable
	}
	s.markerID = fileIdentity(stat)
	if stat.Nlink == 2 {
		if err := s.recoverInitialMarkerLink(file); err != nil {
			return err
		}
	}
	seen := make(map[string]bool)
	active := 0
	for _, item := range s.registry.Files {
		if !s.validLogName(item.Name) || seen[item.Name] || item.Created.IsZero() || item.Created.After(s.now().Add(24*time.Hour)) ||
			item.Size < 0 || item.Size > MaxReadBytes || item.ID.Inode == 0 {
			return ErrUnavailable
		}
		seen[item.Name] = true
		if item.Deleting && !item.Closed {
			return ErrUnavailable
		}
		if !item.Closed {
			active++
		}
	}
	if active > 1 {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) openMarkerForLoad() (*os.File, unix.Stat_t, error) {
	var stat unix.Stat_t
	fd, err := unix.Openat(int(s.directory.Fd()), markerName, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, stat, err
	}
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Mode&07777 != 0600 || stat.Uid != uint32(os.Geteuid()) || stat.Nlink < 1 || stat.Nlink > 2 {
		unix.Close(fd)
		return nil, stat, ErrUnavailable
	}
	return os.NewFile(uintptr(fd), markerName), stat, nil
}

func (s *Store) recoverInitialMarkerLink(marker *os.File) error {
	// linkat publishes the very first, empty registry before removing its
	// temporary name. Only that exact same-inode, service-owned link is eligible
	// for recovery; arbitrary external or extra hard links remain forbidden.
	if len(s.registry.Files) != 0 {
		return ErrUnavailable
	}
	names, err := s.directoryNames()
	if err != nil || len(names) != 3 {
		return ErrUnavailable
	}
	var temporary string
	prefix := ".goby-" + s.registry.Token + "-"
	for _, name := range names {
		if name == markerName || name == lockName {
			continue
		}
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".tmp") ||
			!hexToken(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".tmp"), 16) {
			return ErrUnavailable
		}
		temporary = name
	}
	if temporary == "" {
		return ErrUnavailable
	}
	fd, err := unix.Openat(int(s.directory.Fd()), temporary, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return ErrUnavailable
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || fileIdentity(stat) != s.markerID || stat.Nlink != 2 {
		return ErrUnavailable
	}
	if err := unix.Unlinkat(int(s.directory.Fd()), temporary, 0); err != nil {
		return ErrUnavailable
	}
	if err := unix.Fstat(int(marker.Fd()), &stat); err != nil || !ownedRegular(stat) {
		return ErrUnavailable
	}
	if err := s.syncFile(s.directory); err != nil {
		return ErrUnavailable
	}
	return nil
}

func hexToken(token string, length int) bool { return pinnedfs.ValidLowerHex(token, length) }
func randomToken(size int) (string, error)   { return pinnedfs.RandomHex(size, ErrUnavailable) }

func (s *Store) validLogName(name string) bool {
	prefix := "goby-" + s.registry.Token + "-"
	return validBasename(name) && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".jsonl") &&
		hexToken(strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".jsonl"), 32)
}

func (s *Store) registeredFile(item entry, flags int) (*os.File, unix.Stat_t, error) {
	file, stat, err := s.openFile(item.Name, flags)
	if err != nil {
		return nil, stat, ErrUnavailable
	}
	if fileIdentity(stat) != item.ID || stat.Size < 0 || stat.Size > MaxReadBytes || item.Closed && stat.Size != item.Size {
		file.Close()
		return nil, stat, ErrUnavailable
	}
	return file, stat, nil
}

func (s *Store) recoverFiles() error {
	changed := false
	for index := 0; index < len(s.registry.Files); {
		item := &s.registry.Files[index]
		if item.Deleting {
			if item.ID.Device != 0 && item.ID.Device != s.directoryDev {
				// Linux dm/LVM device numbers can change across host reboots while
				// keeping the same filesystem inode inside the pinned directory.
				file, stat, err := s.openFile(item.Name, unix.O_RDONLY)
				if err == nil {
					file.Close()
					if stat.Size == item.Size {
						_, _ = pinnedfs.RebindDevice(&item.ID, fileIdentity(stat), s.directoryDev)
					}
				}
			}
			if err := s.completeDeletionLocked(index); err != nil {
				return err
			}
			continue
		}
		flags := unix.O_RDONLY
		if !item.Closed {
			flags = unix.O_RDWR
		}
		file, stat, err := s.openFile(item.Name, flags)
		if err != nil {
			return ErrUnavailable
		}
		rebound, ok := pinnedfs.RebindDevice(&item.ID, fileIdentity(stat), s.directoryDev)
		if !ok || stat.Size < 0 || stat.Size > MaxReadBytes || item.Closed && stat.Size != item.Size {
			file.Close()
			return ErrUnavailable
		}
		if rebound {
			changed = true
		}
		if !item.Closed {
			// A crash can leave only the last record incomplete. Its bounded suffix
			// is discarded before the previous active file becomes immutable.
			start := stat.Size - MaxRecordBytes
			if start < 0 {
				start = 0
			}
			tail := make([]byte, stat.Size-start)
			if _, err := file.ReadAt(tail, start); err != nil && !errors.Is(err, io.EOF) {
				file.Close()
				return ErrUnavailable
			}
			last := bytes.LastIndexByte(tail, '\n')
			if last < 0 && start != 0 {
				file.Close()
				return ErrUnavailable
			}
			size := start + int64(last+1)
			if size != stat.Size {
				if err := file.Truncate(size); err != nil {
					file.Close()
					return ErrUnavailable
				}
			}
			if err := s.syncFile(file); err != nil {
				file.Close()
				return ErrUnavailable
			}
			item.Closed, item.Size = true, size
			changed = true
		}
		if err := file.Close(); err != nil {
			return ErrUnavailable
		}
		index++
	}
	if changed {
		return s.persistRegistryLocked()
	}
	return nil
}

func (s *Store) verifyMarkerLocked() error {
	if s.markerID.Inode == 0 {
		return nil
	}
	return pinnedfs.CheckNamed(s.directory, markerName, s.markerID, false, ErrUnavailable)
}

func (s *Store) verifyLockLocked() error {
	file, stat, err := s.openFile(lockName, unix.O_RDONLY)
	if err != nil {
		return ErrUnavailable
	}
	err = file.Close()
	if err != nil || stat.Size != 0 || fileIdentity(stat) != s.lockID {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) persistRegistryLocked() error {
	data, err := json.Marshal(s.registry)
	if err != nil || len(data) > maxManifestBytes {
		return ErrUnavailable
	}
	data = append(data, '\n')
	token, err := randomToken(8)
	if err != nil {
		return ErrUnavailable
	}
	name := ".goby-" + s.registry.Token + "-" + token + ".tmp"
	file, stat, err := s.openFile(name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return ErrUnavailable
	}
	committed := false
	defer func() {
		file.Close()
		if !committed {
			s.unlinkIdentity(name, fileIdentity(stat))
		}
	}()
	if err := s.writeAll(file, data); err != nil || s.syncFile(file) != nil {
		return ErrUnavailable
	}
	if err := s.verifyMarkerLocked(); err != nil {
		return err
	}
	if s.markerID.Inode == 0 {
		// linkat publishes the initial marker without ever replacing a file
		// introduced by another actor between the empty-directory check and now.
		if err := unix.Linkat(int(s.directory.Fd()), name, int(s.directory.Fd()), markerName, 0); err != nil {
			return ErrUnavailable
		}
		if err := unix.Unlinkat(int(s.directory.Fd()), name, 0); err != nil {
			return ErrUnavailable
		}
	} else if err := unix.Renameat(int(s.directory.Fd()), name, int(s.directory.Fd()), markerName); err != nil {
		return ErrUnavailable
	}
	committed = true
	s.markerID = fileIdentity(stat)
	if err := s.syncFile(s.directory); err != nil {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) writeAll(file *os.File, data []byte) error {
	for len(data) > 0 {
		n, err := s.write(file, data)
		if n < 0 || n > len(data) {
			return ErrUnavailable
		}
		data = data[n:]
		if err != nil || n == 0 {
			return ErrUnavailable
		}
	}
	return nil
}

func (s *Store) unlinkIdentity(name string, id identity) error {
	return pinnedfs.UnlinkExact(s.directory, name, id, false, ErrUnavailable)
}

func (s *Store) pruneLocked(now time.Time, reserveSlot bool) error {
	sort.Slice(s.registry.Files, func(i, j int) bool {
		if s.registry.Files[i].Created.Equal(s.registry.Files[j].Created) {
			return s.registry.Files[i].Name < s.registry.Files[j].Name
		}
		return s.registry.Files[i].Created.Before(s.registry.Files[j].Created)
	})
	maximum := s.cfg.MaxFiles
	if reserveSlot {
		maximum--
	}
	cutoff := now.Add(-time.Duration(s.cfg.RetentionDays) * 24 * time.Hour)
	for index := 0; index < len(s.registry.Files); {
		item := s.registry.Files[index]
		if !item.Closed || !(item.Created.Before(cutoff) || len(s.registry.Files) > maximum) {
			index++
			continue
		}
		// A durable deletion intent makes either side of an interrupted unlink
		// recoverable without adopting or deleting an unregistered file.
		s.registry.Files[index].Deleting = true
		if err := s.persistRegistryLocked(); err != nil {
			return err
		}
		if err := s.completeDeletionLocked(index); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) completeDeletionLocked(index int) error {
	item := s.registry.Files[index]
	file, stat, err := s.openFile(item.Name, unix.O_RDONLY)
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return ErrUnavailable
	}
	if file != nil {
		file.Close()
		if fileIdentity(stat) != item.ID || stat.Size != item.Size {
			return ErrUnavailable
		}
		if err := s.unlinkIdentity(item.Name, item.ID); err != nil {
			return err
		}
	}
	s.registry.Files = append(s.registry.Files[:index], s.registry.Files[index+1:]...)
	return s.persistRegistryLocked()
}

func (s *Store) createActiveLocked(now time.Time) error {
	if err := s.ensureSpaceLocked(int64(MaxRecordBytes)); err != nil {
		return err
	}
	token, err := randomToken(16)
	if err != nil {
		return ErrUnavailable
	}
	name := "goby-" + s.registry.Token + "-" + token + ".jsonl"
	file, stat, err := s.openFile(name, unix.O_WRONLY|unix.O_APPEND|unix.O_CREAT|unix.O_EXCL)
	if err != nil {
		return ErrUnavailable
	}
	item := entry{Name: name, Created: now.UTC(), ID: fileIdentity(stat)}
	s.registry.Files = append(s.registry.Files, item)
	previousMarkerID := s.markerID
	if err := s.persistRegistryLocked(); err != nil {
		file.Close()
		// A failed directory sync can follow a successful registry publication.
		// Preserve its registered inode so the next Open can recover the file.
		if s.markerID == previousMarkerID {
			s.registry.Files = s.registry.Files[:len(s.registry.Files)-1]
			s.unlinkIdentity(name, item.ID)
		}
		return err
	}
	s.active, s.activeName, s.activeSize, s.activeDay = file, name, 0, now.Format("2006-01-02")
	return nil
}

func (s *Store) finishActiveLocked() error {
	if s.active == nil {
		return nil
	}
	var item *entry
	for index := range s.registry.Files {
		if s.registry.Files[index].Name == s.activeName {
			item = &s.registry.Files[index]
			break
		}
	}
	if item == nil {
		return ErrUnavailable
	}
	check, stat, err := s.registeredFile(*item, unix.O_RDONLY)
	if err != nil {
		return ErrUnavailable
	}
	if err := check.Close(); err != nil || stat.Size != s.activeSize {
		return ErrUnavailable
	}
	if err := s.syncFile(s.active); err != nil {
		return ErrUnavailable
	}
	if err := s.active.Close(); err != nil {
		s.active = nil
		return ErrUnavailable
	}
	s.active = nil
	item.Closed = true
	item.Size = s.activeSize
	return s.persistRegistryLocked()
}

func availableBytes(fd int) (uint64, error) {
	return pinnedfs.AvailableBytes(fd, ErrUnavailable)
}

func (s *Store) ensureSpaceLocked(extra int64) error {
	free, err := s.freeBytes(int(s.directory.Fd()))
	if err != nil || free < uint64(s.cfg.MinFreeBytes+extra+maxManifestBytes) {
		return ErrUnavailable
	}
	return nil
}

func (s *Store) healthyLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stoppingWrites() {
		return ErrUnavailable
	}
	return s.healthyWriteLocked(ctx)
}

func (s *Store) healthyWriteLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.closed || s.degraded || s.directory == nil || s.lock == nil {
		return ErrUnavailable
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(s.directory.Fd()), &stat); err != nil || !pinnedfs.OwnedDirectory(stat) {
		s.degraded = true
		return ErrUnavailable
	}
	if err := s.verifyMarkerLocked(); err != nil {
		s.degraded = true
		return ErrUnavailable
	}
	if err := s.verifyLockLocked(); err != nil {
		s.degraded = true
		return ErrUnavailable
	}
	return nil
}

func (s *Store) degradeLocked() error {
	s.degraded = true
	return ErrUnavailable
}

func (s *Store) markDegraded() {
	s.mu.Lock()
	s.degraded = true
	s.mu.Unlock()
}

func (s *Store) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{
		Healthy: !s.closed && !s.stoppingWrites() && !s.degraded && s.directory != nil, Degraded: s.degraded || !s.closed && s.directory == nil, Closed: s.closed,
		MaxFileBytes: s.cfg.MaxFileBytes, MaxFiles: s.cfg.MaxFiles, RetentionDays: s.cfg.RetentionDays,
		MinFreeBytes: s.cfg.MinFreeBytes, Format: "jsonl",
	}
}

func (s *Store) List(ctx context.Context, options ListOptions) (Page, error) {
	page := Page{Items: []File{}}
	if options.StartIndex < 0 || options.Limit < 1 || options.Limit > 200 {
		return page, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.healthyLocked(ctx); err != nil {
		return page, err
	}
	if err := s.pruneLocked(s.now().UTC(), false); err != nil {
		return page, s.degradeLocked()
	}
	items := make([]File, 0, len(s.registry.Files))
	for _, item := range s.registry.Files {
		if err := ctx.Err(); err != nil {
			return Page{}, err
		}
		file, stat, err := s.registeredFile(item, unix.O_RDONLY)
		if err != nil {
			return Page{}, s.degradeLocked()
		}
		if err := file.Close(); err != nil || !item.Closed && stat.Size != s.activeSize {
			return Page{}, s.degradeLocked()
		}
		items = append(items, File{Name: item.Name, DateCreated: item.Created, DateModified: time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec)).UTC(), Size: stat.Size})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].DateCreated.Equal(items[j].DateCreated) {
			return items[i].Name > items[j].Name
		}
		return items[i].DateCreated.After(items[j].DateCreated)
	})
	page.TotalRecordCount = len(items)
	if options.StartIndex >= len(items) {
		return page, nil
	}
	end := options.StartIndex + options.Limit
	if end > len(items) {
		end = len(items)
	}
	page.Items = items[options.StartIndex:end]
	return page, nil
}

func (s *Store) Snapshot(ctx context.Context, name string) (*Snapshot, error) {
	if !validBasename(name) {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.healthyLocked(ctx); err != nil {
		return nil, err
	}
	if len(s.readers) >= MaxReaders {
		return nil, ErrBusy
	}
	var found *entry
	for index := range s.registry.Files {
		if s.registry.Files[index].Name == name {
			found = &s.registry.Files[index]
			break
		}
	}
	if found == nil {
		return nil, ErrNotFound
	}
	file, stat, err := s.registeredFile(*found, unix.O_RDONLY)
	if err != nil || !found.Closed && stat.Size != s.activeSize {
		if file != nil {
			file.Close()
		}
		return nil, s.degradeLocked()
	}
	snapshot := &Snapshot{Snapshot: pinnedfs.NewSnapshot(file, ctx, name, stat.Size, time.Unix(int64(stat.Mtim.Sec), int64(stat.Mtim.Nsec)).UTC(), ErrUnavailable, ErrInvalid, ErrUnavailable, false, s.markDegraded)}
	snapshot.Release = func(err error) {
		s.mu.Lock()
		// Publish a close failure before retiring the reader so Store.Close
		// cannot miss both the reader and its failure.
		if err != nil {
			s.degraded = true
		}
		delete(s.readers, snapshot)
		s.mu.Unlock()
	}
	s.readers[snapshot] = struct{}{}
	snapshot.Arm(ctx)
	return snapshot, nil
}

// Close stops admission and readers, waits for every accepted write and the
// writer itself, and then releases snapshots and the process lock. It is safe
// to call repeatedly or concurrently.
func (s *Store) Close() error {
	s.stopWriter()
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		if done != nil {
			<-done
		}
		s.mu.Lock()
		err := s.closeErr
		s.mu.Unlock()
		return err
	}
	s.closed = true
	s.closeDone = make(chan struct{})
	var closeErr error
	if s.degraded {
		closeErr = ErrUnavailable
	} else if err := s.finishActiveLocked(); err != nil {
		s.degraded = true
		closeErr = ErrUnavailable
	}
	readers := make([]*Snapshot, 0, len(s.readers))
	for reader := range s.readers {
		readers = append(readers, reader)
	}
	s.mu.Unlock()
	for _, reader := range readers {
		if err := reader.Close(); err != nil {
			closeErr = ErrUnavailable
		}
	}
	s.mu.Lock()
	// Keep the process lock until every pinned reader has released its inode.
	if err := s.closeDescriptors(); err != nil {
		s.degraded = true
		closeErr = ErrUnavailable
	}
	// A read failure may have waited for the store mutex while finalizing the
	// active file. Reader joins above include publication of those failures.
	if s.degraded {
		closeErr = ErrUnavailable
	}
	s.closeErr = closeErr
	close(s.closeDone)
	s.mu.Unlock()
	return closeErr
}

func (s *Store) closeDescriptors() error {
	var err error
	if s.active != nil {
		if closeErr := s.active.Close(); closeErr != nil {
			err = ErrUnavailable
		}
		s.active = nil
	}
	if s.lock != nil {
		if closeErr := s.lock.Close(); closeErr != nil {
			err = ErrUnavailable
		}
		s.lock = nil
	}
	if s.directory != nil {
		if closeErr := s.directory.Close(); closeErr != nil {
			err = ErrUnavailable
		}
		s.directory = nil
	}
	return err
}
