package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type memMetadataAdmin struct {
	mu       sync.RWMutex
	docs     map[int64]adminapi.MetadataDocument
	registry *metacodec.Registry
}

func newMemMetadataAdmin() *memMetadataAdmin {
	return &memMetadataAdmin{
		docs:     make(map[int64]adminapi.MetadataDocument),
		registry: metacodec.DefaultRegistry(),
	}
}

func (m *memMetadataAdmin) seed(itemID int64, doc metacodec.CanonicalMetadata, locked []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.docs[itemID] = adminapi.MetadataDocument{
		ItemID:       itemID,
		Metadata:     doc.Clone(),
		LockedFields: append([]string(nil), locked...),
	}
}

func (m *memMetadataAdmin) GetMetadata(_ context.Context, itemID int64) (adminapi.MetadataDocument, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	doc, ok := m.docs[itemID]
	if !ok {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	return adminapi.MetadataDocument{
		ItemID:       doc.ItemID,
		Metadata:     doc.Metadata.Clone(),
		LockedFields: append([]string(nil), doc.LockedFields...),
	}, nil
}

func (m *memMetadataAdmin) UpdateMetadata(_ context.Context, itemID int64, doc metacodec.CanonicalMetadata, lockFields []string) (adminapi.MetadataDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.docs[itemID]; !ok {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	updated := adminapi.MetadataDocument{
		ItemID:       itemID,
		Metadata:     doc.Clone(),
		LockedFields: append([]string(nil), lockFields...),
	}
	m.docs[itemID] = updated
	return updated, nil
}

func (m *memMetadataAdmin) ImportMetadata(_ context.Context, itemID int64, format string, r io.Reader) (adminapi.MetadataDocument, error) {
	codec, ok := m.registry.Get(format)
	if !ok {
		return adminapi.MetadataDocument{}, metacodec.ErrUnknownCodec
	}
	incoming, err := codec.Decode(r)
	if err != nil {
		return adminapi.MetadataDocument{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.docs[itemID]
	if !exists {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	merged := metacodec.ApplyWithLocks(cur.Metadata, incoming, cur.LockedFields)
	cur.Metadata = merged
	m.docs[itemID] = cur
	return adminapi.MetadataDocument{
		ItemID:       cur.ItemID,
		Metadata:     cur.Metadata.Clone(),
		LockedFields: append([]string(nil), cur.LockedFields...),
	}, nil
}

func (m *memMetadataAdmin) ExportMetadata(_ context.Context, itemID int64, format string, w io.Writer) (string, error) {
	codec, ok := m.registry.Get(format)
	if !ok {
		return "", metacodec.ErrUnknownCodec
	}
	m.mu.RLock()
	cur, exists := m.docs[itemID]
	m.mu.RUnlock()
	if !exists {
		return "", adminapi.ErrMetadataNotFound
	}
	if err := codec.Encode(w, cur.Metadata); err != nil {
		return "", err
	}
	if format == "emby_nfo" || format == "plex" {
		return "application/xml; charset=utf-8", nil
	}
	return "application/json; charset=utf-8", nil
}

type adminTestEnv struct {
	now        time.Time
	idSvc      *identity.Service
	psSvc      *playstate.Service
	workers    *compute.WorkerRegistry
	jobQueue   *jobs.MemoryQueue
	jobRunner  *jobs.Runner
	metaAdmin  *memMetadataAdmin
	segStore   *segcache.RingStore
	routes     http.Handler
	adminToken string
	userToken  string
	userID     int64
	userSessID int64
}

func setupAdminEnv(t *testing.T) *adminTestEnv {
	t.Helper()
	now := time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("admin-node-1")
	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	_, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	regularUser, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "viewer",
		Password:         "viewer-password",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create viewer: %v", err)
	}

	adminTok, _, err := idSvc.Authenticate(context.Background(), "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	userTok, userPrincipal, err := idSvc.Authenticate(context.Background(), "viewer", "viewer-password", "Player", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), evBus, playstate.Config{NodeID: "admin-node-1"})
	workers := compute.NewWorkerRegistry(compute.NewMemoryWorkerRepo(), evBus, 45*time.Second)
	workers.SetClock(nowFn)
	jobQueue := jobs.NewMemoryQueue()
	jobRunner := jobs.NewRunner(jobQueue, evBus, jobs.RunnerConfig{NodeID: "admin-node-1"})
	metaAdmin := newMemMetadataAdmin()
	metaAdmin.seed(42, metacodec.CanonicalMetadata{
		Format:      metacodec.FormatTag,
		Version:     metacodec.FormatVersion,
		Kind:        metacodec.KindMovie,
		Title:       "Original Title",
		Overview:    "Initial overview",
		ReleaseYear: 2024,
	}, nil)

	segStore, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:       "admin-node-1",
		Identity:     idSvc,
		Playstate:    psSvc,
		Workers:      workers,
		Jobs:         jobRunner,
		Metadata:     metaAdmin,
		SegmentStats: segStore,
		Now:          nowFn,
	})

	return &adminTestEnv{
		now:        now,
		idSvc:      idSvc,
		psSvc:      psSvc,
		workers:    workers,
		jobQueue:   jobQueue,
		jobRunner:  jobRunner,
		metaAdmin:  metaAdmin,
		segStore:   segStore,
		routes:     h.Routes(),
		adminToken: adminTok,
		userToken:  userTok,
		userID:     regularUser.ID,
		userSessID: userPrincipal.SessionID,
	}
}

func doAdminJSON(t *testing.T, handler http.Handler, method, target, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, r)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestHealthzAndAdminRBACEnforcement(t *testing.T) {
	env := setupAdminEnv(t)

	// GET /healthz must succeed unauthenticated.
	hzRec := doAdminJSON(t, env.routes, http.MethodGet, "/healthz", "", nil)
	if hzRec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", hzRec.Code, hzRec.Body.String())
	}
	var hz adminapi.HealthResponse
	if err := json.Unmarshal(hzRec.Body.Bytes(), &hz); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if hz.Status != "ok" || hz.NodeID != "admin-node-1" {
		t.Fatalf("unexpected healthz response: %+v", hz)
	}

	adminRoutes := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/v1/users"},
		{http.MethodPost, "/admin/v1/users"},
		{http.MethodPatch, "/admin/v1/users/2/policy"},
		{http.MethodPost, "/admin/v1/users/2/disable"},
		{http.MethodDelete, "/admin/v1/sessions/2"},
		{http.MethodPost, "/admin/v1/libraries/1/scan"},
		{http.MethodGet, "/admin/v1/playback/active"},
		{http.MethodGet, "/admin/v1/playback/diagnostics"},
		{http.MethodGet, "/admin/v1/workers"},
		{http.MethodDelete, "/admin/v1/workers/gpu-1"},
		{http.MethodGet, "/admin/v1/items/42/metadata"},
		{http.MethodPut, "/admin/v1/items/42/metadata"},
		{http.MethodPost, "/admin/v1/items/42/metadata/import"},
		{http.MethodGet, "/admin/v1/items/42/metadata/export"},
		{http.MethodGet, "/admin/v1/metrics"},
	}

	for _, tc := range adminRoutes {
		// Unauthenticated -> 401.
		rec401 := doAdminJSON(t, env.routes, tc.method, tc.path, "", nil)
		if rec401.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without token: got %d, want 401", tc.method, tc.path, rec401.Code)
		}
		// Authenticated non-admin -> 403.
		rec403 := doAdminJSON(t, env.routes, tc.method, tc.path, env.userToken, nil)
		if rec403.Code != http.StatusForbidden {
			t.Errorf("%s %s as RoleUser: got %d, want 403", tc.method, tc.path, rec403.Code)
		}
	}
}

func TestAdminUserPolicyRevocationAndSessionControl(t *testing.T) {
	env := setupAdminEnv(t)

	// 1. List users.
	listRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/users", env.adminToken, nil)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list users status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	var listResp adminapi.UsersResponse
	_ = json.Unmarshal(listRec.Body.Bytes(), &listResp)
	if listResp.Total != 2 {
		t.Fatalf("expected 2 users, got %d", listResp.Total)
	}

	// 2. Create user (201) + duplicate conflict (409).
	createRec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/users", env.adminToken, map[string]any{
		"username":          "bob",
		"password":          "bob-secret",
		"role":              "user",
		"max_bitrate_bps":   8_000_000,
		"allowed_libraries": []int64{1, 2},
	})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create user status=%d body=%s", createRec.Code, createRec.Body.String())
	}
	var bob identity.User
	_ = json.Unmarshal(createRec.Body.Bytes(), &bob)
	if bob.Username != "bob" || bob.PolicyVersion != 1 || bob.MaxBitrateBPS != 8_000_000 {
		t.Fatalf("unexpected created user: %+v", bob)
	}

	dupRec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/users", env.adminToken, map[string]any{
		"username": "bob",
		"password": "other-password",
	})
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate username, got %d", dupRec.Code)
	}

	// 3. Policy update bumps policy_version and immediately revokes stale capability tickets.
	staleClaims := ticket.Claims{
		UserID:        env.userID,
		SessionID:     env.userSessID,
		AssetID:       501,
		PolicyVersion: 1,
	}
	if env.idSvc.RevocationCache().IsTicketRevoked(staleClaims, env.now) {
		t.Fatal("expected ticket valid before policy update")
	}

	patchRec := doAdminJSON(t, env.routes, http.MethodPatch, "/admin/v1/users/2/policy", env.adminToken, map[string]any{
		"max_bitrate_bps":   4_000_000,
		"allow_transcode":   false,
		"allowed_libraries": []int64{1, 3},
	})
	if patchRec.Code != http.StatusOK {
		t.Fatalf("patch policy status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}
	var patched identity.User
	_ = json.Unmarshal(patchRec.Body.Bytes(), &patched)
	if patched.PolicyVersion != 2 || patched.MaxBitrateBPS != 4_000_000 || patched.AllowTranscode {
		t.Fatalf("unexpected patched user: %+v", patched)
	}
	if !env.idSvc.RevocationCache().IsTicketRevoked(staleClaims, env.now) {
		t.Fatal("expected stale policy_version=1 ticket to be revoked immediately")
	}
	freshClaims := staleClaims
	freshClaims.PolicyVersion = 2
	if env.idSvc.RevocationCache().IsTicketRevoked(freshClaims, env.now) {
		t.Fatal("expected fresh policy_version=2 ticket to remain valid")
	}

	// 4. Revoke session immediately invalidates bearer token and session tickets.
	revRec := doAdminJSON(t, env.routes, http.MethodDelete, "/admin/v1/sessions/2", env.adminToken, nil)
	if revRec.Code != http.StatusNoContent {
		t.Fatalf("revoke session status=%d body=%s", revRec.Code, revRec.Body.String())
	}
	if !env.idSvc.RevocationCache().IsTicketRevoked(freshClaims, env.now) {
		t.Fatal("expected session-scoped ticket revocation")
	}
	if _, err := env.idSvc.ResolveToken(context.Background(), env.userToken); err == nil {
		t.Fatal("expected revoked bearer token to fail ResolveToken")
	}

	// 5. Disable user records user-scoped revocation.
	disRec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/users/3/disable", env.adminToken, nil)
	if disRec.Code != http.StatusNoContent {
		t.Fatalf("disable user status=%d body=%s", disRec.Code, disRec.Body.String())
	}
	bobClaims := ticket.Claims{UserID: bob.ID, SessionID: 999, AssetID: 501, PolicyVersion: 1}
	if !env.idSvc.RevocationCache().IsTicketRevoked(bobClaims, env.now) {
		t.Fatal("expected disabled user ticket to be revoked")
	}
}

func TestAdminScanActivePlaybackWorkersAndOpenMetrics(t *testing.T) {
	env := setupAdminEnv(t)

	// 1. Library scan enqueue + deduplication.
	scan1 := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, map[string]any{"force": true})
	if scan1.Code != http.StatusAccepted {
		t.Fatalf("scan1 status=%d body=%s", scan1.Code, scan1.Body.String())
	}
	var scanResp1 adminapi.ScanLibraryResponse
	_ = json.Unmarshal(scan1.Body.Bytes(), &scanResp1)
	if scanResp1.JobID <= 0 || scanResp1.Kind != jobs.KindLibraryScan || scanResp1.LibraryID != 7 || !scanResp1.Enqueued {
		t.Fatalf("unexpected scan1 response: %+v", scanResp1)
	}

	// Second concurrent enqueue for same library deduplicates cleanly.
	scan2 := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, nil)
	if scan2.Code != http.StatusAccepted {
		t.Fatalf("scan2 status=%d", scan2.Code)
	}
	var scanResp2 adminapi.ScanLibraryResponse
	_ = json.Unmarshal(scan2.Body.Bytes(), &scanResp2)
	if scanResp2.Enqueued {
		t.Fatalf("expected deduplicated scan enqueue (enqueued=false), got %+v", scanResp2)
	}

	claimed, err := env.jobQueue.ClaimNext(context.Background(), "worker-0", []string{jobs.KindLibraryScan}, time.Minute)
	if err != nil || claimed == nil || claimed.ResourceKey != "library:7" {
		t.Fatalf("expected library:7 scan job in queue, got %+v err=%v", claimed, err)
	}

	// 2. Active playback listing.
	env.psSvc.ReportHeartbeat(context.Background(), playstate.ActiveStream{
		SessionID:  11,
		UserID:     env.userID,
		ItemID:     101,
		AssetID:    501,
		Tier:       "direct_play",
		PositionMS: 55_000,
	}, env.now)
	env.psSvc.ReportHeartbeat(context.Background(), playstate.ActiveStream{
		SessionID:  12,
		UserID:     env.userID,
		ItemID:     102,
		AssetID:    502,
		Tier:       "demuxed_hybrid",
		PositionMS: 12_000,
	}, env.now)

	activeRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/playback/active", env.adminToken, nil)
	if activeRec.Code != http.StatusOK {
		t.Fatalf("active playback status=%d", activeRec.Code)
	}
	var activeResp adminapi.ActivePlaybackResponse
	_ = json.Unmarshal(activeRec.Body.Bytes(), &activeResp)
	if activeResp.Total != 2 || activeResp.Streams[0].SessionID != 11 || activeResp.Streams[1].Tier != "demuxed_hybrid" {
		t.Fatalf("unexpected active streams: %+v", activeResp)
	}

	// 3. Workers listing + drain + eviction.
	_ = env.workers.Heartbeat(context.Background(), compute.WorkerRecord{
		WorkerID:      "gpu-amd-1",
		AdvertiseURL:  "http://10.0.0.20:8098",
		Capabilities:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendVAAPI, Vendor: "amd"},
		EncodeSlots:   6,
		FreeSlots:     4,
		EWMALoad:      0.3,
		LastHeartbeat: env.now,
	})
	_ = env.workers.Heartbeat(context.Background(), compute.WorkerRecord{
		WorkerID:      "gpu-amd-2",
		AdvertiseURL:  "http://10.0.0.21:8098",
		Capabilities:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendVAAPI, Vendor: "amd"},
		EncodeSlots:   4,
		FreeSlots:     3,
		EWMALoad:      0.2,
		LastHeartbeat: env.now,
	})

	wkRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/workers", env.adminToken, nil)
	if wkRec.Code != http.StatusOK {
		t.Fatalf("list workers status=%d", wkRec.Code)
	}
	var wkResp adminapi.WorkersResponse
	_ = json.Unmarshal(wkRec.Body.Bytes(), &wkResp)
	if wkResp.Total != 2 {
		t.Fatalf("expected 2 active workers, got %d", wkResp.Total)
	}

	// Populate segment cache stats (1 miss, 1 put, 1 hit).
	segKey := segcache.SegmentKey{AssetID: 501, MediaRevision: 1, ProfileHash: "cmaf-remux", Track: "video", Index: 0}
	_, _ = env.segStore.Get(context.Background(), segKey) // miss
	_ = env.segStore.Put(context.Background(), segKey, make([]byte, 4096))
	_, _ = env.segStore.Get(context.Background(), segKey) // hit

	// 4. OpenMetrics rendering.
	metRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/metrics", env.adminToken, nil)
	if metRec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", metRec.Code, metRec.Body.String())
	}
	if ct := metRec.Header().Get("Content-Type"); !strings.Contains(ct, "application/openmetrics-text") {
		t.Fatalf("unexpected metrics Content-Type: %q", ct)
	}
	body := metRec.Body.String()
	expectedLines := []string{
		"goby_playback_active_streams 2",
		`goby_playback_active_streams_by_tier{tier="direct_play"} 1`,
		`goby_playback_active_streams_by_tier{tier="demuxed_hybrid"} 1`,
		"goby_compute_workers_active 2",
		"goby_compute_worker_encode_slots 10",
		"goby_compute_worker_free_slots 7",
		"goby_segcache_hits_total 1",
		"goby_segcache_misses_total 1",
		"goby_segcache_used_bytes 4096",
		"# EOF",
	}
	for _, want := range expectedLines {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nfull output:\n%s", want, body)
		}
	}

	// Evict gpu-amd-1 (delete) and drain gpu-amd-2 (?drain=true).
	evict1 := doAdminJSON(t, env.routes, http.MethodDelete, "/admin/v1/workers/gpu-amd-1", env.adminToken, nil)
	if evict1.Code != http.StatusNoContent {
		t.Fatalf("evict worker status=%d", evict1.Code)
	}
	drain2 := doAdminJSON(t, env.routes, http.MethodDelete, "/admin/v1/workers/gpu-amd-2?drain=true", env.adminToken, nil)
	if drain2.Code != http.StatusNoContent {
		t.Fatalf("drain worker status=%d", drain2.Code)
	}

	wkAfter := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/workers", env.adminToken, nil)
	var wkRespAfter adminapi.WorkersResponse
	_ = json.Unmarshal(wkAfter.Body.Bytes(), &wkRespAfter)
	if wkRespAfter.Total != 0 {
		t.Fatalf("expected 0 active workers after evict+drain, got %+v", wkRespAfter)
	}
}

func TestAdminMetadataGetUpdateLockImportExport(t *testing.T) {
	env := setupAdminEnv(t)

	// 1. GET canonical metadata.
	getRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/42/metadata", env.adminToken, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("get metadata status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var got adminapi.MetadataDocument
	_ = json.Unmarshal(getRec.Body.Bytes(), &got)
	if got.Metadata.Title != "Original Title" {
		t.Fatalf("unexpected metadata: %+v", got)
	}

	// 2. PUT canonical metadata and lock the title field.
	putRec := doAdminJSON(t, env.routes, http.MethodPut, "/admin/v1/items/42/metadata", env.adminToken, adminapi.UpdateMetadataRequest{
		Metadata: metacodec.CanonicalMetadata{
			Kind:        metacodec.KindMovie,
			Title:       "Curated Admin Title",
			Overview:    "Admin overview",
			ReleaseYear: 2024,
		},
		LockFields: []string{"title"},
	})
	if putRec.Code != http.StatusOK {
		t.Fatalf("put metadata status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var updated adminapi.MetadataDocument
	_ = json.Unmarshal(putRec.Body.Bytes(), &updated)
	if updated.Metadata.Title != "Curated Admin Title" || len(updated.LockedFields) != 1 || updated.LockedFields[0] != "title" {
		t.Fatalf("unexpected updated metadata: %+v", updated)
	}

	// 3. POST import Emby NFO XML -> locked "title" must stay intact while unlocked "overview" and "genres" update.
	nfoXML := `<movie><title>Imported NFO Title</title><plot>Imported rich plot.</plot><genre>Sci-Fi</genre><year>2025</year></movie>`
	importReq := httptest.NewRequest(http.MethodPost, "/admin/v1/items/42/metadata/import?format=emby_nfo", strings.NewReader(nfoXML))
	importReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	importReq.Header.Set("Content-Type", "application/xml")
	importRec := httptest.NewRecorder()
	env.routes.ServeHTTP(importRec, importReq)
	if importRec.Code != http.StatusOK {
		t.Fatalf("import metadata status=%d body=%s", importRec.Code, importRec.Body.String())
	}
	var imported adminapi.MetadataDocument
	_ = json.Unmarshal(importRec.Body.Bytes(), &imported)
	if imported.Metadata.Title != "Curated Admin Title" {
		t.Fatalf("locked title was overwritten: got %q", imported.Metadata.Title)
	}
	if imported.Metadata.Overview != "Imported rich plot." || len(imported.Metadata.Genres) != 1 || imported.Metadata.Genres[0] != "Sci-Fi" {
		t.Fatalf("unlocked fields were not imported: %+v", imported.Metadata)
	}

	// 4. GET export in goby, emby_nfo, and plex formats.
	expGoby := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/42/metadata/export?format=goby", env.adminToken, nil)
	if expGoby.Code != http.StatusOK || !strings.Contains(expGoby.Body.String(), `"Curated Admin Title"`) {
		t.Fatalf("export goby status=%d body=%s", expGoby.Code, expGoby.Body.String())
	}

	expNFO := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/42/metadata/export?format=emby_nfo", env.adminToken, nil)
	if expNFO.Code != http.StatusOK || !strings.Contains(expNFO.Header().Get("Content-Type"), "application/xml") ||
		!strings.Contains(expNFO.Body.String(), "<title>Curated Admin Title</title>") {
		t.Fatalf("export emby_nfo status=%d ct=%s body=%s", expNFO.Code, expNFO.Header().Get("Content-Type"), expNFO.Body.String())
	}

	expPlex := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/42/metadata/export?format=plex", env.adminToken, nil)
	if expPlex.Code != http.StatusOK || !strings.Contains(expPlex.Body.String(), "Curated Admin Title") {
		t.Fatalf("export plex status=%d body=%s", expPlex.Code, expPlex.Body.String())
	}

	// 5. Unknown codec format -> 400; missing item -> 404.
	badFmt := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/42/metadata/export?format=unknown", env.adminToken, nil)
	if badFmt.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown codec format, got %d", badFmt.Code)
	}
	missing := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/items/999/metadata", env.adminToken, nil)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for missing item metadata, got %d", missing.Code)
	}
}

type stubSegStats struct {
	stats segcache.Stats
}

func (s stubSegStats) Stats() segcache.Stats { return s.stats }

type stubSchedulerStats struct {
	stats compute.SchedulerStats
}

func (s stubSchedulerStats) Stats() compute.SchedulerStats { return s.stats }

type stubCatalogStats struct {
	snap adminapi.CatalogMetricsSnapshot
}

func (s stubCatalogStats) CatalogMetrics() adminapi.CatalogMetricsSnapshot { return s.snap }

func TestAdminPlaybackDiagnosticsAndExpandedOpenMetrics(t *testing.T) {
	env := setupAdminEnv(t)

	diagLog := playback.NewDecisionLog(300)
	for i := 0; i < 5; i++ {
		tier := playback.TierDirectPlay
		reason := ""
		if i == 2 {
			tier = playback.TierDemuxedHybrid
			reason = "audio_codec_incompatible"
		} else if i >= 3 {
			tier = playback.TierWindowTranscode
			reason = "video_incompatible_or_bitrate"
		}
		diagLog.Record(playback.DecisionTrace{
			Timestamp:        env.now.Add(time.Duration(i) * time.Second),
			Protocol:         "emby",
			UserID:           env.userID,
			SessionID:        env.userSessID,
			ItemID:           int64(1000 + i),
			AssetID:          int64(2000 + i),
			Tier:             tier,
			ProfileHash:      "profile-hash",
			TranscodeReason:  reason,
			SubtitleDelivery: playback.SubtitleNone,
			PlanDurationUS:   int64(100 + i),
		})
	}

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:    "admin-obs-1",
		Identity:  env.idSvc,
		Playstate: env.psSvc,
		Workers:   env.workers,
		SegmentStats: stubSegStats{stats: segcache.Stats{
			Hits:       10,
			Misses:     3,
			Coalesced:  2,
			Entries:    7,
			UsedBytes:  8192,
			MaxBytes:   65536,
			SpillFiles: 1,
			L2Hits:     4,
			L2Writes:   6,
			PeerHits:   5,
		}},
		Diagnostics: diagLog,
		SchedulerStats: stubSchedulerStats{stats: compute.SchedulerStats{
			ActiveSessions:  3,
			ActiveStreams:   4,
			UsedSlots:       2,
			MaxSlots:        8,
			Preemptions:     11,
			PoolBusyRejects: 2,
		}},
		CatalogStats: stubCatalogStats{snap: adminapi.CatalogMetricsSnapshot{
			LoadedShards:   4,
			DegradedShards: 1,
			TotalItems:     12345,
			MemoryBytes:    4096000,
			MaxMemoryBytes: 67108864,
			CachedUsers:    9,
			PatchCount:     77,
			RebuildCount:   3,
		}},
		Now: func() time.Time { return env.now },
	})
	routes := h.Routes()

	// 1. GET /admin/v1/playback/diagnostics with default limit.
	diagRec := doAdminJSON(t, routes, http.MethodGet, "/admin/v1/playback/diagnostics", env.adminToken, nil)
	if diagRec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", diagRec.Code, diagRec.Body.String())
	}
	var diagResp adminapi.PlaybackDiagnosticsResponse
	if err := json.Unmarshal(diagRec.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	if diagResp.Summary.TotalPlans != 5 {
		t.Fatalf("summary.total_plans = %d, want 5", diagResp.Summary.TotalPlans)
	}
	if len(diagResp.Recent) != 5 || diagResp.Recent[0].ItemID != 1004 || diagResp.Recent[4].ItemID != 1000 {
		t.Fatalf("unexpected recent ordering: %+v", diagResp.Recent)
	}

	// 2. Custom ?limit=2.
	diagLim := doAdminJSON(t, routes, http.MethodGet, "/admin/v1/playback/diagnostics?limit=2", env.adminToken, nil)
	if diagLim.Code != http.StatusOK {
		t.Fatalf("diagnostics limit=2 status=%d", diagLim.Code)
	}
	var limResp adminapi.PlaybackDiagnosticsResponse
	_ = json.Unmarshal(diagLim.Body.Bytes(), &limResp)
	if len(limResp.Recent) != 2 || limResp.Recent[0].ItemID != 1004 || limResp.Recent[1].ItemID != 1003 {
		t.Fatalf("unexpected limited recent: %+v", limResp.Recent)
	}

	// 3. Invalid ?limit -> 400.
	badLim := doAdminJSON(t, routes, http.MethodGet, "/admin/v1/playback/diagnostics?limit=abc", env.adminToken, nil)
	if badLim.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid limit, got %d", badLim.Code)
	}

	// 4. Expanded OpenMetrics rendering.
	metRec := doAdminJSON(t, routes, http.MethodGet, "/admin/v1/metrics", env.adminToken, nil)
	if metRec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", metRec.Code, metRec.Body.String())
	}
	body := metRec.Body.String()
	expected := []string{
		"goby_segcache_l2_hits_total 4",
		"goby_segcache_l2_writes_total 6",
		"goby_segcache_peer_hits_total 5",
		"goby_scheduler_active_sessions 3",
		"goby_scheduler_active_streams 4",
		"goby_scheduler_used_slots 2",
		"goby_scheduler_max_slots 8",
		"goby_scheduler_preemptions_total 11",
		"goby_scheduler_pool_busy_rejects_total 2",
		"goby_cqrs_loaded_shards 4",
		"goby_cqrs_degraded_shards 1",
		"goby_cqrs_items_total 12345",
		"goby_cqrs_memory_bytes 4096000",
		"goby_cqrs_max_memory_bytes 67108864",
		"goby_cqrs_cached_users 9",
		"goby_cqrs_patches_total 77",
		"goby_cqrs_rebuilds_total 3",
		`goby_playback_plans_total{tier="demuxed_hybrid"} 1`,
		`goby_playback_plans_total{tier="direct_play"} 2`,
		`goby_playback_plans_total{tier="window_transcode"} 2`,
		`goby_playback_transcode_reasons_total{reason="audio_codec_incompatible"} 1`,
		`goby_playback_transcode_reasons_total{reason="video_incompatible_or_bitrate"} 2`,
		"goby_go_goroutines ",
		"goby_go_heap_alloc_bytes ",
		"goby_go_gc_cycles_total ",
		"# EOF",
	}
	for _, want := range expected {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q\nfull output:\n%s", want, body)
		}
	}

	// Verify deterministic sorted order for labeled playback metrics.
	idxHybrid := strings.Index(body, `goby_playback_plans_total{tier="demuxed_hybrid"}`)
	idxDirect := strings.Index(body, `goby_playback_plans_total{tier="direct_play"}`)
	idxWindow := strings.Index(body, `goby_playback_plans_total{tier="window_transcode"}`)
	if !(idxHybrid < idxDirect && idxDirect < idxWindow) {
		t.Errorf("goby_playback_plans_total labels not sorted deterministically: %d, %d, %d", idxHybrid, idxDirect, idxWindow)
	}
	idxAudio := strings.Index(body, `goby_playback_transcode_reasons_total{reason="audio_codec_incompatible"}`)
	idxVideo := strings.Index(body, `goby_playback_transcode_reasons_total{reason="video_incompatible_or_bitrate"}`)
	if !(idxAudio < idxVideo) {
		t.Errorf("goby_playback_transcode_reasons_total labels not sorted deterministically: %d, %d", idxAudio, idxVideo)
	}
}

func TestAdminPrefixScopedLibraryScanAndValidation(t *testing.T) {
	env := setupAdminEnv(t)

	// 1. Traversal or invalid prefixes must be rejected with 400.
	for _, badPrefix := range []string{"../etc", "Movies/../../secret", "/abs/path", `foo\bar`} {
		rec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, adminapi.ScanLibraryRequest{
			Prefix: badPrefix,
		})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("prefix %q status=%d, want 400 (body=%s)", badPrefix, rec.Code, rec.Body.String())
		}
	}

	// 2. Distinct prefixes enqueue distinct non-colliding jobs with prefix in payload.
	rec1 := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, adminapi.ScanLibraryRequest{
		Prefix: "TV/Andor/",
	})
	if rec1.Code != http.StatusAccepted {
		t.Fatalf("scan prefix 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var resp1 adminapi.ScanLibraryResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if !resp1.Enqueued || resp1.Prefix != "TV/Andor" {
		t.Fatalf("unexpected resp1: %+v", resp1)
	}

	rec2 := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, adminapi.ScanLibraryRequest{
		Prefix: "TV/Severance",
	})
	if rec2.Code != http.StatusAccepted {
		t.Fatalf("scan prefix 2 status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	var resp2 adminapi.ScanLibraryResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if !resp2.Enqueued || resp2.Prefix != "TV/Severance" || resp2.JobID == resp1.JobID {
		t.Fatalf("concurrent distinct prefix scans collided: resp1=%+v resp2=%+v", resp1, resp2)
	}

	// Verify same prefix deduplicates cleanly.
	recDup := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/scan", env.adminToken, adminapi.ScanLibraryRequest{
		Prefix: "TV/Andor",
	})
	var respDup adminapi.ScanLibraryResponse
	_ = json.Unmarshal(recDup.Body.Bytes(), &respDup)
	if respDup.Enqueued || respDup.JobID != resp1.JobID {
		t.Fatalf("duplicate prefix scan should deduplicate: resp1=%+v respDup=%+v", resp1, respDup)
	}

	// Claim and verify payload + resource key of first prefix job.
	ctx := context.Background()
	j, err := env.jobQueue.ClaimNext(ctx, "worker-1", []string{jobs.KindLibraryScan}, time.Minute)
	if err != nil || j == nil {
		t.Fatalf("ClaimNext: j=%v err=%v", j, err)
	}
	if j.ResourceKey != "library:7:prefix:TV/Andor" {
		t.Fatalf("resource_key = %q, want library:7:prefix:TV/Andor", j.ResourceKey)
	}
	var payload map[string]any
	_ = json.Unmarshal(j.Payload, &payload)
	if payload["prefix"] != "TV/Andor" {
		t.Fatalf("job payload prefix = %v, want TV/Andor", payload["prefix"])
	}
}
