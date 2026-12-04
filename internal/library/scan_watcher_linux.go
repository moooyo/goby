//go:build linux

package library

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/moooyo/goby/internal/database"
	"golang.org/x/sys/unix"
)

const inotifyWatchMask = unix.IN_CLOSE_WRITE |
	unix.IN_MOVED_TO |
	unix.IN_CREATE |
	unix.IN_DELETE |
	unix.IN_MOVED_FROM |
	unix.IN_DELETE_SELF |
	unix.IN_MOVE_SELF |
	unix.IN_ONLYDIR

// Known remote/network/FUSE filesystem magic numbers where inotify does not
// reliably deliver remote changes. Local filesystems (ext4, xfs, btrfs, zfs,
// tmpfs, overlayfs, etc.) remain eligible.
func isLocalWatchableFilesystem(fsType int64) bool {
	switch uint64(fsType) {
	case 0x6969, // NFS_SUPER_MAGIC
		0xff534d42, // CIFS_MAGIC_NUMBER
		0xfe534d42, // SMB2_MAGIC_NUMBER
		0x517b,     // SMB_SUPER_MAGIC
		0x65735546, // FUSE_SUPER_MAGIC
		0x65735543, // FUSE_CTL_SUPER_MAGIC
		0x01021997, // V9FS_MAGIC (9p)
		0x5346414f, // AFS_SUPER_MAGIC
		0x00c36400, // CEPH_SUPER_MAGIC
		0x73757245, // CODA_SUPER_MAGIC
		0x564c:     // NCP_SUPER_MAGIC
		return false
	default:
		return true
	}
}

func pathOnLocalFilesystem(path string) (bool, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return false, err
	}
	return isLocalWatchableFilesystem(int64(stat.Type)), nil
}

type watchedLibraryRoot struct {
	libraryID string
	rootPath  string
}

type watchedDirectory struct {
	owners []watchedLibraryRoot
	path   string
}

type libraryDebounceState struct {
	dirty        map[string]struct{}
	fullFallback bool
	firstDirtyAt time.Time
	dueAt        time.Time
	retryCount   int
}

type localDirectoryWatcher struct {
	store      *Store
	options    LocalDirectoryWatcherOptions
	inotifyFD  int
	wakeRead   int
	wakeWrite  int
	stopOnce   sync.Once
	stopped    chan struct{}
	wg         sync.WaitGroup
	mu         sync.Mutex
	refreshReq bool
	closing    bool

	// Owned exclusively by the watcher goroutine.
	byWD        map[int32]watchedDirectory
	byPath      map[string]int32
	libRoots    map[string][]libraryRoot
	pending     map[string]*libraryDebounceState
	skippedRoot map[string]bool
}

func (s *Store) startLocalDirectoryWatcher(options LocalDirectoryWatcherOptions) (*localDirectoryWatcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	w := &localDirectoryWatcher{
		store:       s,
		options:     options,
		inotifyFD:   fd,
		wakeRead:    pipeFDs[0],
		wakeWrite:   pipeFDs[1],
		stopped:     make(chan struct{}),
		byWD:        make(map[int32]watchedDirectory),
		byPath:      make(map[string]int32),
		libRoots:    make(map[string][]libraryRoot),
		pending:     make(map[string]*libraryDebounceState),
		skippedRoot: make(map[string]bool),
		refreshReq:  true,
	}
	w.wg.Add(1)
	go w.run()
	return w, nil
}

func (w *localDirectoryWatcher) wake() {
	var b [1]byte
	_, _ = unix.Write(w.wakeWrite, b[:])
}

func (w *localDirectoryWatcher) requestRefresh() {
	w.mu.Lock()
	if w.closing {
		w.mu.Unlock()
		return
	}
	w.refreshReq = true
	w.mu.Unlock()
	w.wake()
}

func (w *localDirectoryWatcher) stop() {
	w.stopOnce.Do(func() {
		w.mu.Lock()
		w.closing = true
		w.mu.Unlock()
		close(w.stopped)
		w.wake()
		w.wg.Wait()
		_ = unix.Close(w.inotifyFD)
		_ = unix.Close(w.wakeRead)
		_ = unix.Close(w.wakeWrite)
	})
}

func (w *localDirectoryWatcher) isClosing() bool {
	w.mu.Lock()
	closing := w.closing
	w.mu.Unlock()
	return closing
}

func (w *localDirectoryWatcher) takeRefreshRequested() bool {
	w.mu.Lock()
	req := w.refreshReq
	w.refreshReq = false
	w.mu.Unlock()
	return req
}

func (w *localDirectoryWatcher) run() {
	defer w.wg.Done()
	buf := make([]byte, 32*1024)
	drainBuf := make([]byte, 64)
	for {
		if w.isClosing() {
			return
		}
		if w.takeRefreshRequested() {
			w.syncWatches()
		}
		w.flushDueDebounces(time.Now())
		timeoutMs := w.nextPollTimeoutMs(time.Now())
		fds := []unix.PollFd{
			{Fd: int32(w.inotifyFD), Events: unix.POLLIN},
			{Fd: int32(w.wakeRead), Events: unix.POLLIN},
		}
		_, err := unix.Poll(fds, timeoutMs)
		if err != nil {
			if errors.Is(err, unix.EINTR) {
				continue
			}
			slog.Warn("local directory watcher poll failed", "error", err)
			return
		}
		if fds[1].Revents&unix.POLLIN != 0 {
			for {
				n, readErr := unix.Read(w.wakeRead, drainBuf)
				if n <= 0 || readErr != nil {
					break
				}
			}
		}
		if w.isClosing() {
			return
		}
		if fds[0].Revents&unix.POLLIN != 0 {
			w.readEvents(buf)
		}
	}
}

func (w *localDirectoryWatcher) nextPollTimeoutMs(now time.Time) int {
	const maxIdleMs = 5000
	earliest := time.Time{}
	for _, state := range w.pending {
		if earliest.IsZero() || state.dueAt.Before(earliest) {
			earliest = state.dueAt
		}
	}
	if earliest.IsZero() {
		return maxIdleMs
	}
	remaining := earliest.Sub(now)
	if remaining <= 0 {
		return 0
	}
	ms := int(remaining.Milliseconds()) + 1
	if ms > maxIdleMs {
		return maxIdleMs
	}
	return ms
}

func (w *localDirectoryWatcher) syncWatches() {
	ctx, cancel := context.WithTimeout(w.store.ctx, 5*time.Second)
	defer cancel()
	rows, err := w.store.pool.Query(ctx, `SELECT id, library_id, path, allowed_path, relative_path
		FROM library_roots ORDER BY library_id, path`)
	if err != nil {
		return
	}
	defer rows.Close()
	nextRoots := make(map[string][]libraryRoot)
	for rows.Next() {
		var root libraryRoot
		if err := rows.Scan(&root.id, &root.libraryID, &root.path, &root.allowedPath, &root.relativePath); err != nil {
			return
		}
		if root.libraryID == collectionLibraryID {
			continue
		}
		nextRoots[root.libraryID] = append(nextRoots[root.libraryID], root)
	}
	if rows.Err() != nil {
		return
	}
	w.libRoots = nextRoots

	// Remove watches for directories that no longer belong to any registered root,
	// and prune stale owners from shared watched directories.
	for path, wd := range w.byPath {
		entry := w.byWD[wd]
		retained := entry.owners[:0]
		for _, owner := range entry.owners {
			for _, root := range nextRoots[owner.libraryID] {
				if watchedDirWithinRoot(path, root.path) {
					retained = append(retained, watchedLibraryRoot{libraryID: owner.libraryID, rootPath: filepath.Clean(root.path)})
					break
				}
			}
		}
		if len(retained) == 0 {
			_, _ = unix.InotifyRmWatch(w.inotifyFD, uint32(wd))
			delete(w.byPath, path)
			delete(w.byWD, wd)
		} else {
			entry.owners = retained
			w.byWD[wd] = entry
		}
	}

	// Register watches for all eligible local roots and their subdirectories.
	for libraryID, roots := range nextRoots {
		for _, root := range roots {
			cleanRoot := filepath.Clean(root.path)
			local, err := pathOnLocalFilesystem(cleanRoot)
			if err != nil {
				continue
			}
			if !local {
				if !w.skippedRoot[cleanRoot] {
					w.skippedRoot[cleanRoot] = true
					slog.Warn("skipping realtime directory watch for non-local filesystem", "library_id", libraryID, "path", cleanRoot)
				}
				continue
			}
			if overflow := w.watchDirectoryTree(libraryID, cleanRoot, cleanRoot); overflow {
				w.markFullFallback(libraryID, time.Now())
			}
		}
	}
}

func addWatchedOwner(owners []watchedLibraryRoot, libraryID, rootPath string) []watchedLibraryRoot {
	for i := range owners {
		if owners[i].libraryID == libraryID && owners[i].rootPath == rootPath {
			return owners
		}
	}
	return append(owners, watchedLibraryRoot{libraryID: libraryID, rootPath: rootPath})
}

func (w *localDirectoryWatcher) watchDirectoryTree(libraryID, rootPath, startDir string) (overflow bool) {
	_ = filepath.WalkDir(startDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fs.SkipDir
		}
		clean := filepath.Clean(path)
		if clean != rootPath {
			base := filepath.Base(clean)
			if ignoredName(base) || database.CatalogPathExcluded(base, true) || watcherManagedSidecarSubdir(filepath.Dir(clean), base) {
				return fs.SkipDir
			}
		}
		if existingWD, exists := w.byPath[clean]; exists {
			dir := w.byWD[existingWD]
			dir.owners = addWatchedOwner(dir.owners, libraryID, rootPath)
			w.byWD[existingWD] = dir
			return nil
		}
		if len(w.byPath) >= w.options.MaxWatches {
			overflow = true
			return fs.SkipAll
		}
		wd, addErr := unix.InotifyAddWatch(w.inotifyFD, clean, inotifyWatchMask)
		if addErr != nil {
			if errors.Is(addErr, syscall.ENOSPC) {
				overflow = true
				return fs.SkipAll
			}
			return nil
		}
		w.byPath[clean] = int32(wd)
		w.byWD[int32(wd)] = watchedDirectory{
			owners: []watchedLibraryRoot{{libraryID: libraryID, rootPath: rootPath}},
			path:   clean,
		}
		return nil
	})
	return overflow
}

func (w *localDirectoryWatcher) readEvents(buf []byte) {
	now := time.Now()
	eventHeaderSize := int(unsafe.Sizeof(unix.InotifyEvent{}))
	for {
		n, err := unix.Read(w.inotifyFD, buf)
		if n <= 0 {
			if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EINTR) {
				return
			}
			return
		}
		for offset := 0; offset+eventHeaderSize <= n; {
			wd := int32(binary.LittleEndian.Uint32(buf[offset : offset+4]))
			mask := binary.LittleEndian.Uint32(buf[offset+4 : offset+8])
			nameLen := int(binary.LittleEndian.Uint32(buf[offset+12 : offset+16]))
			offset += eventHeaderSize
			if offset+nameLen > n {
				break
			}
			name := ""
			if nameLen > 0 {
				rawName := buf[offset : offset+nameLen]
				for i, b := range rawName {
					if b == 0 {
						rawName = rawName[:i]
						break
					}
				}
				name = string(rawName)
			}
			offset += nameLen
			w.handleEvent(wd, mask, name, now)
		}
	}
}

func (w *localDirectoryWatcher) handleEvent(wd int32, mask uint32, name string, now time.Time) {
	if mask&unix.IN_Q_OVERFLOW != 0 {
		slog.Warn("local directory watcher queue overflow; falling back to full scans")
		for libraryID := range w.libRoots {
			w.markFullFallback(libraryID, now)
		}
		return
	}
	dir, exists := w.byWD[wd]
	if !exists {
		return
	}
	if mask&unix.IN_IGNORED != 0 {
		delete(w.byWD, wd)
		if currentWD, ok := w.byPath[dir.path]; ok && currentWD == wd {
			delete(w.byPath, dir.path)
		}
		return
	}
	if mask&(unix.IN_DELETE_SELF|unix.IN_MOVE_SELF) != 0 {
		_, _ = unix.InotifyRmWatch(w.inotifyFD, uint32(wd))
		delete(w.byWD, wd)
		if currentWD, ok := w.byPath[dir.path]; ok && currentWD == wd {
			delete(w.byPath, dir.path)
		}
		parent := filepath.Dir(dir.path)
		for _, owner := range dir.owners {
			if watchedDirWithinRoot(parent, owner.rootPath) {
				w.markDirty(owner.libraryID, parent, now)
			} else {
				w.markDirty(owner.libraryID, owner.rootPath, now)
			}
		}
		return
	}
	if watcherIgnoredFilename(name) || watcherManagedSidecarSubdir(dir.path, name) {
		return
	}
	isDir := mask&unix.IN_ISDIR != 0
	if isDir && name != "" && database.CatalogPathExcluded(name, true) {
		return
	}
	if isDir && name != "" && mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0 {
		childPath := filepath.Join(dir.path, name)
		for _, owner := range dir.owners {
			if w.watchDirectoryTree(owner.libraryID, owner.rootPath, childPath) {
				w.markFullFallback(owner.libraryID, now)
				continue
			}
			w.markDirty(owner.libraryID, childPath, now)
		}
		return
	}
	if mask&(unix.IN_CLOSE_WRITE|unix.IN_MOVED_TO|unix.IN_DELETE|unix.IN_MOVED_FROM) != 0 {
		for _, owner := range dir.owners {
			w.markDirty(owner.libraryID, dir.path, now)
		}
	}
}

func (w *localDirectoryWatcher) maxDebounceWindow() time.Duration {
	maxWait := w.options.Debounce * 4
	if maxWait < 10*time.Second {
		maxWait = 10 * time.Second
	}
	if maxWait > 60*time.Second {
		maxWait = 60 * time.Second
	}
	return maxWait
}

func (w *localDirectoryWatcher) cappedDueAt(state *libraryDebounceState, now time.Time) time.Time {
	next := now.Add(w.options.Debounce)
	capAt := state.firstDirtyAt.Add(w.maxDebounceWindow())
	if next.After(capAt) {
		return capAt
	}
	return next
}

func (w *localDirectoryWatcher) markDirty(libraryID, dirPath string, now time.Time) {
	state := w.pending[libraryID]
	if state == nil {
		state = &libraryDebounceState{dirty: make(map[string]struct{}), firstDirtyAt: now}
		w.pending[libraryID] = state
	}
	if !state.fullFallback {
		state.dirty[filepath.Clean(dirPath)] = struct{}{}
	}
	state.dueAt = w.cappedDueAt(state, now)
}

func (w *localDirectoryWatcher) markFullFallback(libraryID string, now time.Time) {
	state := w.pending[libraryID]
	if state == nil {
		state = &libraryDebounceState{dirty: make(map[string]struct{}), firstDirtyAt: now}
		w.pending[libraryID] = state
	}
	state.fullFallback = true
	state.dirty = nil
	state.dueAt = w.cappedDueAt(state, now)
}

func (w *localDirectoryWatcher) flushDueDebounces(now time.Time) {
	for libraryID, state := range w.pending {
		if now.Before(state.dueAt) {
			continue
		}
		fullFallback := state.fullFallback
		var dirs []string
		if !fullFallback {
			dirs = make([]string, 0, len(state.dirty))
			for dir := range state.dirty {
				dirs = append(dirs, dir)
			}
		}
		roots := w.libRoots[libraryID]
		err := w.store.dispatchWatchedLibraryScan(libraryID, dirs, roots, fullFallback)
		if err == nil || errors.Is(err, ErrNotFound) {
			delete(w.pending, libraryID)
			continue
		}
		if w.isClosing() || errors.Is(err, context.Canceled) {
			return
		}
		// Keep pending state intact on retryable admission rejection (e.g. an
		// active scan blocking full fallback, full queue, or publication barrier)
		// and retry after a bounded backoff.
		state.retryCount++
		backoff := w.options.Debounce
		if backoff < time.Second {
			backoff = time.Second
		}
		for step := 1; step < state.retryCount && backoff < 10*time.Second; step++ {
			backoff *= 2
		}
		if backoff > 10*time.Second {
			backoff = 10 * time.Second
		}
		state.dueAt = now.Add(backoff)
	}
}
