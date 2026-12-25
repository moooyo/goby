package webui

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func seedTestUIDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	files := map[string]string{
		"player/index.html":          "<!doctype html><html><body>player-spa</body></html>",
		"player/manifest.json":       `{"name":"Goby Player"}`,
		"player/assets/app-123.js":   "console.log('player');",
		"player/assets/jassub.wasm":  "\x00asm\x01\x00\x00\x00" + strings.Repeat("A", 512),
		"player/assets/icon.svg":     `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"player/assets/font.woff2":   "wOF2binaryfontdata",
		"player/assets/poster.png":   "\x89PNG\r\n\x1a\nbinarypng",
		"player/assets/thumb.jpg":    "\xff\xd8\xffbinaryjpg",
		"player/assets/cover.webp":   "RIFFxxxxWEBPbinary",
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

func assertSecurityHeaders(t *testing.T, hdr http.Header, allowDanmaku bool) {
	t.Helper()
	if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := hdr.Get("Referrer-Policy"); got != "no-referrer" {
		t.Errorf("Referrer-Policy = %q, want no-referrer", got)
	}
	if got := hdr.Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("X-Frame-Options = %q, want DENY", got)
	}
	wantConnectSrc := "connect-src 'self'"
	if allowDanmaku {
		wantConnectSrc += " https://ddplay-api.7o7o.cc"
	}
	wantCSP := strings.Join([]string{
		"default-src 'self'",
		"img-src 'self' data: blob:",
		"media-src 'self' blob:",
		wantConnectSrc,
		"style-src 'self' 'unsafe-inline'",
		"script-src 'self' 'wasm-unsafe-eval'",
		"worker-src 'self' blob:",
		"frame-ancestors 'none'",
		"base-uri 'none'",
		"object-src 'none'",
		"form-action 'self'",
	}, "; ")
	if got := hdr.Values("Content-Security-Policy"); len(got) != 1 || got[0] != wantCSP {
		t.Errorf("Content-Security-Policy = %q, want exactly %q", got, wantCSP)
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
			assertSecurityHeaders(t, rec.Result().Header, true)
		}
	})

	t.Run("player_index_head", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD / status = %d, want 200", rec.Code)
		}
		assertSecurityHeaders(t, rec.Result().Header, true)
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
		assertSecurityHeaders(t, rec.Result().Header, false)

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
		assertSecurityHeaders(t, recMissing.Result().Header, false)
	})

	t.Run("admin_redirect_assets_and_spa_fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin?tab=jobs", nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/admin/?tab=jobs" {
			t.Fatalf("GET /admin status=%d Location=%q, want 301 /admin/?tab=jobs", rec.Code, rec.Header().Get("Location"))
		}
		assertSecurityHeaders(t, rec.Result().Header, false)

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
			assertSecurityHeaders(t, rec.Result().Header, false)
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
		assertSecurityHeaders(t, recAsset.Result().Header, false)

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
			assertSecurityHeaders(t, rec.Result().Header, false)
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
			assertSecurityHeaders(t, rec.Result().Header, false)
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
		assertSecurityHeaders(t, rec.Result().Header, false)
	})
}

func gunzipBytes(t *testing.T, raw []byte) string {
	t.Helper()
	gr, err := gzip.NewReader(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gr.Close() }()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return string(out)
}

func TestGzipCompressionAndCaching(t *testing.T) {
	dir := seedTestUIDir(t)
	h, ok := NewHandler(Config{Enabled: true, Dir: dir})
	if !ok || h == nil {
		t.Fatal("expected NewHandler to load disk UI assets")
	}

	t.Run("compresses_text_and_wasm_assets_with_vary_and_immutable_cache", func(t *testing.T) {
		cases := []struct {
			path      string
			wantBody  string
			wantCache string
			wantType  string
		}{
			{"/", "player-spa", cacheNoCache, "text/html; charset=utf-8"},
			{"/manifest.json", `"Goby Player"`, cacheNoCache, "application/json; charset=utf-8"},
			{"/assets/app-123.js", "console.log('player');", cacheImmutable, "text/javascript; charset=utf-8"},
			{"/assets/jassub.wasm", "\x00asm\x01\x00\x00\x00", cacheImmutable, "application/wasm"},
			{"/assets/icon.svg", "<svg", cacheImmutable, "image/svg+xml"},
			{"/admin/assets/admin-456.css", "body{color:#fff}", cacheImmutable, "text/css; charset=utf-8"},
		}
		for _, tc := range cases {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Header.Set("Accept-Encoding", "br, gzip, deflate")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", tc.path, rec.Code)
			}
			if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("GET %s Content-Encoding = %q, want gzip", tc.path, got)
			}
			if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
				t.Fatalf("GET %s Vary = %q, want Accept-Encoding", tc.path, got)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCache {
				t.Fatalf("GET %s Cache-Control = %q, want %q", tc.path, got, tc.wantCache)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantType {
				t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, got, tc.wantType)
			}
			assertSecurityHeaders(t, rec.Result().Header, tc.path == "/")
			body := gunzipBytes(t, rec.Body.Bytes())
			if !strings.Contains(body, tc.wantBody) {
				t.Fatalf("GET %s gunzipped body = %q, want substring %q", tc.path, body, tc.wantBody)
			}
		}
	})

	t.Run("skips_already_compressed_binary_formats", func(t *testing.T) {
		for _, p := range []string{
			"/assets/font.woff2",
			"/assets/poster.png",
			"/assets/thumb.jpg",
			"/assets/cover.webp",
		} {
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s status = %d, want 200", p, rec.Code)
			}
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("GET %s Content-Encoding = %q, want empty", p, got)
			}
			if got := rec.Header().Get("Cache-Control"); got != cacheImmutable {
				t.Fatalf("GET %s Cache-Control = %q, want %q", p, got, cacheImmutable)
			}
		}
	})

	t.Run("respects_q0_and_head_requests", func(t *testing.T) {
		reqQ0 := httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
		reqQ0.Header.Set("Accept-Encoding", "gzip;q=0")
		recQ0 := httptest.NewRecorder()
		h.ServeHTTP(recQ0, reqQ0)
		if recQ0.Code != http.StatusOK {
			t.Fatalf("GET q=0 status = %d, want 200", recQ0.Code)
		}
		if got := recQ0.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("GET q=0 Content-Encoding = %q, want empty", got)
		}
		if got := recQ0.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Fatalf("GET q=0 Vary = %q, want Accept-Encoding", got)
		}
		if recQ0.Body.String() != "console.log('player');" {
			t.Fatalf("GET q=0 body = %q", recQ0.Body.String())
		}

		reqHead := httptest.NewRequest(http.MethodHead, "/assets/app-123.js", nil)
		reqHead.Header.Set("Accept-Encoding", "gzip")
		recHead := httptest.NewRecorder()
		h.ServeHTTP(recHead, reqHead)
		if recHead.Code != http.StatusOK {
			t.Fatalf("HEAD status = %d, want 200", recHead.Code)
		}
		if recHead.Body.Len() != 0 {
			t.Fatalf("HEAD body len = %d, want 0", recHead.Body.Len())
		}
		if got := recHead.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("HEAD Content-Encoding = %q, want gzip", got)
		}
		if got := recHead.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Fatalf("HEAD Vary = %q, want Accept-Encoding", got)
		}
	})

	t.Run("zero_byte_compressible_file_and_empty_gzip_defense_in_depth", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(dir, "player", "assets", "empty.js"), nil, 0o600); err != nil {
			t.Fatalf("write empty.js: %v", err)
		}
		req := httptest.NewRequest(http.MethodGet, "/assets/empty.js", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET empty.js status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("GET empty.js Content-Encoding = %q, want empty (0-byte file must skip gzip)", got)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("GET empty.js body len = %d, want 0", rec.Body.Len())
		}
		if got := rec.Header().Get("Vary"); !strings.Contains(got, "Accept-Encoding") {
			t.Fatalf("GET empty.js Vary = %q, want Accept-Encoding", got)
		}

		// Defense-in-depth: gzipResponseWriter.Close() after WriteHeader(200) with zero Write calls
		// must emit a valid empty gzip stream rather than a truncated 0-byte gzip response.
		recRaw := httptest.NewRecorder()
		gzw := &gzipResponseWriter{ResponseWriter: recRaw}
		gzw.WriteHeader(http.StatusOK)
		gzw.Close()
		if got := recRaw.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("raw gzw Content-Encoding = %q, want gzip", got)
		}
		if got := gunzipBytes(t, recRaw.Body.Bytes()); got != "" {
			t.Fatalf("raw empty gzip decoded = %q, want empty string", got)
		}
	})

	t.Run("multi_header_accept_encoding", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/assets/app-123.js", nil)
		req.Header.Add("Accept-Encoding", "br")
		req.Header.Add("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET multi-header status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("GET multi-header Content-Encoding = %q, want gzip", got)
		}
		if body := gunzipBytes(t, rec.Body.Bytes()); body != "console.log('player');" {
			t.Fatalf("GET multi-header body = %q, want player js", body)
		}
	})
}

func TestImmutableEmbeddedETag304AndPrecompressedGzip(t *testing.T) {
	wasmPayload := "\x00asm\x01\x00\x00\x00" + strings.Repeat("WASM_DATA_", 128)
	mfs := fstest.MapFS{
		"player/index.html":        &fstest.MapFile{Data: []byte("<!doctype html><html>player</html>")},
		"player/assets/audio.wasm": &fstest.MapFile{Data: []byte(wasmPayload)},
		"admin/index.html":         &fstest.MapFile{Data: []byte("<!doctype html><html>admin</html>")},
	}
	h, ok := newHandlerFromFS(mfs, true)
	if !ok || h == nil {
		t.Fatal("expected newHandlerFromFS(immutable=true) to succeed")
	}

	// First GET / returns 200, ETag, and precompressed gzip body.
	req1 := httptest.NewRequest(http.MethodGet, "/", nil)
	req1.Header.Set("Accept-Encoding", "gzip")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", rec1.Code)
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET / missing ETag for immutable embedded index.html")
	}
	if got := rec1.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("GET / Content-Encoding = %q, want gzip", got)
	}
	if rec1.Header().Get("Content-Length") == "" {
		t.Fatal("GET / expected exact Content-Length for precompressed gzip")
	}
	if body := gunzipBytes(t, rec1.Body.Bytes()); body != "<!doctype html><html>player</html>" {
		t.Fatalf("GET / decoded body = %q", body)
	}

	// Conditional GET with matching If-None-Match returns 304 Not Modified with empty body.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.Header.Set("Accept-Encoding", "gzip")
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("conditional GET / status = %d, want 304", rec2.Code)
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("conditional GET / body len = %d, want 0", rec2.Body.Len())
	}
	assertSecurityHeaders(t, rec2.Result().Header, true)

	// Precompressed WASM asset decodes identically.
	reqWasm := httptest.NewRequest(http.MethodGet, "/assets/audio.wasm", nil)
	reqWasm.Header.Set("Accept-Encoding", "gzip")
	recWasm := httptest.NewRecorder()
	h.ServeHTTP(recWasm, reqWasm)
	if recWasm.Code != http.StatusOK || recWasm.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("GET wasm status=%d enc=%q", recWasm.Code, recWasm.Header().Get("Content-Encoding"))
	}
	if body := gunzipBytes(t, recWasm.Body.Bytes()); body != wasmPayload {
		t.Fatalf("GET wasm decoded mismatch len=%d want=%d", len(body), len(wasmPayload))
	}
}

func gzipFixtureBytes(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		t.Fatalf("gzip.NewWriterLevel: %v", err)
	}
	if _, err := gw.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestUnifiedMultiEntryLayoutAndPrecompressedGzSiblings(t *testing.T) {
	playerHTML := []byte("<!doctype html><html><body>unified-player</body></html>")
	adminHTML := []byte("<!doctype html><html><body>unified-admin</body></html>")
	sharedVendorJS := []byte("export const reactVendor = true;" + strings.Repeat(" ", 64))
	wasmPayload := []byte("\x00asm\x01\x00\x00\x00" + strings.Repeat("B", 256))
	// Use a distinct marker gzip payload for sharedVendorJS.gz so we can prove
	// buildSPAAssets served the build-time .gz bytes verbatim without re-compressing.
	precompressedVendorGZ := gzipFixtureBytes(t, []byte("precompressed-vendor-marker"))
	precompressedAdminGZ := gzipFixtureBytes(t, adminHTML)
	precompressedWasmGZ := gzipFixtureBytes(t, wasmPayload)

	mfs := fstest.MapFS{
		"index.html":                  &fstest.MapFile{Data: playerHTML},
		"index.html.gz":               &fstest.MapFile{Data: gzipFixtureBytes(t, playerHTML)},
		"admin/index.html":            &fstest.MapFile{Data: adminHTML},
		"admin/index.html.gz":         &fstest.MapFile{Data: precompressedAdminGZ},
		"assets/react-vendor-1.js":    &fstest.MapFile{Data: sharedVendorJS},
		"assets/react-vendor-1.js.gz": &fstest.MapFile{Data: precompressedVendorGZ},
		"assets/jassub.wasm":          &fstest.MapFile{Data: wasmPayload},
		"assets/jassub.wasm.gz":       &fstest.MapFile{Data: precompressedWasmGZ},
		"assets/fallback.css":         &fstest.MapFile{Data: []byte("body{margin:0}")},
	}

	h, ok := newHandlerFromFS(mfs, true)
	if !ok || h == nil {
		t.Fatal("expected unified newHandlerFromFS(immutable=true) to succeed")
	}

	// Verify buildSPAAssets loaded .gz siblings directly and skipped .gz as standalone routes.
	if !bytes.Equal(h.player.cached["assets/react-vendor-1.js"].gz, precompressedVendorGZ) {
		t.Fatal("expected assets/react-vendor-1.js to use precompressed .gz sibling verbatim")
	}
	if got := gunzipBytes(t, h.player.cached["assets/fallback.css"].gz); got != "body{margin:0}" {
		t.Fatalf("expected assets/fallback.css without .gz sibling to fall back to runtime gzip, decoded %q", got)
	}
	if _, leaked := h.player.cached["assets/react-vendor-1.js.gz"]; leaked {
		t.Fatal("expected .gz sibling not to be registered as standalone asset")
	}
	if _, leaked := h.player.cached["admin/index.html"]; leaked {
		t.Fatal("expected player SPA cache to skip admin/ subtree in unified layout")
	}
	if !bytes.Equal(h.admin.cached["index.html"].gz, precompressedAdminGZ) {
		t.Fatal("expected admin/index.html to use precompressed .gz sibling verbatim")
	}

	// Player root & SPA fallback.
	for _, p := range []string{"/", "/library/7"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("GET %s status=%d enc=%q", p, rec.Code, rec.Header().Get("Content-Encoding"))
		}
		if got := gunzipBytes(t, rec.Body.Bytes()); got != string(playerHTML) {
			t.Fatalf("GET %s body=%q, want unified player", p, got)
		}
		assertSecurityHeaders(t, rec.Result().Header, true)
	}

	// Admin root & SPA fallback.
	for _, p := range []string{"/admin/", "/admin/libraries"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("GET %s status=%d enc=%q", p, rec.Code, rec.Header().Get("Content-Encoding"))
		}
		if got := gunzipBytes(t, rec.Body.Bytes()); got != string(adminHTML) {
			t.Fatalf("GET %s body=%q, want unified admin", p, got)
		}
	}

	// Shared /assets/ serves verbatim build-time .gz bytes when gzip accepted.
	reqVendor := httptest.NewRequest(http.MethodGet, "/assets/react-vendor-1.js", nil)
	reqVendor.Header.Set("Accept-Encoding", "gzip")
	recVendor := httptest.NewRecorder()
	h.ServeHTTP(recVendor, reqVendor)
	if recVendor.Code != http.StatusOK || !bytes.Equal(recVendor.Body.Bytes(), precompressedVendorGZ) {
		t.Fatalf("GET shared vendor asset did not serve verbatim precompressed .gz bytes (status=%d)", recVendor.Code)
	}
	if recVendor.Header().Get("Cache-Control") != cacheImmutable {
		t.Fatalf("shared vendor Cache-Control=%q, want %q", recVendor.Header().Get("Cache-Control"), cacheImmutable)
	}
	assertSecurityHeaders(t, recVendor.Result().Header, false)

	// Requesting .gz sibling directly returns 404 (not exposed as standalone route).
	reqGz := httptest.NewRequest(http.MethodGet, "/assets/react-vendor-1.js.gz", nil)
	recGz := httptest.NewRecorder()
	h.ServeHTTP(recGz, reqGz)
	if recGz.Code != http.StatusNotFound {
		t.Fatalf("GET .gz sibling status=%d, want 404", recGz.Code)
	}

	// Disk mode (immutable=false) also supports unified layout and serves .gz sibling directly.
	diskDir := t.TempDir()
	writeFile := func(rel string, data []byte) {
		full := filepath.Join(diskDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	for rel, mf := range mfs {
		if !strings.HasSuffix(rel, ".gz") {
			writeFile(rel, mf.Data)
		}
	}
	for rel, mf := range mfs {
		if strings.HasSuffix(rel, ".gz") {
			writeFile(rel, mf.Data)
		}
	}
	dh, ok := NewHandler(Config{Enabled: true, Dir: diskDir})
	if !ok || dh == nil {
		t.Fatal("expected disk unified NewHandler to succeed")
	}
	reqDisk := httptest.NewRequest(http.MethodGet, "/assets/react-vendor-1.js", nil)
	reqDisk.Header.Set("Accept-Encoding", "gzip")
	recDisk := httptest.NewRecorder()
	dh.ServeHTTP(recDisk, reqDisk)
	if recDisk.Code != http.StatusOK || recDisk.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(recDisk.Body.Bytes(), precompressedVendorGZ) {
		t.Fatalf("disk GET shared vendor status=%d enc=%q bodyMatch=%v", recDisk.Code, recDisk.Header().Get("Content-Encoding"), bytes.Equal(recDisk.Body.Bytes(), precompressedVendorGZ))
	}
	reqDiskGz := httptest.NewRequest(http.MethodGet, "/assets/react-vendor-1.js.gz", nil)
	recDiskGz := httptest.NewRecorder()
	dh.ServeHTTP(recDiskGz, reqDiskGz)
	if recDiskGz.Code != http.StatusNotFound {
		t.Fatalf("disk GET .gz sibling status=%d, want 404", recDiskGz.Code)
	}
}

func TestUncleanReservedPathsCannotBypassWebUIGuard(t *testing.T) {
	dir := seedTestUIDir(t)
	h, ok := NewHandler(Config{Enabled: true, Dir: dir})
	if !ok || h == nil {
		t.Fatal("expected NewHandler to load disk UI assets")
	}
	for _, p := range []string{
		"//api/v1/auth/me",
		"/./api/v1/home",
		"//admin/v1/users",
		"/admin//v1/metrics",
		"//media/v1/assets/1/direct",
		"//emby/System/Info",
		"//healthz",
		"//embywebsocket",
		"//socket",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %q status = %d, want 404 (body=%q)", p, rec.Code, rec.Body.String())
		}
	}
}

func TestEmbeddedHeapDeduplicationLazyGunzipAndHeadGzipParity(t *testing.T) {
	jsRaw := []byte("export const payload = '" + strings.Repeat("hello-goby-", 128) + "';")
	jsGz := gzipFixtureBytes(t, jsRaw)
	fontRaw := []byte("wOF2-uncompressed-binary-font")

	mfs := fstest.MapFS{
		"index.html":            &fstest.MapFile{Data: []byte("<!doctype html><html>player</html>")},
		"assets/bundle.js":      &fstest.MapFile{Data: jsRaw},
		"assets/bundle.js.gz":   &fstest.MapFile{Data: jsGz},
		"assets/font.woff2":     &fstest.MapFile{Data: fontRaw},
		"admin/index.html":      &fstest.MapFile{Data: []byte("<!doctype html><html>admin</html>")},
	}
	h, ok := newHandlerFromFS(mfs, true)
	if !ok || h == nil {
		t.Fatal("expected newHandlerFromFS(immutable=true) to succeed")
	}

	// Verify memory deduplication: compressible asset retains ONLY gz (raw == nil),
	// while non-compressible binary asset retains ONLY raw (gz == nil).
	jsEntry := h.player.cached["assets/bundle.js"]
	if jsEntry == nil || len(jsEntry.gz) == 0 || jsEntry.raw != nil {
		t.Fatalf("expected assets/bundle.js to store only gz bytes (raw=nil), got rawLen=%d gzLen=%d", len(jsEntry.raw), len(jsEntry.gz))
	}
	fontEntry := h.player.cached["assets/font.woff2"]
	if fontEntry == nil || len(fontEntry.raw) == 0 || fontEntry.gz != nil {
		t.Fatalf("expected assets/font.woff2 to store only raw bytes (gz=nil), got rawLen=%d gzLen=%d", len(fontEntry.raw), len(fontEntry.gz))
	}

	// Rare non-gzip client receives exact lazily-decompressed bytes!
	reqNoGz := httptest.NewRequest(http.MethodGet, "/assets/bundle.js", nil)
	recNoGz := httptest.NewRecorder()
	h.ServeHTTP(recNoGz, reqNoGz)
	if recNoGz.Code != http.StatusOK {
		t.Fatalf("non-gzip GET status = %d, want 200", recNoGz.Code)
	}
	if got := recNoGz.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("non-gzip GET Content-Encoding = %q, want empty", got)
	}
	if !bytes.Equal(recNoGz.Body.Bytes(), jsRaw) {
		t.Fatalf("non-gzip GET body mismatch: got %d bytes, want %d bytes", recNoGz.Body.Len(), len(jsRaw))
	}

	// Embedded HEAD with Accept-Encoding: gzip matches GET Content-Encoding, Content-Length, and ETag!
	reqGetGz := httptest.NewRequest(http.MethodGet, "/assets/bundle.js", nil)
	reqGetGz.Header.Set("Accept-Encoding", "gzip")
	recGetGz := httptest.NewRecorder()
	h.ServeHTTP(recGetGz, reqGetGz)

	reqHeadGz := httptest.NewRequest(http.MethodHead, "/assets/bundle.js", nil)
	reqHeadGz.Header.Set("Accept-Encoding", "gzip")
	recHeadGz := httptest.NewRecorder()
	h.ServeHTTP(recHeadGz, reqHeadGz)

	if recHeadGz.Code != http.StatusOK || recHeadGz.Body.Len() != 0 {
		t.Fatalf("embedded HEAD gzip status=%d bodyLen=%d, want 200/0", recHeadGz.Code, recHeadGz.Body.Len())
	}
	if recHeadGz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("embedded HEAD Content-Encoding = %q, want gzip", recHeadGz.Header().Get("Content-Encoding"))
	}
	if recHeadGz.Header().Get("Content-Length") != recGetGz.Header().Get("Content-Length") {
		t.Fatalf("embedded HEAD Content-Length=%q != GET %q", recHeadGz.Header().Get("Content-Length"), recGetGz.Header().Get("Content-Length"))
	}
	if recHeadGz.Header().Get("ETag") != recGetGz.Header().Get("ETag") {
		t.Fatalf("embedded HEAD ETag=%q != GET %q", recHeadGz.Header().Get("ETag"), recGetGz.Header().Get("ETag"))
	}
}

func TestDiskPrecompressedGzipRejectsStaleMtimeEmitsStrongETagAndMatchesHeadParity(t *testing.T) {
	dir := t.TempDir()
	indexPath := filepath.Join(dir, "index.html")
	jsPath := filepath.Join(dir, "assets", "app.js")
	gzPath := jsPath + ".gz"

	if err := os.MkdirAll(filepath.Dir(jsPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(indexPath, []byte("<!doctype html><html>player</html>"), 0o644); err != nil {
		t.Fatalf("write index: %v", err)
	}

	freshJS := []byte("console.log('fresh-v2');" + strings.Repeat(" ", 128))
	staleGZ := gzipFixtureBytes(t, []byte("console.log('stale-v1');"))
	if err := os.WriteFile(jsPath, freshJS, 0o644); err != nil {
		t.Fatalf("write js: %v", err)
	}
	if err := os.WriteFile(gzPath, staleGZ, 0o644); err != nil {
		t.Fatalf("write stale gz: %v", err)
	}

	// Make .gz older than the original file -> servePrecompressedDiskGzip MUST reject it!
	now := time.Now().Truncate(time.Second)
	older := now.Add(-10 * time.Second)
	if err := os.Chtimes(jsPath, now, now); err != nil {
		t.Fatalf("chtimes js: %v", err)
	}
	if err := os.Chtimes(gzPath, older, older); err != nil {
		t.Fatalf("chtimes gz: %v", err)
	}

	h, ok := NewHandler(Config{Enabled: true, Dir: dir})
	if !ok || h == nil {
		t.Fatal("expected disk NewHandler to succeed")
	}

	reqStale := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	reqStale.Header.Set("Accept-Encoding", "gzip")
	recStale := httptest.NewRecorder()
	h.ServeHTTP(recStale, reqStale)
	if recStale.Code != http.StatusOK || recStale.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("stale gz fallback status=%d enc=%q", recStale.Code, recStale.Header().Get("Content-Encoding"))
	}
	if got := gunzipBytes(t, recStale.Body.Bytes()); got != string(freshJS) {
		t.Fatalf("expected stale .gz to be rejected and fresh js compressed, got %q", got)
	}

	// Strong ETag (no W/ prefix) is emitted and supports If-None-Match 304.
	etag := recStale.Header().Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"`) || strings.HasPrefix(etag, "W/") {
		t.Fatalf("disk asset ETag = %q, want strong quoted ETag", etag)
	}
	req304 := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("conditional disk GET status=%d bodyLen=%d, want 304/0", rec304.Code, rec304.Body.Len())
	}

	// Refresh .gz with valid fresh payload and mtime >= orig -> served verbatim on GET and matched on HEAD!
	freshGZ := gzipFixtureBytes(t, freshJS)
	if err := os.WriteFile(gzPath, freshGZ, 0o644); err != nil {
		t.Fatalf("write fresh gz: %v", err)
	}
	newer := now.Add(5 * time.Second)
	if err := os.Chtimes(gzPath, newer, newer); err != nil {
		t.Fatalf("chtimes fresh gz: %v", err)
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/assets/app.js", nil)
	reqGet.Header.Set("Accept-Encoding", "gzip")
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, reqGet)
	if recGet.Code != http.StatusOK || !bytes.Equal(recGet.Body.Bytes(), freshGZ) {
		t.Fatalf("expected fresh .gz to be served verbatim (status=%d)", recGet.Code)
	}

	reqHead := httptest.NewRequest(http.MethodHead, "/assets/app.js", nil)
	reqHead.Header.Set("Accept-Encoding", "gzip")
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("disk precompressed HEAD status=%d bodyLen=%d, want 200/0", recHead.Code, recHead.Body.Len())
	}
	if recHead.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("disk precompressed HEAD Content-Encoding = %q, want gzip", recHead.Header().Get("Content-Encoding"))
	}
	if recHead.Header().Get("Content-Length") != recGet.Header().Get("Content-Length") {
		t.Fatalf("disk precompressed HEAD Content-Length=%q != GET %q", recHead.Header().Get("Content-Length"), recGet.Header().Get("Content-Length"))
	}
	if recHead.Header().Get("ETag") != recGet.Header().Get("ETag") {
		t.Fatalf("disk precompressed HEAD ETag=%q != GET %q", recHead.Header().Get("ETag"), recGet.Header().Get("ETag"))
	}
}
