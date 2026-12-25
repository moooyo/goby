package segcache

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
)

const (
	arenaCopyBufSize        = 64 << 10
	managedArenaThreshold   = 32 << 10 // segments >= 32 KiB stored in managed memfd ArenaFile on Linux
	managedArenaMinRotate   = 16 << 20
	managedArenaMaxRotate   = 256 << 20
	sharedArenaMaxIdleCount = 8
)

var arenaCopyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, arenaCopyBufSize)
		return &buf
	},
}

func createUnlinkedTempArena() (*os.File, error) {
	f, err := os.CreateTemp("", "goby-arena-*")
	if err != nil {
		return nil, err
	}
	_ = os.Remove(f.Name())
	return f, nil
}

type arenaPunchRange struct {
	offset int64
	length int64
}

// ArenaFile is a reference-counted, append-only shared file descriptor
// (memfd_create on Linux, unlinked temp file fallback elsewhere) backing one
// transcode job's zero-copy media output. Once all references are released,
// the underlying *os.File is closed and its kernel pages are reclaimed.
type ArenaFile struct {
	file           *os.File
	refs           atomic.Int32
	punchPins      atomic.Int32
	punchMu        sync.Mutex
	pendingPunches []arenaPunchRange
	punchFn        func(*os.File, int64, int64) error // test hook; defaults to punchArenaHole
}

// NewArenaFile allocates a fresh shared ArenaFile with an initial reference
// count of 1. The caller must call Release when done.
func NewArenaFile() (*ArenaFile, error) {
	f, err := createArenaOSFile()
	if err != nil {
		return nil, err
	}
	a := &ArenaFile{file: f}
	a.refs.Store(1)
	return a, nil
}

// File returns the underlying *os.File while the caller holds a live reference.
func (a *ArenaFile) File() *os.File {
	if a == nil {
		return nil
	}
	return a.file
}

// Refs returns the current live reference count (for diagnostics and tests).
func (a *ArenaFile) Refs() int32 {
	if a == nil {
		return 0
	}
	return a.refs.Load()
}

// Acquire increments the reference count if the ArenaFile is still live.
// Returns false if the ArenaFile has already been released to zero.
func (a *ArenaFile) Acquire() bool {
	if a == nil {
		return false
	}
	for {
		cur := a.refs.Load()
		if cur <= 0 {
			return false
		}
		if a.refs.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// Release decrements the reference count and closes the underlying *os.File
// when the final reference is dropped. Safe against extra Release calls.
func (a *ArenaFile) Release() error {
	if a == nil {
		return nil
	}
	for {
		cur := a.refs.Load()
		if cur <= 0 {
			return nil
		}
		if a.refs.CompareAndSwap(cur, cur-1) {
			if cur == 1 {
				a.punchMu.Lock()
				a.pendingPunches = nil
				var err error
				if a.file != nil {
					err = a.file.Close()
				}
				a.punchMu.Unlock()
				return err
			}
			return nil
		}
	}
}

// ReadAt reads len(p) bytes from the ArenaFile at byte offset off via pread(2).
func (a *ArenaFile) ReadAt(p []byte, off int64) (int, error) {
	if a == nil || a.file == nil {
		return 0, os.ErrClosed
	}
	return a.file.ReadAt(p, off)
}

// ReadRange materializes [offset, offset+length) into a newly allocated byte slice.
func (a *ArenaFile) ReadRange(offset, length int64) ([]byte, error) {
	if a == nil || a.file == nil {
		return nil, os.ErrClosed
	}
	if offset < 0 || length < 0 {
		return nil, errors.New("segcache: invalid arena range")
	}
	if length == 0 {
		return nil, nil
	}
	buf := make([]byte, length)
	if err := readExactAt(a.file, buf, offset); err != nil {
		return nil, err
	}
	return buf, nil
}

func (a *ArenaFile) doPunchLocked(offset, length int64) error {
	if a.file == nil {
		return nil
	}
	if a.punchFn != nil {
		return a.punchFn(a.file, offset, length)
	}
	return punchArenaHole(a.file, offset, length)
}

// PinPunch increments the active-producer pin count, deferring hole punching
// while live borrowed in-flight readers still access ranges of this ArenaFile.
func (a *ArenaFile) PinPunch() {
	if a == nil {
		return
	}
	a.punchMu.Lock()
	a.punchPins.Add(1)
	a.punchMu.Unlock()
}

// UnpinPunch decrements the active-producer pin count previously acquired via
// PinPunch and flushes any deferred hole-punch ranges once the pin count drops
// to zero while the ArenaFile is still live.
func (a *ArenaFile) UnpinPunch() {
	if a == nil {
		return
	}
	a.punchMu.Lock()
	pins := a.punchPins.Add(-1)
	if pins < 0 {
		a.punchPins.Store(0)
		pins = 0
	}
	if a.refs.Load() <= 0 {
		a.pendingPunches = nil
		a.punchMu.Unlock()
		return
	}
	if pins > 0 || len(a.pendingPunches) == 0 {
		a.punchMu.Unlock()
		return
	}
	pending := a.pendingPunches
	a.pendingPunches = nil
	for _, r := range pending {
		_ = a.doPunchLocked(r.offset, r.length)
	}
	a.punchMu.Unlock()
}

// PunchHole releases whole OS page-aligned interior ranges within
// [offset, offset+length) back to the kernel via FALLOC_FL_PUNCH_HOLE |
// FALLOC_FL_KEEP_SIZE on Linux. Partial boundary pages are preserved so
// adjacent segments sharing a page are never affected. If punchPins > 0, the
// range is queued and flushed automatically when UnpinPunch drops pins to 0.
func (a *ArenaFile) PunchHole(offset, length int64) error {
	if a == nil || a.file == nil || offset < 0 || length <= 0 {
		return nil
	}
	if a.refs.Load() <= 0 {
		return nil
	}
	a.punchMu.Lock()
	defer a.punchMu.Unlock()
	if a.refs.Load() <= 0 {
		return nil
	}
	if a.punchPins.Load() > 0 {
		a.pendingPunches = append(a.pendingPunches, arenaPunchRange{offset: offset, length: length})
		return nil
	}
	return a.doPunchLocked(offset, length)
}

// WriteRangeTo streams [offset, offset+length) into w. On Linux, when w
// implements syscall.Conn it transfers directly via sendfile(2) with an
// explicit &offset pointer, and when w implements io.ReaderFrom (such as
// net/http's ResponseWriter or wrappers preserving ReadFrom) it opens an
// independent /proc/self/fd descriptor so net/http uses kernel sendfile(2)
// without clobbering f's shared seek offset. Otherwise it streams via pread(2)
// using a pooled 64 KiB buffer with zero full-segment heap allocation.
func (a *ArenaFile) WriteRangeTo(w io.Writer, offset, length int64) (int64, error) {
	if a == nil || a.file == nil {
		return 0, os.ErrClosed
	}
	if offset < 0 || length < 0 {
		return 0, errors.New("segcache: invalid arena range")
	}
	if length == 0 {
		return 0, nil
	}

	if n, handled, err := sendfileArenaRange(w, a.file, offset, length); handled {
		return n, err
	}

	return preadCopyRange(w, a.file, offset, length)
}

// arenaSlice tracks per-segment reader refcounts and eviction state for an
// ArenaFile-backed RingStore entry so evicted pages can be hole-punched
// immediately once the last concurrent reader finishes.
type arenaSlice struct {
	arena    *ArenaFile
	offset   int64
	length   int64
	punchLen int64 // page-aligned reserved span in managed arenas (>= length)
	readers  atomic.Int32
	evicted  atomic.Bool
	punched  atomic.Bool
}

type arenaSliceRelease struct {
	slice *arenaSlice
	punch bool
}

func (s *arenaSlice) punchLength() int64 {
	if s.punchLen > s.length {
		return s.punchLen
	}
	return s.length
}

func (s *arenaSlice) acquireReader() bool {
	if s == nil || s.arena == nil {
		return false
	}
	if !s.arena.Acquire() {
		return false
	}
	s.readers.Add(1)
	return true
}

func (s *arenaSlice) releaseReader() error {
	if s == nil || s.arena == nil {
		return nil
	}
	if s.readers.Add(-1) == 0 && s.evicted.Load() && s.punched.CompareAndSwap(false, true) {
		_ = s.arena.PunchHole(s.offset, s.punchLength())
	}
	return s.arena.Release()
}

func (s *arenaSlice) releaseEntry(punch bool) error {
	if s == nil || s.arena == nil {
		return nil
	}
	if punch {
		s.evicted.Store(true)
		if s.readers.Load() == 0 && s.punched.CompareAndSwap(false, true) {
			_ = s.arena.PunchHole(s.offset, s.punchLength())
		}
	}
	return s.arena.Release()
}

func slicesOverlap(sl *arenaSlice, arena *ArenaFile, offset, length int64) bool {
	if sl == nil || sl.arena != arena {
		return false
	}
	return sl.offset < offset+length && offset < sl.offset+sl.punchLength()
}

// managedArenaPool allocates OS-page-aligned ranges inside shared memfd
// ArenaFiles so large Put / PutOwned segments (such as Tier-1
// remux .m4s segments) bypass the Go heap, serve via sendfile(2), and reclaim
// 100% of their pages via FALLOC_FL_PUNCH_HOLE on eviction without exhausting fds.
type managedArenaPool struct {
	mu          sync.Mutex
	closed      bool
	rotateBytes int64
	pageSize    int64
	active      *ArenaFile
	offset      int64
}

func newManagedArenaPool(maxBytes int64) *managedArenaPool {
	pageSize := int64(os.Getpagesize())
	if pageSize < 4096 {
		pageSize = 4096
	}
	rotate := maxBytes
	if rotate < managedArenaMinRotate {
		rotate = managedArenaMinRotate
	}
	if rotate > managedArenaMaxRotate {
		rotate = managedArenaMaxRotate
	}
	return &managedArenaPool{
		rotateBytes: rotate,
		pageSize:    pageSize,
	}
}

func (p *managedArenaPool) alignUp(n int64) int64 {
	return (n + p.pageSize - 1) &^ (p.pageSize - 1)
}

func (p *managedArenaPool) reserve(length int64) (arena *ArenaFile, offset, alignedLen int64, err error) {
	if length <= 0 {
		return nil, 0, 0, errors.New("segcache: invalid managed arena length")
	}
	alignedLen = p.alignUp(length)

	var retire *ArenaFile
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, 0, 0, os.ErrClosed
	}
	if p.active != nil && p.offset > 0 && p.offset+alignedLen > p.rotateBytes {
		retire = p.active
		p.active = nil
		p.offset = 0
	}
	if p.active == nil {
		a, aerr := NewArenaFile()
		if aerr != nil {
			p.mu.Unlock()
			if retire != nil {
				_ = retire.Release()
			}
			return nil, 0, 0, aerr
		}
		p.active = a
		p.offset = 0
	}
	if !p.active.Acquire() {
		p.mu.Unlock()
		if retire != nil {
			_ = retire.Release()
		}
		return nil, 0, 0, os.ErrClosed
	}
	arena = p.active
	offset = p.offset
	p.offset += alignedLen
	p.mu.Unlock()

	if retire != nil {
		_ = retire.Release()
	}
	return arena, offset, alignedLen, nil
}

func (p *managedArenaPool) writeBytes(data []byte) (*arenaSlice, error) {
	arena, off, alignedLen, err := p.reserve(int64(len(data)))
	if err != nil {
		return nil, err
	}
	if err := writeAllAt(arena.File(), data, off); err != nil {
		_ = arena.PunchHole(off, alignedLen)
		_ = arena.Release()
		return nil, err
	}
	return &arenaSlice{
		arena:    arena,
		offset:   off,
		length:   int64(len(data)),
		punchLen: alignedLen,
	}, nil
}

func (p *managedArenaPool) copyFromArena(src *ArenaFile, srcOff, length int64) (*arenaSlice, error) {
	if src == nil || srcOff < 0 || length <= 0 {
		return nil, errors.New("segcache: invalid source arena range")
	}
	arena, dstOff, alignedLen, err := p.reserve(length)
	if err != nil {
		return nil, err
	}
	if err := copyFileRangeAt(arena.File(), dstOff, src.File(), srcOff, length); err != nil {
		_ = arena.PunchHole(dstOff, alignedLen)
		_ = arena.Release()
		return nil, err
	}
	return &arenaSlice{
		arena:    arena,
		offset:   dstOff,
		length:   length,
		punchLen: alignedLen,
	}, nil
}

func (p *managedArenaPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	old := p.active
	p.active = nil
	p.offset = 0
	p.mu.Unlock()
	if old != nil {
		_ = old.Release()
	}
}

type sharedArenaWriter struct {
	arena  *ArenaFile
	offset int64
}

// sharedArenaWriterPool manages a bounded rotating pool of append-only shared
// ArenaFiles for variable-size zero-copy producers (such as Tier-1 Rust remux)
// whose exact byte length is only known after the worker finishes writing.
// Each checked-out writer is exclusively owned while in flight and advances on
// OS-page boundaries so evicted segments reclaim 100% of their pages via
// FALLOC_FL_PUNCH_HOLE without allocating one memfd FD per cached segment.
type sharedArenaWriterPool struct {
	mu          sync.Mutex
	closed      bool
	maxIdle     int
	rotateBytes int64
	pageSize    int64
	idle        []*sharedArenaWriter
}

func newSharedArenaWriterPool(maxBytes int64) *sharedArenaWriterPool {
	pageSize := int64(os.Getpagesize())
	if pageSize < 4096 {
		pageSize = 4096
	}
	rotate := maxBytes
	if rotate < managedArenaMinRotate {
		rotate = managedArenaMinRotate
	}
	if rotate > managedArenaMaxRotate {
		rotate = managedArenaMaxRotate
	}
	return &sharedArenaWriterPool{
		maxIdle:     sharedArenaMaxIdleCount,
		rotateBytes: rotate,
		pageSize:    pageSize,
		idle:        make([]*sharedArenaWriter, 0, sharedArenaMaxIdleCount),
	}
}

func (p *sharedArenaWriterPool) alignUp(n int64) int64 {
	return (n + p.pageSize - 1) &^ (p.pageSize - 1)
}

func (p *sharedArenaWriterPool) acquire() (*sharedArenaWriter, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, os.ErrClosed
	}
	if n := len(p.idle); n > 0 {
		w := p.idle[n-1]
		p.idle[n-1] = nil
		p.idle = p.idle[:n-1]
		p.mu.Unlock()
		return w, nil
	}
	p.mu.Unlock()

	a, err := NewArenaFile()
	if err != nil {
		return nil, err
	}
	return &sharedArenaWriter{arena: a}, nil
}

func (p *sharedArenaWriterPool) releaseWriter(w *sharedArenaWriter, bytesWritten int64) {
	if w == nil || w.arena == nil {
		return
	}
	if bytesWritten < 0 {
		_ = w.arena.Release()
		return
	}
	if bytesWritten > 0 {
		w.offset += p.alignUp(bytesWritten)
	}
	if w.offset >= p.rotateBytes {
		_ = w.arena.Release()
		return
	}
	p.mu.Lock()
	if p.closed || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		_ = w.arena.Release()
		return
	}
	p.idle = append(p.idle, w)
	p.mu.Unlock()
}

func (p *sharedArenaWriterPool) close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	old := p.idle
	p.idle = nil
	p.mu.Unlock()
	for _, w := range old {
		if w != nil && w.arena != nil {
			_ = w.arena.Release()
		}
	}
}

// SharedArenaLease is an exclusive write lease into a shared rotating ArenaFile
// (or a single-use ArenaFile fallback for non-RingStore implementations).
// Callers write at Offset(), then call CommitAndOpen on success or Release on
// abort/error.
type SharedArenaLease struct {
	store         *RingStore
	fallbackStore Store
	pool          *sharedArenaWriterPool
	writer        *sharedArenaWriter
	startOffset   int64
	done          bool
}

// Arena returns the leased ArenaFile while the lease is active.
func (l *SharedArenaLease) Arena() *ArenaFile {
	if l == nil || l.writer == nil {
		return nil
	}
	return l.writer.arena
}

// Offset returns the OS-page-aligned starting byte offset where the producer
// must write its segment payload.
func (l *SharedArenaLease) Offset() int64 {
	if l == nil {
		return 0
	}
	return l.startOffset
}

// CommitAndOpen finalizes a written segment of bytesWritten bytes, optionally
// inserting it into the cache store without copying, and returns an owning
// SegmentHandle whose reader refcount prevents premature hole-punching until
// the caller closes the handle.
func (l *SharedArenaLease) CommitAndOpen(ctx context.Context, key SegmentKey, bytesWritten int64, cacheable bool) (*SegmentHandle, bool, error) {
	if l == nil || l.done || l.writer == nil || l.writer.arena == nil {
		return nil, false, os.ErrClosed
	}
	l.done = true
	w := l.writer
	l.writer = nil

	if bytesWritten <= 0 {
		reclaimAbortedWrite(w.arena, l.startOffset)
		if l.pool != nil {
			l.pool.releaseWriter(w, 0)
		} else {
			_ = w.arena.Release()
		}
		return nil, false, errors.New("segcache: invalid arena segment length")
	}

	arena := w.arena
	off := l.startOffset

	if l.store != nil && l.pool != nil {
		alignedLen := l.pool.alignUp(bytesWritten)
		sl := &arenaSlice{
			arena:    arena,
			offset:   off,
			length:   bytesWritten,
			punchLen: alignedLen,
		}
		if !sl.acquireReader() {
			reclaimAbortedWrite(w.arena, l.startOffset)
			l.pool.releaseWriter(w, -1)
			return nil, false, os.ErrClosed
		}
		h := &SegmentHandle{
			arena:  arena,
			slice:  sl,
			offset: off,
			length: bytesWritten,
		}
		cached := false
		if cacheable {
			cached = l.store.putManagedArenaSlice(key, sl)
		}
		if !cached {
			// Mark evicted so h.Close() punches the page-aligned span as soon as the
			// in-flight HTTP response finishes streaming.
			sl.evicted.Store(true)
		}
		l.pool.releaseWriter(w, bytesWritten)
		return h, cached, nil
	}

	cached := false
	if cacheable && l.fallbackStore != nil {
		if err := PutArenaSegment(ctx, l.fallbackStore, key, arena, off, bytesWritten); err == nil {
			cached = true
		}
	}
	h, hErr := NewArenaHandle(arena, off, bytesWritten)
	_ = arena.Release()
	return h, cached, hErr
}

// Release aborts an uncommitted lease, reclaiming any uncommitted partial bytes
// written past startOffset and retiring the underlying writer so partial failed
// writes never leak kernel pages or corrupt subsequent segments. Safe to call
// after CommitAndOpen.
func (l *SharedArenaLease) Release() {
	if l == nil || l.done || l.writer == nil {
		return
	}
	l.done = true
	w := l.writer
	l.writer = nil
	reclaimAbortedWrite(w.arena, l.startOffset)
	if l.pool != nil {
		l.pool.releaseWriter(w, -1)
		return
	}
	if w.arena != nil {
		_ = w.arena.Release()
	}
}

func reclaimAbortedWrite(arena *ArenaFile, startOffset int64) {
	if arena == nil || startOffset < 0 {
		return
	}
	f := arena.File()
	if f == nil {
		return
	}
	_, _ = f.Seek(startOffset, io.SeekStart)
	fi, err := f.Stat()
	if err != nil || fi.Size() <= startOffset {
		return
	}
	if terr := f.Truncate(startOffset); terr != nil {
		_ = arena.PunchHole(startOffset, fi.Size()-startOffset)
	}
}

// SharedArenaStore is optionally implemented by Store substrates (such as
// RingStore) that provide rotating shared ArenaFiles for zero-copy producers.
type SharedArenaStore interface {
	AcquireSharedArena() (*SharedArenaLease, error)
}

// AcquireSharedArena acquires an exclusive write lease into store's rotating
// shared ArenaFile pool when supported, falling back to a standalone ArenaFile
// otherwise. Callers must call CommitAndOpen or Release.
func AcquireSharedArena(store Store) (*SharedArenaLease, error) {
	if sas, ok := store.(SharedArenaStore); ok && sas != nil {
		return sas.AcquireSharedArena()
	}
	a, err := NewArenaFile()
	if err != nil {
		return nil, err
	}
	return &SharedArenaLease{
		fallbackStore: store,
		writer:        &sharedArenaWriter{arena: a},
		startOffset:   0,
	}, nil
}

type httpResponseUnwrapper interface {
	Unwrap() http.ResponseWriter
}

type ioWriterUnwrapper interface {
	Unwrap() io.Writer
}

func unwrapWriter(w io.Writer) io.Writer {
	cur := w
	for range 16 {
		if u, ok := cur.(httpResponseUnwrapper); ok {
			next := u.Unwrap()
			if next == nil || next == cur {
				break
			}
			cur = next
			continue
		}
		if u, ok := cur.(ioWriterUnwrapper); ok {
			next := u.Unwrap()
			if next == nil || next == cur {
				break
			}
			cur = next
			continue
		}
		break
	}
	return cur
}

// canUseReaderFromSendfile reports whether w can benefit from the /proc/self/fd
// + io.ReaderFrom sendfile(2) path. Unwrapping ResponseWriter middleware skips
// wasted openat/lseek/close syscalls on HTTP/2 writers (which do not implement
// io.ReaderFrom and implement http.Pusher), TLS connections, and non-ReaderFrom
// base writers such as httptest.ResponseRecorder.
func canUseReaderFromSendfile(w io.Writer) bool {
	if w == nil || w == io.Discard {
		return false
	}
	if _, ok := w.(io.ReaderFrom); !ok {
		return false
	}
	base := unwrapWriter(w)
	if base == nil || base == io.Discard {
		return false
	}
	if _, isTLS := base.(*tls.Conn); isTLS {
		return false
	}
	if _, isH2 := base.(http.Pusher); isH2 {
		return false
	}
	_, ok := base.(io.ReaderFrom)
	return ok
}

func writeAllAt(f *os.File, data []byte, off int64) error {
	var done int
	for done < len(data) {
		n, err := f.WriteAt(data[done:], off+int64(done))
		done += n
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// SegmentHandle represents a readable immutable segment or sub-segment part
// backed by an in-RAM byte slice, a zero-copy ArenaFile range, or an NVMe
// spill *os.File.
type SegmentHandle struct {
	data     []byte
	arena    *ArenaFile
	slice    *arenaSlice
	file     *os.File
	offset   int64
	length   int64
	borrowed bool
	closed   atomic.Bool
}

// NewBytesHandle wraps an immutable byte slice as a SegmentHandle.
func NewBytesHandle(data []byte) *SegmentHandle {
	return &SegmentHandle{
		data:   data,
		length: int64(len(data)),
	}
}

// NewArenaHandle acquires a reference on arena and returns an owning SegmentHandle
// covering [offset, offset+length). Callers must call Close when done.
func NewArenaHandle(arena *ArenaFile, offset, length int64) (*SegmentHandle, error) {
	if arena == nil || offset < 0 || length < 0 {
		return nil, errors.New("segcache: invalid arena handle parameters")
	}
	if !arena.Acquire() {
		return nil, os.ErrClosed
	}
	return &SegmentHandle{
		arena:  arena,
		offset: offset,
		length: length,
	}, nil
}

// BorrowedBytesHandle returns a zero-allocation stack SegmentHandle over data.
// Close is a no-op on borrowed handles.
func BorrowedBytesHandle(data []byte) SegmentHandle {
	return SegmentHandle{
		data:     data,
		length:   int64(len(data)),
		borrowed: true,
	}
}

// BorrowedArenaHandle returns a zero-allocation stack SegmentHandle over an
// ArenaFile whose lifetime is guaranteed by the caller for the duration of use.
// Close is a no-op on borrowed handles.
func BorrowedArenaHandle(arena *ArenaFile, offset, length int64) SegmentHandle {
	return SegmentHandle{
		arena:    arena,
		offset:   offset,
		length:   length,
		borrowed: true,
	}
}

// Len returns the exact byte length of the segment or part.
func (h *SegmentHandle) Len() int64 {
	if h == nil {
		return 0
	}
	return h.length
}

// IsArenaBacked reports whether this handle reads directly from an ArenaFile.
func (h *SegmentHandle) IsArenaBacked() bool {
	return h != nil && h.arena != nil
}

// IsFileBacked reports whether this handle reads directly from a spill *os.File.
func (h *SegmentHandle) IsFileBacked() bool {
	return h != nil && h.file != nil
}

// Close releases the underlying ArenaFile reference or closes the opened spill
// *os.File. Safe to call multiple times; no-op on borrowed or byte-backed handles.
func (h *SegmentHandle) Close() error {
	if h == nil || h.borrowed {
		return nil
	}
	if !h.closed.CompareAndSwap(false, true) {
		return nil
	}
	if h.slice != nil {
		return h.slice.releaseReader()
	}
	if h.arena != nil {
		return h.arena.Release()
	}
	if h.file != nil {
		return h.file.Close()
	}
	return nil
}

// ReadAt reads up to len(p) bytes from the handle starting at byte offset off
// without materializing the full payload into Go heap.
func (h *SegmentHandle) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if h == nil || off < 0 || off >= h.length {
		return 0, io.EOF
	}
	rem := h.length - off
	shortRead := int64(len(p)) > rem
	if shortRead {
		p = p[:rem]
	}
	var (
		n   int
		err error
	)
	switch {
	case h.data != nil:
		n = copy(p, h.data[off:])
	case h.arena != nil:
		n, err = h.arena.ReadAt(p, h.offset+off)
	case h.file != nil:
		n, err = h.file.ReadAt(p, h.offset+off)
	default:
		return 0, io.EOF
	}
	if err == nil && shortRead {
		return n, io.EOF
	}
	return n, err
}

// Bytes returns the segment bytes as a slice (zero-copy when already in RAM,
// materialized via pread(2) when backed by an ArenaFile or NVMe spill file).
func (h *SegmentHandle) Bytes() ([]byte, error) {
	if h == nil || h.length == 0 {
		return nil, nil
	}
	if h.data != nil {
		return h.data, nil
	}
	if h.arena != nil {
		return h.arena.ReadRange(h.offset, h.length)
	}
	if h.file != nil {
		buf := make([]byte, h.length)
		if err := readExactAt(h.file, buf, h.offset); err != nil {
			return nil, err
		}
		return buf, nil
	}
	return nil, nil
}

// WriteTo writes the segment payload into w, preserving kernel sendfile(2)
// zero-copy for both ArenaFile-backed and NVMe spill file-backed handles.
func (h *SegmentHandle) WriteTo(w io.Writer) (int64, error) {
	if h == nil || h.length == 0 {
		return 0, nil
	}
	if h.data != nil {
		return writeAllBytes(w, h.data)
	}
	if h.arena != nil {
		return h.arena.WriteRangeTo(w, h.offset, h.length)
	}
	if h.file != nil {
		if _, err := h.file.Seek(h.offset, io.SeekStart); err != nil {
			return 0, err
		}
		n, err := io.Copy(w, &io.LimitedReader{R: h.file, N: h.length})
		if err == nil && n < h.length {
			return n, io.ErrUnexpectedEOF
		}
		return n, err
	}
	return 0, nil
}

// SegmentOpener is optionally implemented by Store substrates (such as RingStore)
// capable of opening cached segments as zero-copy SegmentHandles.
type SegmentOpener interface {
	OpenSegment(ctx context.Context, key SegmentKey) (*SegmentHandle, error)
}

// ArenaPutter is optionally implemented by Store substrates (such as RingStore)
// capable of registering zero-copy ArenaFile byte ranges without copying bytes
// into the Go heap.
type ArenaPutter interface {
	PutArenaSegment(ctx context.Context, key SegmentKey, arena *ArenaFile, offset, length int64) error
}

// CompactArenaPutter is optionally implemented by Store substrates (such as
// RingStore) capable of compacting an ArenaFile byte range into a rotating
// shared ArenaFile pool so transient per-job memfd FDs are released immediately
// while preserving zero-copy sendfile(2) delivery.
type CompactArenaPutter interface {
	PutArenaSegmentCompact(ctx context.Context, key SegmentKey, arena *ArenaFile, offset, length int64) error
}

// SegmentComputeOpener is optionally implemented by Store substrates (such as
// RingStore) capable of serving cache hits and coalesced singleflight misses
// via zero-copy SegmentHandles.
type SegmentComputeOpener interface {
	OpenOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) (handle *SegmentHandle, hit bool, err error)
}

// OpenOrCompute returns a zero-copy SegmentHandle for key, coalescing
// concurrent cold misses via singleflight.
func OpenOrCompute(ctx context.Context, store Store, key SegmentKey, compute func(context.Context) ([]byte, error)) (*SegmentHandle, bool, error) {
	if store == nil {
		data, err := compute(ctx)
		if err != nil {
			return nil, false, err
		}
		return NewBytesHandle(data), false, nil
	}
	if opener, ok := store.(SegmentComputeOpener); ok {
		return opener.OpenOrCompute(ctx, key, compute)
	}
	cacheHit := true
	data, err := store.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		cacheHit = false
		return compute(computeCtx)
	})
	if err != nil {
		return nil, false, err
	}
	return NewBytesHandle(data), cacheHit, nil
}

// OpenSegment opens key as a zero-copy SegmentHandle when store supports
// SegmentOpener, falling back to store.Get wrapped in a byte-backed handle.
func OpenSegment(ctx context.Context, store Store, key SegmentKey) (*SegmentHandle, error) {
	if store == nil {
		return nil, ErrNotFound
	}
	if opener, ok := store.(SegmentOpener); ok {
		return opener.OpenSegment(ctx, key)
	}
	data, err := store.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	return NewBytesHandle(data), nil
}

// PutArenaSegment registers [offset, offset+length) inside arena into store with
// zero Go heap copying when store implements ArenaPutter, falling back to
// reading the range and calling PutOwned for generic Store implementations.
func PutArenaSegment(ctx context.Context, store Store, key SegmentKey, arena *ArenaFile, offset, length int64) error {
	if store == nil {
		return nil
	}
	if putter, ok := store.(ArenaPutter); ok {
		return putter.PutArenaSegment(ctx, key, arena, offset, length)
	}
	raw, err := arena.ReadRange(offset, length)
	if err != nil {
		return err
	}
	return PutOwned(ctx, store, key, raw)
}

// PutArenaSegmentCompact copies [offset, offset+length) from arena into store's
// rotating shared ArenaFile pool when supported, preserving zero-copy sendfile(2)
// delivery without pinning the caller's transient ArenaFile FD in the cache.
func PutArenaSegmentCompact(ctx context.Context, store Store, key SegmentKey, arena *ArenaFile, offset, length int64) error {
	if store == nil {
		return nil
	}
	if putter, ok := store.(CompactArenaPutter); ok {
		return putter.PutArenaSegmentCompact(ctx, key, arena, offset, length)
	}
	raw, err := arena.ReadRange(offset, length)
	if err != nil {
		return err
	}
	return PutOwned(ctx, store, key, raw)
}

func preadPwriteCopyRangeAt(dst *os.File, dstOff int64, src *os.File, srcOff, length int64) error {
	if dst == nil || src == nil {
		return os.ErrClosed
	}
	bufPtr := arenaCopyBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer arenaCopyBufPool.Put(bufPtr)

	var done int64
	for done < length {
		want := len(buf)
		if rem := length - done; int64(want) > rem {
			want = int(rem)
		}
		n, rerr := src.ReadAt(buf[:want], srcOff+done)
		if n > 0 {
			if werr := writeAllAt(dst, buf[:n], dstOff+done); werr != nil {
				return werr
			}
			done += int64(n)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && done == length {
				return nil
			}
			if errors.Is(rerr, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return rerr
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func readExactAt(f *os.File, dst []byte, off int64) error {
	var done int
	for done < len(dst) {
		n, err := f.ReadAt(dst[done:], off+int64(done))
		done += n
		if err != nil {
			if errors.Is(err, io.EOF) && done == len(dst) {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func preadCopyRange(w io.Writer, f *os.File, offset, length int64) (int64, error) {
	bufPtr := arenaCopyBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer arenaCopyBufPool.Put(bufPtr)

	var written int64
	curOff := offset
	rem := length
	for rem > 0 {
		want := len(buf)
		if int64(want) > rem {
			want = int(rem)
		}
		n, rerr := f.ReadAt(buf[:want], curOff)
		if n > 0 {
			wn, werr := writeAllBytes(w, buf[:n])
			written += wn
			curOff += int64(n)
			rem -= int64(n)
			if werr != nil {
				return written, werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if rem == 0 {
					return written, nil
				}
				return written, io.ErrUnexpectedEOF
			}
			return written, rerr
		}
		if n == 0 {
			return written, io.ErrUnexpectedEOF
		}
	}
	return written, nil
}

func writeAllBytes(w io.Writer, b []byte) (int64, error) {
	var written int64
	for len(b) > 0 {
		n, err := w.Write(b)
		written += int64(n)
		if err != nil {
			return written, err
		}
		if n <= 0 {
			return written, io.ErrShortWrite
		}
		b = b[n:]
	}
	return written, nil
}

func releaseArenaSlices(slices []arenaSliceRelease) {
	for _, r := range slices {
		if r.slice != nil {
			_ = r.slice.releaseEntry(r.punch)
		}
	}
}

func spillArenaToFile(path string, arena *ArenaFile, offset, length int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := preadCopyRange(f, arena.file, offset, length)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
