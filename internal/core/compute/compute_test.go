package compute

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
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

func startTestMFResponse(w http.ResponseWriter) *mediaframe.Writer {
	w.Header().Set("Content-Type", mediaframe.ContentType)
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

func TestWorkerRegistryCapabilityMatchingAndLifecycle(t *testing.T) {
	ctx := context.Background()
	eventBus := bus.NewMemoryBus("test-node")
	defer eventBus.Close()

	var (
		evMu   sync.Mutex
		events []WorkerStateEvent
	)
	unsub := eventBus.Subscribe(bus.TopicWorkerState, func(_ context.Context, ev bus.Event) {
		var we WorkerStateEvent
		if err := json.Unmarshal(ev.Payload, &we); err == nil {
			evMu.Lock()
			events = append(events, we)
			evMu.Unlock()
		}
	})
	defer unsub()

	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), eventBus, 30*time.Second)
	reg.SetClock(func() time.Time { return now })

	amdWorker := WorkerRecord{
		WorkerID:     "amd-gfx1150",
		AdvertiseURL: "http://10.0.0.11:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorAMD,
			Decode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}},
				{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}},
			},
			Encode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8},
				{Codec: "hevc", MaxBitDepth: 10},
			},
			Filters: ffmpeg.FilterCap{
				ScaleVAAPI:       true,
				DeinterlaceVAAPI: false, // AMD radeonsi gfx1150 cannot run deinterlace_vaapi
				VulkanLibplacebo: true,
				VulkanYadif:      true,
			},
		},
		EncodeSlots: 8,
		FreeSlots:   6,
		EWMALoad:    0.15,
	}

	intelBusy := WorkerRecord{
		WorkerID:     "intel-qsv-busy",
		AdvertiseURL: "http://10.0.0.12:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorIntel,
			Decode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}},
				{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420, ffmpeg.Chroma422}},
			},
			Encode: []ffmpeg.CodecCap{
				{Codec: "h264", MaxBitDepth: 8},
				{Codec: "hevc", MaxBitDepth: 10},
			},
			Filters: ffmpeg.FilterCap{
				ScaleVAAPI:       true,
				DeinterlaceVAAPI: true,
				VulkanLibplacebo: false,
				VulkanYadif:      false,
			},
		},
		EncodeSlots: 6,
		FreeSlots:   4,
		EWMALoad:    0.72,
	}

	intelCool := intelBusy
	intelCool.WorkerID = "intel-qsv-cool"
	intelCool.AdvertiseURL = "http://10.0.0.13:8098"
	intelCool.FreeSlots = 4
	intelCool.EWMALoad = 0.20

	staleWorker := amdWorker
	staleWorker.WorkerID = "stale-node"
	staleWorker.AdvertiseURL = "http://10.0.0.14:8098"
	staleWorker.FreeSlots = 16
	staleWorker.EWMALoad = 0.01
	staleWorker.LastHeartbeat = now.Add(-60 * time.Second)

	for _, rec := range []WorkerRecord{amdWorker, intelBusy, intelCool, staleWorker} {
		if err := reg.Heartbeat(ctx, rec); err != nil {
			t.Fatalf("Heartbeat(%s): %v", rec.WorkerID, err)
		}
	}

	// 1. Stale worker must be excluded from ListActive.
	active, err := reg.ListActive(ctx)
	if err != nil {
		t.Fatalf("ListActive: %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("expected 3 active workers (stale excluded), got %d", len(active))
	}

	// 2. When VAAPI deinterlace is strictly required, skip AMD worker
	// (DeinterlaceVAAPI=false) and choose lowest EWMA load between equal-slot Intel nodes.
	chosen, err := reg.SelectWorker(ctx, CapabilityRequirement{
		SourceCodec:             "hevc",
		SourceBitDepth:          10,
		SourceChroma:            ffmpeg.Chroma420,
		SourceInterlaced:        true,
		TargetCodec:             "h264",
		TargetBitDepth:          8,
		RequireHardware:         true,
		RequireVAAPIDeinterlace: true,
	})
	if err != nil {
		t.Fatalf("SelectWorker(vaapi deint): %v", err)
	}
	if chosen.WorkerID != "intel-qsv-cool" {
		t.Fatalf("expected intel-qsv-cool (DeinterlaceVAAPI=true + lowest EWMA), got %s", chosen.WorkerID)
	}

	// 3. HDR10 with RequireHardware must pick AMD worker (VulkanLibplacebo=true).
	chosenHDR, err := reg.SelectWorker(ctx, CapabilityRequirement{
		SourceCodec:     "hevc",
		SourceBitDepth:  10,
		SourceChroma:    ffmpeg.Chroma420,
		SourceHDR:       ffmpeg.HDR10,
		TargetCodec:     "h264",
		TargetBitDepth:  8,
		RequireHardware: true,
	})
	if err != nil {
		t.Fatalf("SelectWorker(hdr10): %v", err)
	}
	if chosenHDR.WorkerID != "amd-gfx1150" {
		t.Fatalf("expected amd-gfx1150 for Vulkan HDR tonemap, got %s", chosenHDR.WorkerID)
	}

	// 4. 10-bit 4:2:2 hardware decode must skip AMD (4:2:0 only) and select intel-qsv-cool.
	chosen422, err := reg.SelectWorker(ctx, CapabilityRequirement{
		SourceCodec:     "hevc",
		SourceBitDepth:  10,
		SourceChroma:    ffmpeg.Chroma422,
		TargetCodec:     "h264",
		TargetBitDepth:  8,
		RequireHardware: true,
	})
	if err != nil {
		t.Fatalf("SelectWorker(4:2:2): %v", err)
	}
	if chosen422.WorkerID != "intel-qsv-cool" {
		t.Fatalf("expected intel-qsv-cool for 10-bit 4:2:2 HW decode, got %s", chosen422.WorkerID)
	}

	// 5. Draining exclusion: mark intel-qsv-cool draining -> falls back to intel-qsv-busy.
	if err := reg.MarkDraining(ctx, "intel-qsv-cool", true); err != nil {
		t.Fatalf("MarkDraining: %v", err)
	}
	chosenAfterDrain, err := reg.SelectWorker(ctx, CapabilityRequirement{
		SourceCodec:             "hevc",
		SourceBitDepth:          10,
		SourceChroma:            ffmpeg.Chroma420,
		SourceInterlaced:        true,
		TargetCodec:             "h264",
		RequireVAAPIDeinterlace: true,
	})
	if err != nil {
		t.Fatalf("SelectWorker after drain: %v", err)
	}
	if chosenAfterDrain.WorkerID != "intel-qsv-busy" {
		t.Fatalf("expected intel-qsv-busy after draining cool node, got %s", chosenAfterDrain.WorkerID)
	}

	// 6. Delete intel-qsv-busy -> no matching worker for VAAPI deinterlace.
	if err := reg.Delete(ctx, "intel-qsv-busy"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := reg.SelectWorker(ctx, CapabilityRequirement{
		SourceInterlaced:        true,
		TargetCodec:             "h264",
		RequireVAAPIDeinterlace: true,
	}); !errors.Is(err, ErrNoMatchingWorker) {
		t.Fatalf("expected ErrNoMatchingWorker, got %v", err)
	}

	// 7. CapabilityRequirementFromPlan helper smoke test.
	capFromPlan := CapabilityRequirementFromPlan(
		playback.AssetDescriptor{
			Video: &playback.VideoStream{
				Codec:       "hevc",
				BitDepth:    10,
				Chroma:      "420",
				DolbyVision: true,
				Interlaced:  false,
			},
		},
		playback.MediaPlan{
			TargetVideoCodec: "h264",
			SubtitleDelivery: playback.SubtitleBurnIn,
		},
	)
	if capFromPlan.SourceHDR != ffmpeg.HDRDolbyVision || !capFromPlan.BurnSubtitle || capFromPlan.TargetCodec != "h264" {
		t.Fatalf("unexpected CapabilityRequirementFromPlan: %+v", capFromPlan)
	}

	// 8. Verify TopicWorkerState events were published for heartbeats, draining, and deletion.
	evMu.Lock()
	evCount := len(events)
	evMu.Unlock()
	if evCount < 6 {
		t.Fatalf("expected >=6 TopicWorkerState events, got %d", evCount)
	}
}

// syntheticStreamRunner deterministically emits init (-1) and sequential media
// segments starting at req.SegmentIndex, tracking runner invocations and active
// concurrency for race-free assertions.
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
		MaxPoolSlots:      4,
		QueueTimeout:      500 * time.Millisecond,
		SeekDebounce:      5 * time.Millisecond,
		LookaheadSegments: 6, // 24s lookahead on 4s grid
		IdleTimeout:       5 * time.Second,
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

	// Wait briefly for lookahead to fill to cursor(0) + 6 = seg 6, then verify
	// backpressure pauses the runner at seg 6 (no runaway encoding past watermark).
	deadline := time.Now().Add(2 * time.Second)
	for runner.maxEmitted(101) < 6 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := runner.maxEmitted(101); got != 6 {
		t.Fatalf("expected backpressure pause at watermark seg 6, got maxEmitted=%d", got)
	}
	time.Sleep(40 * time.Millisecond)
	if got := runner.maxEmitted(101); got != 6 {
		t.Fatalf("runner did not remain paused at lookahead watermark; advanced to seg %d", got)
	}

	// Advance playback cursor sequentially across segments 1..10:
	// - runner must resume automatically on cache hits,
	// - runner must NOT restart (total starts == 1!).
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

	deadline = time.Now().Add(2 * time.Second)
	for runner.maxEmitted(101) < 16 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := runner.maxEmitted(101); got != 16 {
		t.Fatalf("expected watermark to advance to cursor(10)+6=16, got %d", got)
	}
	if starts := runner.starts.Load(); starts != 1 {
		t.Fatalf("sequential playback must not restart runner; got %d starts", starts)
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
	runner := newSyntheticStreamRunner(1000, 1*time.Millisecond)
	runner.teardownDelay = 2 * time.Millisecond

	const poolSlots = 8
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      poolSlots,
		QueueTimeout:      2 * time.Second,
		SeekDebounce:      5 * time.Millisecond,
		LookaheadSegments: 6,
		IdleTimeout:       10 * time.Second,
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
	runner := newSyntheticStreamRunner(50, 2*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      2,
		QueueTimeout:      60 * time.Millisecond,
		SeekDebounce:      5 * time.Millisecond,
		LookaheadSegments: 4,
		IdleTimeout:       5 * time.Second,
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
		runner := newSyntheticStreamRunner(20, 15*time.Millisecond)
		sched, err := NewScheduler(runner, cache, SchedulerConfig{
			MaxPoolSlots:      1,
			QueueTimeout:      2 * time.Second,
			SeekDebounce:      80 * time.Millisecond,
			LookaheadSegments: 6,
			IdleTimeout:       5 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer sched.Close()

		// Occupy the single slot briefly with another session so cold-start request A
		// stays in acquireSlot (sess.stream == nil, sess.pendingCount == 1) when
		// request B arrives for the same session.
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

		startsBefore := runner.starts.Load()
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

		// Let init.mp4 enter pending state before firing seg/0.m4s and seg/1.m4s.
		time.Sleep(15 * time.Millisecond)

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

		// Give seg/0 and seg/1 time to coalesce onto init's pendingStartCh, then free the slot.
		time.Sleep(25 * time.Millisecond)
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

		if delta := runner.starts.Load() - startsBefore; delta != 1 {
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
			SeekDebounce:      15 * time.Millisecond,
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

func TestRemoteWorkerRunnerDemuxStreamAndRangeURLFallback(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	secret := bytes.Repeat([]byte("k"), 32)
	clientAuth, err := workerwire.NewAuthenticator(secret)
	if err != nil {
		t.Fatalf("NewAuthenticator(client): %v", err)
	}
	serverAuth, err := workerwire.NewAuthenticator(secret)
	if err != nil {
		t.Fatalf("NewAuthenticator(server): %v", err)
	}

	var (
		mu             sync.Mutex
		seenModes      []string
		seenRangeURLs  []string
		seenBodyChunks   []string
		seenCallerIDs    []string
		seenPreRolls     []int64
		seenDemuxFormats []string
		forceBusy        atomic.Bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != RemoteWorkerWindowPath {
			http.NotFound(w, r)
			return
		}
		rawSpec := r.Header.Get(HeaderJobSpec)
		if rawSpec == "" {
			http.Error(w, "missing job spec", http.StatusBadRequest)
			return
		}
		callerID, verr := serverAuth.VerifyRequest(r, JobSpecDigestHex([]byte(rawSpec)), time.Now().UTC())
		if verr != nil {
			http.Error(w, verr.Error(), http.StatusUnauthorized)
			return
		}
		if forceBusy.Load() {
			w.Header().Set("Retry-After", "2")
			http.Error(w, "pool busy", http.StatusServiceUnavailable)
			return
		}

		var hdr workerwire.WindowJobHeader
		if err := json.Unmarshal([]byte(rawSpec), &hdr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)

		mu.Lock()
		seenCallerIDs = append(seenCallerIDs, callerID)
		seenModes = append(seenModes, hdr.InputMode)
		seenRangeURLs = append(seenRangeURLs, hdr.SourceRangeURL)
		seenBodyChunks = append(seenBodyChunks, string(bodyBytes))
		var preRoll int64
		if hdr.WindowSpec != nil {
			preRoll = hdr.WindowSpec.PreRollMS
		}
		seenPreRolls = append(seenPreRolls, preRoll)
		seenDemuxFormats = append(seenDemuxFormats, hdr.DemuxInputFormat)
		mu.Unlock()

		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("remote-init-"+hdr.InputMode))
		for i := 0; i < 3; i++ {
			idx := hdr.StartSegment + i
			writeTestMFSeg(mw, idx, []byte(fmt.Sprintf("remote-%s-seg-%d", hdr.InputMode, idx)))
		}
		writeTestMFEOS(mw)
	}))
	defer srv.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, 30*time.Second)
	if err := reg.RegisterFromWire(ctx, workerwire.RegisterRequest{
		WorkerID:     "worker-vaapi-1",
		AdvertiseURL: srv.URL,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorAMD,
			Decode:  []ffmpeg.CodecCap{{Codec: "hevc", MaxBitDepth: 10, Chroma: []string{ffmpeg.Chroma420}}},
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
			Filters: ffmpeg.FilterCap{ScaleVAAPI: true, VulkanLibplacebo: true, VulkanYadif: true},
		},
		EncodeSlots: 8,
		FreeSlots:   8,
		EWMALoad:    0.1,
	}); err != nil {
		t.Fatalf("RegisterFromWire: %v", err)
	}

	remoteRunner := &RemoteWorkerRunner{
		Registry:       reg,
		Auth:           clientAuth,
		CallerID:       "goby-edge-1",
		Client:         srv.Client(),
		WindowSegments: 6,
	}

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(remoteRunner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		SeekDebounce:      5 * time.Millisecond,
		LookaheadSegments: 6,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	// 1. Mainstream Demux-at-Edge chunk mode (demux_stream).
	demuxReq := SegmentRequest{
		SessionID:      701,
		AssetID:        501,
		MediaRevision:  1,
		ProfileHash:    "1080p-8m-h264-aac",
		Track:          "muxed",
		SegmentIndex:   2,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			AudioCodec:       "aac",
		},
		DemuxInputFormat: "matroska",
		DemuxWindowReader: func(_ context.Context, startMS, windowMS int64) (io.ReadCloser, int64, error) {
			chunk := fmt.Sprintf("demux-chunk@%dms+%dms", startMS, windowMS)
			return io.NopCloser(strings.NewReader(chunk)), 1250, nil
		},
	}
	seg2, err := sched.FetchSegment(ctx, demuxReq)
	if err != nil || string(seg2) != "remote-demux_stream-seg-2" {
		t.Fatalf("demux_stream FetchSegment(2): data=%q err=%v", string(seg2), err)
	}
	// Init segment and seg 3 emitted by the same remote response must now hit segcache directly.
	demuxInit := demuxReq
	demuxInit.SegmentIndex = -1
	initBytes, err := sched.FetchSegment(ctx, demuxInit)
	if err != nil || string(initBytes) != "remote-init-demux_stream" {
		t.Fatalf("demux_stream cached init: data=%q err=%v", string(initBytes), err)
	}

	// 2. Exotic container fallback mode (range_url, DemuxWindowReader == nil).
	rangeReq := SegmentRequest{
		SessionID:      702,
		AssetID:        502,
		MediaRevision:  1,
		ProfileHash:    "720p-3m-h264-aac",
		Track:          "muxed",
		SegmentIndex:   5,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://goby-edge/media/v1/range/ticket-xyz",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			SourceCodec:      "hevc",
			SourceBitDepth:   10,
			SourceChroma:     ffmpeg.Chroma420,
			AudioCodec:       "aac",
		},
	}
	seg5, err := sched.FetchSegment(ctx, rangeReq)
	if err != nil || string(seg5) != "remote-range_url-seg-5" {
		t.Fatalf("range_url FetchSegment(5): data=%q err=%v", string(seg5), err)
	}

	// 3. Verify mutual HMAC rejects a mismatched secret.
	badAuth, _ := workerwire.NewAuthenticator(bytes.Repeat([]byte("x"), 32))
	badRunner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     badAuth,
		CallerID: "rogue-node",
		Client:   srv.Client(),
	}
	if err := testRunStream(ctx, badRunner, rangeReq, func(int, []byte) error { return nil }); !errors.Is(err, workerwire.ErrUnauthorized) {
		t.Fatalf("expected workerwire.ErrUnauthorized for bad HMAC secret, got %v", err)
	}

	// 4. Verify remote HTTP 503 maps cleanly to ErrPoolBusy.
	forceBusy.Store(true)
	if err := testRunStream(ctx, remoteRunner, rangeReq, func(int, []byte) error { return nil }); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy on remote HTTP 503, got %v", err)
	}
	forceBusy.Store(false)

	// 5. Verify server observed exact wire headers and Demux-at-Edge payload.
	mu.Lock()
	defer mu.Unlock()
	if len(seenModes) != 2 || seenModes[0] != InputModeDemuxStream || seenModes[1] != InputModeRangeURL {
		t.Fatalf("unexpected observed input modes: %v", seenModes)
	}
	if seenCallerIDs[0] != "goby-edge-1" || seenCallerIDs[1] != "goby-edge-1" {
		t.Fatalf("unexpected caller IDs: %v", seenCallerIDs)
	}
	if seenBodyChunks[0] != "demux-chunk@8000ms+24000ms" {
		t.Fatalf("unexpected demux body chunk: %q", seenBodyChunks[0])
	}
	if seenPreRolls[0] != 1250 || seenPreRolls[1] != 0 {
		t.Fatalf("unexpected observed WindowSpec.PreRollMS: %v, want [1250 0]", seenPreRolls)
	}
	if seenDemuxFormats[0] != "matroska" || seenDemuxFormats[1] != "" {
		t.Fatalf("unexpected observed DemuxInputFormat: %v, want [matroska \"\"]", seenDemuxFormats)
	}
	if seenBodyChunks[1] != "" || seenRangeURLs[1] != "http://goby-edge/media/v1/range/ticket-xyz" {
		t.Fatalf("unexpected range_url request: body=%q url=%q", seenBodyChunks[1], seenRangeURLs[1])
	}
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

	initBytes, err := cmaf.BuildInitSegment(tracks)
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

		segBytes, err := cmaf.BuildMediaSegment(uint32(startSeg+i+1), segTracks)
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
		Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
	})
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("start fake helper pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	return &HelperPoolRunner{Pool: pool, Hardware: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}}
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
		err := testRunStream(ctx, runner,SegmentRequest{
			SessionID:      1,
			AssetID:        42,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "muxed",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeWindowCMAF,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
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
		err := testRunStream(ctx, runner,SegmentRequest{
			SessionID:      2,
			AssetID:        43,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeWindowCMAF,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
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
		err := testRunStream(ctx, runner,SegmentRequest{
			SessionID:      3,
			AssetID:        44,
			MediaRevision:  1,
			ProfileHash:    "audio-aac",
			Track:          "audio-1",
			SegmentIndex:   startSeg,
			GridDurationMS: gridMS,
			Mode:           ModeAudioCMAF,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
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
	initBytes, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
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
		seg, err := cmaf.BuildMediaSegment(uint32(c+1), []cmaf.SegmentTrack{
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
	initBytes, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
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
		seg, err := cmaf.BuildMediaSegment(uint32(startSeg+i+1), []cmaf.SegmentTrack{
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
		err := testRunStream(ctx, runner,SegmentRequest{
			SessionID:       10,
			AssetID:         100,
			MediaRevision:   1,
			ProfileHash:     "hybrid-aac",
			Track:           "audio-1",
			SegmentIndex:    1,
			GridDurationMS:  4000,
			Mode:            ModeAudioCMAF,
			SegmentSchedule: schedule,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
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
		helperBin, err := exec.LookPath("goby-gpu-helper")
		if err != nil {
			t.Skip("goby-gpu-helper not found on PATH")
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

		pool := gpupool.New(gpupool.Config{
			HelperBin: helperBin,
			PoolSize:  1,
			CacheDir:  filepath.Join(dir, "cache"),
			Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		})
		if err := pool.Start(ctx); err != nil {
			t.Fatalf("start goby-gpu-helper pool: %v", err)
		}
		defer func() { _ = pool.Close(context.Background()) }()
		runner := &HelperPoolRunner{Pool: pool, Hardware: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}}
		var (
			initSeg []byte
			order   []int
			emitted = make(map[int][]byte)
		)
		err = testRunStream(ctx, runner,SegmentRequest{
			SessionID:       11,
			AssetID:         101,
			MediaRevision:   1,
			ProfileHash:     "hybrid-aac",
			Track:           "audio-1",
			SegmentIndex:    0,
			GridDurationMS:  4000,
			Mode:            ModeAudioCMAF,
			SegmentSchedule: schedule,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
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
		if f0.Sequence != 1 || f1.Sequence != 2 || f2.Sequence != 3 {
			t.Fatalf("unexpected sequences: %d, %d, %d", f0.Sequence, f1.Sequence, f2.Sequence)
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

func TestRemoteWorkerRunnerSlicesBoundedAudioSegmentSchedule(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("w"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var (
		gotJob     workerwire.WindowJobHeader
		gotDemuxAt int64
		gotDemuxW  int64
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawSpec := r.Header.Get(HeaderJobSpec)
		if _, err := auth.VerifyRequest(r, JobSpecDigestHex([]byte(rawSpec)), time.Now().UTC()); err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if err := json.Unmarshal([]byte(rawSpec), &gotJob); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("init"))
		writeTestMFSeg(mw, gotJob.StartSegment, []byte("seg"))
		writeTestMFEOS(mw)
	}))
	defer srv.Close()

	reg := NewWorkerRegistry(nil, nil, 0)
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "audio-worker-1",
		AdvertiseURL: srv.URL,
		Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:  2,
		FreeSlots:    2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	// Build a 12-segment natural-GOP schedule (variable durations) and request seg 3 with WindowSegments=4.
	// Expect bounded slice of length min(12, 3+4+2) - 3 = 6 windows!
	fullSchedule := make([]cmaf.SegmentSpec, 12)
	cur := int64(0)
	for i := range fullSchedule {
		dur := int64(3500 + (i%3)*1200) // 3500, 4700, 5900ms
		fullSchedule[i] = cmaf.SegmentSpec{StartMS: cur, EndMS: cur + dur}
		cur += dur
	}

	runner := &RemoteWorkerRunner{
		Registry:       reg,
		Auth:           auth,
		CallerID:       "goby-edge",
		Client:         srv.Client(),
		WindowSegments: 4,
	}
	err = testRunStream(ctx, runner,SegmentRequest{
		SessionID:       901,
		AssetID:         902,
		MediaRevision:   1,
		ProfileHash:     "hybrid-aac",
		Track:           "audio-1",
		SegmentIndex:    3,
		GridDurationMS:  4000,
		Mode:            ModeAudioCMAF,
		SegmentSchedule: fullSchedule,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			AudioStreamIndex: 1,
			AudioCodec:       "aac",
		},
		DemuxWindowReader: func(_ context.Context, startMS, windowMS int64) (io.ReadCloser, int64, error) {
			gotDemuxAt = startMS
			gotDemuxW = windowMS
			return io.NopCloser(strings.NewReader("demux-audio")), 750, nil
		},
	}, func(int, []byte) error { return nil })
	if err != nil {
		t.Fatalf("RemoteWorkerRunner.RunStream: %v", err)
	}

	wantStartMS := fullSchedule[3].StartMS
	if gotDemuxAt != wantStartMS {
		t.Fatalf("DemuxWindowReader startMS = %d, want %d", gotDemuxAt, wantStartMS)
	}
	if gotJob.AudioSpec == nil || gotJob.AudioSpec.StartMS != wantStartMS {
		t.Fatalf("jobHdr.AudioSpec.StartMS = %+v, want %d", gotJob.AudioSpec, wantStartMS)
	}
	if gotJob.AudioSpec.PreRollMS != 750 {
		t.Fatalf("jobHdr.AudioSpec.PreRollMS = %d, want 750", gotJob.AudioSpec.PreRollMS)
	}
	// Bounded slice: [3 : 3+4+2] = [3 : 9] -> 6 entries (not all 12!).
	if len(gotJob.SegmentSchedule) != 6 {
		t.Fatalf("len(jobHdr.SegmentSchedule) = %d, want 6", len(gotJob.SegmentSchedule))
	}
	for i, sw := range gotJob.SegmentSchedule {
		want := fullSchedule[3+i]
		if sw.StartMS != want.StartMS || sw.EndMS != want.EndMS {
			t.Fatalf("jobHdr.SegmentSchedule[%d] = %+v, want [%d,%d)", i, sw, want.StartMS, want.EndMS)
		}
	}
	wantMinWin := fullSchedule[8].EndMS - wantStartMS
	if gotDemuxW < wantMinWin {
		t.Fatalf("DemuxWindowReader windowMS = %d, want >= %d", gotDemuxW, wantMinWin)
	}
}

type countingWorkerRepo struct {
	WorkerRepository
	listCalls  atomic.Int64
	writeCalls atomic.Int64
}

func (c *countingWorkerRepo) ListActive(ctx context.Context, staleCutoff time.Time) ([]WorkerRecord, error) {
	c.listCalls.Add(1)
	return c.WorkerRepository.ListActive(ctx, staleCutoff)
}

func (c *countingWorkerRepo) UpsertHeartbeat(ctx context.Context, rec WorkerRecord) error {
	c.writeCalls.Add(1)
	return c.WorkerRepository.UpsertHeartbeat(ctx, rec)
}

func (c *countingWorkerRepo) MarkDraining(ctx context.Context, workerID string, draining bool) error {
	c.writeCalls.Add(1)
	return c.WorkerRepository.MarkDraining(ctx, workerID, draining)
}

func (c *countingWorkerRepo) Delete(ctx context.Context, workerID string) error {
	c.writeCalls.Add(1)
	return c.WorkerRepository.Delete(ctx, workerID)
}

func TestWorkerRegistryEventDrivenCacheAtomicSlotsAndClusterCodecs(t *testing.T) {
	ctx := context.Background()
	eventBus := bus.NewMemoryBus("cluster-test")
	defer eventBus.Close()

	baseRepo := NewMemoryWorkerRepo()
	repoA := &countingWorkerRepo{WorkerRepository: baseRepo}
	repoB := &countingWorkerRepo{WorkerRepository: baseRepo}

	var mu sync.Mutex
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	regA := NewWorkerRegistry(repoA, eventBus, 45*time.Second)
	defer regA.Close()
	regA.SetClock(clock)

	regB := NewWorkerRegistry(repoB, eventBus, 45*time.Second)
	defer regB.Close()
	regB.SetClock(clock)

	w1 := WorkerRecord{
		WorkerID:     "gpu-1",
		AdvertiseURL: "http://10.0.0.1:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorAMD,
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}, {Codec: "hevc", MaxBitDepth: 10}},
		},
		EncodeSlots: 3,
		FreeSlots:   3,
		EWMALoad:    0.1,
	}
	w2 := WorkerRecord{
		WorkerID:     "gpu-2",
		AdvertiseURL: "http://10.0.0.2:8098",
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Vendor:  ffmpeg.VendorIntel,
			Encode:  []ffmpeg.CodecCap{{Codec: "av1", MaxBitDepth: 10}},
		},
		EncodeSlots: 2,
		FreeSlots:   2,
		EWMALoad:    0.2,
	}
	if err := regA.Heartbeat(ctx, w1); err != nil {
		t.Fatalf("Heartbeat w1: %v", err)
	}

	// First ListActive populates cache via repo; subsequent 25 calls hit local cache (0 extra repo RTTs).
	if _, err := regA.ListActive(ctx); err != nil {
		t.Fatalf("regA.ListActive: %v", err)
	}
	if _, err := regB.ListActive(ctx); err != nil {
		t.Fatalf("regB.ListActive: %v", err)
	}
	for i := 0; i < 25; i++ {
		if _, err := regA.SelectCandidates(ctx, CapabilityRequirement{TargetCodec: "h264"}); err != nil {
			t.Fatalf("SelectCandidates iter %d: %v", i, err)
		}
		if _, err := regB.ListActive(ctx); err != nil {
			t.Fatalf("regB.ListActive iter %d: %v", i, err)
		}
	}
	if got := repoA.listCalls.Load(); got != 1 {
		t.Fatalf("expected 1 repo ListActive call on regA (cache hit for rest), got %d", got)
	}
	if got := repoB.listCalls.Load(); got != 1 {
		t.Fatalf("expected 1 repo ListActive call on regB (cache hit for rest), got %d", got)
	}

	// New worker heartbeat on regA must propagate to regB's cache via TopicWorkerState with zero extra repo RTT.
	if err := regA.Heartbeat(ctx, w2); err != nil {
		t.Fatalf("Heartbeat w2: %v", err)
	}
	codecs := regB.ClusterVideoCodecs(ctx)
	wantCodecs := []string{"h264", "hevc", "av1"}
	if strings.Join(codecs, ",") != strings.Join(wantCodecs, ",") {
		t.Fatalf("ClusterVideoCodecs = %v, want %v", codecs, wantCodecs)
	}
	if got := repoB.listCalls.Load(); got != 1 {
		t.Fatalf("expected regB to stay on cached snapshot after event patch, got %d repo calls", got)
	}

	// Local live telemetry and dual-track cooldowns must perform zero DB writes.
	writesBefore := repoA.writeCalls.Load()
	regA.ObserveWorkerFreeSlots("gpu-1", 1)
	candsObserved, err := regA.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil {
		t.Fatalf("SelectCandidates after ObserveWorkerFreeSlots: %v", err)
	}
	if len(candsObserved) != 2 || candsObserved[0].WorkerID != "gpu-2" || candsObserved[1].FreeSlots != 1 {
		t.Fatalf("expected gpu-2 ranked first after observing gpu-1 free_slots=1, got %+v", candsObserved)
	}
	regA.ObserveWorkerFreeSlots("gpu-1", 3)

	// MarkWorkerBusy excludes gpu-1 for 500ms only (not 15s unhealthy backoff).
	regA.MarkWorkerBusy("gpu-1", 500*time.Millisecond)
	candsBusy, err := regA.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil {
		t.Fatalf("SelectCandidates during busy cooldown: %v", err)
	}
	if len(candsBusy) != 1 || candsBusy[0].WorkerID != "gpu-2" {
		t.Fatalf("expected only gpu-2 while gpu-1 is busy-cooled, got %+v", candsBusy)
	}
	advance(600 * time.Millisecond)
	candsRecovered, err := regA.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil {
		t.Fatalf("SelectCandidates after busy cooldown: %v", err)
	}
	if len(candsRecovered) != 2 || candsRecovered[0].WorkerID != "gpu-1" {
		t.Fatalf("expected gpu-1 recovered after 500ms busy cooldown, got %+v", candsRecovered)
	}
	if repoA.writeCalls.Load() != writesBefore {
		t.Fatalf("local telemetry and busy cooldown wrote to DB: delta=%d", repoA.writeCalls.Load()-writesBefore)
	}

	// MarkWorkerUnhealthy excludes gpu-1 immediately until backoff expires.
	regA.MarkWorkerUnhealthy("gpu-1", 10*time.Second)
	cands, err := regA.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil {
		t.Fatalf("SelectCandidates during backoff: %v", err)
	}
	if len(cands) != 1 || cands[0].WorkerID != "gpu-2" {
		t.Fatalf("expected only gpu-2 while gpu-1 is backed off, got %+v", cands)
	}

	// Advance past backoff AND cache TTL (15s) -> gpu-1 recovers and cache refreshes cleanly.
	advance(16 * time.Second)
	candsAfter, err := regA.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil {
		t.Fatalf("SelectCandidates after backoff expiry: %v", err)
	}
	if len(candsAfter) != 2 || candsAfter[0].WorkerID != "gpu-1" {
		t.Fatalf("expected gpu-1 recovered at rank 0 after backoff expiry, got %+v", candsAfter)
	}
	if got := repoA.listCalls.Load(); got != 2 {
		t.Fatalf("expected cache TTL refresh to trigger 2nd repo ListActive call, got %d", got)
	}

	// MarkDraining excludes gpu-2 from ClusterVideoCodecs.
	if err := regA.MarkDraining(ctx, "gpu-2", true); err != nil {
		t.Fatalf("MarkDraining gpu-2: %v", err)
	}
	codecsAfterDrain := regB.ClusterVideoCodecs(ctx)
	if strings.Join(codecsAfterDrain, ",") != "h264,hevc" {
		t.Fatalf("expected draining worker codecs excluded, got %v", codecsAfterDrain)
	}
}

func TestRemoteWorkerRunnerRankedFailoverAndWorkerOwnedSlotAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("f"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	var (
		w1Hits    atomic.Int32
		w2Hits    atomic.Int32
		w3Hits    atomic.Int32
		w1Status  atomic.Int32
		w2Status  atomic.Int32
		w3BodyLog sync.Mutex
		w3Bodies  []string
	)
	w1Status.Store(http.StatusServiceUnavailable) // 503 slots_busy
	w2Status.Store(http.StatusBadGateway)         // 502 bad gateway

	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w1Hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		if w1Status.Load() == http.StatusServiceUnavailable {
			w.Header().Set("Retry-After", "1")
			w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, "3")
		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("w1-init"))
		writeTestMFSeg(mw, 0, []byte("w1-seg-0"))
		writeTestMFEOS(mw)
	}))
	defer srv1.Close()

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w2Hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "bad gateway", int(w2Status.Load()))
	}))
	defer srv2.Close()

	srv3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w3Hits.Add(1)
		body, _ := io.ReadAll(r.Body)
		w3BodyLog.Lock()
		w3Bodies = append(w3Bodies, string(body))
		w3BodyLog.Unlock()
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, "1")
		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("w3-init"))
		writeTestMFSeg(mw, 0, []byte("w3-seg-0"))
		writeTestMFEOS(mw)
	}))
	defer srv3.Close()

	eventBus := bus.NewMemoryBus("failover-test")
	defer eventBus.Close()
	repo := &countingWorkerRepo{WorkerRepository: NewMemoryWorkerRepo()}
	reg := NewWorkerRegistry(repo, eventBus, time.Minute)
	defer reg.Close()
	reg.SetClock(nowFn)

	hw := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendVAAPI,
		Vendor:  ffmpeg.VendorAMD,
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
	}
	for _, rec := range []WorkerRecord{
		{WorkerID: "w1-busy", AdvertiseURL: srv1.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4, EWMALoad: 0.1},
		{WorkerID: "w2-dead", AdvertiseURL: srv2.URL, Capabilities: hw, EncodeSlots: 3, FreeSlots: 3, EWMALoad: 0.2},
		{WorkerID: "w3-good", AdvertiseURL: srv3.URL, Capabilities: hw, EncodeSlots: 2, FreeSlots: 2, EWMALoad: 0.3},
	} {
		if err := reg.Heartbeat(ctx, rec); err != nil {
			t.Fatalf("Heartbeat %s: %v", rec.WorkerID, err)
		}
	}
	writesAfterSetup := repo.writeCalls.Load()

	runner := &RemoteWorkerRunner{
		Registry:         reg,
		Auth:             auth,
		CallerID:         "edge-1",
		Client:           srv1.Client(),
		UnhealthyBackoff: 15 * time.Second,
		BusyBackoff:      500 * time.Millisecond,
		Now:              nowFn,
	}

	var demuxOpens atomic.Int32
	req := SegmentRequest{
		SessionID:      101,
		AssetID:        202,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoCodec: "h264", AudioCodec: "aac"},
		DemuxWindowReader: func(_ context.Context, _, _ int64) (io.ReadCloser, int64, error) {
			n := demuxOpens.Add(1)
			return io.NopCloser(strings.NewReader(fmt.Sprintf("fresh-demux-%d", n))), 0, nil
		},
	}

	emitted := make(map[int]string)
	if err := testRunStream(ctx, runner,req, func(idx int, data []byte) error {
		emitted[idx] = string(data)
		return nil
	}); err != nil {
		t.Fatalf("expected failover w1(503)->w2(502)->w3(200) to succeed, got %v", err)
	}
	if emitted[-1] != "w3-init" || emitted[0] != "w3-seg-0" {
		t.Fatalf("unexpected emitted frames from w3: %+v", emitted)
	}
	if w1Hits.Load() != 1 || w2Hits.Load() != 1 || w3Hits.Load() != 1 {
		t.Fatalf("unexpected hit counts w1=%d w2=%d w3=%d, want 1,1,1", w1Hits.Load(), w2Hits.Load(), w3Hits.Load())
	}
	if repo.writeCalls.Load() != writesAfterSetup {
		t.Fatalf("expected ZERO DB writes during failover/transcode, got +%d", repo.writeCalls.Load()-writesAfterSetup)
	}
	w3BodyLog.Lock()
	if len(w3Bodies) != 1 || w3Bodies[0] != "fresh-demux-3" {
		t.Fatalf("expected fresh DemuxWindowReader payload on failover attempt 3, got %v", w3Bodies)
	}
	w3BodyLog.Unlock()

	// Immediately (within 500ms): w1-busy is in 500ms busy cooldown AND w2-dead is in 15s unhealthy backoff,
	// so the next request routes directly to w3-good without wasting RTTs on w1 or w2.
	if err := testRunStream(ctx, runner,req, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("second RunStream: %v", err)
	}
	if w1Hits.Load() != 1 || w2Hits.Load() != 1 || w3Hits.Load() != 2 {
		t.Fatalf("expected w1 busy-cooled and w2 unhealthy-backed-off (hits w1=%d w2=%d w3=%d, want 1,1,2)",
			w1Hits.Load(), w2Hits.Load(), w3Hits.Load())
	}

	// Advance 600ms (> 500ms busy cooldown, < 15s unhealthy backoff): w1-busy recovers while w2-dead stays excluded!
	advance(600 * time.Millisecond)
	w1Status.Store(http.StatusOK)
	if err := reg.Delete(ctx, "w3-good"); err != nil {
		t.Fatalf("Delete w3: %v", err)
	}
	emittedW1 := make(map[int]string)
	if err := testRunStream(ctx, runner,req, func(idx int, data []byte) error {
		emittedW1[idx] = string(data)
		return nil
	}); err != nil {
		t.Fatalf("expected w1-busy to recover after 500ms cooldown, got %v", err)
	}
	if emittedW1[0] != "w1-seg-0" || w1Hits.Load() != 2 || w2Hits.Load() != 1 {
		t.Fatalf("expected w1 recovered while w2 stayed unhealthy: emitted=%v hits=(%d,%d)",
			emittedW1, w1Hits.Load(), w2Hits.Load())
	}

	// If all eligible workers return 503 slots_busy, RunStream returns ErrPoolBusy.
	w1Status.Store(http.StatusServiceUnavailable)
	if err := testRunStream(ctx, runner,req, func(int, []byte) error { return nil }); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy when all eligible workers return 503, got %v", err)
	}
}

func TestRemoteWorkerDrainingLocalExclusionAndTieBreakSpread(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("d"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var drainHits, healthyHits atomic.Int32
	srvDrain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		drainHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Retry-After", "1")
		w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonDraining)
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
		http.Error(w, "worker is draining", http.StatusServiceUnavailable)
	}))
	defer srvDrain.Close()

	srvHealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyHits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set(workerwire.HeaderWorkerFreeSlots, "3")
		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("ok-init"))
		writeTestMFSeg(mw, 0, []byte("ok-seg-0"))
		writeTestMFEOS(mw)
	}))
	defer srvHealthy.Close()

	repo := &countingWorkerRepo{WorkerRepository: NewMemoryWorkerRepo()}
	reg := NewWorkerRegistry(repo, nil, time.Minute)
	defer reg.Close()

	hw := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendVAAPI,
		Vendor:  ffmpeg.VendorAMD,
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
	}
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID: "w-draining", AdvertiseURL: srvDrain.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 4, EWMALoad: 0.1,
	}); err != nil {
		t.Fatalf("Heartbeat w-draining: %v", err)
	}
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID: "w-healthy", AdvertiseURL: srvHealthy.URL, Capabilities: hw, EncodeSlots: 4, FreeSlots: 2, EWMALoad: 0.2,
	}); err != nil {
		t.Fatalf("Heartbeat w-healthy: %v", err)
	}
	writesAfterSetup := repo.writeCalls.Load()

	runner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		CallerID: "edge-1",
		Client:   srvDrain.Client(),
	}
	req := SegmentRequest{
		SessionID: 1, AssetID: 2, MediaRevision: 1, ProfileHash: "1080p", Track: "muxed",
		SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
		SourceRangeURL: "http://edge/media/v1/assets/2/direct",
		WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoCodec: "h264", AudioCodec: "aac"},
	}

	// First request hits w-draining (503 draining), flips it draining locally with 0 DB writes, and fails over to w-healthy.
	if err := testRunStream(ctx, runner,req, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("first RunStream: %v", err)
	}
	// Second request must skip w-draining completely.
	if err := testRunStream(ctx, runner,req, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("second RunStream: %v", err)
	}
	if drainHits.Load() != 1 || healthyHits.Load() != 2 {
		t.Fatalf("expected w-draining hit once and skipped thereafter: drainHits=%d healthyHits=%d",
			drainHits.Load(), healthyHits.Load())
	}
	if repo.writeCalls.Load() != writesAfterSetup {
		t.Fatalf("expected zero DB writes on local draining flip, got +%d", repo.writeCalls.Load()-writesAfterSetup)
	}

	// Tie-breaking spread across equal-tier workers distributes selections evenly.
	spreadReg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer spreadReg.Close()
	for _, id := range []string{"worker-a", "worker-b", "worker-c"} {
		if err := spreadReg.Heartbeat(ctx, WorkerRecord{
			WorkerID: id, AdvertiseURL: "http://" + id + ":8098", Capabilities: hw,
			EncodeSlots: 4, FreeSlots: 4, EWMALoad: 0.1,
		}); err != nil {
			t.Fatalf("Heartbeat %s: %v", id, err)
		}
	}
	picks := make(map[string]int, 3)
	for i := 0; i < 30; i++ {
		w, err := spreadReg.SelectWorker(ctx, CapabilityRequirement{TargetCodec: "h264"})
		if err != nil {
			t.Fatalf("SelectWorker %d: %v", i, err)
		}
		picks[w.WorkerID]++
	}
	for _, id := range []string{"worker-a", "worker-b", "worker-c"} {
		if picks[id] != 10 {
			t.Fatalf("expected even tie-break spread (10 each), got %v", picks)
		}
	}
}

func TestHybridRunnerResilientFallback(t *testing.T) {
	ctx := context.Background()
	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("h"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var statusCode atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Error(w, "fail", int(statusCode.Load()))
	}))
	defer srv.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "w-remote",
		AdvertiseURL: srv.URL,
		Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:  2,
		FreeSlots:    2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	hybrid := &HybridRunner{
		Remote: &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			CallerID:         "edge",
			Client:           srv.Client(),
			UnhealthyBackoff: 1 * time.Millisecond,
			BusyBackoff:      1 * time.Millisecond,
		},
		Local: &HelperPoolRunner{},
	}

	posixReq := SegmentRequest{
		SessionID: 1, AssetID: 1, MediaRevision: 1, ProfileHash: "720p",
		Track: "muxed", SegmentIndex: 0, GridDurationMS: 4000, Mode: ModeWindowCMAF,
		SourceRangeURL: "http://example.invalid/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input: "/tmp/local.mkv", VideoStreamIndex: 0, AudioStreamIndex: 1, VideoCodec: "h264", AudioCodec: "aac",
		},
	}

	// 1. Remote 503 (ErrPoolBusy) falls back to local HelperPoolRunner when local POSIX input is available.
	statusCode.Store(http.StatusServiceUnavailable)
	err = testRunStream(ctx, hybrid,posixReq, func(int, []byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "resident Rust media engine pool is not configured") {
		t.Fatalf("expected HybridRunner fallback to Local on 503 ErrPoolBusy, got %v", err)
	}

	// 2. Remote 502 (unreachable) falls back to local HelperPoolRunner when local POSIX input is available.
	time.Sleep(5 * time.Millisecond) // allow 1ms busy cooldown to expire
	statusCode.Store(http.StatusBadGateway)
	err = testRunStream(ctx, hybrid,posixReq, func(int, []byte) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "resident Rust media engine pool is not configured") {
		t.Fatalf("expected HybridRunner fallback to Local on 502 Bad Gateway, got %v", err)
	}

	// 3. Remote 503 with ONLY SourceRangeURL (no local POSIX path and no DemuxWindowReader)
	// must NOT attempt local execution and must return ErrPoolBusy directly.
	time.Sleep(5 * time.Millisecond) // allow 1ms unhealthy backoff to expire
	statusCode.Store(http.StatusServiceUnavailable)
	remoteOnlyReq := posixReq
	remoteOnlyReq.WindowSpec = &ffmpeg.WindowTranscodeSpec{
		Input: "http://example.invalid/direct", VideoStreamIndex: 0, AudioStreamIndex: 1, VideoCodec: "h264", AudioCodec: "aac",
	}
	err = testRunStream(ctx, hybrid,remoteOnlyReq, func(int, []byte) error { return nil })
	if !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy without local fallback when input is non-local, got %v", err)
	}

	// 4. Remote 401 (ErrUnauthorized) must NOT fall back to local.
	time.Sleep(5 * time.Millisecond) // allow 1ms busy cooldown to expire
	statusCode.Store(http.StatusUnauthorized)
	err = testRunStream(ctx, hybrid,posixReq, func(int, []byte) error { return nil })
	if !errors.Is(err, workerwire.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized without local fallback, got %v", err)
	}
}

func TestCrossNodeSeekPreemptionReleasesPeerSlot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	sharedCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	runnerA := newSyntheticStreamRunner(100, 2*time.Millisecond)
	runnerB := newSyntheticStreamRunner(100, 2*time.Millisecond)

	schedA, err := NewScheduler(runnerA, sharedCache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 3,
		IdleTimeout:       30 * time.Second,
		EventBus:          sharedBus,
		NodeID:            "node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer schedA.Close()

	schedB, err := NewScheduler(runnerB, sharedCache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 3,
		IdleTimeout:       30 * time.Second,
		EventBus:          sharedBus,
		NodeID:            "node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer schedB.Close()

	// Session 42 starts on node-a at seg 0 (and parks at lookahead watermark with 30s IdleTimeout).
	baseReq := SegmentRequest{
		SessionID:      42,
		AssetID:        500,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	if _, err := schedA.FetchSegment(ctx, baseReq); err != nil {
		t.Fatalf("node-a FetchSegment(0): %v", err)
	}
	// Another independent session 99 also runs on node-a and must NOT be preempted.
	otherReq := baseReq
	otherReq.SessionID = 99
	otherReq.AssetID = 501
	if _, err := schedA.FetchSegment(ctx, otherReq); err != nil {
		t.Fatalf("node-a FetchSegment(session 99): %v", err)
	}
	if st := schedA.Stats(); st.UsedSlots != 2 || st.ActiveStreams != 2 {
		t.Fatalf("expected node-a to hold 2 active streams/slots before seek, got %+v", st)
	}

	// Session 42 seeks to seg 50 and lands on node-b!
	seekReq := baseReq
	seekReq.SegmentIndex = 50
	start := time.Now()
	if _, err := schedB.FetchSegment(ctx, seekReq); err != nil {
		t.Fatalf("node-b FetchSegment(50): %v", err)
	}

	// node-a must preempt Session 42's obsolete stream and release its slot in milliseconds
	// (NOT waiting 30s IdleTimeout), while keeping Session 99 untouched!
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stA := schedA.Stats()
		if stA.UsedSlots == 1 && stA.ActiveStreams == 1 && stA.Preemptions >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	stA := schedA.Stats()
	if stA.UsedSlots != 1 || stA.ActiveStreams != 1 || stA.Preemptions < 1 {
		t.Fatalf("expected node-a to preempt session 42 and keep session 99 (elapsed=%v), got %+v", elapsed, stA)
	}
	stB := schedB.Stats()
	if stB.UsedSlots != 1 || stB.ActiveStreams != 1 || stB.Preemptions != 0 {
		t.Fatalf("expected node-b to keep its own seek stream without self-preemption, got %+v", stB)
	}
}

func TestSchedulerAcquireDirectSlotGovernance(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(newSyntheticStreamRunner(4, time.Millisecond), cache, SchedulerConfig{
		MaxPoolSlots: 2,
		QueueTimeout: 40 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	rel1, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot 1: %v", err)
	}
	rel2, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot 2: %v", err)
	}
	if st := sched.Stats(); st.UsedSlots != 2 {
		t.Fatalf("expected UsedSlots=2, got %+v", st)
	}

	// Pool is saturated: 3rd direct slot must fail with ErrPoolBusy.
	if _, err := sched.AcquireDirectSlot(ctx); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("expected ErrPoolBusy on saturated direct slot pool, got %v", err)
	}
	if st := sched.Stats(); st.PoolBusyRejects != 1 {
		t.Fatalf("expected PoolBusyRejects=1, got %+v", st)
	}

	// Double-calling release must be idempotent and only free 1 slot.
	rel1()
	rel1()
	if st := sched.Stats(); st.UsedSlots != 1 {
		t.Fatalf("expected UsedSlots=1 after idempotent double release, got %+v", st)
	}

	rel3, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot 3 after release: %v", err)
	}
	rel2()
	rel3()
	if st := sched.Stats(); st.UsedSlots != 0 {
		t.Fatalf("expected UsedSlots=0 after releasing all slots, got %+v", st)
	}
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
		SeekDebounce: -1,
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
		fromCache, total, serr := sched.StreamSegment(ctx, req1, func(chunk []byte) error {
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
		fromCache, total, serr := sched.StreamSegment(ctx, req2, func(chunk []byte) error {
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
	fromCache, total, err := sched.StreamSegment(ctx, req1, func(chunk []byte) error {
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
		SeekDebounce: -1,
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
		_, _, serr := sched.StreamSegment(ctx, baseReq, func(chunk []byte) error {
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
	runner := newSyntheticStreamRunner(600, 1*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		QueueTimeout:      500 * time.Millisecond,
		SeekDebounce:      5 * time.Millisecond,
		LookaheadSegments: 6,
		IdleTimeout:       5 * time.Second,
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

	// Wait for stream to pause at lookahead watermark seg 6.
	deadline := time.Now().Add(2 * time.Second)
	for runner.maxEmitted(101) < 6 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := runner.maxEmitted(101); got != 6 {
		t.Fatalf("expected backpressure pause at seg 6, got %d", got)
	}

	// Pre-populate seg/500 in shared segcache (warm hit far outside sequential window).
	seg500Payload := []byte("cached-seg-500")
	if err := cache.Put(ctx, baseReq.CacheKey(500), seg500Payload); err != nil {
		t.Fatalf("cache.Put(500): %v", err)
	}

	seekReq := baseReq
	seekReq.SegmentIndex = 500
	var gotBuf bytes.Buffer
	fromCache, _, err := sched.StreamSegment(ctx, seekReq, func(chunk []byte) error {
		_, _ = gotBuf.Write(chunk)
		return nil
	})
	if err != nil || !fromCache || !bytes.Equal(gotBuf.Bytes(), seg500Payload) {
		t.Fatalf("StreamSegment(500) = (fromCache=%v data=%q err=%v), want cached %q", fromCache, gotBuf.Bytes(), err, seg500Payload)
	}

	// The obsolete stream at seg 6 MUST be retired (0 active runners, 0 used slots)
	// and MUST NOT wake up to encode wasted segments 7..506!
	deadline = time.Now().Add(2 * time.Second)
	for (runner.active.Load() != 0 || sched.Stats().UsedSlots != 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if active := runner.active.Load(); active != 0 {
		t.Fatalf("expected obsolete stream to be retired (active=0), got %d", active)
	}
	if used := sched.Stats().UsedSlots; used != 0 {
		t.Fatalf("expected obsolete stream's compute slot to be released (UsedSlots=0), got %d", used)
	}
	if maxEm := runner.maxEmitted(101); maxEm > 6 {
		t.Fatalf("cached seek far ahead triggered runaway encoding past watermark 6: maxEmitted=%d", maxEm)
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
		SeekDebounce:      -1,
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
		for seg := 0; seg < 10; seg++ {
			if err := emit(seg, []byte(fmt.Sprintf("seg:%d", seg))); err != nil {
				return err
			}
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
		SeekDebounce:      5 * time.Millisecond,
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

func TestRemoteWorkerRunnerRejectsTruncatedEOFAndStreamError(t *testing.T) {
	ctx := context.Background()
	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("z"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	t.Run("truncated_EOF_without_FlagStreamEndOK", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init"))
			writeTestMFSeg(mw, 0, []byte("partial-seg0"))
			// Deliberately close without TypeEOS.
		}))
		defer srv.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID:     "w-trunc",
			AdvertiseURL: srv.URL,
			Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			EncodeSlots:  2,
			FreeSlots:    2,
		}); err != nil {
			t.Fatalf("Heartbeat: %v", err)
		}

		runner := &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			Client:           srv.Client(),
			UnhealthyBackoff: time.Minute,
		}
		err := testRunStream(ctx, runner,SegmentRequest{
			Mode:           ModeWindowCMAF,
			AssetID:        1,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			SourceRangeURL: "http://edge/media/v1/assets/1/direct?ticket=t",
			WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoStreamIndex: 0, AudioStreamIndex: -1, VideoCodec: "h264"},
		}, func(int, []byte) error { return nil })
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("truncated stream err = %v, want io.ErrUnexpectedEOF", err)
		}
		// Worker must be marked unhealthy so immediate re-selection skips it.
		if _, selErr := reg.SelectWorker(ctx, CapabilityRequirement{TargetCodec: "h264"}); !errors.Is(selErr, ErrNoMatchingWorker) {
			t.Fatalf("expected truncated worker to be marked unhealthy, SelectWorker err = %v", selErr)
		}
	})

	t.Run("explicit_FlagStreamError_frame", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init"))
			_ = mw.WriteError(0, mediaframe.ErrorPayload{Code: "transcode_error", Message: "gpu device lost"})
		}))
		defer srv.Close()

		reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
		defer reg.Close()
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID:     "w-err",
			AdvertiseURL: srv.URL,
			Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			EncodeSlots:  2,
			FreeSlots:    2,
		}); err != nil {
			t.Fatalf("Heartbeat: %v", err)
		}

		runner := &RemoteWorkerRunner{
			Registry:         reg,
			Auth:             auth,
			Client:           srv.Client(),
			UnhealthyBackoff: time.Minute,
		}
		err := testRunStream(ctx, runner,SegmentRequest{
			Mode:           ModeWindowCMAF,
			AssetID:        1,
			MediaRevision:  1,
			ProfileHash:    "1080p-h264",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			SourceRangeURL: "http://edge/media/v1/assets/1/direct?ticket=t",
			WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoStreamIndex: 0, AudioStreamIndex: -1, VideoCodec: "h264"},
		}, func(int, []byte) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "gpu device lost") {
			t.Fatalf("FlagStreamError err = %v, want error containing 'gpu device lost'", err)
		}
		if _, selErr := reg.SelectWorker(ctx, CapabilityRequirement{TargetCodec: "h264"}); !errors.Is(selErr, ErrNoMatchingWorker) {
			t.Fatalf("expected errored worker to be marked unhealthy, SelectWorker err = %v", selErr)
		}
	})
}

func TestRemoteWorkerShortBatchReleasesSlotsImmediatelyAndPrefetchesAt50Percent(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	auth, err := workerwire.NewAuthenticator([]byte("short-batch-test-secret-0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var (
		workerActiveSlots atomic.Int32
		workerDispatches  atomic.Int32
		dispatchedStarts  []int
		dispatchedWindows []int
		dispatchMu        sync.Mutex
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		workerActiveSlots.Add(1)
		defer workerActiveSlots.Add(-1)

		var hdr workerwire.WindowJobHeader
		if err := json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr); err != nil {
			http.Error(w, "bad job spec", http.StatusBadRequest)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)

		dispatchMu.Lock()
		dispatchedStarts = append(dispatchedStarts, hdr.StartSegment)
		dispatchedWindows = append(dispatchedWindows, hdr.WindowSegments)
		dispatchMu.Unlock()
		workerDispatches.Add(1)

		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("init-short-batch"))
		for i := 0; i < hdr.WindowSegments; i++ {
			segIdx := hdr.StartSegment + i
			writeTestMFSeg(mw, segIdx, []byte(fmt.Sprintf("batch-seg-%d", segIdx)))
		}
		writeTestMFEOS(mw)
	}))
	defer srv.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "gpu-short-batch-1",
		AdvertiseURL: srv.URL,
		EncodeSlots:  2,
		FreeSlots:    2,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendVAAPI,
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		},
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	runner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		Client:   srv.Client(),
		// Leave BatchSegments == 0 to verify default DefaultRemoteBatchSegments (4).
	}
	if runner.BatchSize() != DefaultRemoteBatchSegments {
		t.Fatalf("default BatchSize = %d, want %d", runner.BatchSize(), DefaultRemoteBatchSegments)
	}

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      4,
		SeekDebounce:      -1,
		LookaheadSegments: 2, // intentionally smaller than batch size 4 to prove batch does NOT stall on backpressure!
		IdleTimeout:       30 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	baseReq := SegmentRequest{
		SessionID:       202,
		AssetID:         88,
		MediaRevision:   1,
		ProfileHash:     "1080p-h264",
		Track:           "video",
		GridDurationMS:  4000,
		TotalDurationMS: 120_000, // 30 segments
		Mode:            ModeWindowCMAF,
		SourceRangeURL:  "http://edge/media/v1/assets/88/direct?ticket=tok",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			GridDurationMS:   4000,
		},
	}

	// 1. Client fetches seg 0 and pauses: worker must finish batch [0..3] at full
	// speed and release BOTH worker GPU slot and scheduler pool slot immediately!
	req0 := baseReq
	req0.SegmentIndex = 0
	got0, err := sched.FetchSegment(ctx, req0)
	if err != nil || string(got0) != "batch-seg-0" {
		t.Fatalf("FetchSegment(0) = (%q, %v), want batch-seg-0", string(got0), err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st := sched.Stats()
		if workerActiveSlots.Load() == 0 && st.UsedSlots == 0 && st.ActiveStreams == 0 {
			if _, cerr := cache.Get(ctx, baseReq.CacheKey(3)); cerr == nil {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if slots := workerActiveSlots.Load(); slots != 0 {
		t.Fatalf("worker still holds %d active GPU slot(s) while client is paused, want 0", slots)
	}
	if st := sched.Stats(); st.UsedSlots != 0 || st.ActiveStreams != 0 {
		t.Fatalf("scheduler did not release slot immediately after short batch completion: %+v", st)
	}
	for i := 0; i < 4; i++ {
		data, cerr := cache.Get(ctx, baseReq.CacheKey(i))
		if cerr != nil || string(mediaframe.RawPayload(data)) != fmt.Sprintf("batch-seg-%d", i) {
			t.Fatalf("expected batch segment %d warm in cache, got (%q, %v)", i, string(mediaframe.RawPayload(data)), cerr)
		}
	}

	// 2. Client fetches seg 1 (below 50% watermark 0 + 4/2 = 2): MUST NOT prefetch yet.
	req1 := baseReq
	req1.SegmentIndex = 1
	if got1, err := sched.FetchSegment(ctx, req1); err != nil || string(got1) != "batch-seg-1" {
		t.Fatalf("FetchSegment(1) = (%q, %v)", string(got1), err)
	}
	time.Sleep(30 * time.Millisecond)
	if got := workerDispatches.Load(); got != 1 {
		t.Fatalf("unexpected prefetch before 50%% watermark: dispatches=%d, want 1", got)
	}

	// 3. Client fetches seg 2 (reaches 50% watermark): MUST asynchronously prefetch batch [4..7]!
	req2 := baseReq
	req2.SegmentIndex = 2
	if got2, err := sched.FetchSegment(ctx, req2); err != nil || string(got2) != "batch-seg-2" {
		t.Fatalf("FetchSegment(2) = (%q, %v)", string(got2), err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, cerr := cache.Get(ctx, baseReq.CacheKey(7)); cerr == nil &&
			workerActiveSlots.Load() == 0 &&
			sched.Stats().UsedSlots == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if workerDispatches.Load() != 2 {
		t.Fatalf("expected 2 worker dispatches after 50%% watermark prefetch, got %d", workerDispatches.Load())
	}
	dispatchMu.Lock()
	gotStarts := append([]int(nil), dispatchedStarts...)
	gotWindows := append([]int(nil), dispatchedWindows...)
	dispatchMu.Unlock()
	if len(gotStarts) != 2 || gotStarts[0] != 0 || gotStarts[1] != 4 || gotWindows[0] != 4 || gotWindows[1] != 4 {
		t.Fatalf("unexpected batch dispatch sequence: starts=%v windows=%v, want [0 4] / [4 4]", gotStarts, gotWindows)
	}
	if workerActiveSlots.Load() != 0 || sched.Stats().UsedSlots != 0 {
		t.Fatalf("slots not released after prefetched batch completed: worker=%d sched=%+v", workerActiveSlots.Load(), sched.Stats())
	}

	// 4. Subsequent fetch of seg 4 must be a warm cache hit with zero extra dispatch.
	hitsBefore := sched.Stats().CacheHits
	req4 := baseReq
	req4.SegmentIndex = 4
	got4, err := sched.FetchSegment(ctx, req4)
	if err != nil || string(got4) != "batch-seg-4" {
		t.Fatalf("FetchSegment(4) = (%q, %v), want batch-seg-4", string(got4), err)
	}
	if sched.Stats().CacheHits <= hitsBefore {
		t.Fatalf("expected warm cache hit on prefetched seg 4")
	}
	if workerDispatches.Load() != 2 {
		t.Fatalf("expected no extra dispatch on warm seg 4, got %d", workerDispatches.Load())
	}
}

func TestCrossNodeReleaseSessionCancelsPeerComputeOwnerStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sharedBus := bus.NewMemoryBus("cluster")
	defer sharedBus.Close()
	sharedCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	runnerA := newSyntheticStreamRunner(100, 2*time.Millisecond)
	runnerB := newSyntheticStreamRunner(100, 2*time.Millisecond)

	schedA, err := NewScheduler(runnerA, sharedCache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 3,
		IdleTimeout:       30 * time.Second,
		EventBus:          sharedBus,
		NodeID:            "node-owner",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer schedA.Close()

	schedB, err := NewScheduler(runnerB, sharedCache, SchedulerConfig{
		MaxPoolSlots:      2,
		SeekDebounce:      -1,
		LookaheadSegments: 3,
		IdleTimeout:       30 * time.Second,
		EventBus:          sharedBus,
		NodeID:            "node-edge",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer schedB.Close()

	// Session 77 runs on Compute Owner node-owner (plus unrelated Session 88).
	req77 := SegmentRequest{
		SessionID:      77,
		AssetID:        600,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	}
	if _, err := schedA.FetchSegment(ctx, req77); err != nil {
		t.Fatalf("schedA FetchSegment(77): %v", err)
	}
	req88 := req77
	req88.SessionID = 88
	req88.AssetID = 601
	if _, err := schedA.FetchSegment(ctx, req88); err != nil {
		t.Fatalf("schedA FetchSegment(88): %v", err)
	}
	if st := schedA.Stats(); st.UsedSlots != 2 || st.ActiveStreams != 2 {
		t.Fatalf("expected 2 active streams on node-owner before cross-node stop, got %+v", st)
	}

	// Stop request lands on node-edge (which has NO local state for session 77).
	// node-edge publishes StopAll over TopicSeekPreempt, and node-owner must cancel
	// session 77 immediately while leaving session 88 running!
	schedB.ReleaseSession(77)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stA := schedA.Stats()
		if stA.UsedSlots == 1 && stA.ActiveStreams == 1 && stA.Preemptions >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	stA := schedA.Stats()
	if stA.UsedSlots != 1 || stA.ActiveStreams != 1 || stA.Preemptions < 1 {
		t.Fatalf("node-owner did not cancel session 77 on cross-node ReleaseSession: %+v", stA)
	}
	if runnerA.active.Load() != 1 {
		t.Fatalf("expected 1 active runner (session 88) remaining on node-owner, got %d", runnerA.active.Load())
	}
}

func TestRemoteWorkerRunnerPropagatesRequestID(t *testing.T) {
	ctx := reqid.WithContext(context.Background(), "trace-worker-dispatch-88")
	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("r"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var (
		mu           sync.Mutex
		seenReqIDs   []string
	)
	workerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenReqIDs = append(seenReqIDs, r.Header.Get(reqid.Header))
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("init-bytes"))
		writeTestMFSeg(mw, 0, []byte("seg0-bytes"))
		writeTestMFEOS(mw)
	}))
	defer workerSrv.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	if err := reg.Heartbeat(context.Background(), WorkerRecord{
		WorkerID:     "worker-trace-1",
		AdvertiseURL: workerSrv.URL,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendSoftware,
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		},
		EncodeSlots: 2,
		FreeSlots:   2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	runner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		CallerID: "node-edge-1",
		Client:   workerSrv.Client(),
	}
	req := SegmentRequest{
		SessionID:      501,
		AssetID:        601,
		MediaRevision:  1,
		ProfileHash:    "1080p",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://edge.local/media/v1/assets/601/direct",
		WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoCodec: "h264", AudioCodec: "aac"},
	}

	// 1. Direct RemoteWorkerRunner.RunStream carries X-Request-Id from ctx.
	if err := testRunStream(ctx, runner,req, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("RunStream: %v", err)
	}

	// 2. End-to-end through compute.Scheduler also preserves caller X-Request-Id on launched stream!
	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots: 2,
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	schedCtx := reqid.WithContext(context.Background(), "trace-sched-dispatch-99")
	req.SessionID = 502
	req.AssetID = 602
	seg, err := sched.FetchSegment(schedCtx, req)
	if err != nil || string(seg) != "seg0-bytes" {
		t.Fatalf("FetchSegment = (%q, %v), want seg0-bytes", string(seg), err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenReqIDs) != 2 || seenReqIDs[0] != "trace-worker-dispatch-88" || seenReqIDs[1] != "trace-sched-dispatch-99" {
		t.Fatalf("worker received X-Request-Id headers = %v, want [trace-worker-dispatch-88 trace-sched-dispatch-99]", seenReqIDs)
	}
}

func TestRemoteWorkerRunnerStreamsLargeBurnSubtitleInBodyPreamble(t *testing.T) {
	auth, err := workerwire.NewAuthenticator(bytes.Repeat([]byte("b"), 32))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var assBuf bytes.Buffer
	assBuf.WriteString("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&assBuf, "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Remote worker subtitle line %04d\n", i)
	}
	largeASS := assBuf.Bytes()
	if len(largeASS) <= 100<<10 {
		t.Fatalf("expected >100 KiB ASS payload, got %d", len(largeASS))
	}
	demuxPayload := []byte("MKV-DEMUX-WINDOW-BYTES")

	type receivedReq struct {
		headerLen int
		job       workerwire.WindowJobHeader
		subBytes  []byte
		tailBytes []byte
	}
	var (
		mu       sync.Mutex
		received []receivedReq
	)

	workerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawSpec := r.Header.Get(HeaderJobSpec)
		var hdr workerwire.WindowJobHeader
		if err := json.Unmarshal([]byte(rawSpec), &hdr); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !hdr.BurnSubtitleInBody {
			http.Error(w, "expected BurnSubtitleInBody=true", http.StatusBadRequest)
			return
		}
		if hdr.WindowSpec != nil && len(hdr.WindowSpec.BurnSubtitleData) > 0 {
			http.Error(w, "BurnSubtitleData must not be inlined in header JSON", http.StatusBadRequest)
			return
		}
		subBytes, err := workerwire.ReadBurnSubtitlePreamble(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tailBytes, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, receivedReq{
			headerLen: len(rawSpec),
			job:       hdr,
			subBytes:  subBytes,
			tailBytes: tailBytes,
		})
		mu.Unlock()

		mw := startTestMFResponse(w)
		writeTestMFInit(mw, []byte("init"))
		writeTestMFSeg(mw, 0, []byte("seg0"))
		writeTestMFEOS(mw)
	}))
	defer workerSrv.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	if err := reg.Heartbeat(context.Background(), WorkerRecord{
		WorkerID:     "worker-sub-1",
		AdvertiseURL: workerSrv.URL,
		Capabilities: ffmpeg.HardwareMatrix{
			Backend: ffmpeg.BackendSoftware,
			Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		},
		EncodeSlots: 2,
		FreeSlots:   2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	runner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		CallerID: "node-edge-1",
		Client:   workerSrv.Client(),
	}

	// 1. demux_stream mode with >100 KiB ASS subtitle.
	demuxReq := SegmentRequest{
		SessionID:        701,
		AssetID:          801,
		MediaRevision:    1,
		ProfileHash:      "1080p-sub",
		Track:            "muxed",
		SegmentIndex:     0,
		GridDurationMS:   4000,
		Mode:             ModeWindowCMAF,
		DemuxInputFormat: "matroska",
		DemuxWindowReader: func(context.Context, int64, int64) (io.ReadCloser, int64, error) {
			return io.NopCloser(bytes.NewReader(demuxPayload)), 500, nil
		},
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			BurnSubtitlePath: "/tmp/node-local-should-be-cleared.ass",
			BurnSubtitleData: largeASS,
			BurnSubtitleExt:  ".ass",
		},
	}
	if err := testRunStream(context.Background(), runner,demuxReq, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("RunStream(demux_stream): %v", err)
	}

	// 2. range_url mode with >100 KiB ASS subtitle.
	rangeReq := SegmentRequest{
		SessionID:      702,
		AssetID:        802,
		MediaRevision:  1,
		ProfileHash:    "1080p-sub",
		Track:          "muxed",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://edge.local/media/v1/assets/802/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			BurnSubtitleData: largeASS,
			BurnSubtitleExt:  ".ass",
		},
	}
	if err := testRunStream(context.Background(), runner,rangeReq, func(int, []byte) error { return nil }); err != nil {
		t.Fatalf("RunStream(range_url): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("received %d requests, want 2", len(received))
	}
	for i, rec := range received {
		if rec.headerLen >= 64<<10 {
			t.Fatalf("req[%d] X-Goby-Job-Spec len=%d exceeds 64 KiB cap", i, rec.headerLen)
		}
		if rec.job.WindowSpec.BurnSubtitlePath != "" {
			t.Fatalf("req[%d] leaked local BurnSubtitlePath=%q", i, rec.job.WindowSpec.BurnSubtitlePath)
		}
		if !bytes.Equal(rec.subBytes, largeASS) {
			t.Fatalf("req[%d] subtitle preamble mismatch (got %d bytes, want %d)", i, len(rec.subBytes), len(largeASS))
		}
	}
	if !bytes.Equal(received[0].tailBytes, demuxPayload) {
		t.Fatalf("demux_stream tail = %q, want %q", string(received[0].tailBytes), string(demuxPayload))
	}
	if len(received[1].tailBytes) != 0 {
		t.Fatalf("range_url tail len = %d, want 0", len(received[1].tailBytes))
	}
}

func TestSchedulerAdaptiveSeekDebounce(t *testing.T) {
	ctx := context.Background()
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := newSyntheticStreamRunner(400, 1*time.Millisecond)
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      2,
		QueueTimeout:      2 * time.Second,
		SeekDebounce:      80 * time.Millisecond,
		SeekBurstWindow:   120 * time.Millisecond,
		LookaheadSegments: 4,
		IdleTimeout:       5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	reqAt := func(seg int) SegmentRequest {
		return SegmentRequest{
			SessionID:      901,
			AssetID:        901,
			MediaRevision:  1,
			ProfileHash:    "720p-h264",
			Track:          "muxed",
			SegmentIndex:   seg,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
		}
	}

	// Prime playback at seg 0.
	if _, err := sched.FetchSegment(ctx, reqAt(0)); err != nil {
		t.Fatalf("prime seg0: %v", err)
	}

	// 1. Isolated first seek MUST start immediately (0ms debounce, well under 80ms).
	tFirst := time.Now()
	if _, err := sched.FetchSegment(ctx, reqAt(50)); err != nil {
		t.Fatalf("isolated seek seg50: %v", err)
	}
	firstDur := time.Since(tFirst)
	if firstDur >= 60*time.Millisecond {
		t.Fatalf("isolated first seek waited %v (expected immediate 0ms debounce < 60ms)", firstDur)
	}

	// 2. Rapid back-to-back scrub burst within SeekBurstWindow MUST coalesce via SeekDebounce
	//    so intermediate ticks return ErrPreempted without launching wasted runners.
	startsBeforeBurst := runner.starts.Load()
	var wg sync.WaitGroup
	var preempted atomic.Int64
	for _, seg := range []int{100, 150, 200, 250} {
		wg.Add(1)
		go func(target int) {
			defer wg.Done()
			_, err := sched.FetchSegment(ctx, reqAt(target))
			if errors.Is(err, ErrPreempted) {
				preempted.Add(1)
			} else if err != nil {
				t.Errorf("burst seek seg=%d unexpected err: %v", target, err)
			}
		}(seg)
		time.Sleep(8 * time.Millisecond)
	}
	tFinal := time.Now()
	if _, err := sched.FetchSegment(ctx, reqAt(300)); err != nil {
		t.Fatalf("final burst seek seg300: %v", err)
	}
	finalDur := time.Since(tFinal)
	wg.Wait()

	if preempted.Load() < 3 {
		t.Fatalf("expected >=3 coalesced ErrPreempted ticks during rapid scrub burst, got %d", preempted.Load())
	}
	if delta := runner.starts.Load() - startsBeforeBurst; delta > 2 {
		t.Fatalf("expected rapid scrub burst to coalesce to <=2 runner starts, got %d", delta)
	}
	if finalDur < 70*time.Millisecond {
		t.Fatalf("rapid burst final seek completed in %v, expected ~80ms SeekDebounce coalescing", finalDur)
	}

	// 3. After waiting past SeekBurstWindow, the next isolated seek is immediate again.
	time.Sleep(140 * time.Millisecond)
	tAfterCool := time.Now()
	if _, err := sched.FetchSegment(ctx, reqAt(350)); err != nil {
		t.Fatalf("post-cooldown isolated seek seg350: %v", err)
	}
	if coolDur := time.Since(tAfterCool); coolDur >= 60*time.Millisecond {
		t.Fatalf("post-cooldown isolated seek waited %v (expected immediate 0ms debounce)", coolDur)
	}
}

func TestRemoteWorkerRunnerSessionAffinityAndFailover(t *testing.T) {
	ctx := context.Background()
	auth, err := workerwire.NewAuthenticator([]byte(strings.Repeat("a", 32)))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}

	var drainingWorker atomic.Value
	drainingWorker.Store("")
	var mu sync.Mutex
	var hitsByWorker = make(map[string][]int64)

	makeWorkerSrv := func(workerID string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if drainingWorker.Load().(string) == workerID {
				w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonDraining)
				w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
				http.Error(w, "draining", http.StatusServiceUnavailable)
				return
			}
			var hdr workerwire.WindowJobHeader
			if err := json.Unmarshal([]byte(r.Header.Get(HeaderJobSpec)), &hdr); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			hitsByWorker[workerID] = append(hitsByWorker[workerID], hdr.SessionID)
			mu.Unlock()

			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "2")
			mw := startTestMFResponse(w)
			writeTestMFInit(mw, []byte("init-"+workerID))
			writeTestMFSeg(mw, hdr.StartSegment, []byte("seg-"+workerID))
			writeTestMFEOS(mw)
		}))
	}

	srvA := makeWorkerSrv("worker-a")
	defer srvA.Close()
	srvB := makeWorkerSrv("worker-b")
	defer srvB.Close()
	srvC := makeWorkerSrv("worker-c")
	defer srvC.Close()

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()
	for _, w := range []struct {
		id  string
		url string
	}{
		{"worker-a", srvA.URL},
		{"worker-b", srvB.URL},
		{"worker-c", srvC.URL},
	} {
		if err := reg.Heartbeat(ctx, WorkerRecord{
			WorkerID:     w.id,
			AdvertiseURL: w.url,
			Capabilities: ffmpeg.HardwareMatrix{
				Backend: ffmpeg.BackendSoftware,
				Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
			},
			EncodeSlots: 2,
			FreeSlots:   2,
		}); err != nil {
			t.Fatalf("Heartbeat %s: %v", w.id, err)
		}
	}

	runner := &RemoteWorkerRunner{
		Registry: reg,
		Auth:     auth,
		CallerID: "edge-node-1",
		Client:   srvA.Client(),
	}

	dispatch := func(sessionID int64, seg int) string {
		t.Helper()
		var gotWorker string
		req := SegmentRequest{
			SessionID:      sessionID,
			AssetID:        500,
			MediaRevision:  1,
			ProfileHash:    "720p-h264",
			Track:          "muxed",
			SegmentIndex:   seg,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
			SourceRangeURL: "http://edge/media/500/direct",
			WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoCodec: "h264", AudioCodec: "aac"},
		}
		err := testRunStream(ctx, runner,req, func(idx int, data []byte) error {
			if idx == -1 && strings.HasPrefix(string(data), "init-") {
				gotWorker = strings.TrimPrefix(string(data), "init-")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("RunStream(s=%d, seg=%d): %v", sessionID, seg, err)
		}
		return gotWorker
	}

	// 1. Session 101 runs 5 consecutive seeks/batches and MUST stick to its first worker.
	pinned := dispatch(101, 0)
	for _, seg := range []int{4, 12, 2, 20} {
		if got := dispatch(101, seg); got != pinned {
			t.Fatalf("session 101 seg=%d routed to %q, want pinned %q", seg, got, pinned)
		}
	}
	st := runner.AffinityStats()
	if st.Hits != 4 || st.Misses != 1 || st.Failovers != 0 {
		t.Fatalf("unexpected affinity stats after 5 pinned runs: %+v", st)
	}

	// 2. Distinct sessions 102 and 103 spread across the remaining healthy workers.
	w102 := dispatch(102, 0)
	w103 := dispatch(103, 0)
	distinct := map[string]struct{}{pinned: {}, w102: {}, w103: {}}
	if len(distinct) < 2 {
		t.Fatalf("expected distinct sessions to spread across workers, got s101=%s s102=%s s103=%s", pinned, w102, w103)
	}

	// 3. When session 101's pinned worker enters draining, failover transparently
	//    re-pins session 101 onto a healthy peer and sticks there on subsequent seeks.
	drainingWorker.Store(pinned)
	newPinned := dispatch(101, 24)
	if newPinned == "" || newPinned == pinned {
		t.Fatalf("expected failover away from draining %q, got %q", pinned, newPinned)
	}
	if got := dispatch(101, 28); got != newPinned {
		t.Fatalf("post-failover session 101 seg=28 routed to %q, want re-pinned %q", got, newPinned)
	}
	st2 := runner.AffinityStats()
	if st2.Failovers != 1 || st2.Hits != 5 {
		t.Fatalf("unexpected affinity stats after failover: %+v", st2)
	}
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
		SeekDebounce:      -1,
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

func TestWorkerRegistryAdminDrainSurvivesPeriodicHeartbeat(t *testing.T) {
	ctx := context.Background()
	eb := bus.NewMemoryBus("test-node")
	repo := NewMemoryWorkerRepo()
	regA := NewWorkerRegistry(repo, eb, 45*time.Second)
	regB := NewWorkerRegistry(repo, eb, 45*time.Second)
	defer func() {
		_ = regA.Close()
		_ = regB.Close()
	}()

	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	regA.SetClock(func() time.Time { return now })
	regB.SetClock(func() time.Time { return now })

	base := WorkerRecord{
		WorkerID:      "worker-w1",
		AdvertiseURL:  "http://worker-w1:8098",
		Capabilities:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:   4,
		FreeSlots:     4,
		Draining:      false,
		LastHeartbeat: now,
	}
	if err := regA.Heartbeat(ctx, base); err != nil {
		t.Fatalf("initial Heartbeat: %v", err)
	}
	if active, err := regB.ListActive(ctx); err != nil || len(active) != 1 {
		t.Fatalf("expected 1 active worker on regB before drain, got len=%d err=%v", len(active), err)
	}

	// Admin drains worker-w1 while the worker process is still alive and sending heartbeats.
	if err := regA.MarkDraining(ctx, "worker-w1", true); err != nil {
		t.Fatalf("MarkDraining(true): %v", err)
	}

	// Periodic heartbeat from worker-w1 with Draining=false must NOT clear admin drain.
	hb := base
	hb.FreeSlots = 3
	hb.LastHeartbeat = now.Add(2 * time.Second)
	if err := regA.Heartbeat(ctx, hb); err != nil {
		t.Fatalf("post-drain Heartbeat: %v", err)
	}

	if active, err := regA.ListActive(ctx); err != nil || len(active) != 0 {
		t.Fatalf("regA: expected drained worker excluded after periodic heartbeat, got %+v err=%v", active, err)
	}
	if active, err := regB.ListActive(ctx); err != nil || len(active) != 0 {
		t.Fatalf("regB: expected drained worker excluded after peer heartbeat event, got %+v err=%v", active, err)
	}

	// Explicit undrain restores worker to active pool.
	if err := regA.MarkDraining(ctx, "worker-w1", false); err != nil {
		t.Fatalf("MarkDraining(false): %v", err)
	}
	if active, err := regA.ListActive(ctx); err != nil || len(active) != 1 || active[0].FreeSlots != 3 {
		t.Fatalf("regA: expected undrained worker active with FreeSlots=3, got %+v err=%v", active, err)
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
		SeekDebounce:      -1,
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
	batchSize int
	mu        sync.Mutex
	emits     map[int]int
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
		SeekDebounce: -1,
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
		for seg := start; seg < start+10; seg++ {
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
		MaxPoolSlots:      4,
		SeekDebounce:      -1,
		IdleTimeout:       -1,
		LookaheadSegments: 6,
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
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	releaseBlocker, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot: %v", err)
	}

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

	// Wait until Session A registers its pendingStartCh.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		sched.mu.Lock()
		hasPending := sched.findCoveringPendingStartLocked(streamIdentity{
			assetID: 503, mediaRevision: 1, profileHash: "1080p-h264", track: "video", mode: ModeWindowCMAF,
		}, 0, nil) != nil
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
		SeekDebounce: -1,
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

	// Wait until background prefetch populates seg 5 into segcache.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, cerr := cache.Get(ctx, req.CacheKey(5)); cerr == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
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
		SeekDebounce:           -1,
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
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	ctx := context.Background()
	// Hold the only pool slot for the entire test so queued waiters can NEVER win a slot.
	releaseBlocker, err := sched.AcquireDirectSlot(ctx)
	if err != nil {
		t.Fatalf("AcquireDirectSlot: %v", err)
	}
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

	// Simulate another stream filling seg 4 into segcache and broadcasting cacheNotify.
	if err := cache.Put(ctx, req.CacheKey(4), []byte("peer-filled-seg-4")); err != nil {
		t.Fatalf("cache.Put: %v", err)
	}
	sched.mu.Lock()
	sched.notifyCacheUpdateLocked()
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

func TestSchedulerRetriesTransientRunnerPoolBusy(t *testing.T) {
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	var calls atomic.Int32
	runner := &fnRunner{fn: func(ctx context.Context, req SegmentRequest, emit func(segIdx int, data []byte) error) error {
		if calls.Add(1) <= 2 {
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
		SeekDebounce: -1,
		IdleTimeout:  -1,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	got, err := sched.FetchSegment(context.Background(), SegmentRequest{
		SessionID:      7001,
		AssetID:        507,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   10,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
	})
	if err != nil || string(got) != "seg-10" {
		t.Fatalf("FetchSegment after transient ErrPoolBusy = (%q, %v), want seg-10", string(got), err)
	}
	if c := calls.Load(); c != 3 {
		t.Fatalf("expected 3 runner attempts (2 transient busy + 1 success), got %d", c)
	}
}

func TestWorkerRegistrySelectCandidatesReturnsErrPoolBusyWhenAllBusyCooled(t *testing.T) {
	ctx := context.Background()
	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	defer reg.Close()

	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "w-busy-1",
		AdvertiseURL: "http://127.0.0.1:8098",
		Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:  4,
		FreeSlots:    4,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	reg.MarkWorkerBusy("w-busy-1", time.Second)
	if _, err := reg.SelectCandidates(ctx, CapabilityRequirement{}); !errors.Is(err, ErrPoolBusy) {
		t.Fatalf("SelectCandidates when all matching workers busy-cooled = %v, want ErrPoolBusy", err)
	}
}




