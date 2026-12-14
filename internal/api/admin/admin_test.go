package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type memMetadataAdmin struct {
	mu         sync.RWMutex
	docs       map[int64]adminapi.MetadataDocument
	registry   *metacodec.Registry
	providers  []string
	candidates map[string][]adminapi.MetadataCandidate
	remoteDocs map[string]metacodec.CanonicalMetadata
}

func newMemMetadataAdmin() *memMetadataAdmin {
	return &memMetadataAdmin{
		docs:       make(map[int64]adminapi.MetadataDocument),
		registry:   metacodec.DefaultRegistry(),
		providers:  []string{"bangumi", "tmdb"},
		candidates: make(map[string][]adminapi.MetadataCandidate),
		remoteDocs: make(map[string]metacodec.CanonicalMetadata),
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
	if format == "emby_nfo" {
		return "application/xml; charset=utf-8", nil
	}
	if format == "plex" {
		// Return empty content type so handleExportMetadata exercises defaultExportContentType("plex").
		return "", nil
	}
	return "application/json; charset=utf-8", nil
}

func (m *memMetadataAdmin) ListMetadataProviders(_ context.Context) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]string(nil), m.providers...)
}

func (m *memMetadataAdmin) SearchMetadata(_ context.Context, provider string, req adminapi.MetadataSearchRequest) ([]adminapi.MetadataCandidate, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if provider != "" {
		found := false
		for _, p := range m.providers {
			if strings.EqualFold(p, provider) {
				found = true
				break
			}
		}
		if !found {
			return nil, adminapi.ErrUnknownMetadataProvider
		}
		return append([]adminapi.MetadataCandidate(nil), m.candidates[strings.ToLower(provider)]...), nil
	}
	var all []adminapi.MetadataCandidate
	for _, p := range m.providers {
		all = append(all, m.candidates[p]...)
	}
	return all, nil
}

func (m *memMetadataAdmin) ScrapeMetadata(_ context.Context, itemID int64, provider, externalID string, unlockAll bool) (adminapi.MetadataDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	prov := strings.ToLower(strings.TrimSpace(provider))
	known := false
	for _, p := range m.providers {
		if p == prov {
			known = true
			break
		}
	}
	if !known {
		return adminapi.MetadataDocument{}, adminapi.ErrUnknownMetadataProvider
	}
	cur, exists := m.docs[itemID]
	if !exists {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	incoming, ok := m.remoteDocs[prov+":"+externalID]
	if !ok {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	locks := cur.LockedFields
	if unlockAll {
		locks = nil
	}
	merged := metacodec.ApplyWithLocks(cur.Metadata, incoming, locks)
	if merged.ExternalIDs == nil {
		merged.ExternalIDs = map[string]string{}
	}
	merged.ExternalIDs[prov] = externalID
	cur.Metadata = merged
	cur.LockedFields = append([]string(nil), locks...)
	m.docs[itemID] = cur
	return adminapi.MetadataDocument{
		ItemID:       cur.ItemID,
		Metadata:     cur.Metadata.Clone(),
		LockedFields: append([]string(nil), cur.LockedFields...),
	}, nil
}

func (m *memMetadataAdmin) UnlockMetadataFields(_ context.Context, itemID int64, fields []string, unlockAll bool) (adminapi.MetadataDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.docs[itemID]
	if !exists {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	if unlockAll {
		cur.LockedFields = []string{}
	} else {
		drop := make(map[string]struct{}, len(fields))
		for _, f := range fields {
			drop[strings.ToLower(strings.TrimSpace(f))] = struct{}{}
		}
		remaining := make([]string, 0, len(cur.LockedFields))
		for _, f := range cur.LockedFields {
			if _, ok := drop[strings.ToLower(strings.TrimSpace(f))]; !ok {
				remaining = append(remaining, f)
			}
		}
		cur.LockedFields = remaining
	}
	m.docs[itemID] = cur
	return adminapi.MetadataDocument{
		ItemID:       cur.ItemID,
		Metadata:     cur.Metadata.Clone(),
		LockedFields: append([]string(nil), cur.LockedFields...),
	}, nil
}

func (m *memMetadataAdmin) UploadItemArtwork(_ context.Context, itemID int64, slot string, data []byte) (adminapi.MetadataDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := metadata.DetectImageFormat(data); err != nil {
		return adminapi.MetadataDocument{}, adminapi.ErrInvalidArtworkImage
	}
	cur, exists := m.docs[itemID]
	if !exists {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	normSlot, ok := metadata.NormalizeArtworkSlot(slot)
	if !ok {
		return adminapi.MetadataDocument{}, adminapi.ErrInvalidArtworkSlot
	}
	if cur.Metadata.Artwork == nil {
		cur.Metadata.Artwork = make(map[string]string)
	}
	cur.Metadata.Artwork[normSlot] = "blob-" + normSlot
	if !slices.Contains(cur.LockedFields, "artwork") {
		cur.LockedFields = append(cur.LockedFields, "artwork")
	}
	m.docs[itemID] = cur
	return adminapi.MetadataDocument{
		ItemID:       cur.ItemID,
		Metadata:     cur.Metadata.Clone(),
		LockedFields: append([]string(nil), cur.LockedFields...),
	}, nil
}

func (m *memMetadataAdmin) DeleteItemArtwork(_ context.Context, itemID int64, slot string) (adminapi.MetadataDocument, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.docs[itemID]
	if !exists {
		return adminapi.MetadataDocument{}, adminapi.ErrMetadataNotFound
	}
	normSlot, ok := metadata.NormalizeArtworkSlot(slot)
	if !ok {
		return adminapi.MetadataDocument{}, adminapi.ErrInvalidArtworkSlot
	}
	delete(cur.Metadata.Artwork, normSlot)
	if len(cur.Metadata.Artwork) == 0 {
		cur.Metadata.Artwork = nil
	}
	if !slices.Contains(cur.LockedFields, "artwork") {
		cur.LockedFields = append(cur.LockedFields, "artwork")
	}
	m.docs[itemID] = cur
	return adminapi.MetadataDocument{
		ItemID:       cur.ItemID,
		Metadata:     cur.Metadata.Clone(),
		LockedFields: append([]string(nil), cur.LockedFields...),
	}, nil
}

type adminTestEnv struct {
	now         time.Time
	idSvc       *identity.Service
	psSvc       *playstate.Service
	workers     *compute.WorkerRegistry
	jobQueue    *jobs.MemoryQueue
	jobRunner   *jobs.Runner
	metaAdmin   *memMetadataAdmin
	exportBlobs *blob.MemoryStore
	segStore    *segcache.RingStore
	routes      http.Handler
	adminToken  string
	userToken   string
	userID      int64
	userSessID  int64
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
	exportBlobs := blob.NewMemoryStore()

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:       "admin-node-1",
		Identity:     idSvc,
		Playstate:    psSvc,
		Workers:      workers,
		Jobs:         jobRunner,
		JobsQueue:    jobQueue,
		Metadata:     metaAdmin,
		ExportBlobs:  exportBlobs,
		SegmentStats: segStore,
		Now:          nowFn,
	})

	return &adminTestEnv{
		now:         now,
		idSvc:       idSvc,
		psSvc:       psSvc,
		workers:     workers,
		jobQueue:    jobQueue,
		jobRunner:   jobRunner,
		metaAdmin:   metaAdmin,
		exportBlobs: exportBlobs,
		segStore:    segStore,
		routes:      h.Routes(),
		adminToken:  adminTok,
		userToken:   userTok,
		userID:      regularUser.ID,
		userSessID:  userPrincipal.SessionID,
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
	if expPlex.Code != http.StatusOK || !strings.Contains(expPlex.Header().Get("Content-Type"), "application/json") ||
		!strings.Contains(expPlex.Body.String(), "Curated Admin Title") {
		t.Fatalf("export plex status=%d ct=%s body=%s", expPlex.Code, expPlex.Header().Get("Content-Type"), expPlex.Body.String())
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

type staticHTTPMetricsProvider struct {
	snap adminapi.HTTPMetricsSnapshot
}

func (p staticHTTPMetricsProvider) HTTPMetrics() adminapi.HTTPMetricsSnapshot { return p.snap }

type staticPGPoolStatsProvider struct {
	stats []adminapi.PGPoolStatsSnapshot
}

func (p staticPGPoolStatsProvider) PGPoolStats() []adminapi.PGPoolStatsSnapshot { return p.stats }

type testLibAdmin struct {
	mu     sync.Mutex
	nextID int64
	libs   []adminapi.LibrarySummary
}

func (m *testLibAdmin) ListLibraries(_ context.Context) ([]adminapi.LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]adminapi.LibrarySummary, len(m.libs))
	copy(out, m.libs)
	return out, nil
}

func (m *testLibAdmin) CreateLibrary(_ context.Context, input adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.libs {
		if l.Name == input.Name {
			return adminapi.LibrarySummary{}, adminapi.ErrLibraryConflict
		}
	}
	m.nextID++
	lib := adminapi.LibrarySummary{
		ID:                    m.nextID,
		Name:                  input.Name,
		Kind:                  input.Kind,
		StorageURI:            input.StorageURI,
		DefaultOrderingScheme: "aired",
	}
	m.libs = append(m.libs, lib)
	return lib, nil
}

func (m *testLibAdmin) UpdateLibrary(_ context.Context, libraryID int64, input adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	idx := -1
	for i := range m.libs {
		if m.libs[i].ID == libraryID {
			idx = i
		} else if input.Name != nil && m.libs[i].Name == *input.Name {
			return adminapi.LibrarySummary{}, adminapi.ErrLibraryConflict
		}
	}
	if idx < 0 {
		return adminapi.LibrarySummary{}, adminapi.ErrLibraryNotFound
	}
	if input.Name != nil {
		m.libs[idx].Name = *input.Name
	}
	if input.DefaultOrderingScheme != nil {
		m.libs[idx].DefaultOrderingScheme = *input.DefaultOrderingScheme
	}
	return m.libs[idx], nil
}

func (m *testLibAdmin) DeleteLibrary(_ context.Context, libraryID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.libs {
		if m.libs[i].ID == libraryID {
			m.libs = append(m.libs[:i], m.libs[i+1:]...)
			return nil
		}
	}
	return adminapi.ErrLibraryNotFound
}

func TestAdminOperationalEndpointsMetricsTokenAndAuditLog(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	var auditBuf bytes.Buffer
	auditLogger := slog.New(slog.NewJSONHandler(&auditBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	evBus := bus.NewMemoryBus("admin-p4-node")
	defer evBus.Close()
	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	defer idSvc.Close()

	_, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "rootadmin",
		Password: "root-password",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	viewer, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "alice-pass-1",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "rootadmin", "root-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	viewerTok, viewerPrincipal, err := idSvc.Authenticate(ctx, "alice", "alice-pass-1", "WebPlayer", "web-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), evBus, playstate.Config{NodeID: "admin-p4-node"})
	psSvc.ReportHeartbeat(ctx, playstate.ActiveStream{
		SessionID: 4242, UserID: viewer.ID, ItemID: 99, AssetID: 100, Tier: "transcode", PositionMS: 5000,
	}, now)

	jobQ := jobs.NewMemoryQueue()
	jobRunner := jobs.NewRunner(jobQ, evBus, jobs.RunnerConfig{NodeID: "admin-p4-node"})
	_, _, _ = jobQ.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindLibraryScan, ResourceKey: "library:1"})
	jFailID, _, _ := jobQ.Enqueue(ctx, jobs.EnqueueRequest{Kind: jobs.KindMetadataScrape, ResourceKey: "item:99", MaxAttempts: 1})
	claimed, _ := jobQ.ClaimNext(ctx, "w1", []string{jobs.KindMetadataScrape}, time.Minute)
	_ = jobQ.Fail(ctx, claimed.ID, "w1", "scraper error", time.Second)
	_ = jFailID

	libAdmin := &testLibAdmin{}
	metaAdmin := newMemMetadataAdmin()
	metaAdmin.seed(500, metacodec.CanonicalMetadata{
		Format:  metacodec.FormatTag,
		Version: metacodec.FormatVersion,
		Title:   "Dune",
	}, nil)

	var deletedLibID int64
	var stoppedSessionID int64

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:       "admin-p4-node",
		Logger:       auditLogger,
		MetricsToken: "prom-scrape-secret-token",
		Identity:     idSvc,
		Playstate:    psSvc,
		Jobs:         jobRunner,
		JobsQueue:    jobQ,
		Metadata:     metaAdmin,
		Libraries:    libAdmin,
		OnLibraryDeleted: func(libraryID int64) {
			deletedLibID = libraryID
		},
		StopPlaybackSession: func(stopCtx context.Context, sessionID int64) error {
			stoppedSessionID = sessionID
			psSvc.ClearActiveStream(stopCtx, sessionID)
			return nil
		},
		HTTPMetrics: staticHTTPMetricsProvider{
			snap: adminapi.HTTPMetricsSnapshot{
				Requests: []adminapi.HTTPMetricCount{
					{Group: "/api/v1", Method: "GET", Status: "200", Count: 17},
				},
				Histograms: []adminapi.HTTPHistogramSnapshot{
					{
						Group:        "/api/v1",
						Buckets:      []float64{0.01, 0.1},
						BucketCounts: []uint64{10, 17},
						Count:        17,
						SumSeconds:   0.42,
					},
				},
			},
		},
		PGPoolStats: staticPGPoolStatsProvider{
			stats: []adminapi.PGPoolStatsSnapshot{
				{Pool: "foreground", AcquiredConns: 3, IdleConns: 5, TotalConns: 8, MaxConns: 24},
				{Pool: "background", AcquiredConns: 1, IdleConns: 2, TotalConns: 3, MaxConns: 12},
			},
		},
		Now: nowFn,
	})
	routes := h.Routes()

	doReq := func(method, path, token string, body any) *httptest.ResponseRecorder {
		var rBody io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			rBody = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.Header.Set("X-Request-Id", "req-audit-123")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /admin/v1/users/{userId}/sessions returns active sessions and never leaks token_hash.
	rec := doReq(http.MethodGet, "/admin/v1/users/2/sessions", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET user sessions status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "token_hash") {
		t.Fatalf("user sessions response leaked token_hash: %s", rec.Body.String())
	}
	var sessResp adminapi.UserSessionsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &sessResp)
	if sessResp.Total != 1 || sessResp.Sessions[0].ID != viewerPrincipal.SessionID || sessResp.Sessions[0].ClientName != "WebPlayer" {
		t.Fatalf("unexpected user sessions: %+v", sessResp)
	}

	// 2. Disable then enable user via POST /admin/v1/users/{userId}/enable.
	if rec := doReq(http.MethodPost, "/admin/v1/users/2/disable", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("disable user status=%d", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/admin/v1/users/2/enable", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("enable user status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := idSvc.ResolveToken(ctx, viewerTok); err != nil {
		t.Fatalf("viewer token should resolve after enable: %v", err)
	}

	// 3. POST /admin/v1/users/{userId}/password resets password and revokes active sessions.
	if rec := doReq(http.MethodPost, "/admin/v1/users/2/password", adminTok, adminapi.ResetPasswordRequest{Password: "alice-pass-2"}); rec.Code != http.StatusNoContent {
		t.Fatalf("reset password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := idSvc.ResolveToken(ctx, viewerTok); !errors.Is(err, identity.ErrUnauthorized) {
		t.Fatalf("old viewer session should be revoked after password reset, got %v", err)
	}
	if _, _, err := idSvc.Authenticate(ctx, "alice", "alice-pass-2", "Mobile", "mob-1", "native", time.Hour); err != nil {
		t.Fatalf("login with new password failed: %v", err)
	}

	// 4. Library CRUD: POST, PATCH (rename + ordering scheme), DELETE (with shard eviction callback).
	rec = doReq(http.MethodPost, "/admin/v1/libraries", adminTok, adminapi.CreateLibraryInput{
		Name: "Movies", Kind: "movie", StorageURI: "/media/movies",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	newName := "Cinema"
	scheme := "dvd"
	rec = doReq(http.MethodPatch, "/admin/v1/libraries/1", adminTok, adminapi.UpdateLibraryInput{
		Name:                  &newName,
		DefaultOrderingScheme: &scheme,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch library status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updatedLib adminapi.LibrarySummary
	_ = json.Unmarshal(rec.Body.Bytes(), &updatedLib)
	if updatedLib.Name != "Cinema" || updatedLib.DefaultOrderingScheme != "dvd" {
		t.Fatalf("unexpected patched library: %+v", updatedLib)
	}
	badScheme := "chronological"
	if rec := doReq(http.MethodPatch, "/admin/v1/libraries/1", adminTok, adminapi.UpdateLibraryInput{DefaultOrderingScheme: &badScheme}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid ordering scheme, got %d", rec.Code)
	}
	if rec := doReq(http.MethodDelete, "/admin/v1/libraries/1", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("delete library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if deletedLibID != 1 {
		t.Fatalf("OnLibraryDeleted not invoked with libraryID=1, got %d", deletedLibID)
	}
	if rec := doReq(http.MethodDelete, "/admin/v1/libraries/1", adminTok, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete library should return 404, got %d", rec.Code)
	}

	// 5. POST /admin/v1/playback/active/{sessionId}/stop invokes callback and clears stream.
	if rec := doReq(http.MethodPost, "/admin/v1/playback/active/4242/stop", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("stop playback status=%d body=%s", rec.Code, rec.Body.String())
	}
	if stoppedSessionID != 4242 || len(psSvc.ActiveStreams(now)) != 0 {
		t.Fatalf("expected session 4242 stopped and cleared, stopped=%d active=%d", stoppedSessionID, len(psSvc.ActiveStreams(now)))
	}

	// 6. GET /admin/v1/jobs filters by state and kind.
	rec = doReq(http.MethodGet, "/admin/v1/jobs?limit=10&state=failed&kind=metadata_scrape", adminTok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET jobs status=%d body=%s", rec.Code, rec.Body.String())
	}
	var jobsResp adminapi.JobsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &jobsResp)
	if jobsResp.Total != 1 || jobsResp.Jobs[0].State != jobs.StateFailed || jobsResp.Jobs[0].LastError != "scraper error" {
		t.Fatalf("unexpected filtered jobs: %+v", jobsResp)
	}
	if rec := doReq(http.MethodGet, "/admin/v1/jobs?state=invalid", adminTok, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid job state, got %d", rec.Code)
	}

	// 7. Export metadata emits audit log too.
	if rec := doReq(http.MethodGet, "/admin/v1/items/500/metadata/export?format=goby", adminTok, nil); rec.Code != http.StatusOK {
		t.Fatalf("export metadata status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 8. GET /admin/v1/metrics accepts static MetricsToken and exports HTTP + PG pool metrics.
	rec = doReq(http.MethodGet, "/admin/v1/metrics", "wrong-scrape-token", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong metrics token status=%d, want 401", rec.Code)
	}
	rec = doReq(http.MethodGet, "/admin/v1/metrics", "prom-scrape-secret-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics scrape with static token status=%d body=%s", rec.Code, rec.Body.String())
	}
	metricsBody := rec.Body.String()
	for _, want := range []string{
		`goby_http_requests_total{group="/api/v1",method="GET",status="200"} 17`,
		`goby_http_request_duration_seconds_bucket{group="/api/v1",le="0.01"} 10`,
		`goby_http_request_duration_seconds_bucket{group="/api/v1",le="+Inf"} 17`,
		`goby_pg_pool_acquired_conns{pool="foreground"} 3`,
		`goby_pg_pool_idle_conns{pool="foreground"} 5`,
		`goby_pg_pool_total_conns{pool="foreground"} 8`,
		`goby_pg_pool_max_conns{pool="foreground"} 24`,
		`goby_pg_pool_max_conns{pool="background"} 12`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Errorf("metrics output missing %q:\n%s", want, metricsBody)
		}
	}

	// 9. Verify structured admin_audit records were emitted with actor, action, target, status, and request_id.
	seenActions := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(auditBuf.String()), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("invalid audit JSON %q: %v", line, err)
		}
		if entry["event"] != "admin_audit" {
			continue
		}
		if entry["actor_username"] != "rootadmin" || entry["request_id"] != "req-audit-123" {
			t.Errorf("unexpected audit entry metadata: %+v", entry)
		}
		if action, ok := entry["action"].(string); ok {
			seenActions[action] = true
		}
	}
	for _, wantAction := range []string{
		"user.disable", "user.enable", "user.reset_password",
		"library.create", "library.update", "library.delete",
		"playback.stop", "metadata.export",
	} {
		if !seenActions[wantAction] {
			t.Errorf("missing expected admin_audit action %q (seen=%+v)", wantAction, seenActions)
		}
	}
}

type stubIdentityGraphAdmin struct {
	mergeFn func(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (adminapi.MergeItemsResult, error)
	splitFn func(ctx context.Context, sourceItemID int64, versionID int64, title string) (adminapi.SplitVersionResult, error)
}

func (s *stubIdentityGraphAdmin) MergeItems(ctx context.Context, targetItemID int64, sourceItemIDs []int64) (adminapi.MergeItemsResult, error) {
	return s.mergeFn(ctx, targetItemID, sourceItemIDs)
}

func (s *stubIdentityGraphAdmin) SplitVersion(ctx context.Context, sourceItemID int64, versionID int64, title string) (adminapi.SplitVersionResult, error) {
	return s.splitFn(ctx, sourceItemID, versionID, title)
}

type stubWebhookLibAdmin struct {
	libs []adminapi.LibrarySummary
}

func (s *stubWebhookLibAdmin) ListLibraries(_ context.Context) ([]adminapi.LibrarySummary, error) {
	return append([]adminapi.LibrarySummary(nil), s.libs...), nil
}

func (s *stubWebhookLibAdmin) CreateLibrary(_ context.Context, _ adminapi.CreateLibraryInput) (adminapi.LibrarySummary, error) {
	return adminapi.LibrarySummary{}, errors.New("not implemented")
}

func (s *stubWebhookLibAdmin) UpdateLibrary(_ context.Context, _ int64, _ adminapi.UpdateLibraryInput) (adminapi.LibrarySummary, error) {
	return adminapi.LibrarySummary{}, errors.New("not implemented")
}

func (s *stubWebhookLibAdmin) DeleteLibrary(_ context.Context, _ int64) error {
	return errors.New("not implemented")
}

func TestIdentityMergeSplitAndWebhookIngestEndpoints(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("node-webhook")
	defer func() { _ = evBus.Close() }()
	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	defer func() { _ = idSvc.Close() }()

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

	adminToken, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "test", "dev-a", "native", time.Hour)
	if err != nil {
		t.Fatalf("admin login: %v", err)
	}
	viewerToken, _, err := idSvc.Authenticate(ctx, "viewer", "viewer-password", "test", "dev-u", "native", time.Hour)
	if err != nil {
		t.Fatalf("viewer login: %v", err)
	}

	jobQueue := jobs.NewMemoryQueue()
	jobRunner := jobs.NewRunner(jobQueue, evBus, jobs.RunnerConfig{NodeID: "node-webhook"})

	libAdmin := &stubWebhookLibAdmin{
		libs: []adminapi.LibrarySummary{
			{ID: 1, Name: "Movies", Kind: "movie", StorageURI: "/media/movies"},
			{ID: 2, Name: "TV", Kind: "tv", StorageURI: "file:///media/tv"},
			{ID: 3, Name: "Music", Kind: "music", StorageURI: "/media/music"},
		},
	}

	igAdmin := &stubIdentityGraphAdmin{
		mergeFn: func(_ context.Context, targetItemID int64, sourceItemIDs []int64) (adminapi.MergeItemsResult, error) {
			if targetItemID == 404 {
				return adminapi.MergeItemsResult{}, adminapi.ErrIdentityItemNotFound
			}
			if targetItemID == 400 {
				return adminapi.MergeItemsResult{}, adminapi.ErrInvalidMergeRequest
			}
			return adminapi.MergeItemsResult{
				TargetItemID:     targetItemID,
				MergedSourceIDs:  sourceItemIDs,
				MovedVersions:    len(sourceItemIDs),
				MergedPlaystates: 2,
				LibraryID:        1,
			}, nil
		},
		splitFn: func(_ context.Context, sourceItemID int64, versionID int64, _ string) (adminapi.SplitVersionResult, error) {
			if sourceItemID == 404 {
				return adminapi.SplitVersionResult{}, adminapi.ErrIdentityItemNotFound
			}
			if sourceItemID == 409 {
				return adminapi.SplitVersionResult{}, adminapi.ErrCannotSplitVersion
			}
			return adminapi.SplitVersionResult{
				SourceItemID:     sourceItemID,
				NewItemID:        9001,
				MovedVersionID:   versionID,
				CopiedPlaystates: 2,
				LibraryID:        1,
			}, nil
		},
	}

	var auditBuf bytes.Buffer
	handler := adminapi.NewHandler(adminapi.Config{
		NodeID:        "node-webhook",
		Logger:        slog.New(slog.NewJSONHandler(&auditBuf, nil)),
		WebhookToken:  "hook-secret-xyz",
		Identity:      idSvc,
		Jobs:          jobRunner,
		JobsQueue:     jobQueue,
		Libraries:     libAdmin,
		IdentityGraph: igAdmin,
		Now:           func() time.Time { return now },
	}).Routes()

	doReq := func(method, target, token string, body string, extraHdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range extraHdr {
			req.Header.Set(k, v)
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 1. Merge auth & error mapping.
	if rr := doReq(http.MethodPost, "/admin/v1/items/merge", viewerToken, `{"target_item_id":10,"source_item_ids":[11]}`, nil); rr.Code != http.StatusForbidden {
		t.Fatalf("non-admin merge status = %d, want 403", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/admin/v1/items/merge", adminToken, `{"target_item_id":404,"source_item_ids":[11]}`, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("missing item merge status = %d, want 404", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/admin/v1/items/merge", adminToken, `{"target_item_id":400,"source_item_ids":[11]}`, nil); rr.Code != http.StatusBadRequest {
		t.Fatalf("invalid merge status = %d, want 400", rr.Code)
	}
	rrMerge := doReq(http.MethodPost, "/admin/v1/items/merge", adminToken, `{"target_item_id":10,"source_item_ids":[11,12]}`, nil)
	if rrMerge.Code != http.StatusOK {
		t.Fatalf("merge status = %d, want 200: %s", rrMerge.Code, rrMerge.Body.String())
	}
	var mergeRes adminapi.MergeItemsResult
	if err := json.Unmarshal(rrMerge.Body.Bytes(), &mergeRes); err != nil {
		t.Fatalf("decode merge result: %v", err)
	}
	if mergeRes.TargetItemID != 10 || mergeRes.MovedVersions != 2 || mergeRes.MergedPlaystates != 2 {
		t.Fatalf("unexpected merge result: %+v", mergeRes)
	}

	// 2. Split auth & error mapping.
	if rr := doReq(http.MethodPost, "/admin/v1/items/409/split", adminToken, `{"version_id":5}`, nil); rr.Code != http.StatusConflict {
		t.Fatalf("single-version split status = %d, want 409", rr.Code)
	}
	if rr := doReq(http.MethodPost, "/admin/v1/items/404/split", adminToken, `{"version_id":5}`, nil); rr.Code != http.StatusNotFound {
		t.Fatalf("missing item split status = %d, want 404", rr.Code)
	}
	rrSplit := doReq(http.MethodPost, "/admin/v1/items/10/split", adminToken, `{"version_id":55,"title":"Director Cut"}`, nil)
	if rrSplit.Code != http.StatusCreated {
		t.Fatalf("split status = %d, want 201: %s", rrSplit.Code, rrSplit.Body.String())
	}
	var splitRes adminapi.SplitVersionResult
	if err := json.Unmarshal(rrSplit.Body.Bytes(), &splitRes); err != nil {
		t.Fatalf("decode split result: %v", err)
	}
	if splitRes.NewItemID != 9001 || splitRes.MovedVersionID != 55 || splitRes.CopiedPlaystates != 2 {
		t.Fatalf("unexpected split result: %+v", splitRes)
	}

	// 3. Webhook ingest: native payload with deduplication across files in the same folder.
	rrNative := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", adminToken,
		`{"library_id":1,"paths":["Movies/Inception (2010)/Inception.mkv","Movies/Inception (2010)/Inception.en.srt"]}`, nil)
	if rrNative.Code != http.StatusAccepted {
		t.Fatalf("native webhook status = %d, want 202: %s", rrNative.Code, rrNative.Body.String())
	}
	var nativeRes adminapi.WebhookIngestResponse
	if err := json.Unmarshal(rrNative.Body.Bytes(), &nativeRes); err != nil {
		t.Fatalf("decode native webhook response: %v", err)
	}
	if nativeRes.LibraryID != 1 || nativeRes.JobsEnqueued != 1 || len(nativeRes.Prefixes) != 1 || nativeRes.Prefixes[0] != "Movies/Inception (2010)" {
		t.Fatalf("unexpected native webhook response: %+v", nativeRes)
	}

	// 4. Webhook ingest: Radarr payload using dedicated webhook token via X-Webhook-Token.
	rrRadarr := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", "",
		`{"eventType":"Download","movie":{"folderPath":"/media/movies/Dune (2021)"},"movieFile":{"relativePath":"Dune (2021) - 4K.mkv"}}`,
		map[string]string{"X-Webhook-Token": "hook-secret-xyz"})
	if rrRadarr.Code != http.StatusAccepted {
		t.Fatalf("radarr webhook status = %d, want 202: %s", rrRadarr.Code, rrRadarr.Body.String())
	}
	var radarrRes adminapi.WebhookIngestResponse
	if err := json.Unmarshal(rrRadarr.Body.Bytes(), &radarrRes); err != nil {
		t.Fatalf("decode radarr response: %v", err)
	}
	if radarrRes.LibraryID != 1 || radarrRes.JobsEnqueued != 1 || len(radarrRes.Prefixes) != 1 || radarrRes.Prefixes[0] != "Dune (2021)" {
		t.Fatalf("unexpected radarr response: %+v", radarrRes)
	}

	// 5. Webhook ingest: Sonarr multi-episode download payload deduplicates to 1 season prefix.
	rrSonarr := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", "hook-secret-xyz",
		`{"eventType":"Download","series":{"path":"/media/tv/Andor (2022)"},"episodeFiles":[{"relativePath":"Season 01/Andor - S01E01.mkv"},{"relativePath":"Season 01/Andor - S01E02.mkv"}]}`, nil)
	if rrSonarr.Code != http.StatusAccepted {
		t.Fatalf("sonarr webhook status = %d, want 202: %s", rrSonarr.Code, rrSonarr.Body.String())
	}
	var sonarrRes adminapi.WebhookIngestResponse
	if err := json.Unmarshal(rrSonarr.Body.Bytes(), &sonarrRes); err != nil {
		t.Fatalf("decode sonarr response: %v", err)
	}
	if sonarrRes.LibraryID != 2 || sonarrRes.JobsEnqueued != 1 || len(sonarrRes.Prefixes) != 1 || sonarrRes.Prefixes[0] != "Andor (2022)/Season 01" {
		t.Fatalf("unexpected sonarr response: %+v", sonarrRes)
	}

	// 6. Webhook ingest: Test event returns 202 with 0 jobs enqueued.
	rrTest := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", "hook-secret-xyz", `{"eventType":"Test"}`, nil)
	if rrTest.Code != http.StatusAccepted {
		t.Fatalf("webhook test event status = %d, want 202: %s", rrTest.Code, rrTest.Body.String())
	}

	// 7. Webhook ingest: path traversal & bad auth rejected cleanly.
	for _, badBody := range []string{
		`{"library_id":1,"paths":["../etc/passwd"]}`,
		`{"library_id":1,"paths":["Movies/../../etc/passwd"]}`,
		`{"library_id":1,"paths":["Movies\\Inception.mkv"]}`,
		`{"eventType":"Download","movie":{"folderPath":"/media/movies/../../etc"},"movieFile":{"relativePath":"passwd"}}`,
	} {
		if rr := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", "hook-secret-xyz", badBody, nil); rr.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad webhook payload %s, got %d (%s)", badBody, rr.Code, rr.Body.String())
		}
	}
	if rr := doReq(http.MethodPost, "/admin/v1/webhooks/ingest", "wrong-token", `{"library_id":1,"paths":["Movies/A.mkv"]}`, nil); rr.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong webhook token, got %d", rr.Code)
	}

	// 8. Verify exact KindLibraryScan jobs queued with clean prefixes (zero full-library scans).
	queued, err := jobQueue.ListRecent(ctx, 20, jobs.StateQueued, jobs.KindLibraryScan)
	if err != nil {
		t.Fatalf("ListRecent: %v", err)
	}
	if len(queued) != 3 {
		t.Fatalf("expected 3 deduplicated library_scan jobs, got %d: %+v", len(queued), queued)
	}
	for _, j := range queued {
		var p struct {
			LibraryID int64  `json:"library_id"`
			Prefix    string `json:"prefix"`
		}
		if err := json.Unmarshal(j.Payload, &p); err != nil {
			t.Fatalf("unmarshal job payload: %v", err)
		}
		if p.Prefix == "" {
			t.Fatalf("webhook job %d has empty prefix (must never trigger full-library walk)", j.ID)
		}
	}
}

func TestLibraryMetadataExportEnqueueAndDownload(t *testing.T) {
	env := setupAdminEnv(t)
	ctx := context.Background()

	archiveBytes := []byte("\x1f\x8b\x08\x00synthetic-tar-gz-export-payload")
	blobKey, _, err := env.exportBlobs.Put(ctx, bytes.NewReader(archiveBytes))
	if err != nil {
		t.Fatalf("exportBlobs.Put: %v", err)
	}

	// 1. Non-admin viewer is rejected with 403 Forbidden on both endpoints.
	if rec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/5/metadata/export", env.userToken, map[string]any{"codec": "goby"}); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer enqueue export status = %d, want 403", rec.Code)
	}
	if rec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/metadata/exports/"+blobKey, env.userToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("viewer download export status = %d, want 403", rec.Code)
	}

	// 2. Admin enqueues library metadata export job -> 202 Accepted with job_id.
	enqRec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/5/metadata/export", env.adminToken, map[string]any{"codec": "emby_nfo"})
	if enqRec.Code != http.StatusAccepted {
		t.Fatalf("enqueue export status = %d, want 202 (body=%s)", enqRec.Code, enqRec.Body.String())
	}
	var enqResp adminapi.ExportLibraryMetadataResponse
	if err := json.Unmarshal(enqRec.Body.Bytes(), &enqResp); err != nil {
		t.Fatalf("decode enqueue export response: %v", err)
	}
	if enqResp.JobID <= 0 || enqResp.Kind != jobs.KindMetadataExport || enqResp.LibraryID != 5 || enqResp.Codec != "emby_nfo" || !enqResp.Enqueued {
		t.Fatalf("unexpected enqueue export response: %+v", enqResp)
	}

	// Verify job exists in queue with expected payload.
	queued, err := env.jobQueue.ListRecent(ctx, 10, jobs.StateQueued, jobs.KindMetadataExport)
	if err != nil || len(queued) != 1 || queued[0].ID != enqResp.JobID {
		t.Fatalf("expected 1 queued metadata_export job (id=%d), got %+v err=%v", enqResp.JobID, queued, err)
	}

	// 3. Invalid codec and invalid libraryId -> 400 Bad Request.
	if rec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/5/metadata/export", env.adminToken, map[string]any{"codec": "invalid_fmt"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid codec status = %d, want 400", rec.Code)
	}
	if rec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/libraries/0/metadata/export", env.adminToken, map[string]any{"codec": "goby"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid libraryId status = %d, want 400", rec.Code)
	}

	// 4. Download valid export archive -> 200 OK with Content-Disposition: attachment.
	dlRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/metadata/exports/"+blobKey, env.adminToken, nil)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download export status = %d, want 200 (body=%s)", dlRec.Code, dlRec.Body.String())
	}
	if gotCT := dlRec.Header().Get("Content-Type"); gotCT != "application/gzip" {
		t.Fatalf("Content-Type = %q, want application/gzip", gotCT)
	}
	if gotCD := dlRec.Header().Get("Content-Disposition"); !strings.HasPrefix(gotCD, "attachment;") || !strings.Contains(gotCD, ".tar.gz") {
		t.Fatalf("Content-Disposition = %q, want attachment .tar.gz", gotCD)
	}
	if !bytes.Equal(dlRec.Body.Bytes(), archiveBytes) {
		t.Fatalf("downloaded archive mismatch")
	}

	// 5. Invalid SHA-256 hex blob keys -> 400 Bad Request; missing valid key -> 404 Not Found.
	for _, badKey := range []string{"not-hex", "ABC123", strings.Repeat("Z", 64), strings.Repeat("a", 63)} {
		if rec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/metadata/exports/"+badKey, env.adminToken, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid blobKey %q status = %d, want 400", badKey, rec.Code)
		}
	}
	missingKey := strings.Repeat("0", 64)
	if rec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/metadata/exports/"+missingKey, env.adminToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing valid blobKey status = %d, want 404", rec.Code)
	}
}

type testKeyRotator struct {
	signer *ticket.Signer
	auth   *workerwire.Authenticator
}

func (r *testKeyRotator) RotateTicketKeys(ring ticket.KeyRing) error {
	if r.signer == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return r.signer.Rotate(ring)
}

func (r *testKeyRotator) RotateWorkerKeys(ring workerwire.KeyRing) error {
	if r.auth == nil {
		return adminapi.ErrKeyRingNotConfigured
	}
	return r.auth.Rotate(ring)
}

func (r *testKeyRotator) KeyRingStatus() adminapi.KeyRingStatus {
	var st adminapi.KeyRingStatus
	if r.signer != nil {
		st.TicketActiveEpoch, st.TicketKeyCount = r.signer.KeyRingStats()
	}
	if r.auth != nil {
		st.WorkerActiveEpoch, st.WorkerKeyCount = r.auth.KeyRingStats()
	}
	return st
}

func TestAdminSecurityRotateKeysZeroDowntimeAndNoSecretLeak(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	tSec1 := "ticket-secret-epoch-1-aaaaaaaaaaaaaaaa"
	tSec2 := "ticket-secret-epoch-2-bbbbbbbbbbbbbbbb"
	wSec1 := "worker-secret-epoch-1-cccccccccccccccc"
	wSec2 := "worker-secret-epoch-2-dddddddddddddddd"

	tRing1, err := ticket.ParseKeyRing("1:"+tSec1, "")
	if err != nil {
		t.Fatalf("ParseKeyRing ticket1: %v", err)
	}
	signer, err := ticket.NewSigner(tRing1)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	wRing1, err := workerwire.ParseKeyRing("1:"+wSec1, "")
	if err != nil {
		t.Fatalf("ParseKeyRing worker1: %v", err)
	}
	wAuth, err := workerwire.NewAuthenticatorWithKeyRing(wRing1)
	if err != nil {
		t.Fatalf("NewAuthenticatorWithKeyRing: %v", err)
	}

	// Mint epoch-1 ticket and epoch-1 worker request BEFORE rotation.
	claims := ticket.Claims{
		UserID:        10,
		SessionID:     20,
		AssetID:       30,
		MediaRevision: 1,
		AllowedPrefix: "/media/v1/assets/30/",
		AllowDirect:   true,
	}
	oldTicket, _, err := signer.Sign(claims, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign epoch-1: %v", err)
	}

	var auditBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&auditBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	idSvc := identity.NewService(identity.NewMemoryRepository(), nil,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "admin", Password: "admin-password", Role: identity.RoleAdmin}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "viewer", Password: "viewer-password", Role: identity.RoleUser}); err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate admin: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(ctx, "viewer", "viewer-password", "Web", "usr-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate viewer: %v", err)
	}

	rotator := &testKeyRotator{signer: signer, auth: wAuth}
	h := adminapi.NewHandler(adminapi.Config{
		NodeID:     "node-rot-1",
		Logger:     logger,
		Identity:   idSvc,
		KeyRotator: rotator,
		Now:        nowFn,
	}).Routes()

	doRotate := func(token, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/v1/security/rotate-keys", strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Auth enforcement: unauthenticated -> 401, non-admin -> 403.
	if rec := doRotate("", `{"ticket_keys":"2:`+tSec2+`"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated rotate status=%d, want 401", rec.Code)
	}
	if rec := doRotate(userTok, `{"ticket_keys":"2:`+tSec2+`"}`); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin rotate status=%d, want 403", rec.Code)
	}

	// 2. Empty rings -> 400.
	if rec := doRotate(adminTok, `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty rotate status=%d, want 400", rec.Code)
	}

	// 3. Atomic validation: valid ticket_keys + invalid worker_keys -> 400 and ticket key MUST NOT rotate!
	badWorkerBody := `{"ticket_keys":"2:` + tSec2 + `,1:` + tSec1 + `","worker_keys":"2:too-short"}`
	badRec := doRotate(adminTok, badWorkerBody)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid worker_keys status=%d, want 400", badRec.Code)
	}
	if ep, cnt := signer.KeyRingStats(); ep != 1 || cnt != 1 {
		t.Fatalf("ticket signer mutated despite invalid worker_keys: ep=%d cnt=%d", ep, cnt)
	}
	for _, secret := range []string{tSec1, tSec2, "too-short"} {
		if strings.Contains(badRec.Body.String(), secret) {
			t.Fatalf("error response leaked secret %q: %s", secret, badRec.Body.String())
		}
	}

	// 4. Valid dual rotation (epoch 2 active, epoch 1 kept for verification).
	okBody := `{"ticket_keys":"2:` + tSec2 + `,1:` + tSec1 + `","worker_keys":"2:` + wSec2 + `,1:` + wSec1 + `"}`
	okRec := doRotate(adminTok, okBody)
	if okRec.Code != http.StatusOK {
		t.Fatalf("valid rotate status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	var resp adminapi.RotateKeysResponse
	if err := json.Unmarshal(okRec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal RotateKeysResponse: %v", err)
	}
	if resp.TicketActiveEpoch != 2 || resp.TicketKeyCount != 2 || resp.WorkerActiveEpoch != 2 || resp.WorkerKeyCount != 2 {
		t.Fatalf("unexpected RotateKeysResponse: %+v", resp)
	}

	// Verify ZERO secrets echoed in HTTP response or audit logs!
	for _, secret := range []string{tSec1, tSec2, wSec1, wSec2} {
		if strings.Contains(okRec.Body.String(), secret) {
			t.Fatalf("response echoed secret %q: %s", secret, okRec.Body.String())
		}
		if strings.Contains(auditBuf.String(), secret) {
			t.Fatalf("audit log leaked secret %q: %s", secret, auditBuf.String())
		}
	}
	if !strings.Contains(auditBuf.String(), `"action":"security.rotate_keys"`) {
		t.Fatalf("expected security.rotate_keys audit entry, got: %s", auditBuf.String())
	}

	// 5. Old epoch-1 ticket still validates, while newly minted ticket signs with epoch 2!
	if _, err := signer.VerifyPath(oldTicket, "/media/v1/assets/30/direct", now); err != nil {
		t.Fatalf("epoch-1 ticket should remain valid after rotation: %v", err)
	}
	newTicket, newClaims, err := signer.Sign(claims, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign epoch-2: %v", err)
	}
	if newClaims.KeyEpoch != 2 {
		t.Fatalf("new ticket KeyEpoch = %d, want 2", newClaims.KeyEpoch)
	}
	if _, err := signer.VerifyPath(newTicket, "/media/v1/assets/30/direct", now); err != nil {
		t.Fatalf("VerifyPath epoch-2 ticket: %v", err)
	}
}

func TestMetadataProviderSearchScrapeAndUnlockEndpoints(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	idRepo := identity.NewMemoryRepository()
	evBus := bus.NewMemoryBus("reid-node")
	defer func() { _ = evBus.Close() }()
	idSvc := identity.NewService(idRepo, evBus, identity.WithClock(func() time.Time { return now }))
	defer func() { _ = idSvc.Close() }()

	_, _ = idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "admin", Password: "password123", Role: identity.RoleAdmin})
	_, _ = idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "viewer", Password: "password123", Role: identity.RoleUser})
	adminTok, _, _ := idSvc.Authenticate(ctx, "admin", "password123", "Web", "d1", "native", time.Hour)
	userTok, _, _ := idSvc.Authenticate(ctx, "viewer", "password123", "Web", "d2", "native", time.Hour)

	metaAdmin := newMemMetadataAdmin()
	metaAdmin.seed(42, metacodec.CanonicalMetadata{
		Format:      metacodec.FormatTag,
		Version:     metacodec.FormatVersion,
		Kind:        metacodec.KindMovie,
		Title:       "Locked Local Title",
		Overview:    "Old Overview",
		ReleaseYear: 2020,
	}, []string{"title", "overview"})
	metaAdmin.candidates["tmdb"] = []adminapi.MetadataCandidate{
		{
			Provider:   "tmdb",
			ExternalID: "603",
			Title:      "The Matrix",
			Year:       1999,
			Kind:       metacodec.KindMovie,
			Confidence: 0.99,
		},
	}
	metaAdmin.remoteDocs["tmdb:603"] = metacodec.CanonicalMetadata{
		Format:      metacodec.FormatTag,
		Version:     metacodec.FormatVersion,
		Kind:        metacodec.KindMovie,
		Title:       "The Matrix",
		Overview:    "Simulation reality.",
		ReleaseYear: 1999,
	}

	var auditBuf bytes.Buffer
	h := adminapi.NewHandler(adminapi.Config{
		NodeID:   "reid-node",
		Logger:   slog.New(slog.NewJSONHandler(&auditBuf, nil)),
		Identity: idSvc,
		Metadata: metaAdmin,
		Now:      func() time.Time { return now },
	})
	routes := h.Routes()

	doReq := func(method, path, token, body string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, r)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		routes.ServeHTTP(rec, req)
		return rec
	}

	// 1. RBAC enforcement on all 4 endpoints
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/v1/metadata/providers", ""},
		{http.MethodGet, "/admin/v1/metadata/search?q=Matrix", ""},
		{http.MethodPost, "/admin/v1/items/42/metadata/scrape", `{"provider":"tmdb","external_id":"603"}`},
		{http.MethodPost, "/admin/v1/items/42/metadata/unlock", `{"fields":["title"]}`},
	} {
		if rec := doReq(tc.method, tc.path, "", tc.body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s unauthenticated status=%d, want 401", tc.method, tc.path, rec.Code)
		}
		if rec := doReq(tc.method, tc.path, userTok, tc.body); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s non-admin status=%d, want 403", tc.method, tc.path, rec.Code)
		}
	}

	// 2. GET /admin/v1/metadata/providers
	rec := doReq(http.MethodGet, "/admin/v1/metadata/providers", adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET providers status=%d body=%s", rec.Code, rec.Body.String())
	}
	var provResp adminapi.MetadataProvidersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &provResp); err != nil {
		t.Fatalf("unmarshal providers: %v", err)
	}
	if len(provResp.Providers) != 2 || provResp.Providers[0] != "bangumi" || provResp.Providers[1] != "tmdb" {
		t.Fatalf("unexpected providers: %+v", provResp)
	}

	// 3. GET /admin/v1/metadata/search validation & success
	if rec := doReq(http.MethodGet, "/admin/v1/metadata/search", adminTok, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing q status=%d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/admin/v1/metadata/search?q=Matrix&year=abc", adminTok, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad year status=%d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/admin/v1/metadata/search?q=Matrix&kind=invalid", adminTok, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad kind status=%d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/admin/v1/metadata/search?q=Matrix&provider=nope", adminTok, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown provider status=%d, want 400", rec.Code)
	}
	rec = doReq(http.MethodGet, "/admin/v1/metadata/search?q=Matrix&kind=movie&year=1999&provider=tmdb", adminTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var searchResp adminapi.MetadataSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("unmarshal search: %v", err)
	}
	if len(searchResp.Candidates) != 1 || searchResp.Candidates[0].ExternalID != "603" {
		t.Fatalf("unexpected search candidates: %+v", searchResp)
	}

	// 4. POST /admin/v1/items/{itemId}/metadata/scrape respecting locks
	if rec := doReq(http.MethodPost, "/admin/v1/items/42/metadata/scrape", adminTok, `{"provider":"tmdb"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing external_id status=%d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/admin/v1/items/999/metadata/scrape", adminTok, `{"provider":"tmdb","external_id":"603"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("missing item scrape status=%d, want 404", rec.Code)
	}
	rec = doReq(http.MethodPost, "/admin/v1/items/42/metadata/scrape", adminTok, `{"provider":"tmdb","external_id":"603","unlock_all":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape locked status=%d body=%s", rec.Code, rec.Body.String())
	}
	var scrapedDoc adminapi.MetadataDocument
	_ = json.Unmarshal(rec.Body.Bytes(), &scrapedDoc)
	if scrapedDoc.Metadata.Title != "Locked Local Title" || scrapedDoc.Metadata.ReleaseYear != 1999 || scrapedDoc.Metadata.ExternalIDs["tmdb"] != "603" {
		t.Fatalf("unexpected locked scrape doc: %+v", scrapedDoc)
	}

	// 5. POST /admin/v1/items/{itemId}/metadata/unlock (selective & unlock_all)
	if rec := doReq(http.MethodPost, "/admin/v1/items/42/metadata/unlock", adminTok, `{"fields":[]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty unlock fields without unlock_all status=%d, want 400", rec.Code)
	}
	rec = doReq(http.MethodPost, "/admin/v1/items/42/metadata/unlock", adminTok, `{"fields":["title"]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("selective unlock status=%d body=%s", rec.Code, rec.Body.String())
	}
	var unlockedDoc adminapi.MetadataDocument
	_ = json.Unmarshal(rec.Body.Bytes(), &unlockedDoc)
	if len(unlockedDoc.LockedFields) != 1 || unlockedDoc.LockedFields[0] != "overview" {
		t.Fatalf("expected only overview remaining locked, got %v", unlockedDoc.LockedFields)
	}

	// Scrape again with unlock_all=true updates both title and overview and clears locks
	rec = doReq(http.MethodPost, "/admin/v1/items/42/metadata/scrape", adminTok, `{"provider":"tmdb","external_id":"603","unlock_all":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape unlock_all status=%d body=%s", rec.Code, rec.Body.String())
	}
	var fullDoc adminapi.MetadataDocument
	_ = json.Unmarshal(rec.Body.Bytes(), &fullDoc)
	if fullDoc.Metadata.Title != "The Matrix" || fullDoc.Metadata.Overview != "Simulation reality." || len(fullDoc.LockedFields) != 0 {
		t.Fatalf("unexpected unlock_all scrape doc: %+v", fullDoc)
	}

	// Audit log contains metadata.scrape and metadata.unlock
	if !strings.Contains(auditBuf.String(), `"action":"metadata.scrape"`) {
		t.Fatalf("missing metadata.scrape audit entry: %s", auditBuf.String())
	}
	if !strings.Contains(auditBuf.String(), `"action":"metadata.unlock"`) {
		t.Fatalf("missing metadata.unlock audit entry: %s", auditBuf.String())
	}
}

type staticSegmentStatsProvider struct {
	stats segcache.Stats
}

func (p staticSegmentStatsProvider) Stats() segcache.Stats { return p.stats }

type staticExtendedOpsMetricsProvider struct {
	snap adminapi.ExtendedOpsMetricsSnapshot
}

func (p staticExtendedOpsMetricsProvider) ExtendedOpsMetrics() adminapi.ExtendedOpsMetricsSnapshot {
	return p.snap
}

func TestMetricsRendersSpillBytesAndExtendedOpsMetrics(t *testing.T) {
	handler := adminapi.NewHandler(adminapi.Config{
		NodeID:       "node-ext-metrics",
		MetricsToken: "ext-metrics-token",
		SegmentStats: staticSegmentStatsProvider{
			stats: segcache.Stats{
				Hits:       11,
				Misses:     3,
				SpillFiles: 4,
				SpillBytes: 8388608,
			},
		},
	})
	handler.SetExtendedOpsMetrics(staticExtendedOpsMetricsProvider{
		snap: adminapi.ExtendedOpsMetricsSnapshot{
			SearchReady:        true,
			SearchLastSeq:      4291,
			SearchRestarts:     2,
			ClusterPeersActive: 3,
			JobsQueued:         7,
			JobsRunning:        2,
			JobsFailed:         1,
			RevocationStale:    true,
			BusEpochResets:     5,
		},
	})

	routes := handler.Routes()
	req := httptest.NewRequest(http.MethodGet, "/admin/v1/metrics", nil)
	req.Header.Set("Authorization", "Bearer ext-metrics-token")
	rec := httptest.NewRecorder()
	routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /admin/v1/metrics status=%d body=%s", rec.Code, rec.Body.String())
	}

	body := rec.Body.String()
	for _, want := range []string{
		"goby_segcache_spill_files 4\n",
		"goby_segcache_spill_bytes 8388608\n",
		"goby_search_ready 1\n",
		"goby_search_last_seq 4291\n",
		"goby_search_restarts_total 2\n",
		"goby_cluster_peers_active 3\n",
		"goby_jobs_queued 7\n",
		"goby_jobs_running 2\n",
		"goby_jobs_failed 1\n",
		"goby_identity_revocation_stale 1\n",
		"goby_bus_epoch_resets_total 5\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q:\n%s", want, body)
		}
	}

	// Clearing the provider omits extended metrics cleanly.
	handler.SetExtendedOpsMetrics(nil)
	recCleared := httptest.NewRecorder()
	routes.ServeHTTP(recCleared, req)
	if recCleared.Code != http.StatusOK {
		t.Fatalf("GET /admin/v1/metrics after clear status=%d", recCleared.Code)
	}
	if strings.Contains(recCleared.Body.String(), "goby_search_ready") {
		t.Fatalf("expected extended metrics omitted after clearing provider:\n%s", recCleared.Body.String())
	}
}

func TestAdminItemArtworkUploadAndDelete(t *testing.T) {
	env := setupAdminEnv(t)
	env.metaAdmin.seed(501, metacodec.CanonicalMetadata{
		Version: metacodec.FormatVersion,
		Kind:    "movie",
		Title:   "Dune",
	}, nil)

	pngBytes := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D}
	jpegBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10}

	// 1. Raw PNG upload to poster slot succeeds and locks artwork.
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/items/501/artwork/poster", bytes.NewReader(pngBytes))
	req.Header.Set("Authorization", "Bearer "+env.adminToken)
	req.Header.Set("Content-Type", "image/png")
	rec := httptest.NewRecorder()
	env.routes.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("raw poster upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	var doc adminapi.MetadataDocument
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if doc.Metadata.Artwork["poster"] == "" {
		t.Fatalf("expected poster blob key in response: %+v", doc)
	}
	if !slices.Contains(doc.LockedFields, "artwork") {
		t.Fatalf("expected artwork lock in response: %+v", doc.LockedFields)
	}

	// 2. Multipart JPEG upload to backdrop slot succeeds.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", "backdrop.jpg")
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(jpegBytes); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart: %v", err)
	}
	mpReq := httptest.NewRequest(http.MethodPost, "/admin/v1/items/501/artwork/backdrop", &body)
	mpReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	mpReq.Header.Set("Content-Type", mw.FormDataContentType())
	mpRec := httptest.NewRecorder()
	env.routes.ServeHTTP(mpRec, mpReq)
	if mpRec.Code != http.StatusOK {
		t.Fatalf("multipart backdrop upload status=%d body=%s", mpRec.Code, mpRec.Body.String())
	}
	var mpDoc adminapi.MetadataDocument
	if err := json.Unmarshal(mpRec.Body.Bytes(), &mpDoc); err != nil {
		t.Fatalf("decode multipart response: %v", err)
	}
	if mpDoc.Metadata.Artwork["backdrop"] == "" || mpDoc.Metadata.Artwork["poster"] == "" {
		t.Fatalf("expected both poster and backdrop set, got %+v", mpDoc.Metadata.Artwork)
	}

	// 3. Invalid image bytes -> 400 invalid_image.
	badReq := httptest.NewRequest(http.MethodPost, "/admin/v1/items/501/artwork/poster", strings.NewReader("not-an-image"))
	badReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	badRec := httptest.NewRecorder()
	env.routes.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid image status=%d want 400 body=%s", badRec.Code, badRec.Body.String())
	}

	// 4. Unsupported slot -> 400.
	slotReq := httptest.NewRequest(http.MethodPost, "/admin/v1/items/501/artwork/invalidslot", bytes.NewReader(pngBytes))
	slotReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	slotRec := httptest.NewRecorder()
	env.routes.ServeHTTP(slotRec, slotReq)
	if slotRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid slot status=%d want 400 body=%s", slotRec.Code, slotRec.Body.String())
	}

	// 5. Delete poster -> 200 and poster cleared while backdrop remains.
	delReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/items/501/artwork/poster", nil)
	delReq.Header.Set("Authorization", "Bearer "+env.adminToken)
	delRec := httptest.NewRecorder()
	env.routes.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("delete poster status=%d body=%s", delRec.Code, delRec.Body.String())
	}
	var delDoc adminapi.MetadataDocument
	if err := json.Unmarshal(delRec.Body.Bytes(), &delDoc); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if _, ok := delDoc.Metadata.Artwork["poster"]; ok {
		t.Fatalf("expected poster removed, got %+v", delDoc.Metadata.Artwork)
	}
	if delDoc.Metadata.Artwork["backdrop"] == "" {
		t.Fatalf("expected backdrop preserved, got %+v", delDoc.Metadata.Artwork)
	}

	// 6. Non-admin token forbidden -> 403.
	userReq := httptest.NewRequest(http.MethodDelete, "/admin/v1/items/501/artwork/backdrop", nil)
	userReq.Header.Set("Authorization", "Bearer "+env.userToken)
	userRec := httptest.NewRecorder()
	env.routes.ServeHTTP(userRec, userReq)
	if userRec.Code != http.StatusForbidden {
		t.Fatalf("non-admin artwork delete status=%d want 403", userRec.Code)
	}
}
