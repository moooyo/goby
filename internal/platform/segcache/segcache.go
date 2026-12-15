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
	"strconv"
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
	MaxCacheableSegmentBytes        = 64 << 20
	maxSegmentBytes                 = MaxCacheableSegmentBytes
	defaultMaxBytes           int64 = 256 << 20
	defaultMaxSpillBytes      int64 = 1 << 30 // 1 GiB default NVMe spillover budget
	defaultMaxSpillEntries          = 16384   // safety cap on spill file count
	defaultMaxSpillQueueBytes int64 = 64 << 20
	ringShardCount                  = 64
	defaultSpillQueueSize           = 256
	cacheLinePad                    = 128

	defaultPrefixDeleteEntries   = 1024
	defaultPrefixDeleteRetention = 3 * time.Minute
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

var (
	_ Store         = (*RingStore)(nil)
	_ SegmentOpener = (*RingStore)(nil)
	_ ArenaPutter   = (*RingStore)(nil)
)

type ringEntry struct {
	key        SegmentKey
	shardIdx   int
	assetID    int64
	mediaRev   int32
	gen        uint64
	touchSeq   uint64
	data       []byte      // immutable once stored in RAM; cleared once spilled
	arenaSlice *arenaSlice // non-nil when backed by shared zero-copy ArenaFile
	state      spillState
	spillPath  string
	size       int64
	ramPrev    *ringEntry // intrusive RAM LRU links (guarded by shard.mu)
	ramNext    *ringEntry
	inRAM      bool
	spillEl    *list.Element // non-nil strictly while in spillLRU (guarded by store.spillMu)
}

func (e *ringEntry) hasRAMPayload() bool {
	return len(e.data) > 0 || (e.arenaSlice != nil && e.size > 0)
}

type spillTask struct {
	key        SegmentKey
	prefix     prefixKey
	shardIdx   int
	entry      *ringEntry
	gen        uint64
	path       string
	data       []byte
	arenaSlice *arenaSlice
	size       int64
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
	return e != nil && e.hasRAMPayload()
}

type ringShard struct {
	mu          sync.Mutex
	items       map[SegmentKey]*ringEntry
	ramHead     *ringEntry // strictly stateInRAM entries; head=MRU, tail=LRU
	ramTail     *ringEntry
	oldestTouch atomic.Uint64
	hits        atomic.Int64
	_           [80]byte // pad ringShard to 128B (covers 64B x86 & 128B arm64 cache lines)
}

func (sh *ringShard) updateOldestTouchLocked() {
	if sh.ramTail == nil {
		sh.oldestTouch.Store(0)
		return
	}
	sh.oldestTouch.Store(sh.ramTail.touchSeq)
}

func (sh *ringShard) pushFrontRAMLocked(e *ringEntry) {
	e.ramPrev = nil
	e.ramNext = sh.ramHead
	if sh.ramHead != nil {
		sh.ramHead.ramPrev = e
	} else {
		sh.ramTail = e
	}
	sh.ramHead = e
	e.inRAM = true
}

func (sh *ringShard) removeRAMLocked(e *ringEntry) {
	if !e.inRAM {
		return
	}
	if e.ramPrev != nil {
		e.ramPrev.ramNext = e.ramNext
	} else {
		sh.ramHead = e.ramNext
	}
	if e.ramNext != nil {
		e.ramNext.ramPrev = e.ramPrev
	} else {
		sh.ramTail = e.ramPrev
	}
	e.ramPrev = nil
	e.ramNext = nil
	e.inRAM = false
}

func (sh *ringShard) moveToFrontRAMLocked(e *ringEntry) {
	if !e.inRAM {
		sh.pushFrontRAMLocked(e)
		return
	}
	if sh.ramHead == e {
		return
	}
	if e.ramPrev != nil {
		e.ramPrev.ramNext = e.ramNext
	}
	if e.ramNext != nil {
		e.ramNext.ramPrev = e.ramPrev
	} else {
		sh.ramTail = e.ramPrev
	}
	e.ramPrev = nil
	e.ramNext = sh.ramHead
	if sh.ramHead != nil {
		sh.ramHead.ramPrev = e
	}
	sh.ramHead = e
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
//	shard.mu     -> spillMu (leaf)
//	shard.mu     -> delMu   (leaf)
//	spillQueueMu -> delMu   (leaf)
//
// Never acquire shard.mu while holding spillMu, delMu, or spillQueueMu.
type RingStore struct {
	maxBytes           int64
	spillDir           string
	maxSpillBytes      int64
	maxSpillEntries    int
	maxSpillQueueBytes int64

	shards [ringShardCount]ringShard

	// touchSeq sits on its own cache line: Put advances it by 2 (even), while
	// Get reads it via a pure shared Load and tags hits with (cur | 1) (odd),
	// avoiding global atomic RMW bouncing on parallel read hits.
	touchSeq atomic.Uint64
	_        [cacheLinePad]byte

	genSeq atomic.Uint64
	_      [cacheLinePad]byte

	usedBytes atomic.Int64
	_         [cacheLinePad]byte

	entries atomic.Int64
	misses  atomic.Int64
	closed  atomic.Bool

	// Bounded prefix invalidation tombstones preventing concurrent computes/puts
	// from resurrecting entries removed by DeletePrefix. latestDeleteGen lets
	// Put bypass delMu completely whenever gen > latestDeleteGen.
	latestDeleteGen atomic.Uint64
	delMu           sync.Mutex
	prefixDeletes   prefixDeleteTracker

	// Dedicated spill LRU & async spill worker (isolated from RAM LRU lists).
	spillMu            sync.Mutex
	spillLRU           *list.List
	spillBytes         int64
	spilled            int64
	spillQueueMu       sync.Mutex
	spillClosed        bool
	spillCh            chan spillTask
	spillPending       int64
	spillQueuedBytes   int64
	spillIdleCh        chan struct{}
	spillPrefixPending map[prefixKey]int
	spillPrefixWaiters map[prefixKey]chan struct{}
	spillWorkerWG      sync.WaitGroup
	closeOnce          sync.Once

	flights *singleflight.Group[flightKey, []byte]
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
	maxSpillQueueBytes := defaultMaxSpillQueueBytes
	if maxBytes < defaultMaxSpillQueueBytes/2 {
		maxSpillQueueBytes = maxBytes * 2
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
		maxBytes:           maxBytes,
		spillDir:           spillDir,
		maxSpillBytes:      maxSpillBytes,
		maxSpillEntries:    maxSpillEntries,
		maxSpillQueueBytes: maxSpillQueueBytes,
		prefixDeletes:      newPrefixDeleteTracker(defaultPrefixDeleteEntries, defaultPrefixDeleteRetention),
		spillLRU:           list.New(),
		spillIdleCh:        idleCh,
		spillPrefixPending: make(map[prefixKey]int),
		spillPrefixWaiters: make(map[prefixKey]chan struct{}),
		flights:            singleflight.New[flightKey, []byte](defaultFlightTimeout),
	}
	for i := range s.shards {
		s.shards[i].items = make(map[SegmentKey]*ringEntry)
	}
	if spillDir != "" {
		s.spillCh = make(chan spillTask, defaultSpillQueueSize)
		s.spillWorkerWG.Add(1)
		go s.runSpillWorker()
	}
	return s, nil
}

func (s *RingStore) nextGen() uint64 {
	return s.genSeq.Add(1)
}

func (s *RingStore) recordDeletePrefix(pk prefixKey) uint64 {
	now := time.Now()
	s.delMu.Lock()
	delGen := s.genSeq.Add(1)
	s.prefixDeletes.record(pk, delGen, now)
	s.latestDeleteGen.Store(delGen)
	s.delMu.Unlock()
	return delGen
}

func (s *RingStore) isPrefixDeleted(pk prefixKey, opGen uint64) bool {
	if opGen > s.latestDeleteGen.Load() {
		return false
	}
	s.delMu.Lock()
	deleted := s.prefixDeletes.isDeleted(pk, opGen)
	s.delMu.Unlock()
	return deleted
}

func (s *RingStore) prefixDeleteGen(pk prefixKey) uint64 {
	if s.latestDeleteGen.Load() == 0 {
		return 0
	}
	s.delMu.Lock()
	g := s.prefixDeletes.deleteGen(pk)
	s.delMu.Unlock()
	return g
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

func (s *RingStore) waitPrefixSpills(ctx context.Context, pk prefixKey) error {
	if s == nil || s.spillDir == "" {
		return nil
	}
	s.spillQueueMu.Lock()
	if s.spillPrefixPending[pk] == 0 {
		s.spillQueueMu.Unlock()
		return nil
	}
	ch, ok := s.spillPrefixWaiters[pk]
	if !ok {
		ch = make(chan struct{})
		s.spillPrefixWaiters[pk] = ch
	}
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

// Close stops the background spill worker cleanly, releases all cached in-RAM
// buffers, and removes ephemeral spill files owned by this store.
func (s *RingStore) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		if s.spillCh != nil {
			s.spillQueueMu.Lock()
			s.spillClosed = true
			close(s.spillCh)
			s.spillQueueMu.Unlock()
			s.spillWorkerWG.Wait()
		}

		var (
			removePaths   []string
			releaseSlices []arenaSliceRelease
		)
		for i := range s.shards {
			sh := &s.shards[i]
			sh.mu.Lock()
			for _, entry := range sh.items {
				if entry.state == stateSpilled {
					if entry.spillPath != "" {
						removePaths = append(removePaths, entry.spillPath)
					}
					s.unlinkSpillLocked(entry)
				}
				if entry.arenaSlice != nil {
					releaseSlices = append(releaseSlices, arenaSliceRelease{slice: entry.arenaSlice, punch: false})
					entry.arenaSlice = nil
				}
				entry.data = nil
				entry.ramPrev = nil
				entry.ramNext = nil
				entry.inRAM = false
			}
			sh.items = make(map[SegmentKey]*ringEntry)
			sh.ramHead = nil
			sh.ramTail = nil
			sh.oldestTouch.Store(0)
			sh.mu.Unlock()
		}

		s.usedBytes.Store(0)
		s.entries.Store(0)

		s.delMu.Lock()
		s.prefixDeletes.reset()
		s.latestDeleteGen.Store(0)
		s.delMu.Unlock()

		releaseArenaSlices(releaseSlices)
		removeFiles(removePaths)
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

// LocalStore returns the underlying local Store (identity in single-node mode).
func LocalStore(store Store) Store { return store }

// Resident reports whether key is currently resident in local RAM or NVMe spill.
func Resident(store Store, key SegmentKey) bool {
	if s, ok := store.(interface{ Resident(SegmentKey) bool }); ok {
		return s.Resident(key)
	}
	return false
}

// GetResident reads immutable bytes in a single shard critical section. A
// failed probe is not a cache miss: normal lookup may still hit disk spill.
func GetResident(store Store, key SegmentKey) ([]byte, bool) {
	local, ok := store.(*RingStore)
	if !ok {
		return nil, false
	}
	data, err := local.get(key, true)
	return data, err == nil
}

// OpenSegment opens a cached segment as a zero-copy SegmentHandle without
// copying Arena-backed or NVMe-spilled segment bytes into the Go heap.
// Callers must call handle.Close() when done.
func (s *RingStore) OpenSegment(_ context.Context, key SegmentKey) (*SegmentHandle, error) {
	sh := &s.shards[ringShardIndex(key)]

	sh.mu.Lock()
	entry, ok := sh.items[key]
	if !ok {
		sh.mu.Unlock()
		s.misses.Add(1)
		return nil, ErrNotFound
	}
	switch entry.state {
	case stateInRAM:
		touch := s.touchSeq.Load() | 1
		if entry.touchSeq != touch {
			entry.touchSeq = touch
		}
		if entry.inRAM {
			wasOldest := entry == sh.ramTail
			if sh.ramHead != entry {
				sh.moveToFrontRAMLocked(entry)
			}
			if wasOldest {
				sh.updateOldestTouchLocked()
			}
		}
		if entry.arenaSlice != nil {
			sl := entry.arenaSlice
			if !sl.acquireReader() {
				sh.mu.Unlock()
				s.misses.Add(1)
				return nil, ErrNotFound
			}
			sh.hits.Store(sh.hits.Load() + 1)
			sh.mu.Unlock()
			return &SegmentHandle{arena: sl.arena, slice: sl, offset: sl.offset, length: sl.length}, nil
		}
		out := entry.data
		sh.hits.Store(sh.hits.Load() + 1)
		sh.mu.Unlock()
		return NewBytesHandle(out), nil
	case stateSpilling:
		if entry.arenaSlice != nil {
			sl := entry.arenaSlice
			if !sl.acquireReader() {
				sh.mu.Unlock()
				s.misses.Add(1)
				return nil, ErrNotFound
			}
			sh.hits.Store(sh.hits.Load() + 1)
			sh.mu.Unlock()
			return &SegmentHandle{arena: sl.arena, slice: sl, offset: sl.offset, length: sl.length}, nil
		}
		if len(entry.data) == 0 {
			sh.mu.Unlock()
			s.misses.Add(1)
			return nil, ErrNotFound
		}
		out := entry.data
		sh.hits.Store(sh.hits.Load() + 1)
		sh.mu.Unlock()
		return NewBytesHandle(out), nil
	case stateSpilled:
		spillPath := entry.spillPath
		gen := entry.gen
		sh.mu.Unlock()

		f, err := os.Open(spillPath)
		var size int64
		if err == nil {
			if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
				size = info.Size()
			} else {
				_ = f.Close()
				f = nil
				err = ErrNotFound
			}
		}
		if err != nil || f == nil {
			var (
				removePaths   []string
				releaseSlices []arenaSliceRelease
			)
			sh.mu.Lock()
			if cur, exists := sh.items[key]; exists && cur == entry && cur.gen == gen && cur.state == stateSpilled {
				s.removeEntryLocked(sh, cur, &removePaths, &releaseSlices)
			}
			sh.mu.Unlock()
			s.misses.Add(1)
			releaseArenaSlices(releaseSlices)
			removeFiles(removePaths)
			return nil, ErrNotFound
		}

		s.spillMu.Lock()
		if entry.spillEl != nil {
			s.spillLRU.MoveToFront(entry.spillEl)
		}
		s.spillMu.Unlock()
		sh.hits.Add(1)
		return &SegmentHandle{file: f, offset: 0, length: size}, nil
	default:
		sh.mu.Unlock()
		s.misses.Add(1)
		return nil, ErrNotFound
	}
}

func (s *RingStore) get(key SegmentKey, residentOnly bool) ([]byte, error) {
	sh := &s.shards[ringShardIndex(key)]

	sh.mu.Lock()
	entry, ok := sh.items[key]
	if residentOnly && (!ok || !entry.hasRAMPayload()) {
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
		touch := s.touchSeq.Load() | 1
		if entry.touchSeq != touch {
			entry.touchSeq = touch
		}
		if entry.inRAM {
			wasOldest := entry == sh.ramTail
			if sh.ramHead != entry {
				sh.moveToFrontRAMLocked(entry)
			}
			if wasOldest {
				sh.updateOldestTouchLocked()
			}
		}
		if entry.arenaSlice != nil {
			sl := entry.arenaSlice
			if !sl.acquireReader() {
				sh.mu.Unlock()
				if !residentOnly {
					s.misses.Add(1)
				}
				return nil, ErrNotFound
			}
			sh.hits.Store(sh.hits.Load() + 1)
			sh.mu.Unlock()
			defer sl.releaseReader()
			raw, rerr := sl.arena.ReadRange(sl.offset, sl.length)
			if rerr != nil {
				return nil, ErrNotFound
			}
			return raw, nil
		}
		out := entry.data
		sh.hits.Store(sh.hits.Load() + 1)
		sh.mu.Unlock()
		return out, nil
	case stateSpilling:
		// Segment bytes remain resident in memory until the async spill worker
		// finishes writing; serve the immutable slice or arena range directly.
		if entry.arenaSlice != nil {
			sl := entry.arenaSlice
			if !sl.acquireReader() {
				sh.mu.Unlock()
				if !residentOnly {
					s.misses.Add(1)
				}
				return nil, ErrNotFound
			}
			sh.hits.Store(sh.hits.Load() + 1)
			sh.mu.Unlock()
			defer sl.releaseReader()
			raw, rerr := sl.arena.ReadRange(sl.offset, sl.length)
			if rerr != nil {
				return nil, ErrNotFound
			}
			return raw, nil
		}
		if len(entry.data) == 0 {
			sh.mu.Unlock()
			s.misses.Add(1)
			return nil, ErrNotFound
		}
		out := entry.data
		sh.hits.Store(sh.hits.Load() + 1)
		sh.mu.Unlock()
		return out, nil
	case stateSpilled:
		spillPath := entry.spillPath
		gen := entry.gen
		sh.mu.Unlock()

		raw, err := os.ReadFile(spillPath)
		if err != nil || len(raw) == 0 {
			var (
				removePaths   []string
				releaseSlices []arenaSliceRelease
			)
			sh.mu.Lock()
			if cur, exists := sh.items[key]; exists && cur == entry && cur.gen == gen && cur.state == stateSpilled {
				s.removeEntryLocked(sh, cur, &removePaths, &releaseSlices)
			}
			sh.mu.Unlock()
			s.misses.Add(1)
			releaseArenaSlices(releaseSlices)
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
	if s.closed.Load() {
		return nil
	}
	gen := s.genSeq.Add(1)
	if int64(len(data)) > s.maxBytes || int64(len(data)) > maxSegmentBytes {
		s.removeExistingForOversized(key, gen)
		return nil
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	return s.putOwnedGen(key, cp, gen)
}

// PutOwned transfers a freshly assembled, immutable segment. The caller must
// never mutate or recycle its backing array, including after an error. Keep
// the ordinary copy for overallocated buffers so LRU accounting stays exact,
// and for wrappers that may need to observe Put.
func PutOwned(ctx context.Context, store Store, key SegmentKey, data []byte) error {
	if len(data) != 0 && len(data) == cap(data) {
		if s, ok := store.(*RingStore); ok {
			return s.putOwned(key, data)
		}
	}
	return store.Put(ctx, key, data)
}

// StackConfig configures the single-node local segment cache (memory ring +
// optional local NVMe disk spill directory).
type StackConfig struct {
	Base     Store
	MaxBytes int64
	SpillDir string
}

// Stack owns the local segment cache store and its lifecycle.
type Stack struct {
	Store     Store
	RingStore *RingStore
}

// BuildStack constructs the local memory ring + optional NVMe spill segment cache.
func BuildStack(cfg StackConfig) (*Stack, error) {
	if cfg.Base != nil {
		ring, _ := cfg.Base.(*RingStore)
		return &Stack{Store: cfg.Base, RingStore: ring}, nil
	}
	ring, err := NewRingStore(cfg.MaxBytes, cfg.SpillDir)
	if err != nil {
		return nil, err
	}
	return &Stack{Store: ring, RingStore: ring}, nil
}

// Close releases resources owned by the segment cache stack.
func (s *Stack) Close(_ context.Context) error {
	if s == nil || s.RingStore == nil {
		return nil
	}
	return s.RingStore.Close()
}

// PutArenaSegment registers a zero-copy byte range [offset, offset+length)
// backed by arena directly into the cache without allocating or copying segment
// bytes into the Go heap. It acquires a reference on arena, accounts length
// against MaxBytes, and releases arena upon eviction, overwrite, invalidation,
// or Close.
func (s *RingStore) PutArenaSegment(_ context.Context, key SegmentKey, arena *ArenaFile, offset, length int64) error {
	if arena == nil || offset < 0 || length <= 0 {
		return errors.New("segcache: invalid arena segment")
	}
	if s.closed.Load() {
		return nil
	}
	gen := s.genSeq.Add(1)
	if length > s.maxBytes || length > maxSegmentBytes {
		s.removeExistingForOversized(key, gen)
		return nil
	}
	if !arena.Acquire() {
		return os.ErrClosed
	}

	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	shardIdx := ringShardIndex(key)
	sh := &s.shards[shardIdx]
	touch := s.touchSeq.Add(2)
	newSlice := &arenaSlice{arena: arena, offset: offset, length: length}

	var (
		removePaths   []string
		releaseSlices []arenaSliceRelease
	)
	sh.mu.Lock()
	if s.closed.Load() || s.isPrefixDeleted(pk, gen) {
		sh.mu.Unlock()
		_ = arena.Release()
		return nil
	}
	if old, exists := sh.items[key]; exists {
		if old.gen > gen {
			sh.mu.Unlock()
			_ = arena.Release()
			return nil
		}
		switch old.state {
		case stateInRAM:
			s.usedBytes.Add(-old.size)
			sh.moveToFrontRAMLocked(old)
		case stateSpilled:
			if old.spillPath != "" {
				removePaths = append(removePaths, old.spillPath)
			}
			s.unlinkSpillLocked(old)
			sh.pushFrontRAMLocked(old)
		case stateSpilling:
			// In-flight spill worker will observe gen mismatch and remove its file.
			sh.pushFrontRAMLocked(old)
		}
		if old.arenaSlice != nil {
			punch := !slicesOverlap(old.arenaSlice, arena, offset, length)
			releaseSlices = append(releaseSlices, arenaSliceRelease{slice: old.arenaSlice, punch: punch})
		}
		old.gen = gen
		old.touchSeq = touch
		old.data = nil
		old.arenaSlice = newSlice
		old.state = stateInRAM
		old.spillPath = ""
		old.size = length
		s.usedBytes.Add(length)
		sh.updateOldestTouchLocked()
	} else {
		entry := &ringEntry{
			key:        key,
			shardIdx:   shardIdx,
			assetID:    key.AssetID,
			mediaRev:   key.MediaRevision,
			gen:        gen,
			touchSeq:   touch,
			arenaSlice: newSlice,
			state:      stateInRAM,
			size:       length,
		}
		sh.pushFrontRAMLocked(entry)
		sh.items[key] = entry
		s.entries.Add(1)
		s.usedBytes.Add(length)
		sh.updateOldestTouchLocked()
	}
	sh.mu.Unlock()

	releaseArenaSlices(releaseSlices)
	removeFiles(removePaths)
	s.evictToBudget(key, gen)
	return nil
}

func (s *RingStore) removeExistingForOversized(key SegmentKey, gen uint64) {
	sh := &s.shards[ringShardIndex(key)]
	var (
		removePaths   []string
		releaseSlices []arenaSliceRelease
	)
	sh.mu.Lock()
	if old, exists := sh.items[key]; exists && old.gen < gen {
		s.removeEntryLocked(sh, old, &removePaths, &releaseSlices)
	}
	sh.mu.Unlock()
	releaseArenaSlices(releaseSlices)
	removeFiles(removePaths)
}

// putOwned only receives a private copy which is never returned for mutation.
func (s *RingStore) putOwned(key SegmentKey, cp []byte) error {
	return s.putOwnedGen(key, cp, s.genSeq.Add(1))
}

func (s *RingStore) putOwnedIfExactOrCopyGen(key SegmentKey, data []byte, gen uint64) error {
	if len(data) == 0 || s.closed.Load() {
		return nil
	}
	if int64(len(data)) > s.maxBytes || int64(len(data)) > maxSegmentBytes {
		s.removeExistingForOversized(key, gen)
		return nil
	}
	if len(data) != cap(data) {
		cp := make([]byte, len(data))
		copy(cp, data)
		data = cp
	}
	return s.putOwnedGen(key, data, gen)
}

func (s *RingStore) putOwnedGen(key SegmentKey, cp []byte, gen uint64) error {
	if len(cp) == 0 || s.closed.Load() {
		return nil
	}
	size := int64(len(cp))
	if size > s.maxBytes || size > maxSegmentBytes {
		s.removeExistingForOversized(key, gen)
		return nil
	}
	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}

	shardIdx := ringShardIndex(key)
	sh := &s.shards[shardIdx]
	touch := s.touchSeq.Add(2)

	var (
		removePaths   []string
		releaseSlices []arenaSliceRelease
	)
	sh.mu.Lock()
	if s.closed.Load() || s.isPrefixDeleted(pk, gen) {
		sh.mu.Unlock()
		return nil
	}
	if old, exists := sh.items[key]; exists {
		if old.gen > gen {
			sh.mu.Unlock()
			return nil
		}
		switch old.state {
		case stateInRAM:
			s.usedBytes.Add(-old.size)
			sh.moveToFrontRAMLocked(old)
		case stateSpilled:
			if old.spillPath != "" {
				removePaths = append(removePaths, old.spillPath)
			}
			s.unlinkSpillLocked(old)
			sh.pushFrontRAMLocked(old)
		case stateSpilling:
			// In-flight spill worker will observe gen mismatch and remove its file.
			sh.pushFrontRAMLocked(old)
		}
		if old.arenaSlice != nil {
			releaseSlices = append(releaseSlices, arenaSliceRelease{slice: old.arenaSlice, punch: true})
			old.arenaSlice = nil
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
		sh.pushFrontRAMLocked(entry)
		sh.items[key] = entry
		s.entries.Add(1)
		s.usedBytes.Add(size)
		sh.updateOldestTouchLocked()
	}
	sh.mu.Unlock()

	releaseArenaSlices(releaseSlices)
	removeFiles(removePaths)
	s.evictToBudget(key, gen)
	return nil
}

// GetOrCompute returns a cached segment or coalesces concurrent callers onto a
// single compute invocation via singleflight deduplication with reference-counted
// waiter cancellation.
func (s *RingStore) GetOrCompute(ctx context.Context, key SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	return s.getOrCompute(ctx, key, false, compute)
}

func (s *RingStore) getOrCompute(ctx context.Context, key SegmentKey, computeReturnsOwned bool, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	if data, err := s.Get(ctx, key); err == nil {
		return data, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	pk := prefixKey{assetID: key.AssetID, mediaRevision: key.MediaRevision}
	delGen := s.prefixDeleteGen(pk)
	return s.flights.Do(ctx, flightKey{key: key, delGen: delGen}, func(computeCtx context.Context) ([]byte, error) {
		if data, err := s.Get(computeCtx, key); err == nil {
			return data, nil
		}
		flightGen := s.genSeq.Add(1)
		data, err := compute(computeCtx)
		if err == nil && len(data) > 0 {
			if !computeReturnsOwned || len(data) != cap(data) {
				cp := make([]byte, len(data))
				copy(cp, data)
				data = cp
			}
			_ = s.putOwnedGen(key, data, flightGen)
		}
		return data, err
	})
}

// DeletePrefix removes all segments for (assetID, mediaRevision) across all 64
// shards inserted before this invalidation and waits only for in-flight spills
// belonging to the deleted prefix.
func (s *RingStore) DeletePrefix(ctx context.Context, assetID int64, mediaRevision int32) error {
	pk := prefixKey{assetID: assetID, mediaRevision: mediaRevision}
	delGen := s.recordDeletePrefix(pk)

	var (
		removePaths   []string
		releaseSlices []arenaSliceRelease
	)
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.Lock()
		for _, entry := range sh.items {
			if entry.assetID == assetID && entry.mediaRev == mediaRevision && entry.gen < delGen {
				s.removeEntryLocked(sh, entry, &removePaths, &releaseSlices)
			}
		}
		sh.mu.Unlock()
	}
	releaseArenaSlices(releaseSlices)
	removeFiles(removePaths)
	if s.spillDir != "" {
		return s.waitPrefixSpills(ctx, pk)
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
	const maxConsecutiveMisses = ringShardCount * 4
	consecutiveMisses := 0

	for s.usedBytes.Load() > s.maxBytes {
		victimShard := -1
		var (
			skipMask    uint64
			firstVictim = -1
			locked      bool
		)
		for attempt := 0; attempt < 4; attempt++ {
			cand := -1
			var minTouch uint64
			for i := range s.shards {
				if skipMask&(uint64(1)<<uint(i)) != 0 {
					continue
				}
				t := s.shards[i].oldestTouch.Load()
				if t == 0 {
					continue
				}
				if cand < 0 || t < minTouch {
					minTouch = t
					cand = i
				}
			}
			if cand < 0 {
				break
			}
			if firstVictim < 0 {
				firstVictim = cand
			}
			if s.shards[cand].mu.TryLock() {
				victimShard = cand
				locked = true
				break
			}
			skipMask |= uint64(1) << uint(cand)
		}
		if !locked {
			if firstVictim < 0 {
				return
			}
			victimShard = firstVictim
			s.shards[victimShard].mu.Lock()
		}

		sh := &s.shards[victimShard]
		var (
			task          spillTask
			hasTask       bool
			evictedOne    bool
			releaseSlices []arenaSliceRelease
		)

		if s.usedBytes.Load() > s.maxBytes {
			entry := sh.ramTail
			if entry != nil {
				// Never evict the single entry that was just inserted if other entries remain.
				if entry.key == protectedKey && entry.gen == protectedGen {
					if entry.ramPrev != nil {
						entry = entry.ramPrev
					} else {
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
						if s.evictOneFromShard(otherIdx, protectedKey, protectedGen) {
							consecutiveMisses = 0
						} else {
							consecutiveMisses++
							if consecutiveMisses >= maxConsecutiveMisses {
								return
							}
						}
						continue
					}
				}
				sh.removeRAMLocked(entry)
				sh.updateOldestTouchLocked()
				s.usedBytes.Add(-entry.size)
				evictedOne = true

				canSpill := s.spillDir != "" && entry.size <= s.maxSpillBytes && !s.closed.Load()
				var taskSlice *arenaSlice
				if canSpill && entry.arenaSlice != nil {
					if entry.arenaSlice.acquireReader() {
						taskSlice = entry.arenaSlice
					} else {
						canSpill = false
					}
				}
				if canSpill {
					entry.state = stateSpilling
					task = spillTask{
						key:        entry.key,
						prefix:     prefixKey{assetID: entry.assetID, mediaRevision: entry.mediaRev},
						shardIdx:   victimShard,
						entry:      entry,
						gen:        entry.gen,
						data:       entry.data,
						arenaSlice: taskSlice,
						size:       entry.size,
					}
					hasTask = true
				} else {
					if entry.arenaSlice != nil {
						releaseSlices = append(releaseSlices, arenaSliceRelease{slice: entry.arenaSlice, punch: true})
						entry.arenaSlice = nil
					}
					entry.data = nil
					delete(sh.items, entry.key)
					s.entries.Add(-1)
				}
			}
		}
		sh.mu.Unlock()
		releaseArenaSlices(releaseSlices)

		if hasTask {
			task.path = s.spillFilePath(task.key, task.gen)
			if !s.enqueueSpill(task) {
				if task.arenaSlice != nil {
					_ = task.arenaSlice.releaseReader()
					task.arenaSlice = nil
				}
				// Spill queue saturated, byte-capped, closed, or prefix deleted: drop cleanly.
				var dropSlices []arenaSliceRelease
				sh.mu.Lock()
				if cur, exists := sh.items[task.key]; exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling {
					if cur.arenaSlice != nil {
						dropSlices = append(dropSlices, arenaSliceRelease{slice: cur.arenaSlice, punch: true})
						cur.arenaSlice = nil
					}
					cur.data = nil
					delete(sh.items, task.key)
					s.entries.Add(-1)
				}
				sh.mu.Unlock()
				releaseArenaSlices(dropSlices)
			}
		}
		if evictedOne {
			consecutiveMisses = 0
		} else {
			consecutiveMisses++
			if consecutiveMisses >= maxConsecutiveMisses {
				return
			}
		}
	}
}

func (s *RingStore) evictOneFromShard(shardIdx int, protectedKey SegmentKey, protectedGen uint64) bool {
	sh := &s.shards[shardIdx]
	var (
		task          spillTask
		hasTask       bool
		evicted       bool
		releaseSlices []arenaSliceRelease
	)
	sh.mu.Lock()
	if s.usedBytes.Load() > s.maxBytes {
		if entry := sh.ramTail; entry != nil {
			if entry.key == protectedKey && entry.gen == protectedGen {
				entry = entry.ramPrev
			}
			if entry != nil {
				sh.removeRAMLocked(entry)
				sh.updateOldestTouchLocked()
				s.usedBytes.Add(-entry.size)
				evicted = true
				canSpill := s.spillDir != "" && entry.size <= s.maxSpillBytes && !s.closed.Load()
				var taskSlice *arenaSlice
				if canSpill && entry.arenaSlice != nil {
					if entry.arenaSlice.acquireReader() {
						taskSlice = entry.arenaSlice
					} else {
						canSpill = false
					}
				}
				if canSpill {
					entry.state = stateSpilling
					task = spillTask{
						key:        entry.key,
						prefix:     prefixKey{assetID: entry.assetID, mediaRevision: entry.mediaRev},
						shardIdx:   shardIdx,
						entry:      entry,
						gen:        entry.gen,
						data:       entry.data,
						arenaSlice: taskSlice,
						size:       entry.size,
					}
					hasTask = true
				} else {
					if entry.arenaSlice != nil {
						releaseSlices = append(releaseSlices, arenaSliceRelease{slice: entry.arenaSlice, punch: true})
						entry.arenaSlice = nil
					}
					entry.data = nil
					delete(sh.items, entry.key)
					s.entries.Add(-1)
				}
			}
		}
	}
	sh.mu.Unlock()
	releaseArenaSlices(releaseSlices)

	if hasTask {
		task.path = s.spillFilePath(task.key, task.gen)
		if !s.enqueueSpill(task) {
			if task.arenaSlice != nil {
				_ = task.arenaSlice.releaseReader()
				task.arenaSlice = nil
			}
			var dropSlices []arenaSliceRelease
			sh.mu.Lock()
			if cur, exists := sh.items[task.key]; exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling {
				if cur.arenaSlice != nil {
					dropSlices = append(dropSlices, arenaSliceRelease{slice: cur.arenaSlice, punch: true})
					cur.arenaSlice = nil
				}
				cur.data = nil
				delete(sh.items, task.key)
				s.entries.Add(-1)
			}
			sh.mu.Unlock()
			releaseArenaSlices(dropSlices)
		}
	}
	return evicted
}

func (s *RingStore) enqueueSpill(task spillTask) bool {
	s.spillQueueMu.Lock()
	if s.spillClosed || s.spillCh == nil || task.size > s.maxSpillQueueBytes-s.spillQueuedBytes || s.isPrefixDeleted(task.prefix, task.gen) {
		s.spillQueueMu.Unlock()
		return false
	}
	select {
	case s.spillCh <- task:
		if s.spillPending == 0 {
			s.spillIdleCh = make(chan struct{})
		}
		s.spillPending++
		s.spillQueuedBytes += task.size
		s.spillPrefixPending[task.prefix]++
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
		if !s.closed.Load() {
			s.processSpillTask(task)
		}
		if task.arenaSlice != nil {
			_ = task.arenaSlice.releaseReader()
			task.arenaSlice = nil
		}
		task.data = nil

		s.spillQueueMu.Lock()
		s.spillQueuedBytes -= task.size
		s.spillPending--
		if rem := s.spillPrefixPending[task.prefix] - 1; rem <= 0 {
			delete(s.spillPrefixPending, task.prefix)
			if ch, ok := s.spillPrefixWaiters[task.prefix]; ok {
				close(ch)
				delete(s.spillPrefixWaiters, task.prefix)
			}
		} else {
			s.spillPrefixPending[task.prefix] = rem
		}
		if s.spillPending == 0 {
			close(s.spillIdleCh)
		}
		s.spillQueueMu.Unlock()
	}
}

func (s *RingStore) processSpillTask(task spillTask) {
	sh := &s.shards[task.shardIdx]

	// Fast skip before disk write if entry was already deleted, overwritten, or closed.
	sh.mu.Lock()
	cur, exists := sh.items[task.key]
	stillPending := !s.closed.Load() && exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling
	sh.mu.Unlock()
	if !stillPending {
		return
	}

	var writeErr error
	if task.arenaSlice != nil {
		writeErr = spillArenaToFile(task.path, task.arenaSlice.arena, task.arenaSlice.offset, task.arenaSlice.length)
	} else {
		writeErr = os.WriteFile(task.path, task.data, 0o600)
	}

	var (
		removePaths   []string
		evictedRefs   []spillRef
		releaseSlices []arenaSliceRelease
	)

	sh.mu.Lock()
	cur, exists = sh.items[task.key]
	stillValid := !s.closed.Load() && exists && cur == task.entry && cur.gen == task.gen && cur.state == stateSpilling

	switch {
	case writeErr != nil:
		removePaths = append(removePaths, task.path)
		if stillValid {
			if task.entry.arenaSlice != nil {
				releaseSlices = append(releaseSlices, arenaSliceRelease{slice: task.entry.arenaSlice, punch: true})
				task.entry.arenaSlice = nil
			}
			task.entry.data = nil
			delete(sh.items, task.key)
			s.entries.Add(-1)
		}
	case !stillValid:
		removePaths = append(removePaths, task.path)
	case task.entry.size > s.maxSpillBytes:
		removePaths = append(removePaths, task.path)
		if task.entry.arenaSlice != nil {
			releaseSlices = append(releaseSlices, arenaSliceRelease{slice: task.entry.arenaSlice, punch: true})
			task.entry.arenaSlice = nil
		}
		task.entry.data = nil
		delete(sh.items, task.key)
		s.entries.Add(-1)
	default:
		if task.entry.arenaSlice != nil {
			releaseSlices = append(releaseSlices, arenaSliceRelease{slice: task.entry.arenaSlice, punch: true})
			task.entry.arenaSlice = nil
		}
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

	releaseArenaSlices(releaseSlices)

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

func (s *RingStore) spillFilePath(_ SegmentKey, gen uint64) string {
	var buf [32]byte
	b := strconv.AppendUint(buf[:0], gen, 16)
	b = append(b, ".seg"...)
	return filepath.Join(s.spillDir, string(b))
}

func (s *RingStore) removeEntryLocked(sh *ringShard, entry *ringEntry, removePaths *[]string, releaseSlices *[]arenaSliceRelease) {
	switch entry.state {
	case stateInRAM:
		if entry.inRAM {
			sh.removeRAMLocked(entry)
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
	if entry.arenaSlice != nil {
		*releaseSlices = append(*releaseSlices, arenaSliceRelease{slice: entry.arenaSlice, punch: true})
		entry.arenaSlice = nil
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

type prefixKey struct {
	assetID       int64
	mediaRevision int32
}

// flightKey isolates singleflight coalescing across prefix invalidations so a
// post-DeletePrefix caller never joins an in-flight pre-delete read or compute.
type flightKey struct {
	key    SegmentKey
	delGen uint64
}

type deletedPrefixRecord struct {
	key       prefixKey
	gen       uint64
	deletedAt time.Time
}

// prefixDeleteTracker bounds prefix invalidation tombstones in O(1) amortized
// time and strictly bounded memory. Evicting the oldest tombstone advances
// floorGen so ancient in-flight operations can never resurrect a deleted prefix.
type prefixDeleteTracker struct {
	maxEntries int
	retention  time.Duration
	floorGen   uint64
	records    map[prefixKey]*list.Element
	order      *list.List // front=oldest (smallest gen), back=newest (largest gen)
}

func newPrefixDeleteTracker(maxEntries int, retention time.Duration) prefixDeleteTracker {
	if maxEntries <= 0 {
		maxEntries = defaultPrefixDeleteEntries
	}
	if retention <= 0 {
		retention = defaultPrefixDeleteRetention
	}
	return prefixDeleteTracker{
		maxEntries: maxEntries,
		retention:  retention,
		records:    make(map[prefixKey]*list.Element),
		order:      list.New(),
	}
}

func (t *prefixDeleteTracker) record(pk prefixKey, gen uint64, now time.Time) {
	if t.records == nil {
		t.records = make(map[prefixKey]*list.Element)
		t.order = list.New()
	}
	t.pruneExpired(now)
	if el, ok := t.records[pk]; ok {
		rec := el.Value.(*deletedPrefixRecord)
		if gen > rec.gen {
			rec.gen = gen
		}
		rec.deletedAt = now
		t.order.MoveToBack(el)
	} else {
		t.records[pk] = t.order.PushBack(&deletedPrefixRecord{key: pk, gen: gen, deletedAt: now})
	}
	for len(t.records) > t.maxEntries {
		front := t.order.Front()
		rec := front.Value.(*deletedPrefixRecord)
		t.order.Remove(front)
		delete(t.records, rec.key)
		if rec.gen > t.floorGen {
			t.floorGen = rec.gen
		}
	}
}

func (t *prefixDeleteTracker) pruneExpired(now time.Time) {
	if t.order == nil {
		return
	}
	for front := t.order.Front(); front != nil; front = t.order.Front() {
		rec := front.Value.(*deletedPrefixRecord)
		if now.Sub(rec.deletedAt) <= t.retention {
			break
		}
		t.order.Remove(front)
		delete(t.records, rec.key)
		if rec.gen > t.floorGen {
			t.floorGen = rec.gen
		}
	}
}

func (t *prefixDeleteTracker) isDeleted(pk prefixKey, opGen uint64) bool {
	if opGen <= t.floorGen {
		return true
	}
	if el, ok := t.records[pk]; ok {
		return el.Value.(*deletedPrefixRecord).gen > opGen
	}
	return false
}

func (t *prefixDeleteTracker) deleteGen(pk prefixKey) uint64 {
	if el, ok := t.records[pk]; ok {
		return el.Value.(*deletedPrefixRecord).gen
	}
	return t.floorGen
}

func (t *prefixDeleteTracker) len() int {
	return len(t.records)
}

func (t *prefixDeleteTracker) reset() {
	t.records = make(map[prefixKey]*list.Element)
	if t.order != nil {
		t.order.Init()
	}
	t.floorGen = 0
}
