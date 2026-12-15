package mediaplane

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/storage"
)

type statelessSpyResolver struct {
	backends          map[int64]storage.Backend
	assets            map[int64]AssetMeta
	resolveAssetCalls atomic.Int64
	resolveMetaCalls  atomic.Int64
	backendLibCalls   atomic.Int64
}

func (r *statelessSpyResolver) ResolveAsset(_ context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	r.resolveAssetCalls.Add(1)
	meta, ok := r.assets[assetID]
	if !ok {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	b, ok := r.backends[meta.LibraryID]
	if !ok {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return meta, b, nil
}

func (r *statelessSpyResolver) ResolveDirectMeta(_ context.Context, assetID int64) (AssetMeta, error) {
	r.resolveMetaCalls.Add(1)
	meta, ok := r.assets[assetID]
	if !ok {
		return AssetMeta{}, ErrAssetNotFound
	}
	return meta, nil
}

func (r *statelessSpyResolver) BackendForURI(uri string) (storage.Backend, error) {
	if uri == "lib:10" {
		if b, ok := r.backends[10]; ok {
			return b, nil
		}
	}
	return nil, storage.ErrNotFound
}

func (r *statelessSpyResolver) BackendForLibrary(_ context.Context, libraryID int64) (storage.Backend, error) {
	r.backendLibCalls.Add(1)
	b, ok := r.backends[libraryID]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return b, nil
}

type statelessRevocationStub struct {
	revoked atomic.Bool
}

func (s *statelessRevocationStub) IsTicketRevoked(_ ticket.Claims, _ time.Time) bool {
	return s.revoked.Load()
}

func TestStatelessServeOriginal_ZeroResolverLookupsForRangeAndDownload(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 128) // 2048 bytes
	backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Stateless (2026)/film.mp4": payload,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer backend.Close()

	resolver := &statelessSpyResolver{
		backends: map[int64]storage.Backend{10: backend},
		assets: map[int64]AssetMeta{
			42: {
				AssetID:       42,
				LibraryID:     10,
				StorageURI:    "lib:10",
				RelPath:       "Movies/Stateless (2026)/film.mp4",
				FileSize:      int64(len(payload)),
				Container:     "mp4",
				MediaRevision: 3,
			},
		},
	}
	revocations := &statelessRevocationStub{}
	svc, err := NewService(Config{
		Signer:              newTestSigner(t),
		Revocations:         revocations,
		Assets:              resolver,
		MaxDownloadsPerUser: 2,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	h := svc.Handler()
	wantETag := ticket.DirectETag(42, 3, int64(len(payload)))
	claims := ticket.Claims{
		UserID:        7,
		SessionID:     77,
		PlaybackID:    701,
		AssetID:       42,
		LibraryID:     10,
		RelPath:       "Movies/Stateless (2026)/film.mp4",
		FileSize:      int64(len(payload)),
		ETag:          wantETag,
		Container:     "mp4",
		MediaRevision: 3,
		AllowDirect:   true,
		AllowDownload: true,
	}
	tok, prefix, err := svc.MintAssetTicket(claims, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Multiple HTTP Range 206 requests on /direct execute ZERO ResolveAsset / ResolveDirectMeta calls.
	for _, tc := range []struct {
		rng   string
		start int
		end   int
	}{
		{rng: "bytes=0-63", start: 0, end: 64},
		{rng: "bytes=512-1023", start: 512, end: 1024},
		{rng: "bytes=2000-2047", start: 2000, end: 2048},
	} {
		req := httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+tok, nil)
		req.Header.Set("Range", tc.rng)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusPartialContent {
			t.Fatalf("direct %s status = %d, want 206 (body=%s)", tc.rng, rec.Code, rec.Body.String())
		}
		if !bytes.Equal(rec.Body.Bytes(), payload[tc.start:tc.end]) {
			t.Fatalf("direct %s payload mismatch", tc.rng)
		}
		if gotCT := rec.Header().Get("Content-Type"); gotCT != "video/mp4" {
			t.Fatalf("direct Content-Type = %q, want video/mp4", gotCT)
		}
		if gotETag := rec.Header().Get("ETag"); gotETag != wantETag {
			t.Fatalf("direct ETag = %q, want %q", gotETag, wantETag)
		}
		if gotLim := rec.Header().Get(parallelLimitHeader); gotLim != "2" {
			t.Fatalf("direct %s = %q, want 2", parallelLimitHeader, gotLim)
		}
	}

	// 2. Authorized download (full GET + Range 206) executes ZERO ResolveAsset / ResolveDirectMeta calls.
	dlReq := httptest.NewRequest(http.MethodGet, prefix+"download?ticket="+tok, nil)
	dlReq.Header.Set("Range", "bytes=16-47")
	dlRec := httptest.NewRecorder()
	h.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusPartialContent {
		t.Fatalf("download range status = %d, want 206 (body=%s)", dlRec.Code, dlRec.Body.String())
	}
	if !bytes.Equal(dlRec.Body.Bytes(), payload[16:48]) {
		t.Fatalf("download range payload mismatch")
	}
	if cd := dlRec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, `attachment; filename="film.mp4"`) {
		t.Fatalf("download Content-Disposition = %q, want attachment filename=film.mp4", cd)
	}
	if dlRec.Header().Get("X-Content-Type-Options") != "nosniff" || dlRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("missing download security headers: nosniff=%q cc=%q", dlRec.Header().Get("X-Content-Type-Options"), dlRec.Header().Get("Cache-Control"))
	}

	if resolver.resolveAssetCalls.Load() != 0 || resolver.resolveMetaCalls.Load() != 0 {
		t.Fatalf("stateless delivery triggered resolver lookups: ResolveAsset=%d ResolveDirectMeta=%d, want 0/0",
			resolver.resolveAssetCalls.Load(), resolver.resolveMetaCalls.Load())
	}
	if resolver.backendLibCalls.Load() != 4 {
		t.Fatalf("BackendForLibrary calls = %d, want 4", resolver.backendLibCalls.Load())
	}

	// 3. Scope, grant, cross-asset, and revocation checks are still strictly enforced.
	noDirectTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 7, SessionID: 77, AssetID: 42, LibraryID: 10,
		RelPath: "Movies/Stateless (2026)/film.mp4", MediaRevision: 3,
		AllowDirect: false, AllowDownload: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(noDirect): %v", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+noDirectTok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("AllowDirect=false status = %d, want 403", rec.Code)
	}

	noDLTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 7, SessionID: 77, AssetID: 42, LibraryID: 10,
		RelPath: "Movies/Stateless (2026)/film.mp4", MediaRevision: 3,
		AllowDirect: true, AllowDownload: false,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(noDL): %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"download?ticket="+noDLTok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("AllowDownload=false status = %d, want 403", rec.Code)
	}

	// Cross-asset replay on another assetId -> 403.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/43/direct?ticket="+tok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-asset replay status = %d, want 403", rec.Code)
	}

	// Revoked ticket -> 401.
	revocations.revoked.Store(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+tok, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked ticket status = %d, want 401", rec.Code)
	}
	revocations.revoked.Store(false)

	if resolver.resolveAssetCalls.Load() != 0 || resolver.resolveMetaCalls.Load() != 0 {
		t.Fatalf("denied/revoked checks triggered resolver lookups: ResolveAsset=%d ResolveDirectMeta=%d",
			resolver.resolveAssetCalls.Load(), resolver.resolveMetaCalls.Load())
	}

	// 4. Legacy ticket without embedded route claims falls back to ResolveDirectMeta and checks MediaRevision.
	staleLegacyTok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 7, SessionID: 77, AssetID: 42, MediaRevision: 2, AllowDirect: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(legacy): %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+staleLegacyTok, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stale legacy ticket status = %d, want 403", rec.Code)
	}
	if resolver.resolveMetaCalls.Load() != 1 || resolver.resolveAssetCalls.Load() != 0 {
		t.Fatalf("legacy fallback calls: ResolveDirectMeta=%d ResolveAsset=%d, want 1/0",
			resolver.resolveMetaCalls.Load(), resolver.resolveAssetCalls.Load())
	}
}

func TestStatelessServeOriginal_EnforcesPathAndPOSIXConfinement(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secretPath := filepath.Join(outside, "secret.mp4")
	if err := os.WriteFile(secretPath, []byte("top-secret-bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "ok.mp4"), []byte("safe-bytes"), 0o600); err != nil {
		t.Fatalf("WriteFile inside: %v", err)
	}
	if err := os.Symlink(secretPath, filepath.Join(root, "escape.mp4")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	posixBackend, err := storage.NewPOSIXBackend(root)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer posixBackend.Close()

	resolver := &statelessSpyResolver{
		backends: map[int64]storage.Backend{10: posixBackend},
	}
	svc, err := NewService(Config{Signer: newTestSigner(t), Assets: resolver})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()
	h := svc.Handler()

	for _, badRel := range []string{
		"../secret.mp4",
		"/etc/passwd",
		`nested\secret.mp4`,
		"escape.mp4", // symlink escaping root rejected by os.Root
	} {
		tok, prefix, err := svc.MintAssetTicket(ticket.Claims{
			UserID: 1, SessionID: 1, AssetID: 55, LibraryID: 10,
			RelPath: badRel, MediaRevision: 1, AllowDirect: true, AllowDownload: true,
		}, time.Minute)
		if err != nil {
			t.Fatalf("MintAssetTicket(%q): %v", badRel, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"download?ticket="+tok, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("confinement for %q status = %d, want 400 (body=%s)", badRel, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("Content-Disposition") != "" {
			t.Fatalf("error response for %q leaked Content-Disposition header", badRel)
		}
	}

	// Confined in-root file succeeds with zero metadata lookups.
	okTok, prefix, err := svc.MintAssetTicket(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 55, LibraryID: 10,
		RelPath: "ok.mp4", MediaRevision: 1, AllowDirect: true,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket(ok): %v", err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+okTok, nil)
	req.Header.Set("Range", "bytes=0-3")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "safe" {
		t.Fatalf("ok POSIX range status=%d body=%q, want 206 safe", rec.Code, rec.Body.String())
	}
	if resolver.resolveAssetCalls.Load() != 0 || resolver.resolveMetaCalls.Load() != 0 {
		t.Fatalf("expected zero metadata lookups, got ResolveAsset=%d ResolveDirectMeta=%d",
			resolver.resolveAssetCalls.Load(), resolver.resolveMetaCalls.Load())
	}
}

func TestStatelessServeOriginal_EnforcesDownloadLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
			"movie.mp4": []byte("abcdefghij"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer backend.Close()

		resolver := &statelessSpyResolver{
			backends: map[int64]storage.Backend{10: backend},
		}
		svc, err := NewService(Config{
			Signer:              newTestSigner(t),
			Assets:              resolver,
			MaxDownloadsPerUser: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer svc.Close()
		h := svc.Handler()

		tok, prefix, err := svc.MintAssetTicket(ticket.Claims{
			UserID: 1, SessionID: 2, PlaybackID: 99, AssetID: 7, LibraryID: 10,
			RelPath: "movie.mp4", MediaRevision: 1, AllowDirect: true,
		}, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		newReq := func() *http.Request {
			req := httptest.NewRequest(http.MethodGet, prefix+"direct?ticket="+tok, nil)
			req.Header.Set("Range", "bytes=0-3")
			return req
		}

		// Hold 1 active lane + 4 queued waiters (the queue cap), then 6th request must get 503.
		active := &heldRange{httptest.NewRecorder(), make(chan struct{}), make(chan struct{}), make(chan struct{})}
		go func() { defer close(active.done); h.ServeHTTP(active, newReq()) }()
		<-active.started

		waiters := make([]*httptest.ResponseRecorder, 4)
		for i := range waiters {
			waiters[i] = httptest.NewRecorder()
			go h.ServeHTTP(waiters[i], newReq())
		}
		synctest.Wait()

		overflow := httptest.NewRecorder()
		h.ServeHTTP(overflow, newReq())
		if overflow.Code != http.StatusServiceUnavailable || overflow.Header().Get("Retry-After") == "" {
			t.Fatalf("overflow status=%d retry-after=%q, want 503 with Retry-After", overflow.Code, overflow.Header().Get("Retry-After"))
		}

		close(active.resume)
		<-active.done
		synctest.Wait()

		for i, w := range waiters {
			if w.Code != http.StatusPartialContent || w.Body.String() != "abcd" {
				t.Fatalf("waiter %d status=%d body=%q, want 206 abcd", i, w.Code, w.Body.String())
			}
		}
		if resolver.resolveAssetCalls.Load() != 0 || resolver.resolveMetaCalls.Load() != 0 {
			t.Fatalf("expected zero resolver lookups under admission load, got %d/%d",
				resolver.resolveAssetCalls.Load(), resolver.resolveMetaCalls.Load())
		}
	})
}
