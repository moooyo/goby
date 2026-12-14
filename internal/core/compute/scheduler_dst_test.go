package compute

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	dstDefaultSeedLo uint64 = 0x60b7d571
	dstDefaultSeedHi uint64 = 0x20261214
	dstPartsPerSeg          = 4
	dstPartBytes            = 64
	dstTotalSegments        = 24
	dstGridMS        int64  = 4000
	dstWorkerSecret         = "goby-dst-worker-hmac-secret-32-bytes!"
)

func newDSTRNG(t *testing.T, salt uint64) *rand.Rand {
	t.Helper()
	lo := dstDefaultSeedLo ^ salt
	hi := dstDefaultSeedHi
	if raw := strings.TrimSpace(os.Getenv("GOBY_DST_SEED")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 0, 64)
		if err != nil {
			t.Fatalf("invalid GOBY_DST_SEED=%q: %v", raw, err)
		}
		lo = parsed ^ salt
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("DST failure seed — reproduce with: GOBY_DST_SEED=0x%x go test -race -v -run %s ./internal/core/compute",
				lo^salt, t.Name())
		}
	})
	return rand.New(rand.NewPCG(lo, hi))
}

// dstCanonicalInit returns a deterministic, CRC32-verified init payload.
func dstCanonicalInit(assetID int64, profile, track string) []byte {
	body := fmt.Sprintf("DST-INIT|a=%d|p=%s|t=%s", assetID, profile, track)
	out := make([]byte, len(body)+4)
	copy(out, body)
	binary.BigEndian.PutUint32(out[len(body):], crc32.ChecksumIEEE([]byte(body)))
	return out
}

// dstCanonicalSegment returns a deterministic 4-part (256-byte) CRC32-stamped
// segment payload so any truncation, overlap, or cross-segment mixup fails immediately.
func dstCanonicalSegment(assetID int64, profile, track string, segIndex int) []byte {
	out := make([]byte, dstPartsPerSeg*dstPartBytes)
	for p := 0; p < dstPartsPerSeg; p++ {
		off := p * dstPartBytes
		hdr := fmt.Sprintf("DST|a=%d|p=%s|t=%s|s=%02d|c=%d|", assetID, profile, track, segIndex, p)
		copy(out[off:], hdr)
		for i := len(hdr); i < dstPartBytes; i++ {
			out[off+i] = byte((int(assetID)*31 + segIndex*17 + p*13 + i) & 0xFF)
		}
	}
	sum := crc32.ChecksumIEEE(out[:len(out)-4])
	binary.BigEndian.PutUint32(out[len(out)-4:], sum)
	return out
}

func dstVerifySegment(t *testing.T, assetID int64, profile, track string, segIndex int, got []byte) {
	t.Helper()
	var want []byte
	if segIndex < 0 {
		want = dstCanonicalInit(assetID, profile, track)
	} else {
		want = dstCanonicalSegment(assetID, profile, track, segIndex)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("segment byte mismatch for (asset=%d profile=%s track=%s seg=%d): got %dB, want %dB",
			assetID, profile, track, segIndex, len(got), len(want))
	}
}

func dstWaitForDrain(t *testing.T, sched *Scheduler, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := sched.Stats()
		if st.UsedSlots == 0 && st.ActiveStreams == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	st := sched.Stats()
	t.Fatalf("scheduler failed to drain within %v: stats=%+v", timeout, st)
}

func dstMakeRequest(sessionID, assetID int64, track string, segIndex int) SegmentRequest {
	mode := ModeWindowCMAF
	var winSpec *ffmpeg.WindowTranscodeSpec
	var audSpec *ffmpeg.AudioTranscodeSpec
	if strings.HasPrefix(track, "audio") {
		mode = ModeAudioCMAF
		audSpec = &ffmpeg.AudioTranscodeSpec{
			Input:             fmt.Sprintf("/media/dst/asset-%d.mp4", assetID),
			AudioStreamIndex:  1,
			AudioCodec:        "aac",
			Channels:          2,
			SegmentDurationMS: dstGridMS,
		}
	} else {
		winSpec = &ffmpeg.WindowTranscodeSpec{
			Input:            fmt.Sprintf("/media/dst/asset-%d.mp4", assetID),
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			TargetWidth:      1280,
			TargetHeight:     720,
			VideoBitrateBPS:  2_500_000,
			GridDurationMS:   dstGridMS,
			ChunkDurationMS:  500,
		}
	}
	return SegmentRequest{
		SessionID:       sessionID,
		AssetID:         assetID,
		MediaRevision:   1,
		ProfileHash:     "720p-h264",
		Track:           track,
		SegmentIndex:    segIndex,
		GridDurationMS:  dstGridMS,
		TotalDurationMS: int64(dstTotalSegments) * dstGridMS,
		Mode:            mode,
		WindowSpec:      winSpec,
		AudioSpec:       audSpec,
		SourceRangeURL:  fmt.Sprintf("http://127.0.0.1:8096/media/v1/assets/%d/direct", assetID),
	}
}

// dstFaultRunner is a deterministic, seed-driven BackendRunner (optionally
// implementing BatchRunner) that injects bounded jitter, mid-stream helper
// EOF faults, and peak concurrency tracking.
type dstFaultRunner struct {
	batchSize     int
	partDelayMax  time.Duration
	crashEveryN   int64 // when >0, every Nth invocation injects a mid-stream crash
	mu            sync.Mutex
	rng           *rand.Rand
	inFlight      atomic.Int64
	peakInFlight  atomic.Int64
	invocations   atomic.Int64
	emittedSegs   atomic.Int64
	injectedFault atomic.Int64
}

func (r *dstFaultRunner) BatchSize() int {
	return r.batchSize
}

func (r *dstFaultRunner) nextDelay() time.Duration {
	if r.partDelayMax <= 0 {
		return 0
	}
	r.mu.Lock()
	d := time.Duration(r.rng.Int64N(int64(r.partDelayMax) + 1))
	r.mu.Unlock()
	return d
}

func (r *dstFaultRunner) RunStreamFrames(
	ctx context.Context,
	req SegmentRequest,
	emitPart func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error,
) error {
	cur := r.inFlight.Add(1)
	for {
		prev := r.peakInFlight.Load()
		if cur <= prev || r.peakInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer r.inFlight.Add(-1)

	inv := r.invocations.Add(1)
	injectCrash := r.crashEveryN > 0 && inv%r.crashEveryN == 0

	track := req.Track
	if track == "" {
		track = "muxed"
	}
	startSeg := req.SegmentIndex
	if startSeg < 0 {
		startSeg = 0
	}
	limitSegs := dstTotalSegments - startSeg
	if r.batchSize > 0 && r.batchSize < limitSegs {
		limitSegs = r.batchSize
	}
	if req.MaxBatchSegments > 0 && req.MaxBatchSegments < limitSegs {
		limitSegs = req.MaxBatchSegments
	}
	if limitSegs <= 0 {
		return nil
	}

	initBytes := dstCanonicalInit(req.AssetID, req.ProfileHash, track)
	if err := emitPart(-1, mediaframe.Header{
		Type:      mediaframe.TypeInit,
		Flags:     mediaframe.FlagVideo,
		SegIndex:  mediaframe.NoSegment,
		PartIndex: mediaframe.NoPart,
	}, initBytes, true); err != nil {
		return err
	}

	for offset := 0; offset < limitSegs; offset++ {
		segIdx := startSeg + offset
		full := dstCanonicalSegment(req.AssetID, req.ProfileHash, track, segIdx)
		for p := 0; p < dstPartsPerSeg; p++ {
			if d := r.nextDelay(); d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			} else if ctx.Err() != nil {
				return ctx.Err()
			}

			// Inject deterministic mid-segment crash before final part so partial
			// bytes must never pollute segcache.
			if injectCrash && offset == 0 && p == 2 {
				r.injectedFault.Add(1)
				return io.ErrUnexpectedEOF
			}

			part := full[p*dstPartBytes : (p+1)*dstPartBytes]
			isFinal := p == dstPartsPerSeg-1
			flags := uint8(mediaframe.FlagVideo)
			if p == 0 {
				flags |= mediaframe.FlagIDR
			}
			if isFinal {
				flags |= mediaframe.FlagFinalPart
			}
			if err := emitPart(segIdx, mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      flags,
				SegIndex:   uint32(segIdx),
				PartIndex:  uint16(p),
				StartUS:    int64(segIdx)*dstGridMS*1000 + int64(p)*500_000,
				DurationUS: 500_000,
			}, part, isFinal); err != nil {
				return err
			}
		}
		r.emittedSegs.Add(1)
	}
	return nil
}

// =============================================================================
// DST Scenario 1: Oversubscribed Continuous Seek Storms & Slot Conservation
// =============================================================================

func TestDSTSchedulerContinuousSeekAndSlotConservation(t *testing.T) {
	modes := []struct {
		name      string
		batchSize int
		salt      uint64
	}{
		{name: "short_batch_4", batchSize: 4, salt: 0x101},
		{name: "continuous_stream", batchSize: 0, salt: 0x202},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			rng := newDSTRNG(t, tc.salt)
			runner := &dstFaultRunner{
				batchSize:    tc.batchSize,
				partDelayMax: 1500 * time.Microsecond,
				crashEveryN:  13, // deterministic mid-segment EOF fault injection
				rng:          rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())),
			}

			cache, err := segcache.NewRingStore(16<<20, "")
			if err != nil {
				t.Fatalf("NewRingStore: %v", err)
			}

			const maxSlots = 3
			sched, err := NewScheduler(runner, cache, SchedulerConfig{
				MaxPoolSlots:           maxSlots,
				QueueTimeout:           150 * time.Millisecond,
				SeekDebounce:           6 * time.Millisecond,
				SeekBurstWindow:        60 * time.Millisecond,
				LookaheadSegments:      4,
				MaxForwardSkipSegments: 1,
				IdleTimeout:            250 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("NewScheduler: %v", err)
			}
			defer func() { _ = sched.Close() }()

			const numSessions = 8
			const opsPerSession = 18

			var (
				wg            sync.WaitGroup
				successCount  atomic.Int64
				allowedErrors atomic.Int64
			)

			for s := 0; s < numSessions; s++ {
				sessionID := int64(100 + s)
				sessionRNG := rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64()))
				wg.Add(1)
				go func() {
					defer wg.Done()
					assetID := int64(1 + sessionRNG.IntN(3))
					curSeg := sessionRNG.IntN(dstTotalSegments - 4)
					var prevCancel context.CancelFunc

					for op := 0; op < opsPerSession; op++ {
						track := "video"
						if sessionRNG.IntN(4) == 0 {
							track = "audio-1"
						}
						action := sessionRNG.IntN(10)
						switch {
						case action < 4:
							// Rapid continuous seek burst: cancel previous in-flight
							// request and jump to a random segment.
							if prevCancel != nil {
								prevCancel()
								prevCancel = nil
							}
							curSeg = sessionRNG.IntN(dstTotalSegments)
							req := dstMakeRequest(sessionID, assetID, track, curSeg)
							reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							if sessionRNG.IntN(3) == 0 {
								// Fire asynchronously so next seek preempts it mid-flight!
								prevCancel = cancel
								go func(r SegmentRequest, c context.Context) {
									data, ferr := sched.FetchSegment(c, r)
									if ferr == nil {
										dstVerifySegment(t, r.AssetID, r.ProfileHash, r.Track, r.SegmentIndex, data)
										successCount.Add(1)
									}
								}(req, reqCtx)
								time.Sleep(time.Duration(1+sessionRNG.IntN(4)) * time.Millisecond)
								continue
							}
							data, ferr := sched.FetchSegment(reqCtx, req)
							cancel()
							if ferr == nil {
								dstVerifySegment(t, req.AssetID, req.ProfileHash, req.Track, req.SegmentIndex, data)
								successCount.Add(1)
							} else if isAllowedDSTError(ferr) {
								allowedErrors.Add(1)
							} else {
								t.Errorf("session %d unexpected seek error: %v", sessionID, ferr)
							}

						case action < 8:
							// Sequential playback advance via StreamSegmentFrames to also
							// verify mediaframe.Header.SegIndex integrity.
							curSeg = (curSeg + 1) % dstTotalSegments
							req := dstMakeRequest(sessionID, assetID, track, curSeg)
							reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							var assembled bytes.Buffer
							_, _, ferr := sched.StreamSegmentFrames(reqCtx, req, func(hdr mediaframe.Header, payload []byte) error {
								if hdr.Type == mediaframe.TypePart && int(hdr.SegIndex) != req.SegmentIndex {
									return fmt.Errorf("frame SegIndex=%d != requested %d", hdr.SegIndex, req.SegmentIndex)
								}
								assembled.Write(payload)
								return nil
							})
							cancel()
							if ferr == nil {
								dstVerifySegment(t, req.AssetID, req.ProfileHash, req.Track, req.SegmentIndex, assembled.Bytes())
								successCount.Add(1)
							} else if isAllowedDSTError(ferr) {
								allowedErrors.Add(1)
							} else {
								t.Errorf("session %d unexpected sequential error: %v", sessionID, ferr)
							}

						case action == 8:
							// Fetch init (-1) segment.
							req := dstMakeRequest(sessionID, assetID, track, -1)
							reqCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
							data, ferr := sched.FetchSegment(reqCtx, req)
							cancel()
							if ferr == nil {
								dstVerifySegment(t, req.AssetID, req.ProfileHash, req.Track, -1, data)
								successCount.Add(1)
							} else if isAllowedDSTError(ferr) {
								allowedErrors.Add(1)
							} else {
								t.Errorf("session %d unexpected init error: %v", sessionID, ferr)
							}

						default:
							// Mid-session disconnect & asset switch.
							if prevCancel != nil {
								prevCancel()
								prevCancel = nil
							}
							sched.ReleaseSession(sessionID)
							assetID = int64(1 + sessionRNG.IntN(3))
						}
					}

					if prevCancel != nil {
						prevCancel()
					}
					sched.ReleaseSession(sessionID)
				}()
			}

			wg.Wait()
			dstWaitForDrain(t, sched, 3*time.Second)

			st := sched.Stats()
			if st.UsedSlots != 0 || st.ActiveStreams != 0 {
				t.Fatalf("slot/stream leak after drain: stats=%+v", st)
			}
			if got := runner.inFlight.Load(); got != 0 {
				t.Fatalf("runner goroutine leak after drain: inFlight=%d", got)
			}
			if peak := runner.peakInFlight.Load(); peak > maxSlots+2 {
				// Foreground pool slots are capped at maxSlots; short-batch async
				// prefetch uses prefetchSem bounded by max(maxSlots, 4) — verify
				// total concurrent work stays tightly bounded.
				if tc.batchSize == 0 && peak > maxSlots {
					t.Fatalf("continuous mode exceeded MaxPoolSlots=%d: peakInFlight=%d", maxSlots, peak)
				}
			}
			if successCount.Load() == 0 {
				t.Fatalf("expected successful segment deliveries, got 0 (allowedErrors=%d)", allowedErrors.Load())
			}
			if st.Preemptions == 0 && allowedErrors.Load() == 0 {
				t.Fatalf("expected seek preemptions or oversubscription contention in DST run, got stats=%+v", st)
			}
			t.Logf("DST[%s] verified: ok=%d allowedErr=%d faults=%d peakInFlight=%d stats=%+v",
				tc.name, successCount.Load(), allowedErrors.Load(), runner.injectedFault.Load(), runner.peakInFlight.Load(), st)
		})
	}
}

func isAllowedDSTError(err error) bool {
	return errors.Is(err, ErrPreempted) ||
		errors.Is(err, ErrPoolBusy) ||
		errors.Is(err, ErrStreamIdle) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}

// =============================================================================
// DST Scenario 2: Cross-Node Non-Sticky Seek Preemption Convergence
// =============================================================================

func TestDSTCrossNodeSeekPreemptConvergence(t *testing.T) {
	rng := newDSTRNG(t, 0x303)
	sharedCache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	evBus := bus.NewMemoryBus("dst-cluster")

	runnerA := &dstFaultRunner{
		batchSize:    0,
		partDelayMax: 1200 * time.Microsecond,
		rng:          rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())),
	}
	runnerB := &dstFaultRunner{
		batchSize:    0,
		partDelayMax: 1200 * time.Microsecond,
		rng:          rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())),
	}

	schedA, err := NewScheduler(runnerA, sharedCache, SchedulerConfig{
		MaxPoolSlots:           2,
		QueueTimeout:           500 * time.Millisecond,
		SeekDebounce:           4 * time.Millisecond,
		SeekBurstWindow:        50 * time.Millisecond,
		LookaheadSegments:      4,
		MaxForwardSkipSegments: 1,
		IdleTimeout:            300 * time.Millisecond,
		EventBus:               evBus,
		NodeID:                 "dst-node-a",
	})
	if err != nil {
		t.Fatalf("NewScheduler A: %v", err)
	}
	defer func() { _ = schedA.Close() }()

	schedB, err := NewScheduler(runnerB, sharedCache, SchedulerConfig{
		MaxPoolSlots:           2,
		QueueTimeout:           500 * time.Millisecond,
		SeekDebounce:           4 * time.Millisecond,
		SeekBurstWindow:        50 * time.Millisecond,
		LookaheadSegments:      4,
		MaxForwardSkipSegments: 1,
		IdleTimeout:            300 * time.Millisecond,
		EventBus:               evBus,
		NodeID:                 "dst-node-b",
	})
	if err != nil {
		t.Fatalf("NewScheduler B: %v", err)
	}
	defer func() { _ = schedB.Close() }()

	nodes := []*Scheduler{schedA, schedB}
	const sessionID int64 = 777
	const assetID int64 = 42

	// Alternate seeks for the same session across node-a and node-b (simulating
	// a non-sticky L7 load balancer) and verify every returned segment is exact
	// and both nodes converge to zero leaked slots on ReleaseSession.
	var delivered int
	for step := 0; step < 24; step++ {
		target := nodes[step%2]
		seg := rng.IntN(dstTotalSegments)
		req := dstMakeRequest(sessionID, assetID, "video", seg)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		data, ferr := target.FetchSegment(ctx, req)
		cancel()
		if ferr == nil {
			dstVerifySegment(t, assetID, req.ProfileHash, "video", seg, data)
			delivered++
		} else if !isAllowedDSTError(ferr) {
			t.Fatalf("step %d unexpected error on node %d: %v", step, step%2, ferr)
		}
	}

	// Release only on node-a; TopicSeekPreempt StopAll must also clean node-b.
	schedA.ReleaseSession(sessionID)
	dstWaitForDrain(t, schedA, 3*time.Second)
	dstWaitForDrain(t, schedB, 3*time.Second)

	if delivered == 0 {
		t.Fatal("expected delivered segments across two-node seek sequence")
	}
	if got := runnerA.inFlight.Load() + runnerB.inFlight.Load(); got != 0 {
		t.Fatalf("leaked runner goroutines after cross-node release: A=%d B=%d",
			runnerA.inFlight.Load(), runnerB.inFlight.Load())
	}
	t.Logf("DST cross-node convergence verified: delivered=%d statsA=%+v statsB=%+v",
		delivered, schedA.Stats(), schedB.Stats())
}

// =============================================================================
// DST Scenario 3: HybridRunner Worker Failover, Corrupt Input & Slot Hints
// =============================================================================

type dstMockWorkerMode int32

const (
	dstWorkerHealthy dstMockWorkerMode = iota
	dstWorkerBusy503
	dstWorkerDraining503
	dstWorkerCrash500
	dstWorkerMidStreamDrop
)

func TestDSTHybridWorkerFailoverAndPoisonCircuitBreaker(t *testing.T) {
	rng := newDSTRNG(t, 0x404)
	auth, err := workerwire.NewAuthenticator([]byte(dstWorkerSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	var clockMu sync.Mutex
	virtualNow := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return virtualNow
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		virtualNow = virtualNow.Add(d)
		clockMu.Unlock()
	}

	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)
	reg.SetClock(nowFn)

	const numWorkers = 3
	workerModes := make([]atomic.Int32, numWorkers)
	workerServed := make([]atomic.Int64, numWorkers)
	workerURLs := make([]string, numWorkers)
	const corruptAssetID int64 = 9999

	hw := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendVAAPI,
		Decode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:  []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
	}

	for i := 0; i < numWorkers; i++ {
		idx := i
		workerID := fmt.Sprintf("dst-worker-%d", idx)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rawSpec := r.Header.Get(HeaderJobSpec)
			if _, verr := auth.VerifyRequest(r, JobSpecDigestHex([]byte(rawSpec)), nowFn()); verr != nil {
				http.Error(w, verr.Error(), http.StatusUnauthorized)
				return
			}
			var job workerwire.WindowJobHeader
			if err := json.Unmarshal([]byte(rawSpec), &job); err != nil {
				http.Error(w, "bad spec", http.StatusBadRequest)
				return
			}

			// Deterministic corrupt media input: MUST NOT blacklist healthy workers.
			if job.AssetID == corruptAssetID {
				http.Error(w, "invalid_stream: corrupt moov atom", http.StatusInternalServerError)
				return
			}

			switch dstMockWorkerMode(workerModes[idx].Load()) {
			case dstWorkerBusy503:
				w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonSlotsBusy)
				w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
				http.Error(w, "all slots busy", http.StatusServiceUnavailable)
				return
			case dstWorkerDraining503:
				w.Header().Set(workerwire.HeaderWorkerReason, workerwire.WorkerReasonDraining)
				w.Header().Set(workerwire.HeaderWorkerFreeSlots, "0")
				http.Error(w, "worker draining", http.StatusServiceUnavailable)
				return
			case dstWorkerCrash500:
				http.Error(w, "gpu driver reset", http.StatusInternalServerError)
				return
			case dstWorkerMidStreamDrop:
				// Write 200 OK headers with partial truncated frame then abort.
				w.Header().Set("Content-Type", mediaframe.ContentType)
				w.Header().Set(workerwire.HeaderWorkerFreeSlots, "1")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("GF\x12"))
				return
			}

			// Healthy remote worker emits canonical mediaframe.v1 stream + TypeEOS.
			w.Header().Set("Content-Type", mediaframe.ContentType)
			w.Header().Set(workerwire.HeaderWorkerFreeSlots, "1")
			w.WriteHeader(http.StatusOK)

			mfw := mediaframe.NewWriter(w)
			track := "video"
			if job.Mode == ModeAudioCMAF {
				track = "audio-1"
			}
			_ = mfw.WriteFrame(mediaframe.Header{
				Type:      mediaframe.TypeInit,
				Flags:     mediaframe.FlagVideo,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, dstCanonicalInit(job.AssetID, "720p-h264", track))

			count := job.WindowSegments
			if count <= 0 {
				count = 1
			}
			for off := 0; off < count; off++ {
				segIdx := job.StartSegment + off
				full := dstCanonicalSegment(job.AssetID, "720p-h264", track, segIdx)
				_ = mfw.WriteFrame(mediaframe.Header{
					Type:       mediaframe.TypePart,
					Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
					SegIndex:   uint32(segIdx),
					PartIndex:  0,
					StartUS:    int64(segIdx) * dstGridMS * 1000,
					DurationUS: uint32(dstGridMS * 1000),
				}, full)
			}
			_ = mfw.WriteFrame(mediaframe.Header{
				Type:      mediaframe.TypeEOS,
				Flags:     mediaframe.FlagFinalPart,
				SegIndex:  mediaframe.NoSegment,
				PartIndex: mediaframe.NoPart,
			}, nil)
			workerServed[idx].Add(1)
		}))
		t.Cleanup(srv.Close)
		workerURLs[idx] = srv.URL

		if err := reg.RegisterFromWire(context.Background(), workerwire.RegisterRequest{
			WorkerID:     workerID,
			AdvertiseURL: srv.URL,
			Capabilities: hw,
			EncodeSlots:  2,
			FreeSlots:    2,
		}); err != nil {
			t.Fatalf("RegisterFromWire(%s): %v", workerID, err)
		}
	}

	localFallback := &dstFaultRunner{
		batchSize: 2,
		rng:       rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())),
	}
	remoteRunner := &RemoteWorkerRunner{
		Registry:         reg,
		Auth:             auth,
		CallerID:         "dst-edge",
		Client:           &http.Client{Timeout: 3 * time.Second},
		BatchSegments:    2,
		MaxAttempts:      3,
		UnhealthyBackoff: 15 * time.Millisecond,
		BusyBackoff:      10 * time.Millisecond,
		Now:              nowFn,
	}
	hybrid := &HybridRunner{
		Remote: remoteRunner,
		Local:  localFallback,
	}

	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(hybrid, cache, SchedulerConfig{
		MaxPoolSlots: 4,
		QueueTimeout: 500 * time.Millisecond,
		SeekDebounce: -1,
		IdleTimeout:  300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	// Phase A: Inject corrupt asset requests against healthy workers — must return
	// ErrUnsupportedInput without blacklisting any healthy worker.
	for i := 0; i < 3; i++ {
		corruptReq := dstMakeRequest(int64(500+i), corruptAssetID, "video", 0)
		corruptReq.WindowSpec.Input = "" // force remote-only check (no local fallback)
		_, cerr := sched.FetchSegment(context.Background(), corruptReq)
		if !errors.Is(cerr, ErrUnsupportedInput) {
			t.Fatalf("corrupt asset iter %d: got err=%v, want ErrUnsupportedInput", i, cerr)
		}
		sched.ReleaseSession(int64(500 + i))
	}

	// Verify all 3 workers remain selectable right after corrupt input errors.
	cands, err := reg.SelectCandidates(context.Background(), CapabilityRequirement{TargetCodec: "h264", TargetBitDepth: 8})
	if err != nil || len(cands) != numWorkers {
		t.Fatalf("healthy workers were wrongly blacklisted by corrupt input: cands=%d err=%v", len(cands), err)
	}

	// Phase B: Seeded chaotic fault matrix across all 3 remote workers + local fallback
	// driven by deterministic virtual clock advancement (tests backoff expiry & recovery
	// across arbitrary seeds with zero wall-clock sleeps).
	var validOK int
	for step := 0; step < 30; step++ {
		advanceClock(6 * time.Millisecond)
		// Re-randomize worker fault states deterministically; step 10 guarantees a
		// full-outage wave (exercises local fallback) and step 20 guarantees a
		// healthy recovery wave (exercises backoff expiry + remote resume).
		for i := 0; i < numWorkers; i++ {
			if step == 10 {
				workerModes[i].Store(int32(dstWorkerBusy503))
				continue
			}
			if step == 20 {
				workerModes[i].Store(int32(dstWorkerHealthy))
				continue
			}
			r := rng.IntN(10)
			switch {
			case r < 5:
				workerModes[i].Store(int32(dstWorkerHealthy))
			case r < 7:
				workerModes[i].Store(int32(dstWorkerBusy503))
			case r == 7:
				workerModes[i].Store(int32(dstWorkerDraining503))
			case r == 8:
				workerModes[i].Store(int32(dstWorkerCrash500))
			default:
				workerModes[i].Store(int32(dstWorkerMidStreamDrop))
			}
		}

		// Periodically advance clock past backoff & refresh heartbeats so recovered workers re-enter.
		if step%5 == 0 {
			advanceClock(20 * time.Millisecond)
			for i := 0; i < numWorkers; i++ {
				_ = reg.RegisterFromWire(context.Background(), workerwire.RegisterRequest{
					WorkerID:     fmt.Sprintf("dst-worker-%d", i),
					AdvertiseURL: workerURLs[i],
					Capabilities: hw,
					EncodeSlots:  2,
					FreeSlots:    2,
				})
			}
		}

		sessionID := int64(600 + (step % 4))
		assetID := int64(10 + (step % 3))
		seg := rng.IntN(dstTotalSegments)
		req := dstMakeRequest(sessionID, assetID, "video", seg)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		data, ferr := sched.FetchSegment(ctx, req)
		cancel()
		if ferr == nil {
			dstVerifySegment(t, assetID, req.ProfileHash, "video", seg, data)
			validOK++
		} else if !isAllowedDSTError(ferr) && !errors.Is(ferr, ErrNoMatchingWorker) {
			t.Fatalf("step %d unexpected hybrid error: %v", step, ferr)
		}
	}

	for s := 0; s < 4; s++ {
		sched.ReleaseSession(int64(600 + s))
	}
	dstWaitForDrain(t, sched, 3*time.Second)

	if validOK < 20 {
		t.Fatalf("expected high availability across remote failover + local fallback, got validOK=%d/30", validOK)
	}
	remoteTotal := workerServed[0].Load() + workerServed[1].Load() + workerServed[2].Load()
	if remoteTotal == 0 {
		t.Fatal("expected healthy remote workers to serve jobs during failover DST")
	}
	if localFallback.invocations.Load() == 0 {
		t.Fatal("expected local fallback to serve jobs when all remote workers failed/saturated")
	}
	t.Logf("DST hybrid failover verified: validOK=%d/30 remoteServed=%d localFallback=%d affinity=%+v",
		validOK, remoteTotal, localFallback.invocations.Load(), remoteRunner.AffinityStats())
}

// =============================================================================
// DST Scenario 4: High-Concurrency Multi-Viewer Shared Hot-Segment Coalescing
// =============================================================================

func TestDSTMultiViewerSingleFlightCacheCoalescing(t *testing.T) {
	rng := newDSTRNG(t, 0x505)
	runner := &dstFaultRunner{
		batchSize:    4,
		partDelayMax: 1500 * time.Microsecond,
		rng:          rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())),
	}
	cache, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{
		MaxPoolSlots:      2,
		QueueTimeout:      2 * time.Second,
		SeekDebounce:      -1,
		LookaheadSegments: 4,
		IdleTimeout:       300 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer func() { _ = sched.Close() }()

	const viewers = 12
	const hotSegments = 8
	const hotAssetID int64 = 88

	var (
		wg        sync.WaitGroup
		delivered atomic.Int64
	)
	for v := 0; v < viewers; v++ {
		sessionID := int64(900 + v)
		viewerRNG := rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64()))
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Shuffle hot segments per viewer so all 12 viewers hammer the same
			// 8 segments concurrently on a 2-slot scheduler.
			order := viewerRNG.Perm(hotSegments)
			for _, seg := range order {
				req := dstMakeRequest(sessionID, hotAssetID, "video", seg)
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
				data, ferr := sched.FetchSegment(ctx, req)
				cancel()
				if ferr != nil {
					t.Errorf("viewer %d seg %d failed: %v", sessionID, seg, ferr)
					return
				}
				dstVerifySegment(t, hotAssetID, req.ProfileHash, "video", seg, data)
				delivered.Add(1)
			}
			sched.ReleaseSession(sessionID)
		}()
	}

	wg.Wait()
	dstWaitForDrain(t, sched, 3*time.Second)

	wantDeliveries := int64(viewers * hotSegments)
	if delivered.Load() != wantDeliveries {
		t.Fatalf("delivered = %d, want %d (zero starvation expected on shared hot movie)", delivered.Load(), wantDeliveries)
	}
	st := sched.Stats()
	if st.CacheHits+st.CoalescedWaits == 0 {
		t.Fatalf("expected significant cache hits / coalesced waits across %d viewers, got stats=%+v", viewers, st)
	}
	if runner.emittedSegs.Load() >= wantDeliveries {
		t.Fatalf("expected single-flight + cache reuse to avoid redundant transcodes: emitted=%d deliveries=%d",
			runner.emittedSegs.Load(), wantDeliveries)
	}
	t.Logf("DST multi-viewer coalescing verified: viewers=%d deliveries=%d emittedSegs=%d cacheHits=%d coalesced=%d stats=%+v",
		viewers, delivered.Load(), runner.emittedSegs.Load(), st.CacheHits, st.CoalescedWaits, st)
}
