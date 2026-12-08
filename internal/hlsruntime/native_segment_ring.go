package hlsruntime

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	// DefaultNativeSegmentRingMaxBytes bounds the total byte budget of cached
	// immutable CMAF segments in NativeSegmentRing.
	DefaultNativeSegmentRingMaxBytes = int64(256 << 20)
	// DefaultNativeSegmentRingTTL bounds how long a cached CMAF segment remains valid.
	DefaultNativeSegmentRingTTL = 30 * time.Minute

	defaultNativeBuildTimeout = 2 * time.Minute
)

var errNilNativeBuilder = errors.New("hlsruntime: nil native segment builder")

// NativeSegmentKey identifies an immutable, user- and token-agnostic muxed CMAF
// segment belonging to a native HLS stream.
type NativeSegmentKey struct {
	SourceIdentity   string
	VideoStreamIndex int
	AudioStreamIndex int
	TrackMode        string
	SegmentSeconds   int
	SegmentNumber    int
}

// NativeSegmentValue holds an immutable muxed CMAF segment payload and metadata.
// Callers must treat Data as read-only once returned from build or GetOrBuild.
type NativeSegmentValue struct {
	Data    []byte
	ETag    string
	ModTime time.Time
}

// NativeSegmentRingOptions configures byte budget, TTL, and clock injection for
// NativeSegmentRing. Non-positive limits fall back to package defaults.
type NativeSegmentRingOptions struct {
	MaxBytes     int64
	TTL          time.Duration
	BuildTimeout time.Duration
	Now          func() time.Time
}

type nativeSegmentEntry struct {
	key     NativeSegmentKey
	val     NativeSegmentValue
	bytes   int64
	expires time.Time
	prev    *nativeSegmentEntry
	next    *nativeSegmentEntry
}

type nativeSegmentFlight struct {
	key         NativeSegmentKey
	done        chan struct{}
	val         NativeSegmentValue
	err         error
	waiters     int
	finished    bool
	invalidated bool
	cancel      context.CancelFunc
}

// NativeSegmentRing is a concurrency-safe, user- and token-agnostic O(1)
// doubly-linked-list LRU in-memory ring for immutable CMAF segments with
// singleflight coalescing and graceful passthrough for oversized segments.
type NativeSegmentRing struct {
	mu           sync.Mutex
	maxBytes     int64
	ttl          time.Duration
	buildTimeout time.Duration
	now          func() time.Time

	entries  map[NativeSegmentKey]*nativeSegmentEntry
	bySource map[string]map[*nativeSegmentEntry]struct{}
	inflight map[NativeSegmentKey]*nativeSegmentFlight

	head nativeSegmentEntry
	tail nativeSegmentEntry

	bytes     int64
	hits      int64
	misses    int64
	evictions int64
	coalesced int64
}

// NewNativeSegmentRing creates an empty bounded NativeSegmentRing.
func NewNativeSegmentRing(opts ...NativeSegmentRingOptions) *NativeSegmentRing {
	var cfg NativeSegmentRingOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = DefaultNativeSegmentRingMaxBytes
	}
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultNativeSegmentRingTTL
	}
	if cfg.BuildTimeout <= 0 {
		cfg.BuildTimeout = defaultNativeBuildTimeout
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	r := &NativeSegmentRing{
		maxBytes:     cfg.MaxBytes,
		ttl:          cfg.TTL,
		buildTimeout: cfg.BuildTimeout,
		now:          cfg.Now,
		entries:      make(map[NativeSegmentKey]*nativeSegmentEntry),
		bySource:     make(map[string]map[*nativeSegmentEntry]struct{}),
		inflight:     make(map[NativeSegmentKey]*nativeSegmentFlight),
	}
	r.head.next = &r.tail
	r.tail.prev = &r.head
	return r
}

// Peek returns a cached CMAF segment for key without starting a build or
// allocating a builder closure. It updates LRU order only when entry is not
// already most-recently-used.
func (r *NativeSegmentRing) Peek(key NativeSegmentKey) (NativeSegmentValue, bool) {
	if r == nil {
		return NativeSegmentValue{}, false
	}
	now := r.now()
	r.mu.Lock()
	if entry := r.entries[key]; entry != nil {
		if now.Before(entry.expires) {
			if r.head.next != entry {
				r.moveToFrontLocked(entry)
			}
			r.hits++
			val := entry.val
			r.mu.Unlock()
			return val, true
		}
		r.removeEntryLocked(entry)
	}
	r.mu.Unlock()
	return NativeSegmentValue{}, false
}

// GetOrBuild returns a cached CMAF segment for key, coalesces onto an active
// build for the same key, or invokes build once under a detached bounded context.
// Segments larger than the ring's MaxBytes are passed through to callers without
// evicting existing cached entries. The boolean return value is true when served
// directly from the ring.
func (r *NativeSegmentRing) GetOrBuild(
	ctx context.Context,
	key NativeSegmentKey,
	build func(context.Context) (NativeSegmentValue, error),
) (NativeSegmentValue, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return NativeSegmentValue{}, false, err
	}
	if r == nil {
		if build == nil {
			return NativeSegmentValue{}, false, errNilNativeBuilder
		}
		val, err := build(ctx)
		return val, false, err
	}

	now := r.now()
	r.mu.Lock()
	if entry := r.entries[key]; entry != nil {
		if now.Before(entry.expires) {
			if r.head.next != entry {
				r.moveToFrontLocked(entry)
			}
			r.hits++
			val := entry.val
			r.mu.Unlock()
			return val, true, nil
		}
		r.removeEntryLocked(entry)
	}

	if flight := r.inflight[key]; flight != nil {
		flight.waiters++
		r.coalesced++
		r.mu.Unlock()
		return r.waitForFlight(ctx, flight)
	}

	if build == nil {
		r.mu.Unlock()
		return NativeSegmentValue{}, false, errNilNativeBuilder
	}

	workCtx, cancel := context.WithTimeout(context.Background(), r.buildTimeout)
	flight := &nativeSegmentFlight{
		key:     key,
		done:    make(chan struct{}),
		waiters: 1,
		cancel:  cancel,
	}
	r.inflight[key] = flight
	r.misses++
	r.mu.Unlock()

	go r.runFlight(flight, workCtx, cancel, build)
	return r.waitForFlight(ctx, flight)
}

func (r *NativeSegmentRing) runFlight(
	flight *nativeSegmentFlight,
	workCtx context.Context,
	cancel context.CancelFunc,
	build func(context.Context) (NativeSegmentValue, error),
) {
	var (
		val NativeSegmentValue
		err error
	)
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("hlsruntime: native segment build panicked: %v", rec)
			val = NativeSegmentValue{}
		}
		cancel()
		r.finishFlight(flight, val, err)
	}()
	val, err = build(workCtx)
}

func (r *NativeSegmentRing) finishFlight(flight *nativeSegmentFlight, val NativeSegmentValue, err error) {
	now := r.now()

	r.mu.Lock()
	flight.cancel = nil
	flight.finished = true
	flight.val = val
	flight.err = err
	if r.inflight[flight.key] == flight {
		delete(r.inflight, flight.key)
	}
	if err == nil && !flight.invalidated {
		charge := int64(len(val.Data))
		if charge <= r.maxBytes {
			if existing := r.entries[flight.key]; existing != nil {
				r.removeEntryLocked(existing)
			}
			for r.bytes+charge > r.maxBytes {
				victim := r.oldestLocked()
				if victim == nil {
					break
				}
				r.removeEntryLocked(victim)
				r.evictions++
			}
			if r.bytes+charge <= r.maxBytes {
				entry := &nativeSegmentEntry{
					key:     flight.key,
					val:     val,
					bytes:   charge,
					expires: now.Add(r.ttl),
				}
				r.insertEntryLocked(entry)
			}
		}
	}
	close(flight.done)
	r.mu.Unlock()
}

func (r *NativeSegmentRing) waitForFlight(ctx context.Context, flight *nativeSegmentFlight) (NativeSegmentValue, bool, error) {
	select {
	case <-flight.done:
		r.mu.Lock()
		flight.waiters--
		val, err := flight.val, flight.err
		r.mu.Unlock()
		return val, false, err
	case <-ctx.Done():
		r.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 && !flight.finished {
			flight.invalidated = true
			if r.inflight[flight.key] == flight {
				delete(r.inflight, flight.key)
			}
			if flight.cancel != nil {
				flight.cancel()
			}
		}
		r.mu.Unlock()
		return NativeSegmentValue{}, false, ctx.Err()
	}
}

// InvalidateSource evicts all cached segments for sourceIdentity and detaches
// any in-flight builds so stale pre-mutation segments cannot populate the ring.
func (r *NativeSegmentRing) InvalidateSource(sourceIdentity string) {
	if r == nil || sourceIdentity == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if set := r.bySource[sourceIdentity]; len(set) > 0 {
		entries := make([]*nativeSegmentEntry, 0, len(set))
		for entry := range set {
			entries = append(entries, entry)
		}
		for _, entry := range entries {
			r.removeEntryLocked(entry)
		}
	}
	for key, flight := range r.inflight {
		if key.SourceIdentity == sourceIdentity {
			flight.invalidated = true
			delete(r.inflight, key)
		}
	}
}

// Metrics returns a zero-I/O point-in-time snapshot of ring utilization and counters.
func (r *NativeSegmentRing) Metrics() NativeCacheMetrics {
	if r == nil {
		return NativeCacheMetrics{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return NativeCacheMetrics{
		Entries:   len(r.entries),
		Bytes:     r.bytes,
		MaxBytes:  r.maxBytes,
		Hits:      r.hits,
		Misses:    r.misses,
		Evictions: r.evictions,
		Coalesced: r.coalesced,
	}
}

func (r *NativeSegmentRing) insertEntryLocked(entry *nativeSegmentEntry) {
	r.entries[entry.key] = entry
	set := r.bySource[entry.key.SourceIdentity]
	if set == nil {
		set = make(map[*nativeSegmentEntry]struct{})
		r.bySource[entry.key.SourceIdentity] = set
	}
	set[entry] = struct{}{}
	r.bytes += entry.bytes
	r.pushFrontLocked(entry)
}

func (r *NativeSegmentRing) removeEntryLocked(entry *nativeSegmentEntry) {
	if cur, ok := r.entries[entry.key]; !ok || cur != entry {
		return
	}
	delete(r.entries, entry.key)
	if set := r.bySource[entry.key.SourceIdentity]; set != nil {
		delete(set, entry)
		if len(set) == 0 {
			delete(r.bySource, entry.key.SourceIdentity)
		}
	}
	r.bytes -= entry.bytes
	entry.bytes = 0
	r.unlinkLocked(entry)
}

func (r *NativeSegmentRing) pushFrontLocked(entry *nativeSegmentEntry) {
	entry.prev = &r.head
	entry.next = r.head.next
	r.head.next.prev = entry
	r.head.next = entry
}

func (r *NativeSegmentRing) unlinkLocked(entry *nativeSegmentEntry) {
	if entry.prev != nil {
		entry.prev.next = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	}
	entry.prev = nil
	entry.next = nil
}

func (r *NativeSegmentRing) moveToFrontLocked(entry *nativeSegmentEntry) {
	if r.head.next == entry {
		return
	}
	r.unlinkLocked(entry)
	r.pushFrontLocked(entry)
}

func (r *NativeSegmentRing) oldestLocked() *nativeSegmentEntry {
	if r.tail.prev == &r.head {
		return nil
	}
	return r.tail.prev
}
