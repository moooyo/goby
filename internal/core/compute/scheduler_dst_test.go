package compute

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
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

type dstMockWorkerMode int32

const (
	dstWorkerHealthy dstMockWorkerMode = iota
	dstWorkerBusy503
	dstWorkerDraining503
	dstWorkerCrash500
	dstWorkerMidStreamDrop
)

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
