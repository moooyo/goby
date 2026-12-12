package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	envWantNodeWarmHelper = "GO_WANT_NODE_WARM_HELPER"
	envNodeWarmHelperLog  = "GO_NODE_WARM_HELPER_LOG"
)

func TestNodeWarmHelperSubprocess(t *testing.T) {
	if os.Getenv(envWantNodeWarmHelper) != "1" {
		return
	}
	os.Exit(runNodeWarmHelperProcess())
}

func runNodeWarmHelperProcess() int {
	conn, err := helperwire.OpenInheritedConn()
	if err != nil {
		return 2
	}
	defer conn.Close()

	hello, fds, err := conn.RecvMessage()
	for _, f := range fds {
		_ = f.Close()
	}
	if err != nil || hello.Op != helperwire.OpHello {
		return 5
	}

	if err := conn.Send(helperwire.Message{
		Op:            helperwire.OpReady,
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWDevice:      hello.HWDevice,
		HWContextWarm: true,
		LibavVersion:  "node-mock-helper/2.0",
		SupportedJobs: []string{helperwire.JobKindTranscode},
	}); err != nil {
		return 7
	}

	logPath := os.Getenv(envNodeWarmHelperLog)
	appendLog := func(line string) {
		if logPath == "" {
			return
		}
		if f, oerr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); oerr == nil {
			_, _ = fmt.Fprintln(f, line)
			_ = f.Close()
		}
	}

	for {
		msg, rxFDs, rerr := conn.RecvMessage()
		if rerr != nil {
			for _, f := range rxFDs {
				_ = f.Close()
			}
			return 0
		}
		switch msg.Op {
		case helperwire.OpShutdown:
			for _, f := range rxFDs {
				_ = f.Close()
			}
			return 0
		case helperwire.OpPing:
			for _, f := range rxFDs {
				_ = f.Close()
			}
			_ = conn.Send(helperwire.Message{Op: helperwire.OpPong})
		case helperwire.OpRun:
			var inFD, outFD *os.File
			for i, role := range msg.FDs {
				if i >= len(rxFDs) {
					break
				}
				switch role {
				case helperwire.FDRoleIn:
					inFD = rxFDs[i]
				case helperwire.FDRoleOut:
					outFD = rxFDs[i]
				}
			}
			closeFDs := func() {
				if inFD != nil {
					_ = inFD.Close()
					inFD = nil
				}
				if outFD != nil {
					_ = outFD.Close()
					outFD = nil
				}
			}

			var job helperwire.JobStartPayload
			if err := json.Unmarshal(msg.Spec, &job); err != nil {
				closeFDs()
				_ = conn.Send(helperwire.Message{Op: helperwire.OpErr, ID: msg.ID, Code: "bad_job", Message: err.Error()})
				continue
			}
			appendLog(fmt.Sprintf("JOB pid=%d mode=%s framing=%s input_mode=%s input_url=%q has_in_fd=%v stream_key=%s reverse_hwmap=%v",
				os.Getpid(), job.Mode, job.OutputFraming, job.InputMode, job.InputURL, inFD != nil, job.StreamKey, job.VAAPIVulkanReverseHWMap))

			if inFD != nil {
				_, _ = io.Copy(io.Discard, inFD)
			}
			if strings.Contains(job.InputURL, "decline-fallback") {
				closeFDs()
				_ = conn.Send(helperwire.Message{
					Op:         helperwire.OpErr,
					ID:         msg.ID,
					JobID:      job.JobID,
					Code:       "unsupported",
					Message:    "fallback requested",
					FallbackOK: true,
				})
				continue
			}

			initSeg, frags, err := buildSyntheticNodeCMAF(job.StartMS, 2, 4000)
			if err != nil {
				closeFDs()
				_ = conn.Send(helperwire.Message{
					Op:      helperwire.OpErr,
					ID:      msg.ID,
					JobID:   job.JobID,
					Code:    "synth_failed",
					Message: err.Error(),
				})
				continue
			}
			if outFD != nil {
				if strings.EqualFold(job.OutputFraming, helperwire.FramingRawFMP4) {
					_, _ = outFD.Write(initSeg)
					for _, frag := range frags {
						_, _ = outFD.Write(frag)
					}
				} else {
					fw := mediaframe.NewWriter(outFD)
					_ = fw.WriteFrame(mediaframe.Header{
						Type:      mediaframe.TypeInit,
						Flags:     mediaframe.FlagVideo,
						SegIndex:  mediaframe.NoSegment,
						PartIndex: mediaframe.NoPart,
					}, initSeg)
					for i, frag := range frags {
						_ = fw.WriteFrame(mediaframe.Header{
							Type:       mediaframe.TypePart,
							Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
							SegIndex:   uint32(job.StartSegment + i),
							PartIndex:  0,
							StartUS:    (job.StartMS + int64(i)*4000) * 1000,
							DurationUS: 4_000_000,
						}, frag)
					}
					_ = fw.WriteFrame(mediaframe.Header{
						Type:      mediaframe.TypeEOS,
						Flags:     mediaframe.FlagVideo | mediaframe.FlagFinalPart,
						SegIndex:  mediaframe.NoSegment,
						PartIndex: mediaframe.NoPart,
					}, nil)
				}
			}
			closeFDs()
			_ = conn.Send(helperwire.Message{
				Op:     helperwire.OpDone,
				ID:     msg.ID,
				JobID:  job.JobID,
				Frames: int64(len(frags)),
			})
		default:
			for _, f := range rxFDs {
				_ = f.Close()
			}
		}
	}
}

func buildSyntheticNodeCMAF(startBaseMS int64, fragCount int, fragDurMS int64) ([]byte, [][]byte, error) {
	// Minimal valid AVCC (SPS+PPS) matching cmaf tests.
	avcc := []byte{
		0x01, 0x64, 0x00, 0x1f, 0xff, 0xe1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x1f,
		0x01, 0x00, 0x04, 0x68, 0xee, 0x3c, 0x80,
	}
	initBytes, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Width:       1280,
			Height:      720,
			CodecConfig: avcc,
		},
	})
	if err != nil {
		return nil, nil, err
	}
	frags := make([][]byte, 0, fragCount)
	for i := 0; i < fragCount; i++ {
		fragStartMS := startBaseMS + int64(i)*fragDurMS
		seg, err := cmaf.BuildMediaSegment(uint32(i+1), []cmaf.SegmentTrack{
			{
				TrackID:             1,
				Codec:               cmaf.CodecH264,
				BaseMediaDecodeTime: uint64(fragStartMS) * 90,
				Samples: []cmaf.Sample{
					{Data: []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(i)}, Duration: uint32(fragDurMS * 90), IsSync: true},
				},
			},
		})
		if err != nil {
			return nil, nil, err
		}
		frags = append(frags, seg)
	}
	return initBytes, frags, nil
}

type mockProgressiveRunner struct {
	calls atomic.Int32
	fn    func(ctx context.Context, req compute.SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error
}

func (m *mockProgressiveRunner) RunStream(ctx context.Context, req compute.SegmentRequest, emit func(segIndex int, data []byte) error) error {
	return m.RunStreamProgressive(ctx, req, func(segIndex int, chunk []byte, isFinal bool) error {
		if isFinal {
			return emit(segIndex, chunk)
		}
		return nil
	})
}

func (m *mockProgressiveRunner) RunStreamProgressive(ctx context.Context, req compute.SegmentRequest, emitChunk func(segIndex int, chunk []byte, isFinal bool) error) error {
	m.calls.Add(1)
	if m.fn != nil {
		return m.fn(ctx, req, emitChunk)
	}
	initSeg, frags, err := buildSyntheticNodeCMAF(0, 1, 4000)
	if err != nil {
		return err
	}
	if err := emitChunk(-1, initSeg, true); err != nil {
		return err
	}
	return emitChunk(req.SegmentIndex, frags[0], true)
}

func TestSingleNodeWarmPoolWiringAndFallback(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "node-helper.log")
	cacheDir := filepath.Join(tmpDir, "gpu-cache")

	t.Setenv(envWantNodeWarmHelper, "1")
	t.Setenv(envNodeWarmHelperLog, logPath)

	hw := ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     ffmpeg.VendorAMD,
		Decode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Filters: ffmpeg.FilterCap{
			ScaleVAAPI:              true,
			VulkanLibplacebo:        true,
			VAAPIVulkanReverseHWMap: true,
		},
	}

	node, err := NewNode(Config{
		NodeID:       "single-node-gpu-1",
		TicketSecret: "0123456789abcdef0123456789abcdef",
		HelperBin:    os.Args[0],
		HelperArgs:   []string{"-test.run=^TestNodeWarmHelperSubprocess$", "--"},
		WarmPoolSize: 1,
		GPUCacheDir:  cacheDir,
	}, Dependencies{
		LocalHardware: &hw,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	st := node.WarmPoolStats()
	if st == nil || !st.Enabled || st.WarmReady != 1 {
		t.Fatalf("expected warm pool active with 1 ready helper, got %+v", st)
	}

	// Execute a real scheduled segment request through node.Scheduler() -> localWarmPoolRunner -> gpupool.
	seg0, err := node.Scheduler().FetchSegment(ctx, compute.SegmentRequest{
		SessionID:       101,
		AssetID:         55,
		MediaRevision:   3,
		ProfileHash:     "h264_1080p",
		Track:           "video",
		SegmentIndex:    0,
		GridDurationMS:  4000,
		TotalDurationMS: 8000,
		Mode:            compute.ModeWindowCMAF,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:            "/media/movie.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			TargetBitDepth:   8,
			GridDurationMS:   4000,
		},
	})
	if err != nil {
		t.Fatalf("FetchSegment via single-node warm pool failed: %v", err)
	}
	if len(seg0) == 0 {
		t.Fatal("expected non-empty CMAF segment from warm pool")
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read helper log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, "input_mode=local_file") ||
		!strings.Contains(logText, "stream_key=a55:r3:h264_1080p:video") ||
		!strings.Contains(logText, "reverse_hwmap=true") {
		t.Fatalf("unexpected helper log:\n%s", logText)
	}

	deadline := time.Now().Add(5 * time.Second)
	var stAfter *gpupool.Stats
	for time.Now().Before(deadline) {
		stAfter = node.WarmPoolStats()
		if stAfter != nil && stAfter.JobsServed >= 1 && stAfter.Busy == 0 && stAfter.WarmReady == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if stAfter == nil || stAfter.JobsServed < 1 || stAfter.FallbackJobs != 0 || stAfter.WarmReady != 1 {
		t.Fatalf("expected JobsServed >= 1, FallbackJobs == 0, WarmReady == 1, got %+v", stAfter)
	}

	// Verify transparent fallback when helper declines with FallbackOK or pipeline is unsupported.
	fb := &mockProgressiveRunner{}
	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestNodeWarmHelperSubprocess$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		CacheDir:       filepath.Join(tmpDir, "fb-cache"),
		Hardware:       hw,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer pool.Close(context.Background())

	runner := &compute.HelperPoolRunner{Pool: pool, Fallback: fb, Hardware: hw}
	var fbEmitted int
	if err := runner.RunStreamProgressive(ctx, compute.SegmentRequest{
		SessionID:       202,
		AssetID:         77,
		MediaRevision:   1,
		ProfileHash:     "h264_720p",
		Track:           "video",
		SegmentIndex:    0,
		GridDurationMS:  4000,
		TotalDurationMS: 4000,
		Mode:            compute.ModeWindowCMAF,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			Input:            "/media/decline-fallback.mkv",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			SourceCodec:      "h264",
			GridDurationMS:   4000,
		},
	}, func(_ int, _ []byte, _ bool) error {
		fbEmitted++
		return nil
	}); err != nil {
		t.Fatalf("fallback on helper FallbackOK failed: %v", err)
	}
	if fb.calls.Load() != 1 || fbEmitted < 2 {
		t.Fatalf("expected fallback runner invoked once with init+seg, got calls=%d emitted=%d", fb.calls.Load(), fbEmitted)
	}

	// Verify single-node boots cleanly even when explicit helper binary is absent.
	noHelperNode, err := NewNode(Config{
		NodeID:       "single-node-no-helper",
		TicketSecret: "0123456789abcdef0123456789abcdef",
		HelperBin:    "/nonexistent/goby-gpu-helper-absent",
	}, Dependencies{LocalHardware: &hw})
	if err != nil {
		t.Fatalf("NewNode (absent helper): %v", err)
	}
	defer noHelperNode.Close(context.Background())
}

func TestConfigWarmPoolSingleNodeEnvVars(t *testing.T) {
	env := map[string]string{
		"GOBY_HELPER_BIN":          "/usr/local/bin/goby-gpu-helper",
		"GOBY_WARM_POOL_SIZE":      "4",
		"GOBY_MAX_JOBS_PER_HELPER": "128",
		"GOBY_GPU_CACHE_DIR":       "/var/cache/goby-gpu",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HelperBin != "/usr/local/bin/goby-gpu-helper" ||
		cfg.WarmPoolSize != 4 ||
		cfg.MaxJobsPerHelper != 128 ||
		cfg.GPUCacheDir != "/var/cache/goby-gpu" {
		t.Fatalf("unexpected warm pool config: %+v", cfg)
	}
}

func TestNodeTranscodePureOSRootFDPassing(t *testing.T) {
	tmpDir := t.TempDir()
	mediaDir := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mkv"), []byte("PURE-OS-ROOT-MEDIA-CONTENT"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	posixBackend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBackend.Close() }()

	logPath := filepath.Join(tmpDir, "fd-pass-helper.log")
	t.Setenv(envWantNodeWarmHelper, "1")
	t.Setenv(envNodeWarmHelperLog, logPath)

	hw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	node, err := NewNode(Config{
		NodeID:       "fd-pass-node",
		TicketSecret: "0123456789abcdef0123456789abcdef",
		HelperBin:    os.Args[0],
		HelperArgs:   []string{"-test.run=^TestNodeWarmHelperSubprocess$", "--"},
		WarmPoolSize: 1,
		GPUCacheDir:  filepath.Join(tmpDir, "cache"),
	}, Dependencies{LocalHardware: &hw})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	adapter := &schedulerTranscodeAdapter{
		scheduler: node.Scheduler(),
		warmPool:  node.warmPool,
		localHW:   hw,
	}

	asset := mediaplane.AssetMeta{
		AssetID:       501,
		RelPath:       "movie.mkv",
		Container:     "mkv",
		DurationMS:    8000,
		MediaRevision: 1,
		Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720, BitDepth: 8},
	}

	// 1. Progressive transcode passes confined os.Root *os.File via SCM_RIGHTS (input_mode=fd, empty input_url).
	rec := httptest.NewRecorder()
	if err := adapter.ServeProgressive(ctx, rec, httptest.NewRequest(http.MethodGet, "/direct", nil), mediaplane.ProgressiveRequest{
		Asset:         asset,
		Backend:       posixBackend,
		ProfileHash:   "720p-h264",
		AudioTrackIdx: -1,
		Container:     "mp4",
	}); err != nil {
		t.Fatalf("ServeProgressive(os.Root fd): %v", err)
	}
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("ServeProgressive response = (%d, %d bytes)", rec.Code, rec.Body.Len())
	}

	// 2. Windowed CMAF transcode via StreamSegmentFrames also passes confined os.Root *os.File via SCM_RIGHTS!
	var gotParts int
	if _, err := adapter.StreamSegmentFrames(ctx, mediaplane.TranscodeRequest{
		Mode:          mediaplane.TranscodeModeWindowCMAF,
		Asset:         asset,
		Backend:       posixBackend,
		ProfileHash:   "720p-h264",
		Track:         "video",
		AudioTrackIdx: -1,
		SegmentIndex:  0,
		GridMS:        4000,
		DurationMS:    4000,
	}, func(hdr mediaframe.Header, payload []byte) error {
		if hdr.Type != mediaframe.TypePart || len(payload) == 0 {
			t.Fatalf("expected verbatim TypePart, got hdr=%+v len=%d", hdr, len(payload))
		}
		gotParts++
		return nil
	}); err != nil {
		t.Fatalf("StreamSegmentFrames(os.Root fd): %v", err)
	}
	if gotParts == 0 {
		t.Fatal("expected >=1 verbatim part from StreamSegmentFrames")
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read helper log: %v", err)
	}
	logText := string(rawLog)
	if !strings.Contains(logText, `mode=progressive framing=raw_fmp4 input_mode=fd input_url="" has_in_fd=true`) {
		t.Fatalf("progressive job did not use pure os.Root FD passing:\n%s", logText)
	}
	if !strings.Contains(logText, `mode=window_cmaf framing=mediaframe.v1 input_mode=fd input_url="" has_in_fd=true`) {
		t.Fatalf("window_cmaf job did not use pure os.Root FD passing:\n%s", logText)
	}
}

func TestServeProgressiveUsesRawFMP4Framing(t *testing.T) {
	tmpDir := t.TempDir()
	logPath := filepath.Join(tmpDir, "progressive-helper.log")
	mediaDir := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatalf("MkdirAll mediaDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mediaDir, "movie.mkv"), []byte("synthetic"), 0o644); err != nil {
		t.Fatalf("WriteFile movie.mkv: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(mediaDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	t.Setenv(envWantNodeWarmHelper, "1")
	t.Setenv(envNodeWarmHelperLog, logPath)

	hw := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
	pool := gpupool.New(gpupool.Config{
		HelperBin:      os.Args[0],
		HelperArgs:     []string{"-test.run=^TestNodeWarmHelperSubprocess$", "--"},
		PoolSize:       1,
		StartupTimeout: 5 * time.Second,
		CancelTimeout:  time.Second,
		CacheDir:       filepath.Join(tmpDir, "gpu-cache"),
		Hardware:       hw,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	adapter := &schedulerTranscodeAdapter{
		warmPool: pool,
		localHW:  hw,
	}
	rec := httptest.NewRecorder()
	httpReq := httptest.NewRequest(http.MethodGet, "/media/v1/assets/88/progressive", nil)
	err = adapter.ServeProgressive(ctx, rec, httpReq, mediaplane.ProgressiveRequest{
		Asset: mediaplane.AssetMeta{
			AssetID: 88,
			RelPath: "movie.mkv",
			Video:   &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720, BitDepth: 8},
		},
		Backend:       backend,
		Container:     "mp4",
		ProfileHash:   "h264_720p",
		AudioTrackIdx: -1,
	})
	if err != nil {
		t.Fatalf("ServeProgressive: %v", err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("ServeProgressive status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", ct)
	}
	body := rec.Body.Bytes()
	if len(body) < 8 {
		t.Fatalf("expected non-empty fMP4 body, got %d bytes", len(body))
	}
	if bytes.HasPrefix(body, []byte("GMF1")) {
		t.Fatalf("ServeProgressive leaked mediaframe.v1 binary header into video/mp4 stream")
	}
	if string(body[4:8]) != "ftyp" {
		t.Fatalf("expected raw fMP4 starting with ftyp box at offset 4..8, got %q", string(body[4:8]))
	}

	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read helper log: %v", err)
	}
	if !strings.Contains(string(rawLog), "mode=progressive framing=raw_fmp4") {
		t.Fatalf("expected helper to receive mode=progressive framing=raw_fmp4, got log:\n%s", string(rawLog))
	}
}
