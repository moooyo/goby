package blob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"sort"
	"strings"
	"sync"
	"time"
)

type memBlob struct {
	data    []byte
	modTime time.Time
}

// MemoryStore is an in-memory Store for unit tests.
type MemoryStore struct {
	mu           sync.RWMutex
	maxBlobBytes int64
	now          func() time.Time
	blobs        map[string]memBlob
	sidecars     map[string][]byte
}

var (
	_ Store        = (*MemoryStore)(nil)
	_ SidecarStore = (*MemoryStore)(nil)
	_ RangeOpener  = (*MemoryStore)(nil)
)

func NewMemoryStore(opts ...Option) *MemoryStore {
	cfg := resolveConfig(opts)
	return &MemoryStore{
		maxBlobBytes: cfg.MaxBlobBytes,
		now:          cfg.Now,
		blobs:        make(map[string]memBlob),
		sidecars:     make(map[string][]byte),
	}
}

func (s *MemoryStore) SetClock(now func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now == nil {
		s.now = time.Now
		return
	}
	s.now = now
}

func (s *MemoryStore) MaxBlobBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.maxBlobBytes
}

func (s *MemoryStore) Put(ctx context.Context, r io.Reader) (string, int64, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, err
	}
	if r == nil {
		return "", 0, io.ErrUnexpectedEOF
	}
	var buf bytes.Buffer
	h := sha256.New()
	n, err := copyWithContextAndLimit(ctx, io.MultiWriter(&buf, h), r, s.maxBlobBytes)
	if err != nil {
		return "", 0, err
	}
	key := hex.EncodeToString(h.Sum(nil))
	data := buf.Bytes()

	s.mu.Lock()
	now := s.now().UTC()
	if cur, exists := s.blobs[key]; exists {
		cur.modTime = now
		s.blobs[key] = cur
	} else {
		s.blobs[key] = memBlob{data: data, modTime: now}
	}
	s.mu.Unlock()
	return key, n, nil
}

func (s *MemoryStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if !IsValidKey(key) {
		return nil, 0, ErrInvalidKey
	}
	s.mu.RLock()
	b, ok := s.blobs[key]
	s.mu.RUnlock()
	if !ok {
		return nil, 0, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b.data)), int64(len(b.data)), nil
}

func (s *MemoryStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidKey(key) {
		return nil, ErrInvalidKey
	}
	if offset < 0 || length < 0 {
		return nil, io.ErrUnexpectedEOF
	}
	s.mu.RLock()
	b, ok := s.blobs[key]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	total := int64(len(b.data))
	if offset > total || length > total-offset {
		return nil, io.ErrUnexpectedEOF
	}
	return io.NopCloser(bytes.NewReader(b.data[offset : offset+length])), nil
}

func (s *MemoryStore) PutSidecar(ctx context.Context, blobKey, suffix string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !IsValidKey(blobKey) || !IsValidSidecarSuffix(suffix) {
		return ErrInvalidKey
	}
	if int64(len(data)) > s.maxBlobBytes {
		return ErrTooLarge
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	s.mu.Lock()
	if s.sidecars == nil {
		s.sidecars = make(map[string][]byte)
	}
	s.sidecars[blobKey+suffix] = cp
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) GetSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsValidKey(blobKey) || !IsValidSidecarSuffix(suffix) {
		return nil, ErrInvalidKey
	}
	s.mu.RLock()
	data, ok := s.sidecars[blobKey+suffix]
	s.mu.RUnlock()
	if !ok {
		return nil, ErrNotFound
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return cp, nil
}

func (s *MemoryStore) Stat(ctx context.Context, key string) (BlobInfo, error) {
	if err := ctx.Err(); err != nil {
		return BlobInfo{}, err
	}
	if !IsValidKey(key) {
		return BlobInfo{}, ErrInvalidKey
	}
	s.mu.RLock()
	b, ok := s.blobs[key]
	s.mu.RUnlock()
	if !ok {
		return BlobInfo{}, ErrNotFound
	}
	return BlobInfo{Key: key, Size: int64(len(b.data)), ModTime: b.modTime}, nil
}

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
	prefix := key + "."
	for sk := range s.sidecars {
		if strings.HasPrefix(sk, prefix) {
			delete(s.sidecars, sk)
		}
	}
	return nil
}

func (s *MemoryStore) Walk(ctx context.Context, fn func(BlobInfo) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if fn == nil {
		return nil
	}
	s.mu.RLock()
	items := make([]BlobInfo, 0, len(s.blobs))
	for k, b := range s.blobs {
		items = append(items, BlobInfo{Key: k, Size: int64(len(b.data)), ModTime: b.modTime})
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool { return items[i].Key < items[j].Key })
	for _, info := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(info); err != nil {
			return err
		}
	}
	return nil
}
