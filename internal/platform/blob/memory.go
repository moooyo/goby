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

type memoryPin struct {
	expiresAt time.Time
	keys      map[string]struct{}
}

// MemoryStore is a thread-safe in-memory Store with an injectable clock for
// deterministic unit and GC tests.
type MemoryStore struct {
	mu           sync.RWMutex
	blobs        map[string]memoryEntry
	pins         map[uint64]memoryPin
	nextPinID    uint64
	maxBlobBytes int64
	now          func() time.Time
}

var (
	_ Store                 = (*MemoryStore)(nil)
	_ ConditionalDeleter    = (*MemoryStore)(nil)
	_ GCPinner              = (*MemoryStore)(nil)
	_ conditionalPinDeleter = (*MemoryStore)(nil)
)

// NewMemoryStore creates a new thread-safe in-memory blob store.
func NewMemoryStore(opts ...Option) *MemoryStore {
	cfg := resolveConfig(opts)
	return &MemoryStore{
		blobs:        make(map[string]memoryEntry),
		pins:         make(map[uint64]memoryPin),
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

type memoryPinHandle struct {
	store *MemoryStore
	id    uint64
}

func (h *memoryPinHandle) Release(_ context.Context) error {
	if h == nil || h.store == nil || h.id == 0 {
		return nil
	}
	h.store.mu.Lock()
	delete(h.store.pins, h.id)
	h.store.mu.Unlock()
	return nil
}

// PinKeys pins keys against MarkAndSweep until Released or until ttl elapses.
func (s *MemoryStore) PinKeys(ctx context.Context, keys []string, ttl time.Duration) (GCPinHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	norm := normalizePinKeys(keys)
	if len(norm) == 0 {
		return &memoryPinHandle{}, nil
	}
	keySet := make(map[string]struct{}, len(norm))
	for _, k := range norm {
		keySet[k] = struct{}{}
	}
	s.mu.Lock()
	s.nextPinID++
	id := s.nextPinID
	s.pins[id] = memoryPin{
		expiresAt: s.now().UTC().Add(resolvePinTTL(ttl)),
		keys:      keySet,
	}
	s.mu.Unlock()
	return &memoryPinHandle{store: s, id: id}, nil
}

// PinnedKeys returns all keys currently protected by unexpired pins and prunes
// expired pin records.
func (s *MemoryStore) PinnedKeys(ctx context.Context, now time.Time) (map[string]struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.IsZero() {
		now = s.now().UTC()
	} else {
		now = now.UTC()
	}
	var out map[string]struct{}
	for id, pin := range s.pins {
		if !pin.expiresAt.After(now) {
			delete(s.pins, id)
			continue
		}
		if out == nil {
			out = make(map[string]struct{}, len(pin.keys))
		}
		for k := range pin.keys {
			out[k] = struct{}{}
		}
	}
	return out, nil
}

func (s *MemoryStore) deleteIfOlderThanAndUnpinned(ctx context.Context, key string, cutoff, now time.Time) (bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return false, false, err
	}
	if !IsValidKey(key) {
		return false, false, ErrInvalidKey
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	nowUTC := now.UTC()
	for id, pin := range s.pins {
		if !pin.expiresAt.After(nowUTC) {
			delete(s.pins, id)
			continue
		}
		if _, ok := pin.keys[key]; ok {
			return false, true, nil
		}
	}
	entry, ok := s.blobs[key]
	if !ok {
		return false, false, ErrNotFound
	}
	if !entry.modTime.Before(cutoff) {
		return false, false, nil
	}
	delete(s.blobs, key)
	return true, false, nil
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
