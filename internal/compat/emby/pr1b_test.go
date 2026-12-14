package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestEmbyTrickplayBIFAndDirectDownloadRoutes(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	evBus := bus.NewMemoryBus("node-pr1b")
	t.Cleanup(func() { _ = evBus.Close() })

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, evBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "downloader",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowDownload:    true,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser downloader: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "nodownload",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowDownload:    false,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser nodownload: %v", err)
	}

	dlTok, dlPrincipal, err := idSvc.Authenticate(ctx, "downloader", "pass123", "Infuse", "dev-dl", "emby", 0)
	if err != nil {
		t.Fatalf("auth downloader: %v", err)
	}
	noDLTok, _, err := idSvc.Authenticate(ctx, "nodownload", "pass123", "Web", "dev-nodl", "emby", 0)
	if err != nil {
		t.Fatalf("auth nodownload: %v", err)
	}

	// Build a valid BIF v0 archive and store it in BlobStore.
	var bifBuf bytes.Buffer
	if err := bif.Encode(&bifBuf, 10_000, [][]byte{
		[]byte("\xff\xd8\xff\xd9"),
		[]byte("\xff\xd8\xff\xe0\xff\xd9"),
	}); err != nil {
		t.Fatalf("bif.Encode: %v", err)
	}
	bifBytes := bifBuf.Bytes()

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	bifKey, _, err := blobStore.Put(ctx, bytes.NewReader(bifBytes))
	if err != nil {
		t.Fatalf("blobStore.Put bif: %v", err)
	}

	movieBytes := []byte("FAKE-MKV-PAYLOAD-FOR-DIRECT-DOWNLOAD-TEST")
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Blade Runner (1982).mkv": movieBytes,
		"Movies/NoBIF.mkv":               []byte("NO-BIF-DATA"),
		"Secret/Hidden.mkv":              []byte("SECRET-DATA"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })

	movie1 := catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Blade Runner", SortTitle: "Blade Runner"}
	movie2 := catalog.ItemSummary{ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "No BIF", SortTitle: "No BIF"}
	hidden := catalog.ItemSummary{ID: 201, LibraryID: 2, Kind: catalog.KindMovie, Title: "Hidden", SortTitle: "Hidden"}

	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
				Items:   []catalog.ItemSummary{movie1, movie2},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{hidden},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie1,
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5001, VersionID: 1001, LibraryID: 1, RelPath: "Movies/Blade Runner (1982).mkv", Container: "mkv", FileSize: int64(len(movieBytes)),
					}},
				}},
			},
			102: {
				ItemSummary: movie2,
				Versions: []catalog.MediaVersion{{
					ID: 1002, ItemID: 102, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5002, VersionID: 1002, LibraryID: 1, RelPath: "Movies/NoBIF.mkv", Container: "mkv",
					}},
				}},
			},
			201: {
				ItemSummary: hidden,
				Versions: []catalog.MediaVersion{{
					ID: 2001, ItemID: 201, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5003, VersionID: 2001, LibraryID: 2, RelPath: "Secret/Hidden.mkv", Container: "mkv",
					}},
				}},
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	resolver := &testAssetResolver{
		assets: map[int64]mediaplane.AssetMeta{
			5001: {
				AssetID: 5001, ItemID: 101, LibraryID: 1, RelPath: "Movies/Blade Runner (1982).mkv", Container: "mkv",
				Attachments: []mediaplane.AttachmentMeta{
					{Filename: mediaplane.TrickplayBIFFilename, MimeType: mediaplane.ContentTypeBIF, BlobKey: bifKey},
				},
			},
			5002: {AssetID: 5002, ItemID: 102, LibraryID: 1, RelPath: "Movies/NoBIF.mkv", Container: "mkv"},
			5003: {
				AssetID: 5003, ItemID: 201, LibraryID: 2, RelPath: "Secret/Hidden.mkv", Container: "mkv",
				Attachments: []mediaplane.AttachmentMeta{
					{Filename: mediaplane.TrickplayBIFFilename, MimeType: mediaplane.ContentTypeBIF, BlobKey: bifKey},
				},
			},
		},
		backend: memBackend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer, Assets: resolver, Blobs: blobStore, Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	h := adapter.Handler()

	item101Hex := idcodec.EncodeHex32(101)
	item102Hex := idcodec.EncodeHex32(102)
	item201Hex := idcodec.EncodeHex32(201)

	// --- 1. Trickplay BIF routes ---
	// 1a. Unauthenticated -> 401.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item101Hex+"/Trickplay/320/0.bif", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated trickplay status = %d, want 401", rec.Code)
	}

	// 1b. Emby token auth across all supported BIF route forms -> 200 + application/x-bif + exact bytes.
	for _, p := range []string{
		"/emby/Videos/" + item101Hex + "/Trickplay/320/0.bif",
		"/emby/Videos/" + item101Hex + "/Trickplay.bif",
		"/emby/Videos/" + item101Hex + "/index.bif?Width=320",
		"/emby/Items/" + item101Hex + "/Trickplay.bif",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.Header.Set("X-Emby-Token", dlTok)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200 (body=%s)", p, rec.Code, rec.Body.String())
		}
		if gotCT := rec.Header().Get("Content-Type"); gotCT != mediaplane.ContentTypeBIF {
			t.Fatalf("GET %s Content-Type = %q, want %q", p, gotCT, mediaplane.ContentTypeBIF)
		}
		if !bytes.Equal(rec.Body.Bytes(), bifBytes) {
			t.Fatalf("GET %s body mismatch", p)
		}
	}

	// 1c. Signed asset ticket auth -> 200; wrong-asset ticket -> 403.
	tok5001, _, err := signer.Sign(ticket.Claims{
		UserID: dlPrincipal.User.ID, SessionID: dlPrincipal.SessionID, AssetID: 5001, AllowedPrefix: "/emby/videos/", AllowDirect: true,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign 5001: %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item101Hex+"/Trickplay/320/0.bif?ticket="+tok5001, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), bifBytes) {
		t.Fatalf("ticket-authed trickplay status=%d len=%d, want 200 len=%d", rec.Code, rec.Body.Len(), len(bifBytes))
	}

	tok5002, _, err := signer.Sign(ticket.Claims{
		UserID: dlPrincipal.User.ID, SessionID: dlPrincipal.SessionID, AssetID: 5002, AllowedPrefix: "/emby/videos/", AllowDirect: true,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign 5002: %v", err)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item101Hex+"/Trickplay/320/0.bif?ticket="+tok5002, nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-asset ticket trickplay status = %d, want 403", rec.Code)
	}

	// 1d. RBAC: restricted library 2 item -> 403.
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item201Hex+"/Trickplay/320/0.bif", nil)
	req.Header.Set("X-Emby-Token", dlTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("restricted library trickplay status = %d, want 403", rec.Code)
	}

	// 1e. Asset without BIF -> 404; invalid width -> 400; non-.bif -> 404.
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item102Hex+"/Trickplay/320/0.bif", nil)
	req.Header.Set("X-Emby-Token", dlTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing BIF status = %d, want 404", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+item101Hex+"/Trickplay/0/0.bif", nil)
	req.Header.Set("X-Emby-Token", dlTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid width status = %d, want 400", rec.Code)
	}

	// --- 2. Direct Download routes (/Download and /File) ---
	for _, suffix := range []string{"/Download", "/File"} {
		// 2a. Unauthenticated -> 401.
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/emby/Items/"+item101Hex+suffix, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status = %d, want 401", suffix, rec.Code)
		}

		// 2b. User with AllowDownload=false -> 403 Forbidden.
		req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+item101Hex+suffix, nil)
		req.Header.Set("X-Emby-Token", noDLTok)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("AllowDownload=false %s status = %d, want 403", suffix, rec.Code)
		}

		// 2c. User with AllowDownload=true on allowed item -> 200 + Content-Disposition: attachment + exact bytes.
		req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+item101Hex+suffix, nil)
		req.Header.Set("X-Emby-Token", dlTok)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("AllowDownload=true %s status = %d, want 200 (body=%s)", suffix, rec.Code, rec.Body.String())
		}
		disp := rec.Header().Get("Content-Disposition")
		if !strings.HasPrefix(disp, "attachment") || !strings.Contains(disp, "Blade Runner (1982).mkv") {
			t.Fatalf("%s Content-Disposition = %q, want attachment with filename", suffix, disp)
		}
		gotBody, _ := io.ReadAll(rec.Result().Body)
		if !bytes.Equal(gotBody, movieBytes) {
			t.Fatalf("%s body mismatch: got %q, want %q", suffix, string(gotBody), string(movieBytes))
		}

		// 2d. User with AllowDownload=true on restricted library 2 item -> 403 Forbidden.
		req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+item201Hex+suffix, nil)
		req.Header.Set("X-Emby-Token", dlTok)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("restricted library %s status = %d, want 403", suffix, rec.Code)
		}
	}
}

func TestEmbyPlayingStoppedReleasesTranscodeSession(t *testing.T) {
	env := newP4EmbyEnv(t)
	h := env.handler

	var committed playstate.ItemState
	env.playstate.OnDelta(func(st playstate.ItemState) {
		committed = st
	})

	body, err := json.Marshal(map[string]any{
		"ItemId":        idcodec.EncodeHex32(101),
		"PositionTicks": int64(60_000) * TicksPerMillisecond,
	})
	if err != nil {
		t.Fatalf("marshal stopped request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Stopped", bytes.NewReader(body))
	req.Header.Set("X-Emby-Token", env.aliceToken)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /emby/Sessions/Playing/Stopped status = %d, want 204 (body=%s)", rec.Code, rec.Body.String())
	}

	env.releasedMu.Lock()
	released := append([]int64(nil), env.releasedSessions...)
	env.releasedMu.Unlock()

	found := false
	for _, sid := range released {
		if sid == env.alicePrincipal.SessionID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected session %d to be released on Playing/Stopped, got released=%v", env.alicePrincipal.SessionID, released)
	}

	if committed.ItemID != 101 || committed.PositionMS != 60_000 {
		t.Fatalf("committed playstate = %+v, want item=101 pos=60000", committed)
	}
}

func TestEmbyTrickplayBIFRejectsStalePolicyVersionAndNilIdentity(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	evBus := bus.NewMemoryBus("node-trickplay-policy")
	t.Cleanup(func() { _ = evBus.Close() })

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, evBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, principal, err := idSvc.Authenticate(ctx, "alice", "pass123", "Infuse", "dev-1", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	var bifBuf bytes.Buffer
	if err := bif.Encode(&bifBuf, 10_000, [][]byte{{0xFF, 0xD8, 0xFF, 0xD9}}); err != nil {
		t.Fatalf("bif.Encode: %v", err)
	}
	bifBytes := bifBuf.Bytes()

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	bifKey, _, err := blobStore.Put(ctx, bytes.NewReader(bifBytes))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Movies/Arrival.mkv": []byte("movie"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })

	movie := catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Arrival", SortTitle: "Arrival", ReleaseYear: 2016}
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movie},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie,
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 6001, VersionID: 1001, LibraryID: 1, RelPath: "Movies/Arrival.mkv", Container: "mkv",
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("trickplay-policy-secret-32-bytes")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	resolver := &testAssetResolver{
		assets: map[int64]mediaplane.AssetMeta{
			6001: {
				AssetID: 6001, ItemID: 101, LibraryID: 1, RelPath: "Movies/Arrival.mkv", Container: "mkv",
				Attachments: []mediaplane.AttachmentMeta{
					{Filename: mediaplane.TrickplayBIFFilename, MimeType: mediaplane.ContentTypeBIF, BlobKey: bifKey},
				},
			},
		},
		backend: memBackend,
	}
	mp, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Assets: resolver,
		Blobs:  blobStore,
		Now:    clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mp,
		Now:        clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	itemHex := idcodec.EncodeHex32(101)
	path := "/emby/Videos/" + itemHex + "/Trickplay/320/0.bif"

	// 1. Fresh ticket carrying current PolicyVersion succeeds (200).
	freshTok, _, err := signer.Sign(ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		AssetID:       6001,
		PolicyVersion: principal.User.PolicyVersion,
		AllowedPrefix: "/emby/videos/",
		AllowDirect:   true,
	}, now, time.Hour)
	if err != nil {
		t.Fatalf("Sign fresh ticket: %v", err)
	}
	rec := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?ticket="+freshTok, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), bifBytes) {
		t.Fatalf("fresh ticket status=%d len=%d, want 200 len=%d", rec.Code, rec.Body.Len(), len(bifBytes))
	}

	// 2. Bumping user PolicyVersion invalidates the previously minted ticket (401).
	newAllowTC := false
	if _, err := idSvc.UpdateUserPolicy(ctx, principal.User.ID, identity.PolicyUpdate{
		AllowTranscode: &newAllowTC,
	}); err != nil {
		t.Fatalf("UpdateUserPolicy: %v", err)
	}
	rec = httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?ticket="+freshTok, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale PolicyVersion ticket status = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}

	// 3. Adapter without identity service fails closed (503) instead of defaulting to AllLibraries.
	noIDAdapter := NewAdapter(Config{
		Catalog:    catSvc,
		MediaPlane: mp,
		Now:        clock,
	})
	t.Cleanup(func() { _ = noIDAdapter.Close() })
	rec = httptest.NewRecorder()
	noIDAdapter.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?ticket="+freshTok, nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil identity trickplay status = %d, want 503 (body=%s)", rec.Code, rec.Body.String())
	}
}

