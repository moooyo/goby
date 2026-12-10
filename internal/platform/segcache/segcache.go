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
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultFlightTimeout bounds singleflight compute duration when all callers are
// decoupled from the shared compute context via context.WithoutCancel.
const (
	defaultFlightTimeout          = 2 * time.Minute
	maxSegmentBytes               = 64 << 20 // 64 MiB safety cap for remote segment reads
	defaultMaxBytes         int64 = 256 << 20
	defaultMaxSpillBytes    int64 = 1 << 30 // 1 GiB default NVMe spillover budget
	defaultMaxSpillEntries        = 16384   // safety cap on spill file count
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
	SpillBytes int64
	L2Hits     int64
	L2Writes   int64
	PeerHits   int64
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
	key       string
	assetID   int64
	mediaRev  int32
	gen       uint64
	data      []byte
	state     spillState
	spillPath string
	size      int64
}

type spillTask struct {
	key   string
	entry *ringEntry
	gen   uint64
	path  string
	data  []byte
}

type flight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	data    []byte
	err     error
}

// flightGroup coalesces concurrent computations per key with reference-counted
// waiter cancellation so canceling one caller does not abort other waiters.
type flightGroup struct {
	mu        sync.Mutex
	flights   map[string]*flight
	coalesced atomic.Int64
}

func newFlightGroup() *flightGroup {
	return &flightGroup{
		flights: make(map[string]*flight),
	}
}

func (g *flightGroup) Coalesced() int64 {
	return g.coalesced.Load()
}

func (g *flightGroup) Do(ctx context.Context, key string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	g.mu.Lock()
	f, joined := g.flights[key]
	if !joined {
		computeCtx, computeCancel := context.WithTimeout(context.WithoutCancel(ctx), defaultFlightTimeout)
		f = &flight{
			done:    make(chan struct{}),
			cancel:  computeCancel,
			waiters: 1,
		}
		g.flights[key] = f
		g.mu.Unlock()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					f.err = fmt.Errorf("segcache: compute panic: %v", r)
				}
				g.mu.Lock()
				if g.flights[key] == f {
					delete(g.flights, key)
				}
				g.mu.Unlock()
				close(f.done)
				f.cancel()
			}()

			data, err := fn(computeCtx)
			if err == nil && len(data) > 0 {
				f.data = append([]byte(nil), data...)
			} else {
				f.err = err
			}
		}()
	} else {
		f.waiters++
		g.coalesced.Add(1)
		g.mu.Unlock()
	}

	select {
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			if g.flights[key] == f {
				delete(g.flights, key)
			}
			f.cancel()
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return append([]byte(nil), f.data...), nil
	}
}

// RingStore implements a bounded LRU in-memory segment cache with singleflight
// deduplication and optional byte-bounded local NVMe directory spillover.
type RingStore struct {
	maxBytes        int64
	spillDir        string
	maxSpillBytes   int64
	maxSpillEntries int

	mu         sync.Mutex
	genSeq     uint64
	usedBytes  int64
	spillBytes int64
	items      map[string]*list.Element
	lru        *list.List
	hits       int64
	misses     int64
	spilled    int64

	flights *flightGroup
}

// NewRingStore creates a bounded LRU segment store with default spill limits.
// If spillDir is non-empty, orphaned *.seg files are swept on startup and evicted
// segments spill onto local NVMe storage within MaxSpillBytes.
func NewRingStore(maxBytes int64, spillDir string) (*RingStore, error) {
	return NewRingStoreWithConfig(Config{
		MaxBytes: maxBytes,
		SpillDir: spillDir,
	})
}

// NewRingStoreWithConfig creates a bounded LRU segment store using cfg.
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
	return &RingStore{
		maxBytes:        maxBytes,
		spillDir:        spillDir,
		maxSpillBytes:   maxSpillBytes,
		maxSpillEntries: maxSpillEntries,
		items:           make(map[string]*list.Element),
		lru:             list.New(),
		flights:         newFlightGroup(),
	}, nil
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
	entry := el.Value.(*ringEntry)
	switch entry.state {
	case stateInRAM:
		s.lru.MoveToFront(el)
		s.hits++
		out := append([]byte(nil), entry.data...)
		s.mu.Unlock()
		return out, nil
	case stateSpilled:
		spillPath := entry.spillPath
		gen := entry.gen
		s.mu.Unlock()

		raw, err := os.ReadFile(spillPath)
		if err != nil || len(raw) == 0 {
			var removePaths []string
			s.mu.Lock()
			if cur, exists := s.items[k]; exists {
				curEntry := cur.Value.(*ringEntry)
				if curEntry == entry && curEntry.gen == gen && curEntry.state == stateSpilled {
					s.removeElementLocked(cur, &removePaths)
				}
			}
			s.misses++
			s.mu.Unlock()
			removeFiles(removePaths)
			return nil, ErrNotFound
		}

		s.mu.Lock()
		if cur, exists := s.items[k]; exists {
			curEntry := cur.Value.(*ringEntry)
			if curEntry == entry && curEntry.gen == gen && curEntry.state == stateSpilled {
				s.lru.MoveToFront(cur)
			}
		}
		s.hits++
		s.mu.Unlock()
		return raw, nil
	case stateSpilling:
		// Segment bytes remain resident in memory until executeSpills completes;
		// serve them directly from RAM instead of returning a spurious miss.
		if len(entry.data) == 0 {
			s.misses++
			s.mu.Unlock()
			return nil, ErrNotFound
		}
		s.lru.MoveToFront(el)
		s.hits++
		out := append([]byte(nil), entry.data...)
		s.mu.Unlock()
		return out, nil
	default:
		s.misses++
		s.mu.Unlock()
		return nil, ErrNotFound
	}
}

// Put stores an immutable segment in the cache, evicting or spilling LRU entries
// when MaxBytes is exceeded. Disk I/O is performed outside s.mu.
func (s *RingStore) Put(_ context.Context, key SegmentKey, data []byte) error {
	if len(data) == 0 {
		return errors.New("segcache: empty segment")
	}
	k := key.String()
	cp := append([]byte(nil), data...)
	size := int64(len(cp))

	var removePaths []string
	s.mu.Lock()
	s.genSeq++
	gen := s.genSeq

	if el, exists := s.items[k]; exists {
		s.lru.MoveToFront(el)
		old := el.Value.(*ringEntry)
		switch old.state {
		case stateInRAM:
			s.usedBytes -= old.size
		case stateSpilled:
			if old.spillPath != "" {
				removePaths = append(removePaths, old.spillPath)
			}
			s.spilled--
			s.spillBytes -= old.size
		case stateSpilling:
			// In-flight spiller will observe gen mismatch and remove its own file.
		}
		old.gen = gen
		old.data = cp
		old.state = stateInRAM
		old.spillPath = ""
		old.size = size
		s.usedBytes += size
	} else {
		el := s.lru.PushFront(&ringEntry{
			key:      k,
			assetID:  key.AssetID,
			mediaRev: key.MediaRevision,
			gen:      gen,
			data:     cp,
			state:    stateInRAM,
			size:     size,
		})
		s.items[k] = el
		s.usedBytes += size
	}

	spillTasks := s.selectEvictionsLocked(&removePaths)
	s.mu.Unlock()

	removeFiles(removePaths)
	if len(spillTasks) > 0 {
		s.executeSpills(spillTasks)
	}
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

	return s.flights.Do(ctx, key.String(), func(computeCtx context.Context) ([]byte, error) {
		data, err := compute(computeCtx)
		if err == nil && len(data) > 0 {
			_ = s.Put(computeCtx, key, data)
		}
		return data, err
	})
}

// DeletePrefix removes all segments for (assetID, mediaRevision).
func (s *RingStore) DeletePrefix(_ context.Context, assetID int64, mediaRevision int32) error {
	var removePaths []string
	s.mu.Lock()
	for el := s.lru.Front(); el != nil; {
		next := el.Next()
		entry := el.Value.(*ringEntry)
		if entry.assetID == assetID && entry.mediaRev == mediaRevision {
			s.removeElementLocked(el, &removePaths)
		}
		el = next
	}
	s.mu.Unlock()

	removeFiles(removePaths)
	return nil
}

// Stats returns a point-in-time snapshot of cache counters.
func (s *RingStore) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Stats{
		Hits:       s.hits,
		Misses:     s.misses,
		Coalesced:  s.flights.Coalesced(),
		Entries:    len(s.items),
		UsedBytes:  s.usedBytes,
		MaxBytes:   s.maxBytes,
		SpillFiles: s.spilled,
		SpillBytes: s.spillBytes,
	}
}

func (s *RingStore) selectEvictionsLocked(removePaths *[]string) []spillTask {
	var tasks []spillTask
	for s.usedBytes > s.maxBytes && s.lru.Len() > 1 {
		// Find the oldest in-RAM entry.
		var victim *list.Element
		for el := s.lru.Back(); el != nil; el = el.Prev() {
			if el.Value.(*ringEntry).state == stateInRAM {
				victim = el
				break
			}
		}
		if victim == nil {
			break
		}
		entry := victim.Value.(*ringEntry)
		if s.spillDir != "" && entry.size <= s.maxSpillBytes {
			data := entry.data
			s.usedBytes -= entry.size
			// Keep entry.data intact until executeSpills finishes writing so concurrent
			// Get calls continue serving hits from RAM while the spill is in flight.
			entry.state = stateSpilling
			tasks = append(tasks, spillTask{
				key:   entry.key,
				entry: entry,
				gen:   entry.gen,
				path:  s.spillFilePath(entry.key, entry.gen),
				data:  data,
			})
			continue
		}
		s.removeElementLocked(victim, removePaths)
	}
	return tasks
}

func (s *RingStore) executeSpills(tasks []spillTask) {
	type spillOutcome struct {
		task spillTask
		ok   bool
	}
	outcomes := make([]spillOutcome, len(tasks))
	for i, task := range tasks {
		err := os.WriteFile(task.path, task.data, 0o600)
		outcomes[i] = spillOutcome{task: task, ok: err == nil}
	}

	var removePaths []string
	s.mu.Lock()
	for _, out := range outcomes {
		task := out.task
		el, exists := s.items[task.key]
		stillValid := exists &&
			el.Value.(*ringEntry) == task.entry &&
			task.entry.gen == task.gen &&
			task.entry.state == stateSpilling

		if !out.ok {
			removePaths = append(removePaths, task.path)
			if stillValid {
				s.removeElementLocked(el, &removePaths)
			}
			continue
		}
		if !stillValid {
			removePaths = append(removePaths, task.path)
			continue
		}
		if task.entry.size > s.maxSpillBytes {
			removePaths = append(removePaths, task.path)
			s.removeElementLocked(el, &removePaths)
			continue
		}

		// Evict oldest spilled entries in a loop until both byte and count budgets fit.
		for s.spillBytes+task.entry.size > s.maxSpillBytes || s.spilled+1 > int64(s.maxSpillEntries) {
			oldest := s.oldestSpilledLocked(el)
			if oldest == nil {
				break
			}
			s.removeElementLocked(oldest, &removePaths)
		}

		task.entry.data = nil
		task.entry.state = stateSpilled
		task.entry.spillPath = task.path
		s.spilled++
		s.spillBytes += task.entry.size
	}
	s.mu.Unlock()

	removeFiles(removePaths)
}

func (s *RingStore) oldestSpilledLocked(exclude *list.Element) *list.Element {
	for el := s.lru.Back(); el != nil; el = el.Prev() {
		if el == exclude {
			continue
		}
		if el.Value.(*ringEntry).state == stateSpilled {
			return el
		}
	}
	return nil
}

func (s *RingStore) spillFilePath(key string, gen uint64) string {
	sum := sha256.Sum256([]byte(key))
	name := fmt.Sprintf("%s_%d.seg", hex.EncodeToString(sum[:16]), gen)
	return filepath.Join(s.spillDir, name)
}

func (s *RingStore) removeElementLocked(el *list.Element, removePaths *[]string) {
	entry := el.Value.(*ringEntry)
	switch entry.state {
	case stateInRAM:
		s.usedBytes -= entry.size
	case stateSpilled:
		if entry.spillPath != "" {
			*removePaths = append(*removePaths, entry.spillPath)
		}
		s.spilled--
		s.spillBytes -= entry.size
	case stateSpilling:
		// In-flight spiller will observe entry removal and delete its own file.
	}
	entry.data = nil
	delete(s.items, entry.key)
	s.lru.Remove(el)
}

func removeFiles(paths []string) {
	for _, p := range paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}
