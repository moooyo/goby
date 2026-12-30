package adminapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type stubMediaDiagnosticsAdmin struct {
	mu sync.Mutex

	analyzeAssetID      int64
	lastFilter          adminapi.MediaDiagnosticsFilter
	queryReport         adminapi.MediaDiagnosticsReport
	queryErr            error
	reprobeAssetID      int64
	reprobeAssetResp    adminapi.ReprobeAssetResponse
	reprobeAssetErr     error
	reprobeLibID        int64
	reprobeLibScope     string
	reprobeLibAfter     int64
	reprobeLibLimit     int
	reprobeLibResp      adminapi.ReprobeLibraryResponse
	reprobeLibErr       error
	rescrapeItemID      int64
	rescrapeItemResp    adminapi.RescrapeItemResponse
	rescrapeItemErr     error
	reimportItemID      int64
	reimportSidecarResp adminapi.ReimportSidecarsResponse
	reimportSidecarErr  error
}

func (s *stubMediaDiagnosticsAdmin) QueryMediaDiagnostics(_ context.Context, filter adminapi.MediaDiagnosticsFilter) (adminapi.MediaDiagnosticsReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastFilter = filter
	if s.queryErr != nil {
		return adminapi.MediaDiagnosticsReport{}, s.queryErr
	}
	return s.queryReport, nil
}

func (s *stubMediaDiagnosticsAdmin) AnalyzeAsset(_ context.Context, assetID int64) (adminapi.AssetJobEnqueueResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.analyzeAssetID = assetID
	return adminapi.AssetJobEnqueueResponse{AssetID: assetID, JobID: 8, Kind: jobs.KindMediaAnalysis, Enqueued: true}, nil
}

func (s *stubMediaDiagnosticsAdmin) ReprobeAsset(_ context.Context, assetID int64) (adminapi.ReprobeAssetResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reprobeAssetID = assetID
	if s.reprobeAssetErr != nil {
		return adminapi.ReprobeAssetResponse{}, s.reprobeAssetErr
	}
	return s.reprobeAssetResp, nil
}

func (s *stubMediaDiagnosticsAdmin) ReprobeLibrary(_ context.Context, libraryID int64, scope string, limit int) (adminapi.ReprobeLibraryResponse, error) {
	return s.ReprobeLibraryAfter(context.Background(), libraryID, scope, 0, limit)
}

func (s *stubMediaDiagnosticsAdmin) ReprobeLibraryAfter(_ context.Context, libraryID int64, scope string, afterAssetID int64, limit int) (adminapi.ReprobeLibraryResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reprobeLibID = libraryID
	s.reprobeLibScope = scope
	s.reprobeLibAfter = afterAssetID
	s.reprobeLibLimit = limit
	if s.reprobeLibErr != nil {
		return adminapi.ReprobeLibraryResponse{}, s.reprobeLibErr
	}
	return s.reprobeLibResp, nil
}

func (s *stubMediaDiagnosticsAdmin) RescrapeItem(_ context.Context, itemID int64) (adminapi.RescrapeItemResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rescrapeItemID = itemID
	if s.rescrapeItemErr != nil {
		return adminapi.RescrapeItemResponse{}, s.rescrapeItemErr
	}
	return s.rescrapeItemResp, nil
}

func (s *stubMediaDiagnosticsAdmin) ReimportItemSidecars(_ context.Context, itemID int64) (adminapi.ReimportSidecarsResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reimportItemID = itemID
	if s.reimportSidecarErr != nil {
		return adminapi.ReimportSidecarsResponse{}, s.reimportSidecarErr
	}
	return s.reimportSidecarResp, nil
}

type diagTestEnv struct {
	routes     http.Handler
	adminToken string
	userToken  string
	auditBuf   *bytes.Buffer
	stub       *stubMediaDiagnosticsAdmin
}

func setupMediaDiagnosticsEnv(t *testing.T, diag adminapi.MediaDiagnosticsAdmin) *diagTestEnv {
	t.Helper()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewPGRepository(pgtest.Open(t)),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "admin",
		Password: "admin-password",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "viewer",
		Password: "viewer-password",
		Role:     identity.RoleUser,
	}); err != nil {
		t.Fatalf("create viewer: %v", err)
	}

	adminTok, _, err := idSvc.Authenticate(context.Background(), "admin", "admin-password", "AdminUI", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(context.Background(), "viewer", "viewer-password", "Player", "dev-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("auth viewer: %v", err)
	}

	var auditBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&auditBuf, nil))

	h := adminapi.NewHandler(adminapi.Config{
		NodeID:           "diag-node-1",
		Logger:           logger,
		Identity:         idSvc,
		MediaDiagnostics: diag,
		Now:              nowFn,
	})

	stub, _ := diag.(*stubMediaDiagnosticsAdmin)
	return &diagTestEnv{
		routes:     h.Routes(),
		adminToken: adminTok,
		userToken:  userTok,
		auditBuf:   &auditBuf,
		stub:       stub,
	}
}

func doDiagReq(t *testing.T, routes http.Handler, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reqBody *bytes.Reader
	if body != "" {
		reqBody = bytes.NewReader([]byte(body))
	} else {
		reqBody = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, target, reqBody)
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

func TestMediaDiagnosticsAuthEnforcement(t *testing.T) {
	env := setupMediaDiagnosticsEnv(t, &stubMediaDiagnosticsAdmin{})

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/admin/v1/diagnostics/media"},
		{http.MethodPost, "/admin/v1/assets/10/reprobe"},
		{http.MethodPost, "/admin/v1/libraries/2/reprobe"},
		{http.MethodPost, "/admin/v1/items/5/rescrape"},
		{http.MethodPost, "/admin/v1/items/5/reimport-sidecars"},
	}

	for _, ep := range endpoints {
		t.Run("unauthenticated_"+ep.method+"_"+ep.path, func(t *testing.T) {
			rec := doDiagReq(t, env.routes, ep.method, ep.path, "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
		t.Run("non_admin_"+ep.method+"_"+ep.path, func(t *testing.T) {
			rec := doDiagReq(t, env.routes, ep.method, ep.path, env.userToken, "")
			if rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d (%s)", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestMediaDiagnosticsServiceUnavailableWhenNil(t *testing.T) {
	env := setupMediaDiagnosticsEnv(t, nil)

	endpoints := []struct {
		method      string
		path        string
		auditAction string
	}{
		{http.MethodGet, "/admin/v1/diagnostics/media", ""},
		{http.MethodPost, "/admin/v1/assets/10/reprobe", "asset.reprobe"},
		{http.MethodPost, "/admin/v1/libraries/2/reprobe", "library.reprobe"},
		{http.MethodPost, "/admin/v1/items/5/rescrape", "item.rescrape"},
		{http.MethodPost, "/admin/v1/items/5/reimport-sidecars", "item.reimport_sidecars"},
	}

	for _, ep := range endpoints {
		t.Run(ep.method+"_"+ep.path, func(t *testing.T) {
			env.auditBuf.Reset()
			rec := doDiagReq(t, env.routes, ep.method, ep.path, env.adminToken, "")
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("expected 503, got %d (%s)", rec.Code, rec.Body.String())
			}
			if ep.auditAction != "" {
				logText := env.auditBuf.String()
				if !strings.Contains(logText, `"event":"admin_audit"`) || !strings.Contains(logText, `"action":"`+ep.auditAction+`"`) {
					t.Fatalf("expected admin_audit log for %s, got: %s", ep.auditAction, logText)
				}
			}
		})
	}
}

func TestGetMediaDiagnosticsSuccessAndSanitization(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	stub := &stubMediaDiagnosticsAdmin{
		queryReport: adminapi.MediaDiagnosticsReport{
			Summary: adminapi.MediaDiagnosticsSummary{
				UnmatchedItems:      3,
				MissingArtworkItems: 2,
				ProbeFailedAssets:   1,
				ProbePendingAssets:  4,
				MissingAssets:       1,
				OrphanAssets:        2,
				DuplicateGroups:     1,
			},
			Category: "probe_failed",
			Total:    1,
			Limit:    200,
			Offset:   10,
			Items: []adminapi.MediaDiagnosticEntry{
				{
					ItemID:          101,
					LibraryID:       7,
					LibraryName:     "Movies",
					Kind:            "movie",
					Title:           "Broken Clip",
					ReleaseYear:     2024,
					AssetID:         501,
					VersionID:       201,
					RelPath:         "Broken/Clip.mkv",
					Status:          "active",
					ProbeSource:     "failed",
					FileSize:        4096,
					HasPoster:       false,
					HasOverview:     false,
					ExternalIDCount: 0,
					Issues:          nil, // verify handler sanitizes nil -> []
					UpdatedAt:       now,
				},
			},
			Duplicates: nil, // verify handler sanitizes nil -> []
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	rec := doDiagReq(t, env.routes, http.MethodGet,
		"/admin/v1/diagnostics/media?library_id=7&category=probe_failed&kind=movie&q=Broken&limit=999&offset=10",
		env.adminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	if stub.lastFilter.LibraryID != 7 ||
		stub.lastFilter.Category != "probe_failed" ||
		stub.lastFilter.Kind != "movie" ||
		stub.lastFilter.Query != "Broken" ||
		stub.lastFilter.Limit != 200 ||
		stub.lastFilter.Offset != 10 {
		t.Fatalf("unexpected forwarded filter: %+v", stub.lastFilter)
	}

	raw := rec.Body.String()
	if strings.Contains(raw, `"issues":null`) || strings.Contains(raw, `"duplicates":null`) || strings.Contains(raw, `"items":null`) {
		t.Fatalf("expected non-nil JSON slices, got: %s", raw)
	}

	var got adminapi.MediaDiagnosticsReport
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.Summary.UnmatchedItems != 3 || got.Summary.ProbeFailedAssets != 1 || got.Summary.DuplicateGroups != 1 {
		t.Fatalf("unexpected summary: %+v", got.Summary)
	}
	if len(got.Items) != 1 || got.Items[0].AssetID != 501 || got.Items[0].Issues == nil {
		t.Fatalf("unexpected items: %+v", got.Items)
	}
	if got.Duplicates == nil {
		t.Fatalf("expected non-nil duplicates slice")
	}
}

func TestGetMediaDiagnosticsDefaultsAndDuplicatesSanitization(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{
		queryReport: adminapi.MediaDiagnosticsReport{
			Category: "duplicates",
			Total:    1,
			Limit:    50,
			Offset:   0,
			Items:    nil,
			Duplicates: []adminapi.MediaDuplicateGroup{
				{
					MatchType:   "external_id",
					MatchKey:    "tmdb:27205",
					LibraryID:   1,
					LibraryName: "Movies",
					Kind:        "movie",
					Items:       nil, // verify sanitized to []
				},
			},
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	rec := doDiagReq(t, env.routes, http.MethodGet, "/admin/v1/diagnostics/media", env.adminToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.lastFilter.Category != "unmatched" || stub.lastFilter.Limit != 50 || stub.lastFilter.Offset != 0 || stub.lastFilter.LibraryID != 0 {
		t.Fatalf("unexpected default filter: %+v", stub.lastFilter)
	}
	if strings.Contains(rec.Body.String(), `"items":null`) {
		t.Fatalf("expected non-nil items in report and duplicate group, got: %s", rec.Body.String())
	}
}

func TestGetMediaDiagnosticsValidationAndErrors(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{}
	env := setupMediaDiagnosticsEnv(t, stub)

	badQueries := []string{
		"/admin/v1/diagnostics/media?library_id=0",
		"/admin/v1/diagnostics/media?library_id=-2",
		"/admin/v1/diagnostics/media?library_id=abc",
		"/admin/v1/diagnostics/media?category=unknown_tab",
		"/admin/v1/diagnostics/media?kind=podcast",
		"/admin/v1/diagnostics/media?limit=0",
		"/admin/v1/diagnostics/media?limit=-5",
		"/admin/v1/diagnostics/media?limit=NaN",
		"/admin/v1/diagnostics/media?offset=-1",
		"/admin/v1/diagnostics/media?offset=bad",
	}
	for _, target := range badQueries {
		rec := doDiagReq(t, env.routes, http.MethodGet, target, env.adminToken, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d (%s)", target, rec.Code, rec.Body.String())
		}
	}

	stub.queryErr = errors.New("boom")
	rec := doDiagReq(t, env.routes, http.MethodGet, "/admin/v1/diagnostics/media", env.adminToken, "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500 on store error, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestPostAnalyzeAsset(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{}
	env := setupMediaDiagnosticsEnv(t, stub)
	const path = "/admin/v1/assets/42/analyze"
	if rec := doDiagReq(t, env.routes, http.MethodPost, path, env.userToken, ""); rec.Code != http.StatusForbidden || stub.analyzeAssetID != 0 {
		t.Fatalf("non-admin analysis returned %d and reached asset %d", rec.Code, stub.analyzeAssetID)
	}
	if rec := doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/assets/0/analyze", env.adminToken, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid asset status = %d", rec.Code)
	}
	rec := doDiagReq(t, env.routes, http.MethodPost, path, env.adminToken, "")
	var result adminapi.AssetJobEnqueueResponse
	if rec.Code != http.StatusAccepted || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Kind != jobs.KindMediaAnalysis || result.AssetID != 42 || stub.analyzeAssetID != 42 {
		t.Fatalf("analysis status=%d response=%s asset=%d", rec.Code, rec.Body.String(), stub.analyzeAssetID)
	}
	if !strings.Contains(env.auditBuf.String(), `"action":"asset.analyze"`) || !strings.Contains(env.auditBuf.String(), `"target":"asset:42"`) {
		t.Fatalf("analysis audit missing: %s", env.auditBuf.String())
	}
}

func TestPostReprobeAsset(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{
		reprobeAssetResp: adminapi.ReprobeAssetResponse{
			AssetID:   42,
			LibraryID: 3,
			RelPath:   "Movies/Test.mkv",
			JobID:     9001,
			Kind:      jobs.KindProbeMedia,
			Enqueued:  true,
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	// Success -> 202 + audit
	rec := doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/assets/42/reprobe", env.adminToken, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.reprobeAssetID != 42 {
		t.Fatalf("expected assetID=42, got %d", stub.reprobeAssetID)
	}
	var got adminapi.ReprobeAssetResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.JobID != 9001 || !got.Enqueued || got.Kind != jobs.KindProbeMedia {
		t.Fatalf("unexpected response: %+v", got)
	}
	logText := env.auditBuf.String()
	if !strings.Contains(logText, `"action":"asset.reprobe"`) || !strings.Contains(logText, `"target":"asset:42"`) || !strings.Contains(logText, `"status":202`) {
		t.Fatalf("expected admin_audit entry for asset.reprobe, got: %s", logText)
	}

	// Invalid assetId -> 400
	for _, bad := range []string{"/admin/v1/assets/0/reprobe", "/admin/v1/assets/-5/reprobe", "/admin/v1/assets/abc/reprobe"} {
		rec = doDiagReq(t, env.routes, http.MethodPost, bad, env.adminToken, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", bad, rec.Code)
		}
	}

	// Not found -> 404
	stub.reprobeAssetErr = adminapi.ErrDiagnosticTargetNotFound
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/assets/999/reprobe", env.adminToken, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
	}

	// catalog.ErrNotFound also maps to 404
	stub.reprobeAssetErr = catalog.ErrNotFound
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/assets/999/reprobe", env.adminToken, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for catalog.ErrNotFound, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestPostReprobeLibrary(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{
		reprobeLibResp: adminapi.ReprobeLibraryResponse{
			LibraryID:     7,
			Scope:         "failed",
			MatchedAssets: 5,
			JobsEnqueued:  5,
			Kind:          jobs.KindProbeMedia,
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	// Empty body -> defaults to scope=failed, limit=500
	rec := doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/reprobe", env.adminToken, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.reprobeLibID != 7 || stub.reprobeLibScope != "failed" || stub.reprobeLibLimit != 500 {
		t.Fatalf("unexpected defaults: id=%d scope=%q limit=%d", stub.reprobeLibID, stub.reprobeLibScope, stub.reprobeLibLimit)
	}
	if !strings.Contains(env.auditBuf.String(), `"action":"library.reprobe"`) || !strings.Contains(env.auditBuf.String(), `"target":"library:7"`) {
		t.Fatalf("expected library.reprobe audit log, got: %s", env.auditBuf.String())
	}

	// JSON body scope + limit + after_asset_id + next_after_asset_id response
	stub.reprobeLibResp.NextAfterAssetID = 150
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/reprobe", env.adminToken, `{"scope":"pending","limit":120,"after_asset_id":42}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.reprobeLibScope != "pending" || stub.reprobeLibLimit != 120 || stub.reprobeLibAfter != 42 {
		t.Fatalf("unexpected JSON forwarding: scope=%q limit=%d after=%d", stub.reprobeLibScope, stub.reprobeLibLimit, stub.reprobeLibAfter)
	}
	var gotResp adminapi.ReprobeLibraryResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &gotResp); err != nil {
		t.Fatalf("decode reprobe library response: %v", err)
	}
	if gotResp.NextAfterAssetID != 150 {
		t.Fatalf("NextAfterAssetID = %d, want 150", gotResp.NextAfterAssetID)
	}

	// Query params + limit clamp (>2000 -> 2000) + after_asset_id query param
	stub.reprobeLibResp.NextAfterAssetID = 0
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/libraries/7/reprobe?scope=all&limit=9999&after_asset_id=88", env.adminToken, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.reprobeLibScope != "all" || stub.reprobeLibLimit != 2000 || stub.reprobeLibAfter != 88 {
		t.Fatalf("unexpected query forwarding/clamp: scope=%q limit=%d after=%d", stub.reprobeLibScope, stub.reprobeLibLimit, stub.reprobeLibAfter)
	}
	if strings.Contains(rec.Body.String(), `"next_after_asset_id"`) {
		t.Fatalf("expected zero next_after_asset_id to be omitted, got: %s", rec.Body.String())
	}

	// Validation errors -> 400
	badCases := []struct {
		path string
		body string
	}{
		{"/admin/v1/libraries/0/reprobe", ""},
		{"/admin/v1/libraries/abc/reprobe", ""},
		{"/admin/v1/libraries/7/reprobe", "{invalid-json"},
		{"/admin/v1/libraries/7/reprobe", `{"scope":"bogus"}`},
		{"/admin/v1/libraries/7/reprobe?scope=bogus", ""},
		{"/admin/v1/libraries/7/reprobe", `{"limit":-1}`},
		{"/admin/v1/libraries/7/reprobe?limit=0", ""},
		{"/admin/v1/libraries/7/reprobe?limit=abc", ""},
		{"/admin/v1/libraries/7/reprobe", `{"after_asset_id":-1}`},
		{"/admin/v1/libraries/7/reprobe?after_asset_id=-5", ""},
		{"/admin/v1/libraries/7/reprobe?after_asset_id=abc", ""},
	}
	for _, bc := range badCases {
		rec = doDiagReq(t, env.routes, http.MethodPost, bc.path, env.adminToken, bc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s (%s): expected 400, got %d (%s)", bc.path, bc.body, rec.Code, rec.Body.String())
		}
	}

	// Missing library -> 404
	stub.reprobeLibErr = adminapi.ErrDiagnosticTargetNotFound
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/libraries/777/reprobe", env.adminToken, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestPostRescrapeItem(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{
		rescrapeItemResp: adminapi.RescrapeItemResponse{
			ItemID:    99,
			LibraryID: 4,
			RelPath:   "Movies/Arrival (2016)/Arrival.mkv",
			JobID:     8801,
			Kind:      jobs.KindMetadataScrape,
			Enqueued:  true,
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	// Success -> 202 + audit
	rec := doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/items/99/rescrape", env.adminToken, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.rescrapeItemID != 99 {
		t.Fatalf("expected itemID=99, got %d", stub.rescrapeItemID)
	}
	var got adminapi.RescrapeItemResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.JobID != 8801 || !got.Enqueued || got.Kind != jobs.KindMetadataScrape || got.RelPath != "Movies/Arrival (2016)/Arrival.mkv" {
		t.Fatalf("unexpected response: %+v", got)
	}
	logText := env.auditBuf.String()
	if !strings.Contains(logText, `"action":"item.rescrape"`) || !strings.Contains(logText, `"target":"item:99"`) || !strings.Contains(logText, `"status":202`) {
		t.Fatalf("expected item.rescrape audit log, got: %s", logText)
	}

	// Invalid itemId -> 400
	for _, bad := range []string{"/admin/v1/items/0/rescrape", "/admin/v1/items/-1/rescrape", "/admin/v1/items/bad/rescrape"} {
		rec = doDiagReq(t, env.routes, http.MethodPost, bad, env.adminToken, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", bad, rec.Code)
		}
	}

	// Not found -> 404
	stub.rescrapeItemErr = adminapi.ErrDiagnosticTargetNotFound
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/items/404/rescrape", env.adminToken, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
	}
}

func TestPostReimportItemSidecars(t *testing.T) {
	stub := &stubMediaDiagnosticsAdmin{
		reimportSidecarResp: adminapi.ReimportSidecarsResponse{
			ItemID:    99,
			LibraryID: 4,
			RelPath:   "Movies/Arrival (2016)/Arrival.mkv",
			JobID:     8802,
			Kind:      jobs.KindSidecarImport,
			Enqueued:  true,
		},
	}
	env := setupMediaDiagnosticsEnv(t, stub)

	// Success -> 202 + audit
	rec := doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/items/99/reimport-sidecars", env.adminToken, "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%s)", rec.Code, rec.Body.String())
	}
	if stub.reimportItemID != 99 {
		t.Fatalf("expected itemID=99, got %d", stub.reimportItemID)
	}
	var got adminapi.ReimportSidecarsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got.JobID != 8802 || !got.Enqueued || got.Kind != jobs.KindSidecarImport || got.RelPath != "Movies/Arrival (2016)/Arrival.mkv" {
		t.Fatalf("unexpected response: %+v", got)
	}
	logText := env.auditBuf.String()
	if !strings.Contains(logText, `"action":"item.reimport_sidecars"`) || !strings.Contains(logText, `"target":"item:99"`) || !strings.Contains(logText, `"status":202`) {
		t.Fatalf("expected item.reimport_sidecars audit log, got: %s", logText)
	}

	// Invalid itemId -> 400
	for _, bad := range []string{"/admin/v1/items/0/reimport-sidecars", "/admin/v1/items/-1/reimport-sidecars", "/admin/v1/items/bad/reimport-sidecars"} {
		rec = doDiagReq(t, env.routes, http.MethodPost, bad, env.adminToken, "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", bad, rec.Code)
		}
	}

	// Missing media path -> 400
	stub.reimportSidecarErr = adminapi.ErrInvalidMediaDiagnosticsRequest
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/items/100/reimport-sidecars", env.adminToken, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for item without media path, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Not found -> 404
	stub.reimportSidecarErr = adminapi.ErrDiagnosticTargetNotFound
	rec = doDiagReq(t, env.routes, http.MethodPost, "/admin/v1/items/404/reimport-sidecars", env.adminToken, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d (%s)", rec.Code, rec.Body.String())
	}
}

type batchTrackingJobQueue struct {
	jobs.Queue
	batchCalls  atomic.Int64
	singleCalls atomic.Int64
	lastBatchN  atomic.Int64
}

func (q *batchTrackingJobQueue) Enqueue(ctx context.Context, req jobs.EnqueueRequest) (int64, bool, error) {
	q.singleCalls.Add(1)
	return q.Queue.Enqueue(ctx, req)
}

func (q *batchTrackingJobQueue) EnqueueBatch(ctx context.Context, reqs []jobs.EnqueueRequest) (int, error) {
	q.batchCalls.Add(1)
	q.lastBatchN.Store(int64(len(reqs)))
	if be, ok := q.Queue.(jobs.BatchEnqueuer); ok {
		return be.EnqueueBatch(ctx, reqs)
	}
	return len(reqs), nil
}

type stubDiagnosticsStore struct {
	adminapi.DiagnosticsStore
	targets []diagnostics.AssetReprobeTarget
}

func (s *stubDiagnosticsStore) ResetLibraryProbesPending(context.Context, int64, string, int) ([]diagnostics.AssetReprobeTarget, error) {
	return s.targets, nil
}

func TestReprobeLibraryUsesEnqueueBatch(t *testing.T) {
	pool := pgtest.Open(t)
	pgQueue := jobs.NewPGQueue(pool)
	q := &batchTrackingJobQueue{Queue: pgQueue}
	runner := jobs.NewRunner(q, jobs.RunnerConfig{NodeID: "test-diag-batch"})

	store := &stubDiagnosticsStore{
		targets: []diagnostics.AssetReprobeTarget{
			{AssetID: 11, LibraryID: 7, RelPath: "a.mkv", MediaRevision: 1},
			{AssetID: 12, LibraryID: 7, RelPath: "b.mkv", MediaRevision: 1},
			{AssetID: 13, LibraryID: 7, RelPath: "c.mkv", MediaRevision: 1},
		},
	}
	var invalidated []int64
	adapter := adminapi.NewMediaDiagnosticsAdmin(store, runner, func(id int64) {
		invalidated = append(invalidated, id)
	}, nil)

	resp, err := adapter.ReprobeLibrary(context.Background(), 7, "failed", 50)
	if err != nil {
		t.Fatalf("ReprobeLibrary: %v", err)
	}
	if resp.MatchedAssets != 3 || resp.JobsEnqueued != 3 {
		t.Fatalf("ReprobeLibrary resp = %+v, want MatchedAssets=3 JobsEnqueued=3", resp)
	}
	if q.batchCalls.Load() != 1 || q.lastBatchN.Load() != 3 || q.singleCalls.Load() != 0 {
		t.Fatalf("expected 1 EnqueueBatch(3) and 0 Enqueue calls, got batch=%d(n=%d) single=%d",
			q.batchCalls.Load(), q.lastBatchN.Load(), q.singleCalls.Load())
	}
	if len(invalidated) != 3 {
		t.Fatalf("expected 3 invalidated asset IDs, got %v", invalidated)
	}
}

type cursorStubDiagnosticsStore struct {
	adminapi.DiagnosticsStore
	allTargets  []diagnostics.AssetReprobeTarget
	lastAfterID int64
	lastLimit   int
}

func (s *cursorStubDiagnosticsStore) ResetLibraryProbesPending(ctx context.Context, libraryID int64, scope string, limit int) ([]diagnostics.AssetReprobeTarget, error) {
	return s.ResetLibraryProbesPendingAfter(ctx, libraryID, scope, 0, limit)
}

func (s *cursorStubDiagnosticsStore) ResetLibraryProbesPendingAfter(_ context.Context, _ int64, _ string, afterAssetID int64, limit int) ([]diagnostics.AssetReprobeTarget, error) {
	s.lastAfterID = afterAssetID
	s.lastLimit = limit
	out := make([]diagnostics.AssetReprobeTarget, 0, limit)
	for _, tgt := range s.allTargets {
		if tgt.AssetID > afterAssetID {
			out = append(out, tgt)
			if len(out) == limit {
				break
			}
		}
	}
	// Reverse to simulate unordered PostgreSQL UPDATE ... RETURNING rows.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

func TestReprobeLibraryAdapterCursorPagination(t *testing.T) {
	q := &batchTrackingJobQueue{}
	runner := jobs.NewRunner(q, jobs.RunnerConfig{NodeID: "test-diag-cursor"})
	store := &cursorStubDiagnosticsStore{
		allTargets: []diagnostics.AssetReprobeTarget{
			{AssetID: 10, LibraryID: 7, RelPath: "a.mkv", MediaRevision: 1},
			{AssetID: 20, LibraryID: 7, RelPath: "b.mkv", MediaRevision: 1},
			{AssetID: 35, LibraryID: 7, RelPath: "c.mkv", MediaRevision: 1},
		},
	}

	adapter := adminapi.NewMediaDiagnosticsAdmin(store, runner, nil, nil)
	cursorAdmin, ok := adapter.(adminapi.CursorReprobeDiagnosticsAdmin)
	if !ok {
		t.Fatalf("expected adapter to implement CursorReprobeDiagnosticsAdmin")
	}

	// Page 1 (limit=2): returns assets 20 and 10 (unordered) -> NextAfterAssetID must be max = 20.
	resp1, err := cursorAdmin.ReprobeLibraryAfter(context.Background(), 7, "all", 0, 2)
	if err != nil {
		t.Fatalf("page 1 ReprobeLibraryAfter: %v", err)
	}
	if resp1.MatchedAssets != 2 || resp1.JobsEnqueued != 2 || resp1.NextAfterAssetID != 20 {
		t.Fatalf("page 1 resp = %+v, want MatchedAssets=2 JobsEnqueued=2 NextAfterAssetID=20", resp1)
	}
	if store.lastAfterID != 0 || store.lastLimit != 2 {
		t.Fatalf("page 1 store args = (after=%d, limit=%d), want (0, 2)", store.lastAfterID, store.lastLimit)
	}

	// Page 2 (after=20, limit=2): returns only asset 35 (< limit) -> NextAfterAssetID must be 0.
	resp2, err := cursorAdmin.ReprobeLibraryAfter(context.Background(), 7, "all", resp1.NextAfterAssetID, 2)
	if err != nil {
		t.Fatalf("page 2 ReprobeLibraryAfter: %v", err)
	}
	if resp2.MatchedAssets != 1 || resp2.JobsEnqueued != 1 || resp2.NextAfterAssetID != 0 {
		t.Fatalf("page 2 resp = %+v, want MatchedAssets=1 JobsEnqueued=1 NextAfterAssetID=0", resp2)
	}
	if store.lastAfterID != 20 {
		t.Fatalf("page 2 store afterAssetID = %d, want 20", store.lastAfterID)
	}

	// Negative cursor rejected before hitting store.
	if _, err := cursorAdmin.ReprobeLibraryAfter(context.Background(), 7, "all", -1, 2); !errors.Is(err, adminapi.ErrInvalidMediaDiagnosticsRequest) {
		t.Fatalf("negative afterAssetID err = %v, want ErrInvalidMediaDiagnosticsRequest", err)
	}
}
