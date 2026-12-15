package segcache

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
)

const arenaCopyBufSize = 64 << 10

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

// ArenaFile is a reference-counted, append-only shared file descriptor
// (memfd_create on Linux, unlinked temp file fallback elsewhere) backing one
// transcode job's zero-copy media output. Once all references are released,
// the underlying *os.File is closed and its kernel pages are reclaimed.
type ArenaFile struct {
	file      *os.File
	refs      atomic.Int32
	punchPins atomic.Int32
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
			if cur == 1 && a.file != nil {
				return a.file.Close()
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

// PinPunch increments the active-producer pin count, preventing hole punching
// while live borrowed in-flight readers still access ranges of this ArenaFile.
func (a *ArenaFile) PinPunch() {
	if a != nil {
		a.punchPins.Add(1)
	}
}

// UnpinPunch decrements the active-producer pin count previously acquired via PinPunch.
func (a *ArenaFile) UnpinPunch() {
	if a != nil {
		a.punchPins.Add(-1)
	}
}

// PunchHole releases whole OS page-aligned interior ranges within
// [offset, offset+length) back to the kernel via FALLOC_FL_PUNCH_HOLE |
// FALLOC_FL_KEEP_SIZE on Linux. Partial boundary pages are preserved so
// adjacent segments sharing a page are never affected.
func (a *ArenaFile) PunchHole(offset, length int64) error {
	if a == nil || a.file == nil || offset < 0 || length <= 0 {
		return nil
	}
	if a.punchPins.Load() > 0 || a.refs.Load() <= 0 {
		return nil
	}
	return punchArenaHole(a.file, offset, length)
}

// WriteRangeTo streams [offset, offset+length) into w. On Linux, when w
// implements syscall.Conn, it transfers directly via sendfile(2) with an
// explicit &offset pointer (thread-safe with zero /proc/self/fd syscalls).
// Otherwise it streams via pread(2) using a pooled 64 KiB buffer with zero
// full-segment heap allocation.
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
	arena   *ArenaFile
	offset  int64
	length  int64
	readers atomic.Int32
	evicted atomic.Bool
	punched atomic.Bool
}

type arenaSliceRelease struct {
	slice *arenaSlice
	punch bool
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
		_ = s.arena.PunchHole(s.offset, s.length)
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
			_ = s.arena.PunchHole(s.offset, s.length)
		}
	}
	return s.arena.Release()
}

func slicesOverlap(sl *arenaSlice, arena *ArenaFile, offset, length int64) bool {
	if sl == nil || sl.arena != arena {
		return false
	}
	return sl.offset < offset+length && offset < sl.offset+sl.length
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
