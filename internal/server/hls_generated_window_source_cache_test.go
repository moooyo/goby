package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func generatedWindowSourceCacheTestKey(identity string) hlsGeneratedWindowSourceCacheKey {
	return hlsGeneratedWindowSourceCacheKey{
		sourceIdentity:   identity,
		videoStreamIndex: 0,
		segmentSeconds:   6,
		durationTicks:    100 * media.TicksPerSecond,
		segmentType:      "fmp4",
		toolPath:         "/usr/bin/ffprobe",
	}
}

func generatedWindowSourceCacheTestEvidence(identity string) hlsGeneratedWindowSourceEvidence {
	timeline, _ := transcode.BuildTimeline(100*media.TicksPerSecond, 6, nil, false)
	last := timeline.Segments[len(timeline.Segments)-1]
	return hlsGeneratedWindowSourceEvidence{
		endpoint: transcode.GeneratedSourceEndpointCertificate{
			SourceIdentity: identity,
			DurationTicks:  100 * media.TicksPerSecond,
		},
		timeline:  timeline,
		zeroRange: transcode.GeneratedSourceRange{StartTicks: 0, EndTicks: 6 * media.TicksPerSecond, FrameCount: 144},
		tailRange: transcode.GeneratedSourceRange{StartTicks: last.StartTicks, EndTicks: last.StartTicks + last.DurationTicks, FrameCount: 96},
	}
}

func TestHLSGeneratedWindowSourceCacheSingleflightCoalescesAndRecoversFromLeaderCancel(t *testing.T) {
	cache := newHLSGeneratedWindowSourceCache()
	key := generatedWindowSourceCacheTestKey("source-a")
	want := generatedWindowSourceCacheTestEvidence("source-a")

	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	var wg sync.WaitGroup
	results := make([]hlsGeneratedWindowSourceEvidence, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.getOrProbe(context.Background(), key, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
				if calls.Add(1) == 1 {
					close(started)
				}
				<-release
				return want, nil
			})
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("concurrent callers ran %d probes, want 1", calls.Load())
	}
	for i := range 2 {
		if errs[i] != nil || results[i].endpoint.SourceIdentity != want.endpoint.SourceIdentity ||
			len(results[i].timeline.Segments) != len(want.timeline.Segments) {
			t.Fatalf("caller %d got (%+v, %v)", i, results[i], errs[i])
		}
	}

	// Leader cancellation must not poison a live coalesced waiter.
	key2 := generatedWindowSourceCacheTestKey("source-b")
	want2 := generatedWindowSourceCacheTestEvidence("source-b")
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderEntered := make(chan struct{})
	peerDone := make(chan error, 1)
	var leaderCalls atomic.Int32

	go func() {
		_, _ = cache.getOrProbe(leaderCtx, key2, func(ctx context.Context) (hlsGeneratedWindowSourceEvidence, error) {
			leaderCalls.Add(1)
			close(leaderEntered)
			<-ctx.Done()
			return hlsGeneratedWindowSourceEvidence{}, ctx.Err()
		})
	}()
	<-leaderEntered

	go func() {
		got, err := cache.getOrProbe(context.Background(), key2, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
			leaderCalls.Add(1)
			return want2, nil
		})
		if err != nil || got.endpoint.SourceIdentity != want2.endpoint.SourceIdentity {
			peerDone <- errors.New("peer did not recover after leader cancellation")
			return
		}
		peerDone <- nil
	}()
	time.Sleep(15 * time.Millisecond)
	cancelLeader()
	if err := <-peerDone; err != nil {
		t.Fatal(err)
	}
	if leaderCalls.Load() != 2 {
		t.Fatalf("expected 2 probes (cancelled leader + peer takeover), got %d", leaderCalls.Load())
	}
}

func TestHLSGeneratedWindowSourceCacheEvictionTTLAndInvalidation(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cache := newHLSGeneratedWindowSourceCache()
	cache.now = func() time.Time { return now }
	cache.ttl = 5 * time.Minute

	// Probe errors must never be negatively cached.
	sentinel := errors.New("transient ffprobe failure")
	key := generatedWindowSourceCacheTestKey("source-err")
	if _, err := cache.getOrProbe(context.Background(), key, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
		return hlsGeneratedWindowSourceEvidence{}, sentinel
	}); !errors.Is(err, sentinel) {
		t.Fatalf("got err=%v, want sentinel", err)
	}
	if len(cache.entries) != 0 {
		t.Fatalf("transient error left %d cached entries", len(cache.entries))
	}

	// Populate up to max entries + 1 to verify LRU eviction.
	for i := 0; i <= hlsGeneratedWindowSourceCacheMaxEntries; i++ {
		now = now.Add(time.Second)
		k := generatedWindowSourceCacheTestKey(string(rune('A'+i/26)) + string(rune('a'+i%26)))
		ev := generatedWindowSourceCacheTestEvidence(k.sourceIdentity)
		if _, err := cache.getOrProbe(context.Background(), k, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
			return ev, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) != hlsGeneratedWindowSourceCacheMaxEntries {
		t.Fatalf("cache size=%d, want %d", len(cache.entries), hlsGeneratedWindowSourceCacheMaxEntries)
	}
	oldestKey := generatedWindowSourceCacheTestKey("Aa")
	if _, exists := cache.entries[oldestKey]; exists {
		t.Fatal("oldest LRU entry was not evicted")
	}

	// Verify explicit invalidation and TTL expiry.
	latestKey := generatedWindowSourceCacheTestKey("Cm")
	cache.invalidate(latestKey)
	if _, exists := cache.entries[latestKey]; exists {
		t.Fatal("invalidated entry remained in cache")
	}
	now = now.Add(10 * time.Minute)
	probes := 0
	reKey := generatedWindowSourceCacheTestKey("Ab")
	if _, err := cache.getOrProbe(context.Background(), reKey, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
		probes++
		return generatedWindowSourceCacheTestEvidence("Ab"), nil
	}); err != nil || probes != 1 {
		t.Fatalf("expired entry did not re-probe: probes=%d err=%v", probes, err)
	}
}

func TestHLSGeneratedWindowSourceCacheSlotRangesBounded(t *testing.T) {
	cache := newHLSGeneratedWindowSourceCache()
	key := generatedWindowSourceCacheTestKey("source-slots")
	ev := generatedWindowSourceCacheTestEvidence("source-slots")
	if _, err := cache.getOrProbe(context.Background(), key, func(context.Context) (hlsGeneratedWindowSourceEvidence, error) {
		return ev, nil
	}); err != nil {
		t.Fatal(err)
	}

	// Slot 0 and tail slot are pre-populated from graph evidence.
	if got, ok := cache.lookupSlotRange(key, 0, 0, 6*media.TicksPerSecond); !ok || got != ev.zeroRange {
		t.Fatalf("slot 0 lookup = (%+v, %t), want %+v", got, ok, ev.zeroRange)
	}
	lastNum := len(ev.timeline.Segments) - 1
	if got, ok := cache.lookupSlotRange(key, lastNum, ev.tailRange.StartTicks, ev.tailRange.EndTicks); !ok || got != ev.tailRange {
		t.Fatalf("tail lookup = (%+v, %t), want %+v", got, ok, ev.tailRange)
	}
	// Mismatched tick range must not hit.
	if _, ok := cache.lookupSlotRange(key, 0, 0, 5*media.TicksPerSecond); ok {
		t.Fatal("mismatched tick range unexpectedly matched cached slot")
	}

	// Remember mid-movie slots up to cap without unbounded growth.
	for i := 1; i <= hlsGeneratedWindowSourceCacheMaxSlotRanges+10; i++ {
		cache.rememberSlotRange(key, i+100, transcode.GeneratedSourceRange{
			StartTicks: int64(i) * media.TicksPerSecond,
			EndTicks:   int64(i+1) * media.TicksPerSecond,
		})
	}
	cache.mu.Lock()
	count := len(cache.entries[key].slotRanges)
	cache.mu.Unlock()
	if count > hlsGeneratedWindowSourceCacheMaxSlotRanges {
		t.Fatalf("slotRanges grew to %d, exceeds bound %d", count, hlsGeneratedWindowSourceCacheMaxSlotRanges)
	}
}
