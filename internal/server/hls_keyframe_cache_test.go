package server

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHLSKeyframeCacheSingleflightReuseAndRetirement(t *testing.T) {
	cache := newHLSKeyframeCache()
	key := hlsKeyframeCacheKey{
		itemID:           "item-1",
		sourceID:         "mediasource_item-1",
		sourceStamp:      "stamp-v1",
		videoStreamIndex: 0,
		durationTicks:    600_000_000,
		toolPath:         "/usr/bin/ffprobe",
		toolSize:         1024,
	}

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	probe := func(ctx context.Context) ([]int64, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []int64{0, 60_000_000, 120_000_000}, nil
	}

	var wg sync.WaitGroup
	results := make([][]int64, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = cache.getOrProbe(context.Background(), context.Background(), key, probe)
		}(i)
	}
	<-started
	time.Sleep(15 * time.Millisecond)
	close(release)
	wg.Wait()

	for i := range 2 {
		if errs[i] != nil {
			t.Fatalf("caller %d failed: %v", i, errs[i])
		}
		if !slices.Equal(results[i], []int64{0, 60_000_000, 120_000_000}) {
			t.Fatalf("caller %d keys = %v", i, results[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("concurrent cold callers ran probe %d times, want 1", calls.Load())
	}

	// Mutating caller slice must not corrupt cached keyframes.
	results[0][0] = 999
	cached, err := cache.getOrProbe(context.Background(), context.Background(), key, probe)
	if err != nil || !slices.Equal(cached, []int64{0, 60_000_000, 120_000_000}) || calls.Load() != 1 {
		t.Fatalf("cache hit failed or mutated: keys=%v err=%v calls=%d", cached, err, calls.Load())
	}

	// Retiring source evicts cached entry so next probe runs fresh.
	cache.retireSource("item-1", "mediasource_item-1")
	fresh, err := cache.getOrProbe(context.Background(), context.Background(), key, probe)
	if err != nil || !slices.Equal(fresh, []int64{0, 60_000_000, 120_000_000}) || calls.Load() != 2 {
		t.Fatalf("post-retirement probe = %v, err=%v, calls=%d (want 2)", fresh, err, calls.Load())
	}
}

func TestHLSKeyframeCacheKeepsSharedProbeAliveWhenOneWaiterCancels(t *testing.T) {
	cache := newHLSKeyframeCache()
	key := hlsKeyframeCacheKey{
		itemID:           "item-2",
		sourceID:         "mediasource_item-2",
		sourceStamp:      "stamp-v1",
		videoStreamIndex: 0,
		durationTicks:    600_000_000,
		toolPath:         "/usr/bin/ffprobe",
	}

	started := make(chan struct{})
	release := make(chan struct{})
	probe := func(ctx context.Context) ([]int64, error) {
		close(started)
		select {
		case <-release:
			return []int64{0, 30_000_000}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	ctxA, cancelA := context.WithCancel(context.Background())
	doneA := make(chan error, 1)
	go func() {
		_, err := cache.getOrProbe(ctxA, context.Background(), key, probe)
		doneA <- err
	}()
	<-started

	doneB := make(chan []int64, 1)
	errB := make(chan error, 1)
	go func() {
		keys, err := cache.getOrProbe(context.Background(), context.Background(), key, probe)
		doneB <- keys
		errB <- err
	}()
	time.Sleep(15 * time.Millisecond)

	// Cancel waiter A while waiter B is still waiting; shared probe must complete for B.
	cancelA()
	if err := <-doneA; err == nil {
		t.Fatal("expected cancelled error for waiter A")
	}
	close(release)
	if err := <-errB; err != nil {
		t.Fatalf("waiter B failed after waiter A cancelled: %v", err)
	}
	if keys := <-doneB; !slices.Equal(keys, []int64{0, 30_000_000}) {
		t.Fatalf("waiter B keys = %v", keys)
	}
}
