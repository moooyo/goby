package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/reqid"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const testSharedSecret = "0123456789abcdef0123456789abcdef" // 32 bytes

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig(slots int) Config {
	return Config{
		WorkerID:          "worker-test-1",
		ControlURL:        "http://127.0.0.1:8096",
		ListenAddr:        ":8098",
		AdvertiseURL:      "http://127.0.0.1:8098",
		SharedSecret:      testSharedSecret,
		FFmpegBin:         "ffmpeg",
		EncodeSlots:       slots,
		HeartbeatInterval: 25 * time.Millisecond,
		DrainTimeout:      2 * time.Second,
		HWBackend:         ffmpeg.BackendSoftware,
	}
}

type mockStreamExecutor struct {
	fn func(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit FrameEmitter) error
}

func (m *mockStreamExecutor) ExecuteWindow(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit FrameEmitter) error {
	return m.fn(ctx, job, input, emit)
}

func signedTranscodeRequest(
	t *testing.T,
	auth *workerwire.Authenticator,
	url string,
	workerID string,
	job workerwire.WindowJobHeader,
	body []byte,
	now time.Time,
) *http.Request {
	t.Helper()
	rawSpec, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("marshal job spec: %v", err)
	}
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(http.MethodPost, url, bodyReader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set(HeaderJobSpec, string(rawSpec))
	if err := auth.SignRequest(req, workerID, JobSpecHash(string(rawSpec)), now); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}
	return req
}

func readAllFrames(t *testing.T, r io.Reader) []workerwire.SegmentFrame {
	t.Helper()
	var frames []workerwire.SegmentFrame
	sawEndOK := false
	for {
		f, err := workerwire.ReadSegmentFrame(r)
		if errors.Is(err, io.EOF) {
			if !sawEndOK {
				t.Fatalf("stream ended without FlagStreamEndOK terminal frame")
			}
			return frames
		}
		if err != nil {
			t.Fatalf("ReadSegmentFrame: %v", err)
		}
		if f.IsStreamEndOK() {
			sawEndOK = true
			continue
		}
		frames = append(frames, f)
	}
}

func TestConfigLoadAndValidate(t *testing.T) {
	env := map[string]string{
		"GOBY_WORKER_ID":                 "gpu-node-01",
		"GOBY_WORKER_CONTROL_URL":        "http://goby-control:8096/",
		"GOBY_WORKER_LISTEN_ADDR":        "0.0.0.0:9098",
		"GOBY_WORKER_ADVERTISE_URL":      "http://10.0.0.5:9098/",
		"GOBY_WORKER_SHARED_SECRET":      testSharedSecret,
		"GOBY_WORKER_FFMPEG":             "/usr/bin/ffmpeg",
		"GOBY_WORKER_ENCODE_SLOTS":       "4",
		"GOBY_WORKER_HEARTBEAT_INTERVAL": "12s",
		"GOBY_WORKER_DRAIN_TIMEOUT":      "45s",
		"GOBY_WORKER_HW_BACKEND":         "VAAPI",
		"GOBY_WORKER_HW_DEVICE":          "/dev/dri/renderD128",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.WorkerID != "gpu-node-01" ||
		cfg.ControlURL != "http://goby-control:8096" ||
		cfg.ListenAddr != "0.0.0.0:9098" ||
		cfg.AdvertiseURL != "http://10.0.0.5:9098" ||
		cfg.FFmpegBin != "/usr/bin/ffmpeg" ||
		cfg.EncodeSlots != 4 ||
		cfg.HeartbeatInterval != 12*time.Second ||
		cfg.DrainTimeout != 45*time.Second ||
		cfg.HWBackend != ffmpeg.BackendVAAPI ||
		cfg.HWDevice != "/dev/dri/renderD128" {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}

	// Missing/short secret must fail validation.
	if _, err := LoadConfig(func(k string) string {
		if k == "GOBY_WORKER_SHARED_SECRET" {
			return "too-short"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for short shared secret")
	}

	// Invalid encode slots must fail.
	if _, err := LoadConfig(func(k string) string {
		switch k {
		case "GOBY_WORKER_SHARED_SECRET":
			return testSharedSecret
		case "GOBY_WORKER_ENCODE_SLOTS":
			return "0"
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("expected error for zero encode slots")
	}

	// Multi-epoch GOBY_WORKER_SHARED_KEYS works without legacy GOBY_WORKER_SHARED_SECRET.
	sec2 := strings.Repeat("b", 32)
	multiCfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_WORKER_SHARED_KEYS" {
			return "2:" + sec2 + ",1:" + testSharedSecret
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig with GOBY_WORKER_SHARED_KEYS: %v", err)
	}
	if multiCfg.WorkerSharedKeys != "2:"+sec2+",1:"+testSharedSecret {
		t.Fatalf("unexpected WorkerSharedKeys: %q", multiCfg.WorkerSharedKeys)
	}
	ring, err := workerwire.ParseKeyRing(multiCfg.WorkerSharedKeys, multiCfg.SharedSecret)
	if err != nil || ring.ActiveEpoch != 2 || len(ring.Keys) != 2 {
		t.Fatalf("ParseKeyRing from worker config: ring=%+v err=%v", ring, err)
	}
}

func TestProbeHardware(t *testing.T) {
	t.Run("missing ffmpeg binary safely falls back to software", func(t *testing.T) {
		hw := ProbeHardware(context.Background(), "/nonexistent/ffmpeg-binary-xyz", ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if hw.Backend != ffmpeg.BackendSoftware {
			t.Fatalf("backend = %q, want %q", hw.Backend, ffmpeg.BackendSoftware)
		}
	})

	t.Run("all GPU probes fail falls back to software", func(t *testing.T) {
		hw := probeHardwareWithRunner(context.Background(), func(_ context.Context, _ []string) error {
			return errors.New("device unavailable")
		}, ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if hw.Backend != ffmpeg.BackendSoftware {
			t.Fatalf("backend = %q, want %q", hw.Backend, ffmpeg.BackendSoftware)
		}
	})

	t.Run("AMD VAAPI safety: deinterlace_vaapi failure routes interlaced to Vulkan YADIF", func(t *testing.T) {
		var probedDeint bool
		runner := func(_ context.Context, args []string) error {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "deinterlace_vaapi") {
				probedDeint = true
				return errors.New("AMD radeonsi VA-API VPP deinterlace failed")
			}
			if strings.Contains(joined, "h264_vaapi") || strings.Contains(joined, "hevc_vaapi") {
				return nil
			}
			if strings.Contains(joined, "av1_vaapi") {
				return errors.New("no av1 encode")
			}
			if strings.Contains(joined, "libplacebo") {
				return nil
			}
			return errors.New("unsupported probe")
		}

		hw := probeHardwareWithRunner(context.Background(), runner, ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if !probedDeint {
			t.Fatal("expected explicit deinterlace_vaapi micro-probe")
		}
		if hw.Backend != ffmpeg.BackendVAAPI {
			t.Fatalf("backend = %q, want vaapi", hw.Backend)
		}
		if hw.Filters.DeinterlaceVAAPI {
			t.Fatal("DeinterlaceVAAPI must be false when probe fails")
		}
		if !hw.Filters.ScaleVAAPI || !hw.Filters.VulkanLibplacebo || !hw.Filters.VulkanYadif {
			t.Fatalf("unexpected filters: %+v", hw.Filters)
		}
		if !hw.SupportsEncode("h264", 8) || !hw.SupportsEncode("hevc", 10) || hw.SupportsEncode("av1", 8) {
			t.Fatalf("unexpected encode caps: %+v", hw.Encode)
		}

		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      "h264",
			SourceBitDepth:   8,
			SourceInterlaced: true,
			TargetCodec:      "h264",
			TargetBitDepth:   8,
		})
		if sel.Filter != ffmpeg.BackendVulkan {
			t.Fatalf("interlaced filter = %q, want vulkan when deinterlace_vaapi fails", sel.Filter)
		}
	})

	t.Run("VAAPI with working deinterlace_vaapi sets DeinterlaceVAAPI true", func(t *testing.T) {
		runner := func(_ context.Context, args []string) error {
			joined := strings.Join(args, " ")
			if strings.Contains(joined, "h264_vaapi") || strings.Contains(joined, "deinterlace_vaapi") {
				return nil
			}
			return errors.New("unsupported")
		}
		hw := probeHardwareWithRunner(context.Background(), runner, ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if !hw.Filters.DeinterlaceVAAPI {
			t.Fatal("expected DeinterlaceVAAPI = true when probe passes")
		}
	})
}

func TestHealthzTransitionHealthyToDraining(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	cfg := testConfig(3)
	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, nil, testLogger())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Healthy state: 200 OK.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthy status = %d, want 200", resp.StatusCode)
	}
	var healthy HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&healthy); err != nil {
		t.Fatalf("decode healthy response: %v", err)
	}
	if healthy.Status != "ok" || healthy.WorkerID != cfg.WorkerID || healthy.EncodeSlots != 3 || healthy.FreeSlots != 3 || healthy.Draining {
		t.Fatalf("unexpected healthy payload: %+v", healthy)
	}

	// Draining state: 503 Service Unavailable.
	srv.BeginDrain()
	resp2, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz draining: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("draining status = %d, want 503", resp2.StatusCode)
	}
	var draining HealthResponse
	if err := json.NewDecoder(resp2.Body).Decode(&draining); err != nil {
		t.Fatalf("decode draining response: %v", err)
	}
	if !draining.Draining || draining.FreeSlots != 0 || draining.Status != "draining" {
		t.Fatalf("unexpected draining payload: %+v", draining)
	}
}

func TestTranscodeWindowMutualHMACAndReplayRejection(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_730_000_000, 0).UTC()
	cfg := testConfig(2)
	execMock := &mockStreamExecutor{
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			return emit(workerwire.SegmentFrame{Index: -1, Data: []byte("init")})
		},
	}
	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, execMock, testLogger())
	srv.nowFunc = func() time.Time { return now }

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	validJob := workerwire.WindowJobHeader{
		JobID:          "job-auth-1",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeDemuxStream,
		StartSegment:   0,
		WindowSegments: 1,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		},
	}

	// 1. Missing auth headers -> 401.
	unauthReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/worker/v1/transcode/window", nil)
	res, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", res.StatusCode)
	}

	// 2. Tampered X-Goby-Job-Spec after signing -> 401.
	tampered := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "node-1", validJob, []byte("chunk"), now)
	tampered.Header.Set(HeaderJobSpec, `{"job_id":"evil","mode":"window_cmaf","input_mode":"demux_stream"}`)
	res, err = http.DefaultClient.Do(tampered)
	if err != nil {
		t.Fatalf("tampered request: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tampered status = %d, want 401", res.StatusCode)
	}

	// 3. Stale timestamp beyond +-30s skew -> 401.
	stale := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "node-1", validJob, []byte("chunk"), now.Add(-45*time.Second))
	res, err = http.DefaultClient.Do(stale)
	if err != nil {
		t.Fatalf("stale request: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stale status = %d, want 401", res.StatusCode)
	}

	// 4. Valid signed request -> 200 OK.
	validReq := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "node-1", validJob, []byte("chunk"), now)
	// Save exact headers to replay them next.
	savedHeaders := validReq.Header.Clone()
	res, err = http.DefaultClient.Do(validReq)
	if err != nil {
		t.Fatalf("valid request: %v", err)
	}
	frames := readAllFrames(t, res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || len(frames) != 1 || frames[0].Index != -1 {
		t.Fatalf("valid response: status=%d frames=%+v", res.StatusCode, frames)
	}

	// 5. Replaying the same nonce -> 401.
	replayReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/worker/v1/transcode/window", bytes.NewReader([]byte("chunk")))
	replayReq.Header = savedHeaders
	res, err = http.DefaultClient.Do(replayReq)
	if err != nil {
		t.Fatalf("replay request: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replay status = %d, want 401", res.StatusCode)
	}
}

func TestTranscodeWindowDemuxStreamRangeURLAndSlotSaturation(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_730_000_100, 0).UTC()
	cfg := testConfig(1) // 1 slot to test saturation cleanly.

	var (
		mu             sync.Mutex
		gotInputBytes  []byte
		gotRangeURL    string
		gotInputWasNil bool
		blockFirst     = make(chan struct{})
		firstEntered   = make(chan struct{})
		holdNext       bool
	)

	execMock := &mockStreamExecutor{
		fn: func(_ context.Context, job workerwire.WindowJobHeader, input io.Reader, emit FrameEmitter) error {
			mu.Lock()
			shouldHold := holdNext
			if holdNext {
				holdNext = false
			}
			mu.Unlock()

			if shouldHold {
				close(firstEntered)
				<-blockFirst
			}

			if job.InputMode == inputModeDemuxStream {
				data, err := io.ReadAll(input)
				if err != nil {
					return err
				}
				mu.Lock()
				gotInputBytes = data
				mu.Unlock()
			} else {
				mu.Lock()
				gotRangeURL = job.SourceRangeURL
				gotInputWasNil = (input == nil)
				mu.Unlock()
			}

			if err := emit(workerwire.SegmentFrame{Index: -1, Data: []byte("ftyp+moov:init.mp4")}); err != nil {
				return err
			}
			for i := 0; i < 3; i++ {
				idx := int32(job.StartSegment + i)
				payload := []byte("moof+mdat:seg" + string(rune('0'+i)))
				if err := emit(workerwire.SegmentFrame{Index: idx, Data: payload}); err != nil {
					return err
				}
			}
			return nil
		},
	}

	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, execMock, testLogger())
	srv.nowFunc = func() time.Time { return now }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Demux-at-Edge streaming transcode: init.mp4 (-1) + seg0..seg2.
	demuxPayload := []byte("demuxed-ebml-window-bytes-0123456789")
	demuxJob := workerwire.WindowJobHeader{
		JobID:          "job-demux-1",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeDemuxStream,
		StartSegment:   0,
		WindowSegments: 3,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			InputFormat:      "matroska",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
		},
	}
	req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", demuxJob, demuxPayload, now)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("demux request: %v", err)
	}
	frames := readAllFrames(t, resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("demux status = %d, want 200", resp.StatusCode)
	}
	if gotFree := resp.Header.Get(workerwire.HeaderWorkerFreeSlots); gotFree != "0" {
		t.Fatalf("200 OK %s = %q, want \"0\" (1-slot worker occupied during execution)", workerwire.HeaderWorkerFreeSlots, gotFree)
	}
	mu.Lock()
	if !bytes.Equal(gotInputBytes, demuxPayload) {
		t.Fatalf("executor input = %q, want %q", gotInputBytes, demuxPayload)
	}
	mu.Unlock()
	if len(frames) != 4 {
		t.Fatalf("got %d frames, want 4 (init + seg0..seg2)", len(frames))
	}
	wantIdx := []int32{-1, 0, 1, 2}
	for i, w := range wantIdx {
		if frames[i].Index != w {
			t.Fatalf("frame[%d].Index = %d, want %d", i, frames[i].Index, w)
		}
	}
	if string(frames[0].Data) != "ftyp+moov:init.mp4" {
		t.Fatalf("init payload = %q", frames[0].Data)
	}

	// 2. Exotic container range_url fallback.
	rangeJob := workerwire.WindowJobHeader{
		JobID:          "job-range-1",
		Mode:           modeAudioCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: "http://edge-node:8096/media/v1/range/ticket-abc",
		StartSegment:   10,
		WindowSegments: 3,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			AudioStreamIndex: 1,
			AudioCodec:       "aac",
		},
	}
	reqRange := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", rangeJob, nil, now)
	respRange, err := http.DefaultClient.Do(reqRange)
	if err != nil {
		t.Fatalf("range_url request: %v", err)
	}
	rangeFrames := readAllFrames(t, respRange.Body)
	respRange.Body.Close()
	if respRange.StatusCode != http.StatusOK {
		t.Fatalf("range_url status = %d, want 200", respRange.StatusCode)
	}
	mu.Lock()
	if !gotInputWasNil || gotRangeURL != rangeJob.SourceRangeURL {
		t.Fatalf("range_url check failed: inputWasNil=%v url=%q", gotInputWasNil, gotRangeURL)
	}
	mu.Unlock()
	if len(rangeFrames) != 4 || rangeFrames[0].Index != -1 || rangeFrames[1].Index != 10 || rangeFrames[3].Index != 12 {
		t.Fatalf("unexpected range_url frames: %+v", rangeFrames)
	}

	// Reject non-HTTP range_url scheme (e.g. file://).
	badRangeJob := rangeJob
	badRangeJob.SourceRangeURL = "file:///etc/passwd"
	reqBad := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", badRangeJob, nil, now)
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("bad range_url request: %v", err)
	}
	respBad.Body.Close()
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-http range_url status = %d, want 400", respBad.StatusCode)
	}

	// 3. Slot saturation returns 503 + Retry-After.
	mu.Lock()
	holdNext = true
	mu.Unlock()

	firstDone := make(chan int, 1)
	go func() {
		r1 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", demuxJob, demuxPayload, now)
		res1, err := http.DefaultClient.Do(r1)
		if err != nil {
			firstDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, res1.Body)
		res1.Body.Close()
		firstDone <- res1.StatusCode
	}()

	<-firstEntered

	// Verify /healthz reports 0 free slots while saturated.
	hResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz while busy: %v", err)
	}
	var h HealthResponse
	_ = json.NewDecoder(hResp.Body).Decode(&h)
	hResp.Body.Close()
	if h.FreeSlots != 0 {
		t.Fatalf("free_slots while busy = %d, want 0", h.FreeSlots)
	}

	// Second concurrent request must get 503 + Retry-After.
	r2 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", demuxJob, demuxPayload, now)
	res2, err := http.DefaultClient.Do(r2)
	if err != nil {
		t.Fatalf("saturated request: %v", err)
	}
	res2.Body.Close()
	if res2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("saturated status = %d, want 503", res2.StatusCode)
	}
	if res2.Header.Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 503 saturation response")
	}
	if gotReason := res2.Header.Get(workerwire.HeaderWorkerReason); gotReason != workerwire.WorkerReasonSlotsBusy {
		t.Fatalf("saturated %s = %q, want %q", workerwire.HeaderWorkerReason, gotReason, workerwire.WorkerReasonSlotsBusy)
	}
	if gotFree := res2.Header.Get(workerwire.HeaderWorkerFreeSlots); gotFree != "0" {
		t.Fatalf("saturated %s = %q, want \"0\"", workerwire.HeaderWorkerFreeSlots, gotFree)
	}

	// Release first job and confirm completion + slot recovery.
	close(blockFirst)
	if code := <-firstDone; code != http.StatusOK {
		t.Fatalf("first job status = %d, want 200", code)
	}
	if srv.FreeSlots() != 1 {
		t.Fatalf("free_slots after release = %d, want 1", srv.FreeSlots())
	}

	// 4. Draining rejects new transcode requests with 503 + Retry-After + draining reason.
	srv.BeginDrain()
	r3 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", demuxJob, demuxPayload, now)
	res3, err := http.DefaultClient.Do(r3)
	if err != nil {
		t.Fatalf("draining request: %v", err)
	}
	res3.Body.Close()
	if res3.StatusCode != http.StatusServiceUnavailable || res3.Header.Get("Retry-After") == "" {
		t.Fatalf("draining status=%d retry-after=%q, want 503 + Retry-After", res3.StatusCode, res3.Header.Get("Retry-After"))
	}
	if gotReason := res3.Header.Get(workerwire.HeaderWorkerReason); gotReason != workerwire.WorkerReasonDraining {
		t.Fatalf("draining %s = %q, want %q", workerwire.HeaderWorkerReason, gotReason, workerwire.WorkerReasonDraining)
	}
	if gotFree := res3.Header.Get(workerwire.HeaderWorkerFreeSlots); gotFree != "0" {
		t.Fatalf("draining %s = %q, want \"0\"", workerwire.HeaderWorkerFreeSlots, gotFree)
	}
}

func TestBuildJobFFmpegArgs(t *testing.T) {
	workerHW := ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     ffmpeg.VendorAMD,
		Decode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8, Chroma: []string{ffmpeg.Chroma420}}},
		Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		Filters:    ffmpeg.FilterCap{ScaleVAAPI: true, DeinterlaceVAAPI: false, VulkanYadif: true},
	}

	// demux_stream must use pipe:0 and file,pipe protocol whitelist, and override with workerHW.
	args, err := buildJobFFmpegArgs(workerwire.WindowJobHeader{
		JobID:     "job-1",
		Mode:      modeWindowCMAF,
		InputMode: inputModeDemuxStream,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			InputFormat:      "matroska",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			SourceCodec:      "h264",
			VideoCodec:       "h264",
			Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendNVENC, DevicePath: "/evil"},
		},
	}, workerHW)
	if err != nil {
		t.Fatalf("buildJobFFmpegArgs demux_stream: %v", err)
	}
	if !slices.Contains(args, "pipe:0") {
		t.Fatalf("expected pipe:0 in args: %v", args)
	}
	if !slices.Contains(args, "file,pipe") {
		t.Fatalf("expected file,pipe whitelist in args: %v", args)
	}
	if !slices.Contains(args, "h264_vaapi") {
		t.Fatalf("expected worker probed h264_vaapi encoder in args: %v", args)
	}

	// range_url must pass URL and expand protocol whitelist to include http/https.
	rangeURL := "http://edge:8096/internal/range/token"
	argsRange, err := buildJobFFmpegArgs(workerwire.WindowJobHeader{
		JobID:          "job-2",
		Mode:           modeAudioCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: rangeURL,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			AudioStreamIndex: 1,
			AudioCodec:       "aac",
		},
	}, workerHW)
	if err != nil {
		t.Fatalf("buildJobFFmpegArgs range_url: %v", err)
	}
	if !slices.Contains(argsRange, rangeURL) {
		t.Fatalf("expected range URL in args: %v", argsRange)
	}
	if !slices.Contains(argsRange, "file,pipe,http,https,tcp,tls,crypto") {
		t.Fatalf("expected expanded HTTP protocol whitelist in args: %v", argsRange)
	}
}

func TestRegistrationHeartbeatAndGracefulUnregisterLifecycle(t *testing.T) {
	controlAuth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("control NewAuthenticator: %v", err)
	}
	workerAuth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("worker NewAuthenticator: %v", err)
	}

	var (
		mu          sync.Mutex
		regCount    int
		hbCount     int
		unregCount  int
		lastRegBody workerwire.RegisterRequest
		authErrors  []error
	)
	gotHeartbeat := make(chan struct{}, 1)
	gotUnreg := make(chan struct{}, 1)

	controlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body.Close()

		wid, err := controlAuth.VerifyRequest(r, sha256Hex(body), time.Now().UTC())
		if err != nil {
			mu.Lock()
			authErrors = append(authErrors, err)
			mu.Unlock()
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workers/register":
			var req workerwire.RegisterRequest
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if wid != req.WorkerID {
				http.Error(w, "worker id mismatch", http.StatusBadRequest)
				return
			}
			regCount++
			lastRegBody = req
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workers/heartbeat":
			hbCount++
			select {
			case gotHeartbeat <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)

		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/workers/worker-test-1":
			unregCount++
			select {
			case gotUnreg <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))
	defer controlSrv.Close()

	cfg := testConfig(2)
	cfg.ControlURL = controlSrv.URL
	cfg.HeartbeatInterval = 20 * time.Millisecond
	cfg.DrainTimeout = 2 * time.Second

	hw := ffmpeg.HardwareMatrix{
		Backend: ffmpeg.BackendSoftware,
	}

	// Simulate an in-flight transcode during graceful shutdown.
	releaseJob := make(chan struct{})
	jobStarted := make(chan struct{})
	execMock := &mockStreamExecutor{
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			close(jobStarted)
			<-releaseJob
			return emit(workerwire.SegmentFrame{Index: -1, Data: []byte("init")})
		},
	}

	workerSrv := NewWorkerServer(cfg, workerAuth, hw, execMock, testLogger())
	workerHTTP := httptest.NewServer(workerSrv.Handler())
	defer workerHTTP.Close()

	cfg.AdvertiseURL = workerHTTP.URL
	loop := NewRegistrationLoop(cfg, workerSrv, workerAuth, controlSrv.Client(), testLogger())

	runCtx, cancelRun := context.WithCancel(context.Background())
	loopDone := make(chan error, 1)
	go func() {
		loopDone <- loop.Run(runCtx)
	}()

	// Wait for at least one heartbeat after initial registration.
	select {
	case <-gotHeartbeat:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for worker heartbeat")
	}

	// Start an in-flight transcode before triggering SIGTERM/cancel.
	jobDone := make(chan int, 1)
	go func() {
		job := workerwire.WindowJobHeader{
			JobID:     "job-drain-1",
			Mode:      modeWindowCMAF,
			InputMode: inputModeDemuxStream,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				VideoCodec:       "h264",
			},
		}
		req := signedTranscodeRequest(t, workerAuth, workerHTTP.URL+"/worker/v1/transcode/window", "edge-1", job, []byte("stream"), time.Now().UTC())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			jobDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		jobDone <- resp.StatusCode
	}()
	<-jobStarted

	// Trigger graceful shutdown.
	cancelRun()

	// Unregister DELETE should arrive promptly even while the in-flight job is still draining.
	select {
	case <-gotUnreg:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DELETE unregister")
	}

	if !workerSrv.IsDraining() {
		t.Fatal("expected worker server to be draining after shutdown cancel")
	}

	// Loop must still be waiting for the in-flight transcode to finish.
	select {
	case err := <-loopDone:
		t.Fatalf("RegistrationLoop returned before in-flight job finished (err=%v)", err)
	case <-time.After(40 * time.Millisecond):
	}

	// Let the in-flight job complete; both job and drain loop must finish cleanly.
	close(releaseJob)
	if code := <-jobDone; code != http.StatusOK {
		t.Fatalf("in-flight job status = %d, want 200", code)
	}
	if err := <-loopDone; err != nil {
		t.Fatalf("RegistrationLoop drain returned error: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(authErrors) > 0 {
		t.Fatalf("control plane observed auth errors: %v", authErrors)
	}
	if regCount != 1 {
		t.Fatalf("register count = %d, want 1", regCount)
	}
	if hbCount < 1 {
		t.Fatalf("heartbeat count = %d, want >= 1", hbCount)
	}
	if unregCount != 1 {
		t.Fatalf("unregister count = %d, want 1", unregCount)
	}
	if lastRegBody.WorkerID != cfg.WorkerID || lastRegBody.AdvertiseURL != cfg.AdvertiseURL || lastRegBody.EncodeSlots != cfg.EncodeSlots {
		t.Fatalf("unexpected register payload: %+v", lastRegBody)
	}
}

func workerTestSampleAVCC() []byte {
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

func workerTestSampleAACASC() []byte {
	return []byte{byte(2<<3) | byte((3>>1)&0x07), byte((3&1)<<7) | byte(2&0x0F)}
}

func buildWorkerSyntheticCMAFStream(t *testing.T, audioOnly bool, startBaseMS int64, fragCount int, fragDurMS int64) []byte {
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
				CodecConfig: workerTestSampleAACASC(),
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
				CodecConfig: workerTestSampleAVCC(),
			},
			{
				TrackID:     2,
				Codec:       cmaf.CodecAAC,
				Timescale:   48000,
				SampleRate:  48000,
				Channels:    2,
				CodecConfig: workerTestSampleAACASC(),
			},
		}
	}

	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	var stream bytes.Buffer
	stream.Write(initBytes)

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

		segBytes, err := cmaf.BuildMediaSegment(uint32(i+1), segTracks)
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", i+1, err)
		}
		stream.Write(segBytes)
	}

	return stream.Bytes()
}

func TestWorkerFakeHelperProcess(t *testing.T) {
	if os.Getenv("GOBY_WORKER_FAKE_HELPER") != "1" {
		return
	}
	data, err := os.ReadFile(os.Getenv("GOBY_WORKER_FAKE_STREAM_PATH"))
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

func newFakeWorkerWarmPoolExecutor(t *testing.T, streamBytes []byte, hw ffmpeg.HardwareMatrix) *WarmPoolExecutor {
	t.Helper()
	dir := t.TempDir()
	dataPath := filepath.Join(dir, "stream.fmp4")
	if err := os.WriteFile(dataPath, streamBytes, 0o600); err != nil {
		t.Fatalf("write synthetic fmp4: %v", err)
	}
	scriptPath := filepath.Join(dir, "fake-helper.sh")
	script := fmt.Sprintf("#!/bin/sh\nGOBY_WORKER_FAKE_HELPER=1 GOBY_WORKER_FAKE_STREAM_PATH=%q exec %q -test.run=^TestWorkerFakeHelperProcess$\n", dataPath, os.Args[0])
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatalf("write fake helper script: %v", err)
	}
	wp := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin: scriptPath,
		PoolSize:  1,
		CacheDir:  filepath.Join(dir, "cache"),
		Hardware:  hw,
	})
	if err := wp.Start(context.Background()); err != nil {
		t.Fatalf("start fake worker warm pool: %v", err)
	}
	t.Cleanup(func() { _ = wp.Close(context.Background()) })
	return wp
}

func parseWorkerEmittedFragment(t *testing.T, initSeg, fragBytes []byte) stream.StreamFragment {
	t.Helper()
	var buf bytes.Buffer
	buf.Write(initSeg)
	buf.Write(fragBytes)
	splitter := stream.NewStreamSplitter(&buf)
	if _, err := splitter.ReadInit(); err != nil {
		t.Fatalf("parseWorkerEmittedFragment ReadInit: %v", err)
	}
	frag, err := splitter.NextFragment()
	if err != nil {
		t.Fatalf("parseWorkerEmittedFragment NextFragment: %v", err)
	}
	return frag
}

func TestFFmpegStreamExecutorSeekedWindowCanonicalTiming(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}

	t.Run("window_cmaf_default_grid_rebases_zero_tfdt_and_sets_sequence", func(t *testing.T) {
		const (
			startSeg  = 7
			gridMS    = int64(4000)
			fragCount = 3
		)
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, false, 0, fragCount, gridMS), swHW)

		var frames []workerwire.SegmentFrame
		err := exec.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-seek-default-grid",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   startSeg,
			WindowSegments: fragCount,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				VideoCodec:       "h264",
				AudioCodec:       "aac",
			},
		}, bytes.NewReader([]byte("demux-input")), func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindow: %v", err)
		}
		if len(frames) != 1+fragCount || frames[0].Index != -1 {
			t.Fatalf("unexpected frames count=%d firstIdx=%d", len(frames), frames[0].Index)
		}

		initSeg := frames[0].Data
		for offset := 0; offset < fragCount; offset++ {
			f := frames[offset+1]
			wantIdx := int32(startSeg + offset)
			if f.Index != wantIdx {
				t.Fatalf("frame[%d].Index = %d, want %d", offset+1, f.Index, wantIdx)
			}
			frag := parseWorkerEmittedFragment(t, initSeg, f.Data)
			wantSeq := uint32(startSeg+offset)*stream.ChunkedSequenceStride + 1
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("seg %d: mfhd.sequence_number = %d, want %d", wantIdx, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("seg %d: tfdt = %d, want %d", wantIdx, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("window_cmaf_prefers_explicit_start_ms", func(t *testing.T) {
		const (
			startSeg        = 5
			explicitStartMS = int64(12000)
			gridMS          = int64(4000)
			fragCount       = 2
		)
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, false, 0, fragCount, gridMS), swHW)

		var frames []workerwire.SegmentFrame
		err := exec.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-seek-explicit-ms",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   startSeg,
			WindowSegments: fragCount,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				StartMS:          explicitStartMS,
				GridDurationMS:   gridMS,
			},
		}, bytes.NewReader([]byte("demux-input")), func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindow: %v", err)
		}

		initSeg := frames[0].Data
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Data)
			wantSeq := uint32(startSeg+offset)*stream.ChunkedSequenceStride + 1
			wantDTS := uint64(explicitStartMS+int64(offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("offset %d: mfhd.sequence_number = %d, want %d", offset, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("offset %d: tfdt = %d, want %d", offset, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("audio_cmaf_rebases_zero_tfdt_with_default_segment_duration", func(t *testing.T) {
		const (
			startSeg  = 10
			gridMS    = int64(4000)
			fragCount = 2
		)
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, true, 0, fragCount, gridMS), swHW)

		var frames []workerwire.SegmentFrame
		err := exec.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-audio-seek",
			Mode:           modeAudioCMAF,
			InputMode:      inputModeRangeURL,
			SourceRangeURL: "http://edge-node:8096/media/v1/range/ticket-1",
			StartSegment:   startSeg,
			WindowSegments: fragCount,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
				AudioStreamIndex: 1,
				AudioCodec:       "aac",
			},
		}, nil, func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindow: %v", err)
		}

		initSeg := frames[0].Data
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Data)
			wantSeq := uint32(startSeg + 1 + offset)
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 48
			if frag.Sequence != wantSeq {
				t.Errorf("offset %d: mfhd.sequence_number = %d, want %d", offset, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("offset %d: tfdt = %d, want %d", offset, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("idempotent_when_ffmpeg_already_honors_output_ts_offset", func(t *testing.T) {
		const (
			startSeg  = 6
			gridMS    = int64(4000)
			fragCount = 2
		)
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, false, int64(startSeg)*gridMS, fragCount, gridMS), swHW)

		var frames []workerwire.SegmentFrame
		err := exec.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-seek-already-anchored",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   startSeg,
			WindowSegments: fragCount,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				VideoCodec:       "h264",
				AudioCodec:       "aac",
				GridDurationMS:   gridMS,
			},
		}, bytes.NewReader([]byte("demux-input")), func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindow: %v", err)
		}

		initSeg := frames[0].Data
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Data)
			wantSeq := uint32(startSeg+offset)*stream.ChunkedSequenceStride + 1
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("offset %d: mfhd.sequence_number = %d, want %d", offset, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("offset %d: tfdt = %d (must not double-shift), want %d", offset, frag.BaseDecodeTime, wantDTS)
			}
		}
	})

	t.Run("negative_start_segment_clamps_to_zero", func(t *testing.T) {
		opts := jobStreamSplitOptions(workerwire.WindowJobHeader{
			Mode:         modeWindowCMAF,
			StartSegment: -3,
			WindowSpec:   &ffmpeg.WindowTranscodeSpec{},
		})
		if opts.AnchorStartMS != 0 || opts.StartSequence != 1 {
			t.Fatalf("unexpected clamped split opts: %+v", opts)
		}
	})
}

func buildWorkerMultiFrameAACStream(t *testing.T, baseStartUnits uint64, chunks, framesPerChunk int) []byte {
	t.Helper()
	initBytes, err := cmaf.BuildInitSegment([]cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: workerTestSampleAACASC(),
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
				Data:     []byte{byte(c), byte(i), 0x11, 0x22, 0x33, 0x44},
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

func TestFFmpegStreamExecutorAudioScheduleAlignment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}

	t.Run("rejects_invalid_segment_schedule", func(t *testing.T) {
		err := validateWindowJob(workerwire.WindowJobHeader{
			JobID:          "bad-sched",
			Mode:           modeAudioCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   0,
			WindowSegments: 2,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
				AudioStreamIndex: 0,
				AudioCodec:       "aac",
			},
			SegmentSchedule: []workerwire.SegmentWindow{
				{StartMS: 5000, EndMS: 4000},
			},
		})
		if err == nil {
			t.Fatal("expected validateWindowJob error for EndMS < StartMS")
		}
	})

	t.Run("synthetic_audio_schedule_aligns_and_honors_window_cap", func(t *testing.T) {
		// 3 chunks of 188 frames (4010.67ms each = 12032ms total), starting at seg 2 (8120ms),
		// with 4 schedule entries (windowSegs=2 + 2 lookahead padding) -> emits init + 2 aligned segments.
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerMultiFrameAACStream(t, 0, 3, 188), swHW)

		var frames []workerwire.SegmentFrame
		err := exec.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-audio-aligned",
			Mode:           modeAudioCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   2,
			WindowSegments: 2,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
				AudioStreamIndex: 0,
				AudioCodec:       "aac",
			},
			SegmentSchedule: []workerwire.SegmentWindow{
				{StartMS: 8120, EndMS: 11960},
				{StartMS: 11960, EndMS: 16240},
				{StartMS: 16240, EndMS: 20100},
				{StartMS: 20100, EndMS: 24000},
			},
		}, bytes.NewReader([]byte("demux-audio")), func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindow: %v", err)
		}
		if len(frames) != 3 || frames[0].Index != -1 || frames[1].Index != 2 || frames[2].Index != 3 {
			t.Fatalf("unexpected emitted frame indices: len=%d", len(frames))
		}

		initSeg := frames[0].Data
		f2 := parseWorkerEmittedFragment(t, initSeg, frames[1].Data)
		f3 := parseWorkerEmittedFragment(t, initSeg, frames[2].Data)

		wantStartUnits := uint64(8120 * 48) // 389760
		if f2.Sequence != 3 || f2.BaseDecodeTime != wantStartUnits {
			t.Fatalf("seg 2 got seq=%d bdt=%d, want seq=3 bdt=%d", f2.Sequence, f2.BaseDecodeTime, wantStartUnits)
		}
		if f3.Sequence != 4 || f3.BaseDecodeTime != f2.BaseDecodeTime+f2.DurationUnits {
			t.Fatalf("seg 3 got seq=%d bdt=%d, want seq=4 bdt=%d", f3.Sequence, f3.BaseDecodeTime, f2.BaseDecodeTime+f2.DurationUnits)
		}
		if f2.DurationMS < 3820 || f2.DurationMS > 3870 {
			t.Fatalf("seg 2 durationMS = %d, want ~3840ms", f2.DurationMS)
		}
		if f3.DurationMS < 4250 || f3.DurationMS > 4310 {
			t.Fatalf("seg 3 durationMS = %d, want ~4280ms", f3.DurationMS)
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
		wavBytes, err := os.ReadFile(wavPath)
		if err != nil {
			t.Fatalf("read wav: %v", err)
		}

		executor := NewWarmPoolExecutor(WarmPoolConfig{
			HelperBin: helperBin,
			PoolSize:  1,
			CacheDir:  filepath.Join(dir, "cache"),
			Hardware:  swHW,
		})
		if err := executor.Start(ctx); err != nil {
			t.Fatalf("WarmPoolExecutor.Start: %v", err)
		}
		defer func() { _ = executor.Close(context.Background()) }()
		var frames []workerwire.SegmentFrame
		err = executor.ExecuteWindow(ctx, workerwire.WindowJobHeader{
			JobID:          "job-real-ffmpeg-audio-align",
			Mode:           modeAudioCMAF,
			InputMode:      inputModeDemuxStream,
			StartSegment:   0,
			WindowSegments: 3,
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
				InputFormat:      "wav",
				AudioStreamIndex: 0,
				AudioCodec:       "aac",
				Channels:         2,
				SampleRate:       48000,
			},
			SegmentSchedule: []workerwire.SegmentWindow{
				{StartMS: 0, EndMS: 3840},
				{StartMS: 3840, EndMS: 8120},
				{StartMS: 8120, EndMS: 12000},
			},
		}, bytes.NewReader(wavBytes), func(frame workerwire.SegmentFrame) error {
			frames = append(frames, workerwire.SegmentFrame{
				Index: frame.Index,
				Data:  append([]byte(nil), frame.Data...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("real ffmpeg ExecuteWindow: %v", err)
		}
		if len(frames) != 4 || frames[0].Index != -1 || frames[1].Index != 0 || frames[2].Index != 1 || frames[3].Index != 2 {
			t.Fatalf("real ffmpeg unexpected frame count=%d", len(frames))
		}
		initSeg := frames[0].Data
		f0 := parseWorkerEmittedFragment(t, initSeg, frames[1].Data)
		f1 := parseWorkerEmittedFragment(t, initSeg, frames[2].Data)
		f2 := parseWorkerEmittedFragment(t, initSeg, frames[3].Data)
		if f0.Sequence != 1 || f1.Sequence != 2 || f2.Sequence != 3 {
			t.Fatalf("real ffmpeg sequences = %d,%d,%d, want 1,2,3", f0.Sequence, f1.Sequence, f2.Sequence)
		}
		if f1.BaseDecodeTime != f0.BaseDecodeTime+f0.DurationUnits || f2.BaseDecodeTime != f1.BaseDecodeTime+f1.DurationUnits {
			t.Fatalf("real ffmpeg non-monotonic tfdt: f0=(%d+%d) f1=(%d+%d) f2=(%d)",
				f0.BaseDecodeTime, f0.DurationUnits, f1.BaseDecodeTime, f1.DurationUnits, f2.BaseDecodeTime)
		}
	})
}

func TestWorkerStreamsPartialChunkFramesImmediatelyOverHTTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	tracks := []cmaf.TrackConfig{
		{
			TrackID:     1,
			Codec:       cmaf.CodecH264,
			Timescale:   90000,
			Width:       1280,
			Height:      720,
			CodecConfig: []byte{0x01, 0x64, 0x00, 0x1f, 0xff, 0xe1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x1f, 0x01, 0x00, 0x02, 0x68, 0xee},
		},
		{
			TrackID:     2,
			Codec:       cmaf.CodecAAC,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			CodecConfig: []byte{0x11, 0x90},
		},
	}
	initBytes, err := cmaf.BuildInitSegment(tracks)
	if err != nil {
		t.Fatalf("BuildInitSegment: %v", err)
	}

	buildChunk := func(chunkIdx int, keyframe bool) []byte {
		vSamples := make([]cmaf.Sample, 15) // 500ms @ 30fps (3000 ticks @ 90kHz)
		for i := range vSamples {
			vSamples[i] = cmaf.Sample{
				Data:     []byte{0x00, 0x00, 0x00, 0x02, 0x65, byte(chunkIdx)},
				Duration: 3000,
				IsSync:   i == 0 && keyframe,
			}
		}
		aSamples := make([]cmaf.Sample, 24)
		for i := range aSamples {
			aSamples[i] = cmaf.Sample{
				Data:     []byte{0xde, 0xad, 0xbe, 0xef},
				Duration: 1000,
				IsSync:   true,
			}
		}
		frag, err := cmaf.BuildMediaSegment(uint32(chunkIdx+1), []cmaf.SegmentTrack{
			{TrackID: 1, Codec: cmaf.CodecH264, BaseMediaDecodeTime: uint64(chunkIdx) * 45000, Samples: vSamples},
			{TrackID: 2, Codec: cmaf.CodecAAC, BaseMediaDecodeTime: uint64(chunkIdx) * 24000, Samples: aSamples},
		})
		if err != nil {
			t.Fatalf("BuildMediaSegment(%d): %v", chunkIdx, err)
		}
		return frag
	}

	releaseRest := make(chan struct{})
	exec := &mockStreamExecutor{
		fn: func(_ context.Context, job workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			pr, pw := io.Pipe()
			go func() {
				defer func() { _ = pw.Close() }()
				_, _ = pw.Write(initBytes)
				// Write Chunk 0 (500ms IDR) immediately, then block before Chunks 1..7.
				_, _ = pw.Write(buildChunk(0, true))
				<-releaseRest
				for ci := 1; ci < 8; ci++ {
					_, _ = pw.Write(buildChunk(ci, false))
				}
			}()
			_, cerr := runCMAFPipeline(pr, job, emit)
			_ = pr.Close()
			return cerr
		},
	}

	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	srv := NewWorkerServer(Config{
		WorkerID:    "worker-chunked",
		EncodeSlots: 2,
	}, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	job := workerwire.WindowJobHeader{
		JobID:          "job-chunked-http",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: "http://edge/media/v1/assets/1/direct",
		StartSegment:   2,
		WindowSegments: 1,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
			GridDurationMS:   4000,
			ChunkDurationMS:  500,
		},
	}
	specRaw, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("marshal job: %v", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/worker/v1/transcode/window", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	httpReq.Header.Set(HeaderJobSpec, string(specRaw))
	if err := auth.SignRequest(httpReq, "edge-1", JobSpecHash(string(specRaw)), time.Now().UTC()); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	resp, err := ts.Client().Do(httpReq)
	if err != nil {
		t.Fatalf("POST /worker/v1/transcode/window: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Read init (-1) and Chunk 0 (partial) BEFORE releasing Chunks 1..7!
	fInit, err := workerwire.ReadSegmentFrame(resp.Body)
	if err != nil || fInit.Index != -1 || !fInit.IsFinal() || !bytes.Equal(fInit.Data, initBytes) {
		t.Fatalf("init frame = {idx:%d final:%v len:%d err:%v}", fInit.Index, fInit.IsFinal(), len(fInit.Data), err)
	}

	chunk0Ch := make(chan struct {
		frame workerwire.SegmentFrame
		err   error
	}, 1)
	go func() {
		f, rerr := workerwire.ReadSegmentFrame(resp.Body)
		chunk0Ch <- struct {
			frame workerwire.SegmentFrame
			err   error
		}{frame: f, err: rerr}
	}()

	var chunk0 workerwire.SegmentFrame
	select {
	case res := <-chunk0Ch:
		if res.err != nil {
			t.Fatalf("read chunk0 frame: %v", res.err)
		}
		chunk0 = res.frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate partial Chunk 0 frame over HTTP before Chunks 1..7 were produced")
	}

	if chunk0.Index != 2 || chunk0.IsFinal() || chunk0.Flags != workerwire.FlagPartialChunk || len(chunk0.Data) == 0 {
		t.Fatalf("chunk0 frame = {idx:%d flags:0x%x final:%v len:%d}, want idx=2 partial non-empty",
			chunk0.Index, chunk0.Flags, chunk0.IsFinal(), len(chunk0.Data))
	}

	// Unblock Chunks 1..7 and read remaining partial frames + finalization frame.
	close(releaseRest)
	var combined bytes.Buffer
	combined.Write(fInit.Data)
	combined.Write(chunk0.Data)
	chunkCount := 1
	sawFinal := false
	sawEndOK := false
	for {
		f, rerr := workerwire.ReadSegmentFrame(resp.Body)
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("ReadSegmentFrame: %v", rerr)
		}
		if f.IsStreamEndOK() {
			sawEndOK = true
			continue
		}
		if f.Index != 2 {
			t.Fatalf("unexpected frame index %d, want 2", f.Index)
		}
		if len(f.Data) > 0 {
			combined.Write(f.Data)
			chunkCount++
		}
		if f.IsFinal() {
			sawFinal = true
		}
	}
	if chunkCount != 8 || !sawFinal || !sawEndOK {
		t.Fatalf("got chunkCount=%d sawFinal=%v sawEndOK=%v, want 8, true, true", chunkCount, sawFinal, sawEndOK)
	}

	// Verify the reassembled 4.0s segment has 8 valid fragments with monotonic seq & tfdt.
	verifySplitter := stream.NewStreamSplitter(&combined)
	if _, err := verifySplitter.ReadInit(); err != nil {
		t.Fatalf("verify ReadInit: %v", err)
	}
	for ci := 0; ci < 8; ci++ {
		frag, ferr := verifySplitter.NextFragment()
		if ferr != nil {
			t.Fatalf("verify frag[%d]: %v", ci, ferr)
		}
		wantSeq := uint32(2)*stream.ChunkedSequenceStride + uint32(ci) + 1
		wantDTS := uint64(8000*90) + uint64(ci)*45000 // StartSegment=2 * 4000ms = 8000ms
		if frag.Sequence != wantSeq || frag.BaseDecodeTime != wantDTS {
			t.Fatalf("frag[%d] = {seq:%d dts:%d}, want {seq:%d dts:%d}",
				ci, frag.Sequence, frag.BaseDecodeTime, wantSeq, wantDTS)
		}
	}
}

func TestWorkerDemuxInputFormatMatroskaPropagation(t *testing.T) {
	swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}

	// 1. Window mode with DemuxInputFormat="matroska" (even when WindowSpec.InputFormat is omitted)
	winJob := workerwire.WindowJobHeader{
		JobID:            "job-mkv-win",
		Mode:             modeWindowCMAF,
		InputMode:        inputModeDemuxStream,
		DemuxInputFormat: "matroska",
		StartSegment:     1,
		WindowSegments:   4,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 2, // preserves original non-remapped MKV TrueHD index!
			StartMS:          4000,
			PreRollMS:        1000,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
		},
	}
	if err := validateWindowJob(winJob); err != nil {
		t.Fatalf("validateWindowJob(matroska window): %v", err)
	}
	args, err := buildJobFFmpegArgs(winJob, swHW)
	if err != nil {
		t.Fatalf("buildJobFFmpegArgs(matroska window): %v", err)
	}
	if gotFmt := extractArgValue(args, "-f"); gotFmt != "matroska" {
		t.Fatalf("expected input -f matroska in FFmpeg args, got %q (args=%v)", gotFmt, args)
	}
	helperPay, err := buildHelperJobStartPayload(winJob, swHW)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload(matroska window): %v", err)
	}
	if helperPay.InputFormat != "matroska" || helperPay.AudioStreamIndex != 2 {
		t.Fatalf("expected helper InputFormat=matroska audio=2, got %+v", helperPay)
	}

	// 2. Audio-only Tier 2 mode with DemuxInputFormat="matroska"
	audJob := workerwire.WindowJobHeader{
		JobID:            "job-mkv-aud",
		Mode:             modeAudioCMAF,
		InputMode:        inputModeDemuxStream,
		DemuxInputFormat: "matroska",
		StartSegment:     0,
		WindowSegments:   4,
		AudioSpec: &ffmpeg.AudioTranscodeSpec{
			AudioStreamIndex: 2,
			AudioCodec:       "aac",
		},
	}
	if err := validateWindowJob(audJob); err != nil {
		t.Fatalf("validateWindowJob(matroska audio): %v", err)
	}
	aArgs, err := buildJobFFmpegArgs(audJob, swHW)
	if err != nil {
		t.Fatalf("buildJobFFmpegArgs(matroska audio): %v", err)
	}
	if gotFmt := extractArgValue(aArgs, "-f"); gotFmt != "matroska" {
		t.Fatalf("expected input -f matroska in audio FFmpeg args, got %q", gotFmt)
	}
	aHelperPay, err := buildHelperJobStartPayload(audJob, swHW)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload(matroska audio): %v", err)
	}
	if aHelperPay.InputFormat != "matroska" {
		t.Fatalf("expected helper audio InputFormat=matroska, got %q", aHelperPay.InputFormat)
	}
}

func extractArgValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

func TestWorkerEmitsFlagStreamErrorAfterHeadersWritten(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_730_000_500, 0).UTC()
	cfg := testConfig(2)

	exec := &mockStreamExecutor{
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			if err := emit(workerwire.SegmentFrame{Index: -1, Data: []byte("init")}); err != nil {
				return err
			}
			return errors.New("ffmpeg crashed mid-window")
		},
	}
	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, nil)
	srv.nowFunc = func() time.Time { return now }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	job := workerwire.WindowJobHeader{
		JobID:          "job-mid-err",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeDemuxStream,
		StartSegment:   0,
		WindowSegments: 2,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		},
	}
	req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "node-1", job, []byte("chunk"), now)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers already sent)", resp.StatusCode)
	}

	f1, err := workerwire.ReadSegmentFrame(resp.Body)
	if err != nil || f1.Index != -1 || string(f1.Data) != "init" {
		t.Fatalf("first frame = %+v err=%v", f1, err)
	}
	f2, err := workerwire.ReadSegmentFrame(resp.Body)
	if err != nil || !f2.IsStreamError() || !strings.Contains(string(f2.Data), "ffmpeg crashed mid-window") {
		t.Fatalf("second frame = %+v err=%v, want FlagStreamError carrying error message", f2, err)
	}
}

func TestWorkerKeyFileReloadAndRequestIDLoggingAndEcho(t *testing.T) {
	dir := t.TempDir()
	sec1 := "worker-reload-secret-epoch-1-aaaaaaaaaaa"
	sec2 := "worker-reload-secret-epoch-2-bbbbbbbbbbb"
	keyFile := filepath.Join(dir, "worker.keys")
	if err := os.WriteFile(keyFile, []byte("1:"+sec1+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile keyFile: %v", err)
	}

	env := map[string]string{
		"GOBY_WORKER_ID":        "worker-rot-1",
		"GOBY_WORKER_KEYS_FILE": keyFile,
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig with GOBY_WORKER_KEYS_FILE: %v", err)
	}
	if cfg.WorkerKeysFile != keyFile {
		t.Fatalf("WorkerKeysFile = %q, want %q", cfg.WorkerKeysFile, keyFile)
	}

	ring1, err := workerwire.ParseKeyRing(cfg.WorkerSharedKeys, cfg.SharedSecret)
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	auth, err := workerwire.NewAuthenticatorWithKeyRing(ring1)
	if err != nil {
		t.Fatalf("NewAuthenticatorWithKeyRing: %v", err)
	}

	var (
		logMu   sync.Mutex
		logBuf  bytes.Buffer
		seenMu  sync.Mutex
		seenExecReqID string
	)
	syncWriter := &lockedBuffer{mu: &logMu, buf: &logBuf}
	logger := slog.New(slog.NewJSONHandler(syncWriter, &slog.HandlerOptions{Level: slog.LevelInfo}))

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	exec := &mockStreamExecutor{
		fn: func(ctx context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			seenMu.Lock()
			seenExecReqID = reqid.FromContext(ctx)
			seenMu.Unlock()
			select {
			case <-inFlightStarted:
			default:
				close(inFlightStarted)
			}
			<-releaseInFlight
			if err := emit(workerwire.SegmentFrame{Index: -1, Data: []byte("init")}); err != nil {
				return err
			}
			return emit(workerwire.SegmentFrame{Index: 0, Data: []byte("seg0")})
		},
	}

	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, logger)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	now := time.Now().UTC()
	job := workerwire.WindowJobHeader{
		JobID:          "job-reqid-rot-1",
		Mode:           modeWindowCMAF,
		InputMode:      inputModeRangeURL,
		SourceRangeURL: "http://edge/media/v1/assets/1/direct",
		StartSegment:   0,
		WindowSegments: 1,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			GridDurationMS:   4000,
			VideoCodec:       "h264",
			AudioCodec:       "aac",
		},
	}

	// Start an in-flight transcode signed with epoch 1 carrying X-Request-Id.
	req1 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", job, nil, now)
	req1.Header.Set(reqid.Header, "trace-worker-job-77")
	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := ts.Client().Do(req1)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	select {
	case <-inFlightStarted:
	case err := <-errCh:
		t.Fatalf("req1 failed before starting executor: %v", err)
	case resp := <-respCh:
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("req1 exited before starting executor: status=%d body=%s", resp.StatusCode, string(body))
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight job to start")
	}

	// While job 1 is in-flight, update key file to epoch 2 (keeping epoch 1) and reload (SIGHUP).
	if err := os.WriteFile(keyFile, []byte("2:"+sec2+",1:"+sec1+"\n"), 0o600); err != nil {
		t.Fatalf("update keyFile: %v", err)
	}
	if err := reloadWorkerKeysFromFile(keyFile, auth, cfg.WorkerID, logger); err != nil {
		t.Fatalf("reloadWorkerKeysFromFile: %v", err)
	}
	if ep, cnt := auth.KeyRingStats(); ep != 2 || cnt != 2 {
		t.Fatalf("worker auth stats after reload = (%d, %d), want (2, 2)", ep, cnt)
	}

	// Release in-flight job 1 and verify it completes cleanly with X-Request-Id echoed.
	close(releaseInFlight)
	select {
	case err := <-errCh:
		t.Fatalf("in-flight job failed across key rotation: %v", err)
	case resp := <-respCh:
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("in-flight job status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get(reqid.Header); got != "trace-worker-job-77" {
			t.Fatalf("worker echoed X-Request-Id = %q, want trace-worker-job-77", got)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
	}
	seenMu.Lock()
	gotExecReqID := seenExecReqID
	seenMu.Unlock()
	if gotExecReqID != "trace-worker-job-77" {
		t.Fatalf("executor context request_id = %q, want trace-worker-job-77", gotExecReqID)
	}

	// Verify structured job logs include request_id and NEVER leak secret material.
	deadline := time.Now().Add(2 * time.Second)
	var logs string
	for time.Now().Before(deadline) {
		logMu.Lock()
		logs = logBuf.String()
		logMu.Unlock()
		if strings.Contains(logs, `"request_id":"trace-worker-job-77"`) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs, `"request_id":"trace-worker-job-77"`) {
		t.Fatalf("expected request_id in worker job logs, got: %s", logs)
	}
	for _, secret := range []string{sec1, sec2} {
		if strings.Contains(logs, secret) {
			t.Fatalf("worker logs leaked secret %q: %s", secret, logs)
		}
	}

	// Verify a new request signed exclusively with epoch-2 secret is accepted after rotation.
	ring2Only, err := workerwire.ParseKeyRing("2:"+sec2, "")
	if err != nil {
		t.Fatalf("ParseKeyRing epoch 2: %v", err)
	}
	clientAuth2, err := workerwire.NewAuthenticatorWithKeyRing(ring2Only)
	if err != nil {
		t.Fatalf("NewAuthenticatorWithKeyRing epoch 2: %v", err)
	}
	req2 := signedTranscodeRequest(t, clientAuth2, ts.URL+"/worker/v1/transcode/window", "edge-1", job, nil, now)
	req2.Header.Set(reqid.Header, "trace-worker-epoch2-88")
	resp2, err := ts.Client().Do(req2)
	if err != nil {
		t.Fatalf("epoch-2 request failed: %v", err)
	}
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusOK || resp2.Header.Get(reqid.Header) != "trace-worker-epoch2-88" {
		t.Fatalf("epoch-2 response status=%d reqid=%q", resp2.StatusCode, resp2.Header.Get(reqid.Header))
	}
}

type lockedBuffer struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func TestWorkerBurnSubtitleBodyPreambleLargeASS(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Unix(1_730_000_900, 0).UTC()
	cfg := testConfig(2)

	// Build a >100 KiB ASS subtitle payload that would exceed the 64 KiB X-Goby-Job-Spec header cap.
	var assBuf bytes.Buffer
	assBuf.WriteString("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n")
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&assBuf, "Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Line %04d styled subtitle text payload\n", i)
	}
	largeASS := assBuf.Bytes()
	if len(largeASS) <= 100<<10 {
		t.Fatalf("test ASS payload len=%d, want >100 KiB", len(largeASS))
	}
	demuxBytes := []byte("RAW-MATROSKA-CLUSTER-STREAM-AFTER-PREAMBLE")

	var (
		mu         sync.Mutex
		gotJob     workerwire.WindowJobHeader
		gotInput   []byte
		gotNilBody bool
	)
	exec := &mockStreamExecutor{
		fn: func(_ context.Context, job workerwire.WindowJobHeader, input io.Reader, emit FrameEmitter) error {
			mu.Lock()
			gotJob = job
			gotNilBody = (input == nil)
			if input != nil {
				data, rerr := io.ReadAll(input)
				if rerr != nil {
					mu.Unlock()
					return rerr
				}
				gotInput = data
			} else {
				gotInput = nil
			}
			mu.Unlock()
			if err := emit(workerwire.SegmentFrame{Index: -1, Data: []byte("init")}); err != nil {
				return err
			}
			return emit(workerwire.SegmentFrame{Index: 0, Data: []byte("seg0")})
		},
	}

	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, nil)
	srv.nowFunc = func() time.Time { return now }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	preamble, err := workerwire.EncodeBurnSubtitlePreamble(largeASS)
	if err != nil {
		t.Fatalf("EncodeBurnSubtitlePreamble: %v", err)
	}

	// 1. demux_stream mode: [4B len][>100 KiB ASS][demux bytes]
	demuxJob := workerwire.WindowJobHeader{
		JobID:              "job-burn-sub-demux",
		Mode:               modeWindowCMAF,
		InputMode:          inputModeDemuxStream,
		DemuxInputFormat:   "matroska",
		StartSegment:       0,
		WindowSegments:     2,
		BurnSubtitleInBody: true,
		BurnSubtitleSHA256: sha256Hex(largeASS),
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			BurnSubtitleExt:  ".ass",
		},
	}
	demuxWire := append(append([]byte(nil), preamble...), demuxBytes...)
	req1 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", demuxJob, demuxWire, now)
	if hdrLen := len(req1.Header.Get(HeaderJobSpec)); hdrLen >= maxJobSpecHeaderBytes {
		t.Fatalf("X-Goby-Job-Spec len=%d must stay below %d", hdrLen, maxJobSpecHeaderBytes)
	}
	resp1, err := ts.Client().Do(req1)
	if err != nil {
		t.Fatalf("POST demux_stream: %v", err)
	}
	defer resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp1.Body)
		t.Fatalf("demux_stream status=%d body=%s", resp1.StatusCode, string(body))
	}
	_, _ = io.Copy(io.Discard, resp1.Body)

	mu.Lock()
	if gotNilBody || !bytes.Equal(gotInput, demuxBytes) {
		t.Fatalf("demux_stream remaining input = (%v, %q), want (false, %q)", gotNilBody, string(gotInput), string(demuxBytes))
	}
	if gotJob.WindowSpec == nil || !bytes.Equal(gotJob.WindowSpec.BurnSubtitleData, largeASS) {
		t.Fatalf("demux_stream BurnSubtitleData len=%d, want %d", len(gotJob.WindowSpec.BurnSubtitleData), len(largeASS))
	}
	mu.Unlock()

	// 2. range_url mode: body contains ONLY the subtitle preamble, executor receives nil input.
	rangeJob := workerwire.WindowJobHeader{
		JobID:              "job-burn-sub-range",
		Mode:               modeWindowCMAF,
		InputMode:          inputModeRangeURL,
		SourceRangeURL:     "http://edge.local/media/v1/assets/1/direct?ticket=tok",
		StartSegment:       0,
		WindowSegments:     2,
		BurnSubtitleInBody: true,
		BurnSubtitleSHA256: sha256Hex(largeASS),
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
			BurnSubtitleExt:  ".ass",
		},
	}
	req2 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", rangeJob, preamble, now)
	resp2, err := ts.Client().Do(req2)
	if err != nil {
		t.Fatalf("POST range_url: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("range_url status=%d body=%s", resp2.StatusCode, string(body))
	}
	_, _ = io.Copy(io.Discard, resp2.Body)

	mu.Lock()
	if !gotNilBody {
		t.Fatal("range_url mode must pass nil input to executor after consuming subtitle preamble")
	}
	if gotJob.WindowSpec == nil || !bytes.Equal(gotJob.WindowSpec.BurnSubtitleData, largeASS) {
		t.Fatalf("range_url BurnSubtitleData len=%d, want %d", len(gotJob.WindowSpec.BurnSubtitleData), len(largeASS))
	}
	mu.Unlock()

	// 3. Digest mismatch rejected with HTTP 400.
	badHashJob := rangeJob
	badHashJob.BurnSubtitleSHA256 = sha256Hex([]byte("different-subtitle"))
	req3 := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", badHashJob, preamble, now)
	resp3, err := ts.Client().Do(req3)
	if err != nil {
		t.Fatalf("POST bad hash: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad hash status=%d, want 400", resp3.StatusCode)
	}

	// 4. WarmPool helperSupportsJob must accept inline text BurnSubtitleData jobs
	//    (which ExecuteWindow materializes into BurnSubtitlePath for Rust video.rs),
	//    while still declining unsupported bitmap overlay BurnSubtitleCodec jobs.
	if !helperSupportsJob(gotJob, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, nil) {
		t.Fatal("helperSupportsJob returned false for inline text BurnSubtitleData job, want true")
	}
	bitmapJob := gotJob
	bitmapSpec := *gotJob.WindowSpec
	bitmapSpec.BurnSubtitleData = nil
	bitmapSpec.BurnSubtitleExt = ""
	bitmapSpec.BurnSubtitleCodec = "pgs"
	bitmapSpec.BurnSubtitleStreamIndex = 3
	bitmapJob.WindowSpec = &bitmapSpec
	if helperSupportsJob(bitmapJob, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, nil) {
		t.Fatal("helperSupportsJob returned true for bitmap PGS BurnSubtitleCodec job, want false")
	}
}

func TestWorkerServerSameSessionSeekPreemptsAndReusesSlot(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Now().UTC()
	cfg := testConfig(1) // single encode slot to prove zero-503 same-session seek reuse

	startedSeg0 := make(chan struct{})
	canceledSeg0 := make(chan struct{})
	releaseContiguous := make(chan struct{})
	startedContig0 := make(chan struct{})

	exec := &mockStreamExecutor{
		fn: func(ctx context.Context, job workerwire.WindowJobHeader, _ io.Reader, emit FrameEmitter) error {
			switch job.JobID {
			case "seek-old-seg0":
				close(startedSeg0)
				<-ctx.Done()
				close(canceledSeg0)
				return ctx.Err()
			case "contig-old-seg0":
				close(startedContig0)
				select {
				case <-releaseContiguous:
				case <-ctx.Done():
					return ctx.Err()
				}
				return emit(workerwire.SegmentFrame{Index: 0, Data: []byte("seg0")})
			default:
				return emit(workerwire.SegmentFrame{Index: int32(job.StartSegment), Data: []byte("ok")})
			}
		},
	}

	srv := NewWorkerServer(cfg, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	makeJob := func(id string, sessionID int64, startSeg int) workerwire.WindowJobHeader {
		return workerwire.WindowJobHeader{
			JobID:          id,
			SessionID:      sessionID,
			StreamKey:      "a42-r1-720p-muxed",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeRangeURL,
			SourceRangeURL: "http://edge/media/42/direct",
			StartSegment:   startSeg,
			WindowSegments: 4,
			WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoStreamIndex: 0, AudioStreamIndex: -1, VideoCodec: "h264"},
		}
	}

	// 1. Occupy the single slot with Session 42 at seg 0.
	oldDone := make(chan int, 1)
	go func() {
		req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", makeJob("seek-old-seg0", 42, 0), nil, now)
		resp, err := ts.Client().Do(req)
		if err != nil {
			oldDone <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		oldDone <- resp.StatusCode
	}()
	<-startedSeg0

	// 2. A DIFFERENT session (Session 99) must still be rejected immediately with 503 slots_busy.
	otherReq := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", makeJob("other-s99", 99, 0), nil, now)
	otherResp, err := ts.Client().Do(otherReq)
	if err != nil {
		t.Fatalf("other session POST: %v", err)
	}
	_ = otherResp.Body.Close()
	if otherResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("other session status=%d, want 503", otherResp.StatusCode)
	}

	// 3. A non-contiguous seek for Session 42 (seg 20) must immediately preempt seg 0
	//    and reuse its slot with HTTP 200 (zero 503 slots_busy).
	seekReq := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", makeJob("seek-new-seg20", 42, 20), nil, now)
	seekResp, err := ts.Client().Do(seekReq)
	if err != nil {
		t.Fatalf("same-session seek POST: %v", err)
	}
	_, _ = io.Copy(io.Discard, seekResp.Body)
	_ = seekResp.Body.Close()
	if seekResp.StatusCode != http.StatusOK {
		t.Fatalf("same-session seek status=%d, want 200", seekResp.StatusCode)
	}
	select {
	case <-canceledSeg0:
	case <-time.After(time.Second):
		t.Fatal("expected obsolete seg0 job to be canceled on same-session seek")
	}
	<-oldDone

	// 4. A contiguous forward prefetch (seg 4 while seg 0..3 is finishing) must NOT
	//    preempt seg 0 and still succeeds via the 50ms slot grace window.
	contigOldStatus := make(chan int, 1)
	go func() {
		req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", makeJob("contig-old-seg0", 42, 0), nil, now)
		resp, err := ts.Client().Do(req)
		if err != nil {
			contigOldStatus <- -1
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		contigOldStatus <- resp.StatusCode
	}()
	<-startedContig0

	go func() {
		time.Sleep(10 * time.Millisecond)
		close(releaseContiguous)
	}()
	prefetchReq := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", makeJob("contig-prefetch-seg4", 42, 4), nil, now)
	prefetchResp, err := ts.Client().Do(prefetchReq)
	if err != nil {
		t.Fatalf("contiguous prefetch POST: %v", err)
	}
	_, _ = io.Copy(io.Discard, prefetchResp.Body)
	_ = prefetchResp.Body.Close()
	if prefetchResp.StatusCode != http.StatusOK {
		t.Fatalf("contiguous prefetch status=%d, want 200", prefetchResp.StatusCode)
	}
	if st := <-contigOldStatus; st != http.StatusOK {
		t.Fatalf("finishing seg0 status=%d, want 200 (must not be canceled by forward prefetch)", st)
	}
}

