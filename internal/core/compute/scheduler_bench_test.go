package compute

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type benchStreamRunner struct {
	payload []byte
	hold    bool
}

func (r *benchStreamRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, r.payload, true); err != nil {
		return err
	}
	if err := emitPart(req.SegmentIndex, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(req.SegmentIndex)}, r.payload, true); err != nil {
		return err
	}
	if r.hold {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func BenchmarkSchedulerWarmCacheHitParallel(b *testing.B) {
	const (
		numWarmSessions  = 128
		numAssets        = 16
		segsBelowWatermk = 4 // BatchSegments=8 -> watermark is 4
		batchSegments    = 8
	)

	runSub := func(b *testing.B, bgSessions int) {
		ctx := context.Background()
		cache, err := segcache.NewRingStore(64<<20, "")
		if err != nil {
			b.Fatalf("NewRingStore: %v", err)
		}
		payload := make([]byte, 1024)
		for i := range payload {
			payload[i] = byte(i)
		}

		// Pre-populate warm segcache for all warm-session assets and segments [0..segsBelowWatermk-1].
		for a := int64(1); a <= numAssets; a++ {
			for seg := 0; seg < segsBelowWatermk; seg++ {
				key := segcache.SegmentKey{
					Timeline:      segcache.Timeline{GridMS: defaultGridDurationMS},
					AssetID:       a,
					MediaRevision: 1,
					ProfileHash:   "1080p-h264",
					Track:         "video",
					Index:         seg,
				}
				if err := cache.Put(ctx, key, payload); err != nil {
					b.Fatalf("cache.Put: %v", err)
				}
			}
		}

		runner := &benchStreamRunner{payload: payload, hold: true}
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  max(bgSessions+16, 32),
			BatchSegments: batchSegments,
			IdleTimeout:   -1,
		})
		if err != nil {
			b.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		// Launch active background sessions on distinct assets so s.sessions and s.byStream are populated.
		if bgSessions > 0 {
			var bgWG sync.WaitGroup
			bgWG.Add(bgSessions)
			for i := 0; i < bgSessions; i++ {
				bgID := int64(10000 + i)
				bgReq := SegmentRequest{
					SessionID:       bgID,
					AssetID:         bgID,
					MediaRevision:   1,
					ProfileHash:     "1080p-h264",
					Track:           "video",
					SegmentIndex:    0,
					Mode:            ModeWindowCMAF,
					TotalDurationMS: 600000,
				}
				go func(req SegmentRequest) {
					defer bgWG.Done()
					_, _, _ = sched.StreamSegmentHandles(ctx, req, func(mediaframe.Header, *segcache.SegmentHandle) error { return nil })
				}(bgReq)
			}
			bgWG.Wait()
		}

		// Pre-build 128 session requests and warm their batchTracker entries (seg 0).
		reqs := make([]SegmentRequest, numWarmSessions)
		noopSink := func(mediaframe.Header, *segcache.SegmentHandle) error { return nil }
		for i := 0; i < numWarmSessions; i++ {
			reqs[i] = SegmentRequest{
				SessionID:       int64(i + 1),
				AssetID:         int64((i % numAssets) + 1),
				MediaRevision:   1,
				ProfileHash:     "1080p-h264",
				Track:           "video",
				SegmentIndex:    0,
				Mode:            ModeWindowCMAF,
				TotalDurationMS: 600000,
			}
			fromCache, _, err := sched.StreamSegmentHandles(ctx, reqs[i], noopSink)
			if err != nil || !fromCache {
				b.Fatalf("warmup session %d: fromCache=%v err=%v", i+1, fromCache, err)
			}
		}

		var rr atomic.Uint64
		b.ReportAllocs()
		b.ResetTimer()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				n := rr.Add(1) - 1
				req := reqs[n%numWarmSessions]
				req.SegmentIndex = int((n / numWarmSessions) % segsBelowWatermk)
				fromCache, _, err := sched.StreamSegmentHandles(ctx, req, noopSink)
				if err != nil || !fromCache {
					b.Errorf("StreamSegmentHandles: fromCache=%v err=%v", fromCache, err)
					return
				}
			}
		})
		b.StopTimer()
	}

	b.Run("WithBackgroundSessions", func(b *testing.B) {
		runSub(b, 16)
	})
	b.Run("NoActiveStreams", func(b *testing.B) {
		runSub(b, 0)
	})
}

func BenchmarkSchedulerConcurrentContinuousSeek(b *testing.B) {
	const numSessions = 256

	ctx := context.Background()
	cache, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		b.Fatalf("NewRingStore: %v", err)
	}
	payload := make([]byte, 256)
	for i := range payload {
		payload[i] = byte(i)
	}

	runner := &benchStreamRunner{payload: payload, hold: true}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:           numSessions * 2,
		IdleTimeout:            -1,
		LookaheadSegments:      6,
		MaxForwardSkipSegments: 1,
	})
	if err != nil {
		b.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	baseReqs := make([]SegmentRequest, numSessions)
	segCounters := make([]atomic.Int64, numSessions)
	noopSink := func(mediaframe.Header, *segcache.SegmentHandle) error { return nil }

	// Warm up all 256 active sessions across distinct streams.
	var warmWG sync.WaitGroup
	warmWG.Add(numSessions)
	for i := 0; i < numSessions; i++ {
		baseReqs[i] = SegmentRequest{
			SessionID:       int64(i + 1),
			AssetID:         int64(i + 1),
			MediaRevision:   1,
			ProfileHash:     "1080p-h264",
			Track:           "video",
			SegmentIndex:    0,
			Mode:            ModeWindowCMAF,
			TotalDurationMS: 360000000,
		}
		go func(idx int) {
			defer warmWG.Done()
			if _, _, err := sched.StreamSegmentHandles(ctx, baseReqs[idx], noopSink); err != nil {
				b.Errorf("warmup session %d: %v", idx+1, err)
			}
		}(i)
	}
	warmWG.Wait()
	if b.Failed() {
		return
	}

	var rr atomic.Uint64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			sessIdx := int((rr.Add(1) - 1) % numSessions)
			nextSeg := int(segCounters[sessIdx].Add(10))
			req := baseReqs[sessIdx]
			req.SegmentIndex = nextSeg
			_, _, err := sched.StreamSegmentHandles(ctx, req, noopSink)
			if err != nil && !errors.Is(err, ErrPreempted) {
				b.Errorf("seek session %d seg %d: %v", sessIdx+1, nextSeg, err)
				return
			}
		}
	})
	b.StopTimer()
}

func TestSchedulerPendingIndexAndActiveCountInvariants(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &benchStreamRunner{payload: []byte("seg-bytes"), hold: true}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  64,
		BatchSegments: 8,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}

	const numSessions = 16
	noopSink := func(mediaframe.Header, *segcache.SegmentHandle) error { return nil }
	var wg sync.WaitGroup
	for i := 0; i < numSessions; i++ {
		wg.Add(1)
		go func(id int64) {
			defer wg.Done()
			for step := 0; step < 5; step++ {
				req := SegmentRequest{
					SessionID:       id,
					AssetID:         id + int64(step%2)*100, // exercise streamIdentity changes on seek
					MediaRevision:   1,
					ProfileHash:     "1080p-h264",
					Track:           "video",
					SegmentIndex:    step * 10,
					Mode:            ModeWindowCMAF,
					TotalDurationMS: 600000,
				}
				if _, _, err := sched.StreamSegmentHandles(ctx, req, noopSink); err != nil && !errors.Is(err, ErrPreempted) {
					t.Errorf("session %d step %d: %v", id, step, err)
					return
				}
			}
		}(int64(i + 1))
	}
	wg.Wait()

	sched.mu.RLock()
	activeFromMap := 0
	for _, m := range sched.byStream {
		activeFromMap += len(m)
	}
	pendingLen := len(sched.pendingByStream)
	activeCount := int(sched.activeStreamsCount.Load())
	sched.mu.RUnlock()

	if pendingLen != 0 {
		t.Fatalf("pendingByStream leaked %d entries after seeks settled", pendingLen)
	}
	if activeCount != activeFromMap {
		t.Fatalf("activeStreamsCount = %d, byStream total = %d", activeCount, activeFromMap)
	}

	// Release half the sessions explicitly and verify activeStreamsCount decrements cleanly.
	for i := 1; i <= numSessions/2; i++ {
		sched.ReleaseSession(int64(i))
	}
	if got := sched.activeStreamsCount.Load(); got != int64(numSessions/2) {
		t.Fatalf("after releasing half: activeStreamsCount = %d, want %d", got, numSessions/2)
	}

	if err := sched.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	sched.mu.RLock()
	pendingAfterClose := len(sched.pendingByStream)
	byStreamAfterClose := len(sched.byStream)
	sched.mu.RUnlock()
	if pendingAfterClose != 0 || byStreamAfterClose != 0 || sched.activeStreamsCount.Load() != 0 {
		t.Fatalf("after Close: pendingByStream=%d byStream=%d activeStreamsCount=%d, want all 0",
			pendingAfterClose, byStreamAfterClose, sched.activeStreamsCount.Load())
	}
}
