package hlsruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultNativeIndexMaxEntries bounds the number of cached native remux indices.
	DefaultNativeIndexMaxEntries = 64
	// DefaultNativeIndexMaxBytes bounds the total byte budget of cached native remux indices.
	DefaultNativeIndexMaxBytes = int64(128 << 20)
	// DefaultNativeIndexTTL bounds how long a cached native remux index remains valid.
	DefaultNativeIndexTTL = 30 * time.Minute

	defaultNativeLoadTimeout = 2 * time.Minute
)

var errNilNativeLoader = errors.New("hlsruntime: nil native cache loader")

// NativeCacheMetrics is a zero-I/O point-in-time snapshot of an in-memory
// native HLS cache or segment ring.
type NativeCacheMetrics struct {
	Entries   int
	Bytes     int64
	MaxBytes  int64
	Hits      int64
	Misses    int64
	Evictions int64
	Coalesced int64
}

// NativeIndexKey identifies an immutable, user- and token-agnostic native HLS
// remux index for a media source and track selection.
type NativeIndexKey struct {
	SourceIdentity   string
	VideoStreamIndex int
	AudioStreamIndex int
	TrackMode        string
	SegmentSeconds   int
}

// NativeIndexValue stores an opaque caller-owned native remux index alongside
// its initialization segment, codec declaration, and accounted byte size.
type NativeIndexValue struct {
	Index       any
	InitSegment []byte
	Codecs      string
	ByteSize    int64
	ModTime     time.Time
}

// NativeIndexCacheOptions configures capacity, TTL, and clock injection for
// NativeIndexCache. Non-positive limits fall back to package defaults.
type NativeIndexCacheOptions struct {
	MaxEntries  int
	MaxBytes    int64
	TTL         time.Duration
	LoadTimeout time.Duration
	Now         func() time.Time
}

type nativeIndexEntry struct {
	key     NativeIndexKey
	val     NativeIndexValue
	bytes   int64
	expires time.Time
	prev    *nativeIndexEntry
	next    *nativeIndexEntry
}

type nativeIndexFlight struct {
	key         NativeIndexKey
	done        chan struct{}
	val         NativeIndexValue
	err         error
	waiters     int
	finished    bool
	invalidated bool
	cancel      context.CancelFunc
}

// NativeIndexCache is a concurrency-safe, user- and token-agnostic bounded LRU
// and TTL cache for native HLS remux indices with singleflight coalescing.
type NativeIndexCache struct {
	mu          sync.Mutex
	maxEntries  int
	maxBytes    int64
	ttl         time.Duration
	loadTimeout time.Duration
	now         func() time.Time

	entries  map[NativeIndexKey]*nativeIndexEntry
	bySource map[string]map[*nativeIndexEntry]struct{}
	inflight map[NativeIndexKey]*nativeIndexFlight

	head nativeIndexEntry
	tail nativeIndexEntry

	bytes     int64
	hits      int64
	misses    int64
	evictions int64
	coalesced int64
}

// NewNativeIndexCache creates an empty bounded NativeIndexCache.
func NewNativeIndexCache(opts ...NativeIndexCacheOptions) *NativeIndexCache {
	var cfg NativeIndexCacheOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.MaxEntries <= 0 {
		cfg.MaxEntries = DefaultNativeIndexMaxEntries
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultNativeIndexMaxBytes
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultNativeIndexTTL
	}
	if cfg.LoadTimeout <= 0 {
		cfg.LoadTimeout = defaultNativeLoadTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	c := &NativeIndexCache{
		maxEntries:  cfg.MaxEntries,
		maxBytes:    cfg.MaxBytes,
		ttl:         cfg.TTL,
		loadTimeout: cfg.LoadTimeout,
		now:         cfg.Now,
		entries:     make(map[NativeIndexKey]*nativeIndexEntry),
		bySource:    make(map[string]map[*nativeIndexEntry]struct{}),
		inflight:    make(map[NativeIndexKey]*nativeIndexFlight),
	}
	c.head.next = &c.tail
	c.tail.prev = &c.head
	return c
}

// GetOrLoad returns a cached native index for key, coalesces onto an active
// load for the same key, or invokes load once under a detached bounded context.
// The boolean return value is true when served directly from cache.
func (c *NativeIndexCache) GetOrLoad(
	ctx context.Context,
	key NativeIndexKey,
	load func(context.Context) (NativeIndexValue, error),
) (NativeIndexValue, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return NativeIndexValue{}, false, err
	}
	if c == nil {
		if load == nil {
			return NativeIndexValue{}, false, errNilNativeLoader
		}
		val, err := load(ctx)
		return val, false, err
	}

	now := c.now()
	c.mu.Lock()
	if entry := c.entries[key]; entry != nil {
		if now.Before(entry.expires) {
			c.moveToFrontLocked(entry)
			c.hits++
			val := entry.val
			c.mu.Unlock()
			return val, true, nil
		}
		c.removeEntryLocked(entry)
	}

	if flight := c.inflight[key]; flight != nil {
		flight.waiters++
		c.coalesced++
		c.mu.Unlock()
		return c.waitForFlight(ctx, flight)
	}

	if load == nil {
		c.mu.Unlock()
		return NativeIndexValue{}, false, errNilNativeLoader
	}

	workCtx, cancel := context.WithTimeout(context.Background(), c.loadTimeout)
	flight := &nativeIndexFlight{
		key:     key,
		done:    make(chan struct{}),
		waiters: 1,
		cancel:  cancel,
	}
	c.inflight[key] = flight
	c.misses++
	c.mu.Unlock()

	go c.runFlight(flight, workCtx, cancel, load)
	return c.waitForFlight(ctx, flight)
}

func (c *NativeIndexCache) runFlight(
	flight *nativeIndexFlight,
	workCtx context.Context,
	cancel context.CancelFunc,
	load func(context.Context) (NativeIndexValue, error),
) {
	var (
		val NativeIndexValue
		err error
	)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("hlsruntime: native index load panicked: %v", r)
			val = NativeIndexValue{}
		}
		cancel()
		c.finishFlight(flight, val, err)
	}()
	val, err = load(workCtx)
}

func (c *NativeIndexCache) finishFlight(flight *nativeIndexFlight, val NativeIndexValue, err error) {
	now := c.now()
	if err == nil && len(val.InitSegment) > 0 {
		val.InitSegment = append([]byte(nil), val.InitSegment...)
	}

	c.mu.Lock()
	flight.cancel = nil
	flight.finished = true
	flight.val = val
	flight.err = err
	if c.inflight[flight.key] == flight {
		delete(c.inflight, flight.key)
	}
	if err == nil && !flight.invalidated {
		charge := nativeIndexByteSize(val)
		if charge <= c.maxBytes && c.maxEntries > 0 {
			if existing := c.entries[flight.key]; existing != nil {
				c.removeEntryLocked(existing)
			}
			for len(c.entries) >= c.maxEntries || c.bytes+charge > c.maxBytes {
				victim := c.oldestLocked()
				if victim == nil {
					break
				}
				c.removeEntryLocked(victim)
				c.evictions++
			}
			if len(c.entries) < c.maxEntries && c.bytes+charge <= c.maxBytes {
				entry := &nativeIndexEntry{
					key:     flight.key,
					val:     val,
					bytes:   charge,
					expires: now.Add(c.ttl),
				}
				c.insertEntryLocked(entry)
			}
		}
	}
	close(flight.done)
	c.mu.Unlock()
}

func (c *NativeIndexCache) waitForFlight(ctx context.Context, flight *nativeIndexFlight) (NativeIndexValue, bool, error) {
	select {
	case <-flight.done:
		c.mu.Lock()
		flight.waiters--
		val, err := flight.val, flight.err
		c.mu.Unlock()
		return val, false, err
	case <-ctx.Done():
		c.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 && !flight.finished {
			flight.invalidated = true
			if c.inflight[flight.key] == flight {
				delete(c.inflight, flight.key)
			}
			if flight.cancel != nil {
				flight.cancel()
			}
		}
		c.mu.Unlock()
		return NativeIndexValue{}, false, ctx.Err()
	}
}

// InvalidateSource evicts all cached entries for sourceIdentity and detaches
// any in-flight loads so stale pre-mutation results cannot populate the cache.
func (c *NativeIndexCache) InvalidateSource(sourceIdentity string) {
	if c == nil || sourceIdentity == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if set := c.bySource[sourceIdentity]; len(set) > 0 {
		entries := make([]*nativeIndexEntry, 0, len(set))
		for entry := range set {
			entries = append(entries, entry)
		}
		for _, entry := range entries {
			c.removeEntryLocked(entry)
		}
	}
	for key, flight := range c.inflight {
		if key.SourceIdentity == sourceIdentity {
			flight.invalidated = true
			delete(c.inflight, key)
		}
	}
}

// Metrics returns a zero-I/O point-in-time snapshot of cache utilization and counters.
func (c *NativeIndexCache) Metrics() NativeCacheMetrics {
	if c == nil {
		return NativeCacheMetrics{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return NativeCacheMetrics{
		Entries:   len(c.entries),
		Bytes:     c.bytes,
		MaxBytes:  c.maxBytes,
		Hits:      c.hits,
		Misses:    c.misses,
		Evictions: c.evictions,
		Coalesced: c.coalesced,
	}
}

func nativeIndexByteSize(val NativeIndexValue) int64 {
	if val.ByteSize > 0 {
		return val.ByteSize
	}
	return int64(len(val.InitSegment)) + int64(len(val.Codecs)) + 256
}

func (c *NativeIndexCache) insertEntryLocked(entry *nativeIndexEntry) {
	c.entries[entry.key] = entry
	set := c.bySource[entry.key.SourceIdentity]
	if set == nil {
		set = make(map[*nativeIndexEntry]struct{})
		c.bySource[entry.key.SourceIdentity] = set
	}
	set[entry] = struct{}{}
	c.bytes += entry.bytes
	c.pushFrontLocked(entry)
}

func (c *NativeIndexCache) removeEntryLocked(entry *nativeIndexEntry) {
	if cur, ok := c.entries[entry.key]; !ok || cur != entry {
		return
	}
	delete(c.entries, entry.key)
	if set := c.bySource[entry.key.SourceIdentity]; set != nil {
		delete(set, entry)
		if len(set) == 0 {
			delete(c.bySource, entry.key.SourceIdentity)
		}
	}
	c.bytes -= entry.bytes
	entry.bytes = 0
	c.unlinkLocked(entry)
}

func (c *NativeIndexCache) pushFrontLocked(entry *nativeIndexEntry) {
	entry.prev = &c.head
	entry.next = c.head.next
	c.head.next.prev = entry
	c.head.next = entry
}

func (c *NativeIndexCache) unlinkLocked(entry *nativeIndexEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

func (c *NativeIndexCache) moveToFrontLocked(entry *nativeIndexEntry) {
	if c.head.next == entry {
		return
	}
	c.unlinkLocked(entry)
	c.pushFrontLocked(entry)
}

func (c *NativeIndexCache) oldestLocked() *nativeIndexEntry {
	if c.tail.prev == &c.head {
		return nil
	}
	return c.tail.prev
}
