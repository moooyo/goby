package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

var (
	_ Backend      = (*MemoryBackend)(nil)
	_ StreamWalker = (*MemoryBackend)(nil)
	_ DirReader    = (*MemoryBackend)(nil)
)

type memoryFile struct {
	data    []byte
	mtimeNS int64
	etag    string
}

// MemoryBackend is a thread-safe in-memory Backend for fast unit/integration
// tests and benchmarks. Readers see immutable file snapshots without copying
// on read.
type MemoryBackend struct {
	mu         sync.RWMutex
	closed     bool
	files      map[string]memoryFile
	sortedKeys []string
	dirty      bool
}

// NewMemoryBackend creates an empty in-memory storage backend.
func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{
		files: make(map[string]memoryFile),
	}
}

// NewMemoryBackendFromMap creates a MemoryBackend populated with the given
// relPath -> bytes entries.
func NewMemoryBackendFromMap(files map[string][]byte) (*MemoryBackend, error) {
	b := NewMemoryBackend()
	for p, data := range files {
		if err := b.Put(p, data, 0, ""); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// Put adds or replaces a file in the in-memory store. The provided byte slice
// is defensively cloned so subsequent caller mutations cannot race with readers.
func (b *MemoryBackend) Put(relPath string, data []byte, mtimeNS int64, etag string) error {
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	cloned := bytes.Clone(data)
	if cloned == nil {
		cloned = []byte{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return os.ErrClosed
	}
	b.files[clean] = memoryFile{
		data:    cloned,
		mtimeNS: mtimeNS,
		etag:    etag,
	}
	b.dirty = true
	return nil
}

// Delete removes relPath from the in-memory store. Deleting a missing path is
// a no-op.
func (b *MemoryBackend) Delete(relPath string) error {
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return os.ErrClosed
	}
	if _, ok := b.files[clean]; ok {
		delete(b.files, clean)
		b.dirty = true
	}
	return nil
}

// Close marks the backend closed. Subsequent Backend operations return os.ErrClosed.
func (b *MemoryBackend) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return nil
}

// Stat returns metadata for relPath, synthesizing an IsDir entry when relPath
// is an implicit directory prefix of one or more stored files.
func (b *MemoryBackend) Stat(ctx context.Context, relPath string) (FileEntry, error) {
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

	for {
		b.mu.RLock()
		if b.closed {
			b.mu.RUnlock()
			return FileEntry{}, os.ErrClosed
		}
		if f, ok := b.files[clean]; ok {
			entry := FileEntry{
				RelPath: clean,
				Size:    int64(len(f.data)),
				MtimeNS: f.mtimeNS,
				ETag:    f.etag,
			}
			b.mu.RUnlock()
			return entry, nil
		}
		if b.dirty {
			b.mu.RUnlock()
			if err := b.rebuildSortedKeys(); err != nil {
				return FileEntry{}, err
			}
			continue
		}
		if hasDirPrefixLocked(b.sortedKeys, clean) {
			b.mu.RUnlock()
			return FileEntry{
				RelPath: clean,
				IsDir:   true,
			}, nil
		}
		b.mu.RUnlock()
		return FileEntry{}, fmt.Errorf("%w: %s", ErrNotFound, clean)
	}
}

// ReadDir lists immediate regular-file children of relDir ("" or "." for root)
// in deterministic UTF-8 lexical order.
func (b *MemoryBackend) ReadDir(ctx context.Context, relDir string) ([]FileEntry, error) {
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

	var prefixSlash string
	if cleanDir != "" {
		prefixSlash = cleanDir + "/"
	}

	for {
		b.mu.RLock()
		if b.closed {
			b.mu.RUnlock()
			return nil, os.ErrClosed
		}
		if b.dirty {
			b.mu.RUnlock()
			if err := b.rebuildSortedKeys(); err != nil {
				return nil, err
			}
			continue
		}

		if cleanDir != "" {
			if _, isFile := b.files[cleanDir]; isFile {
				b.mu.RUnlock()
				return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalidPath, cleanDir)
			}
			if !hasDirPrefixLocked(b.sortedKeys, cleanDir) {
				b.mu.RUnlock()
				return nil, fmt.Errorf("%w: %s", ErrNotFound, cleanDir)
			}
		}

		startIdx := 0
		if prefixSlash != "" {
			startIdx, _ = slices.BinarySearch(b.sortedKeys, prefixSlash)
		}
		var entries []FileEntry
		for i := startIdx; i < len(b.sortedKeys); i++ {
			k := b.sortedKeys[i]
			if prefixSlash != "" && !strings.HasPrefix(k, prefixSlash) {
				break
			}
			if !isImmediateChild(k, cleanDir) {
				continue
			}
			f := b.files[k]
			entries = append(entries, FileEntry{
				RelPath: k,
				Size:    int64(len(f.data)),
				MtimeNS: f.mtimeNS,
				ETag:    f.etag,
			})
		}
		b.mu.RUnlock()
		return entries, nil
	}
}

// OpenRange opens a read-only slice of relPath starting at offset.
// When length <= 0, the returned reader streams through EOF.
func (b *MemoryBackend) OpenRange(ctx context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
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

	data, err := b.lookupFileData(clean)
	if err != nil {
		return nil, err
	}
	if offset >= int64(len(data)) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	rem := data[offset:]
	if length > 0 && length < int64(len(rem)) {
		rem = rem[:length]
	}
	return io.NopCloser(bytes.NewReader(rem)), nil
}

// OpenReaderAt opens relPath for zero-copy concurrent random access.
func (b *MemoryBackend) OpenReaderAt(ctx context.Context, relPath string) (ReaderAtCloser, int64, error) {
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

	data, err := b.lookupFileData(clean)
	if err != nil {
		return nil, 0, err
	}
	return &bytesReaderAtCloser{r: bytes.NewReader(data)}, int64(len(data)), nil
}

// Walk enumerates stored files in deterministic UTF-8 lexical order with
// optional prefix filtering and cursor pagination.
func (b *MemoryBackend) Walk(ctx context.Context, prefix, cursor string, pageSize int) (WalkPage, error) {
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

	var prefixSlash string
	if cleanPrefix != "" {
		prefixSlash = cleanPrefix + "/"
	}

	for {
		b.mu.RLock()
		if b.closed {
			b.mu.RUnlock()
			return WalkPage{}, os.ErrClosed
		}
		if b.dirty {
			b.mu.RUnlock()
			if err := b.rebuildSortedKeys(); err != nil {
				return WalkPage{}, err
			}
			continue
		}

		startKey := cursor
		if cleanPrefix != "" && cleanPrefix > startKey {
			startKey = cleanPrefix
		}
		idx, _ := slices.BinarySearch(b.sortedKeys, startKey)

		collected := make([]FileEntry, 0, min(pageSize+1, 256))
		for i := idx; i < len(b.sortedKeys); i++ {
			k := b.sortedKeys[i]
			if cursor != "" && k <= cursor {
				continue
			}
			if cleanPrefix != "" {
				if !matchesPrefix(k, cleanPrefix) {
					if k > prefixSlash {
						break
					}
					continue
				}
			}
			f := b.files[k]
			collected = append(collected, FileEntry{
				RelPath: k,
				Size:    int64(len(f.data)),
				MtimeNS: f.mtimeNS,
				ETag:    f.etag,
			})
			if len(collected) > pageSize {
				break
			}
		}
		b.mu.RUnlock()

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
}

// WalkStream enumerates stored files matching prefix in deterministic UTF-8
// lexical order in a single pass without holding the backend lock during fn.
func (b *MemoryBackend) WalkStream(ctx context.Context, prefix string, fn func(FileEntry) error) error {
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

	var prefixSlash string
	if cleanPrefix != "" {
		prefixSlash = cleanPrefix + "/"
	}

	var snapshot []FileEntry
	for {
		b.mu.RLock()
		if b.closed {
			b.mu.RUnlock()
			return os.ErrClosed
		}
		if b.dirty {
			b.mu.RUnlock()
			if err := b.rebuildSortedKeys(); err != nil {
				return err
			}
			continue
		}

		startIdx := 0
		if cleanPrefix != "" {
			startIdx, _ = slices.BinarySearch(b.sortedKeys, cleanPrefix)
		}
		snapshot = make([]FileEntry, 0, len(b.sortedKeys)-startIdx)
		for i := startIdx; i < len(b.sortedKeys); i++ {
			k := b.sortedKeys[i]
			if cleanPrefix != "" {
				if !matchesPrefix(k, cleanPrefix) {
					if k > prefixSlash {
						break
					}
					continue
				}
			}
			f := b.files[k]
			snapshot = append(snapshot, FileEntry{
				RelPath: k,
				Size:    int64(len(f.data)),
				MtimeNS: f.mtimeNS,
				ETag:    f.etag,
			})
		}
		b.mu.RUnlock()
		break
	}

	for _, entry := range snapshot {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (b *MemoryBackend) lookupFileData(clean string) ([]byte, error) {
	for {
		b.mu.RLock()
		if b.closed {
			b.mu.RUnlock()
			return nil, os.ErrClosed
		}
		if f, ok := b.files[clean]; ok {
			data := f.data
			b.mu.RUnlock()
			return data, nil
		}
		if b.dirty {
			b.mu.RUnlock()
			if err := b.rebuildSortedKeys(); err != nil {
				return nil, err
			}
			continue
		}
		isDir := hasDirPrefixLocked(b.sortedKeys, clean)
		b.mu.RUnlock()
		if isDir {
			return nil, fmt.Errorf("%w: %q is a directory", ErrInvalidPath, clean)
		}
		return nil, fmt.Errorf("%w: %s", ErrNotFound, clean)
	}
}

func (b *MemoryBackend) rebuildSortedKeys() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return os.ErrClosed
	}
	if b.dirty {
		keys := make([]string, 0, len(b.files))
		for k := range b.files {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.sortedKeys = keys
		b.dirty = false
	}
	return nil
}

func hasDirPrefixLocked(sortedKeys []string, clean string) bool {
	dirPrefix := clean + "/"
	idx, _ := slices.BinarySearch(sortedKeys, dirPrefix)
	return idx < len(sortedKeys) && strings.HasPrefix(sortedKeys[idx], dirPrefix)
}

type bytesReaderAtCloser struct {
	r      *bytes.Reader
	closed atomic.Bool
}

func (b *bytesReaderAtCloser) ReadAt(p []byte, off int64) (int, error) {
	if b.closed.Load() {
		return 0, os.ErrClosed
	}
	return b.r.ReadAt(p, off)
}

func (b *bytesReaderAtCloser) Close() error {
	b.closed.Store(true)
	return nil
}
