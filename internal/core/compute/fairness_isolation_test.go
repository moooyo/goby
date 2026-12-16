package compute

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func holdSchedulerSlot(t testing.TB, s *Scheduler) func() {
	t.Helper()
	s.mu.Lock()
	ok := s.tryFastAcquireForegroundSlotLocked()
	s.mu.Unlock()
	if !ok {
		t.Fatal("holdSchedulerSlot: no available pool slot")
	}
	var once sync.Once
	return func() { once.Do(func() { s.releaseSlot(false) }) }
}

func testSegReq(sessID, assetID int64, seg int, seek bool) SegmentRequest {
	return SegmentRequest{
		SessionID: sessID, IntentRevision: 1, AssetID: assetID, MediaRevision: 1,
		ProfileHash: "1080p", Track: "video", SegmentIndex: seg, SeekByTime: seek,
		GridDurationMS: 4000, TotalDurationMS: 400_000, Mode: ModeWindowCMAF,
	}
}

func emitTestBatch(ctx context.Context, req SegmentRequest, defaultBatch int, delay time.Duration, onEmit func(seg int), emit func(int, mediaframe.Header, []byte, bool) error) error {
	if err := emit(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
		return err
	}
	limit := defaultBatch
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
		limit = req.MaxBatchSegments
	}
	for i := range limit {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		seg := req.SegmentIndex + i
		if onEmit != nil {
			onEmit(seg)
		}
		if err := emit(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("a%d-s%d", req.AssetID, seg)), true); err != nil {
			return err
		}
	}
	return nil
}

func percentileMS(samples []float64, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]float64(nil), samples...)
	slices.Sort(cp)
	return cp[min(len(cp)-1, max(0, int(math.Floor(float64(len(cp)-1)*p))))]
}

func TestSchedulerEDFOrdersEarliestDeadlineBeforePrefetch(t *testing.T) {
	now := time.Now()
	s := &Scheduler{
		cfg: SchedulerConfig{MaxPoolSlots: 2, QueueTimeout: 10 * time.Second},
		now: func() time.Time { return now },
	}
	wLate := s.enqueueSlotWaiterLocked(slotDemandSpec{deadline: now.Add(5 * time.Second)}, now)
	wEarly := s.enqueueSlotWaiterLocked(slotDemandSpec{deadline: now.Add(1 * time.Second)}, now)
	wMid := s.enqueueSlotWaiterLocked(slotDemandSpec{deadline: now.Add(3 * time.Second)}, now)

	// Speculative prefetch must never acquire while any playhead demand waits.
	if s.tryAcquirePrefetchSlotLocked() {
		t.Fatal("prefetch acquired a slot while foreground waiters were queued")
	}
	if got := s.pickNextWaiterLocked(); got != wEarly {
		t.Fatalf("first EDF pick = %v, want earliest deadline", got)
	}
	if got := s.pickNextWaiterLocked(); got != wMid {
		t.Fatalf("second EDF pick = %v, want middle deadline", got)
	}
	if got := s.pickNextWaiterLocked(); got != wLate {
		t.Fatalf("third EDF pick = %v, want latest deadline", got)
	}
	if !s.tryAcquirePrefetchSlotLocked() {
		t.Fatal("expected prefetch to acquire once foreground queue drained")
	}
}

// TestSchedulerContinuousSeekYieldsSlotToSequentialPlayback verifies that a
// session preempting its own active stream yields its reused slot back to the
// fair arbiter when a sequential viewer is queued, preventing slot hoarding
// while still completing the seeker's settled target with zero ErrPoolBusy.
func TestSchedulerContinuousSeekYieldsSlotToSequentialPlayback(t *testing.T) {
	for _, seekByTime := range []bool{false, true} {
		t.Run(fmt.Sprintf("seek_by_time_%t", seekByTime), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()

			seeker0Started := make(chan struct{}, 1)
			seqStarted := make(chan struct{})
			var seqOnce sync.Once
			runner := &g4GatedRunner{
				onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
					if req.AssetID == 1 && req.SegmentIndex == 0 {
						select {
						case seeker0Started <- struct{}{}:
						default:
						}
						<-runCtx.Done()
						return runCtx.Err()
					}
					if req.AssetID == 2 {
						seqOnce.Do(func() { close(seqStarted) })
					}
					return emitTestBatch(runCtx, req, 4, 5*time.Millisecond, nil, emit)
				},
			}
			sched, err := NewScheduler(runner, cache, SchedulerConfig{
				MaxPoolSlots: 1, BatchSegments: 4, QueueTimeout: 4 * time.Second, IdleTimeout: -1,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sched.Close() }()

			seeker0Err := make(chan error, 1)
			go func() { _, err := sched.FetchSegment(ctx, testSegReq(101, 1, 0, false)); seeker0Err <- err }()
			awaitBatchEvent(t, seeker0Started)

			seqDone := make(chan error, 1)
			go func() {
				got, err := sched.FetchSegment(ctx, testSegReq(202, 2, 0, false))
				if err == nil && string(got) != "a2-s0" {
					err = fmt.Errorf("got %q, want a2-s0", got)
				}
				seqDone <- err
			}()
			waitForCondition(t, 2*time.Second, "sequential viewer queued", func() bool { return sched.Stats().ForegroundWaiters == 1 })

			seeker40Done := make(chan error, 1)
			go func() {
				req := testSegReq(101, 1, 40, seekByTime)
				req.IntentRevision = 2
				got, err := sched.FetchSegment(ctx, req)
				if err == nil && string(got) != "a1-s40" {
					err = fmt.Errorf("got %q, want a1-s40", got)
				}
				seeker40Done <- err
			}()

			awaitBatchEvent(t, seqStarted)
			if err := awaitBatchEvent(t, seqDone); err != nil {
				t.Fatalf("sequential viewer: %v", err)
			}
			if err := awaitBatchEvent(t, seeker0Err); !errors.Is(err, ErrPreempted) {
				t.Fatalf("preempted seg 0 err = %v, want ErrPreempted", err)
			}
			if err := awaitBatchEvent(t, seeker40Done); err != nil {
				t.Fatalf("settled seeker seg 40: %v", err)
			}
			waitForCondition(t, 2*time.Second, "drain", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0
			})
			if st := sched.Stats(); st.SeekSlotYields < 1 || st.PoolBusyRejects != 0 {
				t.Fatalf("unexpected stats after yield: %+v", st)
			}
		})
	}
}

// TestSchedulerWeightedFairnessOrderAndNoSeekerStarvation verifies bounded
// sequential priority, anti-starvation turns for seeks, and per-class FIFO
// preservation across cacheNotify bursts.
func TestSchedulerWeightedFairnessOrderAndNoSeekerStarvation(t *testing.T) {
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
		MaxPoolSlots: 1, BatchSegments: 1, QueueTimeout: 4 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	if _, err := sched.FetchSegment(ctx, testSegReq(201, 99, 5, true)); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, "prime drain", func() bool { return sched.Stats().UsedSlots == 0 })
	mu.Lock()
	order = nil
	mu.Unlock()

	release := holdSchedulerSlot(t, sched)
	enqueue := func(sessID, assetID int64, seg int, seek bool, wantWaiters int) <-chan error {
		done := make(chan error, 1)
		go func() {
			req := testSegReq(sessID, assetID, seg, seek)
			req.IntentRevision = 2
			_, err := sched.FetchSegment(ctx, req)
			done <- err
		}()
		waitForCondition(t, 2*time.Second, "waiter queued", func() bool { return sched.Stats().ForegroundWaiters == wantWaiters })
		return done
	}

	dones := []<-chan error{
		enqueue(201, 30, 50, true, 1), // continuous seek
		enqueue(202, 20, 40, true, 2), // isolated seek
		enqueue(101, 11, 0, false, 3), // sequential #1
		enqueue(102, 12, 0, false, 4), // sequential #2
		enqueue(103, 13, 0, false, 5), // sequential #3
		enqueue(104, 14, 0, false, 6), // sequential #4
	}
	for range 4 {
		sched.mu.Lock()
		for _, aid := range []int64{30, 20, 11, 12, 13, 14} {
			sched.notifyStreamLocked(streamIdentityFor(testSegReq(0, aid, 0, false)))
		}
		sched.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	release()
	for _, d := range dones {
		if err := awaitBatchEvent(t, d); err != nil {
			t.Fatal(err)
		}
	}

	mu.Lock()
	got := append([]int64(nil), order...)
	mu.Unlock()
	// Within the same non-urgent deadline band (identical QueueTimeout) and zero
	// barging across cacheNotify wakeups, steady sequential playback is protected
	// ahead of scrubbing jumps up to maxConsecutiveSeqPromotions (2) before
	// admitting the earliest jump so seekers never starve.
	if want := []int64{11, 12, 30, 13, 14, 20}; !slices.Equal(got, want) {
		t.Fatalf("weighted sequential-protected EDF admission order = %v, want %v", got, want)
	}
}

func TestSchedulerAffinityAwareEDFAndDedicatedAudioSlots(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	// 1. Warm-session affinity promotion within same non-urgent deadline band,
	//    bounded by maxConsecutiveAffinity so non-matching waiters never starve.
	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	sched, err := NewScheduler(&g4GatedRunner{}, cache, SchedulerConfig{
		MaxPoolSlots: 1, QueueTimeout: 10 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	sched.now = func() time.Time { return now }

	sched.mu.Lock()
	w1 := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(10 * time.Second), streamKey: "stream-B", isJump: true,
	}, now)
	w2 := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(10 * time.Second), streamKey: "stream-A", isJump: true,
	}, now)
	w3 := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(10 * time.Second), streamKey: "stream-A", isJump: true,
	}, now)
	w4 := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(10 * time.Second), streamKey: "stream-A", isJump: true,
	}, now)

	// Consecutive affinity wins capped at 2 for stream-A, then stream-B must run.
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != w2 {
		t.Fatalf("pick #1 = %v, want w2 (stream-A affinity #1)", got)
	}
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != w3 {
		t.Fatalf("pick #2 = %v, want w3 (stream-A affinity #2)", got)
	}
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != w1 {
		t.Fatalf("pick #3 = %v, want w1 (anti-starvation fallback to stream-B)", got)
	}
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != w4 {
		t.Fatalf("pick #4 = %v, want w4 (remaining stream-A)", got)
	}

	// Urgent deadline (<= urgentDeadlineSlack) must always override affinity & sequential protection.
	wSeq := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(10 * time.Second), streamKey: "stream-A", isJump: false,
	}, now)
	wUrgent := sched.enqueueSlotWaiterLocked(slotDemandSpec{
		deadline: now.Add(1 * time.Second), streamKey: "stream-C", isJump: true,
	}, now)
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != wUrgent {
		t.Fatalf("urgent pick = %v, want wUrgent", got)
	}
	if got := sched.pickNextWaiterWithAffinityLocked("stream-A"); got != wSeq {
		t.Fatalf("remaining pick = %v, want wSeq", got)
	}
	sched.mu.Unlock()

	func() {
		sched.mu.Lock()
		defer sched.mu.Unlock()
		// Scheduler-owned LRU warm-key tracking (no external atomic warmAffinityProvider):
		// With MaxPoolSlots=1, recording stream-warm-2 evicts LRU stream-warm-1.
		sched.recordWarmKeyLocked("stream-warm-1")
		if !sched.hasWarmKeyLocked("stream-warm-1") {
			t.Fatalf("expected stream-warm-1 recorded, got %v", sched.warmKeys)
		}
		sched.recordWarmKeyLocked("stream-warm-2")
		if sched.hasWarmKeyLocked("stream-warm-1") || !sched.hasWarmKeyLocked("stream-warm-2") {
			t.Fatalf("expected LRU eviction to keep only stream-warm-2, got %v", sched.warmKeys)
		}
		wCold := sched.enqueueSlotWaiterLocked(slotDemandSpec{
			deadline: now.Add(10 * time.Second), streamKey: "stream-cold", isJump: false,
		}, now)
		wWarm := sched.enqueueSlotWaiterLocked(slotDemandSpec{
			deadline: now.Add(10*time.Second + 100*time.Millisecond), streamKey: "stream-warm-2", isJump: false,
		}, now)
		if got := sched.pickNextWaiterWithAffinityLocked(""); got != wWarm {
			t.Fatalf("scheduler warm-key affinity pick = %v, want wWarm", got)
		}
		if got := sched.pickNextWaiterWithAffinityLocked(""); got != wCold {
			t.Fatalf("remaining pick = %v, want wCold", got)
		}
		sched.consumeWarmKeyLocked("stream-warm-2")
		if sched.hasWarmKeyLocked("stream-warm-2") {
			t.Fatalf("expected consumed warm key evicted, got %v", sched.warmKeys)
		}
	}()

	// 2. Dedicated AudioPool accounting: ModeAudioCMAF uses audioSem without consuming
	//    video UsedSlots or triggering video PlaybackPressure().
	audioStarted := make(chan struct{})
	audioProceed := make(chan struct{})
	audioRunner := &dedicatedAudioTestRunner{
		slots: 2,
		g4GatedRunner: g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if req.Mode == ModeAudioCMAF {
					close(audioStarted)
					select {
					case <-audioProceed:
					case <-runCtx.Done():
						return runCtx.Err()
					}
				}
				return emitTestBatch(runCtx, req, 1, 0, nil, emit)
			},
		},
	}
	audioSched, err := NewScheduler(audioRunner, cache, SchedulerConfig{
		MaxPoolSlots: 1, BatchSegments: 1, QueueTimeout: 4 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = audioSched.Close() }()

	audioDone := make(chan error, 1)
	go func() {
		_, err := audioSched.FetchSegment(ctx, SegmentRequest{
			SessionID: 1, IntentRevision: 1, AssetID: 500, MediaRevision: 1,
			Track: "audio-0", Mode: ModeAudioCMAF, ProfileHash: "aac",
			GridDurationMS: 4000, TotalDurationMS: 120000, SegmentIndex: 0,
		})
		audioDone <- err
	}()
	awaitBatchEvent(t, audioStarted)

	if st := audioSched.Stats(); st.UsedSlots != 0 {
		t.Fatalf("active ModeAudioCMAF consumed video UsedSlots=%d, want 0", st.UsedSlots)
	}
	if audioSched.PlaybackPressure() {
		t.Fatal("active ModeAudioCMAF must not falsely trigger video PlaybackPressure()")
	}
	// A video transcode must still acquire the single video slot immediately while audio is running.
	if _, err := audioSched.FetchSegment(ctx, testSegReq(2, 501, 0, false)); err != nil {
		t.Fatalf("video FetchSegment while dedicated audio active: %v", err)
	}
	close(audioProceed)
	if err := awaitBatchEvent(t, audioDone); err != nil {
		t.Fatalf("audio FetchSegment: %v", err)
	}
}

type dedicatedAudioTestRunner struct {
	g4GatedRunner
	slots int
}

func (r *dedicatedAudioTestRunner) DedicatedAudioSlots() int { return r.slots }

// TestSchedulerSpeculativeYieldProtectsSharedSubscribers covers lookahead
// yielding under foreground contention for both repeated numbered seeks and
// background watermark prefetches, ensuring already-subscribed peers always
// receive complete segments before remaining lookahead is trimmed.
func TestSchedulerSpeculativeYieldProtectsSharedSubscribers(t *testing.T) {
	for _, tc := range []struct {
		name             string
		prefetch, shared bool
	}{
		{"numbered_seek_no_peer", false, false},
		{"numbered_seek_shared_peer", false, true},
		{"prefetch_no_peer", true, false},
		{"prefetch_shared_peer", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()

			targetStart := 40
			if tc.prefetch {
				targetStart = 4
			}
			started, proceed := make(chan struct{}), make(chan struct{})
			var targetEmits atomic.Int32
			runner := &g4GatedRunner{
				onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
					var onEmit func(int)
					if req.AssetID == 1 && req.SegmentIndex == targetStart {
						close(started)
						select {
						case <-proceed:
						case <-runCtx.Done():
							return runCtx.Err()
						}
						onEmit = func(int) { targetEmits.Add(1) }
					}
					return emitTestBatch(runCtx, req, 4, 0, onEmit, emit)
				},
			}
			// Disable burst single-segment clamping so the rapid 0->20->40 setup
			// starts a full 4-segment batch and exercises mid-batch lookahead yielding.
			sched, err := NewScheduler(runner, cache, SchedulerConfig{
				MaxPoolSlots: 1, BatchSegments: 4, QueueTimeout: 4 * time.Second, SeekBurstWindow: -1, IdleTimeout: -1,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sched.Close() }()

			fetch := func(sessID, assetID int64, seg int) <-chan error {
				done := make(chan error, 1)
				go func() {
					got, err := sched.FetchSegment(ctx, testSegReq(sessID, assetID, seg, false))
					if err == nil && string(got) != fmt.Sprintf("a%d-s%d", assetID, seg) {
						err = fmt.Errorf("got %q, want a%d-s%d", got, assetID, seg)
					}
					done <- err
				}()
				return done
			}

			var dones []<-chan error
			if tc.prefetch {
				if err := awaitBatchEvent(t, fetch(1, 1, 0)); err != nil {
					t.Fatal(err)
				}
				waitForCondition(t, 2*time.Second, "batch0 cached", func() bool {
					return segcache.Resident(cache, testSegReq(1, 1, 3, false).CacheKey(3)) && sched.Stats().UsedSlots == 0
				})
				if err := awaitBatchEvent(t, fetch(1, 1, 2)); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, seg := range []int{0, 20} {
					if err := awaitBatchEvent(t, fetch(1, 1, seg)); err != nil {
						t.Fatal(err)
					}
					waitForCondition(t, 2*time.Second, "prime drain", func() bool { return sched.Stats().UsedSlots == 0 })
				}
				dones = append(dones, fetch(1, 1, targetStart))
			}
			awaitBatchEvent(t, started)

			if tc.shared {
				dones = append(dones, fetch(2, 1, targetStart+1))
				waitForCondition(t, 2*time.Second, "peer coalesced", func() bool { return sched.Stats().CoalescedWaits > 0 })
			}
			dones = append(dones, fetch(3, 2, 0))
			waitForCondition(t, 2*time.Second, "unrelated fg queued", func() bool {
				return sched.Stats().ForegroundWaiters == 1 && sched.PlaybackPressure()
			})

			close(proceed)
			for _, d := range dones {
				if err := awaitBatchEvent(t, d); err != nil {
					t.Fatal(err)
				}
			}
			waitForCondition(t, 2*time.Second, "drain", func() bool {
				st := sched.Stats()
				return st.UsedSlots == 0 && st.ActiveStreams == 0
			})
			want := int32(1)
			if tc.shared {
				want = 2
			}
			if got := targetEmits.Load(); got != want {
				t.Fatalf("emitted %d segments, want %d", got, want)
			}
			st := sched.Stats()
			if tc.prefetch && st.BackgroundYields < 1 || !tc.prefetch && st.SeekLookaheadYields < 1 {
				t.Fatalf("missing expected yield metric: %+v", st)
			}
		})
	}
}

// TestSchedulerPrefetchHeadroomAndPlaybackPressure verifies that watermark
// prefetch reserves interactive slot headroom on multi-slot pools and that
// PlaybackPressure() is lock-free, zero-allocation, and ignores idle sessions
// and background-only prefetch work.
func TestSchedulerPrefetchHeadroomAndPlaybackPressure(t *testing.T) {
	if (*Scheduler)(nil).PlaybackPressure() {
		t.Fatal("nil Scheduler.PlaybackPressure() = true, want false")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	pfStarted, fgStarted := make(chan int64, 4), make(chan int64, 4)
	pfGate, fgGate := make(chan struct{}), make(chan struct{})
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			if req.SegmentIndex == 4 {
				pfStarted <- req.AssetID
				select {
				case <-pfGate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
			} else if req.AssetID >= 50 {
				fgStarted <- req.AssetID
				select {
				case <-fgGate:
				case <-runCtx.Done():
					return runCtx.Err()
				}
			}
			return emitTestBatch(runCtx, req, 4, 0, nil, emit)
		},
	}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2, BatchSegments: 4, QueueTimeout: 4 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	if sched.PlaybackPressure() {
		t.Fatal("empty scheduler reported PlaybackPressure=true")
	}
	for _, id := range []int64{1, 2} {
		if _, err := sched.FetchSegment(ctx, testSegReq(id, id, 0, false)); err != nil {
			t.Fatal(err)
		}
		waitForCondition(t, 2*time.Second, "batch0 cached", func() bool {
			return segcache.Resident(cache, testSegReq(id, id, 3, false).CacheKey(3)) && sched.Stats().UsedSlots == 0
		})
	}
	if sched.PlaybackPressure() {
		t.Fatal("idle sessions must not report PlaybackPressure=true")
	}

	// Watermarks on 2 sessions: at most 1 prefetch may run, reserving 1 interactive slot.
	for _, id := range []int64{1, 2} {
		if _, err := sched.FetchSegment(ctx, testSegReq(id, id, 2, false)); err != nil {
			t.Fatal(err)
		}
	}
	awaitBatchEvent(t, pfStarted)
	time.Sleep(15 * time.Millisecond)
	if st := sched.Stats(); st.BackgroundUsedSlots != 1 || st.UsedSlots != 1 || sched.PlaybackPressure() {
		t.Fatalf("unexpected prefetch headroom/pressure state: pressure=%v stats=%+v", sched.PlaybackPressure(), st)
	}

	var fgWG sync.WaitGroup
	fgWG.Add(2)
	go func() { defer fgWG.Done(); _, _ = sched.FetchSegment(ctx, testSegReq(50, 50, 0, false)) }()
	awaitBatchEvent(t, fgStarted)
	if sched.PlaybackPressure() {
		t.Fatal("partial foreground load without waiters reported PlaybackPressure=true")
	}

	go func() { defer fgWG.Done(); _, _ = sched.FetchSegment(ctx, testSegReq(51, 51, 0, false)) }()
	waitForCondition(t, 2*time.Second, "fg waiter queued", func() bool { return sched.Stats().ForegroundWaiters == 1 })
	if !sched.PlaybackPressure() {
		t.Fatal("queued foreground waiter must report PlaybackPressure=true")
	}
	if allocs := testing.AllocsPerRun(1000, func() { _ = sched.PlaybackPressure() }); allocs != 0 {
		t.Fatalf("PlaybackPressure() allocated %.2f allocs/op, want 0", allocs)
	}

	close(pfGate)
	awaitBatchEvent(t, fgStarted)
	waitForCondition(t, 2*time.Second, "2 fg active", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 2 && st.BackgroundUsedSlots == 0 && st.ForegroundWaiters == 0
	})
	if !sched.PlaybackPressure() {
		t.Fatal("saturated foreground slots must report PlaybackPressure=true")
	}

	close(fgGate)
	fgWG.Wait()
	waitForCondition(t, 2*time.Second, "drain", func() bool { return sched.Stats().UsedSlots == 0 })
	if sched.PlaybackPressure() {
		t.Fatal("drained scheduler must report PlaybackPressure=false")
	}
}

// TestSchedulerFairnessAndIsolationContentionMetrics runs a reproducible mixed
// contention workload (2 slots, 2 sequential viewers, 6 continuous seekers) and
// asserts bounded sequential latency, seeker progress, and clean drain.
func TestSchedulerFairnessAndIsolationContentionMetrics(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	const (
		maxSlots, batchSize       = 2, 4
		seqViewers, seqSegments   = 2, 12
		seekViewers, seeksPerView = 6, 6
	)
	var inFlight, totalPeak atomic.Int32
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			cur := inFlight.Add(1)
			for prev := totalPeak.Load(); cur > prev && !totalPeak.CompareAndSwap(prev, cur); prev = totalPeak.Load() {
			}
			defer inFlight.Add(-1)
			return emitTestBatch(runCtx, req, batchSize, 8*time.Millisecond, nil, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: maxSlots, BatchSegments: batchSize, QueueTimeout: 8 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	var (
		latMu             sync.Mutex
		seqColdMS, seekMS []float64
		seqOK, seekOK     atomic.Int64
		pressureHits      atomic.Int64
	)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for v := range seqViewers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			id := int64(100 + idx)
			for seg := range seqSegments {
				t0 := time.Now()
				fromCache, _, err := sched.StreamSegmentHandles(ctx, testSegReq(id, id, seg, false), func(mediaframe.Header, *segcache.SegmentHandle) error { return nil })
				if err != nil {
					t.Errorf("seq %d seg %d: %v", idx, seg, err)
					return
				}
				seqOK.Add(1)
				if !fromCache {
					latMu.Lock()
					seqColdMS = append(seqColdMS, float64(time.Since(t0).Microseconds())/1000.0)
					latMu.Unlock()
				}
				time.Sleep(4 * time.Millisecond)
			}
			sched.ReleaseSessionIntent(id, 1)
		}(v)
	}
	for s := range seekViewers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			id := int64(200 + idx)
			for step, seg := range []int{60, 12, 84, 24, 96, 36}[:seeksPerView] {
				if sched.PlaybackPressure() {
					pressureHits.Add(1)
				}
				req := testSegReq(id, id, seg, idx%2 == 0)
				req.IntentRevision = int64(step + 1)
				t0 := time.Now()
				if _, err := sched.FetchSegment(ctx, req); err != nil {
					t.Errorf("seek %d step %d: %v", idx, step, err)
					return
				}
				seekOK.Add(1)
				latMu.Lock()
				seekMS = append(seekMS, float64(time.Since(t0).Microseconds())/1000.0)
				latMu.Unlock()
				time.Sleep(3 * time.Millisecond)
			}
			sched.ReleaseSessionIntent(id, int64(seeksPerView))
		}(s)
	}

	t0 := time.Now()
	close(start)
	wg.Wait()
	elapsed := time.Since(t0)

	waitForCondition(t, 3*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.BackgroundUsedSlots == 0 && st.ActiveStreams == 0
	})
	st := sched.Stats()
	if seqOK.Load() != seqViewers*seqSegments || seekOK.Load() != seekViewers*seeksPerView ||
		st.PoolBusyRejects != 0 || totalPeak.Load() > maxSlots || sched.PlaybackPressure() {
		t.Fatalf("invariant violation: seq=%d seek=%d peak=%d pressure=%v stats=%+v",
			seqOK.Load(), seekOK.Load(), totalPeak.Load(), sched.PlaybackPressure(), st)
	}
	seqP95 := percentileMS(seqColdMS, 0.95)
	if seqP95 > 1500 {
		t.Fatalf("sequential cold p95 %.2fms exceeded bounded fairness ceiling", seqP95)
	}
	t.Logf("CONTENTION slots=%d elapsed_ms=%d seq_cold_p50_ms=%.2f seq_cold_p95_ms=%.2f seek_p50_ms=%.2f seek_p95_ms=%.2f peak=%d seek_slot_yields=%d seek_lookahead_yields=%d bg_yields=%d pressure_hits=%d",
		maxSlots, elapsed.Milliseconds(), percentileMS(seqColdMS, 0.50), seqP95,
		percentileMS(seekMS, 0.50), percentileMS(seekMS, 0.95), totalPeak.Load(),
		st.SeekSlotYields, st.SeekLookaheadYields, st.BackgroundYields, pressureHits.Load())
}

func BenchmarkSchedulerPlaybackPressure(b *testing.B) {
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer cache.Close()
	sched, err := NewScheduler(&benchStreamRunner{payload: []byte("x")}, cache, SchedulerConfig{MaxPoolSlots: 4})
	if err != nil {
		b.Fatal(err)
	}
	defer sched.Close()

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		var sink bool
		for pb.Next() {
			sink = sched.PlaybackPressure()
		}
		_ = sink
	})
}

func BenchmarkSchedulerMixedSeekSequentialContention(b *testing.B) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		b.Fatal(err)
	}
	defer cache.Close()
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			return emitTestBatch(runCtx, req, 4, 500*time.Microsecond, nil, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2, BatchSegments: 4, QueueTimeout: 8 * time.Second, IdleTimeout: -1,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer sched.Close()

	var opSeq atomic.Uint64
	var seqNS, seqN, seekNS, seekN atomic.Int64
	noop := func(mediaframe.Header, *segcache.SegmentHandle) error { return nil }
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := opSeq.Add(1)
			t0 := time.Now()
			if n%5 == 0 {
				id := int64(100 + n%2)
				_, _, err := sched.StreamSegmentHandles(ctx, testSegReq(id, id, int((n/5)%500), false), noop)
				if err != nil && !errors.Is(err, ErrPreempted) {
					b.Errorf("seq: %v", err)
					return
				}
				seqNS.Add(time.Since(t0).Nanoseconds())
				seqN.Add(1)
			} else {
				id := int64(200 + n%6)
				req := testSegReq(id, id, int((n*17)%1000), true)
				req.IntentRevision = int64(n)
				_, _, err := sched.StreamSegmentHandles(ctx, req, noop)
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
	b.ReportMetric(float64(st.SeekSlotYields+st.SeekLookaheadYields), "seek_yields")
	b.ReportMetric(float64(st.BackgroundYields), "bg_yields")
}
