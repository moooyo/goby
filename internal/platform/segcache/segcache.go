package segcache

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

// defaultFlightTimeout bounds singleflight compute duration when all callers are
// decoupled from the shared compute context via context.WithoutCancel.
const (
	defaultFlightTimeout = 2 * time.Minute
	// MaxCacheableSegmentBytes bounds whole-segment assembly and remote reads.
	MaxCacheableSegmentBytes       = 64 << 20
	maxSegmentBytes                = MaxCacheableSegmentBytes
	defaultMaxBytes          int64 = 256 << 20
	defaultMaxSpillBytes     int64 = 1 << 30 // 1 GiB default NVMe spillover budget
	defaultMaxSpillEntries         = 16384   // safety cap on spill file count
	ringShardCount                 = 64
	defaultSpillQueueSize          = 256
)

// ErrNotFound indicates the requested segment is not cached.
var ErrNotFound = errors.New("segcache: not found")

// Timeline identifies the segmentation rule in addition to the asset revision.
// Natural schedules group keyframes using the target duration, so both fields
// matter even when the same source is copied rather than transcoded.
type Timeline struct {
	GridMS  int64
	Natural bool
}

func (t Timeline) String() string {
	if t.Natural {
		return fmt.Sprintf("gop%d", t.GridMS)
	}
	return fmt.Sprintf("grid%d", t.GridMS)
}

// SegmentKey uniquely identifies an immutable CMAF init or media segment so
// sequential playback and random seeks share outputs across all users and nodes.
type SegmentKey struct {
	Timeline      Timeline
	AssetID       int64
	MediaRevision int32
	ProfileHash   string // canonical rendition ladder hash (e.g. "1080p-8m-h264-aac")
	Track         string // "video", "audio-1", "muxed"
	Index         int    // -1 for init.mp4, >=0 for segN.m4s
}

// String returns a deterministic, filesystem-safe cache key.
func (k SegmentKey) String() string {
	return fmt.Sprintf("v6_a%d_r%d_%s_%s_%s_%d", k.AssetID, k.MediaRevision, k.Timeline, k.ProfileHash, k.Track, k.Index)
}

// Store is the shared segment cache substrate (local L1 RAM ring + optional
// NVMe spill, optionally wrapped with a shared S3/MinIO L2 TieredStore in HA).
// Slices returned by Get and GetOrCompute are immutable and read-only; callers
// must not mutate their contents.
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
	SpillBytes int64
	L2Hits     int64
	L2Writes   int64
}

// Config configures a RingStore's in-memory ring and optional NVMe spillover budget.
type Config struct {
	MaxBytes        int64
	SpillDir        string
	NodeID          string // optional per-node identifier isolating spill files into <SpillDir>/<sanitizedNodeID>
	MaxSpillBytes   int64  // default 1 GiB when SpillDir != ""
	MaxSpillEntries int    // optional safety cap on spilled file count (default 16384)
}

type spillState uint8

const (
	stateInRAM spillState = iota
	stateSpilling
	stateSpilled
)

type ringEntry struct {
	key       SegmentKey
	shardIdx  int
	assetID   int64
	mediaRev  int32
	gen       uint64
	touchSeq  uint64
	data      []byte // immutable once stored in RAM; cleared once spilled
	state     spillState
	spillPath string
	size      int64
	ramEl     *list.Element // non-nil strictly while state == stateInRAM (guarded by shard.mu)
	spillEl   *list.Element // non-nil strictly while in spillLRU (guarded by store.spillMu)
}

type spillTask struct {
	key      SegmentKey
	shardIdx int
	entry    *ringEntry
	gen      uint64
	path     string
	data     []byte
}

type spillRef struct {
	key      SegmentKey
	shardIdx int
	entry    *ringEntry
	gen      uint64
	path     string
	size     int64
}

// Resident reports only completed, in-memory entries without spilling, reading
// disk, updating LRU state or contacting shared storage.
func (s *RingStore) Resident(key SegmentKey) bool {
	sh := &s.shards[ringShardIndex(key)]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e := sh.items[key]
	return e != nil && len(e.data) > 0
}

type ringShard struct {
	mu          sync.Mutex
	items       map[SegmentKey]*ringEntry
	ramLRU      *list.List // strictly stateInRAM entries; front=MRU, back=LRU
	oldestTouch atomic.Uint64
	hits        atomic.Int64
}

func (sh *ringShard) updateOldestTouchLocked() {
	back := sh.ramLRU.Back()
	if back == nil {
		sh.oldestTouch.Store(0)
		return
	}
	sh.oldestTouch.Store(back.Value.(*ringEntry).touchSeq)
}

// Shard selection is process-local. The complete SegmentKey remains the
// lookup key; persistent spill and shared L2 identities are unchanged.
var ringShardSeed = maphash.MakeSeed()

func ringShardIndex(key SegmentKey) int {
	h := maphash.String(ringShardSeed, key.ProfileHash)
	h ^= maphash.String(ringShardSeed, key.Track)
	h ^= uint64(key.AssetID)*0x9e3779b97f4a7c15 + uint64(key.Index)*0xbf58476d1ce4e5b9
	return int(h >> (64 - bits.TrailingZeros64(ringShardCount)))
}

// RingStore implements a 64-shard, zero-copy bounded LRU in-memory segment cache
// with singleflight deduplication and optional asynchronous byte-bounded local
// NVMe directory spillover.
//
// Lock hierarchy (strictly enforced to prevent deadlocks):
//
//	shard.mu -> spillMu  (never acquire shard.mu while holding spillMu)
type RingStore struct {
	maxBytes        int64
	spillDir        string
	maxSpillBytes   int64
	maxSpillEntries int

	shards [ringShardCount]ringShard

	genSeq    atomic.Uint64
	touchSeq  atomic.Uint64
	usedBytes atomic.Int64
	entries   atomic.Int64
	misses    atomic.Int64

	// Dedicated spill LRU & async spill worker (isolated from RAM LRU lists).
	spillMu        sync.Mutex
	spillLRU       *list.List
	spillBytes     int64
	spilled        int64
	spillQueueMu   sync.Mutex
	spillClosed    bool
	spillCh        chan spillTask
	spillPending   int64
	spillIdleCh    chan struct{}
	spillWorkerWG  sync.WaitGroup
	spillCloseOnce sync.Once

	flights *singleflight.Group[SegmentKey, []byte]
}

// NewRingStore creates a bounded LRU segment store with default spill limits.
// If spillDir is non-empty, orphaned *.seg files are swept on startup and evicted
// segments spill asynchronously onto local NVMe storage within MaxSpillBytes.
func NewRingStore(maxBytes int64, spillDir string) (*RingStore, error) {
	return NewRingStoreWithConfig(Config{
		MaxBytes: maxBytes,
		SpillDir: spillDir,
	})
}

// NewRingStoreWithConfig creates a 64-shard bounded LRU segment store using cfg.
func NewRingStoreWithConfig(cfg Config) (*RingStore, error) {
	maxBytes := cfg.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	maxSpillBytes := cfg.MaxSpillBytes
	if maxSpillBytes <= 0 {
		maxSpillBytes = defaultMaxSpillBytes
	}
	maxSpillEntries := cfg.MaxSpillEntries
	if maxSpillEntries <= 0 {
		maxSpillEntries = defaultMaxSpillEntries
	}
	spillDir := cfg.SpillDir
	if spillDir != "" {
		if sub := sanitizeNodeID(cfg.NodeID); sub != "" {
			spillDir = filepath.Join(spillDir, sub)
		}
		if err := os.MkdirAll(spillDir, 0o700); err != nil {
			return nil, err
		}
		if err := sweepOrphanSpillFiles(spillDir); err != nil {
			return nil, err
		}
	}

	idleCh := make(chan struct{})
	close(idleCh)
	s := &RingStore{
		maxBytes:        maxBytes,
		spillDir:        spillDir,
		maxSpillBytes:   maxSpillBytes,
		maxSpillEntries: maxSpillEntries,
		spillLRU:        list.New(),
		spillIdleCh:     idleCh,
		flights:         singleflight.New[SegmentKey, []byte](defaultFlightTimeout),
	}
	for i := range s.shards {
		s.shards[i].items = make(map[SegmentKey]*ringEntry)
		s.shards[i].ramLRU = list.New()
	}
	if spillDir != "" {
		s.spillCh = make(chan spillTask, defaultSpillQueueSize)
		s.spillWorkerWG.Add(1)
		go s.runSpillWorker()
	}
	return s, nil
}

// WaitSpills blocks until all currently queued and in-flight asynchronous NVMe
// spill writes reach idle (pending == 0) or ctx expires. Safe for concurrent
// calls alongside Put and DeletePrefix.
func (s *RingStore) WaitSpills(ctx context.Context) error {
	if s == nil || s.spillDir == "" {
		return nil
	}
	s.spillQueueMu.Lock()
	if s.spillPending == 0 {
		s.spillQueueMu.Unlock()
		return nil
	}
	ch := s.spillIdleCh
	s.spillQueueMu.Unlock()

	if ctx == nil {
		<-ch
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close drains any queued asynchronous spill tasks and stops the background
// spill worker goroutine cleanly.
func (s *RingStore) Close() error {
	if s == nil || s.spillCh == nil {
		return nil
	}
	s.spillCloseOnce.Do(func() {
		s.spillQueueMu.Lock()
		s.spillClosed = true
		close(s.spillCh)
		s.spillQueueMu.Unlock()
		s.spillWorkerWG.Wait()
	})
	return nil
}

func sanitizeNodeID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(trimmed))
	modified := false
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			sb.WriteByte(c)
		} else {
			sb.WriteByte('_')
			modified = true
		}
	}
	clean := strings.TrimLeft(sb.String(), ".")
	if clean != sb.String() {
		modified = true
	}
	if clean == "" || clean == "." || clean == ".." {
		sum := sha256.Sum256([]byte(trimmed))
		return "node-" + hex.EncodeToString(sum[:8])
	}
	if len(clean) > 64 {
		clean = clean[:64]
		modified = true
	}
	if modified {
		sum := sha256.Sum256([]byte(trimmed))
		return clean + "-" + hex.EncodeToString(sum[:4])
	}
	return clean
}

func sweepOrphanSpillFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".seg") {
			continue
		}
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
	return nil
}

// Get retrieves a cached segment from RAM (zero-copy immutable slice) or
// optional NVMe spill. Callers must treat the returned slice as read-only.
func (s *RingStore) Get(_ context.Context, key SegmentKey) ([]byte, error) {
	return s.get(key, false)
}

// GetResident reads immutable bytes in a single shard critical section. A
// failed probe is not a cache miss: normal lookup may still hit disk or L2.
func GetResident(store Store, key SegmentKey) ([]byte, bool) {
	local, ok := LocalStore(store).(interface {
		get(SegmentKey, bool) ([]byte, error)
	})
	if !ok {
		return nil, false
	}
	data, err := local.get(key, true)
	return data, err == nil
}

func (s *RingStore) get(key SegmentKey, residentOnly bool) ([]byte, error) {
	sh := &s.shards[ringShardIndex(key)]

	sh.mu.Lock()
	entry, ok := sh.items[key]
	if residentOnly && (!ok || len(entry.data) == 0) {
		sh.mu.Unlock()
		return nil, ErrNotFound
	}
	if !ok {
		sh.mu.Unlock()
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	switch entry.state {
	case stateInRAM:
		entry.touchSeq = s.touchSeq.Add(1)
		if entry.ramEl != nil {
			wasOldest := entry.ramEl == sh.ramLRU.Back()
			sh.ramLRU.MoveToFront(entry.ramEl)
			if wasOldest {
				sh.updateOldestTouchLocked()
			}
		}
		out := entry.data
		sh.mu.Unlock()
		sh.hits.Add(1)
		return out, nil
	case stateSpilling:
		// Segment bytes remain resident in memory until the async spill worker
		// finishes writing; serve the immutable slice directly with zero copy.
		if len(entry.data) == 0 {
			sh.mu.Unlock()
			s.misses.Add(1)
			return nil, ErrNotFound
		}
		out := entry.data
		sh.mu.Unlock()
		sh.hits.Add(1)
		return out, nil
	case stateSpilled:
		spillPath := entry.spillPath
		gen := entry.gen
		sh.mu.Unlock()

		raw, err := os.ReadFile(spillPath)
		if err != nil || len(raw) == 0 {
			var removePaths []string
			sh.mu.Lock()
			if cur, exists := sh.items[key]; exists && cur == entry && cur.gen == gen && cur.state == stateSpilled {
				s.removeEntryLocked(sh, cur, &removePaths)
			}
			sh.mu.Unlock()
			s.misses.Add(1)
			removeFiles(removePaths)
			return nil, ErrNotFound
		}

		s.spillMu.Lock()
		if entry.spillEl != nil {
			s.spillLRU.MoveToFront(entry.spillEl)
		}
		s.spillMu.Unlock()
		sh.hits.Add(1)
		return raw, nil
	default:
		sh.mu.Unlock()
		s.misses.Add(1)
		return nil, ErrNotFound
	}
}

// Put stores an immutable segment in the cache (copying caller bytes once on
// write) and asynchronously spills evicted RAM entries to NVMe when SpillDir is
// configured. Disk I/O never blocks Put.
func (s *RingStore) Put(_ context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return s.putOwned(key, cp)
}

// PutOwned transfers a freshly assembled, immutable segment. The caller must
// never mutate or recycle its backing array, including after an error. Keep
// the ordinary copy for overallocated buffers so LRU accounting stays exact,
// and for wrappers that may need to observe Put.
func PutOwned(ctx context.Context, store Store, key SegmentKey, data []byte) error {
	if len(data) != 0 && len(data) == cap(data) {
		switch s := store.(type) {
		case *RingStore:
			return s.putOwned(key, data)
		case *TieredStore:
			return s.putOwned(ctx, key, data, s.nextGen())
		}
	}
	return store.Put(ctx, key, data)
}

// putOwned only receives a private copy which is never returned for mutation.
func (s *RingStore) putOwned(key SegmentKey, cp []byte) error {
	size := int64(len(cp))

	shardIdx := ringShardIndex(key)
	sh := &s.shards[shardIdx]
	gen := s.genSeq.Add(1)
	touch := s.touchSeq.Add(1)

	var removePaths []string
	sh.mu.Lock()
	if old, exists := sh.items[key]; exists {
		switch old.state {
		case stateInRAM:
			s.usedBytes.Add(-old.size)
			if old.ramEl != nil {
				sh.ramLRU.MoveToFront(old.ramEl)
			} else {
				old.ramEl = sh.ramLRU.PushFront(old)
			}
		case stateSpilled:
			if old.spillPath != "" {
				removePaths = append(removePaths, old.spillPath)
			}
			s.unlinkSpillLocked(old)
			old.ramEl = sh.ramLRU.PushFront(old)
		case stateSpilling:
			// In-flight spill worker will observe gen mismatch and remove its file.
			old.ramEl = sh.ramLRU.PushFront(old)
		}
		old.gen = gen
		old.touchSeq = touch
		old.data = cp
		old.state = stateInRAM
		old.spillPath = ""
		old.size = size
		s.usedBytes.Add(size)
		sh.updateOldestTouchLocked()
	} else {
		entry := &ringEntry{
			key:      key,
			shardIdx: shardIdx,
			assetID:  key.AssetID,
			mediaRev: key.MediaRevision,
			gen:      gen,
			touchSeq: touch,
			data:     cp,
			state:    stateInRAM,
			size:     size,
		}
		entry.ramEl = sh.ramLRU.PushFront(entry)
		sh.items[key] = entry
		s.entries.Add(1)
		s.usedBytes.Add(size)
		sh.updateOldestTouchLocked()
	}
	sh.mu.Unlock()

	removeFiles(removePaths)
	s.evictToBudget(key, gen)
	return nil
}

// GetOrCompute returns a cached segment or coalesces concurrent callers onto a
// single compute invocation via singleflight deduplication with reference-counted
// waiter cancellation.
func (s *RingStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, err := s.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	return s.flights.Do(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		data, err := compute(computeCtx)
		if err == nil && len(data) > 0 {
			data = append([]byte(nil), data...)
			_ = s.putOwned(key, data)
		}
		return data, err
	})
}

// DeletePrefix removes all segments for (assetID, mediaRevision) across all 64 shards.
func (s *RingStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	var removePaths []string
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		for _, entry := range sh.items {
			if entry.assetID == assetID && entry.mediaRev == mediaRevision {
				s.removeEntryLocked(sh, entry, &removePaths)
			}
		}
		sh.mu.Unlock()
	}
	removeFiles(removePaths)
	if s.spillDir != "" {
		_ = s.WaitSpills(ctx)
	}
	return nil
}

// Stats returns a point-in-time snapshot of cache counters.
func (s *RingStore) Stats() Stats {
	s.spillMu.Lock()
	spilled := s.spilled
	spillBytes := s.spillBytes
	s.spillMu.Unlock()

	var hits int64
	for i := range s.shards {
		hits += s.shards[i].hits.Load()
	}
	return Stats{
		Hits:       hits,
		Misses:     s.misses.Load(),
		Coalesced:  s.flights.Coalesced(),
		Entries:    int(s.entries.Load()),
		UsedBytes:  s.usedBytes.Load(),
		MaxBytes:   s.maxBytes,
		SpillFiles: spilled,
		SpillBytes: spillBytes,
	}
}

// evictToBudget evicts globally oldest stateInRAM entries across the 64 shards
// until usedBytes <= maxBytes. Selecting victims scans only the 64 atomic
// oldestTouch timestamps (never touching spilled entries).
func (s *RingStore) evictToBudget(protectedKey SegmentKey, protectedGen uint64) {
	for s.usedBytes.Load() > s.maxBytes {
		victimShard := -1
		var minTouch uint64
		for i := range s.shards {
			t := s.shards[i].oldestTouch.Load()
			if t == 0 {
				continue
			}
			if victimShard < 0 || t < minTouch {
				minTouch = t
				victimShard = i
			}
		}
		if victimShard < 0 {
			return
		}

		sh := &s.shards[victimShard]
		var (
			task        spillTask
			hasTask     bool
			removePaths []string
			evictedOne  bool
		)

		sh.mu.Lock()
		if s.usedBytes.Load() > s.maxBytes {
			back := sh.ramLRU.Back()
			if back != nil {
				entry := back.Value.(*ringEntry)
				// Never evict the single entry that was just inserted if nothing else remains.
				if entry.key == protectedKey && entry.gen == protectedGen {
					if sh.ramLRU.Len() > 1 {
						back = back.Prev()
						entry = back.Value.(*ringEntry)
					} else {
						// Check if any other shard has an in-RAM entry; if not, stop.
						otherIdx := -1
						var otherMin uint64
						for i := range s.shards {
							if i == victimShard {
								continue
							}
							t := s.shards[i].oldestTouch.Load()
							if t != 0 && (otherIdx < 0 || t < otherMin) {
								otherMin = t
								otherIdx = i
							}
						}
						sh.mu.Unlock()
						if otherIdx < 0 {
							return
						}
						if !s.evictOneFromShard(otherIdx, protectedKey, protectedGen) {
							return
						}
						continue
					}
				}
				sh.ramLRU.Remove(entry.ramEl)
				entry.ramEl = nil
				sh.updateOldestTouchLocked()
				s.usedBytes.Add(-entry.size)
				evictedOne = true

				if s.spillDir != "" && entry.size <= s.maxSpillBytes {
					entry.state = stateSpilling
					task = spillTask{
						key:      entry.key,
						shardIdx: victimShard,
						entry:    entry,
						gen:      entry.gen,
						path:     s.spillFilePath(entry.key, entry.gen),
						data:     entry.data,
					}
					hasTask = true
				} else {
					entry.data = nil
					delete(sh.items, entry.key)
					s.entries.Add(-1)
				}
			}
		}
		sh.mu.Unlock()

		removeFiles(removePaths)
		if hasTask {
			if !s.enqueueSpill(task) {
				// Spill queue saturated or closed; drop entry cleanly without blocking Put.
				sh.mu.Lock()
				if cur, exists := sh.items[task.key]; exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling {
					cur.data = nil
					delete(sh.items, task.key)
					s.entries.Add(-1)
				}
				sh.mu.Unlock()
			}
		}
		if !evictedOne {
			return
		}
	}
}

func (s *RingStore) evictOneFromShard(shardIdx int, protectedKey SegmentKey, protectedGen uint64) bool {
	sh := &s.shards[shardIdx]
	var (
		task    spillTask
		hasTask bool
		evicted bool
	)
	sh.mu.Lock()
	if s.usedBytes.Load() > s.maxBytes {
		if back := sh.ramLRU.Back(); back != nil {
			entry := back.Value.(*ringEntry)
			if !(entry.key == protectedKey && entry.gen == protectedGen) {
				sh.ramLRU.Remove(entry.ramEl)
				entry.ramEl = nil
				sh.updateOldestTouchLocked()
				s.usedBytes.Add(-entry.size)
				evicted = true
				if s.spillDir != "" && entry.size <= s.maxSpillBytes {
					entry.state = stateSpilling
					task = spillTask{
						key:      entry.key,
						shardIdx: shardIdx,
						entry:    entry,
						gen:      entry.gen,
						path:     s.spillFilePath(entry.key, entry.gen),
						data:     entry.data,
					}
					hasTask = true
				} else {
					entry.data = nil
					delete(sh.items, entry.key)
					s.entries.Add(-1)
				}
			}
		}
	}
	sh.mu.Unlock()

	if hasTask {
		if !s.enqueueSpill(task) {
			sh.mu.Lock()
			if cur, exists := sh.items[task.key]; exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling {
				cur.data = nil
				delete(sh.items, task.key)
				s.entries.Add(-1)
			}
			sh.mu.Unlock()
		}
	}
	return evicted
}

func (s *RingStore) enqueueSpill(task spillTask) bool {
	s.spillQueueMu.Lock()
	if s.spillClosed || s.spillCh == nil {
		s.spillQueueMu.Unlock()
		return false
	}
	select {
	case s.spillCh <- task:
		if s.spillPending == 0 {
			s.spillIdleCh = make(chan struct{})
		}
		s.spillPending++
		s.spillQueueMu.Unlock()
		return true
	default:
		s.spillQueueMu.Unlock()
		return false
	}
}

func (s *RingStore) runSpillWorker() {
	defer s.spillWorkerWG.Done()
	for task := range s.spillCh {
		s.processSpillTask(task)
		s.spillQueueMu.Lock()
		s.spillPending--
		if s.spillPending == 0 {
			close(s.spillIdleCh)
		}
		s.spillQueueMu.Unlock()
	}
}

func (s *RingStore) processSpillTask(task spillTask) {
	sh := &s.shards[task.shardIdx]

	// Fast skip before disk write if entry was already deleted or overwritten.
	sh.mu.Lock()
	cur, exists := sh.items[task.key]
	stillPending := exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling
	sh.mu.Unlock()
	if !stillPending {
		return
	}

	writeErr := os.WriteFile(task.path, task.data, 0o600)

	var (
		removePaths []string
		evictedRefs []spillRef
	)

	sh.mu.Lock()
	cur, exists = sh.items[task.key]
	stillValid := exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling

	switch {
	case writeErr != nil:
		removePaths = append(removePaths, task.path)
		if stillValid {
			task.entry.data = nil
			delete(sh.items, task.key)
			s.entries.Add(-1)
		}
	case !stillValid:
		removePaths = append(removePaths, task.path)
	case task.entry.size > s.maxSpillBytes:
		removePaths = append(removePaths, task.path)
		task.entry.data = nil
		delete(sh.items, task.key)
		s.entries.Add(-1)
	default:
		task.entry.data = nil
		task.entry.state = stateSpilled
		task.entry.spillPath = task.path

		// Lock hierarchy: shard.mu -> spillMu.
		s.spillMu.Lock()
		ref := spillRef{
			key:      task.key,
			shardIdx: task.shardIdx,
			entry:    task.entry,
			gen:      task.gen,
			path:     task.path,
			size:     task.entry.size,
		}
		el := s.spillLRU.PushFront(ref)
		task.entry.spillEl = el
		s.spilled++
		s.spillBytes += task.entry.size

		for s.spillBytes > s.maxSpillBytes || s.spilled > int64(s.maxSpillEntries) {
			back := s.spillLRU.Back()
			if back == nil || back == el {
				break
			}
			vRef := back.Value.(spillRef)
			s.spillLRU.Remove(back)
			if vRef.entry.spillEl == back {
				vRef.entry.spillEl = nil
			}
			s.spilled--
			s.spillBytes -= vRef.size
			evictedRefs = append(evictedRefs, vRef)
		}
		s.spillMu.Unlock()
	}
	sh.mu.Unlock()

	for _, ev := range evictedRefs {
		evShard := &s.shards[ev.shardIdx]
		evShard.mu.Lock()
		if evCur, ok := evShard.items[ev.key]; ok && evCur == ev.entry && evCur.gen == ev.gen && evCur.state == stateSpilled {
			delete(evShard.items, ev.key)
			s.entries.Add(-1)
		}
		evShard.mu.Unlock()
		removePaths = append(removePaths, ev.path)
	}

	removeFiles(removePaths)
}

func (s *RingStore) unlinkSpillLocked(entry *ringEntry) {
	s.spillMu.Lock()
	if entry.spillEl != nil {
		s.spillLRU.Remove(entry.spillEl)
		entry.spillEl = nil
		s.spilled--
		s.spillBytes -= entry.size
	}
	s.spillMu.Unlock()
}

func (s *RingStore) spillFilePath(key SegmentKey, gen uint64) string {
	sum := sha256.Sum256([]byte(key.String()))
	name := fmt.Sprintf("%s_%d.seg", hex.EncodeToString(sum[:16]), gen)
	return filepath.Join(s.spillDir, name)
}

func (s *RingStore) removeEntryLocked(sh *ringShard, entry *ringEntry, removePaths *[]string) {
	switch entry.state {
	case stateInRAM:
		if entry.ramEl != nil {
			sh.ramLRU.Remove(entry.ramEl)
			entry.ramEl = nil
			sh.updateOldestTouchLocked()
		}
		s.usedBytes.Add(-entry.size)
	case stateSpilled:
		if entry.spillPath != "" {
			*removePaths = append(*removePaths, entry.spillPath)
		}
		s.unlinkSpillLocked(entry)
	case stateSpilling:
		// In-flight spill worker will observe entry removal and delete its file.
	}
	entry.data = nil
	delete(sh.items, entry.key)
	s.entries.Add(-1)
}

func removeFiles(paths []string) {
	for _, p := range paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}
