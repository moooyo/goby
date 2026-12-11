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

	"github.com/coder/websocket"
	"github.com/moooyo/goby/internal/core/catalog"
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

func TestEmbyWebSocketLiveUserDataAndLibraryChangedPush(t *testing.T) {
	env := newP4EmbyEnv(t)
	srv := httptest.NewServer(env.handler)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Alice has libraries {1, 2}; Bob has library {1} only.
	aliceConn, _, err := websocket.Dial(ctx, wsBase+"/embywebsocket?api_key="+env.aliceToken, nil)
	if err != nil {
		t.Fatalf("dial alice ws: %v", err)
	}
	defer func() { _ = aliceConn.Close(websocket.StatusNormalClosure, "") }()

	bobConn, _, err := websocket.Dial(ctx, wsBase+"/socket", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Emby-Token": []string{env.bobToken}},
	})
	if err != nil {
		t.Fatalf("dial bob ws: %v", err)
	}
	defer func() { _ = bobConn.Close(websocket.StatusNormalClosure, "") }()

	// 1. Publish bus.TopicPlaystate for Alice -> Alice receives UserDataChanged; Bob does not.
	psState := playstate.ItemState{
		UserID:         env.alicePrincipal.User.ID,
		ItemID:         101,
		Watched:        true,
		PositionMS:     45_000,
		PlayCount:      2,
		Favorite:       true,
		LastPlayedUnix: 1700000999000,
	}
	if err := env.eventBus.Publish(ctx, bus.TopicPlaystate, psState); err != nil {
		t.Fatalf("publish TopicPlaystate: %v", err)
	}

	msgType, raw, err := aliceConn.Read(ctx)
	if err != nil {
		t.Fatalf("alice Read UserDataChanged: %v", err)
	}
	if msgType != websocket.MessageText {
		t.Fatalf("alice message type = %v, want MessageText", msgType)
	}
	var udPush struct {
		MessageType string                  `json:"MessageType"`
		Data        embyUserDataChangedData `json:"Data"`
	}
	if err := json.Unmarshal(raw, &udPush); err != nil {
		t.Fatalf("unmarshal UserDataChanged: %v", err)
	}
	if udPush.MessageType != "UserDataChanged" {
		t.Fatalf("MessageType = %q, want UserDataChanged", udPush.MessageType)
	}
	if udPush.Data.UserID != idcodec.EncodeHex32(env.alicePrincipal.User.ID) || len(udPush.Data.UserDataList) != 1 {
		t.Fatalf("unexpected UserDataChanged payload: %+v", udPush.Data)
	}
	gotUD := udPush.Data.UserDataList[0]
	if gotUD.ItemID != idcodec.EncodeHex32(101) || !gotUD.Played || !gotUD.IsFavorite ||
		gotUD.PlayCount != 2 || gotUD.PlaybackPositionTicks != 45_000*TicksPerMillisecond {
		t.Fatalf("unexpected UserDataList[0]: %+v", gotUD)
	}

	// 2. Publish bus.TopicCatalogDelta for Library 1 -> both Alice and Bob receive LibraryChanged.
	if err := env.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
		"library_id": int64(1),
		"upserted":   1,
		"item_ids":   []int64{101, 102},
	}); err != nil {
		t.Fatalf("publish TopicCatalogDelta lib 1: %v", err)
	}

	for name, conn := range map[string]*websocket.Conn{"alice": aliceConn, "bob": bobConn} {
		_, payload, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("%s Read LibraryChanged(lib1): %v", name, err)
		}
		var libPush struct {
			MessageType string                 `json:"MessageType"`
			Data        embyLibraryChangedData `json:"Data"`
		}
		if err := json.Unmarshal(payload, &libPush); err != nil {
			t.Fatalf("%s unmarshal LibraryChanged: %v", name, err)
		}
		if libPush.MessageType != "LibraryChanged" {
			t.Fatalf("%s MessageType = %q, want LibraryChanged (payload=%s)", name, libPush.MessageType, string(payload))
		}
		if len(libPush.Data.ItemsUpdated) != 2 || len(libPush.Data.ItemsAdded) != 2 ||
			len(libPush.Data.CollectionFolders) != 1 || libPush.Data.CollectionFolders[0] != idcodec.EncodeHex32(1) {
			t.Fatalf("%s unexpected LibraryChanged(lib1): %+v", name, libPush.Data)
		}
	}

	// 3. Publish bus.TopicCatalogDelta for Library 2 -> Alice receives it, Bob MUST NOT (RBAC).
	if err := env.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
		"library_id": int64(2),
		"item_id":    int64(203),
	}); err != nil {
		t.Fatalf("publish TopicCatalogDelta lib 2: %v", err)
	}

	_, aliceLib2, err := aliceConn.Read(ctx)
	if err != nil {
		t.Fatalf("alice Read LibraryChanged(lib2): %v", err)
	}
	var lib2Push struct {
		MessageType string                 `json:"MessageType"`
		Data        embyLibraryChangedData `json:"Data"`
	}
	if err := json.Unmarshal(aliceLib2, &lib2Push); err != nil {
		t.Fatalf("unmarshal alice LibraryChanged(lib2): %v", err)
	}
	if lib2Push.MessageType != "LibraryChanged" || len(lib2Push.Data.ItemsUpdated) != 1 || lib2Push.Data.ItemsUpdated[0] != idcodec.EncodeHex32(203) {
		t.Fatalf("unexpected alice LibraryChanged(lib2): %+v", lib2Push)
	}

	bobWaitCtx, bobCancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer bobCancel()
	if _, leaked, err := bobConn.Read(bobWaitCtx); err == nil {
		t.Fatalf("Bob received unauthorized LibraryChanged for Library 2: %s", string(leaked))
	}
}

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
		shards: map[int64]catalog.LibraryShardData{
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
		Blobs:      blobStore,
		Bus:        evBus,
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
