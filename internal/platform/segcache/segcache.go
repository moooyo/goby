package segcache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// ErrNotFound indicates the requested segment is not cached.
var ErrNotFound = errors.New("segcache: not found")

// SegmentKey uniquely identifies an immutable CMAF init or media segment so
// sequential playback and random seeks share outputs across all users and nodes.
type SegmentKey struct {
	AssetID       int64
	MediaRevision int32
	ProfileHash   string // canonical rendition ladder hash (e.g. "1080p-8m-h264-aac")
	Track         string // "video", "audio-1", "muxed"
	Index         int    // -1 for init.mp4, >=0 for segN.m4s
}

// String returns a deterministic, filesystem-safe cache key.
func (k SegmentKey) String() string {
	return fmt.Sprintf("a%d_r%d_%s_%s_%d", k.AssetID, k.MediaRevision, k.ProfileHash, k.Track, k.Index)
}

// Store is the shared segment cache substrate (RAM ring + optional NVMe spill on
// single-node; S3/MinIO or consistent-hashed memory ring on HA clusters).
type Store interface {
	Get(ctx context.Context, key SegmentKey) ([]byte, error)
	Put(ctx context.Context, key SegmentKey, data []byte) error
	GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error)
	DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error
	Stats() Stats
}

// Stats reports cache hit/miss and memory occupancy metrics.
type Stats struct {
	Hits       int64
	Misses     int64
	Coalesced  int64
	Entries    int
	UsedBytes  int64
	MaxBytes   int64
	SpillFiles int64
}

type ringEntry struct {
	key        string
	assetID    int64
	mediaRev   int32
	data       []byte
	spilled    bool
	spillPath  string
	size       int64
}

type flight struct {
	done chan struct{}
	data []byte
	err  error
}

// RingStore implements a bounded LRU in-memory segment cache with singleflight
// deduplication and optional local NVMe directory spillover.
type RingStore struct {
	maxBytes int64
	spillDir string

	mu        sync.Mutex
	usedBytes int64
	items     map[string]*list.Element
	lru       *list.List
	hits      int64
	misses    int64
	coalesced int64
	spilled   int64

	flightMu sync.Mutex
	flights  map[string]*flight
}

// NewRingStore creates a bounded LRU segment store. If spillDir is non-empty,
// evicted segments spill onto local NVMe storage up to disk cleanup.
func NewRingStore(maxBytes int64, spillDir string) (*RingStore, error) {
	if maxBytes <= 0 {
		maxBytes = 256 << 20 // 256 MiB default
	}
	if spillDir != "" {
		if err := os.MkdirAll(spillDir, 0o700); err != nil {
			return nil, err
		}
	}
	return &RingStore{
		maxBytes: maxBytes,
		spillDir: spillDir,
		items:    make(map[string]*list.Element),
		lru:      list.New(),
		flights:  make(map[string]*flight),
	}, nil
}

// Get retrieves a cached segment from RAM or optional NVMe spill.
func (s *RingStore) Get(_ context.Context, key SegmentKey) ([]byte, error) {
	k := key.String()
	s.mu.Lock()
	el, ok := s.items[k]
	if !ok {
		s.misses++
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	s.lru.MoveToFront(el)
	entry := el.Value.(*ringEntry)
	s.hits++
	if !entry.spilled {
		out := append([]byte(nil), entry.data...)
		s.mu.Unlock()
		return out, nil
	}
	spillPath := entry.spillPath
	s.mu.Unlock()

	raw, err := os.ReadFile(spillPath)
	if err != nil {
		return nil, ErrNotFound
	}
	return raw, nil
}

// Put stores an immutable segment in the cache, evicting or spilling LRU entries
// when MaxBytes is exceeded.
func (s *RingStore) Put(_ context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	k := key.String()
	cp := append([]byte(nil), data...)
	size := int64(len(cp))

	s.mu.Lock()
	defer s.mu.Unlock()

	if el, exists := s.items[k]; exists {
		s.lru.MoveToFront(el)
		old := el.Value.(*ringEntry)
		if !old.spilled {
			s.usedBytes -= old.size
		}
		old.data = cp
		old.spilled = false
		old.size = size
		s.usedBytes += size
		s.evictLocked()
		return nil
	}

	el := s.lru.PushFront(&ringEntry{
		key:      k,
		assetID:  key.AssetID,
		mediaRev: key.MediaRevision,
		data:     cp,
		size:     size,
	})
	s.items[k] = el
	s.usedBytes += size
	s.evictLocked()
	return nil
}

// GetOrCompute returns a cached segment or coalesces concurrent callers onto a
// single compute invocation via singleflight deduplication.
func (s *RingStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, err := s.Get(ctx, key); err == nil {
		return data, nil
	}

	k := key.String()
	s.flightMu.Lock()
	if f, ok := s.flights[k]; ok {
		s.flightMu.Unlock()
		s.mu.Lock()
		s.coalesced++
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
			if f.err != nil {
				return nil, f.err
			}
			return append([]byte(nil), f.data...), nil
		}
	}
	f := &flight{done: make(chan struct{})}
	s.flights[k] = f
	s.flightMu.Unlock()

	data, err := compute(ctx)
	if err == nil && len(data) > 0 {
		_ = s.Put(ctx, key, data)
		f.data = append([]byte(nil), data...)
	} else {
		f.err = err
	}
	close(f.done)

	s.flightMu.Lock()
	delete(s.flights, k)
	s.flightMu.Unlock()

	if err != nil {
		return nil, err
	}
	return data, nil
}

// DeletePrefix removes all segments for (assetID, mediaRevision).
func (s *RingStore) DeletePrefix(_ context.Context, assetID int64, mediaRevision int32) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for el := s.lru.Front(); el != nil; {
		next := el.Next()
		entry := el.Value.(*ringEntry)
		if entry.assetID == assetID && entry.mediaRev == mediaRevision {
			s.removeElementLocked(el)
		}
		el = next
	}
	return nil
}

// Stats returns a point-in-time snapshot of cache counters.
func (s *RingStore) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		Hits:       s.hits,
		Misses:     s.misses,
		Coalesced:  s.coalesced,
		Entries:    len(s.items),
		UsedBytes:  s.usedBytes,
		MaxBytes:   s.maxBytes,
		SpillFiles: s.spilled,
	}
}

func (s *RingStore) evictLocked() {
	for s.usedBytes > s.maxBytes && s.lru.Len() > 1 {
		// Find the oldest in-RAM (non-spilled) entry.
		var victim *list.Element
		for el := s.lru.Back(); el != nil; el = el.Prev() {
			if !el.Value.(*ringEntry).spilled {
				victim = el
				break
			}
		}
		if victim == nil {
			break
		}
		entry := victim.Value.(*ringEntry)
		if s.spillDir != "" {
			if p, ok := s.spillToDiskLocked(entry); ok {
				s.usedBytes -= entry.size
				entry.data = nil
				entry.spilled = true
				entry.spillPath = p
				s.spilled++
				if len(s.items) > 4096 {
					if oldest := s.lru.Back(); oldest != nil && oldest != victim {
						s.removeElementLocked(oldest)
					}
				}
				continue
			}
		}
		s.removeElementLocked(victim)
	}
}

func (s *RingStore) spillToDiskLocked(entry *ringEntry) (string, bool) {
	sum := sha256.Sum256([]byte(entry.key))
	name := hex.EncodeToString(sum[:16]) + ".seg"
	dst := filepath.Join(s.spillDir, name)
	if err := os.WriteFile(dst, entry.data, 0o600); err != nil {
		return "", false
	}
	return dst, true
}

func (s *RingStore) removeElementLocked(el *list.Element) {
	entry := el.Value.(*ringEntry)
	if !entry.spilled {
		s.usedBytes -= entry.size
	} else if entry.spillPath != "" {
		_ = os.Remove(entry.spillPath)
		s.spilled--
	}
	delete(s.items, entry.key)
	s.lru.Remove(el)
}
