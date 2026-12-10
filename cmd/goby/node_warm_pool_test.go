package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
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
	ctrlPath, dataPath, err := helperwire.ParseSocketFlags(os.Args[1:])
	if err != nil {
		return 2
	}
	ctrlConn, err := net.Dial("unix", ctrlPath)
	if err != nil {
		return 3
	}
	defer ctrlConn.Close()
	dataConn, err := net.Dial("unix", dataPath)
	if err != nil {
		return 4
	}
	defer dataConn.Close()

	ctrlR := bufio.NewReaderSize(ctrlConn, 64*1024)
	dataR := bufio.NewReaderSize(dataConn, 64*1024)

	var ctrlMu, dataMu sync.Mutex
	writeCtrlJSON := func(mt helperwire.MsgType, v any) error {
		ctrlMu.Lock()
		defer ctrlMu.Unlock()
		return helperwire.WriteJSON(ctrlConn, mt, v)
	}
	writeDataFrame := func(mt helperwire.MsgType, p []byte) error {
		dataMu.Lock()
		defer dataMu.Unlock()
		return helperwire.WriteFrame(dataConn, mt, p)
	}

	helloFrame, err := helperwire.ReadFrame(ctrlR)
	if err != nil || helloFrame.Type != helperwire.MsgHello {
		return 5
	}
	var hello helperwire.HelloPayload
	if err := helperwire.DecodeJSON(helloFrame, &hello); err != nil {
		return 6
	}

	if err := writeCtrlJSON(helperwire.MsgReady, helperwire.ReadyPayload{
		PID:           os.Getpid(),
		HWBackend:     hello.HWBackend,
		HWDevice:      hello.HWDevice,
		HWContextWarm: true,
		LibavVersion:  "node-mock-helper/1.0",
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

	dataEOFCh := make(chan struct{}, 16)
	go func() {
		for {
			f, rerr := helperwire.ReadFrame(dataR)
			if rerr != nil {
				return
			}
			if f.Type == helperwire.MsgInputEOF {
				dataEOFCh <- struct{}{}
			}
		}
	}()

	for {
		f, rerr := helperwire.ReadFrame(ctrlR)
		if rerr != nil {
			return 0
		}
		switch f.Type {
		case helperwire.MsgShutdown:
			return 0
		case helperwire.MsgPing:
			ctrlMu.Lock()
			_ = helperwire.WriteFrame(ctrlConn, helperwire.MsgPong, f.Payload)
			ctrlMu.Unlock()
		case helperwire.MsgJobStart:
			var job helperwire.JobStartPayload
			if err := helperwire.DecodeJSON(f, &job); err != nil {
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobError, helperwire.JobErrorPayload{Code: "bad_job", Message: err.Error()})
				continue
			}
			appendLog(fmt.Sprintf("JOB pid=%d input_mode=%s stream_key=%s reverse_hwmap=%v",
				os.Getpid(), job.InputMode, job.StreamKey, job.VAAPIVulkanReverseHWMap))

			if job.InputMode == "demux_stream" {
				<-dataEOFCh
			}
			if strings.Contains(job.InputURL, "decline-fallback") {
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobError, helperwire.JobErrorPayload{
					JobID:      job.JobID,
					Code:       "unsupported",
					Message:    "fallback requested",
					FallbackOK: true,
				})
				continue
			}

			initSeg, frags, err := buildSyntheticNodeCMAF(job.StartMS, 2, 4000)
			if err != nil {
				_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
				_ = writeCtrlJSON(helperwire.MsgJobError, helperwire.JobErrorPayload{
					JobID:   job.JobID,
					Code:    "synth_failed",
					Message: err.Error(),
				})
				continue
			}
			_ = writeDataFrame(helperwire.MsgOutputChunk, initSeg)
			for _, frag := range frags {
				_ = writeDataFrame(helperwire.MsgOutputChunk, frag)
			}
			_ = writeDataFrame(helperwire.MsgOutputChunk, nil)
			_ = writeCtrlJSON(helperwire.MsgJobDone, helperwire.JobDonePayload{
				JobID:  job.JobID,
				Frames: int64(len(frags)),
			})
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

	runner := newLocalWarmPoolRunner(pool, fb, hw)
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

	// Verify helper-absent single-node falls back cleanly without creating a warm pool.
	noHelperNode, err := NewNode(Config{
		NodeID:           "single-node-no-helper",
		TicketSecret:     "0123456789abcdef0123456789abcdef",
		WarmPoolDisabled: true,
	}, Dependencies{LocalHardware: &hw})
	if err != nil {
		t.Fatalf("NewNode (WarmPoolDisabled): %v", err)
	}
	defer noHelperNode.Close(context.Background())
	if noHelperNode.WarmPoolStats() != nil {
		t.Fatalf("expected nil WarmPoolStats when warm pool disabled, got %+v", noHelperNode.WarmPoolStats())
	}
}

func TestConfigWarmPoolSingleNodeEnvVars(t *testing.T) {
	env := map[string]string{
		"GOBY_HELPER_BIN":          "/usr/local/bin/goby-gpu-helper",
		"GOBY_WARM_POOL":           "false",
		"GOBY_WARM_POOL_SIZE":      "4",
		"GOBY_MAX_JOBS_PER_HELPER": "128",
		"GOBY_GPU_CACHE_DIR":       "/var/cache/goby-gpu",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.HelperBin != "/usr/local/bin/goby-gpu-helper" ||
		!cfg.WarmPoolDisabled ||
		cfg.WarmPoolSize != 4 ||
		cfg.MaxJobsPerHelper != 128 ||
		cfg.GPUCacheDir != "/var/cache/goby-gpu" {
		t.Fatalf("unexpected warm pool config: %+v", cfg)
	}
}
