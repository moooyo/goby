package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedTestUIDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	files := map[string]string{
		"player/index.html":          "<!doctype html><html><body>player-spa</body></html>",
		"player/manifest.json":       `{"name":"Goby Player"}`,
		"player/assets/app-123.js":   "console.log('player');",
		"player/assets/jassub.wasm":  "\x00asm\x01\x00\x00\x00",
		"admin/index.html":           "<!doctype html><html><body>admin-spa</body></html>",
		"admin/assets/admin-456.js":  "console.log('admin');",
		"admin/assets/admin-456.css": "body{color:#fff}",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	return dir
}

func assertSecurityHeaders(t *testing.T, hdr http.Header) {
	t.Helper()
	if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := hdr.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := hdr.Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	csp := hdr.Get("Content-Security-Policy")
	for _, directive := range []string{
		"default-src 'self'",
		"img-src 'self' data: blob:",
		"media-src 'self' blob:",
		"connect-src 'self' ws: wss:",
		"style-src 'self' 'unsafe-inline'",
		"script-src 'self' 'wasm-unsafe-eval'",
		"worker-src 'self' blob:",
		"frame-ancestors 'none'",
	} {
		if !strings.Contains(csp, directive) {
			t.Errorf("Content-Security-Policy %q missing directive %q", csp, directive)
		}
	}
}

func TestNewHandlerDisabledAndMissing(t *testing.T) {
	dir := seedTestUIDir(t)
	if h, ok := NewHandler(Config{Enabled: false, Dir: dir}); ok || h != nil {
		t.Fatalf("disabled NewHandler = (%v, %v), want (nil, false)", h, ok)
	}
	emptyDir := t.TempDir()
	if h, ok := NewHandler(Config{Enabled: true, Dir: emptyDir}); ok || h != nil {
		t.Fatalf("empty dir NewHandler = (%v, %v), want (nil, false)", h, ok)
	}
}

func TestPlayerAndAdminSPARoutingAndHeaders(t *testing.T) {
	dir := seedTestUIDir(t)
	h, ok := NewHandler(Config{Enabled: true, Dir: dir})
	if !ok || h == nil {
		t.Fatal("expected NewHandler to load disk UI assets")
	}

	t.Run("player_root_and_spa_fallback", func(t *testing.T) {
		for _, p := range []string{"/", "/index.html", "/library/42", "/play/99"} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", p, rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "player-spa") {
				t.Fatalf("GET %s body = %q, want player-spa", p, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != cacheNoCache {
				t.Fatalf("GET %s Cache-Control = %q, want %q", p, got, cacheNoCache)
			}
			assertSecurityHeaders(t, rec.Header())
		}
	})

	t.Run("player_assets_immutable_and_404_on_missing", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "console.log('player')") {
			t.Fatalf("GET /assets/app-123.js status=%d body=%q", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != cacheImmutable {
			t.Fatalf("Cache-Control = %q, want %q", got, cacheImmutable)
		}
		assertSecurityHeaders(t, rec.Header())

		reqWasm := httptest.NewRequest(http.MethodGet, "/assets/jassub.wasm", nil)
		recWasm := httptest.NewRecorder()
		h.ServeHTTP(recWasm, reqWasm)
		if recWasm.Code != http.StatusOK || recWasm.Header().Get("Content-Type") != "application/wasm" {
			t.Fatalf("GET /assets/jassub.wasm status=%d content-type=%q", recWasm.Code, recWasm.Header().Get("Content-Type"))
		}

		reqMissing := httptest.NewRequest(http.MethodGet, "/assets/does-not-exist.js", nil)
		recMissing := httptest.NewRecorder()
		h.ServeHTTP(recMissing, reqMissing)
		if recMissing.Code != http.StatusNotFound {
			t.Fatalf("GET missing asset status = %d, want 404 (must not SPA fallback)", recMissing.Code)
		}
	})

	t.Run("admin_redirect_assets_and_spa_fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin?tab=jobs", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/admin/?tab=jobs" {
			t.Fatalf("GET /admin status=%d Location=%q, want 301 /admin/?tab=jobs", rec.Code, rec.Header().Get("Location"))
		}
		assertSecurityHeaders(t, rec.Header())

		for _, p := range []string{"/admin/", "/admin/index.html", "/admin/libraries", "/admin/workers/1"} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "admin-spa") {
				t.Fatalf("GET %s status=%d body=%q", p, rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Cache-Control"); got != cacheNoCache {
				t.Fatalf("GET %s Cache-Control = %q, want %q", p, got, cacheNoCache)
			}
			assertSecurityHeaders(t, rec.Header())
		}

		reqAsset := httptest.NewRequest(http.MethodGet, "/admin/assets/admin-456.js", nil)
		recAsset := httptest.NewRecorder()
		h.ServeHTTP(recAsset, reqAsset)
		if recAsset.Code != http.StatusOK || !strings.Contains(recAsset.Body.String(), "console.log('admin')") {
			t.Fatalf("GET /admin/assets/admin-456.js status=%d body=%q", recAsset.Code, recAsset.Body.String())
		}
		if got := recAsset.Header().Get("Cache-Control"); got != cacheImmutable {
			t.Fatalf("Cache-Control = %q, want %q", got, cacheImmutable)
		}
		assertSecurityHeaders(t, recAsset.Header())

		reqMissing := httptest.NewRequest(http.MethodGet, "/admin/assets/missing.css", nil)
		recMissing := httptest.NewRecorder()
		h.ServeHTTP(recMissing, reqMissing)
		if recMissing.Code != http.StatusNotFound {
			t.Fatalf("GET missing admin asset status = %d, want 404", recMissing.Code)
		}
	})

	t.Run("never_shadows_reserved_api_and_compat_paths", func(t *testing.T) {
		reserved := []string{
			"/api/v1/auth/login",
			"/api/v1/items/1",
			"/admin/v1",
			"/admin/v1/health",
			"/admin/v1/libraries",
			"/media/v1/assets/1/direct",
			"/emby/System/Info/Public",
			"/healthz",
			"/embywebsocket",
			"/socket",
			"/internal/v1/segments/1/1/p/v/0",
		}
		for _, p := range reserved {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("GET reserved path %s status = %d, want 404 (must not shadow API)", p, rec.Code)
			}
		}
	})

	t.Run("path_traversal_rejected", func(t *testing.T) {
		outsideFile := filepath.Join(filepath.Dir(dir), "secret.txt")
		_ = os.WriteFile(outsideFile, []byte("top-secret"), 0o600)
		defer func() { _ = os.Remove(outsideFile) }()

		badPaths := []string{
			"/../../etc/passwd",
			"/assets/../../secret.txt",
			"/admin/../../etc/passwd",
			"/admin/assets/../../../etc/passwd",
			"/assets/..\\secret.txt",
		}
		for _, p := range badPaths {
			req := httptest.NewRequest(http.MethodGet, "http://example.test/", nil)
			req.URL.Path = p
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET traversal %q status = %d, want 400", p, rec.Code)
			}
			if strings.Contains(rec.Body.String(), "top-secret") || strings.Contains(rec.Body.String(), "player-spa") {
				t.Fatalf("GET traversal %q leaked unexpected body %q", p, rec.Body.String())
			}
			assertSecurityHeaders(t, rec.Header())
		}

		// Encoded traversal in RawPath is also rejected.
		reqEnc := httptest.NewRequest(http.MethodGet, "http://example.test/assets/ok", nil)
		reqEnc.URL.RawPath = "/assets/%2e%2e/secret.txt"
		recEnc := httptest.NewRecorder()
		h.ServeHTTP(recEnc, reqEnc)
		if recEnc.Code != http.StatusBadRequest {
			t.Fatalf("GET encoded traversal status = %d, want 400", recEnc.Code)
		}
	})

	t.Run("non_get_head_rejected", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST / status = %d, want 405", rec.Code)
		}
		if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
			t.Fatalf("Allow = %q, want GET, HEAD", got)
		}
	})
}
