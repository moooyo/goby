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
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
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
		EncodeSlots:       slots,
		HeartbeatInterval: 25 * time.Millisecond,
		DrainTimeout:      2 * time.Second,
		HWBackend:         ffmpeg.BackendSoftware,
	}
}

type mockStreamExecutor struct {
	fn func(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error
}

func (m *mockStreamExecutor) ExecuteWindowMediaFrames(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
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

func readAllFrames(t *testing.T, r io.Reader) []mediaframe.Frame {
	t.Helper()
	mr := mediaframe.NewReader(r)
	var frames []mediaframe.Frame
	sawEOS := false
	for {
		f, err := mr.ReadFrame()
		if errors.Is(err, io.EOF) {
			if !sawEOS {
				t.Fatalf("stream ended without TypeEOS terminal frame")
			}
			return frames
		}
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		if f.Header.Type == mediaframe.TypeEOS {
			sawEOS = true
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
	t.Run("missing helper binary safely falls back to software", func(t *testing.T) {
		hw := ProbeHardware(context.Background(), "/nonexistent/goby-gpu-helper-xyz", ffmpeg.BackendVAAPI, "/dev/dri/renderD128")
		if hw.Backend != ffmpeg.BackendSoftware {
			t.Fatalf("backend = %q, want %q", hw.Backend, ffmpeg.BackendSoftware)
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
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			return emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init"))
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
	if res.StatusCode != http.StatusOK || len(frames) != 1 || frames[0].Header.Type != mediaframe.TypeInit {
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
		fn: func(_ context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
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

			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("ftyp+moov:init.mp4")); err != nil {
				return err
			}
			for i := 0; i < 3; i++ {
				idx := uint32(job.StartSegment + i)
				payload := []byte("moof+mdat:seg" + string(rune('0'+i)))
				if err := emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: idx}, payload); err != nil {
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
	if frames[0].Header.Type != mediaframe.TypeInit || string(frames[0].Payload) != "ftyp+moov:init.mp4" {
		t.Fatalf("init frame = %+v payload=%q", frames[0].Header, frames[0].Payload)
	}
	for i := 0; i < 3; i++ {
		if frames[i+1].Header.Type != mediaframe.TypePart || frames[i+1].Header.SegIndex != uint32(i) {
			t.Fatalf("frame[%d] = %+v, want TypePart SegIndex=%d", i+1, frames[i+1].Header, i)
		}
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
	if len(rangeFrames) != 4 || rangeFrames[0].Header.Type != mediaframe.TypeInit || rangeFrames[1].Header.SegIndex != 10 || rangeFrames[3].Header.SegIndex != 12 {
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

	// demux_stream must use workerHW (ignoring untrusted spec.Hardware) and default to mediaframe.v1.
	pay, err := buildHelperJobStartPayload(workerwire.WindowJobHeader{
		JobID:     "job-1",
		Mode:      modeWindowCMAF,
		InputMode: inputModeDemuxStream,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			InputFormat:      "matroska",
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			SourceCodec:      "h264",
			VideoCodec:       "h264",
		},
	}, workerHW)
	if err != nil {
		t.Fatalf("buildHelperJobStartPayload demux_stream: %v", err)
	}
	if pay.InputMode != inputModeDemuxStream || pay.EncodeBackend != ffmpeg.BackendVAAPI {
		t.Fatalf("unexpected demux helper payload: %+v", pay)
	}

	// range_url must pass SourceRangeURL into InputURL.
	rangeURL := "http://edge:8096/internal/range/token"
	payRange, err := buildHelperJobStartPayload(workerwire.WindowJobHeader{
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
		t.Fatalf("buildHelperJobStartPayload range_url: %v", err)
	}
	if payRange.InputURL != rangeURL || payRange.InputMode != inputModeRangeURL {
		t.Fatalf("unexpected range helper payload: %+v", payRange)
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
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			close(jobStarted)
			<-releaseJob
			return emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init"))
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

	var out bytes.Buffer
	fw := mediaframe.NewWriter(&out)
	trackFlag := mediaframe.FlagVideo
	if audioOnly {
		trackFlag = mediaframe.FlagAudio
	}
	_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: trackFlag, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initBytes)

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
		_ = fw.WriteFrame(mediaframe.Header{
			Type:       mediaframe.TypePart,
			Flags:      trackFlag | mediaframe.FlagIDR | mediaframe.FlagFinalPart,
			SegIndex:   uint32(startSeg + i),
			PartIndex:  0,
			StartUS:    fragStartMS * 1000,
			DurationUS: uint32(fragDurMS * 1000),
		}, segBytes)
	}
	_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: trackFlag | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

	return out.Bytes()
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

type workerParsedFragment struct {
	Sequence       uint32
	Timescale      uint32
	BaseDecodeTime uint64
	DurationUnits  uint64
	DurationMS     int64
}

func walkWorkerMP4Boxes(data []byte, fn func(typ string, payload []byte) error) error {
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

func parseWorkerFMP4Fragments(t *testing.T, data []byte) []workerParsedFragment {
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

	var (
		hasMoov bool
		hasMoof bool
		pending workerParsedFragment
		frags   []workerParsedFragment
	)
	if err := walkWorkerMP4Boxes(data, func(typ string, payload []byte) error {
		switch typ {
		case "moov":
			hasMoov = true
			return walkWorkerMP4Boxes(payload, func(ctyp string, cpay []byte) error {
				switch ctyp {
				case "trak":
					var trackID, ts uint32
					var handler string
					if err := walkWorkerMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
						switch ttyp {
						case "tkhd":
							if len(tpay) >= 16 && tpay[0] == 0 {
								trackID = binary.BigEndian.Uint32(tpay[12:16])
							} else if len(tpay) >= 24 && tpay[0] == 1 {
								trackID = binary.BigEndian.Uint32(tpay[20:24])
							}
						case "mdia":
							return walkWorkerMP4Boxes(tpay, func(mtyp string, mpay []byte) error {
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
					return walkWorkerMP4Boxes(cpay, func(mtyp string, mpay []byte) error {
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
		case "moof":
			if !hasMoov {
				return fmt.Errorf("moof before moov")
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
			if err := walkWorkerMP4Boxes(payload, func(ctyp string, cpay []byte) error {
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
					if err := walkWorkerMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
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
			pending = workerParsedFragment{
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
			frags = append(frags, pending)
			hasMoof = false
		}
		return nil
	}); err != nil {
		t.Fatalf("parseWorkerFMP4Fragments: %v", err)
	}
	return frags
}

func parseWorkerEmittedFragment(t *testing.T, initSeg, fragBytes []byte) workerParsedFragment {
	t.Helper()
	payload := fragBytes
	if len(fragBytes) >= mediaframe.HeaderSize && fragBytes[0] == mediaframe.Magic[0] && fragBytes[1] == mediaframe.Magic[1] {
		_, decoded, err := mediaframe.DecodeFrameBytes(fragBytes)
		if err != nil {
			t.Fatalf("parseWorkerEmittedFragment DecodeFrameBytes: %v", err)
		}
		payload = decoded
	}
	var buf bytes.Buffer
	buf.Write(initSeg)
	buf.Write(payload)
	frags := parseWorkerFMP4Fragments(t, buf.Bytes())
	if len(frags) == 0 {
		t.Fatal("parseWorkerEmittedFragment: no fragments found")
	}
	return frags[0]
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
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, false, int64(startSeg)*gridMS, fragCount, gridMS), swHW)

		var frames []mediaframe.Frame
		err := exec.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, bytes.NewReader([]byte("demux-input")), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindowMediaFrames: %v", err)
		}
		if len(frames) != 1+fragCount || frames[0].Header.Type != mediaframe.TypeInit {
			t.Fatalf("unexpected frames count=%d firstType=%d", len(frames), frames[0].Header.Type)
		}

		initSeg := frames[0].Payload
		for offset := 0; offset < fragCount; offset++ {
			f := frames[offset+1]
			wantIdx := uint32(startSeg + offset)
			if f.Header.Type != mediaframe.TypePart || f.Header.SegIndex != wantIdx {
				t.Fatalf("frame[%d] = %+v, want TypePart SegIndex=%d", offset+1, f.Header, wantIdx)
			}
			frag := parseWorkerEmittedFragment(t, initSeg, f.Payload)
			wantSeq := uint32(startSeg + offset + 1)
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
			startSeg        = 3
			explicitStartMS = int64(12000)
			gridMS          = int64(4000)
			fragCount       = 2
		)
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, false, explicitStartMS, fragCount, gridMS), swHW)

		var frames []mediaframe.Frame
		err := exec.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, bytes.NewReader([]byte("demux-input")), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindowMediaFrames: %v", err)
		}

		initSeg := frames[0].Payload
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Payload)
			wantSeq := uint32(startSeg + offset + 1)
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
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerSyntheticCMAFStream(t, true, int64(startSeg)*gridMS, fragCount, gridMS), swHW)

		var frames []mediaframe.Frame
		err := exec.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, nil, func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindowMediaFrames: %v", err)
		}

		initSeg := frames[0].Payload
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Payload)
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

		var frames []mediaframe.Frame
		err := exec.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, bytes.NewReader([]byte("demux-input")), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindowMediaFrames: %v", err)
		}

		initSeg := frames[0].Payload
		for offset := 0; offset < fragCount; offset++ {
			frag := parseWorkerEmittedFragment(t, initSeg, frames[offset+1].Payload)
			wantSeq := uint32(startSeg + offset + 1)
			wantDTS := uint64(int64(startSeg+offset)*gridMS) * 90
			if frag.Sequence != wantSeq {
				t.Errorf("offset %d: mfhd.sequence_number = %d, want %d", offset, frag.Sequence, wantSeq)
			}
			if frag.BaseDecodeTime != wantDTS {
				t.Errorf("offset %d: tfdt = %d (must not double-shift), want %d", offset, frag.BaseDecodeTime, wantDTS)
			}
		}
	})
}

func buildWorkerAlignedAudioMediaFrameStream(t *testing.T, startSeg int, schedule []workerwire.SegmentWindow) []byte {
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
		sched := []workerwire.SegmentWindow{
			{StartMS: 8120, EndMS: 11960},
			{StartMS: 11960, EndMS: 16240},
			{StartMS: 16240, EndMS: 20100},
			{StartMS: 20100, EndMS: 24000},
		}
		exec := newFakeWorkerWarmPoolExecutor(t, buildWorkerAlignedAudioMediaFrameStream(t, 2, sched), swHW)

		var frames []mediaframe.Frame
		err := exec.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, bytes.NewReader([]byte("demux-audio")), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("ExecuteWindowMediaFrames: %v", err)
		}
		if len(frames) != 3 || frames[0].Header.Type != mediaframe.TypeInit || frames[1].Header.SegIndex != 2 || frames[2].Header.SegIndex != 3 {
			t.Fatalf("unexpected emitted frame indices: len=%d", len(frames))
		}

		initSeg := frames[0].Payload
		f2 := parseWorkerEmittedFragment(t, initSeg, frames[1].Payload)
		f3 := parseWorkerEmittedFragment(t, initSeg, frames[2].Payload)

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
		var frames []mediaframe.Frame
		err = executor.ExecuteWindowMediaFrames(ctx, workerwire.WindowJobHeader{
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
		}, bytes.NewReader(wavBytes), func(hdr mediaframe.Header, payload []byte) error {
			frames = append(frames, mediaframe.Frame{
				Header:  hdr,
				Payload: append([]byte(nil), payload...),
			})
			return nil
		})
		if err != nil {
			t.Fatalf("real ffmpeg ExecuteWindowMediaFrames: %v", err)
		}
		if len(frames) != 4 || frames[0].Header.Type != mediaframe.TypeInit || frames[1].Header.SegIndex != 0 || frames[2].Header.SegIndex != 1 || frames[3].Header.SegIndex != 2 {
			t.Fatalf("real ffmpeg unexpected frame count=%d", len(frames))
		}
		initSeg := frames[0].Payload
		f0 := parseWorkerEmittedFragment(t, initSeg, frames[1].Payload)
		f1 := parseWorkerEmittedFragment(t, initSeg, frames[2].Payload)
		f2 := parseWorkerEmittedFragment(t, initSeg, frames[3].Payload)
		// Canonical per-segment mfhd.sequence_number stride is 64 (seg_index*64 + 1 + part_index).
		const wantSeq0, wantSeq1, wantSeq2 uint32 = 1, 65, 129
		if f0.Sequence != wantSeq0 || f1.Sequence != wantSeq1 || f2.Sequence != wantSeq2 {
			t.Fatalf("real ffmpeg sequences = %d,%d,%d, want %d,%d,%d",
				f0.Sequence, f1.Sequence, f2.Sequence, wantSeq0, wantSeq1, wantSeq2)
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
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRest) }) }
	defer release()
	exec := &mockStreamExecutor{
		fn: func(_ context.Context, job workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			pr, pw := io.Pipe()
			go func() {
				defer func() { _ = pw.Close() }()
				fw := mediaframe.NewWriter(pw)
				_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, initBytes)
				// Write Chunk 0 (500ms IDR) immediately, then block before Chunks 1..7.
				_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, SegIndex: uint32(job.StartSegment), PartIndex: 0, StartUS: int64(job.StartSegment) * 4_000_000, DurationUS: 500_000}, buildChunk(0, true))
				<-releaseRest
				for ci := 1; ci < 8; ci++ {
					flags := mediaframe.FlagVideo
					if ci == 7 {
						flags |= mediaframe.FlagFinalPart
					}
					_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: flags, SegIndex: uint32(job.StartSegment), PartIndex: uint16(ci), StartUS: int64(job.StartSegment)*4_000_000 + int64(ci)*500_000, DurationUS: 500_000}, buildChunk(ci, false))
				}
				_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagVideo | mediaframe.FlagFinalPart, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)
			}()
			_, cerr := runCMAFPipelineMediaFrames(pr, job, emit)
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
	mr := mediaframe.NewReader(resp.Body)
	fInit, err := mr.ReadFrame()
	if err != nil || fInit.Header.Type != mediaframe.TypeInit || !bytes.Equal(fInit.Payload, initBytes) {
		t.Fatalf("init frame = {hdr:%+v len:%d err:%v}", fInit.Header, len(fInit.Payload), err)
	}

	chunk0Ch := make(chan struct {
		frame mediaframe.Frame
		err   error
	}, 1)
	go func() {
		f, rerr := mr.ReadFrame()
		chunk0Ch <- struct {
			frame mediaframe.Frame
			err   error
		}{frame: f, err: rerr}
	}()

	var chunk0 mediaframe.Frame
	select {
	case res := <-chunk0Ch:
		if res.err != nil {
			t.Fatalf("read chunk0 frame: %v", res.err)
		}
		chunk0 = res.frame
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for immediate partial Chunk 0 frame over HTTP before Chunks 1..7 were produced")
	}

	hdr0 := chunk0.Header
	pay0 := chunk0.Payload
	if hdr0.Type != mediaframe.TypePart || hdr0.SegIndex != 2 || hdr0.PartIndex != 0 || hdr0.IsFinalPart() || !hdr0.IsIDR() || hdr0.DurationUS != 500_000 || len(pay0) == 0 {
		t.Fatalf("unexpected chunk0 mediaframe header: %+v len=%d", hdr0, len(pay0))
	}

	// Unblock Chunks 1..7 and read remaining partial frames + finalization frame.
	release()
	var combined bytes.Buffer
	combined.Write(fInit.Payload)
	combined.Write(pay0)
	chunkCount := 1
	sawFinal := false
	sawEndOK := false
	for {
		f, rerr := mr.ReadFrame()
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			t.Fatalf("ReadFrame: %v", rerr)
		}
		if f.Header.Type == mediaframe.TypeEOS {
			sawEndOK = true
			continue
		}
		if f.Header.SegIndex != 2 {
			t.Fatalf("unexpected frame seg index %d, want 2", f.Header.SegIndex)
		}
		if len(f.Payload) > 0 {
			if f.Header.Type != mediaframe.TypePart {
				t.Fatalf("expected TypePart on part %d, got %+v", chunkCount, f.Header)
			}
			if int(f.Header.PartIndex) != chunkCount {
				t.Fatalf("part %d header PartIndex = %d", chunkCount, f.Header.PartIndex)
			}
			combined.Write(f.Payload)
			chunkCount++
		}
		if f.Header.IsFinalPart() || f.Header.Type == mediaframe.TypeSegDone {
			sawFinal = true
		}
	}
	if chunkCount != 8 || !sawFinal || !sawEndOK {
		t.Fatalf("got chunkCount=%d sawFinal=%v sawEndOK=%v, want 8, true, true", chunkCount, sawFinal, sawEndOK)
	}

	// Verify the reassembled 4.0s segment has 8 valid fragments with monotonic seq & tfdt.
	frags := parseWorkerFMP4Fragments(t, combined.Bytes())
	if len(frags) != 8 {
		t.Fatalf("verify fragment count = %d, want 8", len(frags))
	}
	for ci, frag := range frags {
		wantSeq := uint32(ci + 1)
		wantDTS := uint64(ci) * 45000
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
		fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init")); err != nil {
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

	mr := mediaframe.NewReader(resp.Body)
	f1, err := mr.ReadFrame()
	if err != nil || f1.Header.Type != mediaframe.TypeInit || string(f1.Payload) != "init" {
		t.Fatalf("first frame = %+v err=%v", f1, err)
	}
	f2, err := mr.ReadFrame()
	if err != nil || f2.Header.Type != mediaframe.TypeError {
		t.Fatalf("second frame = %+v err=%v, want TypeError", f2, err)
	}
	ep, derr := mediaframe.DecodeErrorPayload(f2.Payload)
	if derr != nil || !strings.Contains(ep.Message, "ffmpeg crashed mid-window") {
		t.Fatalf("second frame error payload = (%+v, %v), want error containing 'ffmpeg crashed mid-window'", ep, derr)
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
		fn: func(ctx context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
			seenMu.Lock()
			seenExecReqID = reqid.FromContext(ctx)
			seenMu.Unlock()
			select {
			case <-inFlightStarted:
			default:
				close(inFlightStarted)
			}
			<-releaseInFlight
			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init")); err != nil {
				return err
			}
			return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: 0}, []byte("seg0"))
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
		fn: func(_ context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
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
			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init")); err != nil {
				return err
			}
			return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: 0}, []byte("seg0"))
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

	// 4. WarmPool helperSupportsJob must match local HelperPoolRunner parity:
	//    accept inline text BurnSubtitleData and Rust-supported bitmap subtitles
	//    (PGS/VobSub/DVBSub), while declining unsupported bitmap codecs (e.g. xsub).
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
	if !helperSupportsJob(bitmapJob, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, nil) {
		t.Fatal("helperSupportsJob returned false for Rust-supported bitmap PGS BurnSubtitleCodec job, want true")
	}
	unsupportedBitmapJob := gotJob
	unsupportedBitmapSpec := *gotJob.WindowSpec
	unsupportedBitmapSpec.BurnSubtitleData = nil
	unsupportedBitmapSpec.BurnSubtitleExt = ""
	unsupportedBitmapSpec.BurnSubtitleCodec = "xsub"
	unsupportedBitmapSpec.BurnSubtitleStreamIndex = 3
	unsupportedBitmapJob.WindowSpec = &unsupportedBitmapSpec
	if helperSupportsJob(unsupportedBitmapJob, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, nil) {
		t.Fatal("helperSupportsJob returned true for unsupported bitmap xsub BurnSubtitleCodec job, want false")
	}
}

func TestWorkerServerDemuxStreamFullDuplexNoTruncation(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

	const (
		initReadBytes = 64 << 10
		totalBodySize = 4 << 20
	)
	expectedBody := bytes.Repeat([]byte("ABCDEF0123456789"), totalBodySize/16)

	var (
		gotReadBytes int
		gotHash      string
		readErr      error
	)
	exec := &mockStreamExecutor{
		fn: func(ctx context.Context, job workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
			if input == nil {
				return errors.New("expected non-nil demux_stream input")
			}
			// Read only the first 64 KiB (like fMP4 init + start of seg 0), then
			// immediately emit TypeInit (which calls w.WriteHeader(200) + Flush()).
			// Without http.ResponseController.EnableFullDuplex(), Go's HTTP/1.1
			// server closes r.Body here and truncates the remaining ~3.94 MiB.
			head := make([]byte, initReadBytes)
			if _, err := io.ReadFull(input, head); err != nil {
				readErr = fmt.Errorf("read initial %d bytes: %w", initReadBytes, err)
				return readErr
			}
			if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("init-bytes")); err != nil {
				return err
			}

			// Now drain the remaining ~3.94 MiB AFTER response headers flushed.
			rest, err := io.ReadAll(input)
			gotReadBytes = len(head) + len(rest)
			if err != nil {
				readErr = fmt.Errorf("drain remaining body after WriteHeader: %w", err)
				return readErr
			}
			full := append(head, rest...)
			gotHash = sha256Hex(full)
			return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: 0}, []byte("seg-0-bytes"))
		},
	}

	srv := NewWorkerServer(Config{WorkerID: "w-duplex", EncodeSlots: 2}, auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, nil)
	srv.nowFunc = func() time.Time { return now }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	job := workerwire.WindowJobHeader{
		JobID:            "job-full-duplex",
		Mode:             modeWindowCMAF,
		InputMode:        inputModeDemuxStream,
		DemuxInputFormat: "mp4",
		StartSegment:     0,
		WindowSegments:   2,
		WindowSpec: &ffmpeg.WindowTranscodeSpec{
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			VideoCodec:       "h264",
		},
	}
	specJSON, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("marshal job: %v", err)
	}

	// Stream the 4 MiB body via io.Pipe so the writer cannot finish before the
	// server flushes HTTP 200 headers + TypeInit.
	pr, pw := io.Pipe()
	writeDone := make(chan error, 1)
	go func() {
		_, werr := pw.Write(expectedBody)
		_ = pw.Close()
		writeDone <- werr
	}()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/worker/v1/transcode/window", pr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set(HeaderJobSpec, string(specJSON))
	if err := auth.SignRequest(req, "edge-1", JobSpecHash(string(specJSON)), now); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST demux_stream: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
	}

	var gotFrames []int32
	var gotEndOK bool
	mr := mediaframe.NewReader(resp.Body)
	for {
		fr, ferr := mr.ReadFrame()
		if errors.Is(ferr, io.EOF) {
			break
		}
		if ferr != nil {
			t.Fatalf("ReadFrame: %v", ferr)
		}
		if fr.Header.Type == mediaframe.TypeError {
			t.Fatalf("unexpected TypeError: %s", string(fr.Payload))
		}
		if fr.Header.Type == mediaframe.TypeEOS {
			gotEndOK = true
			break
		}
		if fr.Header.Type == mediaframe.TypeInit {
			gotFrames = append(gotFrames, -1)
		} else {
			gotFrames = append(gotFrames, int32(fr.Header.SegIndex))
		}
	}
	if werr := <-writeDone; werr != nil {
		t.Fatalf("request body pipe write error: %v", werr)
	}
	if readErr != nil {
		t.Fatalf("worker read error: %v", readErr)
	}
	if !gotEndOK {
		t.Fatal("missing FlagStreamEndOK")
	}
	if len(gotFrames) != 2 || gotFrames[0] != -1 || gotFrames[1] != 0 {
		t.Fatalf("got frames %v, want [-1 0]", gotFrames)
	}
	if gotReadBytes != totalBodySize {
		t.Fatalf("worker received %d bytes, want %d (truncated mid-stream!)", gotReadBytes, totalBodySize)
	}
	wantHash := sha256Hex(expectedBody)
	if gotHash != wantHash {
		t.Fatalf("worker body sha256=%s, want %s", gotHash, wantHash)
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
		fn: func(ctx context.Context, job workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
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
				return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: 0}, []byte("seg0"))
			default:
				return emit(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagFinalPart, SegIndex: uint32(job.StartSegment)}, []byte("ok"))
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

func TestLoadConfigHelperSessionsDefaultAndVideoToolbox(t *testing.T) {
	baseEnv := func(overrides map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := overrides[k]; ok {
				return v
			}
			if k == "GOBY_WORKER_SHARED_SECRET" {
				return testSharedSecret
			}
			return ""
		}
	}

	explicitCfg, err := LoadConfig(baseEnv(map[string]string{
		"GOBY_WORKER_HW_BACKEND": ffmpeg.BackendVideoToolbox,
	}))
	if err != nil {
		t.Fatalf("LoadConfig videotoolbox: %v", err)
	}
	if explicitCfg.HWBackend != ffmpeg.BackendVideoToolbox {
		t.Fatalf("worker HWBackend = %q, want %q", explicitCfg.HWBackend, ffmpeg.BackendVideoToolbox)
	}
}

func TestWorkerVerbatimMediaFrameV1StreamingAndH2C(t *testing.T) {
	auth, err := workerwire.NewAuthenticator([]byte(testSharedSecret))
	if err != nil {
		t.Fatalf("NewAuthenticator: %v", err)
	}
	now := time.Now().UTC()

	t.Run("warm_pool_verbatim_mediaframe_v1_zero_copy", func(t *testing.T) {
		var helperOut bytes.Buffer
		fw := mediaframe.NewWriter(&helperOut)
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeInit, Flags: mediaframe.FlagVideo, StreamEpoch: 7, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT-BOX"))
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, StreamEpoch: 7, SegIndex: 2, PartIndex: 0, StartUS: 8_000_000, DurationUS: 500_000}, []byte("PART-0"))
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo, StreamEpoch: 7, SegIndex: 2, PartIndex: 1, StartUS: 8_500_000, DurationUS: 500_000}, []byte("PART-1"))
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeSegDone, Flags: mediaframe.FlagVideo, StreamEpoch: 7, SegIndex: 2, PartIndex: mediaframe.NoPart}, nil)
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypePart, Flags: mediaframe.FlagVideo | mediaframe.FlagIDR, StreamEpoch: 7, SegIndex: 3, PartIndex: 0, StartUS: 12_000_000, DurationUS: 500_000}, []byte("PART-SEG3-BEYOND-WINDOW"))
		_ = fw.WriteFrame(mediaframe.Header{Type: mediaframe.TypeEOS, Flags: mediaframe.FlagFinalPart, StreamEpoch: 7, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, nil)

		wp := newFakeWorkerWarmPoolExecutor(t, helperOut.Bytes(), ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware})
		srv := NewWorkerServer(testConfig(2), auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, wp, testLogger())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		job := workerwire.WindowJobHeader{
			JobID:          "job-verbatim-mf",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeRangeURL,
			SourceRangeURL: "http://edge/media/v1/assets/1/direct",
			StartSegment:   2,
			WindowSegments: 1,
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				VideoCodec:       "h264",
				GridDurationMS:   4000,
				ChunkDurationMS:  500,
			},
		}
		req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", job, nil, now)
		req.Header.Set("Accept", mediaframe.ContentType)

		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST verbatim mediaframe: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			t.Fatalf("status=%d body=%s", resp.StatusCode, string(body))
		}
		if ct := resp.Header.Get("Content-Type"); ct != mediaframe.ContentType {
			t.Fatalf("Content-Type = %q, want %q", ct, mediaframe.ContentType)
		}

		// Decode directly with mediaframe.NewReader (proving zero workerwire wrapper!).
		mr := mediaframe.NewReader(resp.Body)
		var frames []mediaframe.Frame
		for {
			f, rerr := mr.ReadFrame()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				t.Fatalf("mediaframe.ReadFrame: %v", rerr)
			}
			frames = append(frames, f)
		}
		if len(frames) != 5 {
			t.Fatalf("got %d mediaframe frames, want 5 (TypeInit, TypePart*2, TypeSegDone, TypeEOS): %+v", len(frames), frames)
		}
		if frames[0].Header.Type != mediaframe.TypeInit || string(frames[0].Payload) != "INIT-BOX" {
			t.Fatalf("frame[0] = %+v %q", frames[0].Header, frames[0].Payload)
		}
		if frames[1].Header.Type != mediaframe.TypePart || frames[1].Header.SegIndex != 2 || frames[1].Header.PartIndex != 0 || !frames[1].Header.IsIDR() || frames[1].Header.DurationUS != 500_000 || string(frames[1].Payload) != "PART-0" {
			t.Fatalf("frame[1] = %+v %q", frames[1].Header, frames[1].Payload)
		}
		if frames[2].Header.Type != mediaframe.TypePart || frames[2].Header.SegIndex != 2 || frames[2].Header.PartIndex != 1 || frames[2].Header.IsFinalPart() || string(frames[2].Payload) != "PART-1" {
			t.Fatalf("frame[2] = %+v %q", frames[2].Header, frames[2].Payload)
		}
		if frames[3].Header.Type != mediaframe.TypeSegDone || frames[3].Header.SegIndex != 2 || len(frames[3].Payload) != 0 {
			t.Fatalf("frame[3] = %+v len=%d", frames[3].Header, len(frames[3].Payload))
		}
		if frames[4].Header.Type != mediaframe.TypeEOS {
			t.Fatalf("frame[4] = %+v, want TypeEOS", frames[4].Header)
		}
	})

	t.Run("mid_stream_error_emits_TypeError_in_mediaframe_mode", func(t *testing.T) {
		exec := &mockStreamExecutor{
			fn: func(_ context.Context, _ workerwire.WindowJobHeader, _ io.Reader, emit MediaFrameEmitter) error {
				if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT")); err != nil {
					return err
				}
				return errors.New("vaapi surface lost mid-window")
			},
		}
		srv := NewWorkerServer(testConfig(2), auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, testLogger())
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()

		job := workerwire.WindowJobHeader{
			JobID:          "job-mf-err",
			Mode:           modeWindowCMAF,
			InputMode:      inputModeRangeURL,
			SourceRangeURL: "http://edge/media/v1/assets/1/direct",
			StartSegment:   0,
			WindowSegments: 1,
			WindowSpec:     &ffmpeg.WindowTranscodeSpec{VideoStreamIndex: 0, AudioStreamIndex: -1, VideoCodec: "h264"},
		}
		req := signedTranscodeRequest(t, auth, ts.URL+"/worker/v1/transcode/window", "edge-1", job, nil, now)
		req.Header.Set("Accept", mediaframe.ContentType)

		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST error test: %v", err)
		}
		defer resp.Body.Close()

		mr := mediaframe.NewReader(resp.Body)
		f0, err := mr.ReadFrame()
		if err != nil || f0.Header.Type != mediaframe.TypeInit {
			t.Fatalf("f0 = (%+v, %v), want TypeInit", f0.Header, err)
		}
		f1, err := mr.ReadFrame()
		if err != nil || f1.Header.Type != mediaframe.TypeError {
			t.Fatalf("f1 = (%+v, %v), want TypeError", f1.Header, err)
		}
		ep, err := mediaframe.DecodeErrorPayload(f1.Payload)
		if err != nil || !strings.Contains(ep.Message, "vaapi surface lost mid-window") {
			t.Fatalf("TypeError payload = (%+v, %v)", ep, err)
		}
	})

	t.Run("h2c_full_duplex_demux_stream_verbatim_mediaframe", func(t *testing.T) {
		const totalBodySize = 1 << 20
		expectedBody := bytes.Repeat([]byte("H2C-DUPLEX-FRAME"), totalBodySize/16)

		var gotProtoMajor int
		exec := &mockStreamExecutor{
			fn: func(_ context.Context, _ workerwire.WindowJobHeader, input io.Reader, emit MediaFrameEmitter) error {
				head := make([]byte, 32<<10)
				if _, err := io.ReadFull(input, head); err != nil {
					return err
				}
				if err := emit(mediaframe.Header{Type: mediaframe.TypeInit, SegIndex: mediaframe.NoSegment, PartIndex: mediaframe.NoPart}, []byte("INIT-H2C")); err != nil {
					return err
				}
				rest, err := io.ReadAll(input)
				if err != nil {
					return err
				}
				if !bytes.Equal(append(head, rest...), expectedBody) {
					return errors.New("h2c demux_stream body mismatch")
				}
				if err := emit(mediaframe.Header{
					Type:       mediaframe.TypePart,
					Flags:      mediaframe.FlagVideo | mediaframe.FlagIDR,
					SegIndex:   0,
					PartIndex:  0,
					DurationUS: 500_000,
				}, []byte("H2C-PART-0")); err != nil {
					return err
				}
				return emit(mediaframe.Header{Type: mediaframe.TypeSegDone, SegIndex: 0, PartIndex: mediaframe.NoPart}, nil)
			},
		}
		srv := NewWorkerServer(testConfig(2), auth, ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}, exec, testLogger())
		wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotProtoMajor = r.ProtoMajor
			srv.Handler().ServeHTTP(w, r)
		})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("net.Listen: %v", err)
		}
		httpSrv := newWorkerHTTPServer(ln.Addr().String(), wrapped)
		go func() { _ = httpSrv.Serve(ln) }()
		defer func() { _ = httpSrv.Close() }()

		clientProtos := new(http.Protocols)
		clientProtos.SetUnencryptedHTTP2(true)
		h2cClient := &http.Client{
			Transport: &http.Transport{Protocols: clientProtos},
		}
		defer h2cClient.CloseIdleConnections()

		job := workerwire.WindowJobHeader{
			JobID:            "job-h2c-duplex",
			Mode:             modeWindowCMAF,
			InputMode:        inputModeDemuxStream,
			DemuxInputFormat: "mp4",
			StartSegment:     0,
			WindowSegments:   1,
			WindowSpec:       &ffmpeg.WindowTranscodeSpec{VideoStreamIndex: 0, AudioStreamIndex: -1, VideoCodec: "h264"},
		}
		specRaw, err := json.Marshal(job)
		if err != nil {
			t.Fatalf("marshal job: %v", err)
		}
		pr, pw := io.Pipe()
		writeErrCh := make(chan error, 1)
		go func() {
			_, werr := pw.Write(expectedBody)
			_ = pw.Close()
			writeErrCh <- werr
		}()
		req, err := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/worker/v1/transcode/window", pr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Accept", mediaframe.ContentType)
		req.Header.Set(HeaderJobSpec, string(specRaw))
		if err := auth.SignRequest(req, "edge-1", JobSpecHash(string(specRaw)), now); err != nil {
			t.Fatalf("SignRequest: %v", err)
		}

		resp, err := h2cClient.Do(req)
		if err != nil {
			t.Fatalf("h2c POST: %v", err)
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || gotProtoMajor != 2 {
			t.Fatalf("h2c response status=%d resp.ProtoMajor=%d srv.ProtoMajor=%d", resp.StatusCode, resp.ProtoMajor, gotProtoMajor)
		}
		if ct := resp.Header.Get("Content-Type"); ct != mediaframe.ContentType {
			t.Fatalf("h2c Content-Type = %q, want %q", ct, mediaframe.ContentType)
		}

		mr := mediaframe.NewReader(resp.Body)
		var types []mediaframe.FrameType
		for {
			f, rerr := mr.ReadFrame()
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				t.Fatalf("h2c ReadFrame: %v", rerr)
			}
			types = append(types, f.Header.Type)
		}
		if werr := <-writeErrCh; werr != nil {
			t.Fatalf("h2c body write err: %v", werr)
		}
		wantTypes := []mediaframe.FrameType{mediaframe.TypeInit, mediaframe.TypePart, mediaframe.TypeSegDone, mediaframe.TypeEOS}
		if len(types) != len(wantTypes) {
			t.Fatalf("h2c frame types = %v, want %v", types, wantTypes)
		}
		for i := range wantTypes {
			if types[i] != wantTypes[i] {
				t.Fatalf("h2c frame[%d] = %v, want %v", i, types[i], wantTypes[i])
			}
		}
	})
}

