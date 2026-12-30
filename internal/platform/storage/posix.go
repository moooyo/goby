package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var (
	_ Backend              = (*POSIXBackend)(nil)
	_ StreamWalker         = (*POSIXBackend)(nil)
	_ FilteredStreamWalker = (*POSIXBackend)(nil)
	_ DirStreamWalker      = (*POSIXBackend)(nil)
	_ DirReader            = (*POSIXBackend)(nil)
	_ SeekableOpener       = (*POSIXBackend)(nil)

	posixRootOpens atomic.Int64
)

const (
	defaultWalkWorkers  = 8
	defaultWalkPrefetch = 16
	defaultPOSIXIdleTTL = 60 * time.Second
)

var errWalkPageFull = errors.New("storage: walk page full")

// POSIXRootOpens returns the cumulative number of lazy os.OpenRoot transitions
// across all POSIXBackend instances in the process.
func POSIXRootOpens() int64 {
	return posixRootOpens.Load()
}

type rootHandle struct {
	root         *os.Root
	resolved     string
	refs         atomic.Int64 // >= 1 while installed in b.cur (1 = backend owner ref + active callers); 0 = retired & closed
	timerArmed   atomic.Bool
	lastUsedNano atomic.Int64
}

// POSIXBackend implements Backend over a local directory tree confined by
// Go's stdlib os.Root so symbolic links can never escape the media root.
// All operations are strictly read-only.
//
// The underlying os.Root directory descriptor is opened lazily on the first
// physical I/O operation and automatically closed after idleTTL of inactivity
// once all in-flight operations finish, allowing mounted NAS / autofs volumes
// to spin down or unmount cleanly and self-healing across stale mounts.
// Warm-path acquireRoot/releaseRoot use atomic reference counting without
// acquiring mu.
type POSIXBackend struct {
	rootDir     string
	mediaRoot   string
	rawURI      string
	walkWorkers atomic.Int32
	onWalkStat  func(relPath string) // optional unit-test hook invoked before walk root.Stat calls
	rootOpens   atomic.Int64

	cur    atomic.Pointer[rootHandle]
	closed atomic.Bool

	mu        sync.Mutex
	idleTTL   time.Duration
	idleTimer *time.Timer
}

// NewPOSIXBackend constructs a lazy, strictly read-only, symlink-confined
// POSIXBackend for rootDir without issuing any filesystem syscalls until the
// first I/O call.
func NewPOSIXBackend(rootDir string) (*POSIXBackend, error) {
	cleaned := strings.TrimSpace(rootDir)
	if cleaned == "" {
		return nil, fmt.Errorf("%w: empty root directory", ErrInvalidPath)
	}
	return &POSIXBackend{
		rootDir: filepath.Clean(cleaned),
		idleTTL: defaultPOSIXIdleTTL,
	}, nil
}

// NewConfinedPOSIXBackend constructs a lazy POSIXBackend whose directory is
// lexically validated against mediaRoot immediately (zero syscalls) and
// physically symlink-verified via ResolveStorageDir every time os.OpenRoot is
// lazily acquired.
func NewConfinedPOSIXBackend(mediaRoot, storageURI string) (*POSIXBackend, error) {
	dir, err := validateLocalStorageDir(mediaRoot, storageURI)
	if err != nil {
		return nil, err
	}
	return &POSIXBackend{
		rootDir:   dir,
		mediaRoot: strings.TrimSpace(mediaRoot),
		rawURI:    strings.TrimSpace(storageURI),
		idleTTL:   defaultPOSIXIdleTTL,
	}, nil
}

// SetIdleTTL overrides the inactivity duration after which the underlying
// os.Root descriptor is automatically closed. Passing <= 0 restores the
// default (60s).
func (b *POSIXBackend) SetIdleTTL(d time.Duration) {
	if b == nil {
		return
	}
	if d <= 0 {
		d = defaultPOSIXIdleTTL
	}
	b.mu.Lock()
	b.idleTTL = d
	b.stopIdleTimerLocked()
	if h := b.cur.Load(); h != nil && !b.closed.Load() {
		h.lastUsedNano.Store(time.Now().UnixNano())
		h.timerArmed.Store(false)
		if h.refs.Load() == 1 {
			b.scheduleIdleCloseLocked(h)
		}
	}
	b.mu.Unlock()
}

// IsRootOpen reports whether this backend currently holds an open os.Root
// directory descriptor.
func (b *POSIXBackend) IsRootOpen() bool {
	if b == nil {
		return false
	}
	return b.cur.Load() != nil
}

// RootOpenCount returns how many times this backend lazily opened os.Root.
func (b *POSIXBackend) RootOpenCount() int64 {
	if b == nil {
		return 0
	}
	return b.rootOpens.Load()
}

func (b *POSIXBackend) acquireRoot() (*rootHandle, error) {
	if b.closed.Load() {
		return nil, fs.ErrClosed
	}
	// Lock-free warm path: CAS-increment refs while the handle is still active (> 0).
	if h := b.cur.Load(); h != nil {
		for {
			r := h.refs.Load()
			if r <= 0 {
				break
			}
			if h.refs.CompareAndSwap(r, r+1) {
				return h, nil
			}
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if b.closed.Load() {
		return nil, fs.ErrClosed
	}
	if h := b.cur.Load(); h != nil {
		for {
			r := h.refs.Load()
			if r <= 0 {
				break
			}
			if h.refs.CompareAndSwap(r, r+1) {
				return h, nil
			}
		}
	}

	openDir := b.rootDir
	if b.mediaRoot != "" {
		resolved, err := ResolveStorageDir(b.mediaRoot, b.rawURI)
		if err != nil {
			return nil, err
		}
		openDir = resolved
	}
	root, err := os.OpenRoot(openDir)
	if err != nil {
		return nil, mapPOSIXError(err)
	}

	resolvedDir := openDir
	if abs, absErr := filepath.Abs(openDir); absErr == nil {
		if realDir, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
			resolvedDir = realDir
		} else {
			resolvedDir = abs
		}
	}

	h := &rootHandle{
		root:     root,
		resolved: resolvedDir,
	}
	h.refs.Store(2) // 1 owner ref in b.cur + 1 caller ref
	h.lastUsedNano.Store(time.Now().UnixNano())
	b.cur.Store(h)
	b.rootOpens.Add(1)
	posixRootOpens.Add(1)
	slog.Debug("storage: lazily opened posix media root", "dir", openDir)
	return h, nil
}

func (b *POSIXBackend) releaseRoot(h *rootHandle, ioErr error) {
	if h == nil {
		return
	}
	stale := isStaleMountError(ioErr)
	if stale {
		var closeOwner *os.Root
		b.mu.Lock()
		if b.cur.Load() == h {
			b.cur.Store(nil)
			b.stopIdleTimerLocked()
			if h.refs.Add(-1) == 0 {
				closeOwner = h.root
			}
		}
		b.mu.Unlock()
		if closeOwner != nil {
			_ = closeOwner.Close()
		}
	}

	r := h.refs.Add(-1)
	if r == 0 {
		_ = h.root.Close()
		return
	}
	if r > 1 || stale {
		return
	}
	// r == 1: caller was the last active reader and the handle is still owned by b.cur.
	h.lastUsedNano.Store(time.Now().UnixNano())
	if h.timerArmed.Load() {
		return
	}
	b.mu.Lock()
	if b.cur.Load() == h && !b.closed.Load() && b.idleTimer == nil {
		b.scheduleIdleCloseLocked(h)
	}
	b.mu.Unlock()
}

func (b *POSIXBackend) stopIdleTimerLocked() {
	if b.idleTimer != nil {
		b.idleTimer.Stop()
		b.idleTimer = nil
	}
}

// Move the atomic lastUsedNano timestamp, not the timer, on the hot open/close
// path. When the timer fires, it checks both active refs and the latest
// lastUsedNano before atomically retiring the idle os.Root handle.
func (b *POSIXBackend) scheduleIdleCloseLocked(h *rootHandle) {
	ttl := b.idleTTL
	if ttl <= 0 {
		ttl = defaultPOSIXIdleTTL
	}
	h.timerArmed.Store(true)
	if b.idleTimer != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(ttl, func() {
		b.mu.Lock()
		if b.idleTimer != timer || b.cur.Load() != h {
			b.mu.Unlock()
			return
		}
		curTTL := b.idleTTL
		if curTTL <= 0 {
			curTTL = defaultPOSIXIdleTTL
		}
		if h.refs.Load() > 1 {
			timer.Reset(curTTL)
			b.mu.Unlock()
			return
		}
		deadline := time.Unix(0, h.lastUsedNano.Load()).Add(curTTL)
		if left := time.Until(deadline); left > 0 {
			timer.Reset(left)
			b.mu.Unlock()
			return
		}
		if !h.refs.CompareAndSwap(1, 0) {
			// A concurrent acquireRoot grabbed a ref before retirement; reschedule.
			timer.Reset(curTTL)
			b.mu.Unlock()
			return
		}
		b.cur.Store(nil)
		b.idleTimer = nil
		b.mu.Unlock()
		_ = h.root.Close()
	})
	b.idleTimer = timer
}

func isStaleMountError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ESTALE) ||
		errors.Is(err, syscall.EIO) ||
		errors.Is(err, syscall.ENOTCONN) ||
		errors.Is(err, syscall.EBADF)
}

// SetWalkWorkers configures the default concurrent directory/stat worker count
// used by Walk and WalkStream when WalkOptions.Workers is 0. Passing <= 0
// restores the built-in default (8 workers).
func (b *POSIXBackend) SetWalkWorkers(workers int) {
	if b == nil {
		return
	}
	if workers <= 0 {
		b.walkWorkers.Store(0)
		return
	}
	b.walkWorkers.Store(int32(workers))
}

func (b *POSIXBackend) effectiveWalkWorkers() int {
	if b != nil {
		if w := int(b.walkWorkers.Load()); w > 0 {
			return w
		}
	}
	return defaultWalkWorkers
}

func (b *POSIXBackend) statPathWithRoot(root *os.Root, relPath string) (fs.FileInfo, error) {
	if b.onWalkStat != nil {
		b.onWalkStat(relPath)
	}
	return root.Stat(relPath)
}

func lstatRegularInDir(root, dirRoot *os.Root, childPath, name string) (fs.FileInfo, error) {
	if dirRoot != nil {
		info, err := dirRoot.Lstat(name)
		if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return info, nil
		}
		// Regular entry was concurrently replaced by a symlink; fall back to
		// top-level root.Stat so symlink confinement remains strictly enforced.
	}
	return root.Stat(childPath)
}

func (b *POSIXBackend) statRegularWithDirRoot(root, dirRoot *os.Root, childPath, name string) (fs.FileInfo, error) {
	if b.onWalkStat != nil {
		b.onWalkStat(childPath)
	}
	return lstatRegularInDir(root, dirRoot, childPath, name)
}

// RootDir returns the root directory path passed to NewPOSIXBackend.
func (b *POSIXBackend) RootDir() string {
	return b.rootDir
}

// ConfinedPath resolves relPath to an absolute filesystem path for external
// read-only tools (such as ffmpeg/ffprobe) after verifying via os.Root and
// filepath.EvalSymlinks that the resolved regular file remains strictly within
// the storage root directory. Any symlink or traversal escaping RootDir is
// rejected with ErrOutsideRoot.
func (b *POSIXBackend) ConfinedPath(relPath string) (string, error) {
	if b == nil {
		return "", fmt.Errorf("%w: nil POSIX backend", ErrInvalidPath)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return "", err
	}
	info, statErr := h.root.Stat(clean)
	b.releaseRoot(h, statErr)
	if statErr != nil {
		return "", mapPOSIXError(statErr)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}

	rootReal := h.resolved
	joined := filepath.Join(rootReal, filepath.FromSlash(clean))
	targetReal, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", mapPOSIXError(err)
	}

	rel, err := filepath.Rel(rootReal, targetReal)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) ||
		filepath.IsAbs(rel) {
		return "", fmt.Errorf("%w: %q resolves outside root", ErrOutsideRoot, clean)
	}
	return targetReal, nil
}

// Close releases the underlying os.Root file descriptor and cancels any pending
// idle timer. It is safe to call multiple times.
func (b *POSIXBackend) Close() error {
	if b == nil {
		return nil
	}
	var toClose *os.Root
	b.mu.Lock()
	if !b.closed.Load() {
		b.closed.Store(true)
		b.stopIdleTimerLocked()
		if h := b.cur.Swap(nil); h != nil {
			if h.refs.Add(-1) == 0 {
				toClose = h.root
			}
		}
	}
	b.mu.Unlock()
	if toClose != nil {
		return toClose.Close()
	}
	return nil
}

// Stat returns file or directory metadata for relPath within the root.
func (b *POSIXBackend) Stat(ctx context.Context, relPath string) (FileEntry, error) {
	if err := CheckOriginContext(ctx); err != nil {
		return FileEntry{}, err
	}
	if err := ctx.Err(); err != nil {
		return FileEntry{}, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return FileEntry{}, err
	}
	h, err := b.acquireRoot()
	if err != nil {
		return FileEntry{}, err
	}
	info, statErr := h.root.Stat(clean)
	b.releaseRoot(h, statErr)
	if statErr != nil {
		return FileEntry{}, mapPOSIXError(statErr)
	}
	return fileEntryFromInfo(clean, info), nil
}

// ReadDir lists immediate regular-file entries within relDir ("" or "." for the
// storage root) strictly confined by os.Root.
func (b *POSIXBackend) ReadDir(ctx context.Context, relDir string) ([]FileEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanDir, err := cleanDirArg(relDir)
	if err != nil {
		return nil, err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return nil, err
	}
	var retErr error
	defer func() {
		b.releaseRoot(h, retErr)
	}()

	var entries []FileEntry
	dirInfo, _, openErr := openAndReadDirChunked(h.root, cleanDir, false, func(dirRoot *os.Root, _ fs.FileInfo, rawChunk []fs.DirEntry) error {
		for _, d := range rawChunk {
			if err := ctx.Err(); err != nil {
				return err
			}
			mode := d.Type()
			if mode.IsDir() {
				continue
			}
			name := d.Name()
			childPath := joinWalkChild(cleanDir, name)
			var (
				info fs.FileInfo
				err  error
			)
			if mode.IsRegular() {
				info, err = lstatRegularInDir(h.root, dirRoot, childPath, name)
			} else if mode&fs.ModeSymlink != 0 || mode == 0 {
				info, err = h.root.Stat(childPath)
			} else {
				continue
			}
			if err != nil {
				if isSkippableWalkError(err) {
					continue
				}
				retErr = err
				return mapPOSIXError(err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			entries = append(entries, fileEntryFromInfo(childPath, info))
		}
		return nil
	})
	if openErr != nil {
		if retErr == nil {
			retErr = openErr
		}
		if isNotDirError(openErr) {
			return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidPath, cleanDir)
		}
		return nil, mapPOSIXError(openErr)
	}
	if !dirInfo.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidPath, cleanDir)
	}
	slices.SortFunc(entries, func(a, b FileEntry) int {
		return strings.Compare(a.RelPath, b.RelPath)
	})
	return entries, nil
}

// OpenRange opens a read-only byte range of relPath starting at offset.
// When length <= 0, the returned reader streams through EOF.
func (b *POSIXBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	if err := CheckOriginContext(ctx); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("%w: negative offset %d", ErrInvalidPath, offset)
	}

	h, err := b.acquireRoot()
	if err != nil {
		return nil, err
	}
	f, openErr := h.root.Open(clean)
	b.releaseRoot(h, openErr)
	if openErr != nil {
		return nil, mapPOSIXError(openErr)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, mapPOSIXError(err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}

	if offset >= info.Size() {
		_ = f.Close()
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			_ = f.Close()
			return nil, mapPOSIXError(err)
		}
	}
	if length <= 0 {
		// Return *os.File directly so callers (e.g. Direct Play) can exploit sendfile(2).
		return f, nil
	}
	return &limitedReadCloser{
		r: &io.LimitedReader{R: f, N: length},
		c: f,
	}, nil
}

func (b *POSIXBackend) openConfinedFile(ctx context.Context, relPath string) (*os.File, int64, error) {
	if err := CheckOriginContext(ctx); err != nil {
		return nil, 0, err
	}
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return nil, 0, err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return nil, 0, err
	}
	f, openErr := h.root.Open(clean)
	b.releaseRoot(h, openErr)
	if openErr != nil {
		return nil, 0, mapPOSIXError(openErr)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, mapPOSIXError(err)
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
	}
	return f, info.Size(), nil
}

// OpenReaderAt opens relPath for zero-copy random access via pread(2).
func (b *POSIXBackend) OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error) {
	return b.openConfinedFile(ctx, relPath)
}

// OpenSeekable opens a read-only *os.File confined by os.Root and returns its
// size in bytes. Passing the returned *os.File to http.ServeContent preserves
// kernel sendfile(2) zero-copy for both full and bounded HTTP 206 byte ranges.
func (b *POSIXBackend) OpenSeekable(ctx context.Context, relPath string) (ReadSeekCloser, int64, error) {
	return b.openConfinedFile(ctx, relPath)
}

// Walk enumerates regular files beneath prefix in deterministic UTF-8 lexical
// order of RelPath, skipping symlinks that escape the root, dangle, or form
// directory cycles.
func (b *POSIXBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (page WalkPage, retErr error) {
	if err := CheckOriginContext(ctx); err != nil {
		return WalkPage{}, err
	}
	if err := ctx.Err(); err != nil {
		return WalkPage{}, err
	}
	pageSize = normalizePageSize(pageSize)

	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return WalkPage{}, err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return WalkPage{}, err
	}
	defer func() { b.releaseRoot(h, retErr) }()

	if single, proceed, err := b.resolveWalkPrefix(h.root, cleanPrefix, false); err != nil {
		return WalkPage{}, err
	} else if !proceed {
		if single != nil && (cursor == "" || cleanPrefix > cursor) {
			return WalkPage{Entries: []FileEntry{*single}, Done: true}, nil
		}
		return WalkPage{Done: true}, nil
	}

	collected := make([]FileEntry, 0, min(pageSize+1, 256))
	workers := b.effectiveWalkWorkers()
	prefetchCap := min(defaultWalkPrefetch, pageSize, max(workers*2, 1))
	if prefetchCap < 1 {
		prefetchCap = 1
	}
	walker := newPOSIXWalker(ctx, b, h.root, cursor, workers, prefetchCap, prefetchCap, nil, nil)
	defer walker.close()

	err = walker.walkDir(cleanPrefix, nil, nil, func(entry FileEntry) error {
		collected = append(collected, entry)
		if len(collected) > pageSize {
			return errWalkPageFull
		}
		return nil
	})
	if err != nil && !errors.Is(err, errWalkPageFull) {
		return WalkPage{}, err
	}

	if len(collected) > pageSize {
		entries := collected[:pageSize]
		return WalkPage{
			Entries:    entries,
			NextCursor: entries[len(entries)-1].RelPath,
			Done:       false,
		}, nil
	}
	return WalkPage{
		Entries: collected,
		Done:    true,
	}, nil
}

// WalkStream enumerates regular files beneath prefix in deterministic UTF-8
// lexical order in a single O(N) pass, preserving os.Root symlink confinement
// and ancestor cycle detection. Traversal stops immediately when fn returns a
// non-nil error or ctx is canceled.
func (b *POSIXBackend) WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error {
	return b.WalkStreamFiltered(ctx, prefix, WalkOptions{}, fn)
}

// WalkStreamFiltered enumerates regular files beneath prefix in deterministic
// UTF-8 lexical order, applying opts.NameFilter before issuing Stat syscalls on
// regular files and bounding directory/stat concurrency to opts.Workers (or the
// backend's configured default when <= 0). Directories are always traversed and
// symlink confinement / ancestor cycle detection remain strictly enforced.
func (b *POSIXBackend) WalkStreamFiltered(
	ctx context.Context,
	prefix string,
	opts WalkOptions,
	fn func(FileEntry) error,
) (retErr error) {
	if err := CheckOriginContext(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("storage: nil walk callback")
	}

	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return err
	}
	defer func() { b.releaseRoot(h, retErr) }()

	if single, proceed, err := b.resolveWalkPrefix(h.root, cleanPrefix, true); err != nil {
		return err
	} else if !proceed {
		if single != nil && (opts.NameFilter == nil || opts.NameFilter(path.Base(cleanPrefix))) {
			return fn(*single)
		}
		return nil
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = b.effectiveWalkWorkers()
	}
	prefetchCap := min(defaultWalkPrefetch, max(workers*2, 1))
	walker := newPOSIXWalker(ctx, b, h.root, "", workers, prefetchCap, prefetchCap, opts.NameFilter, opts.DirFilter)
	defer walker.close()

	return walker.walkDir(cleanPrefix, nil, nil, fn)
}

type dirWalkTask struct {
	relPath   string
	ancestors []fs.FileInfo
}

type dirWalkBatch struct {
	dir     string
	entries []FileEntry
}

// WalkDirs traverses directories beneath prefix concurrently without imposing
// global lexical ordering across sibling subtrees, preserving os.Root symlink
// confinement, ancestor cycle detection, and opts.NameFilter pre-stat filtering.
// Each fn invocation delivers all matching regular files for one directory on
// the caller's goroutine.
func (b *POSIXBackend) WalkDirs(
	ctx context.Context,
	prefix string,
	opts WalkOptions,
	fn func(dir string, entries []FileEntry) error,
) (retErr error) {
	if err := CheckOriginContext(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return errors.New("storage: nil walk callback")
	}

	cleanPrefix, err := cleanWalkPrefix(prefix)
	if err != nil {
		return err
	}

	h, err := b.acquireRoot()
	if err != nil {
		return err
	}
	defer func() { b.releaseRoot(h, retErr) }()

	if single, proceed, err := b.resolveWalkPrefix(h.root, cleanPrefix, true); err != nil {
		return err
	} else if !proceed {
		if single != nil && (opts.NameFilter == nil || opts.NameFilter(path.Base(cleanPrefix))) {
			dir := path.Dir(cleanPrefix)
			if dir == "." {
				dir = ""
			}
			return fn(dir, []FileEntry{*single})
		}
		return nil
	}

	workers := opts.Workers
	if workers <= 0 {
		workers = b.effectiveWalkWorkers()
	}
	if workers < 1 {
		workers = 1
	}

	walkCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		mu        sync.Mutex
		pending   = []dirWalkTask{{relPath: cleanPrefix}}
		inFlight  int
		done      bool
		workerErr error
	)
	cond := sync.NewCond(&mu)
	stopAfter := context.AfterFunc(walkCtx, func() {
		mu.Lock()
		done = true
		cond.Broadcast()
		mu.Unlock()
	})
	defer stopAfter()

	outCh := make(chan dirWalkBatch, workers*2)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(pending) == 0 && !done && inFlight > 0 {
					cond.Wait()
				}
				if done || len(pending) == 0 {
					done = true
					cond.Broadcast()
					mu.Unlock()
					return
				}
				task := pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				inFlight++
				mu.Unlock()

				entries, subdirs, readErr := b.readDirUnordered(walkCtx, h.root, task.relPath, task.ancestors, opts.NameFilter, opts.DirFilter)
				if readErr == nil && (len(entries) > 0 || len(subdirs) > 0) {
					select {
					case outCh <- dirWalkBatch{dir: task.relPath, entries: entries}:
					case <-walkCtx.Done():
						readErr = walkCtx.Err()
					}
				}

				mu.Lock()
				inFlight--
				if readErr != nil {
					if workerErr == nil {
						workerErr = readErr
					}
					done = true
					cancel()
					cond.Broadcast()
					mu.Unlock()
					return
				}
				if len(subdirs) > 0 && !done {
					pending = append(pending, subdirs...)
				}
				if len(pending) == 0 && inFlight == 0 {
					done = true
				}
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}

	go func() {
		wg.Wait()
		close(outCh)
	}()

	var cbErr error
	for batch := range outCh {
		if cbErr != nil {
			continue
		}
		if err := fn(batch.dir, batch.entries); err != nil {
			cbErr = err
			cancel()
		}
	}

	if cbErr != nil {
		return cbErr
	}
	if workerErr != nil {
		return workerErr
	}
	return ctx.Err()
}

func joinWalkChild(dirRel, name string) string {
	if dirRel == "" {
		return name
	}
	return dirRel + "/" + name
}

func (b *POSIXBackend) resolveWalkPrefix(root *os.Root, cleanPrefix string, useHook bool) (*FileEntry, bool, error) {
	if cleanPrefix == "" {
		return nil, true, nil
	}
	var (
		info fs.FileInfo
		err  error
	)
	if useHook {
		info, err = b.statPathWithRoot(root, cleanPrefix)
	} else {
		info, err = root.Stat(cleanPrefix)
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, mapPOSIXError(err)
	}
	if info.IsDir() {
		return nil, true, nil
	}
	if info.Mode().IsRegular() {
		entry := fileEntryFromInfo(cleanPrefix, info)
		return &entry, false, nil
	}
	return nil, false, nil
}

const readDirChunkSize = 2048

func openAndReadDirChunked(
	root *os.Root,
	dirRel string,
	skipWalkErrs bool,
	onChunk func(dirRoot *os.Root, dirInfo fs.FileInfo, chunk []fs.DirEntry) error,
) (fs.FileInfo, bool, error) {
	dirRoot := root
	if dirRel != "" {
		var err error
		dirRoot, err = root.OpenRoot(dirRel)
		if err != nil {
			if skipWalkErrs && (isSkippableWalkError(err) || isNotDirError(err)) {
				return nil, true, nil
			}
			return nil, false, err
		}
		defer func() { _ = dirRoot.Close() }()
	}

	dirFile, err := dirRoot.Open(".")
	if err != nil {
		if skipWalkErrs && dirRel != "" && isSkippableWalkError(err) {
			return nil, true, nil
		}
		return nil, false, err
	}
	defer func() { _ = dirFile.Close() }()

	dirInfo, statErr := dirFile.Stat()
	if statErr != nil {
		if skipWalkErrs && dirRel != "" && isSkippableWalkError(statErr) {
			return nil, true, nil
		}
		return nil, false, statErr
	}
	if !dirInfo.IsDir() {
		return dirInfo, false, nil
	}
	for {
		rawChunk, readErr := dirFile.ReadDir(readDirChunkSize)
		if len(rawChunk) > 0 {
			if cbErr := onChunk(dirRoot, dirInfo, rawChunk); cbErr != nil {
				return dirInfo, false, cbErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return dirInfo, false, nil
			}
			if skipWalkErrs && dirRel != "" && isSkippableWalkError(readErr) {
				return nil, true, nil
			}
			return dirInfo, false, readErr
		}
	}
}

func openAndReadDir(root *os.Root, dirRel string, skipWalkErrs bool) (*os.Root, bool, fs.FileInfo, []fs.DirEntry, bool, error) {
	dirRoot := root
	ownsDirRoot := false
	if dirRel != "" {
		var err error
		dirRoot, err = root.OpenRoot(dirRel)
		if err != nil {
			if skipWalkErrs && (isSkippableWalkError(err) || isNotDirError(err)) {
				return nil, false, nil, nil, true, nil
			}
			return nil, false, nil, nil, false, err
		}
		ownsDirRoot = true
	}
	closeOnAbort := func() {
		if ownsDirRoot && dirRoot != nil {
			_ = dirRoot.Close()
		}
	}

	dirFile, err := dirRoot.Open(".")
	if err != nil {
		closeOnAbort()
		if skipWalkErrs && dirRel != "" && isSkippableWalkError(err) {
			return nil, false, nil, nil, true, nil
		}
		return nil, false, nil, nil, false, err
	}
	dirInfo, statErr := dirFile.Stat()
	if statErr != nil {
		_ = dirFile.Close()
		closeOnAbort()
		if skipWalkErrs && dirRel != "" && isSkippableWalkError(statErr) {
			return nil, false, nil, nil, true, nil
		}
		return nil, false, nil, nil, false, statErr
	}
	if !dirInfo.IsDir() {
		_ = dirFile.Close()
		closeOnAbort()
		return nil, false, dirInfo, nil, false, nil
	}
	rawEntries, readErr := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if readErr != nil {
		closeOnAbort()
		if skipWalkErrs && dirRel != "" && isSkippableWalkError(readErr) {
			return nil, false, nil, nil, true, nil
		}
		return nil, false, nil, nil, false, readErr
	}
	return dirRoot, ownsDirRoot, dirInfo, rawEntries, false, nil
}

func appendAncestor(ancestors []fs.FileInfo, dirInfo fs.FileInfo) []fs.FileInfo {
	next := make([]fs.FileInfo, len(ancestors)+1)
	copy(next, ancestors)
	next[len(ancestors)] = dirInfo
	return next
}

// scanConfinedDirEntries classifies entries of a single os.Root directory with
// shared cursor pruning, NameFilter pre-stat filtering, DirFilter pre-descent
// pruning, directory-relative Lstat for regular files, symlink confinement,
// and ancestor-cycle detection for both unordered (WalkDirs) and ordered (posixWalker) walks.
func (b *POSIXBackend) scanConfinedDirEntries(
	ctx context.Context,
	root *os.Root,
	dirRoot *os.Root,
	dirRel string,
	rawEntries []fs.DirEntry,
	nextAncestors []fs.FileInfo,
	cursor string,
	nameFilter func(name string) bool,
	dirFilter func(name string) bool,
	statRegularInline bool,
	onDir func(childPath, name string, isSymlink bool, info fs.FileInfo),
	onFile func(childPath, name string, info fs.FileInfo),
) error {
	for _, d := range rawEntries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := d.Name()
		childPath := joinWalkChild(dirRel, name)

		mode := d.Type()
		switch {
		case mode.IsDir():
			if dirFilter != nil && !dirFilter(name) {
				continue
			}
			if canPruneDir(childPath+"/", cursor) {
				continue
			}
			onDir(childPath, name, false, nil)

		case mode.IsRegular():
			if nameFilter != nil && !nameFilter(name) {
				continue
			}
			if cursor != "" && childPath <= cursor {
				continue
			}
			if !statRegularInline {
				onFile(childPath, name, nil)
				continue
			}
			info, err := b.statRegularWithDirRoot(root, dirRoot, childPath, name)
			if err != nil {
				if isSkippableWalkError(err) {
					continue
				}
				return mapPOSIXError(err)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			onFile(childPath, name, info)

		case mode&fs.ModeSymlink != 0 || mode == 0:
			// If both a file at childPath and a subtree at childPath/ are strictly
			// before cursor, skip without incurring a Stat syscall.
			if cursor != "" && childPath <= cursor && canPruneDir(childPath+"/", cursor) {
				continue
			}
			info, err := b.statPathWithRoot(root, childPath)
			if err != nil {
				if isSkippableWalkError(err) {
					continue
				}
				return mapPOSIXError(err)
			}
			if info.IsDir() {
				if dirFilter != nil && !dirFilter(name) {
					continue
				}
				if canPruneDir(childPath+"/", cursor) {
					continue
				}
				if mode&fs.ModeSymlink != 0 && sameFileAny(info, nextAncestors) {
					continue
				}
				onDir(childPath, name, mode&fs.ModeSymlink != 0, info)
			} else if info.Mode().IsRegular() {
				if nameFilter != nil && !nameFilter(name) {
					continue
				}
				if cursor != "" && childPath <= cursor {
					continue
				}
				onFile(childPath, name, info)
			}
		}
	}
	return nil
}

func (b *POSIXBackend) readDirUnordered(
	ctx context.Context,
	root *os.Root,
	dirRel string,
	ancestors []fs.FileInfo,
	nameFilter func(name string) bool,
	dirFilter func(name string) bool,
) ([]FileEntry, []dirWalkTask, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var (
		nextAncestors []fs.FileInfo
		files         []FileEntry
		subdirs       []dirWalkTask
	)
	_, skipped, err := openAndReadDirChunked(root, dirRel, true, func(dirRoot *os.Root, dirInfo fs.FileInfo, rawChunk []fs.DirEntry) error {
		if nextAncestors == nil {
			nextAncestors = appendAncestor(ancestors, dirInfo)
		}
		return b.scanConfinedDirEntries(
			ctx, root, dirRoot, dirRel, rawChunk, nextAncestors, "", nameFilter, dirFilter, true,
			func(childPath, _ string, _ bool, _ fs.FileInfo) {
				subdirs = append(subdirs, dirWalkTask{relPath: childPath, ancestors: nextAncestors})
			},
			func(childPath, _ string, info fs.FileInfo) {
				files = append(files, fileEntryFromInfo(childPath, info))
			},
		)
	})
	if err != nil {
		return nil, nil, mapPOSIXError(err)
	}
	if skipped {
		return nil, nil, nil
	}
	return files, subdirs, nil
}

type walkItem struct {
	relPath   string
	name      string
	sortKey   string
	isDir     bool
	isSymlink bool
	skip      bool
	info      fs.FileInfo
	statErr   error
}

type dirReadResult struct {
	items         []walkItem
	nextAncestors []fs.FileInfo
	dirRoot       *os.Root
	ownsDirRoot   bool
	err           error
}

type dirFuture struct {
	done chan struct{}
	res  dirReadResult
}

type statFuture struct {
	done chan struct{}
	info fs.FileInfo
	err  error
}

type posixWalker struct {
	backend       *POSIXBackend
	root          *os.Root
	ctx           context.Context
	cancel        context.CancelFunc
	cursor        string
	nameFilter    func(name string) bool
	dirFilter     func(name string) bool
	prefetchCap   int
	inlineStatCap int
	workCh        chan func()
	wg            sync.WaitGroup
}

func newPOSIXWalker(
	ctx context.Context,
	backend *POSIXBackend,
	root *os.Root,
	cursor string,
	workers int,
	prefetchCap int,
	inlineStatCap int,
	nameFilter func(name string) bool,
	dirFilter func(name string) bool,
) *posixWalker {
	if workers < 1 {
		workers = 1
	}
	walkCtx, cancel := context.WithCancel(ctx)
	w := &posixWalker{
		backend:       backend,
		root:          root,
		ctx:           walkCtx,
		cancel:        cancel,
		cursor:        cursor,
		nameFilter:    nameFilter,
		dirFilter:     dirFilter,
		prefetchCap:   prefetchCap,
		inlineStatCap: inlineStatCap,
		workCh:        make(chan func(), workers*4),
	}
	for i := 0; i < workers; i++ {
		w.wg.Add(1)
		go func() {
			defer w.wg.Done()
			for fn := range w.workCh {
				fn()
			}
		}()
	}
	return w
}

func (w *posixWalker) close() {
	w.cancel()
	close(w.workCh)
	w.wg.Wait()
}

func (w *posixWalker) trySubmit(fn func()) bool {
	if w.ctx.Err() != nil {
		return false
	}
	select {
	case w.workCh <- fn:
		return true
	default:
		return false
	}
}

func (w *posixWalker) readDir(dirRel string, ancestors []fs.FileInfo) dirReadResult {
	if err := w.ctx.Err(); err != nil {
		return dirReadResult{err: err}
	}

	dirRoot, ownsDirRoot, dirInfo, rawEntries, skipped, err := openAndReadDir(w.root, dirRel, true)
	if err != nil {
		return dirReadResult{err: mapPOSIXError(err)}
	}
	if skipped {
		return dirReadResult{}
	}
	closeDirRoot := func() {
		if ownsDirRoot && dirRoot != nil {
			_ = dirRoot.Close()
			dirRoot = nil
			ownsDirRoot = false
		}
	}

	nextAncestors := appendAncestor(ancestors, dirInfo)
	items := make([]walkItem, 0, len(rawEntries))
	unstatRegularCount := 0

	if err := w.backend.scanConfinedDirEntries(
		w.ctx, w.root, dirRoot, dirRel, rawEntries, nextAncestors, w.cursor, w.nameFilter, w.dirFilter, false,
		func(childPath, name string, isSymlink bool, info fs.FileInfo) {
			items = append(items, walkItem{
				relPath:   childPath,
				name:      name,
				sortKey:   name + "/",
				isDir:     true,
				isSymlink: isSymlink,
				info:      info,
			})
		},
		func(childPath, name string, info fs.FileInfo) {
			items = append(items, walkItem{
				relPath: childPath,
				name:    name,
				sortKey: name,
				info:    info,
			})
			if info == nil {
				unstatRegularCount++
			}
		},
	); err != nil {
		closeDirRoot()
		return dirReadResult{err: err}
	}

	// Sorting by "name/" for directories and "name" for files matches exact
	// UTF-8 byte-wise lexical order of full slash-separated RelPath values.
	slices.SortFunc(items, func(a, b walkItem) int {
		return strings.Compare(a.sortKey, b.sortKey)
	})

	// For directories with few regular files (e.g. per-movie / per-season folders),
	// stat them inline while already executing on a worker goroutine so small
	// subtrees complete in one parallel pass across subdirectories.
	if unstatRegularCount == 0 {
		closeDirRoot()
	} else if unstatRegularCount <= w.inlineStatCap {
		for i := range items {
			if items[i].isDir || items[i].info != nil {
				continue
			}
			if err := w.ctx.Err(); err != nil {
				closeDirRoot()
				return dirReadResult{err: err}
			}
			info, err := w.backend.statRegularWithDirRoot(w.root, dirRoot, items[i].relPath, items[i].name)
			if err != nil {
				if isSkippableWalkError(err) {
					items[i].skip = true
					continue
				}
				items[i].statErr = err
				continue
			}
			if !info.Mode().IsRegular() {
				items[i].skip = true
				continue
			}
			items[i].info = info
		}
		closeDirRoot()
	}

	return dirReadResult{
		items:         items,
		nextAncestors: nextAncestors,
		dirRoot:       dirRoot,
		ownsDirRoot:   ownsDirRoot,
	}
}

func (w *posixWalker) walkDir(
	dirRel string,
	ancestors []fs.FileInfo,
	prefetched *dirFuture,
	emit func(FileEntry) error,
) error {
	if err := w.ctx.Err(); err != nil {
		if prefetched != nil {
			<-prefetched.done
			if prefetched.res.ownsDirRoot && prefetched.res.dirRoot != nil {
				_ = prefetched.res.dirRoot.Close()
			}
		}
		return err
	}

	var res dirReadResult
	if prefetched != nil {
		<-prefetched.done
		if w.ctx.Err() != nil {
			if prefetched.res.ownsDirRoot && prefetched.res.dirRoot != nil {
				_ = prefetched.res.dirRoot.Close()
			}
			return w.ctx.Err()
		}
		res = prefetched.res
	} else {
		res = w.readDir(dirRel, ancestors)
	}

	dirFutures := make(map[int]*dirFuture)
	statFutures := make(map[int]*statFuture)
	var statWG sync.WaitGroup
	defer func() {
		statWG.Wait()
		if res.ownsDirRoot && res.dirRoot != nil {
			_ = res.dirRoot.Close()
		}
		for _, fut := range dirFutures {
			<-fut.done
			if fut.res.ownsDirRoot && fut.res.dirRoot != nil {
				_ = fut.res.dirRoot.Close()
			}
		}
	}()

	if res.err != nil {
		return res.err
	}
	if len(res.items) == 0 {
		return nil
	}

	prefetchCursor := 0

	prefetchUpTo := func(limit int) {
		if limit > len(res.items) {
			limit = len(res.items)
		}
		for prefetchCursor < limit {
			idx := prefetchCursor
			item := res.items[idx]
			if item.skip {
				prefetchCursor++
				continue
			}
			if item.isDir {
				fut := &dirFuture{done: make(chan struct{})}
				rel := item.relPath
				anc := res.nextAncestors
				if !w.trySubmit(func() {
					if w.ctx.Err() == nil {
						fut.res = w.readDir(rel, anc)
					}
					close(fut.done)
				}) {
					return
				}
				dirFutures[idx] = fut
				prefetchCursor++
				continue
			}
			if item.info == nil && item.statErr == nil {
				fut := &statFuture{done: make(chan struct{})}
				rel := item.relPath
				name := item.name
				dirRoot := res.dirRoot
				statWG.Add(1)
				if !w.trySubmit(func() {
					defer statWG.Done()
					if w.ctx.Err() == nil {
						fut.info, fut.err = w.backend.statRegularWithDirRoot(w.root, dirRoot, rel, name)
					}
					close(fut.done)
				}) {
					statWG.Done()
					return
				}
				statFutures[idx] = fut
				prefetchCursor++
				continue
			}
			prefetchCursor++
		}
	}

	prefetchUpTo(w.prefetchCap)

	for i, item := range res.items {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if prefetchCursor <= i {
			prefetchCursor = i + 1
		}
		prefetchUpTo(i + 1 + w.prefetchCap)

		if item.skip {
			continue
		}
		if item.isDir {
			fut := dirFutures[i]
			delete(dirFutures, i)
			if err := w.walkDir(item.relPath, res.nextAncestors, fut, emit); err != nil {
				return err
			}
			continue
		}

		if item.statErr != nil {
			return mapPOSIXError(item.statErr)
		}

		info := item.info
		if info == nil {
			if fut, ok := statFutures[i]; ok {
				delete(statFutures, i)
				select {
				case <-fut.done:
				case <-w.ctx.Done():
					return w.ctx.Err()
				}
				if err := w.ctx.Err(); err != nil {
					return err
				}
				if fut.err != nil {
					if isSkippableWalkError(fut.err) {
						continue
					}
					return mapPOSIXError(fut.err)
				}
				info = fut.info
			} else {
				var err error
				info, err = w.backend.statRegularWithDirRoot(w.root, res.dirRoot, item.relPath, item.name)
				if err != nil {
					if isSkippableWalkError(err) {
						continue
					}
					return mapPOSIXError(err)
				}
			}
			if info == nil || !info.Mode().IsRegular() {
				continue
			}
		}

		if err := emit(fileEntryFromInfo(item.relPath, info)); err != nil {
			return err
		}
	}
	return nil
}

// canPruneDir reports whether every possible file under dirPrefix (which ends
// with "/") is guaranteed to be <= cursor in UTF-8 lexical order.
func canPruneDir(dirPrefix, cursor string) bool {
	return cursor != "" && !strings.HasPrefix(cursor, dirPrefix) && dirPrefix < cursor
}

func sameFileAny(target fs.FileInfo, ancestors []fs.FileInfo) bool {
	for _, a := range ancestors {
		if os.SameFile(target, a) {
			return true
		}
	}
	return false
}

func fileEntryFromInfo(relPath string, info fs.FileInfo) FileEntry {
	return FileEntry{
		RelPath: relPath,
		Size:    info.Size(),
		MtimeNS: info.ModTime().UnixNano(),
		IsDir:   info.IsDir(),
	}
}

func mapPOSIXError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	if isPathEscapeError(err) {
		return fmt.Errorf("%w: %v", ErrOutsideRoot, err)
	}
	return err
}

func isPathEscapeError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "path escapes from parent")
}

func isNotDirError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ENOTDIR) || strings.Contains(err.Error(), "not a directory")
}

func isSkippableWalkError(err error) bool {
	if err == nil {
		return false
	}
	if isPathEscapeError(err) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return true
	}
	return strings.Contains(err.Error(), "too many levels of symbolic links")
}

type limitedReadCloser struct {
	r *io.LimitedReader
	c io.Closer
}

func (l *limitedReadCloser) Read(p []byte) (int, error) {
	return l.r.Read(p)
}

// WriteTo delegates directly to io.Copy(w, l.r) where l.r is *io.LimitedReader
// over *os.File so net.TCPConn.ReadFrom unwraps *io.LimitedReader and issues
// kernel sendfile(2) zero-copy without copying through userspace buffers.
func (l *limitedReadCloser) WriteTo(w io.Writer) (int64, error) {
	return io.Copy(w, l.r)
}

func (l *limitedReadCloser) Close() error {
	return l.c.Close()
}
