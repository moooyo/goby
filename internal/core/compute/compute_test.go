package compute

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func testRunStream(ctx context.Context, runner BackendRunner, req SegmentRequest, emit func(segIndex int, data []byte) error) error {
	pending := make(map[int][]byte)
	return runner.RunStreamFrames(ctx, req, func(segIndex int, _ mediaframe.Header, payload []byte, isFinal bool) error {
		if !isFinal {
			if len(payload) > 0 {
				pending[segIndex] = append(pending[segIndex], payload...)
			}
			return nil
		}
		if buf, had := pending[segIndex]; had {
			delete(pending, segIndex)
			if len(payload) > 0 {
				buf = append(buf, payload...)
			}
			return emit(segIndex, buf)
		}
		return emit(segIndex, payload)
	})
}

func (s *Scheduler) testStreamSegment(ctx context.Context, req SegmentRequest, writeChunk func([]byte) error) (bool, int, error) {
	return s.StreamSegmentHandles(ctx, req, func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
		raw, err := part.Bytes()
		if err != nil {
			return err
		}
		return writeChunk(raw)
	})
}

func startTestMFResponse(w http.ResponseWriter) *mediaframe.Writer {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	return mediaframe.NewWriter(w)
}

func writeTestMFInit(mw *mediaframe.Writer, data []byte) {
	_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, data)
}

func writeTestMFSeg(mw *mediaframe.Writer, segIdx int, data []byte) {
	_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(segIdx), PartIndex: 0}, data)
}

func writeTestMFEOS(mw *mediaframe.Writer) {
	_ = mw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
}

type syntheticStreamRunner struct {
	maxSegIndex   int
	emitDelay     time.Duration
	teardownDelay time.Duration

	starts        atomic.Int64
	active        atomic.Int64
	maxConcurrent atomic.Int64

	mu             sync.Mutex
	maxEmittedByID map[int64]int
	activeBySess   map[int64]int
	overlapErr     error
}

func newSyntheticStreamRunner(maxSeg int, emitDelay time.Duration) *syntheticStreamRunner {
	return &syntheticStreamRunner{
		maxSegIndex:    maxSeg,
		emitDelay:      emitDelay,
		maxEmittedByID: make(map[int64]int),
		activeBySess:   make(map[int64]int),
	}
}

type gatedBlockerRunner struct {
	inner          BackendRunner
	blockerAssetID int64
	holdAfterSeg   int
	releaseCh      <-chan struct{}
}

func (g *gatedBlockerRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return g.inner.RunStreamFrames(ctx, req, func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error {
		if err := emitPart(segIndex, hdr, payload, isFinal); err != nil {
			return err
		}
		if req.AssetID == g.blockerAssetID && isFinal && segIndex == g.holdAfterSeg {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-g.releaseCh:
			}
		}
		return nil
	})
}

func (r *syntheticStreamRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emit := func(segIndex int, data []byte) error {
		return emitPart(segIndex, mediaframe.Header{}, data, true)
	}
	r.starts.Add(1)
	cur := r.active.Add(1)
	for {
		prev := r.maxConcurrent.Load()
		if cur <= prev || r.maxConcurrent.CompareAndSwap(prev, cur) {
			break
		}
	}

	r.mu.Lock()
	r.activeBySess[req.SessionID]++
	if r.activeBySess[req.SessionID] > 1 && r.overlapErr == nil {
		r.overlapErr = fmt.Errorf("overlapping runner detected for session %d (count=%d)", req.SessionID, r.activeBySess[req.SessionID])
	}
	r.mu.Unlock()

	defer func() {
		if r.teardownDelay > 0 {
			time.Sleep(r.teardownDelay)
		}
		r.mu.Lock()
		r.activeBySess[req.SessionID]--
		r.mu.Unlock()
		r.active.Add(-1)
	}()

	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}

	if err := emit(-1, []byte(fmt.Sprintf("init:a%d:%s", req.AssetID, req.ProfileHash))); err != nil {
		return err
	}

	for seg := startSeg; seg <= r.maxSegIndex; seg++ {
		if r.emitDelay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(r.emitDelay):
			}
		} else if err := ctx.Err(); err != nil {
			return err
		}

		payload := []byte(fmt.Sprintf("seg:a%d:%s:%d", req.AssetID, req.ProfileHash, seg))
		r.mu.Lock()
		if prev, ok := r.maxEmittedByID[req.SessionID]; !ok || seg > prev {
			r.maxEmittedByID[req.SessionID] = seg
		}
		r.mu.Unlock()

		if err := emit(seg, payload); err != nil {
			return err
		}
	}
	return nil
}

func (r *syntheticStreamRunner) maxEmitted(sessionID int64) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if v, ok := r.maxEmittedByID[sessionID]; ok {
		return v
	}
	return -2
}

func TestSchedulerSequentialPlaybackAndBackpressureWatermark(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := newSyntheticStreamRunner(100, 1*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  4,
		QueueTimeout:  500 * time.Millisecond,
		BatchSegments: 4,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	baseReq := SegmentRequest{
		SessionID:      101,
		AssetID:        42,
		MediaRevision:  1,
		ProfileHash:    "1080p-8m-h264-aac",
		Track:          "muxed",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	// Request init.mp4 (-1) and seg 0.
	initReq := baseReq
	initReq.SegmentIndex = -1
	initData, err := sched.FetchSegment(ctx, initReq)
	if err != nil || string(initData) != "init:a42:1080p-8m-h264-aac" {
		t.Fatalf("FetchSegment(init): data=%q err=%v", string(initData), err)
	}

	seg0Req := baseReq
	seg0Req.SegmentIndex = 0
	seg0Data, err := sched.FetchSegment(ctx, seg0Req)
	if err != nil || string(seg0Data) != "seg:a42:1080p-8m-h264-aac:0" {
		t.Fatalf("FetchSegment(0): data=%q err=%v", string(seg0Data), err)
	}

	// Bounded short-batch mode: batch [0..3] completes at full speed and releases
	// its GPU slot immediately (no runaway encoding past batch ceiling).
	waitForCondition(t, 2*time.Second, "short batch [0..3] completes and releases slot", func() bool {
		return runner.maxEmitted(101) >= 3 && sched.Stats().UsedSlots == 0
	})
	if got := runner.maxEmitted(101); got > 4 {
		t.Fatalf("expected bounded short batch to stop near seg 3, got maxEmitted=%d", got)
	}

	// Advance playback sequentially across segments 1..10: short-batch prefetching
	// and bounded batches serve every segment cleanly.
	for seg := 1; seg <= 10; seg++ {
		r := baseReq
		r.SegmentIndex = seg
		got, err := sched.FetchSegment(ctx, r)
		if err != nil {
			t.Fatalf("FetchSegment(%d): %v", seg, err)
		}
		want := fmt.Sprintf("seg:a42:1080p-8m-h264-aac:%d", seg)
		if string(got) != want {
			t.Fatalf("seg %d mismatch: got %q want %q", seg, string(got), want)
		}
	}

	sched.ReleaseSession(101)
	if active := runner.active.Load(); active != 0 {
		t.Fatalf("expected 0 active runners after ReleaseSession, got %d", active)
	}
	if stats := sched.Stats(); stats.UsedSlots != 0 {
		t.Fatalf("expected 0 used slots after ReleaseSession, got %d", stats.UsedSlots)
	}
}

func TestScheduler100ConcurrencyContinuousSeekPreemptionAndReuse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(64<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := newSyntheticStreamRunner(1000, 10*time.Millisecond)
	runner.teardownDelay = 2 * time.Millisecond

	const poolSlots = 8
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  poolSlots,
		QueueTimeout:  2 * time.Second,
		BatchSegments: 16,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	// Part 1: Saturate all 8 global pool slots with 8 distinct sessions on 8 distinct
	// assets, then fire rapid concurrent continuous seeks across all 8 sessions
	// (100+ total seek requests) while the pool is 100% FULL.
	// Guarantee: ZERO ErrPoolBusy (zero 429/503) for same-session scrubbing,
	// ZERO overlapping runners per session, and every final seek target succeeds!
	var wg sync.WaitGroup
	var errPoolBusyCount atomic.Int64
	var unexpectedErrCount atomic.Int64

	// Acquire all 8 slots first so the pool is at 100% capacity.
	for i := 0; i < poolSlots; i++ {
		sessID := int64(1000 + i)
		assetID := int64(2000 + i)
		data, err := sched.FetchSegment(ctx, SegmentRequest{
			SessionID:      sessID,
			AssetID:        assetID,
			MediaRevision:  1,
			ProfileHash:    "1080p-8m-h264-aac",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
		})
		if err != nil || len(data) == 0 {
			t.Fatalf("initial slot warm session %d failed: %v", sessID, err)
		}
	}
	if stats := sched.Stats(); stats.UsedSlots != poolSlots {
		t.Fatalf("expected pool saturated at %d slots, got %d", poolSlots, stats.UsedSlots)
	}

	// Launch 100 concurrent scrub bursts across the 8 active sessions (each session
	// performs rapid overlapping jumps, then settles on a deterministic final target).
	const scrubsPerSession = 13 // 8 * 13 = 104 concurrent scrub requests
	for i := 0; i < poolSlots; i++ {
		sessID := int64(1000 + i)
		assetID := int64(2000 + i)
		wg.Add(1)
		go func(sID, aID int64, idx int) {
			defer wg.Done()
			var scrubWG sync.WaitGroup
			for step := 1; step <= scrubsPerSession; step++ {
				targetSeg := step * 30 // jump well outside lookahead window every time
				scrubWG.Add(1)
				go func(seg int) {
					defer scrubWG.Done()
					_, err := sched.FetchSegment(ctx, SegmentRequest{
						SessionID:      sID,
						AssetID:        aID,
						MediaRevision:  1,
						ProfileHash:    "1080p-8m-h264-aac",
						Track:          "muxed",
						SegmentIndex:   seg,
						GridDurationMS: 4000,
						Mode:           ModeWindowCMAF,
					})
					if errors.Is(err, ErrPoolBusy) {
						errPoolBusyCount.Add(1)
					} else if err != nil && !errors.Is(err, ErrPreempted) {
						unexpectedErrCount.Add(1)
					}
				}(targetSeg)
				time.Sleep(1 * time.Millisecond)
			}
			scrubWG.Wait()

			// Final settled seek MUST succeed with exact segment bytes and zero ErrPoolBusy.
			finalSeg := 700 + idx*10
			got, err := sched.FetchSegment(ctx, SegmentRequest{
				SessionID:      sID,
				AssetID:        aID,
				MediaRevision:  1,
				ProfileHash:    "1080p-8m-h264-aac",
				Track:          "muxed",
				SegmentIndex:   finalSeg,
				GridDurationMS: 4000,
				Mode:           ModeWindowCMAF,
			})
			if errors.Is(err, ErrPoolBusy) {
				errPoolBusyCount.Add(1)
				return
			}
			want := fmt.Sprintf("seg:a%d:1080p-8m-h264-aac:%d", aID, finalSeg)
			if err != nil || string(got) != want {
				unexpectedErrCount.Add(1)
			}
		}(sessID, assetID, i)
	}
	wg.Wait()

	if busy := errPoolBusyCount.Load(); busy != 0 {
		t.Fatalf("same-session continuous seek must produce ZERO ErrPoolBusy, got %d", busy)
	}
	if bad := unexpectedErrCount.Load(); bad != 0 {
		t.Fatalf("unexpected errors during continuous seek test: %d", bad)
	}

	runner.mu.Lock()
	overlapErr := runner.overlapErr
	runner.mu.Unlock()
	if overlapErr != nil {
		t.Fatalf("session runner overlap violation: %v", overlapErr)
	}

	// Release all 8 sessions and verify zero leaked goroutines/runners/slots.
	for i := 0; i < poolSlots; i++ {
		sched.ReleaseSession(int64(1000 + i))
	}
	if active := runner.active.Load(); active != 0 {
		t.Fatalf("expected 0 active runners after releasing sessions, got %d", active)
	}
	if stats := sched.Stats(); stats.UsedSlots != 0 {
		t.Fatalf("expected 0 used slots after releasing sessions, got %d", stats.UsedSlots)
	}

	// Part 2: 100 concurrent distinct users requesting the SAME shared asset/profile/segment
	// must hit segcache + in-flight coalescing with ZERO duplicate compute (starts increases by 1).
	startsBefore := runner.starts.Load()
	const sharedUsers = 100
	var sharedWG sync.WaitGroup
	var sharedErrs atomic.Int64
	for u := 0; u < sharedUsers; u++ {
		sharedWG.Add(1)
		go func(userIdx int) {
			defer sharedWG.Done()
			got, err := sched.FetchSegment(ctx, SegmentRequest{
				SessionID:      int64(50000 + userIdx),
				AssetID:        9999,
				MediaRevision:  3,
				ProfileHash:    "1080p-8m-h264-aac",
				Track:          "muxed",
				SegmentIndex:   4,
				GridDurationMS: 4000,
				Mode:           ModeWindowCMAF,
			})
			want := "seg:a9999:1080p-8m-h264-aac:4"
			if err != nil || string(got) != want {
				sharedErrs.Add(1)
			}
		}(u)
	}
	sharedWG.Wait()

	if bad := sharedErrs.Load(); bad != 0 {
		t.Fatalf("expected 0 errors across 100 shared-asset users, got %d", bad)
	}
	startsDelta := runner.starts.Load() - startsBefore
	if startsDelta != 1 {
		t.Fatalf("expected exactly 1 runner start for 100 concurrent users on same asset/segment, got %d", startsDelta)
	}

	if err := sched.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if active := runner.active.Load(); active != 0 {
		t.Fatalf("expected 0 active runners after Close, got %d", active)
	}
}

func TestSchedulerCrossUserPoolSaturationReturnsErrPoolBusy(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	blockGate := make(chan struct{})
	defer close(blockGate)
	runner := &fnRunner{fn: func(runCtx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		if err := emit(-1, []byte("init")); err != nil {
			return err
		}
		if err := emit(req.SegmentIndex, []byte(fmt.Sprintf("seg:a%d:%s:%d", req.AssetID, req.ProfileHash, req.SegmentIndex))); err != nil {
			return err
		}
		// Keep the worker actively encoding the remainder of the short batch until
		// canceled or released so MaxPoolSlots stays deterministically saturated.
		select {
		case <-blockGate:
			return nil
		case <-runCtx.Done():
			return runCtx.Err()
		}
	}}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		QueueTimeout:  40 * time.Millisecond,
		BatchSegments: 4,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	// Two distinct sessions saturate MaxPoolSlots = 2.
	for i := 1; i <= 2; i++ {
		_, err := sched.FetchSegment(ctx, SegmentRequest{
			SessionID:      int64(i),
			AssetID:        int64(100 + i),
			MediaRevision:  1,
			ProfileHash:    "720p-3m-h264-aac",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
		})
		if err != nil {
			t.Fatalf("session %d failed: %v", i, err)
		}
	}

	// Third distinct session on a distinct asset must fail fast with ErrPoolBusy.
	_, err = sched.FetchSegment(ctx, SegmentRequest{
		SessionID:      3,
		AssetID:        103,
		MediaRevision:  1,
		ProfileHash:    "720p-3m-h264-aac",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	})
	if !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy when distinct users exceed MaxPoolSlots, got %v", err)
	}
	if stats := sched.Stats(); stats.PoolBusyRejects != 1 {
		t.Fatalf("expected PoolBusyRejects=1, got %d", stats.PoolBusyRejects)
	}

	// Releasing session 1 frees a slot so session 3 succeeds immediately.
	sched.ReleaseSession(1)
	data, err := sched.FetchSegment(ctx, SegmentRequest{
		SessionID:      3,
		AssetID:        103,
		MediaRevision:  1,
		ProfileHash:    "720p-3m-h264-aac",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	})
	if err != nil || string(data) != "seg:a103:720p-3m-h264-aac:0" {
		t.Fatalf("session 3 after slot release: data=%q err=%v", string(data), err)
	}
}

func TestSchedulerColdStartInitAndSeg0NoSelfPreemption(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Case 1: init.mp4 (-1) and seg/0.m4s (0) arrive concurrently on a cold session
	// while the initial stream is starting (including under slot contention so
	// sess.stream == nil and sess.pendingCount == 1 when the second request hits).
	t.Run("concurrent_init_and_seg0_coalesce_without_preemption", func(t *testing.T) {
		cache, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		baseRunner := newSyntheticStreamRunner(20, 2*time.Millisecond)
		// Hold blocker session 900's slot deterministically after seg 0 until
		// ReleaseSession(900) cancels its stream, eliminating timing flakes on
		// fast multi-core hosts.
		blockerHold := make(chan struct{})
		runner := &gatedBlockerRunner{
			inner:          baseRunner,
			blockerAssetID: 900,
			holdAfterSeg:   0,
			releaseCh:      blockerHold,
		}
		defer close(blockerHold)

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      1,
			QueueTimeout:      2 * time.Second,
			LookaheadSegments: 6,
			IdleTimeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		waitCond := func(label string, pred func() bool) {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if pred() {
					return
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatalf("timed out waiting for %s (stats=%+v)", label, sched.Stats())
		}

		// Occupy the single slot with session 900 so cold-start request A
		// stays in acquireSlot (sess.stream == nil, sess.pendingCount == 1) when
		// request B and C arrive for the same session.
		if _, err := sched.FetchSegment(ctx, SegmentRequest{
			SessionID:      900,
			AssetID:        900,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264-aac",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
		}); err != nil {
			t.Fatalf("blocker session: %v", err)
		}

		startsBefore := baseRunner.starts.Load()
		coalescedBefore := sched.Stats().CoalescedWaits
		type fetchRes struct {
			data []byte
			err  error
		}
		initCh := make(chan fetchRes, 1)
		seg0Ch := make(chan fetchRes, 1)
		seg1Ch := make(chan fetchRes, 1)

		baseReq := SegmentRequest{
			SessionID:      42,
			AssetID:        4200,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264-aac",
			Track:          "muxed",
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
		}

		go func() {
			r := baseReq
			r.SegmentIndex = -1
			d, e := sched.FetchSegment(ctx, r)
			initCh <- fetchRes{data: d, err: e}
		}()

		// Deterministically wait until init.mp4 is queued waiting for the slot.
		waitCond("init.mp4 foreground waiter", func() bool {
			return sched.Stats().ForegroundWaiters == 1
		})

		go func() {
			r := baseReq
			r.SegmentIndex = 0
			d, e := sched.FetchSegment(ctx, r)
			seg0Ch <- fetchRes{data: d, err: e}
		}()
		go func() {
			r := baseReq
			r.SegmentIndex = 1
			d, e := sched.FetchSegment(ctx, r)
			seg1Ch <- fetchRes{data: d, err: e}
		}()

		// Deterministically wait until BOTH seg/0 and seg/1 have coalesced onto
		// init.mp4's pendingProducer before freeing the blocker slot.
		waitCond("seg/0 and seg/1 coalesced onto pending init", func() bool {
			return sched.Stats().CoalescedWaits >= coalescedBefore+2
		})
		sched.ReleaseSession(900)

		initRes := <-initCh
		seg0Res := <-seg0Ch
		seg1Res := <-seg1Ch

		if initRes.err != nil || string(initRes.data) != "init:a4200:1080p-h264-aac" {
			t.Fatalf("init.mp4 failed: data=%q err=%v", string(initRes.data), initRes.err)
		}
		if seg0Res.err != nil || string(seg0Res.data) != "seg:a4200:1080p-h264-aac:0" {
			t.Fatalf("seg/0.m4s failed: data=%q err=%v", string(seg0Res.data), seg0Res.err)
		}
		if seg1Res.err != nil || string(seg1Res.data) != "seg:a4200:1080p-h264-aac:1" {
			t.Fatalf("seg/1.m4s failed: data=%q err=%v", string(seg1Res.data), seg1Res.err)
		}

		if delta := baseRunner.starts.Load() - startsBefore; delta != 1 {
			t.Fatalf("expected exactly 1 stream start for concurrent init+seg0+seg1, got %d", delta)
		}
		stats := sched.Stats()
		if stats.Preemptions != 0 {
			t.Fatalf("expected 0 preemptions on cold-start init+seg0+seg1, got %d", stats.Preemptions)
		}
		if stats.CoalescedWaits < 2 {
			t.Fatalf("expected >= 2 coalesced waits, got %d", stats.CoalescedWaits)
		}
	})

	// Case 2: Reverse order (seg/0.m4s arrives before init.mp4) and repeated race stress.
	t.Run("reverse_order_seg0_then_init_and_genuine_seek_still_preempts", func(t *testing.T) {
		cache, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		runner := newSyntheticStreamRunner(100, 10*time.Millisecond)
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      4,
			QueueTimeout:      2 * time.Second,
			LookaheadSegments: 6,
			IdleTimeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		for round := 0; round < 5; round++ {
			sessID := int64(500 + round)
			assetID := int64(5000 + round)
			startsBefore := runner.starts.Load()
			preemptsBefore := sched.Stats().Preemptions

			var wg sync.WaitGroup
			var seg0Err, initErr error
			var seg0Data, initData []byte
			wg.Add(2)
			go func() {
				defer wg.Done()
				seg0Data, seg0Err = sched.FetchSegment(ctx, SegmentRequest{
					SessionID:      sessID,
					AssetID:        assetID,
					MediaRevision:  1,
					ProfileHash:    "720p-h264-aac",
					Track:          "muxed",
					SegmentIndex:   0,
					GridDurationMS: 4000,
					Mode:           ModeWindowCMAF,
				})
			}()
			go func() {
				defer wg.Done()
				initData, initErr = sched.FetchSegment(ctx, SegmentRequest{
					SessionID:      sessID,
					AssetID:        assetID,
					MediaRevision:  1,
					ProfileHash:    "720p-h264-aac",
					Track:          "muxed",
					SegmentIndex:   -1,
					GridDurationMS: 4000,
					Mode:           ModeWindowCMAF,
				})
			}()
			wg.Wait()

			if seg0Err != nil || string(seg0Data) != fmt.Sprintf("seg:a%d:720p-h264-aac:0", assetID) {
				t.Fatalf("round %d seg0: data=%q err=%v", round, string(seg0Data), seg0Err)
			}
			if initErr != nil || string(initData) != fmt.Sprintf("init:a%d:720p-h264-aac", assetID) {
				t.Fatalf("round %d init: data=%q err=%v", round, string(initData), initErr)
			}
			if delta := runner.starts.Load() - startsBefore; delta != 1 {
				t.Fatalf("round %d expected 1 runner start, got %d", round, delta)
			}
			if pDelta := sched.Stats().Preemptions - preemptsBefore; pDelta != 0 {
				t.Fatalf("round %d expected 0 preemptions, got %d", round, pDelta)
			}

			// Genuine seek far outside LookaheadSegments (0 -> 50) MUST still preempt cleanly.
			seg50, err := sched.FetchSegment(ctx, SegmentRequest{
				SessionID:      sessID,
				AssetID:        assetID,
				MediaRevision:  1,
				ProfileHash:    "720p-h264-aac",
				Track:          "muxed",
				SegmentIndex:   50,
				GridDurationMS: 4000,
				Mode:           ModeWindowCMAF,
			})
			if err != nil || string(seg50) != fmt.Sprintf("seg:a%d:720p-h264-aac:50", assetID) {
				t.Fatalf("round %d genuine seek to seg 50 failed: data=%q err=%v", round, string(seg50), err)
			}
			if pDelta := sched.Stats().Preemptions - preemptsBefore; pDelta < 1 {
				t.Fatalf("round %d expected genuine seek seg 0->50 to preempt old stream, preemptions delta=%d", round, pDelta)
			}
			sched.ReleaseSession(sessID)
		}
	})
}

func testSampleAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func testSampleAACASC() []byte {
	return []byte{byte(2<<3) | byte((3>>1)&0x07), byte((3&1)<<7) | byte(2&0x0F)}
}

func buildSyntheticCMAFStream(t *testing.T, audioOnly bool, startBaseMS int64, fragCount int, fragDurMS int64) []byte {
	t.Helper()
	var tracks []cmaf.TrackConfig
	if audioOnly {
		tracks = []cmaf.TrackConfig{
			{
				TrackID:     1,
				Codec:       cmaf.CodecAAC,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: testSampleAACASC(),
			},
		}
	} else {
		tracks = []cmaf.TrackConfig{
			{
				TrackID:     1,
				Codec:       cmaf.CodecH264,
				Timescale:   90000,
				Width:       1280,
				Height:      720,
				CodecConfig: testSampleAVCC(),
			},
			{
				TrackID:     2,
				Codec:       cmaf.CodecAAC,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: testSampleAACASC(),
			},
		}
	}

	initBytes, err := cmaftest.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	var out bytes.Buffer
	fw := mediaframe.NewWriter(&out)
	trackFlag := mediaframe.FlagVideo
	if audioOnly {
		trackFlag = mediaframe.FlagAudio
	}
	if err := fw.WriteFrame(mediaframe.Header{
		Type:      mediaframe.TypeInit,
		Flags:     trackFlag,
		SegIndex:  mediaframe.NoSegment,
		PartIndex: mediaframe.NoPart,
	}, initBytes); err != nil {
		t.Fatalf("WriteFrame(init): %v", err)
	}

	startSeg := int(startBaseMS / max(int64(1), fragDurMS))
	for i := 0; i < fragCount; i++ {
		fragStartMS := startBaseMS + int64(i)*fragDurMS
		var segTracks []cmaf.SegmentTrack
		if audioOnly {
			segTracks = []cmaf.SegmentTrack{
				{
					TrackID:             1,
					Codec:               cmaf.CodecAAC,
					BaseMediaDecodeTime: uint64(fragStartMS) * 48,
					Samples: []cmaf.Sample{
						{Data: []byte{0xde, 0xad, 0xbe, 0xef}, Duration: uint32(fragDurMS * 48), IsSync: true},
					},
				},
			}
		} else {
			segTracks = []cmaf.SegmentTrack{
				{
					TrackID:             1,
					Codec:               cmaf.CodecH264,
					BaseMediaDecodeTime: uint64(fragStartMS) * 90,
					Samples: []cmaf.Sample{
						{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)}, Duration: uint32(fragDurMS * 90), IsSync: true},
					},
				},
				{
					TrackID:             2,
					Codec:               cmaf.CodecAAC,
					BaseMediaDecodeTime: uint64(fragStartMS) * 48,
					Samples: []cmaf.Sample{
						{Data: []byte{0xca, 0xfe, 0xba, 0xbe}, Duration: uint32(fragDurMS * 48), IsSync: true},
					},
				},
			}
		}

		segBytes, err := cmaftest.BuildMediaSegment(uint32(startSeg+i+1), segTracks)
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", i+1, err)
		}
		if err := fw.WriteFrame(mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			SegIndex:   uint32(startSeg + i),
			PartIndex:  0,
			StartUS:    fragStartMS * 1000,
			DurationUS: uint32(fragDurMS * 1000),
		}, segBytes); err != nil {
			t.Fatalf("WriteFrame(part %d): %v", i, err)
		}
	}
	_ = fw.WriteFrame(mediaframe.Header{
		Type:      mediaframe.TypeEOS,
		Flags:     trackFlag | mediaframe.FlagFinalPart,
		SegIndex:  mediaframe.NoSegment,
		PartIndex: mediaframe.NoPart,
	}, nil)

	return out.Bytes()
}

// TestComputeFakeHelperProcess acts as an in-process resident Rust helper
// protocol responder over inherited fd 3 + SCM_RIGHTS for deterministic tests.
func TestComputeFakeHelperProcess(t *testing.T) {
	if os.Getenv("GOBY_COMPUTE_FAKE_HELPER") != "1" {
		return
	}
	payloadPath := os.Getenv("GOBY_COMPUTE_FAKE_STREAM_PATH")
	data, err := os.ReadFile(payloadPath)
	if err != nil {
		os.Exit(2)
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(3)
	}
	defer conn.Close()
	for {
		msg, fds, err := conn.RecvMessage()
		if err != nil {
			os.Exit(0)
		}
		switch msg.Op {
		case helperwire.OpHello:
			_ = conn.Send(helperwire.Message{
				Op:            helperwire.OpReady,
				PID:           os.Getpid(),
				HWBackend:     "software",
				SupportedJobs: []string{"transcode"},
			})
		case helperwire.OpRun:
			var outF *os.File
			for i, role := range msg.FDs {
				if i < len(fds) {
					if role == "out" {
						outF = fds[i]
					} else {
						_ = fds[i].Close()
					}
				}
			}
			if outF != nil {
				_, _ = outF.Write(data)
				_ = outF.Close()
			}
			_ = conn.Send(helperwire.Message{
				Op:     helperwire.OpDone,
				ID:     msg.ID,
				Frames: 1,
			})
		case helperwire.OpShutdown:
			os.Exit(0)
		}
	}
}

func newFakeHelperPoolRunner(t *testing.T, streamBytes []byte) *HelperPoolRunner {
	t.Helper()
	dir := t.TempDir()
	dataPath := filepath.Join(dir, "stream.fmp4")
	if err := os.WriteFile(dataPath, streamBytes, 0o600); err != nil {
		t.Fatalf("write synthetic fmp4: %v", err)
	}
	scriptPath := filepath.Join(dir, "fake-helper.sh")
	script := fmt.Sprintf("#!/bin/sh\nGOBY_COMPUTE_FAKE_HELPER=1 GOBY_COMPUTE_FAKE_STREAM_PATH=%q exec %q -test.run=^TestComputeFakeHelperProcess$\n", dataPath, os.Args[0])
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake helper script: %v", err)
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin: scriptPath,
		PoolSize:  1,
		CacheDir:  filepath.Join(dir, "cache"),
		Hardware:  hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("start fake helper pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	return &HelperPoolRunner{Pool: pool, Hardware: hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}}
}

type computeParsedFragment struct {
	Sequence       uint32
	Timescale      uint32
	BaseDecodeTime uint64
	DurationUnits  uint64
	DurationMS     int64
}

func walkComputeMP4Boxes(data []byte, fn func(typ string, payload []byte) error) error {
	pos := 0
	for pos < len(data) {
		if pos+8 > len(data) {
			return fmt.Errorf("truncated mp4 box header at %d", pos)
		}
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		switch {
		case size == 1:
			if pos+16 > len(data) {
				return fmt.Errorf("truncated extended mp4 box %q at %d", typ, pos)
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		case size == 0:
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || pos+int(size) > len(data) {
			return fmt.Errorf("invalid mp4 box %q size %d at %d", typ, size, pos)
		}
		if err := fn(typ, data[pos+hdrLen:pos+int(size)]); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

func parseEmittedFragment(t *testing.T, initSeg, fragBytes []byte) computeParsedFragment {
	t.Helper()
	type trackInfo struct {
		timescale  uint32
		handler    string
		defaultDur uint32
	}
	tracks := make(map[uint32]*trackInfo)
	getTrack := func(id uint32) *trackInfo {
		if tracks[id] == nil {
			tracks[id] = &trackInfo{}
		}
		return tracks[id]
	}

	if err := walkComputeMP4Boxes(initSeg, func(typ string, payload []byte) error {
		if typ != "moov" {
			return nil
		}
		return walkComputeMP4Boxes(payload, func(ctyp string, cpay []byte) error {
			switch ctyp {
			case "trak":
				var trackID, ts uint32
				var handler string
				if err := walkComputeMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
					switch ttyp {
					case "tkhd":
						if len(tpay) >= 16 && tpay[0] == 0 {
							trackID = binary.BigEndian.Uint32(tpay[12:16])
						} else if len(tpay) >= 24 && tpay[0] == 1 {
							trackID = binary.BigEndian.Uint32(tpay[20:24])
						}
					case "mdia":
						return walkComputeMP4Boxes(tpay, func(mtyp string, mpay []byte) error {
							switch mtyp {
							case "mdhd":
								if len(mpay) >= 16 && mpay[0] == 0 {
									ts = binary.BigEndian.Uint32(mpay[12:16])
								} else if len(mpay) >= 24 && mpay[0] == 1 {
									ts = binary.BigEndian.Uint32(mpay[20:24])
								}
							case "hdlr":
								if len(mpay) >= 12 {
									handler = string(mpay[8:12])
								}
							}
							return nil
						})
					}
					return nil
				}); err != nil {
					return err
				}
				if trackID != 0 {
					ti := getTrack(trackID)
					if ts > 0 {
						ti.timescale = ts
					}
					if handler != "" {
						ti.handler = handler
					}
				}
			case "mvex":
				return walkComputeMP4Boxes(cpay, func(mtyp string, mpay []byte) error {
					if mtyp == "trex" && len(mpay) >= 24 {
						if id := binary.BigEndian.Uint32(mpay[4:8]); id != 0 {
							getTrack(id).defaultDur = binary.BigEndian.Uint32(mpay[12:16])
						}
					}
					return nil
				})
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("parseEmittedFragment init: %v", err)
	}

	var (
		hasMoof bool
		hasFrag bool
		pending computeParsedFragment
	)
	if err := walkComputeMP4Boxes(fragBytes, func(typ string, payload []byte) error {
		switch typ {
		case "moof":
			if hasFrag {
				return nil
			}
			var seq uint32
			type parsedTraf struct {
				trackID     uint32
				bdt         uint64
				dur         uint64
				sampleCount uint64
				isVideo     bool
				timescale   uint32
			}
			var trafs []parsedTraf
			if err := walkComputeMP4Boxes(payload, func(ctyp string, cpay []byte) error {
				switch ctyp {
				case "mfhd":
					if len(cpay) >= 8 {
						seq = binary.BigEndian.Uint32(cpay[4:8])
					}
				case "traf":
					var tr parsedTraf
					var tfhdDefaultDur uint32
					var hasTFHDDefaultDur bool
					var trunDurSum, defaultDurSamples uint64
					if err := walkComputeMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
						switch ttyp {
						case "tfhd":
							if len(tpay) < 8 {
								return fmt.Errorf("truncated tfhd")
							}
							flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
							tr.trackID = binary.BigEndian.Uint32(tpay[4:8])
							off := 8
							if flags&0x000001 != 0 {
								off += 8
							}
							if flags&0x000002 != 0 {
								off += 4
							}
							if flags&0x000008 != 0 && off+4 <= len(tpay) {
								tfhdDefaultDur = binary.BigEndian.Uint32(tpay[off : off+4])
								hasTFHDDefaultDur = true
							}
						case "tfdt":
							if len(tpay) >= 8 && tpay[0] == 0 {
								tr.bdt = uint64(binary.BigEndian.Uint32(tpay[4:8]))
							} else if len(tpay) >= 12 && tpay[0] == 1 {
								tr.bdt = binary.BigEndian.Uint64(tpay[4:12])
							}
						case "trun":
							if len(tpay) < 8 {
								return fmt.Errorf("truncated trun")
							}
							flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
							sc := binary.BigEndian.Uint32(tpay[4:8])
							off := 8
							if flags&0x000001 != 0 {
								off += 4
							}
							if flags&0x000004 != 0 {
								off += 4
							}
							stride := 0
							if flags&0x000100 != 0 {
								stride += 4
							}
							if flags&0x000200 != 0 {
								stride += 4
							}
							if flags&0x000400 != 0 {
								stride += 4
							}
							if flags&0x000800 != 0 {
								stride += 4
							}
							tr.sampleCount += uint64(sc)
							if flags&0x000100 != 0 {
								for i := uint32(0); i < sc && off+4 <= len(tpay); i++ {
									trunDurSum += uint64(binary.BigEndian.Uint32(tpay[off : off+4]))
									off += stride
								}
							} else {
								defaultDurSamples += uint64(sc)
							}
						}
						return nil
					}); err != nil {
						return err
					}
					ti := tracks[tr.trackID]
					defDur := tfhdDefaultDur
					if !hasTFHDDefaultDur && ti != nil {
						defDur = ti.defaultDur
					}
					tr.dur = trunDurSum + defaultDurSamples*uint64(defDur)
					if ti != nil {
						tr.timescale = ti.timescale
						tr.isVideo = ti.handler == "vide"
					}
					trafs = append(trafs, tr)
				}
				return nil
			}); err != nil {
				return err
			}
			if len(trafs) == 0 {
				return fmt.Errorf("moof has no traf")
			}
			primary := trafs[0]
			if !(primary.isVideo && primary.sampleCount > 0) {
				for _, cand := range trafs[1:] {
					if cand.isVideo && cand.sampleCount > 0 {
						primary = cand
						break
					}
				}
			}
			var durMS int64
			if primary.timescale > 0 {
				durMS = cmaf.RescaleInt64(int64(primary.dur), cmaf.MillisecondsPerSecond, int64(primary.timescale))
			}
			pending = computeParsedFragment{
				Sequence:       seq,
				Timescale:      primary.timescale,
				BaseDecodeTime: primary.bdt,
				DurationUnits:  primary.dur,
				DurationMS:     durMS,
			}
			hasMoof = true
		case "mdat":
			if !hasMoof {
				return fmt.Errorf("mdat without preceding moof")
			}
			hasFrag = true
			hasMoof = false
		}
		return nil
	}); err != nil {
		t.Fatalf("parseEmittedFragment frag: %v", err)
	}
	if !hasFrag {
		t.Fatal("parseEmittedFragment: no moof+mdat fragment found")
	}
	return pending
}

func TestLocalFFmpegRunnerSeekedWindowCanonicalTiming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("window_cmaf_rebases_zero_tfdt_and_sets_sequence", func(t *testing.T) {
		const (
			startSeg  = 5
			gridMS    = int64(4000)
			fragCount = 3
		)
		runner := newFakeHelperPoolRunner(t, buildSyntheticCMAFStream(t, false, int64(startSeg)*gridMS, fragCount, gridMS))

		var (
			initSeg []byte
			emitted = make(map[int][]byte)
			order   []int
		)
		err := testRunStream(ctx, runner, SegmentRequest{
			SessionID:      1,
			AssetID:        42,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "muxed",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:            "/tmp/fake-input.mkv",
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				VideoCodec:       "h264",
				AudioCodec:       "aac",
			},
		}, func(segIndex int, data []byte) error {
			order = append(order, segIndex)
			cp := append([]byte(nil), data...)
			if segIndex == -1 {
				initSeg = cp
			} else {
				emitted[segIndex] = cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunStream: %v", err)
		}
		if len(order) != 1+fragCount || order[0] != -1 {
			t.Fatalf("unexpected emit order: %v", order)
		}

		for offset := 0; offset < fragCount; offset++ {
			segIdx := startSeg + offset
			if order[offset+1] != segIdx {
				t.Fatalf("order[%d] = %d, want %d", offset+1, order[offset+1], segIdx)
			}
			frag := parseEmittedFragment(t, initSeg, emitted[segIdx])
			wantSeq := uint32(segIdx + 1)
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("seg %d: mfhd.sequence_number = %d, want %d", segIdx, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("seg %d: tfdt = %d, want %d", segIdx, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("window_cmaf_idempotent_when_ffmpeg_already_anchored_tfdt", func(t *testing.T) {
		const (
			startSeg  = 5
			gridMS    = int64(4000)
			fragCount = 2
		)
		runner := newFakeHelperPoolRunner(t, buildSyntheticCMAFStream(t, false, int64(startSeg)*gridMS, fragCount, gridMS))

		var (
			initSeg []byte
			emitted = make(map[int][]byte)
		)
		err := testRunStream(ctx, runner, SegmentRequest{
			SessionID:      2,
			AssetID:        43,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:            "/tmp/fake-input.mkv",
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				VideoCodec:       "h264",
				AudioCodec:       "aac",
			},
		}, func(segIndex int, data []byte) error {
			cp := append([]byte(nil), data...)
			if segIndex == -1 {
				initSeg = cp
			} else {
				emitted[segIndex] = cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunStream: %v", err)
		}

		for offset := 0; offset < fragCount; offset++ {
			segIdx := startSeg + offset
			frag := parseEmittedFragment(t, initSeg, emitted[segIdx])
			wantSeq := uint32(segIdx + 1)
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("seg %d: mfhd.sequence_number = %d, want %d", segIdx, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("seg %d: tfdt = %d (must not double-shift), want %d", segIdx, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("audio_cmaf_rebases_zero_tfdt_with_explicit_start_ms", func(t *testing.T) {
		const (
			startSeg  = 8
			gridMS    = int64(4000)
			startMS   = int64(32000)
			fragCount = 2
		)
		runner := newFakeHelperPoolRunner(t, buildSyntheticCMAFStream(t, true, startMS, fragCount, gridMS))

		var (
			initSeg []byte
			emitted = make(map[int][]byte)
		)
		err := testRunStream(ctx, runner, SegmentRequest{
			SessionID:      3,
			AssetID:        44,
			MediaRevision:  1,
			ProfileHash:    "audio-aac",
			Track:          "audio-1",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeAudioCMAF,
			AudioSpec: &hwspec.AudioTranscodeSpec{
				Input:            "/tmp/fake-input.mkv",
				AudioStreamIndex: 1,
				AudioCodec:       "aac",
				StartMS:          startMS,
			},
		}, func(segIndex int, data []byte) error {
			cp := append([]byte(nil), data...)
			if segIndex == -1 {
				initSeg = cp
			} else {
				emitted[segIndex] = cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunStream: %v", err)
		}

		for offset := 0; offset < fragCount; offset++ {
			segIdx := startSeg + offset
			frag := parseEmittedFragment(t, initSeg, emitted[segIdx])
			wantSeq := uint32(startSeg + 1 + offset)
			wantDTS := uint64(startMS+int64(offset)*gridMS) * 48
			if frag.Sequence != wantSeq {
				t.Errorf("seg %d: mfhd.sequence_number = %d, want %d", segIdx, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("seg %d: tfdt = %d, want %d", segIdx, frag.BaseDecodeTime, wantDTS)
			}
		}
	})
}

func buildSyntheticMultiFrameAACStream(t *testing.T, baseStartUnits uint64, chunks, framesPerChunk int) []byte {
	t.Helper()
	initBytes, err := cmaftest.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: testSampleAACASC(),
		},
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	var buf bytes.Buffer
	buf.Write(initBytes)
	curDTS := baseStartUnits
	for c := 0; c < chunks; c++ {
		samples := make([]cmaf.Sample, framesPerChunk)
		for i := range samples {
			samples[i] = cmaf.Sample{
				Data:     []byte{byte(c), byte(i), 0xaa, 0xbb, 0xcc, 0xdd},
				Duration: 1024,
				IsSync:   true,
			}
		}
		seg, err := cmaftest.BuildMediaSegment(uint32(c+1), []cmaf.SegmentTrack{
			{
				TrackID:             1,
				Codec:               cmaf.CodecAAC,
				BaseMediaDecodeTime: curDTS,
				Samples:             samples,
			},
		})
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", c+1, err)
		}
		buf.Write(seg)
		curDTS += uint64(framesPerChunk) * 1024
	}
	return buf.Bytes()
}

func buildSyntheticAlignedAudioMediaFrameStream(t *testing.T, startSeg int, schedule []cmaf.SegmentSpec) []byte {
	t.Helper()
	initBytes, err := cmaftest.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: testSampleAACASC(),
		},
	})
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}
	var buf bytes.Buffer
	fw := mediaframe.NewWriter(&buf)
	_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagAudio, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initBytes)
	for i, slot := range schedule {
		durMS := max(int64(1), slot.EndMS-slot.StartMS)
		seg, err := cmaftest.BuildMediaSegment(uint32(startSeg+i+1), []cmaf.SegmentTrack{
			{
				TrackID:             1,
				Codec:               cmaf.CodecAAC,
				BaseMediaDecodeTime: uint64(slot.StartMS) * 48,
				Samples: []cmaf.Sample{
					{Data: []byte{byte(i), 0x11, 0x22, 0x33}, Duration: uint32(durMS * 48), IsSync: true},
				},
			},
		})
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", i, err)
		}
		_ = fw.WriteFrame(mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      mediaframe.FlagAudio | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			SegIndex:   uint32(startSeg + i),
			PartIndex:  0,
			StartUS:    slot.StartMS * 1000,
			DurationUS: uint32(durMS * 1000),
		}, seg)
	}
	_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagAudio | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
	return buf.Bytes()
}

func TestLocalFFmpegRunnerAudioScheduleAlignment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Variable natural-GOP schedule:
	// seg 0: [0, 3840ms), seg 1: [3840, 8120ms), seg 2: [8120, 11960ms)
	schedule := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 3840},
		{StartMS: 3840, EndMS: 8120},
		{StartMS: 8120, EndMS: 11960},
	}

	t.Run("synthetic_seeked_start_aligns_and_anchors", func(t *testing.T) {
		runner := newFakeHelperPoolRunner(t, buildSyntheticAlignedAudioMediaFrameStream(t, 1, schedule[1:]))

		var (
			initSeg []byte
			order   []int
			emitted = make(map[int][]byte)
		)
		err := testRunStream(ctx, runner, SegmentRequest{
			SessionID:       10,
			AssetID:         100,
			MediaRevision:   1,
			ProfileHash:     "hybrid-aac",
			Track:           "audio-1",
			SegmentIndex:    1,
			GridDurationMS:  4000,
			Mode:            ModeAudioCMAF,
			SegmentSchedule: schedule,
			AudioSpec: &hwspec.AudioTranscodeSpec{
				Input:            "/tmp/fake-input.mp4",
				AudioStreamIndex: 1,
				AudioCodec:       "aac",
			},
		}, func(segIndex int, data []byte) error {
			order = append(order, segIndex)
			cp := append([]byte(nil), data...)
			if segIndex == -1 {
				initSeg = cp
			} else {
				emitted[segIndex] = cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunStream: %v", err)
		}
		if len(order) != 3 || order[0] != -1 || order[1] != 1 || order[2] != 2 {
			t.Fatalf("unexpected emit order: %v, want [-1 1 2]", order)
		}

		f1 := parseEmittedFragment(t, initSeg, emitted[1])
		f2 := parseEmittedFragment(t, initSeg, emitted[2])
		wantStartUnits := uint64(3840 * 48) // 184320
		if f1.Sequence != 2 || f1.BaseDecodeTime != wantStartUnits {
			t.Fatalf("seg 1 got seq=%d bdt=%d, want seq=2 bdt=%d", f1.Sequence, f1.BaseDecodeTime, wantStartUnits)
		}
		if f2.Sequence != 3 || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
			t.Fatalf("seg 2 got seq=%d bdt=%d, want seq=3 bdt=%d", f2.Sequence, f2.BaseDecodeTime, f1.BaseDecodeTime+f1.DurationUnits)
		}
		// Seg 1 covers [3840, 8120) -> 4280ms -> 201 AAC frames = 4288ms.
		if f1.DurationMS < 4260 || f1.DurationMS > 4310 {
			t.Fatalf("seg 1 durationMS = %d, want ~4288ms", f1.DurationMS)
		}
	})

	t.Run("real_ffmpeg_audio_schedule_alignment", func(t *testing.T) {
		_, cpuBin := ResolveWorkerBins("")
		if cpuBin == "" {
			t.Skip("goby-cpu-worker not found on PATH")
		}
		ffmpegBin, err := exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg fixture synthesizer not found on PATH")
		}
		dir := t.TempDir()
		wavPath := filepath.Join(dir, "tone.wav")
		genCmd := exec.CommandContext(ctx, ffmpegBin,
			"-hide_banner", "-loglevel", "error",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
			"-y", wavPath,
		)
		if out, err := genCmd.CombinedOutput(); err != nil {
			t.Fatalf("generate synthetic wav: %v: %s", err, string(out))
		}

		var helperArgs []string
		if filepath.Base(cpuBin) != "goby-cpu-worker" {
			helperArgs = []string{"--profile", "cpu"}
		}
		pool := gpupool.New(gpupool.Config{
			HelperBin:  cpuBin,
			HelperArgs: helperArgs,
			PoolSize:   1,
			CacheDir:   filepath.Join(dir, "cache"),
			Hardware:   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
		})
		if err := pool.Start(ctx); err != nil {
			t.Fatalf("start goby-media-worker pool: %v", err)
		}
		defer func() { _ = pool.Close(context.Background()) }()
		runner := &HelperPoolRunner{Pool: pool, Hardware: hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}}
		var (
			initSeg []byte
			order   []int
			emitted = make(map[int][]byte)
		)
		err = testRunStream(ctx, runner, SegmentRequest{
			SessionID:       11,
			AssetID:         101,
			MediaRevision:   1,
			ProfileHash:     "hybrid-aac",
			Track:           "audio-1",
			SegmentIndex:    0,
			GridDurationMS:  4000,
			Mode:            ModeAudioCMAF,
			SegmentSchedule: schedule,
			AudioSpec: &hwspec.AudioTranscodeSpec{
				Input:            wavPath,
				AudioStreamIndex: 0,
				AudioCodec:       "aac",
				Channels:         2,
				SampleRate:       48000,
			},
		}, func(segIndex int, data []byte) error {
			order = append(order, segIndex)
			cp := append([]byte(nil), data...)
			if segIndex == -1 {
				initSeg = cp
			} else {
				emitted[segIndex] = cp
			}
			return nil
		})
		if err != nil {
			t.Fatalf("real ffmpeg RunStream: %v", err)
		}
		if len(order) != 4 || order[0] != -1 || order[1] != 0 || order[2] != 1 || order[3] != 2 {
			t.Fatalf("real ffmpeg emit order = %v, want [-1 0 1 2]", order)
		}
		f0 := parseEmittedFragment(t, initSeg, emitted[0])
		f1 := parseEmittedFragment(t, initSeg, emitted[1])
		f2 := parseEmittedFragment(t, initSeg, emitted[2])
		if f0.Sequence != 1 || f1.Sequence != 1025 || f2.Sequence != 2049 {
			t.Fatalf("unexpected sequences: %d, %d, %d (want canonical 1024-stride 1, 1025, 2049)", f0.Sequence, f1.Sequence, f2.Sequence)
		}
		if f1.BaseDecodeTime != f0.BaseDecodeTime+f0.DurationUnits || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
			t.Fatalf("non-monotonic real ffmpeg tfdt: f0=(%d+%d) f1=(%d+%d) f2=(%d)",
				f0.BaseDecodeTime, f0.DurationUnits, f1.BaseDecodeTime, f1.DurationUnits, f2.BaseDecodeTime)
		}
		if f0.DurationMS < 3800 || f0.DurationMS > 3880 {
			t.Errorf("real ffmpeg seg 0 durationMS = %d, want ~3840ms", f0.DurationMS)
		}
		if f1.DurationMS < 4240 || f1.DurationMS > 4320 {
			t.Errorf("real ffmpeg seg 1 durationMS = %d, want ~4280ms", f1.DurationMS)
		}
	})
}


type gatedProgressiveRunner struct {
	starts      atomic.Int64
	chunk0      []byte
	chunk1      []byte
	chunk0Sent  chan struct{}
	releaseGate chan struct{}
	seekChunk   []byte
	onRun       func(ctx context.Context, req SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error
}

func (r *gatedProgressiveRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emitChunk := func(segIndex int, chunk []byte, isFinal bool) error {
		return emitPart(segIndex, mediaframe.Header{}, chunk, isFinal)
	}
	r.starts.Add(1)
	if r.onRun != nil {
		return r.onRun(ctx, req, emitChunk)
	}
	if err := emitChunk(-1, []byte("init-mp4"), true); err != nil {
		return err
	}
	if req.SegmentIndex == 0 {
		if err := emitChunk(0, r.chunk0, false); err != nil {
			return err
		}
		select {
		case r.chunk0Sent <- struct{}{}:
		default:
		}
		select {
		case <-r.releaseGate:
		case <-ctx.Done():
			return ctx.Err()
		}
		if err := emitChunk(0, r.chunk1, true); err != nil {
			return err
		}
		return nil
	}
	return emitChunk(req.SegmentIndex, r.seekChunk, true)
}

func TestSchedulerProgressiveFirstChunkLatencyAndCoalescing(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &gatedProgressiveRunner{
		chunk0:      []byte("moof0+mdat0-500ms-idr|"),
		chunk1:      []byte("moof1+mdat1-tail-3500ms"),
		chunk0Sent:  make(chan struct{}, 1),
		releaseGate: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	req1 := SegmentRequest{
		SessionID:      101,
		AssetID:        500,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	sub1Chunk0 := make(chan []byte, 1)
	sub1Done := make(chan struct {
		fromCache bool
		total     int
		data      []byte
		err       error
	}, 1)

	go func() {
		var buf bytes.Buffer
		first := true
		fromCache, total, serr := sched.testStreamSegment(ctx, req1, func(chunk []byte) error {
			cp := append([]byte(nil), chunk...)
			_, _ = buf.Write(cp)
			if first {
				first = false
				sub1Chunk0 <- cp
			}
			return nil
		})
		sub1Done <- struct {
			fromCache bool
			total     int
			data      []byte
			err       error
		}{fromCache: fromCache, total: total, data: buf.Bytes(), err: serr}
	}()

	// Subscriber 1 MUST receive Chunk 0 immediately BEFORE Chunk 1 gate is opened!
	select {
	case got0 := <-sub1Chunk0:
		if !bytes.Equal(got0, runner.chunk0) {
			t.Fatalf("sub1 chunk0 = %q, want %q", got0, runner.chunk0)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for progressive chunk 0 before chunk 1 gate opened")
	}

	// segcache must NOT hold a partial truncated segment while in-flight.
	if _, cerr := cache.Get(ctx, req1.CacheKey(0)); cerr == nil {
		t.Fatal("segcache unexpectedly contained partial in-flight segment before isFinal")
	}

	// Second concurrent subscriber (different session) joining mid-segment MUST
	// coalesce onto the active stream (zero duplicate transcode), receive Chunk 0
	// immediately, and then receive Chunk 1 once the gate opens.
	req2 := req1
	req2.SessionID = 202
	sub2Chunk0 := make(chan []byte, 1)
	sub2Done := make(chan struct {
		fromCache bool
		total     int
		data      []byte
		err       error
	}, 1)

	go func() {
		var buf bytes.Buffer
		first := true
		fromCache, total, serr := sched.testStreamSegment(ctx, req2, func(chunk []byte) error {
			cp := append([]byte(nil), chunk...)
			_, _ = buf.Write(cp)
			if first {
				first = false
				sub2Chunk0 <- cp
			}
			return nil
		})
		sub2Done <- struct {
			fromCache bool
			total     int
			data      []byte
			err       error
		}{fromCache: fromCache, total: total, data: buf.Bytes(), err: serr}
	}()

	select {
	case got0 := <-sub2Chunk0:
		if !bytes.Equal(got0, runner.chunk0) {
			t.Fatalf("sub2 chunk0 = %q, want %q", got0, runner.chunk0)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced subscriber to receive chunk 0 mid-segment")
	}

	if starts := runner.starts.Load(); starts != 1 {
		t.Fatalf("expected 1 runner start (zero duplicate transcode), got %d", starts)
	}

	// Release Chunk 1 gate to complete the 4.0s segment.
	close(runner.releaseGate)

	wantFull := append(append([]byte(nil), runner.chunk0...), runner.chunk1...)
	res1 := <-sub1Done
	if res1.err != nil || res1.fromCache || !bytes.Equal(res1.data, wantFull) || res1.total != len(wantFull) {
		t.Fatalf("sub1 result = {fromCache:%v total:%d data:%q err:%v}, want full %q",
			res1.fromCache, res1.total, res1.data, res1.err, wantFull)
	}
	res2 := <-sub2Done
	if res2.err != nil || res2.fromCache || !bytes.Equal(res2.data, wantFull) || res2.total != len(wantFull) {
		t.Fatalf("sub2 result = {fromCache:%v total:%d data:%q err:%v}, want full %q",
			res2.fromCache, res2.total, res2.data, res2.err, wantFull)
	}
	if starts := runner.starts.Load(); starts != 1 {
		t.Fatalf("expected 1 total runner start after coalesced completion, got %d", starts)
	}

	// Complete 4.0s segment MUST now be committed once in segcache.
	cached, err := cache.Get(ctx, req1.CacheKey(0))
	if err != nil {
		t.Fatalf("segcache.Get(0) after completion: %v", err)
	}
	if !bytes.Equal(cached, wantFull) {
		t.Fatalf("segcache payload = %q, want %q", cached, wantFull)
	}

	// Subsequent StreamSegment hits warm cache in a single write with fromCache=true.
	var warmChunks int
	var warmBuf bytes.Buffer
	fromCache, total, err := sched.testStreamSegment(ctx, req1, func(chunk []byte) error {
		warmChunks++
		_, _ = warmBuf.Write(chunk)
		return nil
	})
	if err != nil || !fromCache || warmChunks != 1 || total != len(wantFull) || !bytes.Equal(warmBuf.Bytes(), wantFull) {
		t.Fatalf("warm hit = {fromCache:%v chunks:%d total:%d data:%q err:%v}",
			fromCache, warmChunks, total, warmBuf.Bytes(), err)
	}
}

func TestSchedulerMidSegmentSeekPreemptionDoesNotPolluteCache(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &gatedProgressiveRunner{
		chunk0:      []byte("partial-seg0-chunk0"),
		chunk1:      []byte("never-reached-chunk1"),
		seekChunk:   []byte("complete-seg10-payload"),
		chunk0Sent:  make(chan struct{}, 1),
		releaseGate: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 1, // single slot proves zero-429 same-session slot reuse
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	baseReq := SegmentRequest{
		SessionID:      777,
		AssetID:        501,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	gotChunk0 := make(chan struct{}, 1)
	seg0ErrCh := make(chan error, 1)
	go func() {
		_, _, serr := sched.testStreamSegment(ctx, baseReq, func(chunk []byte) error {
			select {
			case gotChunk0 <- struct{}{}:
			default:
			}
			return nil
		})
		seg0ErrCh <- serr
	}()

	select {
	case <-gotChunk0:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for seg0 chunk0 before seek")
	}

	// Same session seeks to seg 10 mid-segment while seg 0 is blocked on Chunk 1.
	seekReq := baseReq
	seekReq.SegmentIndex = 10
	got10, err := sched.FetchSegment(ctx, seekReq)
	if err != nil {
		t.Fatalf("seek FetchSegment(10) failed (should reuse slot cleanly): %v", err)
	}
	if !bytes.Equal(got10, runner.seekChunk) {
		t.Fatalf("seg10 payload = %q, want %q", got10, runner.seekChunk)
	}

	select {
	case seg0Err := <-seg0ErrCh:
		if !errors.Is(seg0Err, ErrPreempted) {
			t.Fatalf("preempted seg0 error = %v, want ErrPreempted", seg0Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for preempted seg0 StreamSegment to exit")
	}

	// Truncated seg 0 MUST NOT exist in segcache!
	if _, cerr := cache.Get(ctx, baseReq.CacheKey(0)); cerr == nil {
		t.Fatal("truncated preempted seg0 polluted segcache!")
	}
	// Completed seg 10 MUST exist in segcache.
	if gotCached, cerr := cache.Get(ctx, baseReq.CacheKey(10)); cerr != nil || !bytes.Equal(gotCached, runner.seekChunk) {
		t.Fatalf("seg10 cache = %q err=%v, want %q", gotCached, cerr, runner.seekChunk)
	}
}

func TestSchedulerCachedSeekFarAheadRetiresObsoleteStreamWithoutRunaway(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := newSyntheticStreamRunner(600, 30*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  4,
		QueueTimeout:  500 * time.Millisecond,
		BatchSegments: 16,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	baseReq := SegmentRequest{
		SessionID:      101,
		AssetID:        42,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	if _, err := sched.FetchSegment(ctx, baseReq); err != nil {
		t.Fatalf("FetchSegment(0): %v", err)
	}

	// Stream is actively encoding its short batch [0..15] while holding a slot.
	if st := sched.Stats(); st.UsedSlots != 1 || st.ActiveStreams != 1 {
		t.Fatalf("expected active batch stream holding 1 slot, got %+v", st)
	}

	// Pre-populate seg/500 in shared segcache (warm hit far outside batch window).
	seg500Payload := []byte("cached-seg-500")
	if err := cache.Put(ctx, baseReq.CacheKey(500), seg500Payload); err != nil {
		t.Fatalf("cache.Put(500): %v", err)
	}

	seekReq := baseReq
	seekReq.SegmentIndex = 500
	var gotBuf bytes.Buffer
	fromCache, _, err := sched.testStreamSegment(ctx, seekReq, func(chunk []byte) error {
		_, _ = gotBuf.Write(chunk)
		return nil
	})
	if err != nil || !fromCache || !bytes.Equal(gotBuf.Bytes(), seg500Payload) {
		t.Fatalf("StreamSegment(500) = (fromCache=%v data=%q err=%v), want cached %q", fromCache, gotBuf.Bytes(), err, seg500Payload)
	}

	// The obsolete batch stream MUST be retired immediately (0 active runners, 0 used slots)
	// and MUST NOT continue encoding wasted segments!
	deadline := time.Now().Add(2 * time.Second)
	for (runner.active.Load() != 0 || sched.Stats().UsedSlots != 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if active := runner.active.Load(); active != 0 {
		t.Fatalf("expected obsolete stream to be retired (active=0), got %d", active)
	}
	if used := sched.Stats().UsedSlots; used != 0 {
		t.Fatalf("expected obsolete stream's compute slot to be released (UsedSlots=0), got %d", used)
	}
	if maxEm := runner.maxEmitted(101); maxEm >= 15 {
		t.Fatalf("cached seek far ahead failed to cancel obsolete batch early: maxEmitted=%d", maxEm)
	}
}

type multiAssetGatedRunner struct {
	mu          sync.Mutex
	starts      atomic.Int64
	startedCh   chan int64
	releaseGate chan struct{}
}

func (r *multiAssetGatedRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emit := func(segIndex int, data []byte) error {
		return emitPart(segIndex, mediaframe.Header{}, data, true)
	}
	r.starts.Add(1)
	if r.startedCh != nil {
		r.startedCh <- req.AssetID
	}
	select {
	case <-r.releaseGate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := emit(-1, []byte(fmt.Sprintf("init:%d", req.AssetID))); err != nil {
		return err
	}
	return emit(req.SegmentIndex, []byte(fmt.Sprintf("seg:%d:%d", req.AssetID, req.SegmentIndex)))
}

func TestSchedulerZeroSessionConcurrentRequestsDoNotPreemptEachOther(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &multiAssetGatedRunner{
		startedCh:   make(chan int64, 4),
		releaseGate: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		QueueTimeout:      time.Second,
		LookaheadSegments: 4,
		IdleTimeout:       time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	reqA := SegmentRequest{
		SessionID:      0,
		AssetID:        1001,
		MediaRevision:  1,
		ProfileHash:    "720p",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	reqB := reqA
	reqB.AssetID = 1002

	type result struct {
		data []byte
		err  error
	}
	resA := make(chan result, 1)
	resB := make(chan result, 1)
	resACoalesced := make(chan result, 1)

	go func() {
		d, e := sched.FetchSegment(ctx, reqA)
		resA <- result{d, e}
	}()
	go func() {
		d, e := sched.FetchSegment(ctx, reqB)
		resB <- result{d, e}
	}()

	// Wait until BOTH SessionID==0 streams are concurrently active in the runner.
	seen := make(map[int64]bool)
	for len(seen) < 2 {
		select {
		case aid := <-runner.startedCh:
			seen[aid] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("expected 2 concurrent SessionID==0 runners to start without preempting each other; saw %v", seen)
		}
	}

	// A third concurrent SessionID==0 request for the SAME (AssetID=1001, seg 0)
	// must coalesce cleanly onto reqA's active stream (no 3rd runner start).
	go func() {
		d, e := sched.FetchSegment(ctx, reqA)
		resACoalesced <- result{d, e}
	}()
	time.Sleep(25 * time.Millisecond)

	// Calling ReleaseSession(0) must be a safe no-op and not kill active zero-session streams.
	sched.ReleaseSession(0)

	close(runner.releaseGate)

	rA := <-resA
	rB := <-resB
	rA2 := <-resACoalesced
	if rA.err != nil || string(rA.data) != "seg:1001:0" {
		t.Fatalf("reqA = (%q, %v), want seg:1001:0", rA.data, rA.err)
	}
	if rB.err != nil || string(rB.data) != "seg:1002:0" {
		t.Fatalf("reqB = (%q, %v), want seg:1002:0", rB.data, rB.err)
	}
	if rA2.err != nil || string(rA2.data) != "seg:1001:0" {
		t.Fatalf("reqA coalesced = (%q, %v), want seg:1001:0", rA2.data, rA2.err)
	}
	if starts := runner.starts.Load(); starts != 2 {
		t.Fatalf("runner starts = %d, want 2 (2 distinct assets, 3rd coalesced)", starts)
	}
	if stats := sched.Stats(); stats.Preemptions != 0 {
		t.Fatalf("SessionID==0 requests must not preempt each other; got Preemptions=%d", stats.Preemptions)
	}
}

type perSegGatedRunner struct {
	starts      atomic.Int64
	seg50Ready  chan struct{}
	seg50Gate   chan struct{}
	seg0Started chan struct{}
	seg0Done    chan struct{}
}

func (r *perSegGatedRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emit := func(segIndex int, data []byte) error {
		return emitPart(segIndex, mediaframe.Header{}, data, true)
	}
	r.starts.Add(1)
	if err := emit(-1, []byte("init")); err != nil {
		return err
	}
	if req.SegmentIndex == 0 {
		defer close(r.seg0Done)
		select {
		case r.seg0Started <- struct{}{}:
		default:
		}
		if err := emit(0, []byte("seg:0")); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	// seg 50: hold in-flight until test releases seg50Gate so Session A can coalesce onto it.
	select {
	case r.seg50Ready <- struct{}{}:
	default:
	}
	select {
	case <-r.seg50Gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return emit(req.SegmentIndex, []byte(fmt.Sprintf("seg:%d", req.SegmentIndex)))
}

func TestSchedulerSlotHolderCoalescesOntoPeerInFlightStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &perSegGatedRunner{
		seg50Ready:  make(chan struct{}, 1),
		seg50Gate:   make(chan struct{}),
		seg0Started: make(chan struct{}, 1),
		seg0Done:    make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		QueueTimeout:      time.Second,
		LookaheadSegments: 4,
		IdleTimeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	baseReq := SegmentRequest{
		AssetID:        77,
		MediaRevision:  1,
		ProfileHash:    "1080p",
		Track:          "muxed",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	// Session A (101) acquires a pool slot on seg 0.
	reqA0 := baseReq
	reqA0.SessionID = 101
	reqA0.SegmentIndex = 0
	if _, err := sched.FetchSegment(ctx, reqA0); err != nil {
		t.Fatalf("Session A FetchSegment(0): %v", err)
	}
	<-runner.seg0Started
	if used := sched.Stats().UsedSlots; used != 1 {
		t.Fatalf("expected 1 used slot for Session A, got %d", used)
	}

	// Session B (202) starts an in-flight stream on seg 50 (blocked on seg50Gate).
	reqB50 := baseReq
	reqB50.SessionID = 202
	reqB50.SegmentIndex = 50
	bDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		d, e := sched.FetchSegment(ctx, reqB50)
		bDone <- struct {
			data []byte
			err  error
		}{d, e}
	}()
	<-runner.seg50Ready

	// Session A (currently holding a slot on seg 0) seeks to seg 50!
	// It MUST retire its obsolete seg 0 stream and coalesce onto Session B's
	// in-flight seg 50 stream instead of starting a 3rd duplicate runner.
	reqA50 := baseReq
	reqA50.SessionID = 101
	reqA50.SegmentIndex = 50
	aDone := make(chan struct {
		data []byte
		err  error
	}, 1)
	go func() {
		d, e := sched.FetchSegment(ctx, reqA50)
		aDone <- struct {
			data []byte
			err  error
		}{d, e}
	}()

	// Obsolete seg 0 stream must be canceled immediately.
	select {
	case <-runner.seg0Done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Session A's obsolete seg 0 stream to be canceled when coalescing onto peer")
	}

	// Wait for obsolete slot to be returned so only Session B's 1 slot remains in use.
	deadline := time.Now().Add(2 * time.Second)
	for sched.Stats().UsedSlots != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if used := sched.Stats().UsedSlots; used != 1 {
		t.Fatalf("expected UsedSlots=1 after Session A retired its obsolete stream, got %d", used)
	}

	close(runner.seg50Gate)

	resA := <-aDone
	resB := <-bDone
	if resA.err != nil || string(resA.data) != "seg:50" {
		t.Fatalf("Session A seek to seg 50 = (%q, %v), want seg:50", resA.data, resA.err)
	}
	if resB.err != nil || string(resB.data) != "seg:50" {
		t.Fatalf("Session B seg 50 = (%q, %v), want seg:50", resB.data, resB.err)
	}
	if starts := runner.starts.Load(); starts != 2 {
		t.Fatalf("expected 2 total runner starts (no duplicate transcode for seg 50), got %d", starts)
	}
	if coalesced := sched.Stats().CoalescedWaits; coalesced < 1 {
		t.Fatalf("expected CoalescedWaits >= 1, got %d", coalesced)
	}
}


func TestSchedulerImmediateSeekPreemptionAndBurstBatchClamping(t *testing.T) {
	t.Run("batch_mode_zero_debounce_preemption_and_burst_clamping", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}

		seg50Started := make(chan struct{}, 1)
		var (
			mu         sync.Mutex
			dispatched []SegmentRequest
		)
		runner := &g4GatedRunner{
			onStart: func(runCtx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
				mu.Lock()
				dispatched = append(dispatched, req)
				mu.Unlock()
				if err := emitPart(-1, mediaframe.Header{Type: mediaframe.TypeInit}, []byte("init"), true); err != nil {
					return err
				}
				if req.SegmentIndex == 50 {
					select {
					case seg50Started <- struct{}{}:
					default:
					}
					<-runCtx.Done()
					return runCtx.Err()
				}
				limit := 4
				if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
					limit = req.MaxBatchSegments
				}
				for seg := req.SegmentIndex; seg < req.SegmentIndex+limit; seg++ {
					if err := emitPart(seg, mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart}, []byte(fmt.Sprintf("seg-%d", seg)), true); err != nil {
						return err
					}
				}
				return nil
			},
		}

		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      2,
			BatchSegments:     4,
			QueueTimeout:      2 * time.Second,
			SeekBurstWindow:   150 * time.Millisecond,
			LookaheadSegments: 4,
			IdleTimeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		reqAt := func(seg int, rev int64) SegmentRequest {
			return SegmentRequest{
				SessionID:       901,
				IntentRevision:  rev,
				AssetID:         901,
				MediaRevision:   1,
				ProfileHash:     "720p-h264",
				Track:           "video",
				SegmentIndex:    seg,
				GridDurationMS:  4000,
				TotalDurationMS: 400 * 4000,
				Mode:            ModeWindowCMAF,
			}
		}

		// Prime playback at seg 0.
		if _, err := sched.FetchSegment(ctx, reqAt(0, 1)); err != nil {
			t.Fatalf("prime seg0: %v", err)
		}
		waitForCondition(t, 2*time.Second, "prime batch completes", func() bool {
			return segcache.Resident(cache, reqAt(0, 1).CacheKey(3)) && sched.Stats().ActiveStreams == 0
		})
		mu.Lock()
		dispatched = nil
		mu.Unlock()

		// 1. Isolated seek to seg 50 starts immediately (0ms debounce) with full batch (MaxBatchSegments==0).
		seg50ErrCh := make(chan error, 1)
		go func() {
			_, ferr := sched.FetchSegment(ctx, reqAt(50, 2))
			seg50ErrCh <- ferr
		}()
		select {
		case <-seg50Started:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for seg 50 to start")
		}

		// 2. Rapid follow-up seek to seg 100 within SeekBurstWindow MUST immediately preempt seg 50
		//    with zero blind debounce sleep AND clamp batch size to 1 segment.
		tBurst := time.Now()
		if _, err := sched.FetchSegment(ctx, reqAt(100, 3)); err != nil {
			t.Fatalf("rapid burst seek seg100: %v", err)
		}
		burstDur := time.Since(tBurst)
		if burstDur >= 30*time.Millisecond {
			t.Fatalf("rapid burst seek waited %v (expected zero blind debounce < 30ms)", burstDur)
		}
		if err := <-seg50ErrCh; !errors.Is(err, ErrPreempted) {
			t.Fatalf("superseded seg50 err = %v, want ErrPreempted", err)
		}
		waitForCondition(t, 2*time.Second, "seg100 single-segment stream exits", func() bool {
			return sched.Stats().ActiveStreams == 0 && sched.Stats().UsedSlots == 0
		})
		if segcache.Resident(cache, reqAt(100, 3).CacheKey(101)) {
			t.Fatal("rapid burst seek seg100 speculatively encoded seg101; expected single-segment clamp")
		}

		// 3. Another rapid jump to seg 150 after seg100 exited (still within SeekBurstWindow)
		//    MUST remain clamped to 1 segment and start immediately.
		tBurst2 := time.Now()
		if _, err := sched.FetchSegment(ctx, reqAt(150, 4)); err != nil {
			t.Fatalf("rapid burst seek seg150: %v", err)
		}
		if d := time.Since(tBurst2); d >= 30*time.Millisecond {
			t.Fatalf("second rapid burst seek waited %v (expected zero blind debounce < 30ms)", d)
		}
		waitForCondition(t, 2*time.Second, "seg150 single-segment stream exits", func() bool {
			return sched.Stats().ActiveStreams == 0 && sched.Stats().UsedSlots == 0
		})
		if segcache.Resident(cache, reqAt(150, 4).CacheKey(151)) {
			t.Fatal("rapid burst seek seg150 speculatively encoded seg151; expected single-segment clamp")
		}

		// 4. Sequential continuation to seg 151 resumes full 4-segment batching immediately.
		if _, err := sched.FetchSegment(ctx, reqAt(151, 4)); err != nil {
			t.Fatalf("sequential continuation seg151: %v", err)
		}
		waitForCondition(t, 2*time.Second, "sequential continuation fills [151..154]", func() bool {
			return segcache.Resident(cache, reqAt(151, 4).CacheKey(154)) && sched.Stats().ActiveStreams == 0
		})

		// 5. After waiting past SeekBurstWindow, the next isolated seek starts immediately with full batching.
		time.Sleep(170 * time.Millisecond)
		tCool := time.Now()
		if _, err := sched.FetchSegment(ctx, reqAt(250, 5)); err != nil {
			t.Fatalf("post-cooldown isolated seek seg250: %v", err)
		}
		if coolDur := time.Since(tCool); coolDur >= 30*time.Millisecond {
			t.Fatalf("post-cooldown isolated seek waited %v (expected immediate < 30ms)", coolDur)
		}
		waitForCondition(t, 2*time.Second, "post-cooldown isolated seek fills [250..253]", func() bool {
			return segcache.Resident(cache, reqAt(250, 5).CacheKey(253)) && sched.Stats().ActiveStreams == 0
		})

		mu.Lock()
		defer mu.Unlock()
		if len(dispatched) != 5 {
			t.Fatalf("dispatched %d requests, want 5: %+v", len(dispatched), dispatched)
		}
		wantClamp := []struct {
			seg   int
			clamp int
		}{
			{50, 0},
			{100, 1},
			{150, 1},
			{151, 0},
			{250, 0},
		}
		for i, w := range wantClamp {
			if dispatched[i].SegmentIndex != w.seg || dispatched[i].MaxBatchSegments != w.clamp {
				t.Fatalf("dispatch[%d] = (seg=%d MaxBatchSegments=%d), want (seg=%d MaxBatchSegments=%d)",
					i, dispatched[i].SegmentIndex, dispatched[i].MaxBatchSegments, w.seg, w.clamp)
			}
		}
	})

	t.Run("continuous_mode_burst_clamps_to_single_segment", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		cache, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		runner := newSyntheticStreamRunner(400, 1*time.Millisecond)
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      2,
			QueueTimeout:      2 * time.Second,
			SeekBurstWindow:   150 * time.Millisecond,
			LookaheadSegments: 4,
			IdleTimeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		reqAt := func(seg int) SegmentRequest {
			return SegmentRequest{
				SessionID:      902,
				AssetID:        902,
				MediaRevision:  1,
				ProfileHash:    "720p-h264",
				Track:          "muxed",
				SegmentIndex:   seg,
				GridDurationMS: 4000,
				Mode:           ModeWindowCMAF,
			}
		}

		// Prime seg 0 -> continuous stream active.
		if _, err := sched.FetchSegment(ctx, reqAt(0)); err != nil {
			t.Fatalf("prime seg0: %v", err)
		}
		// Isolated first seek to seg 50 -> immediate, continuous lookahead active.
		tFirst := time.Now()
		if _, err := sched.FetchSegment(ctx, reqAt(50)); err != nil {
			t.Fatalf("isolated seek seg50: %v", err)
		}
		if d := time.Since(tFirst); d >= 30*time.Millisecond {
			t.Fatalf("isolated seek waited %v (expected immediate < 30ms)", d)
		}

		// Rapid follow-up seek to seg 100 within SeekBurstWindow -> immediate preemption + 1-seg clamp.
		tBurst := time.Now()
		if _, err := sched.FetchSegment(ctx, reqAt(100)); err != nil {
			t.Fatalf("burst seek seg100: %v", err)
		}
		if d := time.Since(tBurst); d >= 30*time.Millisecond {
			t.Fatalf("burst seek waited %v (expected zero blind debounce < 30ms)", d)
		}
		waitForCondition(t, 2*time.Second, "clamped continuous burst exits cleanly", func() bool {
			return sched.Stats().ActiveStreams == 0 && sched.Stats().UsedSlots == 0
		})
		if segcache.Resident(cache, reqAt(100).CacheKey(101)) {
			t.Fatal("continuous mode rapid burst seek speculatively encoded seg101; expected single-segment clamp")
		}
	})
}

func TestSchedulerDemuxedVideoAndAudioLanesNeverPreemptEachOther(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := newSyntheticStreamRunner(40, 8*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		QueueTimeout:      2 * time.Second,
		LookaheadSegments: 4,
		IdleTimeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	// Concurrent demuxed video + audio-1 requests for the SAME playback SessionID
	// must run in isolated lanes with ZERO ErrPreempted (409 Conflict).
	videoReq := SegmentRequest{
		SessionID:      55,
		AssetID:        550,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	audioReq := SegmentRequest{
		SessionID:      55,
		AssetID:        550,
		MediaRevision:  1,
		ProfileHash:    "audio-aac-c2",
		Track:          "audio-1",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeAudioCMAF,
	}

	var wg sync.WaitGroup
	var vErr, aErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = sched.FetchSegment(ctx, videoReq)
	}()
	go func() {
		defer wg.Done()
		_, aErr = sched.FetchSegment(ctx, audioReq)
	}()
	wg.Wait()

	if vErr != nil || aErr != nil {
		t.Fatalf("concurrent demuxed tracks preempted each other: video=%v audio=%v", vErr, aErr)
	}
	if st := sched.Stats(); st.Preemptions != 0 || st.ActiveSessions != 1 {
		t.Fatalf("expected 0 preemptions and 1 logical active session, got %+v", st)
	}

	// Concurrent seek on both video and audio-1 to seg 20 must also succeed cleanly.
	videoReq.SegmentIndex = 20
	audioReq.SegmentIndex = 20
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, vErr = sched.FetchSegment(ctx, videoReq)
	}()
	go func() {
		defer wg.Done()
		_, aErr = sched.FetchSegment(ctx, audioReq)
	}()
	wg.Wait()
	if vErr != nil || aErr != nil {
		t.Fatalf("concurrent demuxed seek failed: video=%v audio=%v", vErr, aErr)
	}

	// ReleaseSession must cleanly tear down BOTH video and audio lanes.
	sched.ReleaseSession(55)
	if st := sched.Stats(); st.ActiveSessions != 0 || st.UsedSlots != 0 {
		t.Fatalf("ReleaseSession left active state: %+v", st)
	}
}

type funcStreamRunner func(ctx context.Context, req SegmentRequest, emit func(int, []byte) error) error

func (f funcStreamRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return f(ctx, req, func(segIdx int, data []byte) error {
		return emitPart(segIdx, mediaframe.Header{}, data, true)
	})
}

func TestSchedulerShortForwardSeekPreemptsInsteadOfLinearWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var (
		mu           sync.Mutex
		startedAtSeg []int
		seg7Blocked  = make(chan struct{})
		releaseSeg7  = make(chan struct{})
	)
	runner := funcStreamRunner(func(runCtx context.Context, req SegmentRequest, emit func(int, []byte) error) error {
		mu.Lock()
		startedAtSeg = append(startedAtSeg, req.SegmentIndex)
		mu.Unlock()
		if err := emit(-1, []byte("init")); err != nil {
			return err
		}
		for seg := req.SegmentIndex; seg < req.SegmentIndex+6; seg++ {
			if req.SegmentIndex == 6 && seg == 7 {
				select {
				case <-seg7Blocked:
				default:
					close(seg7Blocked)
				}
				select {
				case <-runCtx.Done():
					return runCtx.Err()
				case <-releaseSeg7:
				}
			}
			if err := emit(seg, []byte(fmt.Sprintf("seg-%d", seg))); err != nil {
				return err
			}
		}
		return nil
	})

	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		LookaheadSegments: 6, // 24s backpressure watermark
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() {
		close(releaseSeg7)
		_ = sched.Close()
	}()

	req := SegmentRequest{
		SessionID:      77,
		AssetID:        77,
		MediaRevision:  1,
		ProfileHash:    "720p-h264",
		Track:          "video",
		SegmentIndex:   6,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	data6, err := sched.FetchSegment(ctx, req)
	if err != nil || string(data6) != "seg-6" {
		t.Fatalf("FetchSegment(6): data=%q err=%v", string(data6), err)
	}
	// Wait until the stream is actively blocked encoding seg/7.
	<-seg7Blocked

	// Jumping forward to seg/9 skips 2 un-encoded segments (seg/7 + seg/8) inside the
	// 24s lookahead watermark. Scheduler must preempt seg/6 immediately and start at seg/9
	// instead of blocking on seg/7 + seg/8.
	req.SegmentIndex = 9
	t0 := time.Now()
	data9, err := sched.FetchSegment(ctx, req)
	elapsed := time.Since(t0)
	if err != nil || string(data9) != "seg-9" {
		t.Fatalf("FetchSegment(9): data=%q err=%v", string(data9), err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("short forward seek seg 6->9 took %v, expected immediate preemption", elapsed)
	}
	mu.Lock()
	gotStarts := append([]int(nil), startedAtSeg...)
	mu.Unlock()
	if len(gotStarts) != 2 || gotStarts[0] != 6 || gotStarts[1] != 9 {
		t.Fatalf("expected stream starts [6, 9], got %v", gotStarts)
	}
	if st := sched.Stats(); st.Preemptions < 1 {
		t.Fatalf("expected >=1 preemption on short forward seek 6->9, got %+v", st)
	}
}

type fnRunner struct {
	fn func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error
}

func (f *fnRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return f.fn(ctx, req, func(segIdx int, data []byte) error {
		return emitPart(segIdx, mediaframe.Header{}, data, true)
	})
}

type batchCountingRunner struct {
	batchSize  int
	mu         sync.Mutex
	emits      map[int]int
	maxBatches []int
}

func (r *batchCountingRunner) BatchSize() int { return r.batchSize }

func (r *batchCountingRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	emit := func(segIdx int, data []byte) error {
		return emitPart(segIdx, mediaframe.Header{}, data, true)
	}
	start := req.SegmentIndex
	if start < 0 {
		start = 0
	}
	limit := r.batchSize
	if req.MaxBatchSegments > 0 && (limit == 0 || req.MaxBatchSegments < limit) {
		limit = req.MaxBatchSegments
	}
	r.mu.Lock()
	r.maxBatches = append(r.maxBatches, limit)
	r.mu.Unlock()

	if err := emit(-1, []byte("init")); err != nil {
		return err
	}
	for i := 0; i < limit; i++ {
		seg := start + i
		if err := emit(seg, []byte(fmt.Sprintf("seg-%d", seg))); err != nil {
			return err
		}
		r.mu.Lock()
		r.emits[seg]++
		r.mu.Unlock()
	}
	return nil
}

func TestSchedulerShortBatchClampsAtCachedBoundaryForStaggeredSessions(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &batchCountingRunner{batchSize: 4, emits: make(map[int]int)}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 4,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	baseReq := SegmentRequest{
		AssetID:        501,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	// User A starts at seg 2 -> encodes full 4-segment batch [2, 3, 4, 5].
	reqA := baseReq
	reqA.SessionID = 1001
	reqA.SegmentIndex = 2
	if _, err := sched.FetchSegment(ctx, reqA); err != nil {
		t.Fatalf("User A seg 2: %v", err)
	}
	// Wait until batch [2..5] is fully warm in cache.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, cerr := cache.Get(ctx, reqA.CacheKey(5)); cerr == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// User B starts at seg 0 (2 segments behind User A). Scheduler must clamp
	// User B's batch to MaxBatchSegments=2 ([0, 1] only) and never re-encode 2 or 3.
	reqB := baseReq
	reqB.SessionID = 1002
	for seg := 0; seg <= 5; seg++ {
		reqB.SegmentIndex = seg
		got, err := sched.FetchSegment(ctx, reqB)
		if err != nil || string(got) != fmt.Sprintf("seg-%d", seg) {
			t.Fatalf("User B seg %d: got=%q err=%v", seg, string(got), err)
		}
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	for seg := 2; seg <= 5; seg++ {
		if runner.emits[seg] != 1 {
			t.Fatalf("expected seg %d encoded exactly once across staggered sessions, got %d", seg, runner.emits[seg])
		}
	}
	if len(runner.maxBatches) < 2 || runner.maxBatches[1] != 2 {
		t.Fatalf("expected User B batch clamped to 2 segments, got maxBatches=%v", runner.maxBatches)
	}
	if st := sched.Stats(); st.OverlapSaves < 2 {
		t.Fatalf("expected OverlapSaves >= 2, got %+v", st)
	}
}

func TestSchedulerContinuousModeStopsAtCachedBoundaryForStaggeredSessions(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var (
		mu    sync.Mutex
		emits = make(map[int]int)
	)
	runner := &fnRunner{fn: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		start := max(req.SegmentIndex, 0)
		if err := emit(-1, []byte("init")); err != nil {
			return err
		}
		limit := 6
		if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limit {
			limit = req.MaxBatchSegments
		}
		for seg := start; seg < start+limit; seg++ {
			mu.Lock()
			emits[seg]++
			mu.Unlock()
			if err := emit(seg, []byte(fmt.Sprintf("seg-%d", seg))); err != nil {
				return err
			}
		}
		return nil
	}}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  4,
		BatchSegments: 6,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	baseReq := SegmentRequest{
		AssetID:        502,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	// Pre-warm seg 3..5 as if User A already transcoded ahead.
	for seg := 3; seg <= 5; seg++ {
		if err := cache.Put(ctx, baseReq.CacheKey(seg), []byte(fmt.Sprintf("seg-%d", seg))); err != nil {
			t.Fatalf("Put seg %d: %v", seg, err)
		}
	}

	// User B starts continuous playback at seg 0 -> encodes 0, 1, 2 and stops
	// cleanly before re-encoding already-cached seg 3.
	reqB := baseReq
	reqB.SessionID = 2001
	for seg := 0; seg <= 5; seg++ {
		reqB.SegmentIndex = seg
		got, err := sched.FetchSegment(ctx, reqB)
		if err != nil || string(got) != fmt.Sprintf("seg-%d", seg) {
			t.Fatalf("User B seg %d: got=%q err=%v", seg, string(got), err)
		}
	}

	// Wait briefly for User B's runner to exit after stopping at seg 2.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && sched.Stats().ActiveStreams > 0 {
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if emits[0] != 1 || emits[1] != 1 || emits[2] != 1 {
		t.Fatalf("expected seg 0..2 encoded once, got %v", emits)
	}
	if emits[3] != 0 || emits[4] != 0 || emits[5] != 0 {
		t.Fatalf("continuous mode must not re-encode already cached seg 3..5, got %v", emits)
	}
	if st := sched.Stats(); st.OverlapSaves < 1 {
		t.Fatalf("expected OverlapSaves >= 1 in continuous mode, got %+v", st)
	}
}

func TestSchedulerCrossSessionPendingStartCoalescesInitAndSeg0(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var starts atomic.Int32
	runner := &fnRunner{fn: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		starts.Add(1)
		time.Sleep(25 * time.Millisecond)
		if err := emit(-1, []byte("init")); err != nil {
			return err
		}
		return emit(0, []byte("seg-0"))
	}}
	// Use 1 slot held briefly by an unrelated session so Session A is in the
	// pendingStart state while Session B arrives for seg 0.
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 1,
		QueueTimeout: 2 * time.Second,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	releaseBlocker := holdSchedulerSlot(t, sched)

	baseReq := SegmentRequest{
		AssetID:        503,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 2)

	// Session A requests init.mp4 (-1) and blocks waiting for the single pool slot.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := baseReq
		r.SessionID = 3001
		r.SegmentIndex = -1
		got, err := sched.FetchSegment(ctx, r)
		if err != nil || string(got) != "init" {
			errCh <- fmt.Errorf("sess A init: got=%q err=%v", string(got), err)
		}
	}()

	// Wait until Session A registers its pending producer.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		sched.mu.Lock()
		prod := sched.findCoveringProducerLocked(streamIdentityFor(baseReq), 0, nil, nil)
		hasPending := prod != nil && prod.phase != producerRunning
		sched.mu.Unlock()
		if hasPending {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	// Session B concurrently requests seg 0 -> must coalesce onto Session A's pending start.
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := baseReq
		r.SessionID = 3002
		r.SegmentIndex = 0
		got, err := sched.FetchSegment(ctx, r)
		if err != nil || string(got) != "seg-0" {
			errCh <- fmt.Errorf("sess B seg 0: got=%q err=%v", string(got), err)
		}
	}()

	time.Sleep(15 * time.Millisecond)
	releaseBlocker()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("expected exactly 1 runner start across concurrent init + seg 0 sessions, got %d", got)
	}
	if st := sched.Stats(); st.CoalescedWaits < 1 {
		t.Fatalf("expected CoalescedWaits >= 1, got %+v", st)
	}
}

func TestSchedulerPrefetchSkipsCachedPrefixAndClampsAtNextCachedIsland(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &batchCountingRunner{batchSize: 4, emits: make(map[int]int)}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 4,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	req := SegmentRequest{
		SessionID:       4001,
		AssetID:         504,
		MediaRevision:   1,
		ProfileHash:     "1080p-h264",
		Track:           "video",
		GridDurationMS:  4000,
		TotalDurationMS: 40_000,
		Mode:            ModeWindowCMAF,
	}

	// Pre-populate seg 4 (prefix of next window 4..7) and seg 6, 7 (tail of next window),
	// leaving ONLY seg 5 as an uncached gap inside [4..7].
	for _, seg := range []int{4, 6, 7} {
		if err := cache.Put(ctx, req.CacheKey(seg), []byte(fmt.Sprintf("cached-%d", seg))); err != nil {
			t.Fatalf("Put seg %d: %v", seg, err)
		}
	}

	// Play seg 0..2 -> watermark at seg 2 triggers gap-seeking prefetch for seg 5 ONLY.
	for seg := 0; seg <= 2; seg++ {
		req.SegmentIndex = seg
		if _, err := sched.FetchSegment(ctx, req); err != nil {
			t.Fatalf("FetchSegment(%d): %v", seg, err)
		}
	}

	// The cache is populated inside emit, before the runner increments its
	// counter. Wait for the prefetch to exit before checking exact counts.
	waitForCondition(t, 2*time.Second, "gap prefetch completion", func() bool {
		_, err := cache.Get(ctx, req.CacheKey(5))
		return err == nil && sched.Stats().UsedSlots == 0
	})
	if data, cerr := cache.Get(ctx, req.CacheKey(5)); cerr != nil || string(data) != "seg-5" {
		t.Fatalf("expected gap-seeking prefetch to populate seg 5, got data=%q err=%v", string(data), cerr)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.emits[5] != 1 {
		t.Fatalf("expected seg 5 encoded once by prefetch, got %d", runner.emits[5])
	}
	if runner.emits[4] != 0 || runner.emits[6] != 0 || runner.emits[7] != 0 {
		t.Fatalf("prefetch must not re-encode already-cached seg 4, 6, or 7: emits=%v", runner.emits)
	}
}

func TestSchedulerCrossSessionFullBatchCoalescing(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	seg0Started := make(chan struct{}, 1)
	releaseBatch := make(chan struct{})
	var starts atomic.Int32

	br := &gatedBatchCountingRunner{
		batchSize: 4,
		onRun: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
			starts.Add(1)
			start := max(req.SegmentIndex, 0)
			if err := emit(-1, []byte("init")); err != nil {
				return err
			}
			if start == 0 {
				select {
				case seg0Started <- struct{}{}:
				default:
				}
				select {
				case <-releaseBatch:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			for i := 0; i < 4; i++ {
				seg := start + i
				if err := emit(seg, []byte(fmt.Sprintf("seg-%d", seg))); err != nil {
					return err
				}
			}
			return nil
		},
	}

	sched, err := NewScheduler(br, cache, SchedulerConfig{
		MaxPoolSlots:           4,
		MaxForwardSkipSegments: 1,
		IdleTimeout:            -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	baseReq := SegmentRequest{
		AssetID:        505,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 3)

	// Session A starts a 4-segment batch [0, 1, 2, 3].
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := baseReq
		r.SessionID = 5001
		r.SegmentIndex = 0
		got, err := sched.FetchSegment(ctx, r)
		if err != nil || string(got) != "seg-0" {
			errCh <- fmt.Errorf("sess A seg 0: got=%q err=%v", string(got), err)
		}
	}()
	<-seg0Started

	// Staggered Session B (seg 2) and Session C (seg 3) arrive while batch [0..3]
	// is in flight. Both MUST coalesce onto Session A's single batch instead of
	// launching duplicate workers, even though same-session MaxForwardSkipSegments=1.
	for _, tc := range []struct {
		sid int64
		seg int
	}{{5002, 2}, {5003, 3}} {
		wg.Add(1)
		go func(sid int64, seg int) {
			defer wg.Done()
			r := baseReq
			r.SessionID = sid
			r.SegmentIndex = seg
			got, err := sched.FetchSegment(ctx, r)
			if err != nil || string(got) != fmt.Sprintf("seg-%d", seg) {
				errCh <- fmt.Errorf("sess %d seg %d: got=%q err=%v", sid, seg, string(got), err)
			}
		}(tc.sid, tc.seg)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && sched.Stats().CoalescedWaits < 2 {
		time.Sleep(2 * time.Millisecond)
	}
	close(releaseBatch)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("expected 1 batch transcode shared across seg 0/2/3 staggered sessions, got %d starts", got)
	}
	if st := sched.Stats(); st.CoalescedWaits < 2 {
		t.Fatalf("expected CoalescedWaits >= 2, got %+v", st)
	}
}

type gatedBatchCountingRunner struct {
	batchSize int
	onRun     func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error
}

func (r *gatedBatchCountingRunner) BatchSize() int { return r.batchSize }

func (r *gatedBatchCountingRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	return r.onRun(ctx, req, func(segIdx int, data []byte) error {
		return emitPart(segIdx, mediaframe.Header{}, data, true)
	})
}

func TestSchedulerAcquireSlotWakesImmediatelyOnCacheFill(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var starts atomic.Int32
	runner := &fnRunner{fn: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		starts.Add(1)
		return emit(req.SegmentIndex, []byte("from-runner"))
	}}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 1,
		QueueTimeout: 5 * time.Second,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	// Hold the only pool slot for the entire test so queued waiters can NEVER win a slot.
	releaseBlocker := holdSchedulerSlot(t, sched)
	defer releaseBlocker()

	req := SegmentRequest{
		SessionID:      6001,
		AssetID:        506,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   4,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}

	doneCh := make(chan struct {
		data []byte
		err  error
		dur  time.Duration
	}, 1)
	go func() {
		t0 := time.Now()
		data, err := sched.FetchSegment(ctx, req)
		doneCh <- struct {
			data []byte
			err  error
			dur  time.Duration
		}{data: data, err: err, dur: time.Since(t0)}
	}()

	// Give the goroutine a moment to enter acquireSlotForSegment and wait on poolSem/cacheNotify.
	time.Sleep(25 * time.Millisecond)

	// Simulate another stream filling seg 4 into segcache and notifying its stream.
	if err := cache.Put(ctx, req.CacheKey(4), []byte("peer-filled-seg-4")); err != nil {
		t.Fatalf("cache.Put: %v", err)
	}
	sched.mu.Lock()
	sched.notifyStreamLocked(streamIdentityFor(req))
	sched.mu.Unlock()

	res := <-doneCh
	if res.err != nil || string(res.data) != "peer-filled-seg-4" {
		t.Fatalf("queued FetchSegment = (%q, %v), want peer-filled-seg-4", string(res.data), res.err)
	}
	if res.dur >= time.Second {
		t.Fatalf("expected queued waiter to wake immediately on cache fill, took %v", res.dur)
	}
	if starts.Load() != 0 {
		t.Fatalf("expected 0 runner starts when woken by cache fill, got %d", starts.Load())
	}
}

func TestSchedulerSingleOwnerPropagatesRunnerPoolBusyWithoutPolling(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var calls atomic.Int32
	runner := &fnRunner{fn: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		if calls.Add(1) == 1 {
			return ErrPoolBusy
		}
		if err := emit(-1, []byte("init")); err != nil {
			return err
		}
		return emit(req.SegmentIndex, []byte(fmt.Sprintf("seg-%d", req.SegmentIndex)))
	}}

	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		QueueTimeout: 2 * time.Second,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	req := SegmentRequest{
		SessionID:      7001,
		AssetID:        507,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   10,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	if _, err := sched.FetchSegment(context.Background(), req); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("first FetchSegment err = %v, want ErrPoolBusy", err)
	}
	if c := calls.Load(); c != 1 {
		t.Fatalf("expected 1 runner attempt without polling loop, got %d", c)
	}
	if st := sched.Stats(); st.PoolBusyRejects != 1 {
		t.Fatalf("PoolBusyRejects = %d, want 1", st.PoolBusyRejects)
	}

	got, err := sched.FetchSegment(context.Background(), req)
	if err != nil || string(got) != "seg-10" {
		t.Fatalf("second FetchSegment = (%q, %v), want seg-10", string(got), err)
	}
	if c := calls.Load(); c != 2 {
		t.Fatalf("expected 2 total runner attempts, got %d", c)
	}
}

