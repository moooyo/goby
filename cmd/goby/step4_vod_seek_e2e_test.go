package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type step4LatStats struct {
	count int
	mean  float64
	p50   float64
	p95   float64
	p99   float64
	max   float64
}

func summarizeStep4MS(vals []float64) step4LatStats {
	if len(vals) == 0 {
		return step4LatStats{}
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	var sum float64
	for _, v := range cp {
		sum += v
	}
	pct := func(p int) float64 {
		idx := (len(cp) - 1) * p / 100
		return cp[idx]
	}
	return step4LatStats{
		count: len(cp),
		mean:  sum / float64(len(cp)),
		p50:   pct(50),
		p95:   pct(95),
		p99:   pct(99),
		max:   cp[len(cp)-1],
	}
}

func readStep4HelperRSSMB(helperBin string) float64 {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0
	}
	base := filepath.Base(helperBin)
	var totalKB float64
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join("/proc", e.Name(), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != base {
			continue
		}
		status, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(status), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					if kb, err := strconv.ParseFloat(fields[1], 64); err == nil {
						totalKB += kb
					}
				}
			}
		}
	}
	return totalKB / 1024.0
}

// verifyStep4CMAFSegment verifies that a CMAF segment contains valid moof+mdat
// boxes and that its first video track tfdt aligns with expectedStartMS (90kHz).
func verifyStep4CMAFSegment(data []byte, expectedStartMS int64) error {
	if len(data) < 64 || !bytes.Contains(data, []byte("moof")) || !bytes.Contains(data, []byte("mdat")) {
		return fmt.Errorf("missing moof/mdat in segment (%d bytes)", len(data))
	}
	idx := bytes.Index(data, []byte("tfdt"))
	if idx < 4 || idx+16 > len(data) {
		return fmt.Errorf("missing tfdt box")
	}
	version := data[idx+4]
	var baseDecode uint64
	if version == 1 && idx+16 <= len(data) {
		baseDecode = binary.BigEndian.Uint64(data[idx+8 : idx+16])
	} else if version == 0 && idx+12 <= len(data) {
		baseDecode = uint64(binary.BigEndian.Uint32(data[idx+8 : idx+12]))
	} else {
		return fmt.Errorf("invalid tfdt version %d", version)
	}
	gotMS := int64(baseDecode / 90)
	diff := gotMS - expectedStartMS
	if diff < 0 {
		diff = -diff
	}
	if diff > 250 {
		return fmt.Errorf("tfdt mismatch: got %dms (raw=%d), want ~%dms", gotMS, baseDecode, expectedStartMS)
	}
	return nil
}

func measureStep4StreamSegment(
	ctx context.Context,
	sched *compute.Scheduler,
	req compute.SegmentRequest,
	verifyTFDT bool,
) (ttfcMS, ttcsMS float64, totalBytes, chunks int, err error) {
	t0 := time.Now()
	first := true
	var buf bytes.Buffer
	_, _, err = sched.StreamSegment(ctx, req, func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		if first {
			ttfcMS = float64(time.Since(t0).Microseconds()) / 1000.0
			first = false
		}
		chunks++
		totalBytes += len(chunk)
		if verifyTFDT {
			buf.Write(chunk)
		}
		return nil
	})
	ttcsMS = float64(time.Since(t0).Microseconds()) / 1000.0
	if err == nil && verifyTFDT && req.SegmentIndex >= 0 && req.Mode == compute.ModeWindowCMAF {
		if verr := verifyStep4CMAFSegment(buf.Bytes(), int64(req.SegmentIndex)*req.GridDurationMS); verr != nil {
			return ttfcMS, ttcsMS, totalBytes, chunks, verr
		}
	}
	return ttfcMS, ttcsMS, totalBytes, chunks, err
}

// TestStep4RustStatefulVODAndSeekE2E is a reusable end-to-end verification and
// latency benchmark for the Step 4 resident Rust StreamSession engine,
// session-pinned LRU gpupool, 250ms fast first chunk, and adaptive seek debounce.
//
// Set GOBY_GPU_HELPER_BIN (path to compiled goby-gpu-helper) and
// GOBY_STEP4_FIXTURES (local directory containing synthetic 60s fixtures:
// h264_1080p_60s.mp4, hevc10_1080p_60s.mp4, av1_720p_60s.mp4, h264_1080p_60s.mkv)
// to execute against the real Rust libav engine with zero CLI ffmpeg.
func TestStep4RustStatefulVODAndSeekE2E(t *testing.T) {
	helperBin := strings.TrimSpace(os.Getenv("GOBY_GPU_HELPER_BIN"))
	fixDir := strings.TrimSpace(os.Getenv("GOBY_STEP4_FIXTURES"))
	if helperBin == "" || fixDir == "" {
		t.Skip("set GOBY_GPU_HELPER_BIN and GOBY_STEP4_FIXTURES to run Step 4 Rust stateful VOD/seek E2E benchmark")
	}

	ctx := context.Background()
	hw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}

	makeStack := func(poolSize int, debounce time.Duration) (*gpupool.Pool, *compute.Scheduler, func()) {
		t.Helper()
		pool := gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			Lane:             helperwire.LaneInteractive,
			PoolSize:         poolSize,
			MaxJobsPerHelper: 256,
			Hardware:         hw,
		})
		if err := pool.Start(ctx); err != nil {
			t.Fatalf("pool.Start: %v", err)
		}
		runner := &compute.HelperPoolRunner{
			Pool:     pool,
			Hardware: hw,
		}
		cache, err := segcache.NewRingStore(128<<20, "")
		if err != nil {
			_ = pool.Close(ctx)
			t.Fatalf("segcache: %v", err)
		}
		sched, err := compute.NewScheduler(runner, cache, compute.SchedulerConfig{
			MaxPoolSlots:      poolSize,
			SeekDebounce:      debounce,
			LookaheadSegments: 4,
			IdleTimeout:       15 * time.Second,
		})
		if err != nil {
			_ = pool.Close(ctx)
			t.Fatalf("NewScheduler: %v", err)
		}
		return pool, sched, func() {
			sched.Close()
			_ = pool.Close(ctx)
		}
	}

	type fixtureCase struct {
		name     string
		file     string
		mode     string
		srcCodec string
		srcDepth int
		targetW  int
		targetH  int
		bitrate  int64
		duration int64
	}
	cases := []fixtureCase{
		{"H264_1080p_MP4->720p_H264", "h264_1080p_60s.mp4", compute.ModeWindowCMAF, "h264", 8, 1280, 720, 3_000_000, 60000},
		{"HEVC10_1080p_MP4->720p_H264", "hevc10_1080p_60s.mp4", compute.ModeWindowCMAF, "hevc", 10, 1280, 720, 3_000_000, 60000},
		{"AV1_720p_MP4->720p_H264", "av1_720p_60s.mp4", compute.ModeWindowCMAF, "av1", 8, 1280, 720, 2_500_000, 60000},
		{"H264_1080p_MKV->720p_H264", "h264_1080p_60s.mkv", compute.ModeWindowCMAF, "h264", 8, 1280, 720, 3_000_000, 60000},
		{"H264_1080p_MP4->Audio_Opus", "h264_1080p_60s.mp4", compute.ModeAudioCMAF, "h264", 8, 0, 0, 0, 60000},
	}

	buildReq := func(cc fixtureCase, sessionID, assetID int64, segIdx int) compute.SegmentRequest {
		inputPath := filepath.Join(fixDir, cc.file)
		req := compute.SegmentRequest{
			SessionID:       sessionID,
			AssetID:         assetID,
			MediaRevision:   1,
			ProfileHash:     "step4-" + cc.name,
			Track:           "muxed",
			SegmentIndex:    segIdx,
			GridDurationMS:  4000,
			TotalDurationMS: cc.duration,
			Mode:            cc.mode,
		}
		if cc.mode == compute.ModeWindowCMAF {
			req.WindowSpec = &ffmpeg.WindowTranscodeSpec{
				Input:            inputPath,
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				GridDurationMS:   4000,
				ChunkDurationMS:  500,
				VideoCodec:       "h264",
				TargetWidth:      cc.targetW,
				TargetHeight:     cc.targetH,
				VideoBitrateBPS:  cc.bitrate,
				TargetBitDepth:   8,
				AudioCodec:       "aac",
				AudioChannels:    2,
				AudioBitrateBPS:  128_000,
				SourceCodec:      cc.srcCodec,
				SourceBitDepth:   cc.srcDepth,
				Threads:          2,
			}
		} else {
			req.Track = "audio-1"
			req.AudioSpec = &ffmpeg.AudioTranscodeSpec{
				Input:             inputPath,
				AudioStreamIndex:  1,
				SegmentDurationMS: 4000,
				AudioCodec:        "opus",
				Channels:          2,
				BitrateBPS:        128_000,
			}
		}
		return req
	}

	// A. Cold-start VOD TTFS (3 trials per codec/container).
	t.Log("=== A. COLD-START VOD TTFS ===")
	for idx, cc := range cases {
		if _, err := os.Stat(filepath.Join(fixDir, cc.file)); err != nil {
			t.Fatalf("missing fixture %s: %v", cc.file, err)
		}
		var initLat, seg0TTFC, seg0TTCS []float64
		var seg0Chunks int
		for trial := 0; trial < 3; trial++ {
			_, sched, done := makeStack(2, -1)
			assetID := int64(100 + idx*10 + trial)
			sessID := int64(1000 + idx*10 + trial)

			tInit := time.Now()
			if _, err := sched.FetchSegment(ctx, buildReq(cc, sessID, assetID, -1)); err != nil {
				done()
				t.Fatalf("cold %s init.mp4: %v", cc.name, err)
			}
			initMS := float64(time.Since(tInit).Microseconds()) / 1000.0
			initLat = append(initLat, initMS)

			ttfc, ttcs, _, ch, err := measureStep4StreamSegment(ctx, sched, buildReq(cc, sessID, assetID, 0), true)
			if err != nil {
				done()
				t.Fatalf("cold %s seg0: %v", cc.name, err)
			}
			seg0TTFC = append(seg0TTFC, initMS+ttfc)
			seg0TTCS = append(seg0TTCS, initMS+ttcs)
			seg0Chunks = ch
			done()
		}
		si := summarizeStep4MS(initLat)
		sf := summarizeStep4MS(seg0TTFC)
		sc := summarizeStep4MS(seg0TTCS)
		t.Logf("COLD %-28s init_p50=%6.1fms  TTFC_p50=%6.1fms (mean=%6.1fms)  TTCS_p50=%6.1fms (mean=%6.1fms)  chunks=%d",
			cc.name, si.p50, sf.p50, sf.mean, sc.p50, sc.mean, seg0Chunks)
	}

	// B. Single-session continuous random seek (14 uncached jumps, production default adaptive debounce & 0ms).
	t.Log("=== B. SINGLE-SESSION CONTINUOUS RANDOM SEEK (14 uncached jumps + TFDT verified) ===")
	uniqueSeeks := []int{10, 2, 13, 5, 11, 3, 14, 6, 12, 4, 9, 1, 8, 7}
	for _, cc := range cases[:2] {
		for _, deb := range []time.Duration{0, -1} {
			debLabel := "adaptive_prod(30ms)"
			if deb < 0 {
				debLabel = "debounce=0ms(engine)"
			}
			pool, sched, done := makeStack(1, deb)
			if _, err := sched.FetchSegment(ctx, buildReq(cc, 42, 42, -1)); err != nil {
				done()
				t.Fatalf("prime init %s: %v", cc.name, err)
			}
			if _, _, _, _, err := measureStep4StreamSegment(ctx, sched, buildReq(cc, 42, 42, 0), true); err != nil {
				done()
				t.Fatalf("prime seg0 %s: %v", cc.name, err)
			}

			rssBefore := readStep4HelperRSSMB(helperBin)
			var ttfcVals, ttcsVals []float64
			for _, targetSeg := range uniqueSeeks {
				ttfc, ttcs, _, _, err := measureStep4StreamSegment(ctx, sched, buildReq(cc, 42, 42, targetSeg), true)
				if err != nil {
					done()
					t.Fatalf("seek %s seg=%d: %v", cc.name, targetSeg, err)
				}
				ttfcVals = append(ttfcVals, ttfc)
				ttcsVals = append(ttcsVals, ttcs)
			}
			rssAfter := readStep4HelperRSSMB(helperBin)
			st := pool.Stats()
			if st.SessionHits != int64(len(uniqueSeeks)) {
				done()
				t.Fatalf("%s (%s): expected SessionHits=%d, got %d (misses=%d)",
					cc.name, debLabel, len(uniqueSeeks), st.SessionHits, st.SessionMisses)
			}
			sf := summarizeStep4MS(ttfcVals)
			sc := summarizeStep4MS(ttcsVals)
			t.Logf("SEEK %-28s %-21s TTFC p50=%6.1fms p95=%6.1fms max=%6.1fms mean=%6.1fms | TTCS p50=%6.1fms p95=%6.1fms | hits=%d/%d rss=%.1f->%.1fMiB",
				cc.name, debLabel, sf.p50, sf.p95, sf.max, sf.mean, sc.p50, sc.p95, st.SessionHits, st.SessionHits+st.SessionMisses, rssBefore, rssAfter)
			done()
		}
	}

	// C. Concurrent 4-session continuous seek (4 sessions x 10 uncached seeks, pool=4).
	t.Log("=== C. CONCURRENT 4-SESSION CONTINUOUS SEEK (4x10 uncached jumps + TFDT verified) ===")
	for _, deb := range []time.Duration{0, -1} {
		debLabel := "adaptive_prod(30ms)"
		if deb < 0 {
			debLabel = "debounce=0ms(engine)"
		}
		pool, sched, done := makeStack(4, deb)
		cc := cases[0]
		for s := 0; s < 4; s++ {
			if _, err := sched.FetchSegment(ctx, buildReq(cc, int64(500+s), int64(500+s), -1)); err != nil {
				done()
				t.Fatalf("conc prime %d: %v", s, err)
			}
		}
		rssBefore := readStep4HelperRSSMB(helperBin)
		var mu sync.Mutex
		var ttfcAll, ttcsAll []float64
		var errCnt atomic.Int64
		var wg sync.WaitGroup
		perSessSeeks := [][]int{
			{10, 2, 13, 5, 11, 3, 14, 6, 12, 4},
			{12, 4, 9, 1, 14, 6, 11, 2, 13, 5},
			{13, 5, 11, 3, 10, 2, 14, 7, 12, 4},
			{14, 6, 12, 4, 13, 2, 10, 5, 11, 3},
		}
		for s := 0; s < 4; s++ {
			wg.Add(1)
			go func(sid int) {
				defer wg.Done()
				for _, seg := range perSessSeeks[sid] {
					ttfc, ttcs, _, _, err := measureStep4StreamSegment(ctx, sched, buildReq(cc, int64(500+sid), int64(500+sid), seg), true)
					if err != nil {
						errCnt.Add(1)
						t.Errorf("conc sid=%d seg=%d err=%v", sid, seg, err)
						continue
					}
					mu.Lock()
					ttfcAll = append(ttfcAll, ttfc)
					ttcsAll = append(ttcsAll, ttcs)
					mu.Unlock()
				}
			}(s)
		}
		wg.Wait()
		rssAfter := readStep4HelperRSSMB(helperBin)
		st := pool.Stats()
		if errCnt.Load() != 0 {
			done()
			t.Fatalf("CONC_4x10 (%s) had %d errors", debLabel, errCnt.Load())
		}
		if st.SessionHits < 36 {
			done()
			t.Fatalf("CONC_4x10 (%s) expected >=36/40 SessionHits, got %d (misses=%d)", debLabel, st.SessionHits, st.SessionMisses)
		}
		sf := summarizeStep4MS(ttfcAll)
		sc := summarizeStep4MS(ttcsAll)
		t.Logf("CONC_4x10 %-21s TTFC p50=%6.1fms p95=%6.1fms max=%6.1fms | TTCS p50=%6.1fms p95=%6.1fms | errs=0 hits=%d/%d rss=%.1f->%.1fMiB",
			debLabel, sf.p50, sf.p95, sf.max, sc.p50, sc.p95, st.SessionHits, st.SessionHits+st.SessionMisses, rssBefore, rssAfter)
		done()
	}

	// D. Direct Rust helper in-place seek anatomy (continuous cancel-seek, 250ms first chunk).
	t.Log("=== D. DIRECT HELPER IN-PLACE SEEK ANATOMY (250ms first chunk) ===")
	pool := gpupool.New(gpupool.Config{
		HelperBin:        helperBin,
		Lane:             helperwire.LaneInteractive,
		PoolSize:         1,
		MaxJobsPerHelper: 64,
		Hardware:         hw,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("anatomy pool.Start: %v", err)
	}
	defer pool.Close(ctx)

	runDirect := func(label string, startMS int64, streamKey string) {
		startSeg := int(startMS / 4000)
		p := helperwire.JobStartPayload{
			JobID:            label,
			StreamKey:        streamKey,
			Mode:             "window_cmaf",
			InputMode:        "local_file",
			InputURL:         filepath.Join(fixDir, "h264_1080p_60s.mp4"),
			StartMS:          startMS,
			StartSegment:     startSeg,
			DurationMS:       0,
			GridDurationMS:   4000,
			ChunkDurationMS:  500,
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			TargetWidth:      1280,
			TargetHeight:     720,
			VideoBitrateBPS:  3_000_000,
			TargetBitDepth:   8,
			AudioChannels:    2,
			AudioBitrateBPS:  128_000,
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			DecodeBackend:    "software",
			FilterBackend:    "software",
			EncodeBackend:    "software",
			Threads:          2,
		}
		t0 := time.Now()
		var initMS, firstMoofMS float64
		var firstBytes int
		jobCtx, cancelJob := context.WithCancel(ctx)
		defer cancelJob()
		err := pool.RunJob(jobCtx, p, nil, func(r io.Reader) (bool, error) {
			fr := mediaframe.NewReader(r)
			var gotInit bool
			for {
				f, ferr := fr.ReadFrame()
				if ferr != nil {
					if errors.Is(ferr, io.EOF) {
						return false, fmt.Errorf("unexpected EOF before first CMAF part (gotInit=%v)", gotInit)
					}
					return false, ferr
				}
				switch f.Header.Type {
				case mediaframe.TypeHeartbeat, mediaframe.TypeSegDone:
					continue
				case mediaframe.TypeInit:
					gotInit = true
					initMS = float64(time.Since(t0).Microseconds()) / 1000.0
				case mediaframe.TypePart:
					firstMoofMS = float64(time.Since(t0).Microseconds()) / 1000.0
					firstBytes = len(f.Payload)
					if verr := verifyStep4CMAFSegment(f.Payload, startMS); verr != nil {
						return true, verr
					}
					cancelJob()
					return true, nil
				case mediaframe.TypeError:
					return false, fmt.Errorf("helper mediaframe error: %s", string(f.Payload))
				case mediaframe.TypeEOS:
					return false, fmt.Errorf("unexpected EOS before first CMAF part (gotInit=%v)", gotInit)
				}
			}
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("direct %s: %v", label, err)
		}
		t.Logf("ANATOMY %-24s init_mp4=%6.1fms  first_250ms_chunk=%6.1fms  chunk_bytes=%d",
			label, initMS, firstMoofMS, firstBytes)
	}
	runDirect("1_cold_open@0s", 0, "anatomy-m3-1")
	runDirect("2_inplace_seek@20s", 20000, "anatomy-m3-1")
	runDirect("3_inplace_seek@36s", 36000, "anatomy-m3-1")
	runDirect("4_inplace_seek@8s", 8000, "anatomy-m3-1")
	runDirect("5_inplace_seek@0s", 0, "anatomy-m3-1")
}
