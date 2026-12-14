package compute

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

// TestSchedulerDeadlineSchedulingTightContextAndBoundedCrossClassFairness
// verifies that:
//  1. Within the same class, a request with a tighter context deadline is
//     promoted ahead of later-deadline waiters.
//  2. Across classes, a deadline-urgent seek waiter is rescued before expiring,
//     while maxUrgentCrossClassBurst strictly prevents a flood of short-deadline
//     continuous seeks from starving normal sequential playback.
func TestSchedulerDeadlineSchedulingTightContextAndBoundedCrossClassFairness(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	var (
		mu    sync.Mutex
		order []int64
	)
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			mu.Lock()
			order = append(order, req.AssetID)
			mu.Unlock()
			return emitTestBatch(runCtx, req, 1, 0, nil, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  1,
		BatchSegments: 1,
		QueueTimeout:  4 * time.Second,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	// Prime sessions 301..303 as continuous scrubbers so their next jump enters
	// slotClassContinuousSeek.
	for _, sid := range []int64{301, 302, 303} {
		if _, err := sched.FetchSegment(ctx, testSegReq(sid, 900+sid, 5, true)); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 2*time.Second, "prime drain", func() bool { return sched.Stats().UsedSlots == 0 })
	}
	mu.Lock()
	order = nil
	mu.Unlock()

	release := holdSchedulerSlot(t, sched)

	enqueueWithCtx := func(reqCtx context.Context, sessID, assetID int64, seg int, seek bool, wantWaiters int) <-chan error {
		done := make(chan error, 1)
		go func() {
			req := testSegReq(sessID, assetID, seg, seek)
			req.IntentRevision = 2
			_, err := sched.FetchSegment(reqCtx, req)
			done <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter queued", func() bool { return sched.Stats().ForegroundWaiters == wantWaiters })
		return done
	}

	// Short deadline enters the urgent zone (< min(QueueTimeout/4, 250ms)).
	urgentCtx1, uCancel1 := context.WithTimeout(ctx, 180*time.Millisecond)
	defer uCancel1()
	urgentCtx2, uCancel2 := context.WithTimeout(ctx, 200*time.Millisecond)
	defer uCancel2()
	urgentCtx3, uCancel3 := context.WithTimeout(ctx, 220*time.Millisecond)
	defer uCancel3()
	urgentSeqCtx, uSeqCancel := context.WithTimeout(ctx, 240*time.Millisecond)
	defer uSeqCancel()

	dones := []<-chan error{
		// Normal sequential #1 (4s QueueTimeout).
		enqueueWithCtx(ctx, 101, 11, 0, false, 1),
		// Urgent sequential #2 (240ms ctx deadline) — must promote ahead of #1.
		enqueueWithCtx(urgentSeqCtx, 102, 12, 0, false, 2),
		// Flood of 3 urgent continuous seeks (180ms, 200ms, 220ms).
		enqueueWithCtx(urgentCtx1, 301, 31, 40, true, 3),
		enqueueWithCtx(urgentCtx2, 302, 32, 44, true, 4),
		enqueueWithCtx(urgentCtx3, 303, 33, 48, true, 5),
	}

	release()
	for i, d := range dones {
		if err := awaitBatchEvent(t, d); err != nil {
			t.Fatalf("request %d failed: %v", i, err)
		}
	}
	waitForCondition(t, 2*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ForegroundWaiters == 0
	})

	mu.Lock()
	got := append([]int64(nil), order...)
	mu.Unlock()

	// Asset 31 (180ms slack < Asset 12's 240ms slack) receives at most one
	// bounded cross-class rescue, immediately followed by urgent sequential 12,
	// and normal sequential 11 is NOT starved behind the remaining urgent scrubs
	// (32, 33): at most 1 cross-class rescue occurs before sequential 11 runs.
	idx11 := slices.Index(got, 11)
	idx12 := slices.Index(got, 12)
	idx31 := slices.Index(got, 31)
	idx32 := slices.Index(got, 32)
	idx33 := slices.Index(got, 33)
	if idx12 < 0 || idx11 < 0 || idx31 < 0 || idx32 < 0 || idx33 < 0 {
		t.Fatalf("missing completed assets in order %v", got)
	}
	if idx12 >= idx11 {
		t.Fatalf("expected urgent sequential 12 before normal sequential 11, got order %v", got)
	}
	if idx31 > 1 {
		t.Fatalf("expected tightest urgent seek 31 rescued early, got order %v", got)
	}
	if idx11 > max(idx32, idx33) {
		t.Fatalf("normal sequential 11 starved behind flood of urgent continuous seeks: order=%v", got)
	}
	if st := sched.Stats(); st.DeadlinePromotions < 1 {
		t.Fatalf("expected DeadlinePromotions >= 1, got %+v", st)
	}
}

// TestSchedulerObservableSharedDemandAndSequentialContinuationPriority verifies
// within-class priority for:
//   - coalesced shared cold starts (more concurrent foreground viewers),
//   - active sequential continuations (batch boundary misses), and
//   - lower estimated compute cost (audio / short batch vs 4-segment video batch),
//
// while ensuring solo and heavier requests still complete without starvation.
func TestSchedulerObservableSharedDemandAndSequentialContinuationPriority(t *testing.T) {
	t.Run("shared_cold_start_demand_and_cancel_accounting", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		var (
			mu    sync.Mutex
			order []int64
		)
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				mu.Lock()
				order = append(order, req.AssetID)
				mu.Unlock()
				return emitTestBatch(runCtx, req, 1, 2*time.Millisecond, nil, emit)
			},
		}
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  1,
			BatchSegments: 1,
			QueueTimeout:  4 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		release := holdSchedulerSlot(t, sched)

		// Enqueue solo viewer for Asset 1 first.
		soloDone := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(ctx, testSegReq(101, 1, 0, false))
			soloDone <- err
		}()
		waitForCondition(t, 2*time.Second, "solo queued", func() bool { return sched.Stats().ForegroundWaiters == 1 })

		// Enqueue starter for Asset 2, then coalesce 2 peers (plus 1 canceled peer).
		sharedStarterDone := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(ctx, testSegReq(201, 2, 0, false))
			sharedStarterDone <- err
		}()
		waitForCondition(t, 2*time.Second, "asset2 starter queued", func() bool { return sched.Stats().ForegroundWaiters == 2 })

		peer1Done := make(chan error, 1)
		peer2Done := make(chan error, 1)
		for idx, ch := range []chan error{peer1Done, peer2Done} {
			sid := int64(202 + idx)
			go func(id int64, out chan error) {
				_, err := sched.FetchSegment(ctx, testSegReq(id, 2, 0, false))
				out <- err
			}(sid, ch)
		}
		waitForCondition(t, 2*time.Second, "2 peers coalesced", func() bool { return sched.Stats().CoalescedWaits >= 2 })

		// A canceled coalesced peer must cleanly release its demand count.
		cancelPeerCtx, cancelPeer := context.WithCancel(ctx)
		cancelPeerDone := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(cancelPeerCtx, testSegReq(299, 2, 0, false))
			cancelPeerDone <- err
		}()
		waitForCondition(t, 2*time.Second, "3rd peer coalesced", func() bool { return sched.Stats().CoalescedWaits >= 3 })
		cancelPeer()
		if err := awaitBatchEvent(t, cancelPeerDone); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled coalesced peer err = %v, want context.Canceled", err)
		}

		// Verify live demandCount on Asset 2's waiter is accurately 3 (starter + 2 live peers).
		sched.mu.RLock()
		a2Sess := sched.sessions[sessionLaneKey{sessionID: 201, lane: "video"}]
		gotDemand := 0
		if a2Sess != nil && a2Sess.waiter != nil {
			gotDemand = a2Sess.waiter.demandCount
		}
		sched.mu.RUnlock()
		if gotDemand != 3 {
			t.Fatalf("asset 2 waiter demandCount = %d, want 3", gotDemand)
		}

		release()
		for _, ch := range []chan error{soloDone, sharedStarterDone, peer1Done, peer2Done} {
			if err := awaitBatchEvent(t, ch); err != nil {
				t.Fatal(err)
			}
		}

		mu.Lock()
		got := append([]int64(nil), order...)
		mu.Unlock()
		if want := []int64{2, 1}; !slices.Equal(got, want) {
			t.Fatalf("shared-demand admission order = %v, want %v", got, want)
		}
		if st := sched.Stats(); st.DeadlinePromotions < 1 {
			t.Fatalf("expected DeadlinePromotions >= 1, got %+v", st)
		}
	})

	t.Run("sequential_continuation_and_cost_aware_within_class", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		cache, err := segcache.NewRingStore(8<<20, "")
		if err != nil {
			t.Fatal(err)
		}
		defer cache.Close()

		var (
			mu    sync.Mutex
			order []int64
		)
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				mu.Lock()
				order = append(order, req.AssetID)
				mu.Unlock()
				return emitTestBatch(runCtx, req, 4, 0, nil, emit)
			},
		}
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:  1,
			BatchSegments: 4,
			QueueTimeout:  4 * time.Second,
			SeekDebounce:  -1,
			IdleTimeout:   -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = sched.Close() }()

		// Seed realistic observed segment costs (video 80ms vs audio 8ms).
		sched.recordSegCost(ModeWindowCMAF, 80*time.Millisecond)
		sched.recordSegCost(ModeAudioCMAF, 8*time.Millisecond)

		// Prime Session 101 on seg 0..1 (below the 50% prefetch watermark) so batch
		// [0..3] completes while seg 4 stays cold as an active sequential continuation.
		for seg := range 2 {
			if _, err := sched.FetchSegment(ctx, testSegReq(101, 10, seg, false)); err != nil {
				t.Fatal(err)
			}
		}
		waitForCondition(t, 2*time.Second, "prime drain", func() bool { return sched.Stats().UsedSlots == 0 })
		mu.Lock()
		order = nil
		mu.Unlock()

		release := holdSchedulerSlot(t, sched)

		// 1. Fresh cold 4-seg video batch (Asset 20).
		coldDone := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(ctx, testSegReq(102, 20, 0, false))
			coldDone <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter 1", func() bool { return sched.Stats().ForegroundWaiters == 1 })

		// 2. Active sequential continuation hitting batch boundary seg 4 (Asset 10).
		contDone := make(chan error, 1)
		go func() {
			_, err := sched.FetchSegment(ctx, testSegReq(101, 10, 4, false))
			contDone <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter 2", func() bool { return sched.Stats().ForegroundWaiters == 2 })

		// 3. Low-cost audio cold start (Asset 30, 8ms/seg vs 80ms/seg video).
		audioDone := make(chan error, 1)
		go func() {
			req := testSegReq(103, 30, 0, false)
			req.Mode = ModeAudioCMAF
			req.Track = "audio-0"
			_, err := sched.FetchSegment(ctx, req)
			audioDone <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter 3", func() bool { return sched.Stats().ForegroundWaiters == 3 })

		release()
		for _, ch := range []chan error{coldDone, contDone, audioDone} {
			if err := awaitBatchEvent(t, ch); err != nil {
				t.Fatal(err)
			}
		}

		mu.Lock()
		got := append([]int64(nil), order...)
		mu.Unlock()
		// Both active sequential continuation (10) and low-cost audio (30) beat
		// the cold 4-segment video batch (20), while 20 still completes cleanly.
		if slices.Index(got, 10) >= slices.Index(got, 20) {
			t.Fatalf("expected sequential continuation 10 before cold video batch 20, got %v", got)
		}
		if slices.Index(got, 30) >= slices.Index(got, 20) {
			t.Fatalf("expected low-cost audio 30 before heavy 4-seg video batch 20, got %v", got)
		}
	})
}

// TestSchedulerDeadlineUrgencyNeverInterruptsSharedProducer verifies that an
// urgent queued foreground request never interrupts or trims an active shared
// producer before every subscribed peer receives its demanded segment.
func TestSchedulerDeadlineUrgencyNeverInterruptsSharedProducer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	started, proceed := make(chan struct{}), make(chan struct{})
	var emittedSegs atomic.Int32
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			var onEmit func(int)
			if req.AssetID == 1 && req.SegmentIndex == 10 {
				close(started)
				select {
				case <-proceed:
				case <-runCtx.Done():
					return runCtx.Err()
				}
				onEmit = func(int) { emittedSegs.Add(1) }
			}
			return emitTestBatch(runCtx, req, 4, 2*time.Millisecond, onEmit, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  1,
		BatchSegments: 4,
		QueueTimeout:  4 * time.Second,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	ownerDone := make(chan error, 1)
	go func() {
		got, err := sched.FetchSegment(ctx, testSegReq(1, 1, 10, true))
		if err == nil && string(got) != "a1-s10" {
			err = fmt.Errorf("owner got %q, want a1-s10", got)
		}
		ownerDone <- err
	}()
	awaitBatchEvent(t, started)

	peerDone := make(chan error, 1)
	go func() {
		got, err := sched.FetchSegment(ctx, testSegReq(2, 1, 11, false))
		if err == nil && string(got) != "a1-s11" {
			err = fmt.Errorf("peer got %q, want a1-s11", got)
		}
		peerDone <- err
	}()
	waitForCondition(t, 2*time.Second, "peer subscribed", func() bool { return sched.Stats().CoalescedWaits > 0 })

	urgentCtx, uCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer uCancel()
	urgentDone := make(chan error, 1)
	go func() {
		got, err := sched.FetchSegment(urgentCtx, testSegReq(3, 2, 0, false))
		if err == nil && string(got) != "a2-s0" {
			err = fmt.Errorf("urgent got %q, want a2-s0", got)
		}
		urgentDone <- err
	}()
	waitForCondition(t, 2*time.Second, "urgent queued", func() bool { return sched.Stats().ForegroundWaiters == 1 })

	close(proceed)
	for _, ch := range []chan error{ownerDone, peerDone, urgentDone} {
		if err := awaitBatchEvent(t, ch); err != nil {
			t.Fatal(err)
		}
	}
	if got := emittedSegs.Load(); got != 2 {
		t.Fatalf("shared producer emitted %d segments, want exactly 2 (seg 10 + peer seg 11, yielding seg 12..13)", got)
	}
}

// TestSchedulerMixedSoftwareContentionDeadlineMetrics runs a reproducible
// saturated mixed workload mirroring the software 2-slot / 1-sequential /
// 3-jumper contention shape (including extra lookahead cost when a SeekByTime
// jump is not clamped to 1 segment) and asserts bounded sequential latency,
// zero ErrPoolBusy, and zero unconsumed speculative segments.
func TestSchedulerMixedSoftwareContentionDeadlineMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	const (
		maxSlots  = 2
		batchSize = 4
		seqCount  = 16
		jumpers   = 3
		segDelay  = 12 * time.Millisecond
		// Models software encoder lookahead flush overhead when a SeekByTime job
		// starts unbounded (MaxBatchSegments != 1) instead of via boundSoftwareJump.
		unboundedJumpPenalty = 8 * time.Millisecond
	)
	jumpTargets := []int{20, 4, 32, 12, 28, 8, 36, 16}

	var (
		inFlight, peak, emittedSegs, unboundedJumps atomic.Int32
	)
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			cur := inFlight.Add(1)
			for prev := peak.Load(); cur > prev && !peak.CompareAndSwap(prev, cur); prev = peak.Load() {
			}
			defer inFlight.Add(-1)

			delay := segDelay
			if req.SeekByTime && req.MaxBatchSegments != 1 {
				unboundedJumps.Add(1)
				delay += unboundedJumpPenalty
			}
			return emitTestBatch(runCtx, req, batchSize, delay, func(int) {
				emittedSegs.Add(1)
			}, emit)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  maxSlots,
		BatchSegments: batchSize,
		QueueTimeout:  8 * time.Second,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	var (
		latMu         sync.Mutex
		seqMS, seekMS []float64
		start         = make(chan struct{})
		wg            sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for seg := range seqCount {
			t0 := time.Now()
			got, err := sched.FetchSegment(ctx, testSegReq(1, 1, seg, false))
			if err != nil {
				t.Errorf("seq seg %d: %v", seg, err)
				return
			}
			if string(got) != fmt.Sprintf("a1-s%d", seg) {
				t.Errorf("seq seg %d got %q", seg, got)
				return
			}
			latMu.Lock()
			seqMS = append(seqMS, float64(time.Since(t0).Microseconds())/1000.0)
			latMu.Unlock()
		}
		sched.ReleaseSessionIntent(1, 1)
	}()

	for j := range jumpers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			id := int64(2 + idx)
			for step, seg := range jumpTargets {
				req := testSegReq(id, id, seg, true)
				req.IntentRevision = int64(step + 1)
				t0 := time.Now()
				got, err := sched.FetchSegment(ctx, req)
				if err != nil {
					t.Errorf("jumper %d step %d seg %d: %v", idx, step, seg, err)
					return
				}
				if string(got) != fmt.Sprintf("a%d-s%d", id, seg) {
					t.Errorf("jumper %d seg %d got %q", idx, seg, got)
					return
				}
				latMu.Lock()
				seekMS = append(seekMS, float64(time.Since(t0).Microseconds())/1000.0)
				latMu.Unlock()
			}
			sched.ReleaseSessionIntent(id, int64(len(jumpTargets)))
		}(j)
	}

	t0 := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(t0)

	waitForCondition(t, 3*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0 && st.ForegroundWaiters == 0
	})
	st := sched.Stats()
	wantRequested := int32(seqCount + jumpers*len(jumpTargets))
	if st.PoolBusyRejects != 0 || peak.Load() > maxSlots {
		t.Fatalf("invariant violation: peak=%d stats=%+v", peak.Load(), st)
	}
	if emittedSegs.Load() != wantRequested {
		t.Fatalf("emitted %d segments, want exact requested %d (zero unconsumed)", emittedSegs.Load(), wantRequested)
	}
	seqP95 := percentileMS(seqMS, 0.95)
	t.Logf("PHASE1_SW_MIXED slots=%d elapsed_ms=%d seq_p50_ms=%.2f seq_p95_ms=%.2f seek_p50_ms=%.2f seek_p95_ms=%.2f emitted=%d requested=%d unbounded_jumps=%d deadline_promotions=%d seek_yields=%d",
		maxSlots, elapsed.Milliseconds(), percentileMS(seqMS, 0.50), seqP95,
		percentileMS(seekMS, 0.50), percentileMS(seekMS, 0.95),
		emittedSegs.Load(), wantRequested, unboundedJumps.Load(),
		st.DeadlinePromotions, st.SeekSlotYields+st.SeekLookaheadYields)
}

func BenchmarkSchedulerDeadlineContention(b *testing.B) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer cache.Close()
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			return emitTestBatch(runCtx, req, 4, 400*time.Microsecond, nil, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		QueueTimeout:  8 * time.Second,
		SeekDebounce:  -1,
		IdleTimeout:   -1,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer sched.Close()

	var opSeq atomic.Uint64
	var seqNS, seqN, seekNS, seekN atomic.Int64
	noop := func([]byte) error { return nil }
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := opSeq.Add(1)
			t0 := time.Now()
			if n%4 == 0 {
				id := int64(100 + n%2)
				reqCtx := ctx
				var cancel context.CancelFunc
				if n%16 == 0 {
					reqCtx, cancel = context.WithTimeout(ctx, 200*time.Millisecond)
				}
				_, _, err := sched.StreamSegment(reqCtx, testSegReq(id, id, int((n/4)%500), false), noop)
				if cancel != nil {
					cancel()
				}
				if err != nil && !errors.Is(err, ErrPreempted) && !errors.Is(err, context.DeadlineExceeded) {
					b.Errorf("seq: %v", err)
					return
				}
				seqNS.Add(time.Since(t0).Nanoseconds())
				seqN.Add(1)
			} else {
				id := int64(200 + n%6)
				req := testSegReq(id, id, int((n*17)%1000), true)
				req.IntentRevision = int64(n)
				_, _, err := sched.StreamSegment(ctx, req, noop)
				if err != nil && !errors.Is(err, ErrPreempted) {
					b.Errorf("seek: %v", err)
					return
				}
				seekNS.Add(time.Since(t0).Nanoseconds())
				seekN.Add(1)
			}
		}
	})
	b.StopTimer()
	st := sched.Stats()
	if n := seqN.Load(); n > 0 {
		b.ReportMetric(float64(seqNS.Load())/float64(n)/1e6, "seq_ms/op")
	}
	if n := seekN.Load(); n > 0 {
		b.ReportMetric(float64(seekNS.Load())/float64(n)/1e6, "seek_ms/op")
	}
	b.ReportMetric(float64(st.DeadlinePromotions), "deadline_promotions")
}

// TestRemoteReuseKeyDeterminismAndSensitivity verifies canonical cross-node
// key invariance across node-local fields and sensitivity across asset,
// revision, spec, and aligned segment window.
func TestUrgentSequentialBurstStillServesOrdinarySeek(t *testing.T) {
	now := time.Now()
	s := &Scheduler{now: func() time.Time { return now }}
	seek := s.enqueueSlotWaiterLocked(slotDemandSpec{class: slotClassSeek, hardDeadline: now.Add(time.Minute)}, now)
	for range maxSeqUrgentBurst + 2 {
		s.enqueueSlotWaiterLocked(slotDemandSpec{class: slotClassSequential, hardDeadline: now.Add(time.Millisecond)}, now)
	}
	for range maxSeqUrgentBurst + 1 {
		if s.pickNextWaiterLocked() == seek {
			return
		}
	}
	t.Fatal("urgent playback bypassed the seek fairness ceiling")
}
