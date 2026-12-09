package workerruntime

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

func testSecret() []byte {
	return []byte("0123456789abcdef0123456789abcdef-workerruntime-test")
}

func newTestSigner(t *testing.T) *workerproto.Signer {
	t.Helper()
	signer, err := workerproto.NewSigner(testSecret())
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	return signer
}

type mockExecutor struct {
	fn func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error
}

func (m *mockExecutor) Execute(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
	if m.fn != nil {
		return m.fn(ctx, req, artifactDir, progress)
	}
	progress(100)
	return nil
}

func signedRawRequest(t *testing.T, signer *workerproto.Signer, method, rawURL, workerID string, body []byte, now time.Time) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatalf("http.NewRequest(%s %s): %v", method, rawURL, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if signer != nil {
		hdrs, err := signer.SignHeaders(method, req.URL.EscapedPath(), body, workerID, now)
		if err != nil {
			t.Fatalf("SignHeaders: %v", err)
		}
		for k, vals := range hdrs {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
	}
	return req
}

func TestProbeCapabilities(t *testing.T) {
	t.Run("fallback to software when ffmpeg and GPUs are absent", func(t *testing.T) {
		env := probeEnv{
			lookPath: func(string) (string, error) { return "", errors.New("not found") },
			glob:     func(string) ([]string, error) { return nil, nil },
			stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		}
		caps := probeCapabilitiesWith(context.Background(), "ffmpeg", 3, 2, env)
		if err := caps.Validate(); err != nil {
			t.Fatalf("caps.Validate: %v", err)
		}
		if len(caps.Backends) != 1 || caps.Backends[0] != workerproto.BackendSoftware {
			t.Fatalf("Backends = %v, want [software]", caps.Backends)
		}
		if caps.MaxEncodeSlots != 3 || caps.MaxAnalysisSlots != 2 {
			t.Fatalf("slots = (%d,%d), want (3,2)", caps.MaxEncodeSlots, caps.MaxAnalysisSlots)
		}
		if caps.FFmpegSHA256 != "" {
			t.Fatalf("FFmpegSHA256 = %q, want empty", caps.FFmpegSHA256)
		}
	})

	t.Run("detects VAAPI NVENC QSV Vulkan and hashes ffmpeg", func(t *testing.T) {
		fakeFFmpeg := filepath.Join(t.TempDir(), "ffmpeg")
		if err := os.WriteFile(fakeFFmpeg, []byte("fake-ffmpeg-binary"), 0755); err != nil {
			t.Fatalf("write fake ffmpeg: %v", err)
		}
		info, err := os.Stat(fakeFFmpeg)
		if err != nil {
			t.Fatalf("stat fake ffmpeg: %v", err)
		}

		encodersOut := strings.Join([]string{
			"Encoders:",
			" V..... = Video",
			" ------",
			" V..... libx264              libx264 H.264",
			" V....D h264_vaapi           H.264 VAAPI",
			" V....D h264_nvenc           H.264 NVENC",
			" V....D h264_qsv             H.264 QSV",
			" V....D h264_vulkan          H.264 Vulkan",
			" A..... aac                  AAC",
		}, "\n")
		decodersOut := strings.Join([]string{
			"Decoders:",
			" ------",
			" V..... h264                 H.264",
			" V..... hevc                 HEVC",
			" A..... aac                  AAC",
		}, "\n")

		env := probeEnv{
			lookPath: func(string) (string, error) { return fakeFFmpeg, nil },
			glob: func(pattern string) ([]string, error) {
				switch pattern {
				case "/dev/dri/renderD*":
					return []string{"/dev/dri/renderD128"}, nil
				case "/sys/class/drm/renderD*/device/vendor":
					return []string{"/sys/class/drm/renderD128/device/vendor"}, nil
				default:
					return nil, nil
				}
			},
			stat: func(name string) (os.FileInfo, error) {
				if name == "/dev/dri/renderD128" || name == "/dev/nvidia0" {
					return info, nil
				}
				return nil, os.ErrNotExist
			},
			readFile: func(name string) ([]byte, error) {
				if name == "/sys/class/drm/renderD128/device/vendor" {
					return []byte("0x8086\n"), nil
				}
				return nil, os.ErrNotExist
			},
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[1] == "-encoders" {
					return []byte(encodersOut), nil
				}
				return []byte(decodersOut), nil
			},
			hashBinary: sha256FileHex,
		}

		caps := probeCapabilitiesWith(context.Background(), fakeFFmpeg, 4, 2, env)
		if err := caps.Validate(); err != nil {
			t.Fatalf("caps.Validate: %v", err)
		}
		for _, want := range []string{
			workerproto.BackendNVENC,
			workerproto.BackendVAAPI,
			workerproto.BackendQSV,
			workerproto.BackendVulkan,
			workerproto.BackendSoftware,
		} {
			if !caps.HasBackend(want) {
				t.Errorf("missing expected backend %q in %v", want, caps.Backends)
			}
		}
		if !caps.HasEncoder("h264_vaapi") || !caps.HasEncoder("libx264") {
			t.Errorf("unexpected encoders: %v", caps.Encoders)
		}
		if !caps.HasDecoder("h264") || !caps.HasDecoder("hevc") {
			t.Errorf("unexpected decoders: %v", caps.Decoders)
		}
		if len(caps.FFmpegSHA256) != 64 {
			t.Errorf("FFmpegSHA256 length = %d, want 64", len(caps.FFmpegSHA256))
		}
	})

	t.Run("non-Intel DRM vendor suppresses QSV while retaining VAAPI", func(t *testing.T) {
		fakeInfo, _ := os.Stat(t.TempDir())
		env := probeEnv{
			lookPath: func(string) (string, error) { return "/usr/bin/ffmpeg", nil },
			glob: func(pattern string) ([]string, error) {
				switch pattern {
				case "/dev/dri/renderD*":
					return []string{"/dev/dri/renderD128"}, nil
				case "/sys/class/drm/renderD*/device/vendor":
					return []string{"/sys/class/drm/renderD128/device/vendor"}, nil
				default:
					return nil, nil
				}
			},
			stat: func(name string) (os.FileInfo, error) {
				if name == "/dev/dri/renderD128" {
					return fakeInfo, nil
				}
				return nil, os.ErrNotExist
			},
			readFile: func(string) ([]byte, error) { return []byte("0x1002\n"), nil },
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if len(args) >= 2 && args[1] == "-encoders" {
					return []byte(" ------\n V....D h264_vaapi VAAPI\n V....D h264_qsv QSV\n"), nil
				}
				return nil, nil
			},
		}

		caps := probeCapabilitiesWith(context.Background(), "ffmpeg", 2, 2, env)
		if !caps.HasBackend(workerproto.BackendVAAPI) {
			t.Errorf("expected vaapi backend, got %v", caps.Backends)
		}
		if caps.HasBackend(workerproto.BackendQSV) {
			t.Errorf("did not expect qsv backend on non-Intel vendor, got %v", caps.Backends)
		}
	})

	t.Run("caps oversized codec lists at MaxCodecListCount preserving priority codecs", func(t *testing.T) {
		var sb strings.Builder
		sb.WriteString(" ------\n")
		for i := 0; i < 320; i++ {
			sb.WriteString(" V..... codec_" + strconv.Itoa(i) + " dummy\n")
		}
		sb.WriteString(" V....D h264_vaapi VAAPI\n")
		sb.WriteString(" V..... libx264 x264\n")

		parsed := parseFFmpegCodecList([]byte(sb.String()))
		capped := selectCappedCodecs(parsed, workerproto.MaxCodecListCount)
		if len(capped) != workerproto.MaxCodecListCount {
			t.Fatalf("len(capped) = %d, want %d", len(capped), workerproto.MaxCodecListCount)
		}
		caps := workerproto.HardwareCapabilities{
			Backends: []string{workerproto.BackendSoftware},
			Encoders: capped,
		}
		if err := caps.Validate(); err != nil {
			t.Fatalf("Validate failed on capped codecs: %v", err)
		}
		if !caps.HasEncoder("h264_vaapi") || !caps.HasEncoder("libx264") {
			t.Fatalf("priority codecs dropped during capping")
		}
	})

	t.Run("parseLoadAvgFile", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "loadavg")
		if err := os.WriteFile(f, []byte("1.42 0.98 0.77 2/412 9876\n"), 0600); err != nil {
			t.Fatalf("write loadavg: %v", err)
		}
		if got := parseLoadAvgFile(f); got != 1.42 {
			t.Fatalf("parseLoadAvgFile = %v, want 1.42", got)
		}
		if got := parseLoadAvgFile(filepath.Join(t.TempDir(), "missing")); got != 0 {
			t.Fatalf("missing loadavg = %v, want 0", got)
		}
	})
}

func TestExecutorValidationAndSourceFetch(t *testing.T) {
	t.Run("ValidateSourceURL rejects unsafe schemes and metadata endpoints", func(t *testing.T) {
		bad := []string{
			"",
			"file:///etc/passwd",
			"ftp://example.com/media.mkv",
			"http://user:pass@example.com/media.mkv",
			"http://example.com/media.mkv#frag",
			"http://169.254.169.254/latest/meta-data/",
			"http://metadata.google.internal/computeMetadata/v1/",
			"http://0.0.0.0:8096/media.mkv",
			"http://[::]:8096/media.mkv",
		}
		for _, raw := range bad {
			if _, err := ValidateSourceURL(raw, nil); err == nil {
				t.Errorf("ValidateSourceURL(%q) succeeded, want error", raw)
			}
		}

		if _, err := ValidateSourceURL("http://other.internal:8096/media.mkv", []string{"goby.internal"}); err == nil {
			t.Errorf("expected allowedHosts rejection")
		}
		if _, err := ValidateSourceURL("https://goby.internal:8096/api/v1/media/1", []string{"goby.internal"}); err != nil {
			t.Errorf("expected valid allowed host, got %v", err)
		}
	})

	t.Run("buildAuthenticatedSourceURL attaches goby_ticket once", func(t *testing.T) {
		got, err := buildAuthenticatedSourceURL("https://goby.internal/stream/1?format=mkv", "tok.sig", nil)
		if err != nil {
			t.Fatalf("buildAuthenticatedSourceURL: %v", err)
		}
		if !strings.Contains(got, "goby_ticket=tok.sig") || !strings.Contains(got, "format=mkv") {
			t.Fatalf("unexpected authenticated URL: %s", got)
		}
		got2, err := buildAuthenticatedSourceURL(got, "other.sig", nil)
		if err != nil {
			t.Fatalf("buildAuthenticatedSourceURL existing ticket: %v", err)
		}
		if strings.Count(got2, "goby_ticket=") != 1 || !strings.Contains(got2, "goby_ticket=tok.sig") {
			t.Fatalf("existing goby_ticket should not be duplicated or overwritten: %s", got2)
		}
	})

	t.Run("ValidateArtifactName rejects traversal", func(t *testing.T) {
		for _, bad := range []string{"", ".", "..", "../a", "a/../b", "sub/file.mp4", `a\b`, ".hidden", "bad name.mp4", "a%2fb"} {
			if err := ValidateArtifactName(bad); err == nil {
				t.Errorf("ValidateArtifactName(%q) succeeded, want error", bad)
			}
		}
		for _, good := range []string{"output.mp4", "analysis.json", "seg_0001.m4s", "thumb-1.jpg"} {
			if err := ValidateArtifactName(good); err != nil {
				t.Errorf("ValidateArtifactName(%q) failed: %v", good, err)
			}
		}
	})

	t.Run("parseTranscodePlan and parseAnalysisPlan", func(t *testing.T) {
		plan, err := parseTranscodePlan(json.RawMessage(`{"Container":"fmp4","VideoCodec":"h264","audio_codec":"aac","width":1280,"height":720}`), workerproto.BackendVAAPI, "h264_vaapi")
		if err != nil {
			t.Fatalf("parseTranscodePlan valid: %v", err)
		}
		if plan.Container != "fmp4" || plan.Backend != workerproto.BackendVAAPI || plan.Encoder != "h264_vaapi" {
			t.Fatalf("unexpected parsed plan: %+v", plan)
		}
		if _, err := parseTranscodePlan(json.RawMessage(`{"output_filename":"../escape.mp4"}`), "", ""); err == nil {
			t.Fatalf("expected error for traversal output_filename")
		}
		if _, err := parseTranscodePlan(json.RawMessage(`{"video_codec":"malicious_codec"}`), "", ""); err == nil {
			t.Fatalf("expected error for disallowed video_codec")
		}
		if _, err := parseAnalysisPlan(json.RawMessage(`{"mode":"exec_shell"}`)); err == nil {
			t.Fatalf("expected error for unsupported analysis mode")
		}
	})

	t.Run("downloadSource verifies ticket, size cap, and redirect rejection", func(t *testing.T) {
		var sawTicket atomic.Value
		mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirect" {
				http.Redirect(w, r, "/media", http.StatusFound)
				return
			}
			sawTicket.Store(r.URL.Query().Get(MediaTicketQueryParam))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("0123456789abcdef"))
		}))
		defer mediaSrv.Close()

		execSmall := NewFFmpegExecutor(FFmpegExecutorConfig{
			HTTPClient:     mediaSrv.Client(),
			MaxSourceBytes: 8,
		})
		dest := filepath.Join(t.TempDir(), "src.bin")
		srcURL, err := buildAuthenticatedSourceURL(mediaSrv.URL+"/media", "signed.ticket", nil)
		if err != nil {
			t.Fatalf("buildAuthenticatedSourceURL: %v", err)
		}
		if err := execSmall.downloadSource(context.Background(), srcURL, dest); !errors.Is(err, ErrSourceTooLarge) {
			t.Fatalf("downloadSource oversized err = %v, want ErrSourceTooLarge", err)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("oversized download temp file should have been removed")
		}

		execOK := NewFFmpegExecutor(FFmpegExecutorConfig{
			MaxSourceBytes: 1024,
		})
		if err := execOK.downloadSource(context.Background(), srcURL, dest); err != nil {
			t.Fatalf("downloadSource valid: %v", err)
		}
		if got, _ := sawTicket.Load().(string); got != "signed.ticket" {
			t.Fatalf("goby_ticket = %q, want signed.ticket", got)
		}
		if err := execOK.downloadSource(context.Background(), mediaSrv.URL+"/redirect", filepath.Join(t.TempDir(), "redir.bin")); err == nil {
			t.Fatalf("expected redirect to be rejected")
		}
	})
}

func TestServerEndToEndLifecycle(t *testing.T) {
	signer := newTestSigner(t)
	workDir := t.TempDir()
	const workerID = "worker-gpu-01"

	var nowUnix atomic.Int64
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowUnix.Store(baseTime.Unix())
	nowFn := func() time.Time { return time.Unix(nowUnix.Load(), 0).UTC() }

	started := make(chan struct{})
	release := make(chan struct{})
	artifactPayload := []byte("synthetic-mp4-output-bytes-0123456789")

	exec := &mockExecutor{
		fn: func(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
			progress(45.5)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			if err := os.WriteFile(filepath.Join(artifactDir, "output.mp4"), artifactPayload, 0600); err != nil {
				return err
			}
			progress(100)
			return nil
		},
	}

	srv, err := NewServer(ServerConfig{
		WorkerID: workerID,
		Signer:   signer,
		Executor: exec,
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendVAAPI, workerproto.BackendSoftware},
			Encoders:         []string{"h264_vaapi", "libx264"},
			Decoders:         []string{"h264"},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 2,
		},
		WorkDir:  workDir,
		LeaseTTL: 60 * time.Second,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. Unauthenticated /healthz
	healthResp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", healthResp.StatusCode)
	}
	var health HealthResponse
	if err := json.NewDecoder(healthResp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if health.WorkerID != workerID || health.ProtocolVersion != workerproto.ProtocolVersion || health.Draining || health.MaxEncodeSlots != 2 {
		t.Fatalf("unexpected /healthz: %+v", health)
	}

	// 2. Real workerproto.Client dispatch -> running -> progress -> completed
	client, err := workerproto.NewClientWithOptions(signer, workerproto.ClientOptions{
		Now: nowFn,
	})
	if err != nil {
		t.Fatalf("workerproto.NewClientWithOptions: %v", err)
	}
	snap := workerproto.WorkerSnapshot{
		WorkerID: workerID,
		BaseURL:  ts.URL,
	}
	dispatchReq := workerproto.JobDispatchRequest{
		LeaseID:         "lease-e2e-001",
		Kind:            workerproto.JobKindTranscode,
		ItemID:          "item-100",
		SourceURL:       "https://goby.internal/api/v1/media/item-100",
		SourceTicket:    "ticket.payload",
		RequiredBackend: workerproto.BackendVAAPI,
		RequiredEncoder: "h264_vaapi",
		PlanJSON:        json.RawMessage(`{"container":"fmp4","video_codec":"h264"}`),
		DeadlineUnix:    baseTime.Add(5 * time.Minute).Unix(),
	}

	submitted, err := client.SubmitJob(context.Background(), snap, dispatchReq)
	if err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	if submitted.LeaseID != dispatchReq.LeaseID || submitted.WorkerID != workerID {
		t.Fatalf("unexpected submitted response: %+v", submitted)
	}

	<-started
	runningStatus, err := client.PollJob(context.Background(), snap, dispatchReq.LeaseID)
	if err != nil {
		t.Fatalf("PollJob running: %v", err)
	}
	if runningStatus.State != workerproto.JobStateRunning || runningStatus.ProgressPercent != 45.5 {
		t.Fatalf("running status = %+v, want running at 45.5%%", runningStatus)
	}
	if enc, ana := srv.ActiveSlots(); enc != 1 || ana != 0 {
		t.Fatalf("ActiveSlots = (%d,%d), want (1,0)", enc, ana)
	}

	close(release)
	var completed workerproto.JobStatusResponse
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		completed, err = client.PollJob(context.Background(), snap, dispatchReq.LeaseID)
		if err != nil {
			t.Fatalf("PollJob waiting for completion: %v", err)
		}
		if completed.State == workerproto.JobStateCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if completed.State != workerproto.JobStateCompleted || completed.ProgressPercent != 100 {
		t.Fatalf("final status = %+v, want completed 100%%", completed)
	}
	if enc, ana := srv.ActiveSlots(); enc != 0 || ana != 0 {
		t.Fatalf("ActiveSlots after completion = (%d,%d), want (0,0)", enc, ana)
	}

	// 3. List and fetch artifact over signed HTTP
	listReq := signedRawRequest(t, signer, http.MethodGet, ts.URL+workerproto.JobPath(dispatchReq.LeaseID)+"/artifacts", workerID, nil, nowFn())
	listResp, err := http.DefaultClient.Do(listReq)
	if err != nil {
		t.Fatalf("GET artifacts list: %v", err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("artifacts list status = %d, want 200", listResp.StatusCode)
	}
	var listBody ArtifactListResponse
	if err := json.NewDecoder(listResp.Body).Decode(&listBody); err != nil {
		t.Fatalf("decode artifacts list: %v", err)
	}
	if len(listBody.Artifacts) != 1 || listBody.Artifacts[0].Name != "output.mp4" || listBody.Artifacts[0].SizeBytes != int64(len(artifactPayload)) {
		t.Fatalf("unexpected artifacts list: %+v", listBody)
	}

	dlReq := signedRawRequest(t, signer, http.MethodGet, ts.URL+workerproto.JobPath(dispatchReq.LeaseID)+"/artifacts/output.mp4", workerID, nil, nowFn())
	dlResp, err := http.DefaultClient.Do(dlReq)
	if err != nil {
		t.Fatalf("GET artifact: %v", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("download artifact status = %d, want 200", dlResp.StatusCode)
	}
	if dlResp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing nosniff header")
	}
	gotBytes, err := io.ReadAll(dlResp.Body)
	if err != nil {
		t.Fatalf("read artifact body: %v", err)
	}
	if !bytes.Equal(gotBytes, artifactPayload) {
		t.Fatalf("artifact bytes mismatch: got %q, want %q", gotBytes, artifactPayload)
	}

	// 4. Delete lease -> cleans up artifact dir on disk
	leaseDir := srv.leaseArtifactDir(dispatchReq.LeaseID)
	if _, err := os.Stat(leaseDir); err != nil {
		t.Fatalf("expected lease dir to exist before DELETE: %v", err)
	}
	delReq := signedRawRequest(t, signer, http.MethodDelete, ts.URL+workerproto.JobPath(dispatchReq.LeaseID), workerID, nil, nowFn())
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE lease: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", delResp.StatusCode)
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease artifact dir was not removed after DELETE")
	}
	if _, err := client.PollJob(context.Background(), snap, dispatchReq.LeaseID); err == nil {
		t.Fatalf("expected 404 after DELETE, got nil error")
	}
}

func TestServerCancelMidFlightAndTTLEviction(t *testing.T) {
	signer := newTestSigner(t)
	const workerID = "worker-cancel-01"

	var nowUnix atomic.Int64
	baseTime := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	nowUnix.Store(baseTime.Unix())
	nowFn := func() time.Time { return time.Unix(nowUnix.Load(), 0).UTC() }

	runningCh := make(chan struct{})
	canceledCh := make(chan struct{})

	exec := &mockExecutor{
		fn: func(ctx context.Context, _ workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
			_ = os.WriteFile(filepath.Join(artifactDir, "partial.bin"), []byte("partial"), 0600)
			progress(12)
			close(runningCh)
			<-ctx.Done()
			close(canceledCh)
			return ctx.Err()
		},
	}

	srv, err := NewServer(ServerConfig{
		WorkerID: workerID,
		Signer:   signer,
		Executor: exec,
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   1,
			MaxAnalysisSlots: 1,
		},
		WorkDir:  t.TempDir(),
		LeaseTTL: 30 * time.Second,
		Now:      nowFn,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	client, err := workerproto.NewClientWithOptions(signer, workerproto.ClientOptions{Now: nowFn})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}
	snap := workerproto.WorkerSnapshot{WorkerID: workerID, BaseURL: ts.URL}

	req := workerproto.JobDispatchRequest{
		LeaseID:   "lease-cancel-01",
		Kind:      workerproto.JobKindTranscode,
		ItemID:    "item-9",
		SourceURL: "https://goby.internal/media/9",
	}
	if _, err := client.SubmitJob(context.Background(), snap, req); err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	<-runningCh

	if err := client.CancelJob(context.Background(), snap, req.LeaseID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}

	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("executor context was not canceled promptly")
	}

	// Wait for slot release after goroutine exit.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		enc, _ := srv.ActiveSlots()
		if enc == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if enc, _ := srv.ActiveSlots(); enc != 0 {
		t.Fatalf("encode slot still held after cancel: %d", enc)
	}

	status, err := client.PollJob(context.Background(), snap, req.LeaseID)
	if err != nil {
		t.Fatalf("PollJob after cancel: %v", err)
	}
	if status.State != workerproto.JobStateCanceled {
		t.Fatalf("state = %q, want canceled", status.State)
	}

	// Advance clock past LeaseTTL -> EvictExpiredLeases cleans up lease and artifacts.
	leaseDir := srv.leaseArtifactDir(req.LeaseID)
	if _, err := os.Stat(leaseDir); err != nil {
		t.Fatalf("expected artifact dir before TTL expiry: %v", err)
	}
	nowUnix.Store(baseTime.Add(31 * time.Second).Unix())
	if evicted := srv.EvictExpiredLeases(); evicted != 1 {
		t.Fatalf("EvictExpiredLeases = %d, want 1", evicted)
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("artifact dir still exists after TTL eviction")
	}
}

func TestServerSlotSaturation(t *testing.T) {
	signer := newTestSigner(t)
	const workerID = "worker-slots-01"

	blockEncode := make(chan struct{})
	encodeStarted := make(chan struct{})
	blockAnalysis := make(chan struct{})
	analysisStarted := make(chan struct{})

	exec := &mockExecutor{
		fn: func(ctx context.Context, req workerproto.JobDispatchRequest, _ string, _ func(float64)) error {
			if req.Kind == workerproto.JobKindTranscode {
				close(encodeStarted)
				select {
				case <-blockEncode:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			close(analysisStarted)
			select {
			case <-blockAnalysis:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	}

	srv, err := NewServer(ServerConfig{
		WorkerID: workerID,
		Signer:   signer,
		Executor: exec,
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   1,
			MaxAnalysisSlots: 1,
		},
		WorkDir: t.TempDir(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	defer func() {
		srv.CleanupAllLeases()
	}()

	client, err := workerproto.NewClient(signer)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	snap := workerproto.WorkerSnapshot{WorkerID: workerID, BaseURL: ts.URL}

	// Fill the single encode slot.
	if _, err := client.SubmitJob(context.Background(), snap, workerproto.JobDispatchRequest{
		LeaseID:   "enc-1",
		Kind:      workerproto.JobKindTranscode,
		ItemID:    "item-1",
		SourceURL: "https://goby.internal/media/1",
	}); err != nil {
		t.Fatalf("SubmitJob enc-1: %v", err)
	}
	<-encodeStarted

	// Second encode job must be rejected with 429 Too Many Requests.
	_, err = client.SubmitJob(context.Background(), snap, workerproto.JobDispatchRequest{
		LeaseID:   "enc-2",
		Kind:      workerproto.JobKindTranscode,
		ItemID:    "item-2",
		SourceURL: "https://goby.internal/media/2",
	})
	var httpErr *workerproto.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("saturated encode err = %v, want HTTP 429", err)
	}

	// Analysis slot is independent and must still accept work.
	if _, err := client.SubmitJob(context.Background(), snap, workerproto.JobDispatchRequest{
		LeaseID:   "ana-1",
		Kind:      workerproto.JobKindAnalysis,
		ItemID:    "item-3",
		SourceURL: "https://goby.internal/media/3",
	}); err != nil {
		t.Fatalf("SubmitJob ana-1: %v", err)
	}
	<-analysisStarted

	// Second analysis job must also be rejected with 429.
	_, err = client.SubmitJob(context.Background(), snap, workerproto.JobDispatchRequest{
		LeaseID:   "ana-2",
		Kind:      workerproto.JobKindAnalysis,
		ItemID:    "item-4",
		SourceURL: "https://goby.internal/media/4",
	})
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("saturated analysis err = %v, want HTTP 429", err)
	}

	close(blockEncode)
	close(blockAnalysis)
}

func TestServerAuthReplayAndPathTraversal(t *testing.T) {
	signer := newTestSigner(t)
	wrongSigner, err := workerproto.NewSigner([]byte("ffffffffffffffffffffffffffffffff-different-secret"))
	if err != nil {
		t.Fatalf("NewSigner wrong: %v", err)
	}
	const workerID = "worker-sec-01"

	fixedNow := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return fixedNow }

	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("top-secret"), 0600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	exec := &mockExecutor{
		fn: func(_ context.Context, _ workerproto.JobDispatchRequest, artifactDir string, progress func(float64)) error {
			_ = os.WriteFile(filepath.Join(artifactDir, "ok.txt"), []byte("hello"), 0600)
			_ = os.WriteFile(filepath.Join(artifactDir, "huge.bin"), bytes.Repeat([]byte("x"), 1024), 0600)
			_ = os.Symlink(outsideFile, filepath.Join(artifactDir, "escape.link"))
			progress(100)
			return nil
		},
	}

	srv, err := NewServer(ServerConfig{
		WorkerID: workerID,
		Signer:   signer,
		Executor: exec,
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 2,
		},
		WorkDir:          t.TempDir(),
		MaxArtifactBytes: 256,
		Now:              nowFn,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	payload, _ := json.Marshal(workerproto.JobDispatchRequest{
		LeaseID:   "lease-sec-01",
		Kind:      workerproto.JobKindTranscode,
		ItemID:    "item-1",
		SourceURL: "https://goby.internal/media/1",
	})

	t.Run("rejects missing, invalid, wrong-worker, and expired signatures", func(t *testing.T) {
		cases := []struct {
			name       string
			req        *http.Request
			wantStatus int
		}{
			{
				name:       "missing auth headers",
				req:        signedRawRequest(t, nil, http.MethodPost, "http://worker.test/v1/jobs", workerID, payload, fixedNow),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "wrong shared secret",
				req:        signedRawRequest(t, wrongSigner, http.MethodPost, "http://worker.test/v1/jobs", workerID, payload, fixedNow),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "mismatched worker id",
				req:        signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs", "other-worker", payload, fixedNow),
				wantStatus: http.StatusForbidden,
			},
			{
				name:       "expired timestamp",
				req:        signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs", workerID, payload, fixedNow.Add(-(workerproto.MaxClockSkew + 5*time.Second))),
				wantStatus: http.StatusUnauthorized,
			},
			{
				name:       "future timestamp outside skew",
				req:        signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs", workerID, payload, fixedNow.Add(workerproto.MaxClockSkew+5*time.Second)),
				wantStatus: http.StatusUnauthorized,
			},
		}
		for _, tc := range cases {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, tc.req)
			if rec.Code != tc.wantStatus {
				t.Errorf("%s: status = %d, want %d (body=%s)", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
			}
		}
	})

	t.Run("rejects replayed POST signature", func(t *testing.T) {
		req1 := signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs", workerID, payload, fixedNow)
		rec1 := httptest.NewRecorder()
		srv.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusAccepted {
			t.Fatalf("first submit status = %d, want 202 (body=%s)", rec1.Code, rec1.Body.String())
		}

		// Replay exact same headers and payload -> must be rejected as replay with 401.
		req2 := httptest.NewRequest(http.MethodPost, "http://worker.test/v1/jobs", bytes.NewReader(payload))
		req2.Header = req1.Header.Clone()
		rec2 := httptest.NewRecorder()
		srv.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusUnauthorized || !strings.Contains(rec2.Body.String(), "replayed_worker_signature") {
			t.Fatalf("replay status = %d body=%s, want 401 replayed_worker_signature", rec2.Code, rec2.Body.String())
		}

		// Wait for job completion so artifacts exist for traversal tests.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			enc, _ := srv.ActiveSlots()
			if enc == 0 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	})

	t.Run("rejects path traversal, symlinks, and oversized artifacts", func(t *testing.T) {
		traversalPaths := []string{
			"/v1/jobs/lease-sec-01/artifacts/../../etc/passwd",
			"/v1/jobs/lease-sec-01/artifacts/..%2Fsecret.txt",
			"/v1/jobs/lease-sec-01/artifacts/%2e%2e%2fsecret.txt",
			"/v1/jobs/lease-sec-01/artifacts/subdir/file.txt",
			"/v1/jobs/lease-sec-01/artifacts/..",
		}
		for _, p := range traversalPaths {
			req := signedRawRequest(t, signer, http.MethodGet, "http://worker.test"+p, workerID, nil, fixedNow)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Errorf("traversal %s: status = %d, want 400 (body=%s)", p, rec.Code, rec.Body.String())
			}
		}

		// Symlink inside artifactDir pointing outside must be rejected.
		symReq := signedRawRequest(t, signer, http.MethodGet, "http://worker.test/v1/jobs/lease-sec-01/artifacts/escape.link", workerID, nil, fixedNow)
		symRec := httptest.NewRecorder()
		srv.ServeHTTP(symRec, symReq)
		if symRec.Code != http.StatusForbidden {
			t.Errorf("symlink download status = %d, want 403 (body=%s)", symRec.Code, symRec.Body.String())
		}

		// Oversized artifact must be rejected with 413.
		bigReq := signedRawRequest(t, signer, http.MethodGet, "http://worker.test/v1/jobs/lease-sec-01/artifacts/huge.bin", workerID, nil, fixedNow)
		bigRec := httptest.NewRecorder()
		srv.ServeHTTP(bigRec, bigReq)
		if bigRec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("oversized artifact status = %d, want 413 (body=%s)", bigRec.Code, bigRec.Body.String())
		}

		// Valid artifact succeeds.
		okReq := signedRawRequest(t, signer, http.MethodGet, "http://worker.test/v1/jobs/lease-sec-01/artifacts/ok.txt", workerID, nil, fixedNow)
		okRec := httptest.NewRecorder()
		srv.ServeHTTP(okRec, okReq)
		if okRec.Code != http.StatusOK || okRec.Body.String() != "hello" {
			t.Errorf("valid artifact = (%d, %q), want (200, hello)", okRec.Code, okRec.Body.String())
		}
	})

	t.Run("rejects replayed cancel signature and rejects submissions while draining", func(t *testing.T) {
		cancelReq1 := signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs/lease-sec-01/cancel", workerID, nil, fixedNow)
		cancelRec1 := httptest.NewRecorder()
		srv.ServeHTTP(cancelRec1, cancelReq1)
		if cancelRec1.Code != http.StatusNoContent {
			t.Fatalf("first cancel status = %d, want 204", cancelRec1.Code)
		}

		cancelReq2 := httptest.NewRequest(http.MethodPost, "http://worker.test/v1/jobs/lease-sec-01/cancel", nil)
		cancelReq2.Header = cancelReq1.Header.Clone()
		cancelRec2 := httptest.NewRecorder()
		srv.ServeHTTP(cancelRec2, cancelReq2)
		if cancelRec2.Code != http.StatusUnauthorized || !strings.Contains(cancelRec2.Body.String(), "replayed_worker_signature") {
			t.Fatalf("replayed cancel = (%d, %s), want 401 replayed_worker_signature", cancelRec2.Code, cancelRec2.Body.String())
		}

		srv.SetDraining(true)
		healthRec := httptest.NewRecorder()
		srv.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "http://worker.test/healthz", nil))
		if healthRec.Code != http.StatusServiceUnavailable || !strings.Contains(healthRec.Body.String(), `"draining":true`) {
			t.Fatalf("draining /healthz = (%d, %s), want 503 draining:true", healthRec.Code, healthRec.Body.String())
		}

		drainPayload, _ := json.Marshal(workerproto.JobDispatchRequest{
			LeaseID:   "lease-while-draining",
			Kind:      workerproto.JobKindTranscode,
			ItemID:    "item-drain",
			SourceURL: "https://goby.internal/media/drain",
		})
		drainReq := signedRawRequest(t, signer, http.MethodPost, "http://worker.test/v1/jobs", workerID, drainPayload, fixedNow.Add(time.Second))
		drainRec := httptest.NewRecorder()
		srv.ServeHTTP(drainRec, drainReq)
		if drainRec.Code != http.StatusServiceUnavailable || !strings.Contains(drainRec.Body.String(), "worker_draining") {
			t.Fatalf("submit while draining = (%d, %s), want 503 worker_draining", drainRec.Code, drainRec.Body.String())
		}
	})
}

func TestControlPlaneAgentLifecycle(t *testing.T) {
	signer := newTestSigner(t)
	const workerID = "worker-agent-01"

	var (
		mu              sync.Mutex
		registerCount   int
		heartbeatCount  int
		unregisterCount int
		lastHeartbeat   workerproto.WorkerHeartbeat
		registered      bool
		failFirstReg    = true
		evictOnce       = true
	)

	regCh := make(chan int, 8)
	hbCh := make(chan int, 16)
	unregCh := make(chan struct{}, 1)

	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		gotWorkerID, err := signer.VerifyRequest(r.Method, r.URL.EscapedPath(), r.Header, body, time.Now().UTC())
		if err != nil {
			http.Error(w, "unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
		if gotWorkerID != workerID {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		switch {
		case r.Method == http.MethodPost && r.URL.Path == ControlPlaneRegisterPath:
			var reg workerproto.WorkerRegistration
			if err := json.Unmarshal(body, &reg); err != nil || reg.Validate() != nil {
				http.Error(w, "bad registration", http.StatusBadRequest)
				return
			}
			mu.Lock()
			if failFirstReg {
				failFirstReg = false
				mu.Unlock()
				http.Error(w, "control plane warming up", http.StatusServiceUnavailable)
				return
			}
			registerCount++
			registered = true
			cnt := registerCount
			mu.Unlock()

			select {
			case regCh <- cnt:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"worker_id":             reg.WorkerID,
				"status":                "registered",
				"heartbeat_ttl_seconds": 30,
			})

		case r.Method == http.MethodPost && r.URL.Path == ControlPlaneHeartbeatPath:
			var hb workerproto.WorkerHeartbeat
			if err := json.Unmarshal(body, &hb); err != nil || hb.Validate() != nil {
				http.Error(w, "bad heartbeat", http.StatusBadRequest)
				return
			}
			mu.Lock()
			if !registered {
				mu.Unlock()
				http.Error(w, `{"code":"worker_not_found"}`, http.StatusNotFound)
				return
			}
			heartbeatCount++
			lastHeartbeat = hb
			cnt := heartbeatCount
			if cnt == 1 && evictOnce {
				// Simulate control-plane restart/eviction before the 2nd heartbeat.
				evictOnce = false
				registered = false
			}
			mu.Unlock()

			select {
			case hbCh <- cnt:
			default:
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"worker_id":             hb.WorkerID,
				"status":                "ok",
				"heartbeat_ttl_seconds": 30,
			})

		case r.Method == http.MethodDelete && r.URL.Path == ControlPlaneWorkersPath+"/"+workerID:
			if len(body) != 0 {
				http.Error(w, "unexpected body", http.StatusBadRequest)
				return
			}
			mu.Lock()
			unregisterCount++
			registered = false
			mu.Unlock()
			select {
			case unregCh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)

		default:
			http.NotFound(w, r)
		}
	}))
	defer controlPlane.Close()

	var (
		drainingCalled atomic.Bool
		drainCalled    atomic.Bool
	)

	agent, err := NewControlPlaneAgent(AgentConfig{
		WorkerID:        workerID,
		ControlPlaneURL: controlPlane.URL,
		AdvertiseURL:    "http://127.0.0.1:8098",
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   2,
			MaxAnalysisSlots: 2,
		},
		Signer:            signer,
		HeartbeatInterval: 25 * time.Millisecond,
		InitialBackoff:    15 * time.Millisecond,
		MaxBackoff:        50 * time.Millisecond,
		ActiveSlots:       func() (int, int) { return 1, 2 },
		LoadAverage:       func() float64 { return 0.75 },
		OnDraining:        func() { drainingCalled.Store(true) },
		Drain: func(context.Context) error {
			drainCalled.Store(true)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewControlPlaneAgent: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- agent.Run(ctx)
	}()

	// Wait for initial registration (after 503 backoff retry) and 404-triggered re-registration.
	waitForReg := func(want int) {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case cnt := <-regCh:
				if cnt >= want {
					return
				}
			case <-timeout:
				t.Fatalf("timed out waiting for registration count %d", want)
			}
		}
	}

	waitForReg(1)
	waitForReg(2) // Triggered by 404 after eviction on heartbeat #2.

	// Wait for at least one heartbeat after re-registration.
	timeout := time.After(3 * time.Second)
	for {
		select {
		case cnt := <-hbCh:
			if cnt >= 2 {
				goto shutdown
			}
		case <-timeout:
			t.Fatal("timed out waiting for post-reregistration heartbeat")
		}
	}

shutdown:
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent.Run returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agent.Run did not exit after cancel")
	}

	select {
	case <-unregCh:
	default:
		t.Fatal("expected DELETE unregister call during shutdown")
	}

	if !drainingCalled.Load() || !drainCalled.Load() {
		t.Fatalf("expected OnDraining (%v) and Drain (%v) both called", drainingCalled.Load(), drainCalled.Load())
	}

	mu.Lock()
	defer mu.Unlock()
	if lastHeartbeat.ActiveEncode != 1 || lastHeartbeat.ActiveAnalysis != 2 || lastHeartbeat.LoadAverage != 0.75 || !lastHeartbeat.Healthy {
		t.Fatalf("unexpected last heartbeat: %+v", lastHeartbeat)
	}
	if unregisterCount != 1 {
		t.Fatalf("unregisterCount = %d, want 1", unregisterCount)
	}
}

func TestTranscodePlanHLSFMP4Mode(t *testing.T) {
	exec := NewFFmpegExecutor(FFmpegExecutorConfig{
		FFmpegPath:  "/usr/bin/ffmpeg",
		VAAPIDevice: "/dev/dri/renderD128",
	})

	t.Run("defaults segment_seconds to 3 and output_filename to main.m3u8", func(t *testing.T) {
		plan, err := parseTranscodePlan(
			json.RawMessage(`{"output_mode":"hls_fmp4","video_codec":"h264","audio_codec":"aac","video_bitrate_kbps":2500,"audio_bitrate_kbps":128,"width":1280,"height":720}`),
			workerproto.BackendVAAPI,
			"h264_vaapi",
		)
		if err != nil {
			t.Fatalf("parseTranscodePlan hls_fmp4: %v", err)
		}
		if plan.OutputMode != TranscodeOutputModeHLSFMP4 {
			t.Fatalf("OutputMode = %q, want %q", plan.OutputMode, TranscodeOutputModeHLSFMP4)
		}
		if plan.SegmentSeconds != 3 {
			t.Fatalf("SegmentSeconds = %d, want 3", plan.SegmentSeconds)
		}
		if plan.OutputFilename != "main.m3u8" {
			t.Fatalf("OutputFilename = %q, want main.m3u8", plan.OutputFilename)
		}

		artifactDir := t.TempDir()
		outPath, err := safeArtifactPath(artifactDir, plan.OutputFilename)
		if err != nil {
			t.Fatalf("safeArtifactPath: %v", err)
		}
		args, err := exec.buildTranscodeArgs(plan, "/tmp/src.media", "file", outPath)
		if err != nil {
			t.Fatalf("buildTranscodeArgs hls_fmp4: %v", err)
		}

		joined := strings.Join(args, " ")
		wantSeq := []string{
			"-f", "hls",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_time", "3",
			"-hls_playlist_type", "vod",
			"-hls_segment_filename", filepath.Join(filepath.Dir(outPath), "seg%05d.m4s"),
			outPath,
		}
		wantJoined := strings.Join(wantSeq, " ")
		if !strings.Contains(joined, wantJoined) {
			t.Fatalf("buildTranscodeArgs missing expected HLS fMP4 sequence:\ngot:  %s\nwant: %s", joined, wantJoined)
		}
		if !strings.Contains(joined, "-vaapi_device /dev/dri/renderD128") || !strings.Contains(joined, "-c:v h264_vaapi") {
			t.Fatalf("expected VAAPI args in %s", joined)
		}
	})

	t.Run("clamps segment_seconds into [1, 10] and rejects invalid modes", func(t *testing.T) {
		clampedHigh, err := parseTranscodePlan(json.RawMessage(`{"output_mode":"hls_fmp4","segment_seconds":42}`), "", "")
		if err != nil {
			t.Fatalf("parseTranscodePlan clamp high: %v", err)
		}
		if clampedHigh.SegmentSeconds != 10 {
			t.Fatalf("SegmentSeconds = %d, want 10", clampedHigh.SegmentSeconds)
		}

		exactOne, err := parseTranscodePlan(json.RawMessage(`{"output_mode":"hls_fmp4","segment_seconds":1}`), "", "")
		if err != nil {
			t.Fatalf("parseTranscodePlan segment_seconds=1: %v", err)
		}
		if exactOne.SegmentSeconds != 1 {
			t.Fatalf("SegmentSeconds = %d, want 1", exactOne.SegmentSeconds)
		}

		if _, err := parseTranscodePlan(json.RawMessage(`{"output_mode":"hls_fmp4","segment_seconds":-2}`), "", ""); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("negative segment_seconds err = %v, want ErrInvalidPlan", err)
		}
		if _, err := parseTranscodePlan(json.RawMessage(`{"output_mode":"dash"}`), "", ""); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("unsupported output_mode err = %v, want ErrInvalidPlan", err)
		}
		if _, err := parseTranscodePlan(json.RawMessage(`{"output_mode":"hls_fmp4","output_filename":"other.m3u8"}`), "", ""); !errors.Is(err, ErrInvalidPlan) {
			t.Fatalf("non-main.m3u8 output_filename err = %v, want ErrInvalidPlan", err)
		}
	})

	t.Run("single-file mode remains untouched", func(t *testing.T) {
		plan, err := parseTranscodePlan(json.RawMessage(`{"container":"fmp4","video_codec":"h264","audio_codec":"aac"}`), "", "")
		if err != nil {
			t.Fatalf("parseTranscodePlan single-file: %v", err)
		}
		if plan.OutputMode != TranscodeOutputModeSingle || plan.OutputFilename != "output.mp4" {
			t.Fatalf("unexpected single-file plan: %+v", plan)
		}
		outPath := filepath.Join(t.TempDir(), "output.mp4")
		args, err := exec.buildTranscodeArgs(plan, "/tmp/src.media", "file", outPath)
		if err != nil {
			t.Fatalf("buildTranscodeArgs single-file: %v", err)
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "-f hls") || !strings.Contains(joined, "-movflags frag_keyframe+empty_moov+default_base_moof -f mp4") {
			t.Fatalf("single-file args unexpectedly altered: %s", joined)
		}
	})

	t.Run("verifyHLSArtifactBounds enforces main.m3u8 presence and total byte cap", func(t *testing.T) {
		dir := t.TempDir()
		if err := verifyHLSArtifactBounds(dir, 1024); !errors.Is(err, ErrExecutionFailed) {
			t.Fatalf("missing main.m3u8 err = %v, want ErrExecutionFailed", err)
		}
		_ = os.WriteFile(filepath.Join(dir, "main.m3u8"), []byte("#EXTM3U\n"), 0600)
		_ = os.WriteFile(filepath.Join(dir, "init.mp4"), bytes.Repeat([]byte("a"), 100), 0600)
		_ = os.WriteFile(filepath.Join(dir, "seg00000.m4s"), bytes.Repeat([]byte("b"), 100), 0600)
		if err := verifyHLSArtifactBounds(dir, 512); err != nil {
			t.Fatalf("valid HLS artifacts failed bounds check: %v", err)
		}
		if err := verifyHLSArtifactBounds(dir, 150); !errors.Is(err, ErrArtifactTooLarge) {
			t.Fatalf("oversized HLS artifacts err = %v, want ErrArtifactTooLarge", err)
		}
	})
}
