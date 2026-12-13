package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func TestBuildHelperPayloadDefaultsToMediaFrameV1(t *testing.T) {
	winPayload, _, _, err := BuildHelperPayload(HelperPayloadInput{
		JobID:        "j1",
		Mode:         ModeWindowCMAF,
		InputMode:    "local_file",
		StartSegment: 3,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:        "/tmp/movie.mkv",
			VideoCodec:   "h264",
			TargetWidth:  1920,
			TargetHeight: 1080,
		},
	}, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(window): %v", err)
	}
	if winPayload.OutputFraming != helperwire.FramingMediaFrameV1 || winPayload.StartSegment != 3 {
		t.Fatalf("window payload = %+v", winPayload)
	}

	audSchedulePayload, _, _, err := BuildHelperPayload(HelperPayloadInput{
		JobID:            "j2",
		Mode:             ModeAudioCMAF,
		InputMode:        "local_file",
		StartSegment:     10,
		UseAudioSchedule: true,
		AudioSchedule: []cmaf.SegmentSpec{
			{StartMS: 40_000, EndMS: 43_200},
			{StartMS: 43_200, EndMS: 47_900},
		},
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			Input:      "/tmp/movie.mkv",
			AudioCodec: "aac",
		},
	}, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware})
	if err != nil {
		t.Fatalf("BuildHelperPayload(audio schedule): %v", err)
	}
	if audSchedulePayload.OutputFraming != helperwire.FramingMediaFrameV1 {
		t.Fatalf("audio schedule OutputFraming = %q, want %q", audSchedulePayload.OutputFraming, helperwire.FramingMediaFrameV1)
	}
	if audSchedulePayload.StartSegment != 10 || len(audSchedulePayload.SegmentSchedule) != 2 || audSchedulePayload.SegmentSchedule[1].EndMS != 47_900 {
		t.Fatalf("audio schedule fields = startSeg:%d schedule:%+v", audSchedulePayload.StartSegment, audSchedulePayload.SegmentSchedule)
	}
}

func TestConsumeHelperOutputMediaFrameChunkedAndCoalesced(t *testing.T) {
	buildStream := func() *bytes.Buffer {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeHeartbeat, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 0, StartUS: 20_000_000, DurationUS: 250_000}, []byte("S5P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: 1, StartUS: 20_250_000, DurationUS: 500_000}, []byte("S5P1"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagVideo, StreamEpoch: 3, SegIndex: 6, PartIndex: 0, StartUS: 24_000_000, DurationUS: 4_000_000}, []byte("S6P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, StreamEpoch: 3, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
		return &buf
	}

	type emitted struct {
		idx   int
		data  string
		final bool
	}

	// 1. Chunked mode: progressive parts emitted individually, stopping at MaxSegments=1.
	var gotChunked []emitted
	reached, err := ConsumeMediaFrameStream(buildStream(), MediaFrameConsumeOptions{Chunked: true, MaxSegments: 1}, func(segIndex int, data []byte, isFinal bool) error {
		gotChunked = append(gotChunked, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeMediaFrameStream(chunked): %v", err)
	}
	if !reached {
		t.Fatal("expected windowReached=true when MaxSegments=1")
	}
	if len(gotChunked) != 3 || gotChunked[0].idx != -1 || gotChunked[0].data != "INIT" || gotChunked[1].idx != 5 || gotChunked[1].final || gotChunked[2].idx != 5 || !gotChunked[2].final {
		t.Fatalf("unexpected chunked emissions: %+v", gotChunked)
	}

	// 2. Non-chunked mode: parts of segment 5 coalesced into one complete segment.
	var gotCoalesced []emitted
	reached, err = ConsumeMediaFrameStream(buildStream(), MediaFrameConsumeOptions{Chunked: false}, func(segIndex int, data []byte, isFinal bool) error {
		gotCoalesced = append(gotCoalesced, emitted{idx: segIndex, data: string(data), final: isFinal})
		return nil
	})
	if err != nil {
		t.Fatalf("ConsumeMediaFrameStream(coalesced): %v", err)
	}
	if reached {
		t.Fatal("expected windowReached=false when MaxSegments=0")
	}
	if len(gotCoalesced) != 3 || gotCoalesced[1].idx != 5 || gotCoalesced[1].data != "S5P0S5P1" || !gotCoalesced[1].final || gotCoalesced[2].idx != 6 || gotCoalesced[2].data != "S6P0" {
		t.Fatalf("unexpected coalesced emissions: %+v", gotCoalesced)
	}

	// 3. TypeError frame surfaces structured remote error.
	var errBuf bytes.Buffer
	ew := mediaframe.NewWriter(&errBuf)
	_ = ew.WriteError(3, mediaframe.ErrorPayload{Code: "encode_failed", Message: "vaapi surface lost"})
	_, err = ConsumeMediaFrameStream(&errBuf, MediaFrameConsumeOptions{Chunked: true}, func(int, []byte, bool) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "encode_failed") {
		t.Fatalf("expected encode_failed error, got %v", err)
	}
}

func TestRemoteWorkerVerbatimMediaFramePassthroughAndSegmentBundle(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)

	p0 := []byte("moof0-mdat0-idr")
	p1 := []byte("moof1-mdat1-steady")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: -1, Data: []byte("INIT")})
		f0, _ := mediaframe.EncodeFrameBytes(mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR,
			SegIndex:   3,
			PartIndex:  0,
			StartUS:    12_000_000,
			DurationUS: 240_000,
		}, p0)
		f1, _ := mediaframe.EncodeFrameBytes(mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      mediaframe.FlagVideo | mediaframe.FlagFinalPart,
			SegIndex:   3,
			PartIndex:  1,
			StartUS:    12_240_000,
			DurationUS: 510_000,
		}, p1)
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: 3, Flags: workerwire.FlagPartialChunk | workerwire.FlagMediaFrame, Data: f0})
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: 3, Flags: workerwire.FlagMediaFrame, Data: f1})
		_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{Index: -1, Flags: workerwire.FlagStreamEndOK})
	}))
	defer srv.Close()

	ctx := context.Background()
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "w-verbatim",
		AdvertiseURL: srv.URL,
		Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:  2,
		FreeSlots:    2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &RemoteWorkerRunner{
		Registry:      reg,
		Auth:          auth,
		Client:        srv.Client(),
		BatchSegments: 1,
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 2})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	req := SegmentRequest{
		SessionID:      1,
		AssetID:        901,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   3,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://internal/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:        "http://internal/direct",
			VideoCodec:   "h264",
			TargetWidth:  1920,
			TargetHeight: 1080,
		},
	}

	// 1. Cold StreamSegmentFrames receives verbatim headers from remote worker.
	var coldParts []mediaframe.Frame
	fromCache, _, err := sched.StreamSegmentFrames(ctx, req, func(hdr mediaframe.Header, payload []byte) error {
		coldParts = append(coldParts, mediaframe.Frame{Header: hdr, Payload: append([]byte(nil), payload...)})
		return nil
	})
	if err != nil || fromCache || len(coldParts) != 2 {
		t.Fatalf("cold StreamSegmentFrames = (fromCache:%v parts:%d err:%v)", fromCache, len(coldParts), err)
	}
	if coldParts[0].Header.DurationUS != 240_000 || coldParts[0].Header.StartUS != 12_000_000 || !coldParts[0].Header.IsIDR() || !bytes.Equal(coldParts[0].Payload, p0) {
		t.Fatalf("cold part[0] = %+v %q", coldParts[0].Header, coldParts[0].Payload)
	}
	if coldParts[1].Header.DurationUS != 510_000 || coldParts[1].Header.StartUS != 12_240_000 || !coldParts[1].Header.IsFinalPart() || !bytes.Equal(coldParts[1].Payload, p1) {
		t.Fatalf("cold part[1] = %+v %q", coldParts[1].Header, coldParts[1].Payload)
	}

	// 2. segcache holds an immutable SegmentBundle!
	cachedRaw, err := cache.Get(ctx, req.CacheKey(3))
	if err != nil || !mediaframe.IsBundle(cachedRaw) {
		t.Fatalf("expected SegmentBundle in segcache, err=%v isBundle=%v", err, mediaframe.IsBundle(cachedRaw))
	}

	// 3. Warm StreamSegmentFrames decodes SegmentBundle verbatim with FlagCached set.
	var warmParts []mediaframe.Frame
	fromCache, _, err = sched.StreamSegmentFrames(ctx, req, func(hdr mediaframe.Header, payload []byte) error {
		warmParts = append(warmParts, mediaframe.Frame{Header: hdr, Payload: append([]byte(nil), payload...)})
		return nil
	})
	if err != nil || !fromCache || len(warmParts) != 2 {
		t.Fatalf("warm StreamSegmentFrames = (fromCache:%v parts:%d err:%v)", fromCache, len(warmParts), err)
	}
	if warmParts[0].Header.DurationUS != 240_000 || warmParts[0].Header.Flags&mediaframe.FlagCached == 0 || !warmParts[0].Header.IsIDR() {
		t.Fatalf("warm part[0] = %+v", warmParts[0].Header)
	}
	if warmParts[1].Header.DurationUS != 510_000 || warmParts[1].Header.Flags&mediaframe.FlagCached == 0 || !warmParts[1].Header.IsFinalPart() {
		t.Fatalf("warm part[1] = %+v", warmParts[1].Header)
	}

	// 4. FetchSegment / raw StreamSegment strips the SegmentBundle header cleanly.
	rawSeg, err := sched.FetchSegment(ctx, req)
	if err != nil || !bytes.Equal(rawSeg, append(append([]byte(nil), p0...), p1...)) {
		t.Fatalf("FetchSegment raw = %q err=%v, want %q", rawSeg, err, append(append([]byte(nil), p0...), p1...))
	}
}

func TestRemoteWorkerBadInputDoesNotBlacklistHealthyWorker(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)

	var mode atomic.Int32 // 0 = HTTP 502 invalid_stream, 1 = FlagStreamError bad_input, 2 = HTTP 502 GPU crash
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			http.Error(w, `{"error":"gpu helper job error (invalid_stream): no video stream found"}`, http.StatusBadGateway)
		case 1:
			w.WriteHeader(http.StatusOK)
			_ = workerwire.WriteSegmentFrame(w, workerwire.SegmentFrame{
				Index: -1,
				Flags: workerwire.FlagStreamError,
				Data:  []byte("bad_input: moov atom not found"),
			})
		case 2:
			http.Error(w, `{"error":"vaapi device lost"}`, http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "w-healthy-gpu",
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
		UnhealthyBackoff: 15 * time.Second,
	}
	req := SegmentRequest{
		SessionID:      1,
		AssetID:        902,
		MediaRevision:  1,
		ProfileHash:    "720p-h264",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://internal/corrupt",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:        "http://internal/corrupt",
			VideoCodec:   "h264",
			TargetWidth:  1280,
			TargetHeight: 720,
		},
	}

	// 1. Pre-header 502 with invalid_stream must return ErrUnsupportedInput and keep worker healthy!
	mode.Store(0)
	err = runner.RunStreamProgressive(ctx, req, func(int, []byte, bool) error { return nil })
	if !errors.Is(err, ErrUnsupportedInput) {
		t.Fatalf("case 0 err = %v, want ErrUnsupportedInput", err)
	}
	cands, err := reg.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil || len(cands) != 1 || cands[0].WorkerID != "w-healthy-gpu" {
		t.Fatalf("worker was erroneously blacklisted on invalid_stream: cands=%+v err=%v", cands, err)
	}

	// 2. Mid-stream FlagStreamError with bad_input must return ErrUnsupportedInput and keep worker healthy!
	mode.Store(1)
	err = runner.RunStreamProgressive(ctx, req, func(int, []byte, bool) error { return nil })
	if !errors.Is(err, ErrUnsupportedInput) {
		t.Fatalf("case 1 err = %v, want ErrUnsupportedInput", err)
	}
	cands, err = reg.SelectCandidates(ctx, CapabilityRequirement{})
	if err != nil || len(cands) != 1 {
		t.Fatalf("worker was erroneously blacklisted on bad_input stream error: cands=%+v err=%v", cands, err)
	}

	// 3. True GPU infrastructure failure MUST mark the worker unhealthy!
	mode.Store(2)
	err = runner.RunStreamProgressive(ctx, req, func(int, []byte, bool) error { return nil })
	if err == nil || errors.Is(err, ErrUnsupportedInput) {
		t.Fatalf("case 2 err = %v, want infra error", err)
	}
	cands, err = reg.SelectCandidates(ctx, CapabilityRequirement{})
	if err == nil && len(cands) > 0 {
		t.Fatalf("expected worker to be marked unhealthy after GPU failure, still got %+v", cands)
	}
}

const (
	envComputeCrashHelper = "GO_WANT_COMPUTE_CRASH_HELPER"
	envComputeCrashCount  = "GO_COMPUTE_CRASH_COUNT_FILE"
)

func TestComputeCrashMockHelperSubprocess(t *testing.T) {
	if os.Getenv(envComputeCrashHelper) != "1" {
		return
	}
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		os.Exit(3)
	}
	_ = conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWContextWarm: false,
		SupportedJobs: []string{helperwire.JobKindTranscode},
	})
	countFile := os.Getenv(envComputeCrashCount)
	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op == helperwire.OpShutdown {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			os.Exit(0)
		}
		if msg.Op != helperwire.OpRun {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			continue
		}
		var outFD *os.File
		for i, role := range msg.FDs {
			if i < len(rxFDs) && role == helperwire.FDRoleOut {
				outFD = rxFDs[i]
			} else if i < len(rxFDs) {
				_ = rxFDs[i].Close()
			}
		}
		var job helperwire.JobStartPayload
		_ = json.Unmarshal(msg.Spec, &job)

		if countFile != "" {
			if f, ferr := os.OpenFile(countFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); ferr == nil {
				_, _ = f.WriteString("1\n")
				_ = f.Close()
			}
		}

		// Poison asset always crashes; transient asset crashes only on first invocation!
		if strings.Contains(job.StreamKey, "a999:") {
			if outFD != nil {
				_ = outFD.Close()
			}
			os.Exit(42)
		}
		if strings.Contains(job.StreamKey, "a888:") {
			raw, _ := os.ReadFile(countFile)
			if strings.Count(string(raw), "\n") == 1 {
				if outFD != nil {
					_ = outFD.Close()
				}
				os.Exit(42)
			}
		}

		if outFD != nil {
			fw := mediaframe.NewWriter(outFD)
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
			_ = fw.WriteFrame(mediaframe.Header{
				Type:       mediaframe.TypePart,
				Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
				SegIndex:   uint32(job.StartSegment),
				PartIndex:  0,
				StartUS:    int64(job.StartSegment) * 4_000_000,
				DurationUS: 4_000_000,
			}, []byte("SEG-OK"))
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
			_ = outFD.Close()
		}
		_ = conn.Send(helperwire.Message{Op: helperwire.OpDone, ID: msg.ID, JobID: job.JobID, Frames: 1})
	}
}

func TestHelperPoolRunnerSingleRetryAndPoisonAssetCircuitBreaker(t *testing.T) {
	tmpDir := t.TempDir()
	countFile := filepath.Join(tmpDir, "invocations.log")
	t.Setenv(envComputeCrashHelper, "1")
	t.Setenv(envComputeCrashCount, countFile)

	pool := gpupool.New(gpupool.Config{
		HelperBin:          os.Args[0],
		HelperArgs:         []string{"-test.run=^TestComputeCrashMockHelperSubprocess$", "--"},
		PoolSize:           2,
		StartupTimeout:     5 * time.Second,
		CancelTimeout:      time.Second,
		AcquireWait:        2 * time.Second,
		RespawnBaseBackoff: 10 * time.Millisecond,
		CacheDir:           filepath.Join(tmpDir, "cache"),
		Hardware:           ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	runner := &HelperPoolRunner{
		Pool:      pool,
		Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		PoisonTTL: 5 * time.Minute,
		Now:       func() time.Time { return now },
	}

	makeReq := func(assetID int64) SegmentRequest {
		return SegmentRequest{
			SessionID:      1,
			AssetID:        assetID,
			MediaRevision:  1,
			ProfileHash:    "720p-h264",
			Track:          "video",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           ModeWindowCMAF,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				Input:        "/tmp/test.mkv",
				VideoCodec:   "h264",
				TargetWidth:  1280,
				TargetHeight: 720,
			},
		}
	}

	// 1. Transient single helper crash on asset 888 transparently retries once and succeeds!
	var gotFrames []mediaframe.Header
	if err := runner.RunStreamFrames(ctx, makeReq(888), func(_ int, hdr mediaframe.Header, _ []byte, _ bool) error {
		gotFrames = append(gotFrames, hdr)
		return nil
	}); err != nil {
		t.Fatalf("transient crash retry failed: %v", err)
	}
	if len(gotFrames) != 2 {
		t.Fatalf("got %d frames after transparent retry, want 2", len(gotFrames))
	}

	// 2. Poison asset 999 crashes twice (attempt 0 + retry attempt 1) -> trips 2-strike breaker!
	if err := runner.RunStreamFrames(ctx, makeReq(999), func(int, mediaframe.Header, []byte, bool) error { return nil }); err == nil {
		t.Fatal("expected error for poison asset 999")
	}
	rawBefore, _ := os.ReadFile(countFile)
	callsBefore := strings.Count(string(rawBefore), "\n")

	// 3. Subsequent call for poison asset 999 is blocked immediately without spawning/crashing any helper!
	err := runner.RunStreamFrames(ctx, makeReq(999), func(int, mediaframe.Header, []byte, bool) error { return nil })
	if !errors.Is(err, ErrUnsupportedInput) || !strings.Contains(err.Error(), "poison-asset circuit breaker") {
		t.Fatalf("poisoned call err = %v, want ErrUnsupportedInput poison-asset circuit breaker", err)
	}
	rawAfter, _ := os.ReadFile(countFile)
	if got := strings.Count(string(rawAfter), "\n"); got != callsBefore {
		t.Fatalf("circuit breaker still dispatched helper: calls=%d want %d", got, callsBefore)
	}
}

func TestHelperPoolRunnerRoutesAudioToDedicatedCPUPool(t *testing.T) {
	videoPool := gpupool.New(gpupool.Config{HelperBin: "/bin/true", PoolSize: 2})
	audioPool := gpupool.New(gpupool.Config{HelperBin: "/bin/true", PoolSize: 2})
	disabledPool := gpupool.New(gpupool.Config{})

	r := &HelperPoolRunner{
		Pool:      videoPool,
		AudioPool: audioPool,
	}
	if got := r.poolForMode(ModeAudioCMAF); got != audioPool {
		t.Fatalf("poolForMode(audio_cmaf) = %p, want audioPool %p", got, audioPool)
	}
	if got := r.poolForMode(ModeWindowCMAF); got != videoPool {
		t.Fatalf("poolForMode(window_cmaf) = %p, want videoPool %p", got, videoPool)
	}

	rFallback := &HelperPoolRunner{
		Pool:      videoPool,
		AudioPool: disabledPool,
	}
	if got := rFallback.poolForMode(ModeAudioCMAF); got != videoPool {
		t.Fatalf("poolForMode(audio_cmaf) with disabled AudioPool = %p, want videoPool %p", got, videoPool)
	}
}

func TestConsumeMediaFrameStreamTypeSegDoneAndDeduplication(t *testing.T) {
	type emitted struct {
		idx   int
		typ   mediaframe.FrameType
		data  string
		final bool
	}

	t.Run("zero_delay_non_final_parts_finalized_by_TypeSegDone", func(t *testing.T) {
		build := func() *bytes.Buffer {
			var buf bytes.Buffer
			w := mediaframe.NewWriter(&buf)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 0, StartUS: 20_000_000, DurationUS: 500_000}, []byte("S5P0"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: 1, StartUS: 20_500_000, DurationUS: 500_000}, []byte("S5P1"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 6, PartIndex: 0, StartUS: 24_000_000, DurationUS: 500_000}, []byte("S6P0"))
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 6, PartIndex: mediaframe.NoPart}, nil)
			_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
			return &buf
		}

		// Chunked mode with MaxSegments=1 must emit INIT, S5P0(non-final), S5P1(non-final), TypeSegDone(empty, final), then stop before seg 6.
		var gotChunked []emitted
		reached, err := ConsumeMediaFrameStreamParts(build(), MediaFrameConsumeOptions{Chunked: true, MaxSegments: 1}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			gotChunked = append(gotChunked, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || !reached {
			t.Fatalf("chunked MaxSegments=1: reached=%v err=%v", reached, err)
		}
		if len(gotChunked) != 4 ||
			gotChunked[0].idx != -1 ||
			gotChunked[1].idx != 5 || gotChunked[1].data != "S5P0" || gotChunked[1].final ||
			gotChunked[2].idx != 5 || gotChunked[2].data != "S5P1" || gotChunked[2].final ||
			gotChunked[3].idx != 5 || gotChunked[3].typ != mediaframe.TypeSegDone || gotChunked[3].data != "" || !gotChunked[3].final {
			t.Fatalf("unexpected chunked TypeSegDone emissions: %+v", gotChunked)
		}

		// Coalesced mode must flush accumulated parts on TypeSegDone and emit both seg 5 and seg 6 cleanly.
		var gotCoalesced []emitted
		reached, err = ConsumeMediaFrameStreamParts(build(), MediaFrameConsumeOptions{Chunked: false}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			gotCoalesced = append(gotCoalesced, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || reached {
			t.Fatalf("coalesced TypeSegDone: reached=%v err=%v", reached, err)
		}
		if len(gotCoalesced) != 3 ||
			gotCoalesced[1].idx != 5 || gotCoalesced[1].data != "S5P0S5P1" || !gotCoalesced[1].final ||
			gotCoalesced[2].idx != 6 || gotCoalesced[2].data != "S6P0" || !gotCoalesced[2].final {
			t.Fatalf("unexpected coalesced TypeSegDone emissions: %+v", gotCoalesced)
		}
	})

	t.Run("legacy_FlagFinalPart_plus_TypeSegDone_does_not_double_complete", func(t *testing.T) {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 0}, []byte("S5P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart | mediaframe.FlagVideo, SegIndex: 5, PartIndex: 1}, []byte("S5P1"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 5, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagFinalPart | mediaframe.FlagVideo, SegIndex: 6, PartIndex: 0}, []byte("S6P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 6, PartIndex: mediaframe.NoPart}, nil)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

		var got []emitted
		// MaxSegments=2 proves seg 5 only counted once (otherwise seg 6 would never be read!).
		reached, err := ConsumeMediaFrameStreamParts(&buf, MediaFrameConsumeOptions{Chunked: true, MaxSegments: 2}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			got = append(got, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil || !reached {
			t.Fatalf("legacy dedup: reached=%v err=%v", reached, err)
		}
		if len(got) != 4 ||
			got[0].idx != -1 ||
			got[1].idx != 5 || got[1].final ||
			got[2].idx != 5 || !got[2].final || got[2].data != "S5P1" ||
			got[3].idx != 6 || !got[3].final || got[3].data != "S6P0" {
			t.Fatalf("unexpected legacy dedup emissions: %+v", got)
		}
	})

	t.Run("defensive_finalization_on_segment_switch_and_EOS_without_TypeSegDone", func(t *testing.T) {
		var buf bytes.Buffer
		w := mediaframe.NewWriter(&buf)
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 1, PartIndex: 0}, []byte("S1P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagIDR | mediaframe.FlagVideo, SegIndex: 2, PartIndex: 0}, []byte("S2P0"))
		_ = w.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

		var got []emitted
		_, err := ConsumeMediaFrameStreamParts(&buf, MediaFrameConsumeOptions{Chunked: true, RequireEOS: true}, func(segIdx int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			got = append(got, emitted{idx: segIdx, typ: hdr.Type, data: string(data), final: isFinal})
			return nil
		})
		if err != nil {
			t.Fatalf("defensive finalization err=%v", err)
		}
		if len(got) != 5 ||
			got[1].idx != 1 || got[1].final ||
			got[2].idx != 1 || got[2].typ != mediaframe.TypeSegDone || !got[2].final ||
			got[3].idx != 2 || got[3].final ||
			got[4].idx != 2 || got[4].typ != mediaframe.TypeSegDone || !got[4].final {
			t.Fatalf("unexpected defensive finalization emissions: %+v", got)
		}

		// RequireEOS must fail with io.ErrUnexpectedEOF on raw EOF before TypeEOS.
		var trunc bytes.Buffer
		tw := mediaframe.NewWriter(&trunc)
		_ = tw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT"))
		_, err = ConsumeMediaFrameStreamParts(&trunc, MediaFrameConsumeOptions{Chunked: true, RequireEOS: true}, func(int, mediaframe.Header, []byte, bool) error { return nil })
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("RequireEOS truncated err = %v, want io.ErrUnexpectedEOF", err)
		}
	})
}

func TestHelperPoolRunnerBatchRunnerShortBatchCap(t *testing.T) {
	// 1. Verify BatchRunner contract and default/custom/disabled batch sizes.
	var br BatchRunner = &HelperPoolRunner{}
	if got := br.BatchSize(); got != DefaultRemoteBatchSegments {
		t.Fatalf("default BatchSize() = %d, want %d", got, DefaultRemoteBatchSegments)
	}
	if got := (&HelperPoolRunner{BatchSegments: 2}).BatchSize(); got != 2 {
		t.Fatalf("custom BatchSize() = %d, want 2", got)
	}
	if got := (&HelperPoolRunner{BatchSegments: -1}).BatchSize(); got != 0 {
		t.Fatalf("disabled BatchSize() = %d, want 0", got)
	}

	// 2. Verify HelperPoolRunner stops cleanly after BatchSize() segments on an 8-segment helper stream.
	streamBytes := buildSyntheticCMAFStream(t, false, 0, 8, 4000)
	runner := newFakeHelperPoolRunner(t, streamBytes)
	runner.BatchSegments = 2

	req := SegmentRequest{
		SessionID:      1,
		AssetID:        77,
		MediaRevision:  1,
		ProfileHash:    "720p-h264",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:            "/tmp/fake-short-batch.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
		},
	}

	var emittedSegs []int
	if err := runner.RunStreamFrames(context.Background(), req, func(segIdx int, _ mediaframe.Header, _ []byte, isFinal bool) error {
		if segIdx >= 0 && isFinal {
			emittedSegs = append(emittedSegs, segIdx)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunStreamFrames(BatchSegments=2): %v", err)
	}
	if len(emittedSegs) != 2 || emittedSegs[0] != 0 || emittedSegs[1] != 1 {
		t.Fatalf("short-batch emitted segments = %v, want [0 1]", emittedSegs)
	}

	// 3. Verify req.MaxBatchSegments clamps below BatchSize().
	req.MaxBatchSegments = 1
	emittedSegs = nil
	if err := runner.RunStreamFrames(context.Background(), req, func(segIdx int, _ mediaframe.Header, _ []byte, isFinal bool) error {
		if segIdx >= 0 && isFinal {
			emittedSegs = append(emittedSegs, segIdx)
		}
		return nil
	}); err != nil {
		t.Fatalf("RunStreamFrames(MaxBatchSegments=1): %v", err)
	}
	if len(emittedSegs) != 1 || emittedSegs[0] != 0 {
		t.Fatalf("clamped emitted segments = %v, want [0]", emittedSegs)
	}
}

func TestRemoteWorkerVerbatimMediaFrameV1TransportAndTypeSegDone(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	reg := NewWorkerRegistry(NewMemoryWorkerRepo(), nil, time.Minute)

	p0 := []byte("moof0-mdat0-idr-v1")
	p1 := []byte("moof1-mdat1-steady-v1")
	var (
		mode       atomic.Int32 // 0 = ok (TypeInit->TypePart*2->TypeSegDone->TypeEOS), 1 = TypeError bad_input, 2 = truncated without TypeEOS
		sawAccept  atomic.Value
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAccept.Store(r.Header.Get("Accept"))
		w.Header().Set("Content-Type", mediaframe.ContentType)
		w.WriteHeader(http.StatusOK)
		fw := mediaframe.NewWriter(w)
		switch mode.Load() {
		case 0:
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT-V1"))
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: 4, PartIndex: 0, StartUS: 16_000_000, DurationUS: 500_000}, p0)
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo, SegIndex: 4, PartIndex: 1, StartUS: 16_500_000, DurationUS: 500_000}, p1)
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, SegIndex: 4, PartIndex: mediaframe.NoPart}, nil)
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
		case 1:
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT-V1"))
			_ = fw.WriteError(0, mediaframe.ErrorPayload{Code: "bad_input", Message: "moov atom not found"})
		case 2:
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT-V1"))
			_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: 4, PartIndex: 0}, p0)
			// Deliberately omit TypeEOS to simulate worker crash mid-stream.
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	if err := reg.Heartbeat(ctx, WorkerRecord{
		WorkerID:     "w-mf-v1",
		AdvertiseURL: srv.URL,
		Capabilities: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		EncodeSlots:  2,
		FreeSlots:    2,
	}); err != nil {
		t.Fatalf("Heartbeat: %v", err)
	}

	cache, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	runner := &RemoteWorkerRunner{
		Registry:         reg,
		Auth:             auth,
		Client:           srv.Client(),
		BatchSegments:    1,
		UnhealthyBackoff: time.Minute,
	}
	sched, err := NewScheduler(runner, cache, SchedulerConfig{MaxPoolSlots: 2})
	if err != nil {
		t.Fatalf("NewScheduler: %v", err)
	}
	defer sched.Close()

	req := SegmentRequest{
		SessionID:      1,
		AssetID:        911,
		MediaRevision:  1,
		ProfileHash:    "1080p-h264",
		Track:          "video",
		SegmentIndex:   4,
		GridDurationMS: 4000,
		Mode:           ModeWindowCMAF,
		SourceRangeURL: "http://internal/direct",
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:        "http://internal/direct",
			VideoCodec:   "h264",
			TargetWidth:  1920,
			TargetHeight: 1080,
		},
	}

	// 1. Cold StreamSegmentFrames over verbatim mediaframe.v1 + TypeSegDone builds a valid SegmentBundle with zero empty parts.
	var coldParts []mediaframe.Frame
	fromCache, _, err := sched.StreamSegmentFrames(ctx, req, func(hdr mediaframe.Header, payload []byte) error {
		coldParts = append(coldParts, mediaframe.Frame{Header: hdr, Payload: append([]byte(nil), payload...)})
		return nil
	})
	if err != nil || fromCache || len(coldParts) != 2 {
		t.Fatalf("cold StreamSegmentFrames = (fromCache:%v parts:%d err:%v)", fromCache, len(coldParts), err)
	}
	if gotAccept, _ := sawAccept.Load().(string); gotAccept != mediaframe.ContentType {
		t.Fatalf("Accept header = %q, want %q", gotAccept, mediaframe.ContentType)
	}
	if !bytes.Equal(coldParts[0].Payload, p0) || !bytes.Equal(coldParts[1].Payload, p1) {
		t.Fatalf("cold payloads mismatch: %q, %q", coldParts[0].Payload, coldParts[1].Payload)
	}

	cachedRaw, err := cache.Get(ctx, req.CacheKey(4))
	if err != nil || !mediaframe.IsBundle(cachedRaw) {
		t.Fatalf("expected SegmentBundle in segcache after TypeSegDone, err=%v isBundle=%v", err, mediaframe.IsBundle(cachedRaw))
	}
	partsMeta, rawPay, ok := mediaframe.DecodeBundle(cachedRaw)
	if !ok || len(partsMeta) != 2 || !partsMeta[1].IsFinalPart() || !bytes.Equal(rawPay, append(append([]byte(nil), p0...), p1...)) {
		t.Fatalf("unexpected decoded SegmentBundle: ok=%v parts=%+v pay=%q", ok, partsMeta, rawPay)
	}

	// 2. TypeError with deterministic bad_input returns ErrUnsupportedInput without blacklisting worker.
	mode.Store(1)
	err = runner.RunStreamFrames(ctx, req, func(int, mediaframe.Header, []byte, bool) error { return nil })
	if !errors.Is(err, ErrUnsupportedInput) {
		t.Fatalf("TypeError bad_input err = %v, want ErrUnsupportedInput", err)
	}
	if cands, cerr := reg.SelectCandidates(ctx, CapabilityRequirement{}); cerr != nil || len(cands) != 1 {
		t.Fatalf("healthy worker blacklisted on bad_input TypeError: cands=%+v err=%v", cands, cerr)
	}

	// 3. Truncated verbatim mediaframe.v1 stream without TypeEOS returns io.ErrUnexpectedEOF and marks worker unhealthy.
	mode.Store(2)
	err = runner.RunStreamFrames(ctx, req, func(int, mediaframe.Header, []byte, bool) error { return nil })
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated mediaframe.v1 err = %v, want io.ErrUnexpectedEOF", err)
	}
	if cands, cerr := reg.SelectCandidates(ctx, CapabilityRequirement{}); cerr == nil && len(cands) > 0 {
		t.Fatalf("expected truncated worker to be marked unhealthy, still got %+v", cands)
	}
}

