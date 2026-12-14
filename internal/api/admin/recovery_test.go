package adminapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
)

type stubRecoveryExtOps struct {
	snap adminapi.ExtendedOpsMetricsSnapshot
}

func (s stubRecoveryExtOps) ExtendedOpsMetrics() adminapi.ExtendedOpsMetricsSnapshot {
	return s.snap
}

type stubRecoveryKeyRotator struct {
	status adminapi.KeyRingStatus
}

func (s stubRecoveryKeyRotator) RotateTicketKeys(_ ticket.KeyRing) error     { return nil }
func (s stubRecoveryKeyRotator) RotateWorkerKeys(_ workerwire.KeyRing) error { return nil }
func (s stubRecoveryKeyRotator) KeyRingStatus() adminapi.KeyRingStatus       { return s.status }

type stubRecoveryLibraries struct {
	libs []adminapi.LibrarySummary
}

func (s stubRecoveryLibraries) ListLibraries(_ context.Context) ([]adminapi.LibrarySummary, error) {
	return s.libs, nil
}
func (s stubRecoveryLibraries) CreateLibrary(_ context.Context, _ adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	return adminapi.LibrarySummary{}, errors.New("not implemented")
}
func (s stubRecoveryLibraries) UpdateLibrary(_ context.Context, _ int64, _ adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	return adminapi.LibrarySummary{}, errors.New("not implemented")
}
func (s stubRecoveryLibraries) DeleteLibrary(_ context.Context, _ int64) error {
	return errors.New("not implemented")
}

func TestRecoveryReadinessAuthAndReadOnlyMethod(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 14, 30, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("recovery-auth-node")
	t.Cleanup(func() { _ = evBus.Close() })

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "viewer",
		Password: "viewer-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("create viewer: %v", err)
	}

	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(ctx, "viewer", "viewer-password", "Player", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:   "recovery-auth-node",
		Identity: idSvc,
		Now:      nowFn,
	})
	routes := h.Routes()

	cases := []struct {
		name   string
		method string
		token  string
		want   int
	}{
		{name: "unauthenticated", method: http.MethodGet, token: "", want: http.StatusUnauthorized},
		{name: "invalid_token", method: http.MethodGet, token: "bogus", want: http.StatusUnauthorized},
		{name: "non_admin", method: http.MethodGet, token: userTok, want: http.StatusForbidden},
		{name: "post_rejected", method: http.MethodPost, token: adminTok, want: http.StatusMethodNotAllowed},
		{name: "admin_get_ok", method: http.MethodGet, token: adminTok, want: http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/admin/v1/recovery/readiness", nil)
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			rec := httptest.NewRecorder()
			routes.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("%s status = %d, want %d (body=%s)", tc.name, rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}

func TestRecoveryReadinessTelemetrySnapshot(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("goby-ha-node-1")
	t.Cleanup(func() { _ = evBus.Close() })

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	adminUser, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "alice-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("create alice: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), evBus, playstate.Config{NodeID: "goby-ha-node-1"})
	psSvc.ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID:  42,
		UserID:     adminUser.ID,
		ItemID:     101,
		AssetID:    501,
		Tier:       "direct_play",
		PositionMS: 12_000,
		NodeID:     "goby-ha-node-1",
		UpdatedAt:  now.Unix(),
	}, now)

	workers := compute.NewWorkerRegistry(compute.NewMemoryWorkerRepo(), evBus, 45*time.Second)
	workers.SetClock(nowFn)
	if err := workers.Heartbeat(ctx, compute.WorkerRecord{
		WorkerID:      "worker-gpu-1",
		AdvertiseURL:  "http://10.0.0.10:8097",
		EncodeSlots:   4,
		FreeSlots:     3,
		LastHeartbeat: now,
	}); err != nil {
		t.Fatalf("heartbeat worker-gpu-1: %v", err)
	}
	if err := workers.Heartbeat(ctx, compute.WorkerRecord{
		WorkerID:      "worker-gpu-2",
		AdvertiseURL:  "http://10.0.0.11:8097",
		EncodeSlots:   4,
		FreeSlots:     4,
		LastHeartbeat: now,
	}); err != nil {
		t.Fatalf("heartbeat worker-gpu-2: %v", err)
	}
	if err := workers.MarkDraining(ctx, "worker-gpu-2", true); err != nil {
		t.Fatalf("drain worker-gpu-2: %v", err)
	}

	casStore, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:      "goby-ha-node-1",
		Identity:    idSvc,
		Playstate:   psSvc,
		Workers:     workers,
		ExportBlobs: casStore,
		Libraries: stubRecoveryLibraries{libs: []adminapi.LibrarySummary{
			{ID: 1, Name: "Movies", Kind: "movie", StorageURI: "/media/movies"},
			{ID: 2, Name: "Series", Kind: "tv", StorageURI: "/media/tv"},
		}},
		KeyRotator: stubRecoveryKeyRotator{
			status: adminapi.KeyRingStatus{
				TicketActiveEpoch: 3,
				TicketKeyCount:    2,
				WorkerActiveEpoch: 2,
				WorkerKeyCount:    1,
			},
		},
		HealthChecker: func(_ context.Context) error { return nil },
		Now:           nowFn,
	})
	h.SetExtendedOpsMetrics(stubRecoveryExtOps{
		snap: adminapi.ExtendedOpsMetricsSnapshot{
			SearchVisibilityLag: 250 * time.Millisecond,
			SearchReady:         true,
			SearchRebuilding:    false,
			SearchDegraded:      false,
			SearchLastSeq:       8842,
			JobsQueued:          2,
			JobsRunning:         1,
			JobsFailed:          0,
			RevocationStale:     false,
		},
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/recovery/readiness", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}

	var resp adminapi.RecoveryReadinessResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if resp.NodeID != "goby-ha-node-1" {
		t.Errorf("NodeID = %q, want goby-ha-node-1", resp.NodeID)
	}
	if !resp.CheckedAt.Equal(now) {
		t.Errorf("CheckedAt = %v, want %v", resp.CheckedAt, now)
	}
	if resp.HealthStatus != "ok" {
		t.Errorf("HealthStatus = %q, want ok", resp.HealthStatus)
	}
	if resp.OnlineRestoreSupported {
		t.Error("OnlineRestoreSupported must always be false")
	}
	if resp.BackupFormat != "goby.backup.v1" {
		t.Errorf("BackupFormat = %q, want goby.backup.v1", resp.BackupFormat)
	}
	if !resp.BlobStoreConfigured {
		t.Error("BlobStoreConfigured = false, want true")
	}
	if resp.ActiveStreams != 1 {
		t.Errorf("ActiveStreams = %d, want 1", resp.ActiveStreams)
	}
	if resp.ActiveWorkers != 1 {
		t.Errorf("ActiveWorkers = %d, want 1 (non-draining)", resp.ActiveWorkers)
	}
	if resp.JobsQueued != 2 || resp.JobsRunning != 1 || resp.JobsFailed != 0 {
		t.Errorf("jobs = (%d,%d,%d), want (2,1,0)", resp.JobsQueued, resp.JobsRunning, resp.JobsFailed)
	}
	if resp.LibrariesCount != 2 || resp.UsersCount != 2 {
		t.Errorf("counts = (libs=%d, users=%d), want (2, 2)", resp.LibrariesCount, resp.UsersCount)
	}
	if !resp.Search.Available || !resp.Search.Ready || resp.Search.Rebuilding || resp.Search.Degraded || resp.Search.LastSeq != 8842 {
		t.Errorf("unexpected search status: %+v", resp.Search)
	}
	if !resp.KeyRing.Configured || resp.KeyRing.TicketActiveEpoch != 3 || resp.KeyRing.TicketKeyCount != 2 || resp.KeyRing.WorkerActiveEpoch != 2 || resp.KeyRing.WorkerKeyCount != 1 {
		t.Errorf("unexpected key ring summary: %+v", resp.KeyRing)
	}
	if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "postgres://") {
		t.Errorf("response body must never contain secrets or database URLs: %s", rec.Body.String())
	}
}

func TestRecoveryReadinessDegradedHealthAndQueueFallback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("recovery-fallback-node")
	t.Cleanup(func() { _ = evBus.Close() })

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}

	memQueue := jobs.NewMemoryQueue()
	if _, _, err := memQueue.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        "library.scan",
		ResourceKey: "library:1",
		Payload:     []byte(`{"library_id":1}`),
	}); err != nil {
		t.Fatalf("enqueue job: %v", err)
	}

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:        "recovery-fallback-node",
		Identity:      idSvc,
		JobsQueue:     memQueue,
		HealthChecker: func(_ context.Context) error { return errors.New("pg down") },
		Now:           nowFn,
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/v1/recovery/readiness", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	rec := httptest.NewRecorder()
	h.Routes().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	var resp adminapi.RecoveryReadinessResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.HealthStatus != "unavailable" {
		t.Errorf("HealthStatus = %q, want unavailable", resp.HealthStatus)
	}
	if resp.OnlineRestoreSupported {
		t.Error("OnlineRestoreSupported must remain false")
	}
	if resp.JobsQueued != 1 {
		t.Errorf("JobsQueued fallback = %d, want 1", resp.JobsQueued)
	}
	if resp.Search.Available {
		t.Errorf("Search.Available = true when extOpsMetrics not wired, want false")
	}
	if resp.KeyRing.Configured {
		t.Errorf("KeyRing.Configured = true when keyRotator not wired, want false")
	}
}
