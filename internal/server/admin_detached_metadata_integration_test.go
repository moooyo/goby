//go:build linux

package server

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/library"
)

func testDetachedJPEGBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	for y := 0; y < 12; y++ {
		for x := 0; x < 12; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 120, G: 80, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAdminDetachedMetadataHTTPWorkflow(t *testing.T) {
	f := newServerFixture(t)
	_ = f.bootstrap(t)
	cookie, csrf := f.adminLogin(t)

	// 1. Default server without GOBY_METADATA_DIR reports Enabled=false on status,
	//    and 503 detached_metadata_disabled on sync/export/import.
	statusResp := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, statusResp, http.StatusOK)
	if statusResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("detached metadata status must not be cached")
	}
	statusObj := objectValue(t, jsonObject(t, statusResp), "Status")
	if enabled, ok := statusObj["Enabled"].(bool); !ok || enabled {
		t.Fatalf("expected Enabled=false without GOBY_METADATA_DIR, got %+v", statusObj)
	}

	disabledSync := f.request(t, http.MethodPost, "/admin/v1/detached-metadata/sync/preview",
		map[string]any{"Direction": "import"}, http.Header{"X-CSRF-Token": {csrf}}, cookie)
	expectStatus(t, disabledSync, http.StatusServiceUnavailable)

	disabledExport := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/backup/export", nil, nil, cookie)
	expectStatus(t, disabledExport, http.StatusServiceUnavailable)

	// Unauthenticated request must return 401.
	unauth := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil)
	expectStatus(t, unauth, http.StatusUnauthorized)

	// Missing CSRF on POST must return 403.
	noCSRF := f.request(t, http.MethodPost, "/admin/v1/detached-metadata/sync/preview",
		map[string]any{"Direction": "import"}, nil, cookie)
	expectStatus(t, noCSRF, http.StatusForbidden)

	// 2. Replace catalog with one configured with MediaRoots + GOBY_METADATA_DIR.
	closeFixtureCatalogForReplacement(t, f)

	mediaRoot := t.TempDir()
	moviesDir := filepath.Join(mediaRoot, "movies")
	movieFolder := filepath.Join(moviesDir, "HTTPTest (2026)")
	if err := os.MkdirAll(movieFolder, 0o755); err != nil {
		t.Fatal(err)
	}
	writeAPIMediaFile(t, mediaRoot, "movies/HTTPTest (2026)/HTTPTest (2026).mp4")
	if err := os.WriteFile(filepath.Join(movieFolder, "poster.jpg"), testDetachedJPEGBytes(t), 0o644); err != nil {
		t.Fatal(err)
	}
	metaDir := filepath.Join(t.TempDir(), "detached-meta")

	catalog, err := library.New(f.pool, apiMediaProber{}, []string{mediaRoot}, library.WithMetadataDir(metaDir))
	if err != nil {
		t.Fatalf("create catalog with MetadataDir: %v", err)
	}
	installFixtureCatalog(t, f, catalog)
	f.cfg.MediaRoots, f.app.cfg.MediaRoots = []string{mediaRoot}, []string{mediaRoot}
	f.cfg.MetadataDir, f.app.cfg.MetadataDir = metaDir, metaDir
	f.handler = f.app.Handler()

	// Create and scan a library so artwork is indexed and mirrored.
	createLib := f.request(t, http.MethodPost, "/admin/v1/libraries", map[string]any{
		"Name": "HTTP Detached Movies", "CollectionType": "movies", "Paths": []string{moviesDir}, "Scan": true,
	}, http.Header{"X-CSRF-Token": {csrf}}, cookie)
	expectStatus(t, createLib, http.StatusCreated)
	createBody := jsonObject(t, createLib)
	libID := stringValue(t, objectValue(t, createBody, "Library"), "Id")
	jobID := stringValue(t, objectValue(t, createBody, "Job"), "Id")
	waitAdminScanHTTPJob(t, f, cookie, libID, jobID, false)

	// Enabled status returns 200 OK with Enabled=true and >= 1 mirrored artwork file.
	enabledResp := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/status", nil, nil, cookie)
	expectStatus(t, enabledResp, http.StatusOK)
	enabledObj := objectValue(t, jsonObject(t, enabledResp), "Status")
	if enabled, ok := enabledObj["Enabled"].(bool); !ok || !enabled {
		t.Fatalf("expected Enabled=true, got %+v", enabledObj)
	}
	if totalFiles, ok := enabledObj["TotalFiles"].(float64); !ok || totalFiles < 1 {
		t.Fatalf("expected >= 1 mirrored file in status, got %+v", enabledObj)
	}

	// Sync preview with invalid direction returns 400.
	badDir := f.request(t, http.MethodPost, "/admin/v1/detached-metadata/sync/preview",
		map[string]any{"Direction": "sideways"}, http.Header{"X-CSRF-Token": {csrf}}, cookie)
	expectStatus(t, badDir, http.StatusBadRequest)

	// Valid sync preview & apply return 200 OK.
	previewResp := f.request(t, http.MethodPost, "/admin/v1/detached-metadata/sync/preview",
		map[string]any{"Direction": "import"}, http.Header{"X-CSRF-Token": {csrf}}, cookie)
	expectStatus(t, previewResp, http.StatusOK)
	previewReport := objectValue(t, jsonObject(t, previewResp), "Report")
	if stringValue(t, previewReport, "Direction") != "import" {
		t.Fatalf("unexpected sync preview report: %+v", previewReport)
	}

	applyResp := f.request(t, http.MethodPost, "/admin/v1/detached-metadata/sync",
		map[string]any{"Direction": "import"}, http.Header{"X-CSRF-Token": {csrf}}, cookie)
	expectStatus(t, applyResp, http.StatusOK)

	// HEAD export validates readiness & Content-Disposition attachment header.
	headExport := f.request(t, http.MethodHead, "/admin/v1/detached-metadata/backup/export", nil, nil, cookie)
	expectStatus(t, headExport, http.StatusOK)
	if !strings.HasPrefix(headExport.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("missing attachment Content-Disposition on HEAD export: %q", headExport.Header().Get("Content-Disposition"))
	}

	// GET export returns a valid gzip tar archive.
	getExport := f.request(t, http.MethodGet, "/admin/v1/detached-metadata/backup/export", nil, nil, cookie)
	expectStatus(t, getExport, http.StatusOK)
	archiveBytes := getExport.Body.Bytes()
	if len(archiveBytes) < 20 {
		t.Fatalf("exported archive unexpectedly small: %d bytes", len(archiveBytes))
	}

	// Wipe artwork under metaDir and restore via HTTP import endpoint.
	if err := os.RemoveAll(filepath.Join(metaDir, "artwork")); err != nil {
		t.Fatal(err)
	}

	importReq := httptest.NewRequest(http.MethodPost, "/admin/v1/detached-metadata/backup/import?ConflictPolicy=skip", bytes.NewReader(archiveBytes)).WithContext(f.ctx)
	importReq.Header.Set("Content-Type", "application/gzip")
	importReq.Header.Set("X-CSRF-Token", csrf)
	importReq.Header.Set("Origin", f.cfg.PublicURL)
	importReq.AddCookie(cookie)
	importRec := httptest.NewRecorder()
	f.handler.ServeHTTP(importRec, importReq)
	expectStatus(t, importRec, http.StatusOK)
	restoreReport := objectValue(t, jsonObject(t, importRec), "Report")
	if stringValue(t, restoreReport, "ConflictPolicy") != "skip" {
		t.Fatalf("unexpected restore report: %+v", restoreReport)
	}
	if restoredFiles, ok := restoreReport["RestoredFiles"].(float64); !ok || restoredFiles < 1 {
		t.Fatalf("expected RestoredFiles >= 1 after wipe + HTTP restore, got %+v", restoreReport)
	}

	// POST import with invalid conflict policy returns 400.
	badPolicyReq := httptest.NewRequest(http.MethodPost, "/admin/v1/detached-metadata/backup/import?ConflictPolicy=destroy", bytes.NewReader(archiveBytes)).WithContext(f.ctx)
	badPolicyReq.Header.Set("Content-Type", "application/gzip")
	badPolicyReq.Header.Set("X-CSRF-Token", csrf)
	badPolicyReq.Header.Set("Origin", f.cfg.PublicURL)
	badPolicyReq.AddCookie(cookie)
	badPolicyRec := httptest.NewRecorder()
	f.handler.ServeHTTP(badPolicyRec, badPolicyReq)
	expectStatus(t, badPolicyRec, http.StatusBadRequest)

	// POST import with corrupt archive returns 400 invalid_archive.
	corruptReq := httptest.NewRequest(http.MethodPost, "/admin/v1/detached-metadata/backup/import?ConflictPolicy=skip", strings.NewReader("not-a-valid-gzip-archive")).WithContext(f.ctx)
	corruptReq.Header.Set("Content-Type", "application/octet-stream")
	corruptReq.Header.Set("X-CSRF-Token", csrf)
	corruptReq.Header.Set("Origin", f.cfg.PublicURL)
	corruptReq.AddCookie(cookie)
	corruptRec := httptest.NewRecorder()
	f.handler.ServeHTTP(corruptRec, corruptReq)
	expectStatus(t, corruptRec, http.StatusBadRequest)
	errObj := objectValue(t, jsonObject(t, corruptRec), "Error")
	if stringValue(t, errObj, "Code") != "invalid_archive" {
		t.Fatalf("expected invalid_archive error code, got %+v", errObj)
	}
}
