package compute

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func TestBoundVideoBatch(t *testing.T) {
	for _, tc := range []struct {
		name           string
		batch          int
		audio          int
		mode, backend  string
		duration, want int64
	}{
		{"single_segment", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 4000},
		{"single_capped", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 9100, 4000},
		{"shorter_explicit_window", 1, -1, ModeWindowCMAF, hwspec.BackendSoftware, 3300, 3300},
		{"sequential_batch_2", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 8000},
		{"sequential_batch_4", 4, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 16000},
		{"sequential_batch_2_shorter_cap", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 6000, 6000},
		{"sequential_batch_2_longer_cap", 2, -1, ModeWindowCMAF, hwspec.BackendSoftware, 20000, 8000},
		{"continuous", 0, -1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"audio", 1, 0, ModeAudioCMAF, hwspec.BackendSoftware, 0, 0},
		{"muxed", 2, 1, ModeWindowCMAF, hwspec.BackendSoftware, 0, 0},
		{"hardware_vaapi_batch_2", 2, -1, ModeWindowCMAF, hwspec.BackendVAAPI, 0, 8000},
		{"hardware_nvenc_batch_4", 4, -1, ModeWindowCMAF, hwspec.BackendNVENC, 0, 16000},
		{"hardware_qsv_batch_4", 4, -1, ModeWindowCMAF, hwspec.BackendQSV, 0, 16000},
		{"hardware_videotoolbox_batch_2", 2, -1, ModeWindowCMAF, hwspec.BackendVideoToolbox, 25000, 8000},
		{"hardware_vulkan_shorter_cap", 4, -1, ModeWindowCMAF, hwspec.BackendVulkan, 9500, 9500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := helperwire.JobStartPayload{Mode: tc.mode, AudioStreamIndex: tc.audio, EncodeBackend: tc.backend, GridDurationMS: 4000, DurationMS: tc.duration, StartMS: 32000}
			boundFixedGridBatch(&p, 0, tc.batch)
			if p.DurationMS != tc.want || p.StartMS != 32000 {
				t.Fatalf("start=%d duration=%d, want 32000/%d", p.StartMS, p.DurationMS, tc.want)
			}
		})
	}
}

func TestFixedGridWorkerBatchEndsAtScheduledBoundary(t *testing.T) {
	for _, tc := range []struct {
		name          string
		start, batch  int
		total, wantMS int64
		count         int
		folded        bool
	}{
		{"before_folded_tail", 0, 1, 8249, 4000, 1, false},
		{"through_folded_tail", 0, 2, 8249, 8249, 2, true},
		{"cold_folded_tail", 1, 4, 8249, 4249, 1, true},
		{"before_separate_tail", 0, 2, 8250, 8000, 2, false},
		{"cold_separate_tail", 2, 4, 8250, 250, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const grid, origin int64 = 4000, 5500
			startMS := origin + int64(tc.start)*grid
			remaining := tc.total - int64(tc.start)*grid
			req := SegmentRequest{SegmentIndex: tc.start, GridDurationMS: grid, TotalDurationMS: tc.total,
				WindowSpec: &hwspec.WindowTranscodeSpec{StartMS: startMS, DurationMS: remaining}}
			batch := req.limitBatchToEOF(tc.batch)
			if batch != tc.count {
				t.Fatalf("batch has %d slots, want %d", batch, tc.count)
			}
			video := helperwire.JobStartPayload{Mode: ModeWindowCMAF, AudioStreamIndex: -1,
				StartSegment: tc.start, StartMS: startMS, GridDurationMS: grid, DurationMS: remaining}
			boundFixedGridBatch(&video, tc.total, batch)
			seek := buildSeekSpec(req, batch, 2)
			if video.EndSegment != tc.start+batch || video.DurationMS != tc.wantMS ||
				seek.StartMS != startMS || seek.DurationMS != tc.wantMS || seek.SegmentCount != batch {
				t.Fatalf("video cold job and OpSeek disagree with schedule: %+v %+v", video, seek)
			}
			audio := helperwire.JobStartPayload{Mode: ModeAudioCMAF, AudioStreamIndex: 1,
				StartSegment: tc.start, StartMS: startMS, GridDurationMS: grid, DurationMS: remaining}
			boundFixedGridBatch(&audio, tc.total, batch)
			if tc.folded {
				if len(audio.SegmentSchedule) != batch || audio.SegmentSchedule[0].StartMS != startMS ||
					audio.SegmentSchedule[batch-1].EndMS != origin+tc.total || audio.DurationMS != tc.wantMS {
					t.Fatalf("folded audio batch has wrong source window: %+v", audio)
				}
			} else if len(audio.SegmentSchedule) != 0 || audio.DurationMS != remaining {
				t.Fatalf("ordinary audio packet cuts changed: %+v", audio)
			}
		})
	}
}

// Use a single slot and suspend the first jump while another viewer queues.
// A peer that already subscribed to the next segment must still receive it.
func TestJumpYieldsOnlySpeculativeLookahead(t *testing.T) {
	for _, shared := range []bool{false, true} {
		name := "no_peer"
		if shared {
			name = "subscribed_peer"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cache, err := segcache.NewRingStore(8<<20, "")
			if err != nil {
				t.Fatal(err)
			}
			defer cache.Close()
			started, proceed := make(chan struct{}), make(chan struct{})
			var produced atomic.Int32
			runner := &g4GatedRunner{onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
				if req.AssetID == 1 {
					if req.SegmentIndex != 10 {
						return errors.New("peer did not share the first batch")
					}
					close(started)
					select {
					case <-proceed:
					case <-runCtx.Done():
						return runCtx.Err()
					}
				}
				for i := range 4 {
					if req.AssetID == 1 {
						produced.Add(1)
					}
					if err := emit(req.SegmentIndex+i, mediaframe.Header{Type: mediaframe.TypePart}, []byte{byte(req.SegmentIndex + i)}, true); err != nil {
						return err
					}
				}
				return nil
			}}
			sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 1, BatchSegments: 4, QueueTimeout: 4 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			defer sched.Close()
			fetch := func(id, asset int64, idx int, seek bool) <-chan error {
				done := make(chan error, 1)
				go func() {
					req := SegmentRequest{SessionID: id, IntentRevision: 1, AssetID: asset, MediaRevision: 1, Track: "video", Mode: ModeWindowCMAF, ProfileHash: "test", SegmentIndex: idx, SeekByTime: seek, GridDurationMS: 4000, TotalDurationMS: 120000}
					data, err := sched.FetchSegment(ctx, req)
					if err == nil && (len(data) != 1 || data[0] != byte(idx)) {
						err = errors.New("wrong segment delivered")
					}
					done <- err
				}()
				return done
			}
			requests := []<-chan error{fetch(1, 1, 10, true)}
			awaitBatchEvent(t, started)
			if shared {
				requests = append(requests, fetch(2, 1, 11, false))
				waitForCondition(t, time.Second, "peer joins batch", func() bool { return sched.Stats().CoalescedWaits > 0 })
			}
			requests = append(requests, fetch(3, 2, 0, false))
			waitForCondition(t, time.Second, "unrelated viewer queues", func() bool { return sched.fgWaiters.Load() == 1 })
			close(proceed)
			for _, done := range requests {
				if err := awaitBatchEvent(t, done); err != nil {
					t.Fatal(err)
				}
			}
			want := int32(1)
			if shared {
				want = 2
			}
			if n := produced.Load(); n != want {
				t.Fatalf("produced %d jump segments before yielding; want %d", n, want)
			}
		})
	}
}

// TestSequentialVsJumpFairnessUnderSaturated2SlotContention verifies that under
// saturated 2-slot contention (1 sequential viewer + 3 jumping viewers), the
// sequential viewer receives bounded 2-segment batches (cutting cold starts and
// queue waits in half) while jumpers stay bounded to 1 segment, with zero
// unconsumed segments and zero ErrPoolBusy rejects.
func TestSequentialVsJumpFairnessUnderSaturated2SlotContention(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	var (
		mu             sync.Mutex
		seqDispatches  int
		jumpDispatches int
		emittedTotal   atomic.Int32
	)
	runner := &g4GatedRunner{
		onStart: func(runCtx context.Context, req SegmentRequest, emit func(int, mediaframe.Header, []byte, bool) error) error {
			mu.Lock()
			if req.AssetID == 1 {
				seqDispatches++
			} else {
				jumpDispatches++
			}
			mu.Unlock()
			return emitTestBatch(runCtx, req, 4, 8*time.Millisecond, func(int) {
				emittedTotal.Add(1)
			}, emit)
		},
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		QueueTimeout:  5 * time.Second,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(viewer int) {
			defer wg.Done()
			<-start
			id := int64(viewer + 1)
			targets := []int{20, 4, 32, 12, 28, 8, 36, 16}
			if viewer == 0 {
				targets = []int{0, 1, 2, 3, 4, 5, 6, 7}
			}
			for _, idx := range targets {
				req := testSegReq(id, id, idx, viewer != 0)
				got, ferr := sched.FetchSegment(ctx, req)
				if ferr != nil {
					t.Errorf("viewer %d seg %d: %v", viewer, idx, ferr)
					return
				}
				if want := fmt.Sprintf("a%d-s%d", id, idx); string(got) != want {
					t.Errorf("viewer %d seg %d: got %q want %q", viewer, idx, got, want)
					return
				}
				if viewer != 0 {
					time.Sleep(4 * time.Millisecond)
				}
			}
			sched.ReleaseSessionIntent(id, 1)
		}(w)
	}

	close(start)
	wg.Wait()
	waitForCondition(t, 2*time.Second, "drain", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0
	})

	mu.Lock()
	gotSeqDispatches := seqDispatches
	gotJumpDispatches := jumpDispatches
	mu.Unlock()
	st := sched.Stats()
	if st.PoolBusyRejects != 0 {
		t.Fatalf("unexpected PoolBusyRejects: %+v", st)
	}
	// Sequential viewer requested 8 segments: with 2-segment contended batches,
	// it must complete in <= 4 dispatches (instead of 8 cold starts).
	if gotSeqDispatches > 4 {
		t.Fatalf("sequential viewer suffered %d dispatches for 8 segments (want <= 4)", gotSeqDispatches)
	}
	if gotJumpDispatches != 24 {
		t.Fatalf("jump viewers had %d dispatches, want 24", gotJumpDispatches)
	}
	if got := emittedTotal.Load(); got != 32 {
		t.Fatalf("emitted %d total segments, want exactly 32 (zero unconsumed segments)", got)
	}
}

// TestPerStreamCacheNotificationIsolation verifies that completing a segment or
// launching a producer on stream A wakes only watchers of stream A and never
// triggers spurious wakeups on unrelated stream B.
func TestPerStreamCacheNotificationIsolation(t *testing.T) {
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	sched, err := NewScheduler(&g4GatedRunner{}, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	streamA := streamIdentityFor(testSegReq(1, 101, 0, false))
	streamB := streamIdentityFor(testSegReq(2, 202, 0, false))

	sched.enterStreamWatch(streamA)
	defer sched.leaveStreamWatch(streamA)
	sched.enterStreamWatch(streamB)
	defer sched.leaveStreamWatch(streamB)

	chA := sched.streamNotifyCh(streamA)
	chB := sched.streamNotifyCh(streamB)

	sched.mu.Lock()
	sched.notifyStreamLocked(streamA)
	sched.mu.Unlock()

	select {
	case <-chA:
	default:
		t.Fatal("expected streamA watcher channel to be notified")
	}
	select {
	case <-chB:
		t.Fatal("streamB watcher was spuriously woken by streamA notification")
	default:
	}

	// Verify leaving watches prunes stream entries cleanly.
	sched.leaveStreamWatch(streamA)
	sched.leaveStreamWatch(streamB)
	sched.mu.RLock()
	remaining := len(sched.streams)
	sched.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("expected 0 stream entries after unwatch, got %d", remaining)
	}
}

type mockSeekableRunner struct {
	dispatches atomic.Int32
	failSeek   atomic.Bool
	seekCh     chan helperwire.SeekSpec
	seg0Done   chan struct{}
	seg0Once   sync.Once
}

func (r *mockSeekableRunner) BatchSize() int { return 4 }

func (r *mockSeekableRunner) RunStreamFrames(ctx context.Context, req SegmentRequest, emitPart func(int, mediaframe.Header, []byte, bool) error) error {
	_, err := r.RunSeekableStreamWithHandle(ctx, req, nil, nil, func(segIdx int, part StreamPart, isFinal bool) error {
		b, berr := part.Bytes()
		if berr != nil {
			return berr
		}
		return emitPart(segIdx, part.Header, b, isFinal)
	})
	return err
}

func (r *mockSeekableRunner) RunSeekableStreamWithHandle(
	ctx context.Context,
	req SegmentRequest,
	handle *gpupool.Handle,
	onLiveSeek func(ctrl LiveSeekController),
	emitPart func(segIndex int, part StreamPart, isFinal bool) error,
) (*gpupool.Handle, error) {
	r.dispatches.Add(1)
	localSeekCh := make(chan helperwire.SeekSpec, 4)
	ctrl := seekFuncController(func(spec helperwire.SeekSpec) error {
		if r.failSeek.Load() {
			return errors.New("simulated seek failure")
		}
		select {
		case r.seekCh <- spec:
		default:
		}
		select {
		case localSeekCh <- spec:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	if onLiveSeek != nil {
		onLiveSeek(ctrl)
		defer onLiveSeek(nil)
	}

	curSeg := max(0, req.SegmentIndex)
	curEpoch := uint32(0)

	if err := emitPart(curSeg, StreamPart{
		Header: mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: curEpoch, SegIndex: uint32(curSeg), Flags: mediaframe.FlagFinalPart},
		Data:   []byte(fmt.Sprintf("%s-s%d-e%d", req.ProfileHash, curSeg, curEpoch)),
	}, true); err != nil {
		return handle, err
	}
	r.seg0Once.Do(func() { close(r.seg0Done) })

	// Stay live waiting for either an in-place OpSeek or cancellation.
	for {
		select {
		case <-ctx.Done():
			return handle, ctx.Err()
		case spec := <-localSeekCh:
			// Emit one stale pre-seek epoch fragment first to verify epoch filtering.
			if err := emitPart(curSeg+1, StreamPart{
				Header: mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: curEpoch, SegIndex: uint32(curSeg + 1), Flags: mediaframe.FlagFinalPart},
				Data:   []byte("STALE-PRE-SEEK"),
			}, true); err != nil {
				return handle, err
			}
			curEpoch = uint32(spec.SeekEpoch)
			curSeg = spec.StartSeg
			if err := emitPart(curSeg, StreamPart{
				Header: mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: curEpoch, SegIndex: uint32(curSeg), Flags: mediaframe.FlagFinalPart},
				Data:   []byte(fmt.Sprintf("%s-s%d-e%d", req.ProfileHash, curSeg, curEpoch)),
			}, true); err != nil {
				return handle, err
			}
		}
	}
}

type seekFuncController func(spec helperwire.SeekSpec) error

func (f seekFuncController) SendSeek(spec helperwire.SeekSpec) error { return f(spec) }

func TestScheduler_InPlaceOpSeekReusesLiveStreamAndFallsBackCleanly(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cache, err := segcache.NewRingStore(8<<20, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()

	runner := &mockSeekableRunner{
		seekCh:   make(chan helperwire.SeekSpec, 4),
		seg0Done: make(chan struct{}),
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:  2,
		BatchSegments: 4,
		QueueTimeout:  3 * time.Second,
		IdleTimeout:   -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sched.Close() }()

	mkReq := func(profile string, seg int, intent int64) SegmentRequest {
		return SegmentRequest{
			SessionID:       42,
			IntentRevision:  intent,
			AssetID:         100,
			MediaRevision:   1,
			ProfileHash:     profile,
			Track:           "video",
			Mode:            ModeWindowCMAF,
			SegmentIndex:    seg,
			GridDurationMS:  4000,
			TotalDurationMS: 120_000,
		}
	}

	// 1. Cold start seg 0 -> dispatches live stream once.
	got0, err := sched.FetchSegment(ctx, mkReq("p1", 0, 1))
	if err != nil {
		t.Fatalf("FetchSegment(seg 0): %v", err)
	}
	if string(got0) != "p1-s0-e0" {
		t.Fatalf("seg 0 = %q, want p1-s0-e0", string(got0))
	}
	<-runner.seg0Done
	if runner.dispatches.Load() != 1 {
		t.Fatalf("dispatches after cold start = %d, want 1", runner.dispatches.Load())
	}

	// 2. Same-session, same-profile jump to seg 10 -> in-place OpSeek (NO restart!).
	got10, err := sched.FetchSegment(ctx, mkReq("p1", 10, 2))
	if err != nil {
		t.Fatalf("FetchSegment(seg 10 in-place seek): %v", err)
	}
	if string(got10) != "p1-s10-e1" {
		t.Fatalf("seg 10 = %q, want p1-s10-e1", string(got10))
	}
	if runner.dispatches.Load() != 1 {
		t.Fatalf("dispatches after in-place seek = %d, want 1 (zero restart)", runner.dispatches.Load())
	}
	if st := sched.Stats(); st.InPlaceSeeks != 1 {
		t.Fatalf("InPlaceSeeks = %d, want 1", st.InPlaceSeeks)
	}
	select {
	case spec := <-runner.seekCh:
		if spec.StartSeg != 10 || spec.StartMS != 40000 || spec.SeekEpoch != 1 {
			t.Fatalf("unexpected SeekSpec: %+v", spec)
		}
	default:
		t.Fatal("expected SeekSpec delivered to live runner")
	}
	// Stale pre-seek seg 1 emitted during seek transition must NOT have polluted segcache!
	if segcache.Resident(cache, mkReq("p1", 1, 2).CacheKey(1)) {
		t.Fatal("stale pre-seek segment 1 unexpectedly cached in segcache")
	}

	// 3. Stale IntentRevision (1 < 2) must still be rejected with ErrPreempted.
	if _, err := sched.FetchSegment(ctx, mkReq("p1", 20, 1)); !errors.Is(err, ErrPreempted) {
		t.Fatalf("stale intent err = %v, want ErrPreempted", err)
	}

	// 4. SendSeek failure falls back seamlessly to OpCancel + OpRun.
	runner.failSeek.Store(true)
	got20, err := sched.FetchSegment(ctx, mkReq("p1", 20, 3))
	if err != nil {
		t.Fatalf("FetchSegment(seg 20 fallback): %v", err)
	}
	if string(got20) != "p1-s20-e0" {
		t.Fatalf("seg 20 fallback = %q, want p1-s20-e0", string(got20))
	}
	if runner.dispatches.Load() != 2 {
		t.Fatalf("dispatches after SendSeek fallback = %d, want 2", runner.dispatches.Load())
	}

	// 5. Profile change falls back seamlessly to OpCancel + OpRun.
	runner.failSeek.Store(false)
	gotP2, err := sched.FetchSegment(ctx, mkReq("p2", 25, 4))
	if err != nil {
		t.Fatalf("FetchSegment(profile change): %v", err)
	}
	if string(gotP2) != "p2-s25-e0" {
		t.Fatalf("profile change seg 25 = %q, want p2-s25-e0", string(gotP2))
	}
	if runner.dispatches.Load() != 3 {
		t.Fatalf("dispatches after profile change = %d, want 3", runner.dispatches.Load())
	}

	sched.ReleaseSession(42)
	waitForCondition(t, 2*time.Second, "slots released", func() bool {
		st := sched.Stats()
		return st.UsedSlots == 0 && st.ActiveStreams == 0
	})
}

func TestConsumeSeekableMediaFrameParts_MultiEpochArenaSwapAndStaleDrop(t *testing.T) {
	arena0, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatal(err)
	}
	arena1, err := segcache.NewArenaFile()
	if err != nil {
		_ = arena0.Release()
		t.Fatal(err)
	}
	if _, err := arena0.File().Write([]byte("E0-SEG0")); err != nil {
		t.Fatal(err)
	}
	if _, err := arena1.File().Write([]byte("E1-INIT")); err != nil {
		t.Fatal(err)
	}
	if _, err := arena1.File().Write([]byte("E1-SEG4")); err != nil {
		t.Fatal(err)
	}

	ctrl := newHelperLiveSeekController(nil, arena0, 2)
	defer ctrl.close()
	ctrl.mu.Lock()
	ctrl.arenas[1] = arena1
	ctrl.mu.Unlock()

	var wire bytes.Buffer
	writeArenaFrame := func(h mediaframe.Header, off uint64) {
		h.Version = mediaframe.Version1
		h.Flags |= mediaframe.FlagArenaOffset
		var hdrBuf [mediaframe.HeaderSize]byte
		if err := mediaframe.EncodeHeader(&hdrBuf, h); err != nil {
			t.Fatal(err)
		}
		wire.Write(hdrBuf[:])
		var offBuf [8]byte
		binary.BigEndian.PutUint64(offBuf[:], off)
		wire.Write(offBuf[:])
	}
	writeInlineFrame := func(h mediaframe.Header, payload []byte) {
		h.Version = mediaframe.Version1
		h.PayloadLen = uint32(len(payload))
		var hdrBuf [mediaframe.HeaderSize]byte
		if err := mediaframe.EncodeHeader(&hdrBuf, h); err != nil {
			t.Fatal(err)
		}
		wire.Write(hdrBuf[:])
		wire.Write(payload)
	}

	// Epoch 0: seg 0 emitted, then stale seg 1 arrives after targetEpoch advances to 1.
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 0, SegIndex: 0, Flags: mediaframe.FlagFinalPart, PayloadLen: 7}, 0)
	writeInlineFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 0, SegIndex: 1, Flags: mediaframe.FlagFinalPart}, []byte("STALE"))
	// Epoch 1: new init + seg 4 from arena1 + EOS.
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypeInit, StreamEpoch: 1, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart, PayloadLen: 7}, 0)
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 1, SegIndex: 4, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart, PayloadLen: 7}, 7)
	writeInlineFrame(mediaframe.Header{Type: mediaframe.TypeEOS, StreamEpoch: 1, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

	var got []string
	_, err = consumeMediaFrameArenaParts(&wire, nil, ctrl, MediaFrameConsumeOptions{Chunked: true, MaxSegments: 2}, func(segIdx int, part StreamPart, isFinal bool) error {
		b, berr := part.Bytes()
		if berr != nil {
			return berr
		}
		got = append(got, fmt.Sprintf("e%d:s%d:%s", part.Header.StreamEpoch, segIdx, string(b)))
		if segIdx == 0 {
			// Simulate in-band OpSeek advancing target epoch to 1 right after seg 0.
			ctrl.mu.Lock()
			ctrl.activeEpoch = 1
			ctrl.maxSegs = 2
			ctrl.mu.Unlock()
		}
		return nil
	})
	if err != nil {
		t.Fatalf("consumeSeekableMediaFrameParts: %v", err)
	}
	want := []string{"e0:s0:E0-SEG0", "e1:s-1:E1-INIT", "e1:s4:E1-SEG4"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestHelperLiveSeekControllerEvictsSupersededArenasOnEpochAdvance(t *testing.T) {
	newArena := func(payload string) *segcache.ArenaFile {
		t.Helper()
		a, err := segcache.NewArenaFile()
		if err != nil {
			t.Fatalf("NewArenaFile: %v", err)
		}
		if _, err := a.File().Write([]byte(payload)); err != nil {
			_ = a.Release()
			t.Fatalf("arena write: %v", err)
		}
		return a
	}

	arena0 := newArena("E0-SEG0")
	arena1 := newArena("E1-SEG1")
	arena2 := newArena("E2-SKIP")
	arena3 := newArena("E3-SEG3")

	ctrl := newHelperLiveSeekController(nil, arena0, 2)
	defer ctrl.close()
	ctrl.mu.Lock()
	ctrl.arenas[1] = arena1
	ctrl.arenas[2] = arena2
	ctrl.arenas[3] = arena3
	ctrl.mu.Unlock()

	var wire bytes.Buffer
	writeArenaFrame := func(h mediaframe.Header, off uint64) {
		h.Version = mediaframe.Version1
		h.Flags |= mediaframe.FlagArenaOffset
		var hdrBuf [mediaframe.HeaderSize]byte
		if err := mediaframe.EncodeHeader(&hdrBuf, h); err != nil {
			t.Fatal(err)
		}
		wire.Write(hdrBuf[:])
		var offBuf [8]byte
		binary.BigEndian.PutUint64(offBuf[:], off)
		wire.Write(offBuf[:])
	}
	writeEOS := func(epoch uint32) {
		h := mediaframe.Header{
			Version:     mediaframe.Version1,
			Type:        mediaframe.TypeEOS,
			StreamEpoch: epoch,
			SegIndex:    mediaframe.NoSegment,
			PartIndex:   mediaframe.NoPart,
		}
		var hdrBuf [mediaframe.HeaderSize]byte
		if err := mediaframe.EncodeHeader(&hdrBuf, h); err != nil {
			t.Fatal(err)
		}
		wire.Write(hdrBuf[:])
	}

	// Epoch 0 -> Epoch 1 -> Epoch 3 (skipping Epoch 2 entirely).
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 0, SegIndex: 0, Flags: mediaframe.FlagFinalPart, PayloadLen: 7}, 0)
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 1, SegIndex: 1, Flags: mediaframe.FlagFinalPart, PayloadLen: 7}, 0)
	writeArenaFrame(mediaframe.Header{Type: mediaframe.TypePart, StreamEpoch: 3, SegIndex: 3, Flags: mediaframe.FlagFinalPart, PayloadLen: 7}, 0)
	writeEOS(3)

	_, err := consumeMediaFrameArenaParts(&wire, nil, ctrl, MediaFrameConsumeOptions{Chunked: true, MaxSegments: 2}, func(segIdx int, part StreamPart, isFinal bool) error {
		b, berr := part.Bytes()
		if berr != nil {
			return berr
		}
		switch part.Header.StreamEpoch {
		case 0:
			if string(b) != "E0-SEG0" {
				t.Fatalf("epoch 0 payload = %q", string(b))
			}
			ctrl.mu.Lock()
			ctrl.activeEpoch = 1
			ctrl.mu.Unlock()
		case 1:
			if string(b) != "E1-SEG1" {
				t.Fatalf("epoch 1 payload = %q", string(b))
			}
			if arena0.Refs() != 0 {
				t.Fatalf("arena0 Refs after advancing to epoch 1 = %d, want 0", arena0.Refs())
			}
			ctrl.mu.Lock()
			if _, ok := ctrl.arenas[0]; ok {
				ctrl.mu.Unlock()
				t.Fatal("epoch 0 arena still retained in ctrl.arenas after advancing to epoch 1")
			}
			ctrl.activeEpoch = 3
			ctrl.mu.Unlock()
		case 3:
			if string(b) != "E3-SEG3" {
				t.Fatalf("epoch 3 payload = %q", string(b))
			}
		default:
			t.Fatalf("unexpected epoch %d", part.Header.StreamEpoch)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("consumeSeekableMediaFrameParts: %v", err)
	}

	ctrl.mu.Lock()
	remaining := len(ctrl.arenas)
	activeArena := ctrl.arenas[3]
	ctrl.mu.Unlock()
	if remaining != 1 || activeArena != arena3 {
		t.Fatalf("ctrl.arenas after epoch 3 = len %d (epoch3=%v), want len 1 containing only arena3", remaining, activeArena == arena3)
	}
	if arena0.Refs() != 0 || arena1.Refs() != 0 || arena2.Refs() != 0 {
		t.Fatalf("superseded arenas leaked refs: a0=%d a1=%d a2=%d, want 0,0,0", arena0.Refs(), arena1.Refs(), arena2.Refs())
	}
	if arena3.Refs() != 1 {
		t.Fatalf("active arena3 Refs before close = %d, want 1", arena3.Refs())
	}

	ctrl.close()
	if arena3.Refs() != 0 {
		t.Fatalf("arena3 Refs after close = %d, want 0", arena3.Refs())
	}
}
