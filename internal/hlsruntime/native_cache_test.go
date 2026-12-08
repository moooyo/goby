package hlsruntime

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeNativeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeNativeClock(start time.Time) *fakeNativeClock {
	return &fakeNativeClock{now: start}
}

func (c *fakeNativeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeNativeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestNativeIndexCacheLRUEvictionAndByteBudget(t *testing.T) {
	clock := newFakeNativeClock(time.Unix(1_700_000_000, 0))
	cache := NewNativeIndexCache(NativeIndexCacheOptions{
		MaxEntries: 2,
		MaxBytes:   250,
		TTL:        10 * time.Minute,
		Now:        clock.Now,
	})

	k1 := NativeIndexKey{SourceIdentity: "src-1", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	k2 := NativeIndexKey{SourceIdentity: "src-2", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	k3 := NativeIndexKey{SourceIdentity: "src-3", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}

	load := func(tag string, sz int64) func(context.Context) (NativeIndexValue, error) {
		return func(context.Context) (NativeIndexValue, error) {
			return NativeIndexValue{
				Index:       tag,
				InitSegment: []byte("init-" + tag),
				Codecs:      "avc1.640028,mp4a.40.2",
				ByteSize:    sz,
				ModTime:     clock.Now(),
			}, nil
		}
	}

	val, hit, err := cache.GetOrLoad(context.Background(), k1, load("idx1", 100))
	if err != nil || hit || val.Index != "idx1" {
		t.Fatalf("k1 load = (%+v, %v, %v)", val, hit, err)
	}
	if _, hit, err = cache.GetOrLoad(context.Background(), k2, load("idx2", 100)); err != nil || hit {
		t.Fatalf("k2 load failed: hit=%v err=%v", hit, err)
	}

	// Touch k1 so k2 becomes the least-recently-used entry.
	val, hit, err = cache.GetOrLoad(context.Background(), k1, func(context.Context) (NativeIndexValue, error) {
		t.Fatal("unexpected loader call on k1 hit")
		return NativeIndexValue{}, nil
	})
	if err != nil || !hit || val.Index != "idx1" {
		t.Fatalf("k1 hit = (%+v, %v, %v)", val, hit, err)
	}

	// Insert k3 (MaxEntries=2): k2 must be evicted while k1 remains warm.
	if _, hit, err = cache.GetOrLoad(context.Background(), k3, load("idx3", 100)); err != nil || hit {
		t.Fatalf("k3 load failed: hit=%v err=%v", hit, err)
	}
	if _, hit, err = cache.GetOrLoad(context.Background(), k1, func(context.Context) (NativeIndexValue, error) {
		t.Fatal("k1 should still be cached after k2 eviction")
		return NativeIndexValue{}, nil
	}); err != nil || !hit {
		t.Fatalf("expected k1 hit, got hit=%v err=%v", hit, err)
	}

	// Insert a 200-byte entry (MaxBytes=250): must evict both k3 and k1 to fit.
	k4 := NativeIndexKey{SourceIdentity: "src-4", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	if _, hit, err = cache.GetOrLoad(context.Background(), k4, load("idx4", 200)); err != nil || hit {
		t.Fatalf("k4 load failed: hit=%v err=%v", hit, err)
	}

	m := cache.Metrics()
	if m.Entries != 1 || m.Bytes != 200 || m.MaxBytes != 250 || m.Hits != 2 || m.Misses != 4 || m.Evictions != 3 || m.Coalesced != 0 {
		t.Fatalf("unexpected metrics: %+v", m)
	}

	// Oversized entry (> MaxBytes) passes through without evicting k4.
	kBig := NativeIndexKey{SourceIdentity: "src-big", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	val, hit, err = cache.GetOrLoad(context.Background(), kBig, load("big", 300))
	if err != nil || hit || val.Index != "big" {
		t.Fatalf("oversized load = (%+v, %v, %v)", val, hit, err)
	}
	if m := cache.Metrics(); m.Entries != 1 || m.Bytes != 200 {
		t.Fatalf("oversized entry disturbed cached entries: %+v", m)
	}
}

func TestNativeIndexCacheTTLExpiry(t *testing.T) {
	clock := newFakeNativeClock(time.Unix(1_700_000_000, 0))
	cache := NewNativeIndexCache(NativeIndexCacheOptions{
		TTL: 5 * time.Minute,
		Now: clock.Now,
	})
	key := NativeIndexKey{SourceIdentity: "src-ttl", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}

	var calls atomic.Int32
	loader := func(context.Context) (NativeIndexValue, error) {
		n := calls.Add(1)
		return NativeIndexValue{Index: n, ByteSize: 64}, nil
	}

	v1, hit, err := cache.GetOrLoad(context.Background(), key, loader)
	if err != nil || hit || v1.Index != int32(1) {
		t.Fatalf("first load = (%+v, %v, %v)", v1, hit, err)
	}

	clock.Advance(4 * time.Minute)
	v2, hit, err := cache.GetOrLoad(context.Background(), key, loader)
	if err != nil || !hit || v2.Index != int32(1) {
		t.Fatalf("expected warm hit before TTL, got (%+v, %v, %v)", v2, hit, err)
	}

	clock.Advance(1 * time.Minute)
	v3, hit, err := cache.GetOrLoad(context.Background(), key, loader)
	if err != nil || hit || v3.Index != int32(2) {
		t.Fatalf("expected reload after TTL expiry, got (%+v, %v, %v)", v3, hit, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 loader calls, got %d", calls.Load())
	}
}

func TestNativeIndexCacheSingleflightCoalescing(t *testing.T) {
	cache := NewNativeIndexCache()
	key := NativeIndexKey{SourceIdentity: "src-sf", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}

	const workers = 32
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	loader := func(context.Context) (NativeIndexValue, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return NativeIndexValue{Index: "shared-index", InitSegment: []byte("ftypmoov"), Codecs: "avc1,opus", ByteSize: 512}, nil
	}

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	// Start the leader first so the flight is guaranteed active before followers arrive.
	wg.Add(1)
	go func() {
		defer wg.Done()
		val, hit, err := cache.GetOrLoad(context.Background(), key, loader)
		if err != nil || hit || val.Index != "shared-index" {
			errs <- fmt.Errorf("leader got (%+v, %v, %v)", val, hit, err)
		}
	}()
	<-started

	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, hit, err := cache.GetOrLoad(context.Background(), key, loader)
			if err != nil || hit || val.Index != "shared-index" {
				errs <- fmt.Errorf("follower got (%+v, %v, %v)", val, hit, err)
			}
		}()
	}

	// Wait until all followers have attached to the in-flight load.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cache.Metrics().Coalesced == workers-1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 loader call, got %d", calls.Load())
	}
	m := cache.Metrics()
	if m.Misses != 1 || m.Coalesced != workers-1 || m.Hits != 0 || m.Entries != 1 {
		t.Fatalf("unexpected coalescing metrics: %+v", m)
	}

	// Subsequent call hits cache.
	val, hit, err := cache.GetOrLoad(context.Background(), key, loader)
	if err != nil || !hit || val.Index != "shared-index" {
		t.Fatalf("warm hit failed: (%+v, %v, %v)", val, hit, err)
	}
	if cache.Metrics().Hits != 1 {
		t.Fatalf("expected 1 hit, got %+v", cache.Metrics())
	}
}

func TestNativeIndexCacheCallerCancellationIsolation(t *testing.T) {
	cache := NewNativeIndexCache()
	key := NativeIndexKey{SourceIdentity: "src-cancel", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}

	// Case 1: Caller 1 cancels while Caller 2 is still waiting -> shared load continues.
	started := make(chan struct{})
	release := make(chan struct{})
	var workCanceled atomic.Bool

	loader := func(ctx context.Context) (NativeIndexValue, error) {
		close(started)
		select {
		case <-release:
			return NativeIndexValue{Index: "survived", ByteSize: 128}, nil
		case <-ctx.Done():
			workCanceled.Store(true)
			return NativeIndexValue{}, ctx.Err()
		}
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := cache.GetOrLoad(ctx1, key, loader)
		err1Ch <- err
	}()
	<-started

	res2Ch := make(chan NativeIndexValue, 1)
	err2Ch := make(chan error, 1)
	go func() {
		val, _, err := cache.GetOrLoad(context.Background(), key, loader)
		res2Ch <- val
		err2Ch <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cache.Metrics().Coalesced == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	cancel1()
	if err := <-err1Ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller 1 context.Canceled, got %v", err)
	}
	if workCanceled.Load() {
		t.Fatal("shared load was canceled while caller 2 was still waiting")
	}

	close(release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("caller 2 failed: %v", err)
	}
	if val := <-res2Ch; val.Index != "survived" {
		t.Fatalf("caller 2 got unexpected value: %+v", val)
	}

	// Case 2: All waiters cancel -> shared load context IS canceled, and a new caller starts fresh.
	key2 := NativeIndexKey{SourceIdentity: "src-cancel-all", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	started2 := make(chan struct{})
	canceled2 := make(chan struct{})

	ctxA, cancelA := context.WithCancel(context.Background())
	errACh := make(chan error, 1)
	go func() {
		_, _, err := cache.GetOrLoad(ctxA, key2, func(ctx context.Context) (NativeIndexValue, error) {
			close(started2)
			<-ctx.Done()
			close(canceled2)
			return NativeIndexValue{}, ctx.Err()
		})
		errACh <- err
	}()
	<-started2
	cancelA()

	if err := <-errACh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected caller A context.Canceled, got %v", err)
	}
	select {
	case <-canceled2:
	case <-time.After(2 * time.Second):
		t.Fatal("shared load context was not canceled after last waiter left")
	}

	// Fresh caller must succeed cleanly.
	val, hit, err := cache.GetOrLoad(context.Background(), key2, func(context.Context) (NativeIndexValue, error) {
		return NativeIndexValue{Index: "fresh", ByteSize: 64}, nil
	})
	if err != nil || hit || val.Index != "fresh" {
		t.Fatalf("fresh load after full cancellation failed: (%+v, %v, %v)", val, hit, err)
	}
}

func TestNativeIndexCacheInvalidateSourceCachedAndInflight(t *testing.T) {
	cache := NewNativeIndexCache()
	kA1 := NativeIndexKey{SourceIdentity: "src-A", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	kA2 := NativeIndexKey{SourceIdentity: "src-A", VideoStreamIndex: 0, AudioStreamIndex: 2, TrackMode: "av", SegmentSeconds: 6}
	kB := NativeIndexKey{SourceIdentity: "src-B", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}

	for _, k := range []NativeIndexKey{kA1, kA2, kB} {
		if _, _, err := cache.GetOrLoad(context.Background(), k, func(context.Context) (NativeIndexValue, error) {
			return NativeIndexValue{Index: k.SourceIdentity, ByteSize: 100}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	cache.InvalidateSource("src-A")
	if m := cache.Metrics(); m.Entries != 1 || m.Bytes != 100 {
		t.Fatalf("expected only src-B to remain, got %+v", m)
	}

	// Start an in-flight load for src-A, invalidate while blocked, load v2, then release stale v1.
	started := make(chan struct{})
	releaseStale := make(chan struct{})
	staleDone := make(chan NativeIndexValue, 1)
	go func() {
		v, _, _ := cache.GetOrLoad(context.Background(), kA1, func(context.Context) (NativeIndexValue, error) {
			close(started)
			<-releaseStale
			return NativeIndexValue{Index: "stale-v1", ByteSize: 100}, nil
		})
		staleDone <- v
	}()
	<-started

	cache.InvalidateSource("src-A")

	v2, hit, err := cache.GetOrLoad(context.Background(), kA1, func(context.Context) (NativeIndexValue, error) {
		return NativeIndexValue{Index: "fresh-v2", ByteSize: 100}, nil
	})
	if err != nil || hit || v2.Index != "fresh-v2" {
		t.Fatalf("expected fresh-v2 after invalidate, got (%+v, %v, %v)", v2, hit, err)
	}

	close(releaseStale)
	<-staleDone

	// Cache must still serve fresh-v2, never stale-v1.
	vCheck, hit, err := cache.GetOrLoad(context.Background(), kA1, func(context.Context) (NativeIndexValue, error) {
		t.Fatal("unexpected loader call; fresh-v2 should remain cached")
		return NativeIndexValue{}, nil
	})
	if err != nil || !hit || vCheck.Index != "fresh-v2" {
		t.Fatalf("stale flight overwrote cache: (%+v, %v, %v)", vCheck, hit, err)
	}
}

func TestNativeSegmentRingLRUByteBudgetPassthroughAndTTL(t *testing.T) {
	clock := newFakeNativeClock(time.Unix(1_700_000_000, 0))
	ring := NewNativeSegmentRing(NativeSegmentRingOptions{
		MaxBytes: 256,
		TTL:      5 * time.Minute,
		Now:      clock.Now,
	})

	segKey := func(src string, num int) NativeSegmentKey {
		return NativeSegmentKey{
			SourceIdentity:   src,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			TrackMode:        "av",
			SegmentSeconds:   6,
			SegmentNumber:    num,
		}
	}
	mkBuild := func(fill byte, n int, etag string) func(context.Context) (NativeSegmentValue, error) {
		return func(context.Context) (NativeSegmentValue, error) {
			return NativeSegmentValue{
				Data:    bytes.Repeat([]byte{fill}, n),
				ETag:    etag,
				ModTime: clock.Now(),
			}, nil
		}
	}

	// Fill 200/256 bytes with seg 0 and seg 1.
	s0, hit, err := ring.GetOrBuild(context.Background(), segKey("s1", 0), mkBuild('a', 100, `"e0"`))
	if err != nil || hit || len(s0.Data) != 100 || s0.ETag != `"e0"` {
		t.Fatalf("seg0 build = (%d, %q, %v, %v)", len(s0.Data), s0.ETag, hit, err)
	}
	if _, hit, err = ring.GetOrBuild(context.Background(), segKey("s1", 1), mkBuild('b', 100, `"e1"`)); err != nil || hit {
		t.Fatalf("seg1 build failed: hit=%v err=%v", hit, err)
	}

	// Touch seg 0 so seg 1 becomes the LRU tail.
	if _, hit, err = ring.GetOrBuild(context.Background(), segKey("s1", 0), func(context.Context) (NativeSegmentValue, error) {
		t.Fatal("seg0 should hit ring")
		return NativeSegmentValue{}, nil
	}); err != nil || !hit {
		t.Fatalf("expected seg0 hit: hit=%v err=%v", hit, err)
	}

	// Adding seg 2 (100 bytes) evicts seg 1, keeping seg 0 + seg 2 = 200 bytes.
	if _, hit, err = ring.GetOrBuild(context.Background(), segKey("s1", 2), mkBuild('c', 100, `"e2"`)); err != nil || hit {
		t.Fatalf("seg2 build failed: hit=%v err=%v", hit, err)
	}
	if m := ring.Metrics(); m.Entries != 2 || m.Bytes != 200 || m.Evictions != 1 {
		t.Fatalf("unexpected ring metrics after eviction: %+v", m)
	}

	// Oversized segment (300 > 256 bytes) passes through gracefully without evicting seg 0 or seg 2.
	big, hit, err := ring.GetOrBuild(context.Background(), segKey("s1", 99), mkBuild('z', 300, `"big"`))
	if err != nil || hit || len(big.Data) != 300 || big.ETag != `"big"` {
		t.Fatalf("oversized segment passthrough failed: len=%d hit=%v err=%v", len(big.Data), hit, err)
	}
	if m := ring.Metrics(); m.Entries != 2 || m.Bytes != 200 || m.Evictions != 1 {
		t.Fatalf("oversized segment evicted existing entries: %+v", m)
	}

	// Advance past TTL -> seg 0 expires and rebuilds.
	clock.Advance(6 * time.Minute)
	var rebuilt atomic.Int32
	s0New, hit, err := ring.GetOrBuild(context.Background(), segKey("s1", 0), func(context.Context) (NativeSegmentValue, error) {
		rebuilt.Add(1)
		return NativeSegmentValue{Data: bytes.Repeat([]byte{'x'}, 80), ETag: `"e0-v2"`}, nil
	})
	if err != nil || hit || rebuilt.Load() != 1 || s0New.ETag != `"e0-v2"` {
		t.Fatalf("expected seg0 rebuild after TTL, got hit=%v rebuilt=%d etag=%q err=%v", hit, rebuilt.Load(), s0New.ETag, err)
	}
}

func TestNativeSegmentRingSingleflightCancellationAndInvalidateSource(t *testing.T) {
	ring := NewNativeSegmentRing()
	key := NativeSegmentKey{
		SourceIdentity:   "src-ring-sf",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		TrackMode:        "av",
		SegmentSeconds:   6,
		SegmentNumber:    4,
	}

	const viewers = 24
	started := make(chan struct{})
	release := make(chan struct{})
	var builds atomic.Int32

	buildFn := func(ctx context.Context) (NativeSegmentValue, error) {
		if builds.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return NativeSegmentValue{Data: []byte("moofmdat"), ETag: `"seg4"`}, nil
		case <-ctx.Done():
			return NativeSegmentValue{}, ctx.Err()
		}
	}

	var wg sync.WaitGroup
	errs := make(chan error, viewers)

	// Leader with a cancelable context to verify cancellation isolation under coalescing.
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErrCh := make(chan error, 1)
	go func() {
		_, _, err := ring.GetOrBuild(leaderCtx, key, buildFn)
		leaderErrCh <- err
	}()
	<-started

	for i := 1; i < viewers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			val, hit, err := ring.GetOrBuild(context.Background(), key, buildFn)
			if err != nil || hit || string(val.Data) != "moofmdat" {
				errs <- fmt.Errorf("viewer got (%q, %v, %v)", string(val.Data), hit, err)
			}
		}()
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ring.Metrics().Coalesced == viewers-1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel leader; remaining 23 viewers must still complete on the single shared build.
	cancelLeader()
	if err := <-leaderErrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected leader context.Canceled, got %v", err)
	}

	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	if builds.Load() != 1 {
		t.Fatalf("expected 1 segment build, got %d", builds.Load())
	}
	m := ring.Metrics()
	if m.Entries != 1 || m.Bytes != 8 || m.Misses != 1 || m.Coalesced != viewers-1 {
		t.Fatalf("unexpected ring metrics: %+v", m)
	}

	// Add a segment for another source, then invalidate only src-ring-sf.
	otherKey := key
	otherKey.SourceIdentity = "src-other"
	if _, _, err := ring.GetOrBuild(context.Background(), otherKey, func(context.Context) (NativeSegmentValue, error) {
		return NativeSegmentValue{Data: []byte("1234"), ETag: `"other"`}, nil
	}); err != nil {
		t.Fatal(err)
	}
	ring.InvalidateSource("src-ring-sf")
	if m := ring.Metrics(); m.Entries != 1 || m.Bytes != 4 {
		t.Fatalf("expected only src-other to remain after InvalidateSource, got %+v", m)
	}
}

func TestNativeCachesErrorAndPanicDoNotPoisonCache(t *testing.T) {
	idxCache := NewNativeIndexCache()
	segRing := NewNativeSegmentRing()

	idxKey := NativeIndexKey{SourceIdentity: "src-err", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6}
	segKey := NativeSegmentKey{SourceIdentity: "src-err", VideoStreamIndex: 0, AudioStreamIndex: 1, TrackMode: "av", SegmentSeconds: 6, SegmentNumber: 0}

	wantErr := errors.New("boom")
	if _, _, err := idxCache.GetOrLoad(context.Background(), idxKey, func(context.Context) (NativeIndexValue, error) {
		return NativeIndexValue{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("expected loader error, got %v", err)
	}
	if _, _, err := idxCache.GetOrLoad(context.Background(), idxKey, func(context.Context) (NativeIndexValue, error) {
		panic("unexpected index panic")
	}); err == nil {
		t.Fatal("expected error from recovered index loader panic")
	}
	if _, hit, err := idxCache.GetOrLoad(context.Background(), idxKey, func(context.Context) (NativeIndexValue, error) {
		return NativeIndexValue{Index: "ok", ByteSize: 32}, nil
	}); err != nil || hit {
		t.Fatalf("retry after error/panic failed: hit=%v err=%v", hit, err)
	}

	if _, _, err := segRing.GetOrBuild(context.Background(), segKey, func(context.Context) (NativeSegmentValue, error) {
		return NativeSegmentValue{}, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("expected builder error, got %v", err)
	}
	if _, _, err := segRing.GetOrBuild(context.Background(), segKey, func(context.Context) (NativeSegmentValue, error) {
		panic("unexpected segment panic")
	}); err == nil {
		t.Fatal("expected error from recovered segment builder panic")
	}
	if _, hit, err := segRing.GetOrBuild(context.Background(), segKey, func(context.Context) (NativeSegmentValue, error) {
		return NativeSegmentValue{Data: []byte("ok")}, nil
	}); err != nil || hit {
		t.Fatalf("segment retry after error/panic failed: hit=%v err=%v", hit, err)
	}
}
