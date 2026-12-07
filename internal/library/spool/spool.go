package spool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// IdentityReader returns an exportable directory generation identity from an
// open directory descriptor, or (_, false, nil) when unsupported by the filesystem.
type IdentityReader func(*os.File) (Identity, bool, error)

// Options configures a single disk-backed scan reconciliation spool pass.
// Directory is an independently owned writable location outside media roots.
// Each pass uses one private child and at most MaxDirectories regular files.
// Production supplies Parent after validating placement against every media
// and work root. Parent is borrowed only while an independent clone is made;
// creation, reads, and cleanup then remain relative to that retained anchor.
type Options struct {
	Directory          string
	Parent             *os.Root
	MaxDirectories     int
	MaxEntries         int
	MaxBytes           int64
	MaxRoots           int
	MaxFallbackHandles int
	BeforeCreate       func(string) error
	// Created runs after the child is held and identified, before any records
	// exist. The owner can persist a generation witness for restart cleanup.
	Created           func(string, os.FileInfo) error
	OnCleanup         func(Cleanup)
	DirectoryIdentity IdentityReader
}

// Stats reports point-in-time resource charges and cleanup state for a spool.
type Stats struct {
	Roots              int
	Directories        int
	Entries            int
	Bytes              int64
	FallbackHandles    int
	FallbackHandlePeak int
	// Conservatively charge registrations, including aliases of a kernel watch.
	ChangeWatches   int
	ChangeWatchPeak int
	CleanupFinished bool
	CleanupErr      error
}

// Cleanup is the terminal cleanup receipt for a spool pass. Failed cleanup
// retains its path and charges so the owner can report and reclaim the remainder.
type Cleanup struct {
	Path  string
	Bytes int64
	Files int
	Err   error
}

// RootAnchor identifies a retained media root anchor and its initial FileInfo.
type RootAnchor struct {
	Anchor *os.Root
	Info   os.FileInfo
}

// RootLookup resolves a root ID to its retained RootAnchor.
type RootLookup func(rootID string) (RootAnchor, bool)

type directoryObservation struct {
	rootID   string
	relative string
	version  Version
}

// Spool owns one private on-disk directory record pass, its change tracker,
// fallback handles, and terminal cleanup receipt.
type Spool struct {
	ctx             context.Context
	options         Options
	parent          *os.Root
	owned           *os.Root
	info            os.FileInfo
	name            string
	path            string
	created         bool
	bytes           int64
	directories     int
	entries         int
	fallbacks       []*os.Root
	changes         ChangeTracker
	pending         *directoryObservation
	mu              sync.Mutex
	closed          bool
	done            chan struct{}
	cleanup         Cleanup
	cleanupFinished bool
	stats           Stats
}

// New validates options and initializes a private on-disk spool directory.
// When options themselves are invalid, it returns (nil, err). When creation
// fails after allocating the spool, cleanup runs immediately (with receipt
// recorded) and both the closed *Spool and the construction error are returned.
func New(ctx context.Context, options Options) (*Spool, error) {
	if ctx == nil || options.Directory == "" && options.Parent == nil {
		return nil, ErrUnavailable
	}
	if options.MaxDirectories == 0 {
		options.MaxDirectories = 131072
	}
	if options.MaxEntries == 0 {
		options.MaxEntries = 1048576
	}
	if options.MaxBytes == 0 {
		options.MaxBytes = 1 << 30
	}
	if options.MaxRoots == 0 {
		options.MaxRoots = MaxRoots
	}
	if options.MaxFallbackHandles == 0 {
		options.MaxFallbackHandles = 4096
	}
	if options.DirectoryIdentity == nil {
		options.DirectoryIdentity = DirectoryIdentity
	}
	if options.MaxDirectories < 1 || options.MaxDirectories > 131072 || options.MaxEntries < 1 ||
		options.MaxBytes < MaxHeader || options.MaxRoots < 1 || options.MaxRoots > MaxRoots ||
		options.MaxFallbackHandles < 1 || options.MaxFallbackHandles > 4096 {
		return nil, ErrBudget
	}
	s := &Spool{ctx: ctx, options: options, done: make(chan struct{})}
	if err := s.init(); err != nil {
		_ = s.Close(nil)
		return s, err
	}
	return s, nil
}

func (s *Spool) init() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	var err error
	s.changes, err = NewChangeTracker(s.options.MaxDirectories + s.options.MaxRoots)
	if err != nil {
		return err
	}
	var parent *os.Root
	if s.options.Parent != nil {
		before, statErr := s.options.Parent.Stat(".")
		if statErr != nil {
			return statErr
		}
		parent, err = s.options.Parent.OpenRoot(".")
		if err == nil {
			var after os.FileInfo
			after, err = parent.Stat(".")
			if err == nil && !os.SameFile(before, after) {
				err = ErrUnavailable
			}
		}
	} else {
		var parentPath string
		parentPath, err = filepath.Abs(s.options.Directory)
		if err == nil {
			parent, err = os.OpenRoot(parentPath)
		}
	}
	s.parent = parent
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	s.name = "scan-evidence-" + hex.EncodeToString(nonce[:])
	s.path = filepath.Join(parent.Name(), s.name)
	if s.options.BeforeCreate != nil {
		if err := s.options.BeforeCreate(s.name); err != nil {
			return err
		}
	}
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if err = parent.Mkdir(s.name, 0o700); err != nil {
		return err
	}
	s.created = true
	s.info, err = parent.Lstat(s.name)
	if err == nil {
		s.owned, err = parent.OpenRoot(s.name)
	}
	if err == nil {
		var opened os.FileInfo
		opened, err = s.owned.Stat(".")
		if err == nil && !os.SameFile(s.info, opened) {
			err = ErrUnavailable
		}
	}
	if err != nil {
		return err
	}
	if s.options.Created != nil {
		if err := s.options.Created(s.name, s.info); err != nil {
			return err
		}
	}
	return s.ctx.Err()
}

// Context returns the spool's pass context.
func (s *Spool) Context() context.Context { return s.ctx }

// Name returns the private child directory name inside the parent anchor.
func (s *Spool) Name() string { return s.name }

// Path returns the full filesystem path of the private spool directory.
func (s *Spool) Path() string { return s.path }

// Done returns a channel closed once terminal cleanup completes.
func (s *Spool) Done() <-chan struct{} { return s.done }

// HasPending reports whether a pre-read directory observation has not yet been recorded.
func (s *Spool) HasPending() bool { return s.pending != nil }

// Fallbacks returns the retained fallback directory roots (primarily for diagnostics/tests).
func (s *Spool) Fallbacks() []*os.Root { return s.fallbacks }

// Changes returns the pass change tracker.
func (s *Spool) Changes() ChangeTracker { return s.changes }

// CleanupStatus reports whether terminal cleanup has completed and returns its receipt.
func (s *Spool) CleanupStatus() (bool, Cleanup) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanupFinished, s.cleanup
}

// Stats returns a snapshot of the spool's current resource statistics.
func (s *Spool) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Close releases all descriptors, removes owned leaf files and the empty child
// directory, records the terminal cleanup receipt, closes Done(), and invokes
// OnCleanup once. Subsequent calls return the recorded cleanup error without
// re-running cleanup.
func (s *Spool) Close(result error) error {
	s.mu.Lock()
	if s.closed {
		err := s.cleanup.Err
		s.mu.Unlock()
		return err
	}
	s.closed = true
	s.mu.Unlock()

	if s.changes != nil {
		result = errors.Join(result, s.changes.Close())
	}
	for _, held := range s.fallbacks {
		result = errors.Join(result, held.Close())
	}
	if s.parent != nil {
		if s.created {
			result = errors.Join(result, s.removeChildDirectory())
		}
		if s.owned != nil {
			result = errors.Join(result, s.owned.Close())
			s.owned = nil
		}
		result = errors.Join(result, s.parent.Close())
		s.parent = nil
	}
	receipt := Cleanup{Path: s.path, Bytes: s.bytes, Files: s.directories, Err: result}
	s.mu.Lock()
	s.cleanup, s.cleanupFinished = receipt, true
	s.stats.CleanupFinished, s.stats.CleanupErr = true, result
	if result == nil {
		s.stats.Roots, s.stats.FallbackHandles = 0, 0
		s.stats.ChangeWatches = 0
		s.stats.Directories, s.stats.Entries, s.stats.Bytes = 0, 0, 0
	}
	close(s.done)
	s.mu.Unlock()
	if s.options.OnCleanup != nil {
		s.options.OnCleanup(receipt)
	}
	return result
}

func (s *Spool) removeChildDirectory() error {
	current, err := s.parent.Lstat(s.name)
	if err != nil {
		return err
	}
	if s.info == nil || !os.SameFile(s.info, current) || !current.IsDir() || current.Mode()&os.ModeSymlink != 0 {
		return errors.New("scan evidence cleanup path changed identity")
	}
	if err := s.removeFiles(); err != nil {
		return err
	}
	// Remove only an empty directory. A replacement after the identity check
	// must never acquire recursive authority.
	current, err = s.parent.Lstat(s.name)
	if err != nil {
		return err
	}
	if !os.SameFile(s.info, current) {
		return ErrUnavailable
	}
	return RemoveDirectory(s.parent, s.name)
}

// removeFiles never descends into a directory found at a record name. The owned
// child can contain only leaf record files, and enumeration has the same finite
// file bound as construction even if its contents have become corrupt.
func (s *Spool) removeFiles() (result error) {
	if s.owned == nil {
		return ErrUnavailable
	}
	directory, err := OpenNoFollowFile(s.owned, ".")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, directory.Close()) }()
	removed := 0
	for {
		files, readErr := directory.ReadDir(ReadBatch)
		for _, file := range files {
			if removed >= s.options.MaxDirectories || file.IsDir() {
				return ErrUnavailable
			}
			if err := RemoveLeaf(s.owned, file.Name()); err != nil {
				return err
			}
			removed++
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			return nil
		}
		if len(files) == 0 {
			return ErrUnavailable
		}
	}
}

// Open opens and validates the spool record file for (rootID, relative).
func (s *Spool) Open(rootID, relative string, flags int) (*DirectoryRecord, error) {
	file, err := OpenSpoolFile(s.owned, FileName(rootID, relative), flags)
	if err != nil {
		return nil, err
	}
	record, err := ReadHeader(file)
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if record.RootID != rootID || record.Relative != relative {
		_ = file.Close()
		return nil, ErrUnavailable
	}
	return record, nil
}

// AttachRoot validates placement against the spool path, clones the borrowed
// root anchor, registers a change watch, and updates spool root statistics.
func (s *Spool) AttachRoot(rootID string, borrowed *os.Root, existingRootCount int) (RootAnchor, error) {
	if err := s.ctx.Err(); err != nil {
		return RootAnchor{}, err
	}
	if len(rootID) > MaxPathBytes || existingRootCount >= s.options.MaxRoots {
		return RootAnchor{}, ErrBudget
	}
	// Resolve symlink spelling before checking placement; all subsequent file
	// access uses the independently retained roots instead of absolute paths.
	mediaAbsolute, err := filepath.Abs(borrowed.Name())
	if err != nil {
		return RootAnchor{}, err
	}
	mediaPath, err := filepath.EvalSymlinks(mediaAbsolute)
	spoolPath, spoolErr := filepath.EvalSymlinks(s.path)
	if err != nil || spoolErr != nil || PathsOverlap(mediaPath, spoolPath) {
		return RootAnchor{}, fmt.Errorf("%w: scan evidence spool overlaps a media root or has unavailable placement", ErrUnavailable)
	}
	before, err := borrowed.Stat(".")
	if err != nil || !ValidDirectoryInfo(before) {
		return RootAnchor{}, fmt.Errorf("%w: root information is unavailable", ErrUnavailable)
	}
	anchor, err := borrowed.OpenRoot(".")
	if err != nil {
		return RootAnchor{}, err
	}
	after, err := anchor.Stat(".")
	if err != nil || !SameInfo(before, after) {
		_ = anchor.Close()
		return RootAnchor{}, fmt.Errorf("%w: root changed while being retained", ErrUnavailable)
	}
	if err := s.watchDirectory(anchor, before); err != nil {
		_ = anchor.Close()
		return RootAnchor{}, err
	}
	s.mu.Lock()
	s.stats.Roots++
	s.stats.ChangeWatches++
	s.stats.ChangeWatchPeak = s.stats.ChangeWatches
	s.mu.Unlock()
	return RootAnchor{Anchor: anchor, Info: before}, nil
}

func (s *Spool) watchDirectory(held *os.Root, expected os.FileInfo) error {
	directory, err := OpenNoFollowFile(held, ".")
	if err != nil {
		return err
	}
	defer directory.Close()
	before, err := directory.Stat()
	if err != nil || !SameInfo(expected, before) {
		return ErrUnavailable
	}
	if err := s.changes.Watch(directory); err != nil {
		return err
	}
	after, err := directory.Stat()
	if err != nil || !SameInfo(before, after) {
		return ErrUnavailable
	}
	return s.changes.Check()
}

// BeginDirectoryObservation records a pre-ReadDir change-tracking boundary for
// one directory. At most one pending observation may be active at a time.
func (s *Spool) BeginDirectoryObservation(ctx context.Context, rootID, relative string, directory *os.File, before os.FileInfo, rootExists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	relative, valid := ValidRelativePath(relative, true)
	version, versionValid := VersionFromInfo(before)
	if !valid || !versionValid || !version.IsDirectory() || !rootExists || directory == nil || s.pending != nil {
		return fmt.Errorf("%w: directory observation did not start at a fresh pre-read boundary", ErrUnavailable)
	}
	observed, err := directory.Stat()
	if err != nil || !version.Matches(observed) {
		return fmt.Errorf("%w: directory changed before change tracking", ErrUnavailable)
	}
	if err := s.changes.Watch(directory); err != nil {
		return err
	}
	s.mu.Lock()
	s.stats.ChangeWatches++
	s.stats.ChangeWatchPeak = s.stats.ChangeWatches
	s.mu.Unlock()
	after, err := directory.Stat()
	if err != nil || !version.Matches(after) {
		return fmt.Errorf("%w: directory changed while registering change tracking", ErrUnavailable)
	}
	if err := s.changes.Check(); err != nil {
		return err
	}
	s.pending = &directoryObservation{rootID: rootID, relative: relative, version: version}
	return nil
}

// RecordDirectory writes one sorted, checksummed directory record file to disk
// and verifies it against the live directory. It returns charged=true once
// ownership and directory quota have been charged to the spool.
func (s *Spool) RecordDirectory(ctx context.Context, rootID, relative string, before os.FileInfo, raw []os.DirEntry, roots RootLookup) (charged bool, result error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	relative, valid := ValidRelativePath(relative, true)
	root, rootFound := roots(rootID)
	version, versionValid := VersionFromInfo(before)
	if !valid || !rootFound || !versionValid || !version.IsDirectory() {
		return false, fmt.Errorf("%w: directory observation is invalid", ErrUnavailable)
	}
	if s.pending == nil || s.pending.rootID != rootID || s.pending.relative != relative || s.pending.version != version {
		return false, fmt.Errorf("%w: raw directory membership has no matching pre-read observation", ErrUnavailable)
	}
	s.pending = nil
	rootVersion, _ := VersionFromInfo(root.Info)
	record := &DirectoryRecord{
		RootID:   rootID,
		Relative: relative,
		Root:     rootVersion,
		Version:  version,
		Count:    len(raw),
		Ordinal:  s.directories + 1,
	}
	headerSize := HeaderSize(len(rootID), len(relative))
	charge := int64(4+headerSize) + int64(len(raw))*EntrySize
	if len(raw) > MaxDirectoryEntries || s.directories >= s.options.MaxDirectories ||
		len(raw) > s.options.MaxEntries-s.entries || charge > s.options.MaxBytes-s.bytes {
		return false, ErrBudget
	}
	ordered, err := sortAndValidateRawEntries(raw)
	if err != nil {
		return false, err
	}
	held, err := s.OpenDirectory(ctx, rootID, relative, false, roots)
	if err != nil {
		return false, err
	}
	defer held.Close()
	observed, err := held.Stat(".")
	if err != nil || !version.Matches(observed) {
		return false, fmt.Errorf("%w: walked directory changed before membership capture", ErrUnavailable)
	}
	record.Identity, err = s.captureIdentity(record, held)
	if err != nil {
		return false, err
	}
	file, err := OpenSpoolFile(s.owned, FileName(rootID, relative), os.O_CREATE|os.O_EXCL|os.O_RDWR)
	if err != nil {
		return false, err
	}
	defer func() {
		if err := file.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}()
	record.File, record.Offset = file, int64(4+headerSize)
	// Charge ownership immediately: a short write still owns this file and all
	// of its reserved space until cleanup reports the actual disposition.
	s.bytes += charge
	s.directories++
	s.entries += len(raw)
	s.mu.Lock()
	s.stats.Bytes, s.stats.Directories, s.stats.Entries = s.bytes, s.directories, s.entries
	s.mu.Unlock()
	charged = true
	if err := WriteHeader(record); err != nil {
		return charged, err
	}
	entryWriter := EntryBatchWriter{Writer: file, Offset: record.Offset}
	for _, entry := range ordered {
		if err := ctx.Err(); err != nil {
			return charged, err
		}
		info, err := held.Lstat(entry.Name())
		entryVersion, entryValid := VersionFromInfo(info)
		if err != nil || !entryValid || entryVersion.Mode.Type() != entry.Type().Type() {
			return charged, fmt.Errorf("%w: directory entry changed during membership capture", ErrUnavailable)
		}
		data := EncodeEntry(Entry{Name: entry.Name(), Mode: entry.Type().Type(), Version: entryVersion})
		if err := entryWriter.Write(data); err != nil {
			return charged, err
		}
	}
	if err := ctx.Err(); err != nil {
		return charged, err
	}
	if err := entryWriter.Flush(); err != nil {
		return charged, err
	}
	if err := s.VerifyDirectory(ctx, record, held, roots); err != nil {
		return charged, err
	}
	return charged, nil
}

func sortAndValidateRawEntries(raw []os.DirEntry) ([]os.DirEntry, error) {
	for _, entry := range raw {
		if entry == nil || !ValidRawName(entry.Name()) {
			return nil, fmt.Errorf("%w: directory membership contains an invalid raw name", ErrUnavailable)
		}
	}
	ordered := append([]os.DirEntry(nil), raw...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name() < ordered[j].Name() })
	for index := 1; index < len(ordered); index++ {
		if ordered[index-1].Name() == ordered[index].Name() {
			return nil, fmt.Errorf("%w: directory membership contains a duplicate raw name", ErrUnavailable)
		}
	}
	return ordered, nil
}

// CompleteDirectory re-verifies a recorded directory and marks its header complete.
func (s *Spool) CompleteDirectory(ctx context.Context, rootID, relative string, roots RootLookup) (newlyCompleted bool, result error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	relative, valid := ValidRelativePath(relative, true)
	if _, ok := roots(rootID); !valid || !ok {
		return false, fmt.Errorf("%w: completed directory was not observed", ErrUnavailable)
	}
	record, err := s.Open(rootID, relative, os.O_RDWR)
	if err != nil {
		return false, err
	}
	defer func() {
		if err := record.File.Close(); err != nil {
			result = errors.Join(result, err)
		}
	}()
	if err := s.VerifyDirectory(ctx, record, nil, roots); err != nil {
		return false, err
	}
	if !record.Complete {
		record.Complete = true
		if err := WriteHeader(record); err != nil {
			return false, err
		}
		newlyCompleted = true
	}
	return newlyCompleted, nil
}

// OpenDirectory traverses from the retained registered root to relative,
// checking each hop against both immutable parent membership and recorded
// directory version. Only current and next handles are open at once.
func (s *Spool) OpenDirectory(ctx context.Context, rootID, relative string, requireFinal bool, roots RootLookup) (_ *os.Root, resultErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.changes.Check(); err != nil {
		return nil, err
	}
	root, ok := roots(rootID)
	if !ok {
		return nil, ErrUnavailable
	}
	current, err := root.Anchor.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			_ = current.Close()
		}
	}()
	info, err := current.Stat(".")
	if err != nil || !SameInfo(root.Info, info) {
		return nil, ErrUnavailable
	}
	parent, remaining := ".", relative
	if relative == "." {
		remaining = ""
	}
	for remaining != "" {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		component, rest, _ := strings.Cut(remaining, "/")
		record, err := s.Open(rootID, parent, os.O_RDONLY)
		if err != nil {
			return nil, err
		}
		previous, _, exists, lookupErr := record.Lookup(component)
		_ = record.File.Close()
		parentBefore, parentErr := current.Stat(".")
		if lookupErr != nil || !exists || !previous.Version.IsDirectory() || parentErr != nil ||
			!record.Root.Matches(root.Info) || !record.Version.Matches(info) || !record.Version.Matches(parentBefore) {
			return nil, ErrUnavailable
		}
		if err := s.checkIdentity(record, current); err != nil {
			return nil, err
		}
		before, err := current.Lstat(component)
		if err != nil || !previous.Version.Matches(before) {
			return nil, ErrUnavailable
		}
		next, err := current.OpenRoot(component)
		if err != nil {
			return nil, err
		}
		nextInfo, nextErr := next.Stat(".")
		namedAfter, namedErr := current.Lstat(component)
		parentAfter, parentErr := current.Stat(".")
		if nextErr != nil || namedErr != nil || parentErr != nil ||
			!previous.Version.Matches(nextInfo) || !previous.Version.Matches(namedAfter) || !record.Version.Matches(parentAfter) {
			_ = next.Close()
			return nil, ErrUnavailable
		}
		_ = current.Close()
		current, info = next, nextInfo
		parent = relative[:len(relative)-len(rest)]
		if rest != "" {
			parent = parent[:len(parent)-1]
		}
		remaining = rest
	}
	record, err := s.Open(rootID, relative, os.O_RDONLY)
	if err == nil {
		_ = record.File.Close()
		if !record.Root.Matches(root.Info) || !record.Version.Matches(info) {
			return nil, ErrUnavailable
		}
		if err := s.checkIdentity(record, current); err != nil {
			return nil, err
		}
	} else if requireFinal || !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := s.changes.Check(); err != nil {
		return nil, err
	}
	return current, nil
}

// VerifyDirectory validates record against its live directory, performing both
// a forward ReadDir enumeration check and a fresh uncached record sweep.
func (s *Spool) VerifyDirectory(ctx context.Context, record *DirectoryRecord, held *os.Root, roots RootLookup) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root, ok := roots(record.RootID)
	if !ok || !record.Root.Matches(root.Info) {
		return ErrUnavailable
	}
	if held == nil {
		var err error
		held, err = s.OpenDirectory(ctx, record.RootID, record.Relative, true, roots)
		if err != nil {
			return err
		}
		defer held.Close()
	}
	if err := s.checkIdentity(record, held); err != nil {
		return err
	}
	directory, err := OpenNoFollowFile(held, ".")
	if err != nil {
		return err
	}
	defer directory.Close()
	before, err := directory.Stat()
	if err != nil || !record.Version.Matches(before) {
		return ErrUnavailable
	}
	count, err := verifyDirectoryEnumeration(ctx, record, held, directory)
	if err != nil {
		return err
	}
	if err := verifyDirectoryEntriesFresh(ctx, record, held); err != nil {
		return err
	}
	after, err := directory.Stat()
	heldAfter, heldErr := held.Stat(".")
	if count != record.Count || err != nil || heldErr != nil || !record.Version.Matches(after) || !record.Version.Matches(heldAfter) {
		return ErrUnavailable
	}
	named, err := s.OpenDirectory(ctx, record.RootID, record.Relative, true, roots)
	if err != nil {
		return err
	}
	_ = named.Close()
	return ctx.Err()
}

func verifyDirectoryEnumeration(ctx context.Context, record *DirectoryRecord, held *os.Root, directory *os.File) (int, error) {
	// One bit per bounded directory member detects duplicate enumeration without
	// mutating immutable records or retaining a second whole-pass name map.
	seen := make([]byte, (record.Count+7)/8)
	// Cache only this enumeration's record reads. The final member pass retains
	// an uncached descriptor read for every record before checking its source.
	var reader *EntryBlockReader
	if EntryCacheEligible(record.Count) {
		reader = &EntryBlockReader{Source: record.File, Offset: record.Offset, Count: record.Count}
	}
	count := 0
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		entries, readErr := directory.ReadDir(min(ReadBatch, record.Count-count+1))
		for _, entry := range entries {
			var previous Entry
			var index int
			var exists bool
			var err error
			if reader == nil {
				previous, index, exists, err = record.Lookup(entry.Name())
			} else {
				previous, index, exists, err = Lookup(entry.Name(), record.Count, reader.Entry)
			}
			if err != nil || !exists || seen[index/8]&(1<<uint(index%8)) != 0 || entry.Type().Type() != previous.Mode {
				return 0, ErrUnavailable
			}
			info, err := held.Lstat(entry.Name())
			if err != nil || !previous.Version.Matches(info) {
				return 0, ErrUnavailable
			}
			seen[index/8] |= 1 << uint(index%8)
			count++
		}
		if readErr != nil {
			if readErr != io.EOF {
				return 0, readErr
			}
			break
		}
		if len(entries) == 0 {
			return 0, ErrUnavailable
		}
	}
	return count, nil
}

func verifyDirectoryEntriesFresh(ctx context.Context, record *DirectoryRecord, held *os.Root) error {
	last := ""
	for index := 0; index < record.Count; index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		previous, err := record.Entry(index)
		if err != nil || index > 0 && previous.Name <= last {
			return ErrUnavailable
		}
		last = previous.Name
		info, err := held.Lstat(previous.Name)
		if err != nil || !previous.Version.Matches(info) {
			return ErrUnavailable
		}
	}
	return nil
}

// Revalidate verifies every spooled directory record in the owned spool
// directory, checking completeness, ordinal uniqueness, exact accounting, and
// clean change history. If runPhase is non-nil, each directory verification is
// executed inside runPhase(ctx, rootID, fn).
func (s *Spool) Revalidate(ctx context.Context, roots RootLookup, runPhase func(context.Context, string, func(context.Context) error) error) error {
	directory, err := OpenNoFollowFile(s.owned, ".")
	if err != nil {
		return err
	}
	defer directory.Close()
	count, entries, bytes := 0, 0, int64(0)
	seen := make([]byte, (s.directories+7)/8)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		files, readErr := directory.ReadDir(ReadBatch)
		for _, file := range files {
			if !file.Type().IsRegular() || len(file.Name()) != 68 {
				return fmt.Errorf("%w: scan spool contains an unexpected file", ErrUnavailable)
			}
			record, err := s.revalidateFile(ctx, file.Name(), seen, roots, runPhase)
			if err != nil {
				return err
			}
			count++
			entries += record.Count
			bytes += record.Offset + int64(record.Count)*EntrySize
			if count > s.directories || entries > s.entries || bytes > s.bytes {
				return fmt.Errorf("%w: scan spool exceeds its recorded ownership", ErrUnavailable)
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return readErr
			}
			break
		}
		if len(files) == 0 {
			return fmt.Errorf("%w: scan spool enumeration made no progress", ErrUnavailable)
		}
	}
	if count != s.directories || entries != s.entries || bytes != s.bytes {
		return fmt.Errorf("%w: scan spool membership is incomplete", ErrUnavailable)
	}
	return s.changes.Check()
}

func (s *Spool) revalidateFile(ctx context.Context, name string, seen []byte, roots RootLookup, runPhase func(context.Context, string, func(context.Context) error) error) (*DirectoryRecord, error) {
	recordFile, err := OpenSpoolFile(s.owned, name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer recordFile.Close()
	record, err := ReadHeader(recordFile)
	if err != nil {
		return nil, err
	}
	if !record.Complete || FileName(record.RootID, record.Relative) != name {
		return nil, ErrUnavailable
	}
	ordinal := record.Ordinal - 1
	if ordinal < 0 || ordinal >= s.directories || seen[ordinal/8]&(1<<uint(ordinal%8)) != 0 {
		return nil, ErrUnavailable
	}
	seen[ordinal/8] |= 1 << uint(ordinal%8)
	verify := func(work context.Context) error {
		return s.VerifyDirectory(work, record, nil, roots)
	}
	if runPhase != nil {
		err = runPhase(ctx, record.RootID, verify)
	} else {
		err = verify(ctx)
	}
	if err != nil {
		return nil, err
	}
	return record, nil
}

// PathAbsent checks whether relative is proven absent beneath rootID using the
// spooled directory records and fresh named-chain validation.
func (s *Spool) PathAbsent(ctx context.Context, rootID, relative string, roots RootLookup) (bool, error) {
	relative, valid := ValidRelativePath(relative, false)
	if _, ok := roots(rootID); !valid || !ok {
		return false, fmt.Errorf("%w: absence candidate is not a physical root-relative path", ErrUnavailable)
	}
	parent, remaining := ".", relative
	for remaining != "" {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		component, rest, _ := strings.Cut(remaining, "/")
		record, err := s.Open(rootID, parent, os.O_RDONLY)
		if err != nil {
			return false, err
		}
		previous, _, exists, lookupErr := record.Lookup(component)
		_ = record.File.Close()
		if lookupErr != nil || !record.Complete {
			return false, fmt.Errorf("%w: absence parent was not completely observed", ErrUnavailable)
		}
		held, err := s.OpenDirectory(ctx, rootID, parent, true, roots)
		if err != nil {
			return false, err
		}
		before, beforeErr := held.Stat(".")
		entry, entryErr := held.Lstat(component)
		after, afterErr := held.Stat(".")
		// Keep the candidate's actual parent open through the second named-chain
		// validation, instead of observing an unrelated cached descriptor.
		named, namedErr := s.OpenDirectory(ctx, rootID, parent, true, roots)
		if named != nil {
			_ = named.Close()
		}
		_ = held.Close()
		if beforeErr != nil || afterErr != nil || namedErr != nil || !record.Version.Matches(before) || !record.Version.Matches(after) {
			return false, fmt.Errorf("%w: absence parent changed during lookup", ErrUnavailable)
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := s.changes.Check(); err != nil {
			return false, err
		}
		if !exists {
			if errors.Is(entryErr, os.ErrNotExist) {
				return true, nil
			}
			return false, fmt.Errorf("%w: unlisted component does not have fresh absence evidence", ErrUnavailable)
		}
		if entryErr != nil || !previous.Version.Matches(entry) {
			return false, fmt.Errorf("%w: previously listed component changed or disappeared", ErrUnavailable)
		}
		if rest == "" {
			return false, nil
		}
		if !previous.Version.IsDirectory() {
			return false, fmt.Errorf("%w: absence path contains a symlink or non-directory", ErrUnavailable)
		}
		parent = relative[:len(relative)-len(rest)-1]
		remaining = rest
	}
	return false, fmt.Errorf("%w: absence candidate has no component", ErrUnavailable)
}

func (s *Spool) captureIdentity(record *DirectoryRecord, held *os.Root) (Identity, error) {
	if record.Relative == "." {
		return Identity{Kind: 3}, nil
	}
	file, err := OpenNoFollowFile(held, ".")
	if err != nil {
		return Identity{}, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !record.Version.Matches(before) {
		return Identity{}, ErrUnavailable
	}
	identity, supported, err := s.options.DirectoryIdentity(file)
	if err != nil {
		return Identity{}, err
	}
	after, err := file.Stat()
	if err != nil || !record.Version.Matches(after) {
		return Identity{}, ErrUnavailable
	}
	if supported {
		if identity.Kind != 1 || identity.MountID <= 0 || identity.HandleType <= 0 || len(identity.Bytes) == 0 || len(identity.Bytes) > 128 {
			return Identity{}, ErrUnavailable
		}
		return identity, nil
	}
	if len(s.fallbacks) >= s.options.MaxFallbackHandles {
		return Identity{}, ErrBudget
	}
	retained, err := held.OpenRoot(".")
	if err != nil {
		return Identity{}, err
	}
	info, err := retained.Stat(".")
	if err != nil || !record.Version.Matches(info) {
		_ = retained.Close()
		return Identity{}, ErrUnavailable
	}
	s.fallbacks = append(s.fallbacks, retained)
	s.mu.Lock()
	s.stats.FallbackHandles = len(s.fallbacks)
	s.stats.FallbackHandlePeak = len(s.fallbacks)
	s.mu.Unlock()
	return Identity{Kind: 2, Fallback: uint32(len(s.fallbacks))}, nil
}

func (s *Spool) checkIdentity(record *DirectoryRecord, held *os.Root) error {
	if err := s.changes.Check(); err != nil {
		return err
	}
	switch record.Identity.Kind {
	case 3:
		if record.Relative != "." {
			return ErrUnavailable
		}
		return nil
	case 2:
		slot := int(record.Identity.Fallback) - 1
		if slot < 0 || slot >= len(s.fallbacks) {
			return ErrUnavailable
		}
		original, err := s.fallbacks[slot].Stat(".")
		current, currentErr := held.Stat(".")
		if err != nil || currentErr != nil || !record.Version.Matches(original) || !record.Version.Matches(current) || !os.SameFile(original, current) {
			return ErrUnavailable
		}
		return nil
	case 1:
		file, err := OpenNoFollowFile(held, ".")
		if err != nil {
			return err
		}
		defer file.Close()
		before, err := file.Stat()
		if err != nil || !record.Version.Matches(before) {
			return ErrUnavailable
		}
		current, supported, err := s.options.DirectoryIdentity(file)
		after, afterErr := file.Stat()
		if err != nil || !supported || current != record.Identity || afterErr != nil || !record.Version.Matches(after) {
			return ErrUnavailable
		}
		return nil
	default:
		return ErrUnavailable
	}
}
