package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"sort"
	"sync"
	"time"
)

type memoryEntry struct {
	data    []byte
	modTime time.Time
}

// MemoryStore is a thread-safe in-memory Store with an injectable clock for
// deterministic unit and GC tests.
type MemoryStore struct {
	mu           sync.RWMutex
	blobs        map[string]memoryEntry
	maxBlobBytes int64
	now          func() time.Time
}

var (
	_ Store              = (*MemoryStore)(nil)
	_ ConditionalDeleter = (*MemoryStore)(nil)
)

// NewMemoryStore creates a new thread-safe in-memory blob store.
func NewMemoryStore(opts ...Option) *MemoryStore {
	cfg := resolveConfig(opts)
	return &MemoryStore{
		blobs:        make(map[string]memoryEntry),
		maxBlobBytes: cfg.MaxBlobBytes,
		now:          cfg.Now,
	}
}

// SetClock replaces the clock function used to timestamp blobs on Put.
// Passing nil restores time.Now.
func (s *MemoryStore) SetClock(now func() time.Time) {
	s.mu.Lock()
	if now == nil {
		s.now = time.Now
	} else {
		s.now = now
	}
	s.mu.Unlock()
}

// MaxBlobBytes returns the configured per-blob size limit.
func (s *MemoryStore) MaxBlobBytes() int64 {
	return s.maxBlobBytes
}

// Put reads r, computes its SHA-256 hex digest while enforcing MaxBlobBytes, and
// stores or deduplicates the blob atomically in memory.
func (s *MemoryStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, errors.New("blob: nil reader")
	}

	var buf bytes.Buffer
	hasher := sha256.New()
	written, err := copyWithContextAndLimit(ctx, io.MultiWriter(&buf, hasher), r, s.maxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}

	key := hex.EncodeToString(hasher.Sum(nil))
	payload := append([]byte(nil), buf.Bytes()...)

	s.mu.Lock()
	ts := s.now().UTC()
	if existing, ok := s.blobs[key]; ok {
		existing.modTime = ts
		s.blobs[key] = existing
		s.mu.Unlock()
		return key, int64(len(existing.data)), nil
	}
	s.blobs[key] = memoryEntry{
		data:    payload,
		modTime: ts,
	}
	s.mu.Unlock()
	return key, written, nil
}

// Get returns a reader and byte size for the blob identified by key.
func (s *MemoryStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}

	s.mu.RLock()
	entry, ok := s.blobs[key]
	s.mu.RUnlock()
	if !ok {
		return nil, 0, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(entry.data)), int64(len(entry.data)), nil
}

// Stat returns metadata for the blob identified by key.
func (s *MemoryStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}

	s.mu.RLock()
	entry, ok := s.blobs[key]
	s.mu.RUnlock()
	if !ok {
		return BlobInfo{}, ErrNotFound
	}
	return BlobInfo{
		Key:     key,
		Size:    int64(len(entry.data)),
		ModTime: entry.modTime,
	}, nil
}

// Delete removes the blob identified by key.
func (s *MemoryStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(key) {
		return ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.blobs[key]; !ok {
		return ErrNotFound
	}
	delete(s.blobs, key)
	return nil
}

// DeleteIfOlderThan atomically removes key only if its current ModTime is strictly
// before cutoff. If the blob was concurrently refreshed by Put, it is retained and
// (false, nil) is returned.
func (s *MemoryStore) DeleteIfOlderThan(ctx context.Context, key string, cutoff time.Time) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !IsValidKey(key) {
		return false, ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.blobs[key]
	if !ok {
		return false, ErrNotFound
	}
	if !entry.modTime.Before(cutoff) {
		return false, nil
	}
	delete(s.blobs, key)
	return true, nil
}

// Walk snapshots all current blobs and invokes fn in lexicographical key order
// without holding internal locks so fn may safely call Delete or Stat.
func (s *MemoryStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}

	s.mu.RLock()
	snapshot := make([]BlobInfo, 0, len(s.blobs))
	for k, entry := range s.blobs {
		snapshot = append(snapshot, BlobInfo{
			Key:     k,
			Size:    int64(len(entry.data)),
			ModTime: entry.modTime,
		})
	}
	s.mu.RUnlock()

	sort.Slice(snapshot, func(i, j int) bool {
		return snapshot[i].Key < snapshot[j].Key
	})

	for _, info := range snapshot {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}
