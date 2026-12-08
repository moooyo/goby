package workerproto

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func testSecret() []byte {
	return []byte("0123456789abcdef0123456789abcdef-goby-worker-secret")
}

func validRegistration(id, baseURL string) WorkerRegistration {
	return WorkerRegistration{
		ProtocolVersion: ProtocolVersion,
		WorkerID:        id,
		BaseURL:         baseURL,
		Capabilities: HardwareCapabilities{
			Backends:         []string{BackendVAAPI, BackendSoftware},
			Encoders:         []string{"h264_vaapi", "libx264"},
			Decoders:         []string{"h264", "hevc"},
			MaxEncodeSlots:   4,
			MaxAnalysisSlots: 2,
			FFmpegSHA256:     strings.Repeat("a", 64),
		},
		RegisteredAt: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
	}
}

func validDispatchRequest() JobDispatchRequest {
	return JobDispatchRequest{
		LeaseID:         "lease-001",
		Kind:            JobKindTranscode,
		ItemID:          "item-42",
		SourceURL:       "https://goby.internal/api/v1/media/item-42?ticket=abc",
		SourceTicket:    "payload.signature",
		OutputUploadURL: "https://goby.internal/api/v1/worker-upload/lease-001",
		RequiredBackend: BackendVAAPI,
		RequiredEncoder: "h264_vaapi",
		PlanJSON:        json.RawMessage(`{"Container":"fmp4","VideoCodec":"h264"}`),
		DeadlineUnix:    1800000000,
	}
}

func TestProtocolValidation(t *testing.T) {
	t.Run("WorkerRegistration valid and invalid cases", func(t *testing.T) {
		if err := validRegistration("worker-1", "https://worker-1.internal:8443").Validate(); err != nil {
			t.Fatalf("expected valid registration, got %v", err)
		}
		if err := validRegistration("worker-2", "http://127.0.0.1:9000/api").Validate(); err != nil {
			t.Fatalf("expected valid registration with path prefix, got %v", err)
		}

		cases := []struct {
			name    string
			mutate  func(*WorkerRegistration)
			wantErr error
		}{
			{
				name:    "wrong protocol version",
				mutate:  func(r *WorkerRegistration) { r.ProtocolVersion = "goby.worker.v2" },
				wantErr: ErrInvalidProtocolVersion,
			},
			{
				name:    "empty worker ID",
				mutate:  func(r *WorkerRegistration) { r.WorkerID = "" },
				wantErr: ErrInvalidField,
			},
			{
				name:    "oversized worker ID",
				mutate:  func(r *WorkerRegistration) { r.WorkerID = strings.Repeat("w", MaxIDLength+1) },
				wantErr: ErrInvalidField,
			},
			{
				name:    "worker ID with slash",
				mutate:  func(r *WorkerRegistration) { r.WorkerID = "worker/1" },
				wantErr: ErrInvalidField,
			},
			{
				name:    "non-http scheme",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "ftp://worker-1.internal" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with credentials",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://user:pass@worker-1.internal" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with query string",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal?foo=bar" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with empty query marker",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal?" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with fragment",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal#section" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with empty fragment marker",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal#" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL missing host",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https:///v1" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with dot segment traversal",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal/a/../b" },
				wantErr: ErrInvalidURL,
			},
			{
				name:    "URL with out of range port",
				mutate:  func(r *WorkerRegistration) { r.BaseURL = "https://worker-1.internal:70000" },
				wantErr: ErrInvalidURL,
			},
			{
				name: "oversized URL",
				mutate: func(r *WorkerRegistration) {
					r.BaseURL = "https://worker-1.internal/" + strings.Repeat("a", MaxURLLength)
				},
				wantErr: ErrInvalidURL,
			},
			{
				name:    "negative encode slots",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.MaxEncodeSlots = -1 },
				wantErr: ErrInvalidField,
			},
			{
				name:    "negative analysis slots",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.MaxAnalysisSlots = -2 },
				wantErr: ErrInvalidField,
			},
			{
				name:    "oversized encode slots",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.MaxEncodeSlots = MaxSlotCount + 1 },
				wantErr: ErrInvalidField,
			},
			{
				name:    "unknown backend",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.Backends = []string{"metal"} },
				wantErr: ErrUnknownBackend,
			},
			{
				name:    "duplicate backend",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.Backends = []string{BackendVAAPI, BackendVAAPI} },
				wantErr: ErrInvalidField,
			},
			{
				name: "oversized encoder name",
				mutate: func(r *WorkerRegistration) {
					r.Capabilities.Encoders = []string{strings.Repeat("e", MaxCodecNameLength+1)}
				},
				wantErr: ErrInvalidField,
			},
			{
				name:    "invalid ffmpeg sha256",
				mutate:  func(r *WorkerRegistration) { r.Capabilities.FFmpegSHA256 = "not-a-sha256" },
				wantErr: ErrInvalidField,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				reg := validRegistration("worker-1", "https://worker-1.internal:8443")
				tc.mutate(&reg)
				err := reg.Validate()
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("got error %v, want %v", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("WorkerHeartbeat valid and invalid cases", func(t *testing.T) {
		base := WorkerHeartbeat{
			WorkerID:       "worker-1",
			ActiveEncode:   2,
			ActiveAnalysis: 1,
			LoadAverage:    1.25,
			Healthy:        true,
			ObservedAt:     time.Now().UTC(),
		}
		if err := base.Validate(); err != nil {
			t.Fatalf("expected valid heartbeat, got %v", err)
		}

		cases := []struct {
			name   string
			mutate func(*WorkerHeartbeat)
		}{
			{"empty worker ID", func(h *WorkerHeartbeat) { h.WorkerID = "" }},
			{"negative active encode", func(h *WorkerHeartbeat) { h.ActiveEncode = -1 }},
			{"negative active analysis", func(h *WorkerHeartbeat) { h.ActiveAnalysis = -1 }},
			{"oversized active encode", func(h *WorkerHeartbeat) { h.ActiveEncode = MaxSlotCount + 1 }},
			{"negative load average", func(h *WorkerHeartbeat) { h.LoadAverage = -0.1 }},
			{"NaN load average", func(h *WorkerHeartbeat) { h.LoadAverage = math.NaN() }},
			{"Inf load average", func(h *WorkerHeartbeat) { h.LoadAverage = math.Inf(1) }},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				hb := base
				tc.mutate(&hb)
				if err := hb.Validate(); !errors.Is(err, ErrInvalidField) {
					t.Fatalf("got error %v, want ErrInvalidField", err)
				}
			})
		}
	})

	t.Run("JobDispatchRequest valid and invalid cases", func(t *testing.T) {
		if err := validDispatchRequest().Validate(); err != nil {
			t.Fatalf("expected valid dispatch request, got %v", err)
		}

		cases := []struct {
			name    string
			mutate  func(*JobDispatchRequest)
			wantErr error
		}{
			{"unknown kind", func(r *JobDispatchRequest) { r.Kind = "remux" }, ErrUnknownJobKind},
			{"missing lease_id", func(r *JobDispatchRequest) { r.LeaseID = "" }, ErrInvalidField},
			{"missing item_id", func(r *JobDispatchRequest) { r.ItemID = "" }, ErrInvalidField},
			{"file scheme source URL", func(r *JobDispatchRequest) { r.SourceURL = "file:///etc/passwd" }, ErrInvalidURL},
			{"source URL with creds", func(r *JobDispatchRequest) { r.SourceURL = "https://u:p@goby.internal/m" }, ErrInvalidURL},
			{"source URL with fragment", func(r *JobDispatchRequest) { r.SourceURL = "https://goby.internal/m#1" }, ErrInvalidURL},
			{"invalid output upload URL", func(r *JobDispatchRequest) { r.OutputUploadURL = "ftp://upload.internal/x" }, ErrInvalidURL},
			{"oversized source ticket", func(r *JobDispatchRequest) { r.SourceTicket = strings.Repeat("t", MaxSourceTicketLength+1) }, ErrInvalidField},
			{"unknown required backend", func(r *JobDispatchRequest) { r.RequiredBackend = "cuda" }, ErrUnknownBackend},
			{"invalid required encoder", func(r *JobDispatchRequest) { r.RequiredEncoder = "h264;rm" }, ErrInvalidField},
			{"invalid plan JSON", func(r *JobDispatchRequest) { r.PlanJSON = json.RawMessage(`{bad json`) }, ErrInvalidField},
			{"oversized plan JSON", func(r *JobDispatchRequest) {
				r.PlanJSON = json.RawMessage(`"` + strings.Repeat("x", MaxPlanJSONBytes) + `"`)
			}, ErrInvalidField},
			{"negative deadline", func(r *JobDispatchRequest) { r.DeadlineUnix = -5 }, ErrInvalidField},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := validDispatchRequest()
				tc.mutate(&req)
				if err := req.Validate(); !errors.Is(err, tc.wantErr) {
					t.Fatalf("got error %v, want %v", err, tc.wantErr)
				}
			})
		}
	})

	t.Run("JobStatusResponse valid and invalid cases", func(t *testing.T) {
		for _, st := range []JobState{JobStateQueued, JobStateRunning, JobStateCompleted, JobStateFailed, JobStateCanceled} {
			resp := JobStatusResponse{
				LeaseID:         "lease-001",
				WorkerID:        "worker-1",
				State:           st,
				ProgressPercent: 55.5,
				ErrorCode:       "",
				UpdatedUnix:     1700000000,
			}
			if err := resp.Validate(); err != nil {
				t.Fatalf("state %q unexpectedly invalid: %v", st, err)
			}
		}

		cases := []struct {
			name    string
			mutate  func(*JobStatusResponse)
			wantErr error
		}{
			{"unknown state", func(s *JobStatusResponse) { s.State = "paused" }, ErrUnknownJobState},
			{"negative progress", func(s *JobStatusResponse) { s.ProgressPercent = -0.01 }, ErrInvalidField},
			{"progress over 100", func(s *JobStatusResponse) { s.ProgressPercent = 100.01 }, ErrInvalidField},
			{"NaN progress", func(s *JobStatusResponse) { s.ProgressPercent = math.NaN() }, ErrInvalidField},
			{"oversized error code", func(s *JobStatusResponse) { s.ErrorCode = strings.Repeat("E", MaxErrorCodeLength+1) }, ErrInvalidField},
			{"control char error code", func(s *JobStatusResponse) { s.ErrorCode = "ERR\nINJECT" }, ErrInvalidField},
			{"negative updated_unix", func(s *JobStatusResponse) { s.UpdatedUnix = -1 }, ErrInvalidField},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resp := JobStatusResponse{
					LeaseID:         "lease-001",
					WorkerID:        "worker-1",
					State:           JobStateRunning,
					ProgressPercent: 10,
					UpdatedUnix:     1700000000,
				}
				tc.mutate(&resp)
				if err := resp.Validate(); !errors.Is(err, tc.wantErr) {
					t.Fatalf("got error %v, want %v", err, tc.wantErr)
				}
			})
		}
	})
}

func TestSignerHMACAuth(t *testing.T) {
	if _, err := NewSigner([]byte("too-short")); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("expected ErrInvalidSecret for short key, got %v", err)
	}

	secret := testSecret()
	signer, err := NewSigner(secret)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	// Mutate caller slice to verify Signer copied the secret defensively.
	secret[0] ^= 0xff

	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	body := []byte(`{"lease_id":"lease-1"}`)

	headers, err := signer.SignHeaders(http.MethodPost, PathJobs, body, "worker-gpu-1", now)
	if err != nil {
		t.Fatalf("SignHeaders: %v", err)
	}

	gotWorkerID, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, body, now)
	if err != nil {
		t.Fatalf("VerifyRequest valid: %v", err)
	}
	if gotWorkerID != "worker-gpu-1" {
		t.Fatalf("got workerID %q, want worker-gpu-1", gotWorkerID)
	}

	// Exact ±30s boundary timestamps must succeed.
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, body, now.Add(MaxClockSkew)); err != nil {
		t.Fatalf("expected +30s boundary to pass, got %v", err)
	}
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, body, now.Add(-MaxClockSkew)); err != nil {
		t.Fatalf("expected -30s boundary to pass, got %v", err)
	}

	// Expired (> +30s) and future (< -30s) replay windows must fail.
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, body, now.Add(MaxClockSkew+time.Second)); !errors.Is(err, ErrTimestampOutOfWindow) {
		t.Fatalf("expected ErrTimestampOutOfWindow for expired request, got %v", err)
	}
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, body, now.Add(-(MaxClockSkew + time.Second))); !errors.Is(err, ErrTimestampOutOfWindow) {
		t.Fatalf("expected ErrTimestampOutOfWindow for future request, got %v", err)
	}

	// Tampered body, path, method, worker ID, and secret must fail.
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, headers, []byte(`{"lease_id":"lease-2"}`), now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered body, got %v", err)
	}
	if _, err := signer.VerifyRequest(http.MethodPost, "/v1/jobs/other", headers, body, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered path, got %v", err)
	}
	if _, err := signer.VerifyRequest(http.MethodGet, PathJobs, headers, body, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered method, got %v", err)
	}

	tamperedWorkerHeaders := headers.Clone()
	tamperedWorkerHeaders.Set(HeaderWorkerID, "worker-gpu-2")
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, tamperedWorkerHeaders, body, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for tampered worker ID, got %v", err)
	}

	otherSigner, err := NewSigner([]byte("ffffffffffffffffffffffffffffffffffffffffffffffff"))
	if err != nil {
		t.Fatalf("NewSigner other: %v", err)
	}
	if _, err := otherSigner.VerifyRequest(http.MethodPost, PathJobs, headers, body, now); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expected ErrInvalidSignature for wrong secret, got %v", err)
	}

	// Missing or duplicate headers must fail.
	dupHeaders := headers.Clone()
	dupHeaders.Add(HeaderSignature, headers.Get(HeaderSignature))
	if _, err := signer.VerifyRequest(http.MethodPost, PathJobs, dupHeaders, body, now); !errors.Is(err, ErrMissingAuthHeader) {
		t.Fatalf("expected ErrMissingAuthHeader for duplicate header, got %v", err)
	}

	// Newline injection in path or method must be rejected.
	if _, err := signer.SignHeaders("POST\nEVIL", PathJobs, body, "worker-1", now); !errors.Is(err, ErrInvalidField) {
		t.Fatalf("expected ErrInvalidField for newline in method, got %v", err)
	}
	if _, err := signer.SignHeaders(http.MethodPost, "/v1/jobs\nEVIL", body, "worker-1", now); !errors.Is(err, ErrInvalidField) {
		t.Fatalf("expected ErrInvalidField for newline in path, got %v", err)
	}
}

func TestRegistrySchedulerSelectionAndReservations(t *testing.T) {
	now := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	reg := NewRegistry(RegistryOptions{
		HeartbeatTTL: 30 * time.Second,
		Now:          clock,
	})

	// Register three workers: GPU VAAPI (4 slots), GPU NVENC (2 slots), Software-only (4 slots).
	vaapiWorker := validRegistration("worker-vaapi", "https://vaapi.internal:8443")
	vaapiWorker.Capabilities = HardwareCapabilities{
		Backends:         []string{BackendVAAPI, BackendSoftware},
		Encoders:         []string{"h264_vaapi", "hevc_vaapi", "libx264"},
		MaxEncodeSlots:   4,
		MaxAnalysisSlots: 2,
	}
	nvencWorker := validRegistration("worker-nvenc", "https://nvenc.internal:8443")
	nvencWorker.Capabilities = HardwareCapabilities{
		Backends:         []string{BackendNVENC, BackendSoftware},
		Encoders:         []string{"h264_nvenc", "hevc_nvenc", "libx264"},
		MaxEncodeSlots:   2,
		MaxAnalysisSlots: 4,
	}
	swWorker := validRegistration("worker-sw", "https://sw.internal:8443")
	swWorker.Capabilities = HardwareCapabilities{
		Backends:         []string{BackendSoftware},
		Encoders:         []string{"libx264", "libsvtav1"},
		MaxEncodeSlots:   4,
		MaxAnalysisSlots: 4,
	}

	for _, w := range []WorkerRegistration{vaapiWorker, nvencWorker, swWorker} {
		if err := reg.Register(w); err != nil {
			t.Fatalf("Register %s: %v", w.WorkerID, err)
		}
	}

	// Capability filtering: NVENC + hevc_nvenc must select worker-nvenc.
	picked, err := reg.SelectWorker(DispatchRequirements{
		Kind:            JobKindTranscode,
		RequiredBackend: BackendNVENC,
		RequiredEncoder: "hevc_nvenc",
	})
	if err != nil {
		t.Fatalf("SelectWorker NVENC: %v", err)
	}
	if picked.WorkerID != "worker-nvenc" {
		t.Fatalf("got %q, want worker-nvenc", picked.WorkerID)
	}

	// Capability filtering: software + libsvtav1 must select worker-sw.
	picked, err = reg.SelectWorker(DispatchRequirements{
		Kind:            JobKindTranscode,
		RequiredBackend: BackendSoftware,
		RequiredEncoder: "libsvtav1",
	})
	if err != nil {
		t.Fatalf("SelectWorker sw: %v", err)
	}
	if picked.WorkerID != "worker-sw" {
		t.Fatalf("got %q, want worker-sw", picked.WorkerID)
	}

	// Unsatisfiable capability returns ErrNoEligibleWorker.
	if _, err := reg.SelectWorker(DispatchRequirements{
		Kind:            JobKindTranscode,
		RequiredBackend: BackendQSV,
	}); !errors.Is(err, ErrNoEligibleWorker) {
		t.Fatalf("expected ErrNoEligibleWorker for QSV, got %v", err)
	}

	// Least-loaded selection by utilization ratio & deterministic tie-breaking.
	// worker-nvenc: 1/2 = 0.50, worker-vaapi: 2/4 = 0.50, worker-sw: 1/4 = 0.25 -> worker-sw wins.
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-nvenc", ActiveEncode: 1, ActiveAnalysis: 0, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat nvenc: %v", err)
	}
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-vaapi", ActiveEncode: 2, ActiveAnalysis: 0, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat vaapi: %v", err)
	}
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-sw", ActiveEncode: 1, ActiveAnalysis: 0, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat sw: %v", err)
	}

	picked, err = reg.SelectWorker(DispatchRequirements{Kind: JobKindTranscode, RequiredEncoder: "libx264"})
	if err != nil {
		t.Fatalf("SelectWorker least-loaded: %v", err)
	}
	if picked.WorkerID != "worker-sw" {
		t.Fatalf("got %q, want worker-sw (0.25 utilization)", picked.WorkerID)
	}

	// Reserve one encode slot on worker-sw so all three tie at 0.50 (2/4, 1/2, 2/4).
	// Deterministic lexicographical tie-break must pick "worker-nvenc".
	releaseSW, err := reg.ReserveSlot("worker-sw", JobKindTranscode)
	if err != nil {
		t.Fatalf("ReserveSlot sw: %v", err)
	}
	picked, err = reg.SelectWorker(DispatchRequirements{Kind: JobKindTranscode, RequiredEncoder: "libx264"})
	if err != nil {
		t.Fatalf("SelectWorker tie-break: %v", err)
	}
	if picked.WorkerID != "worker-nvenc" {
		t.Fatalf("got %q, want worker-nvenc on 0.50 tie-break", picked.WorkerID)
	}

	// Reserve remaining slot on worker-nvenc (2/2 -> full), verify further reservation fails.
	releaseNVENC, err := reg.ReserveSlot("worker-nvenc", JobKindTranscode)
	if err != nil {
		t.Fatalf("ReserveSlot nvenc: %v", err)
	}
	if _, err := reg.ReserveSlot("worker-nvenc", JobKindTranscode); !errors.Is(err, ErrWorkerAtCapacity) {
		t.Fatalf("expected ErrWorkerAtCapacity on full nvenc worker, got %v", err)
	}

	// With worker-nvenc full, worker-sw (2/4) vs worker-vaapi (2/4) -> tie-break picks "worker-sw".
	picked, err = reg.SelectWorker(DispatchRequirements{Kind: JobKindTranscode, RequiredEncoder: "libx264"})
	if err != nil {
		t.Fatalf("SelectWorker after nvenc full: %v", err)
	}
	if picked.WorkerID != "worker-sw" {
		t.Fatalf("got %q, want worker-sw", picked.WorkerID)
	}

	// Release is idempotent (calling twice must not underflow or double-release).
	releaseNVENC()
	releaseNVENC()
	releaseSW()

	// Analysis jobs schedule independently of encode load.
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-vaapi", ActiveEncode: 4, ActiveAnalysis: 0, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat vaapi analysis: %v", err)
	}
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-nvenc", ActiveEncode: 2, ActiveAnalysis: 2, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat nvenc analysis: %v", err)
	}
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-sw", ActiveEncode: 4, ActiveAnalysis: 3, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat sw analysis: %v", err)
	}
	picked, err = reg.SelectWorker(DispatchRequirements{Kind: JobKindAnalysis})
	if err != nil {
		t.Fatalf("SelectWorker analysis: %v", err)
	}
	if picked.WorkerID != "worker-vaapi" {
		t.Fatalf("got %q, want worker-vaapi (0/2 analysis)", picked.WorkerID)
	}

	// Unhealthy worker is excluded.
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-vaapi", ActiveEncode: 0, ActiveAnalysis: 0, Healthy: false}); err != nil {
		t.Fatalf("Heartbeat vaapi unhealthy: %v", err)
	}
	if _, err := reg.ReserveSlot("worker-vaapi", JobKindAnalysis); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("expected ErrWorkerUnavailable for unhealthy worker, got %v", err)
	}

	// Expiry & PruneExpired: advance 20s, refresh only worker-sw, advance another 15s (total 35s > 30s TTL).
	advance(20 * time.Second)
	if err := reg.Heartbeat(WorkerHeartbeat{WorkerID: "worker-sw", ActiveEncode: 0, ActiveAnalysis: 0, Healthy: true}); err != nil {
		t.Fatalf("Heartbeat sw refresh: %v", err)
	}
	advance(15 * time.Second)

	// Only worker-sw is still fresh.
	picked, err = reg.SelectWorker(DispatchRequirements{Kind: JobKindTranscode})
	if err != nil {
		t.Fatalf("SelectWorker after expiry: %v", err)
	}
	if picked.WorkerID != "worker-sw" {
		t.Fatalf("got %q, want worker-sw", picked.WorkerID)
	}
	if _, err := reg.ReserveSlot("worker-nvenc", JobKindTranscode); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("expected ErrWorkerUnavailable for expired worker, got %v", err)
	}

	if pruned := reg.PruneExpired(); pruned != 2 {
		t.Fatalf("PruneExpired = %d, want 2", pruned)
	}
	snaps := reg.Snapshot()
	if len(snaps) != 1 || snaps[0].WorkerID != "worker-sw" {
		t.Fatalf("unexpected remaining snapshot: %+v", snaps)
	}

	// Unregister + re-register isolation against stale release closures.
	staleRelease, err := reg.ReserveSlot("worker-sw", JobKindTranscode)
	if err != nil {
		t.Fatalf("ReserveSlot before unregister: %v", err)
	}
	reg.Unregister("worker-sw")
	if err := reg.Register(swWorker); err != nil {
		t.Fatalf("re-Register sw: %v", err)
	}
	newRelease, err := reg.ReserveSlot("worker-sw", JobKindTranscode)
	if err != nil {
		t.Fatalf("ReserveSlot after re-register: %v", err)
	}
	staleRelease() // Must NOT decrement the new entry's reservation!
	snaps = reg.Snapshot()
	if snaps[0].ReservedEncode != 1 {
		t.Fatalf("stale release corrupted new entry: ReservedEncode = %d, want 1", snaps[0].ReservedEncode)
	}
	newRelease()
}

func TestRegistryConcurrencyRaceSafety(t *testing.T) {
	reg := NewRegistry(RegistryOptions{HeartbeatTTL: 30 * time.Second})
	for i := 0; i < 4; i++ {
		id := "worker-" + string(rune('a'+i))
		w := validRegistration(id, "https://"+id+".internal:8443")
		w.Capabilities.MaxEncodeSlots = 4
		w.Capabilities.MaxAnalysisSlots = 4
		if err := reg.Register(w); err != nil {
			t.Fatalf("Register %s: %v", id, err)
		}
	}

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "worker-" + string(rune('a'+(idx%4)))
			for i := 0; i < 50; i++ {
				_ = reg.Heartbeat(WorkerHeartbeat{
					WorkerID:       id,
					ActiveEncode:   i % 3,
					ActiveAnalysis: i % 2,
					LoadAverage:    float64(i%4) * 0.5,
					Healthy:        true,
				})
				if snap, err := reg.SelectWorker(DispatchRequirements{Kind: JobKindTranscode}); err == nil {
					if rel, err := reg.ReserveSlot(snap.WorkerID, JobKindTranscode); err == nil {
						rel()
					}
				}
				_ = reg.Snapshot()
				_ = reg.PruneExpired()
			}
		}(g)
	}
	wg.Wait()
}

func TestClientEndToEndMockWorker(t *testing.T) {
	signer, err := NewSigner(testSecret())
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	fixedNow := time.Date(2026, 12, 8, 18, 0, 0, 0, time.UTC)
	const workerID = "worker-gpu-01"

	var (
		mu   sync.Mutex
		jobs = make(map[string]JobStatusResponse)
	)

	mockWorker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		gotWorkerID, err := signer.VerifyRequest(r.Method, r.URL.EscapedPath(), r.Header, body, fixedNow)
		if err != nil {
			http.Error(w, err.Error(), http.StatusUnauthorized)
			return
		}
		if gotWorkerID != workerID {
			http.Error(w, "wrong worker target", http.StatusForbidden)
			return
		}

		// Strip optional /worker-api prefix to test prefixed BaseURLs too.
		path := strings.TrimPrefix(r.URL.EscapedPath(), "/worker-api")

		switch {
		case r.Method == http.MethodPost && path == PathJobs:
			var req JobDispatchRequest
			if err := json.Unmarshal(body, &req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if err := req.Validate(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			status := JobStatusResponse{
				LeaseID:         req.LeaseID,
				WorkerID:        workerID,
				State:           JobStateQueued,
				ProgressPercent: 0,
				UpdatedUnix:     fixedNow.Unix(),
			}
			mu.Lock()
			jobs[req.LeaseID] = status
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(status)

		case r.Method == http.MethodGet && strings.HasPrefix(path, PathJobs+"/"):
			leaseID := strings.TrimPrefix(path, PathJobs+"/")
			mu.Lock()
			status, ok := jobs[leaseID]
			if ok && status.State == JobStateQueued {
				status.State = JobStateRunning
				status.ProgressPercent = 42.5
				status.UpdatedUnix = fixedNow.Add(5 * time.Second).Unix()
				jobs[leaseID] = status
			}
			mu.Unlock()
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(status)

		case r.Method == http.MethodPost && strings.HasPrefix(path, PathJobs+"/") && strings.HasSuffix(path, "/cancel"):
			leaseID := strings.TrimSuffix(strings.TrimPrefix(path, PathJobs+"/"), "/cancel")
			mu.Lock()
			status, ok := jobs[leaseID]
			if ok {
				status.State = JobStateCanceled
				status.UpdatedUnix = fixedNow.Add(10 * time.Second).Unix()
				jobs[leaseID] = status
			}
			mu.Unlock()
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusNoContent)

		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer mockWorker.Close()

	client, err := NewClientWithOptions(signer, ClientOptions{
		Now: func() time.Time { return fixedNow },
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions: %v", err)
	}

	// Verify hardened HTTP client defaults.
	if client.HTTPClient().Timeout != DefaultClientTimeout {
		t.Fatalf("Timeout = %v, want %v", client.HTTPClient().Timeout, DefaultClientTimeout)
	}
	if tr, ok := client.HTTPClient().Transport.(*http.Transport); !ok || tr.Proxy != nil {
		t.Fatalf("expected *http.Transport with Proxy == nil")
	}

	worker := WorkerSnapshot{
		WorkerID: workerID,
		BaseURL:  mockWorker.URL + "/worker-api",
	}

	ctx := context.Background()
	req := validDispatchRequest()

	// 1. SubmitJob
	submitted, err := client.SubmitJob(ctx, worker, req)
	if err != nil {
		t.Fatalf("SubmitJob: %v", err)
	}
	if submitted.State != JobStateQueued || submitted.LeaseID != req.LeaseID || submitted.WorkerID != workerID {
		t.Fatalf("unexpected submitted status: %+v", submitted)
	}

	// 2. PollJob (transitions queued -> running)
	polled, err := client.PollJob(ctx, worker, req.LeaseID)
	if err != nil {
		t.Fatalf("PollJob running: %v", err)
	}
	if polled.State != JobStateRunning || polled.ProgressPercent != 42.5 {
		t.Fatalf("unexpected polled status: %+v", polled)
	}

	// 3. CancelJob
	if err := client.CancelJob(ctx, worker, req.LeaseID); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}

	// 4. PollJob after cancel -> canceled
	canceled, err := client.PollJob(ctx, worker, req.LeaseID)
	if err != nil {
		t.Fatalf("PollJob canceled: %v", err)
	}
	if canceled.State != JobStateCanceled {
		t.Fatalf("got state %q, want canceled", canceled.State)
	}

	// 5. Client with wrong secret gets 401 HTTPError from worker.
	badSigner, err := NewSigner([]byte("zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"))
	if err != nil {
		t.Fatalf("NewSigner bad: %v", err)
	}
	badClient, err := NewClientWithOptions(badSigner, ClientOptions{Now: func() time.Time { return fixedNow }})
	if err != nil {
		t.Fatalf("NewClientWithOptions bad: %v", err)
	}
	_, err = badClient.PollJob(ctx, worker, req.LeaseID)
	var httpErr *HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 error for wrong secret, got %v", err)
	}

	// 6. Client with stale timestamp gets 401 HTTPError from worker.
	staleClient, err := NewClientWithOptions(signer, ClientOptions{
		Now: func() time.Time { return fixedNow.Add(-2 * time.Minute) },
	})
	if err != nil {
		t.Fatalf("NewClientWithOptions stale: %v", err)
	}
	_, err = staleClient.PollJob(ctx, worker, req.LeaseID)
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected HTTP 401 error for stale timestamp, got %v", err)
	}
}

func TestClientHardeningRedirectCapAndMismatch(t *testing.T) {
	signer, err := NewSigner(testSecret())
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	client, err := NewClient(signer)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	t.Run("redirects are disallowed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/other", http.StatusFound)
		}))
		defer srv.Close()

		_, err := client.PollJob(context.Background(), WorkerSnapshot{WorkerID: "w1", BaseURL: srv.URL}, "lease-1")
		if !errors.Is(err, ErrRedirectDisallowed) {
			t.Fatalf("got error %v, want ErrRedirectDisallowed", err)
		}
	})

	t.Run("response body cap enforced", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(bytes.Repeat([]byte("a"), int(MaxResponseBodyBytes)+128))
		}))
		defer srv.Close()

		_, err := client.PollJob(context.Background(), WorkerSnapshot{WorkerID: "w1", BaseURL: srv.URL}, "lease-1")
		if !errors.Is(err, ErrResponseTooLarge) {
			t.Fatalf("got error %v, want ErrResponseTooLarge", err)
		}
	})

	t.Run("mismatched worker or lease ID rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JobStatusResponse{
				LeaseID:         "lease-other",
				WorkerID:        "w1",
				State:           JobStateRunning,
				ProgressPercent: 10,
				UpdatedUnix:     1700000000,
			})
		}))
		defer srv.Close()

		_, err := client.PollJob(context.Background(), WorkerSnapshot{WorkerID: "w1", BaseURL: srv.URL}, "lease-1")
		if !errors.Is(err, ErrUnexpectedResponse) {
			t.Fatalf("got error %v, want ErrUnexpectedResponse", err)
		}
	})
}
