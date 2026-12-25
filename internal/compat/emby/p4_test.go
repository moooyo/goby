package emby

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	wsGUID    = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpText  = 0x1
	wsOpClose = 0x8
	wsOpPing  = 0x9
	wsOpPong  = 0xA
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(w, 1)),
				G: uint8((y * 255) / max(h, 1)),
				B: 128,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

type p4EmbyEnv struct {
	adapter     *Adapter
	handler     http.Handler
	identitySvc *identity.Service
	catalogSvc  *catalog.Service
	playstate   *playstate.Service
	mediaPlane  *mediaplane.Service
	blobStore   blob.Store

	aliceToken     string
	alicePrincipal identity.Principal
	bobToken       string
	bobPrincipal   identity.Principal
	adminToken     string
	adminPrincipal identity.Principal

	releasedMu       sync.Mutex
	releasedSessions []int64

	posterKey string
	assSubKey string
	srtSubKey string
}

func newP4EmbyEnv(t *testing.T) *p4EmbyEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeTestPNG(t, 800, 600)))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	assContent := "[Script Info]\nScriptType: v4.00+\n\n[Events]\n" +
		"Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:02.00,0:00:05.00,Default,,0,0,0,,{\\an8}Intro line\n" +
		"Dialogue: 0,0:00:08.00,0:00:13.50,Default,,0,0,0,,Straddling line\n" +
		"Dialogue: 0,0:00:15.00,0:00:18.00,Default,,0,0,0,,{\\i1}Later\\Nline{\\i0}\n"
	assKey, _, err := blobStore.Put(ctx, strings.NewReader(assContent))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	srtContent := "1\n00:00:01,000 --> 00:00:04,000\nEarly\n\n" +
		"2\n00:00:04,000 --> 00:00:08,500\nClamped\n\n" +
		"3\n00:00:12,000 --> 00:00:15,000\nLate\n"
	srtKey, _, err := blobStore.Put(ctx, strings.NewReader(srtContent))
	if err != nil {
		t.Fatalf("put srt: %v", err)
	}

	// Catalog items across Movies (lib 1), TV (lib 2), and Restricted Movies (lib 3).
	movie1 := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Interstellar", SortTitle: "Interstellar", ReleaseYear: 2014,
		AddedAtUnix: 1700000100000, DurationMS: 10140000, PosterBlobKey: posterKey,
	}
	movie2 := catalog.ItemSummary{
		ID: 102, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "2001: A Space Odyssey", SortTitle: "2001: A Space Odyssey", ReleaseYear: 1968,
		AddedAtUnix: 1700000200000, DurationMS: 8940000, PosterBlobKey: posterKey,
	}
	movie3 := catalog.ItemSummary{
		ID: 103, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Dune", SortTitle: "Dune", ReleaseYear: 2021,
		AddedAtUnix: 1700000300000, DurationMS: 9300000, PosterBlobKey: posterKey,
	}
	series := catalog.ItemSummary{
		ID: 201, LibraryID: 2, Kind: catalog.KindSeries,
		Title: "Andor", SortTitle: "Andor", ReleaseYear: 2022, AddedAtUnix: 1700000400000,
	}
	season := catalog.ItemSummary{
		ID: 202, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 1", SortTitle: "Season 1", ParentID: 201, SeriesID: 201, GroupNum: 1,
	}
	episode := catalog.ItemSummary{
		ID: 203, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Kassa", SortTitle: "Kassa", ParentID: 202, SeriesID: 201, GroupNum: 1, ItemNum: 1,
		DurationMS: 2400000, AddedAtUnix: 1700000500000,
	}
	restrictedMovie := catalog.ItemSummary{
		ID: 301, LibraryID: 3, Kind: catalog.KindMovie,
		Title: "Secret Film", SortTitle: "Secret Film", ReleaseYear: 2021,
		AddedAtUnix: 1700000600000, DurationMS: 5400000,
	}

	catRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 3},
				Items:   []catalog.ItemSummary{movie1, movie2, movie3},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 3},
				Items:   []catalog.ItemSummary{series, season, episode},
			},
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{restrictedMovie},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			101: {
				ItemSummary: movie1,
				Genres:      []string{"Sci-Fi", "Drama"},
				Versions: []catalog.MediaVersion{{
					ID: 1001, ItemID: 101, Label: "1080p", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: 5001, VersionID: 1001, LibraryID: 1, Container: "mkv", DurationMS: 10140000,
						Streams: []catalog.MediaStream{
							{AssetID: 5001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: 5001, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
							{AssetID: 5001, StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "en", IsExternal: true, BlobKey: assKey},
							{AssetID: 5001, StreamIndex: 3, Kind: "subtitle", Codec: "srt", Language: "en", IsExternal: true, BlobKey: srtKey},
						},
					}},
				}},
			},
			102: {
				ItemSummary: movie2,
				Genres:      []string{"Sci-Fi"},
			},
			103: {
				ItemSummary: movie3,
				Genres:      []string{"Action", "Sci-Fi"},
			},
			203: {
				ItemSummary: episode,
				Markers: []catalog.MediaMarker{
					{AssetID: 5002, Kind: "recap", StartMS: 0, EndMS: 30_000, Title: "Recap"},
					{AssetID: 5002, Kind: "intro", StartMS: 35_000, EndMS: 115_000, Title: "Opening"},
					{AssetID: 5002, Kind: "chapter", StartMS: 115_000, EndMS: 2_280_000, Title: "Main"},
					{AssetID: 5002, Kind: "credits", StartMS: 2_280_000, EndMS: 2_400_000, Title: "Credits"},
				},
			},
			301: {
				ItemSummary: restrictedMovie,
				Genres:      []string{"Sci-Fi"},
				Markers:     []catalog.MediaMarker{{AssetID: 5003, Kind: "intro", StartMS: 10_000, EndMS: 60_000}},
			},
		},
	}).initPG(t)

	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	idRepo := identity.NewPGRepository(catRepo.pool)
	idSvc := identity.NewService(idRepo, identity.WithBcryptCost(4), identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1, 2},
	}); err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "pass123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:       "admin",
		Password:       "pass123",
		Role:           identity.RoleAdmin,
		AllowTranscode: &allowTC,
	}); err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}

	aliceTok, aliceP, err := idSvc.Authenticate(ctx, "alice", "pass123", "Infuse", "dev-alice-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}
	bobTok, bobP, err := idSvc.Authenticate(ctx, "bob", "pass123", "Web", "dev-bob-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}
	adminTok, adminP, err := idSvc.Authenticate(ctx, "admin", "pass123", "AdminClient", "dev-admin-1", "emby", 0)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}

	// Set Alice playstate: movie1 played & favorite, movie2 unplayed, movie3 played.
	catRepo.upsertUserState(aliceP.User.ID, 101, catalog.UserItemSummary{Watched: true, Favorite: true, PlayCount: 1})
	catRepo.upsertUserState(aliceP.User.ID, 103, catalog.UserItemSummary{Watched: true, PlayCount: 1})
	catSvc.ApplyPlaystate(aliceP.User.ID, 101, catalog.UserItemSummary{Watched: true, Favorite: true, PlayCount: 1})
	catSvc.ApplyPlaystate(aliceP.User.ID, 103, catalog.UserItemSummary{Watched: true, PlayCount: 1})

	psSvc := playstate.NewService(playstate.NewPGStore(catRepo.pool), playstate.Config{
		NodeID:        "node-p4",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
	})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"movie.mkv": []byte("dummy")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })
	resolver := &testAssetResolver{
		assets: map[int64]mediaplane.AssetMeta{
			5001: {AssetID: 5001, ItemID: 101, LibraryID: 1, RelPath: "movie.mkv", Container: "mkv"},
		},
		backend: memBackend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer, Assets: resolver, CustomBlobs: blobStore, DerivedBlobs: blobStore, Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	env := &p4EmbyEnv{
		identitySvc:    idSvc,
		catalogSvc:     catSvc,
		playstate:      psSvc,
		mediaPlane:     mpSvc,
		blobStore:      blobStore,
		aliceToken:     aliceTok,
		alicePrincipal: aliceP,
		bobToken:       bobTok,
		bobPrincipal:   bobP,
		adminToken:     adminTok,
		adminPrincipal: adminP,
		posterKey:      posterKey,
		assSubKey:      assKey,
		srtSubKey:      srtKey,
	}

	adapter := NewAdapter(Config{
		ServerID:   EncodeHex32(42),
		ServerName: "Goby-P4",
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		ReleaseSession: func(sessionID int64) {
			env.releasedMu.Lock()
			env.releasedSessions = append(env.releasedSessions, sessionID)
			env.releasedMu.Unlock()
		},
		Now: clock,
	})
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	env.adapter = adapter
	env.handler = adapter.Handler()
	return env
}

func TestEmbyActiveEncodingsCancellationAndRBAC(t *testing.T) {
	env := newP4EmbyEnv(t)
	ctx := context.Background()
	now := env.adapter.now().UTC()

	alicePB, err := env.playstate.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		AuthSessionID: env.alicePrincipal.SessionID,
		UserID:        env.alicePrincipal.User.ID,
		ItemID:        101,
		AssetID:       5001,
		Tier:          "window_transcode",
		Now:           now,
	})
	if err != nil {
		t.Fatalf("admit alice playback: %v", err)
	}
	bobPB, err := env.playstate.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
		AuthSessionID: env.bobPrincipal.SessionID,
		UserID:        env.bobPrincipal.User.ID,
		ItemID:        101,
		AssetID:       5001,
		Tier:          "window_transcode",
		Now:           now,
	})
	if err != nil {
		t.Fatalf("admit bob playback: %v", err)
	}

	// 1. Default omits PlaySessionId and releases caller's active playback IDs (not raw auth session ID).
	req := httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204, got %d: %s", rec.Code, rec.Body.String())
	}

	// 2. Non-admin cannot cancel another user's PlaySessionId.
	req = httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings?PlaySessionId="+EncodeHex32(bobPB.PlaybackID), nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-user PlaySessionId, got %d", rec.Code)
	}

	// 3. Admin can cancel another user's PlaySessionId.
	req = httptest.NewRequest(http.MethodDelete, "/emby/Videos/ActiveEncodings?PlaySessionId="+EncodeHex32(bobPB.PlaybackID), nil)
	req.Header.Set("X-Emby-Token", env.adminToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for admin cross-user cancel, got %d", rec.Code)
	}

	env.releasedMu.Lock()
	got := append([]int64(nil), env.releasedSessions...)
	env.releasedMu.Unlock()
	if len(got) != 2 || got[0] != alicePB.PlaybackID || got[1] != bobPB.PlaybackID {
		t.Fatalf("unexpected released sessions: %v (want [%d, %d])", got, alicePB.PlaybackID, bobPB.PlaybackID)
	}
}

func TestEmbyConsumerEndpointsAndItemFilters(t *testing.T) {
	env := newP4EmbyEnv(t)

	// 1. GET /emby/Branding/Configuration (public).
	req := httptest.NewRequest(http.MethodGet, "/emby/Branding/Configuration", nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Branding/Configuration: expected 200, got %d", rec.Code)
	}

	// 2. GET /emby/MediaSegments/{itemId}
	epHex := EncodeHex32(203)
	req = httptest.NewRequest(http.MethodGet, "/emby/MediaSegments/"+epHex, nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("MediaSegments: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var segs mediaSegmentsResultDto
	if err := json.Unmarshal(rec.Body.Bytes(), &segs); err != nil {
		t.Fatalf("unmarshal MediaSegments: %v", err)
	}
	if segs.TotalRecordCount != 3 { // recap + intro + outro (chapter excluded)
		t.Fatalf("expected 3 media segments (recap/intro/outro), got %d: %+v", segs.TotalRecordCount, segs.Items)
	}
	if segs.Items[1].Type != "Intro" || segs.Items[1].StartTicks != 350_000_000 || segs.Items[1].EndTicks != 1_150_000_000 {
		t.Fatalf("unexpected intro segment: %+v", segs.Items[1])
	}

	// Restricted item MediaSegments -> 403.
	req = httptest.NewRequest(http.MethodGet, "/emby/MediaSegments/"+EncodeHex32(301), nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted MediaSegments, got %d", rec.Code)
	}

	// 3. GET /emby/Episode/{itemId}/IntroTimestamps
	req = httptest.NewRequest(http.MethodGet, "/emby/Episode/"+epHex+"/IntroTimestamps", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("IntroTimestamps: expected 200, got %d", rec.Code)
	}
	var intro introTimestampsDto
	if err := json.Unmarshal(rec.Body.Bytes(), &intro); err != nil {
		t.Fatalf("unmarshal IntroTimestamps: %v", err)
	}
	if !intro.Valid || intro.IntroStart != 35 || intro.IntroEnd != 115 || intro.CreditsStart != 2280 {
		t.Fatalf("unexpected IntroTimestamps: %+v", intro)
	}

	// 4. GET /emby/Users/{userId}/Items/Counts
	aliceHex := EncodeHex32(env.alicePrincipal.User.ID)
	req = httptest.NewRequest(http.MethodGet, "/emby/Users/"+aliceHex+"/Items/Counts", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Items/Counts: expected 200, got %d", rec.Code)
	}
	var counts itemCountsDto
	if err := json.Unmarshal(rec.Body.Bytes(), &counts); err != nil {
		t.Fatalf("unmarshal counts: %v", err)
	}
	// Alice has access to lib 1 (3 movies) and lib 2 (1 series, 1 episode); lib 3 restricted movie excluded!
	if counts.MovieCount != 3 || counts.SeriesCount != 1 || counts.EpisodeCount != 1 {
		t.Fatalf("unexpected counts for alice: %+v", counts)
	}

	// 5. GET /emby/Items/{itemId}/Ancestors
	req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+epHex+"/Ancestors", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Ancestors: expected 200, got %d", rec.Code)
	}
	var ancestors []baseItemDto
	if err := json.Unmarshal(rec.Body.Bytes(), &ancestors); err != nil {
		t.Fatalf("unmarshal ancestors: %v", err)
	}
	if len(ancestors) != 3 || ancestors[0].Type != "Season" || ancestors[1].Type != "Series" || ancestors[2].Type != "CollectionFolder" {
		t.Fatalf("expected [Season, Series, CollectionFolder] ancestors, got %+v", ancestors)
	}

	// 6. /Items filters: IsUnplayed, IsPlayed, IsFavorite, Genres, Years, NameStartsWith, Ids.
	lib1Hex := EncodeLibraryID(1)
	checkFilter := func(query string, wantNames ...string) {
		t.Helper()
		u := "/emby/Users/" + aliceHex + "/Items?" + query
		rq := httptest.NewRequest(http.MethodGet, u, nil)
		rq.Header.Set("X-Emby-Token", env.aliceToken)
		rc := httptest.NewRecorder()
		env.handler.ServeHTTP(rc, rq)
		if rc.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", query, rc.Code, rc.Body.String())
		}
		var res itemsResultDto
		if err := json.Unmarshal(rc.Body.Bytes(), &res); err != nil {
			t.Fatalf("%s: unmarshal: %v", query, err)
		}
		if res.TotalRecordCount != len(wantNames) || len(res.Items) != len(wantNames) {
			t.Fatalf("%s: got %d items (%+v), want %v", query, len(res.Items), res.Items, wantNames)
		}
		for i, want := range wantNames {
			if res.Items[i].Name != want {
				t.Fatalf("%s: item[%d]=%q, want %q", query, i, res.Items[i].Name, want)
			}
		}
	}

	checkFilter("ParentId="+lib1Hex+"&Filters=IsUnplayed", "2001: A Space Odyssey")
	checkFilter("ParentId="+lib1Hex+"&Filters=IsPlayed", "Dune", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&Filters=IsFavorite", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&Genres=Action", "Dune")
	checkFilter("ParentId="+lib1Hex+"&Years=2014,2021", "Dune", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&NameStartsWith=i", "Interstellar")
	checkFilter("ParentId="+lib1Hex+"&NameStartsWith=%23", "2001: A Space Odyssey")
	checkFilter("Ids="+EncodeHex32(101)+","+EncodeHex32(301), "Interstellar")

	// 7. POST /emby/Sessions/Logout revokes session immediately.
	req = httptest.NewRequest(http.MethodPost, "/emby/Sessions/Logout", nil)
	req.Header.Set("X-Emby-Token", env.bobToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("Sessions/Logout: expected 204, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/emby/System/Info", nil)
	req.Header.Set("X-Emby-Token", env.bobToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", rec.Code)
	}
}

func TestEmbyDeviceProfileFidelityConditions(t *testing.T) {
	dp := &embyDeviceProfile{
		Name: "Strict TV",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264,hevc", AudioCodec: "aac,eac3"},
		},
		CodecProfiles: []embyCodecProfile{
			{
				Type:  "Video",
				Codec: "h264",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "VideoLevel", Value: "41"},
					{Condition: "EqualsAny", Property: "VideoProfile", Value: "high|main|baseline"},
					{Condition: "LessThanEqual", Property: "VideoBitrate", Value: "12000000"},
					{Condition: "Equals", Property: "IsInterlaced", Value: "false"},
				},
			},
			{
				Type:  "Video",
				Codec: "hevc",
				Conditions: []embyProfileCondition{
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|DOVI"},
					{Condition: "NotEquals", Property: "VideoRangeType", Value: "DOVI"},
					{Condition: "EqualsAny", Property: "VideoProfile", Value: "main|main 10"},
				},
			},
			{
				Type:  "VideoAudio",
				Codec: "aac",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "AudioBitrate", Value: "192000"},
				},
			},
		},
		SubtitleProfiles: []embySubtitleProfile{
			{Format: "ass", Method: "External", Language: "ja", Container: "mkv"},
		},
	}

	cap := translateDeviceProfile(dp, playbackInfoRequest{})

	// H.264 level 41 -> 1920x1080, 8-bit profile -> MaxBitDepth 8, VideoBitrate -> 12 Mbps.
	h264c := cap.VideoConstraints["h264"]
	if h264c.MaxWidth != 1920 || h264c.MaxHeight != 1080 || h264c.MaxBitDepth != 8 {
		t.Fatalf("unexpected h264 constraint: %+v", h264c)
	}
	if cap.MaxBitrateBPS != 12_000_000 {
		t.Fatalf("expected MaxBitrateBPS=12000000, got %d", cap.MaxBitrateBPS)
	}

	// HEVC NotEquals DOVI -> SupportsHDR=true, SupportsDV=false, MaxBitDepth=10.
	hevcc := cap.VideoConstraints["hevc"]
	if !hevcc.SupportsHDR || hevcc.SupportsDV || hevcc.MaxBitDepth != 10 {
		t.Fatalf("unexpected hevc constraint (NotEquals DOVI must exclude DV while keeping HDR): %+v", hevcc)
	}

	// AAC AudioBitrate 192kbps -> MaxAudioChannels=2 without crushing video MaxBitrateBPS.
	aacc := cap.AudioConstraints["aac"]
	if aacc.MaxAudioChannels != 2 {
		t.Fatalf("expected aac MaxAudioChannels=2 from 192kbps AudioBitrate, got %+v", aacc)
	}

	// SubtitleProfile Language/Container scoping.
	if got := chooseExternalSubtitleFormat("ass", "ja", "mkv", dp.SubtitleProfiles); got != "ass" {
		t.Fatalf("expected ass for ja/mkv, got %q", got)
	}
	if got := chooseExternalSubtitleFormat("ass", "en", "mkv", dp.SubtitleProfiles); got != "vtt" {
		t.Fatalf("expected vtt fallback for en/mkv, got %q", got)
	}
	if got := chooseExternalSubtitleFormat("ass", "ja", "mp4", dp.SubtitleProfiles); got != "vtt" {
		t.Fatalf("expected vtt fallback for ja/mp4, got %q", got)
	}
}

func TestV13TranslateCodecProfilesGlobal10BitAndHDRInheritance(t *testing.T) {
	dp := &embyDeviceProfile{
		Name: "Apple TV 4K",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264,hevc,av1", AudioCodec: "aac,eac3"},
		},
		CodecProfiles: []embyCodecProfile{
			{
				// Global profile (empty Codec) declares 10-bit + HDR10/HLG/DOVI.
				Type: "Video",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "VideoBitDepth", Value: "10"},
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10|HLG|DOVI"},
				},
			},
			{
				// Codec-specific HEVC profile only sets level ceiling (omits VideoRangeType/VideoBitDepth).
				Type:  "Video",
				Codec: "hevc",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "VideoLevel", Value: "153"},
				},
			},
			{
				// Codec-specific AV1 profile only sets resolution ceiling.
				Type:  "Video",
				Codec: "av1",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "Width", Value: "3840"},
					{Condition: "LessThanEqual", Property: "Height", Value: "2160"},
				},
			},
			{
				// Codec-specific H.264 profile only sets level ceiling (must NOT inherit 10-bit Hi10P).
				Type:  "Video",
				Codec: "h264",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "VideoLevel", Value: "41"},
				},
			},
			{
				// Codec-specific VP9 explicitly restricts VideoRangeType to SDR and denies 10-bit.
				Type:  "Video",
				Codec: "vp9",
				Conditions: []embyProfileCondition{
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR"},
					{Condition: "NotEquals", Property: "VideoBitDepth", Value: "10"},
				},
			},
		},
	}

	cap := translateDeviceProfile(dp, playbackInfoRequest{})
	if !cap.Supports10Bit || !cap.SupportsHDR || !cap.SupportsDV {
		t.Fatalf("expected global Supports10Bit/SupportsHDR/SupportsDV all true, got %+v", cap)
	}

	hevc := cap.VideoConstraints["hevc"]
	if !hevc.SupportsHDR || !hevc.SupportsDV || hevc.MaxBitDepth != 10 || hevc.MaxWidth != 3840 || hevc.MaxHeight != 2160 {
		t.Fatalf("hevc constraint did not inherit global HDR/DV/10-bit: %+v", hevc)
	}
	av1 := cap.VideoConstraints["av1"]
	if !av1.SupportsHDR || !av1.SupportsDV || av1.MaxBitDepth != 10 || av1.MaxWidth != 3840 || av1.MaxHeight != 2160 {
		t.Fatalf("av1 constraint did not inherit global HDR/DV/10-bit: %+v", av1)
	}
	h264 := cap.VideoConstraints["h264"]
	if h264.MaxBitDepth != 0 {
		t.Fatalf("h264 must not inherit global 10-bit MaxBitDepth, got %+v", h264)
	}
	vp9 := cap.VideoConstraints["vp9"]
	if vp9.SupportsHDR || vp9.SupportsDV || vp9.MaxBitDepth != 8 {
		t.Fatalf("explicitly denied vp9 constraint unexpectedly inherited global capabilities: %+v", vp9)
	}

	// Verify planner chooses DirectPlay (not transcode) for 4K 10-bit HDR10 HEVC MKV.
	plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:    1,
			Container:  "mkv",
			DurationMS: 600_000,
			Video: &playback.VideoStream{
				Codec:    "hevc",
				Width:    3840,
				Height:   2160,
				BitDepth: 10,
				HDR:      true,
			},
			AudioStreams: []playback.AudioStream{{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true}},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil || plan.Tier != playback.TierDirectPlay {
		t.Fatalf("4K 10-bit HDR10 HEVC plan = (%+v, %v), want TierDirectPlay", plan, err)
	}
}

func TestEmbyImageResizeAndLRU(t *testing.T) {
	env := newP4EmbyEnv(t)
	itemHex := EncodeHex32(101)

	// 1. Downscale 800x600 PNG with maxWidth=200 (quantized upward to canonical bucket 240 -> 240x180 JPEG).
	req := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=200&quality=75", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resized image status = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", ct)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode resized: %v", err)
	}
	if decoded.Bounds().Dx() != 240 || decoded.Bounds().Dy() != 180 {
		t.Fatalf("expected 240x180 (quantized bucket), got %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}

	// 2. Concurrent cached hits under -race.
	var wg sync.WaitGroup
	var bad atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r2 := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=200&quality=75", nil)
			r2.Header.Set("X-Emby-Token", env.aliceToken)
			w2 := httptest.NewRecorder()
			env.handler.ServeHTTP(w2, r2)
			if w2.Code != http.StatusOK || !bytes.Equal(w2.Body.Bytes(), rec.Body.Bytes()) {
				bad.Add(1)
			}
		}()
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("concurrent resized image cache check failed (%d mismatches)", bad.Load())
	}

	// 3. Never upscale: maxWidth=1200 on 800x600 PNG returns original PNG bytes.
	req = httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?maxWidth=1200", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("non-upscale image status = %d", rec.Code)
	}
	if _, fmtName, err := image.Decode(bytes.NewReader(rec.Body.Bytes())); err != nil || fmtName != "png" {
		t.Fatalf("expected original PNG passthrough without upscaling, got fmt=%q err=%v", fmtName, err)
	}
}

func TestEmbySubtitleConversionAndStartPosTicksShift(t *testing.T) {
	env := newP4EmbyEnv(t)
	itemHex := EncodeHex32(101)
	assetHex := EncodeHex32(5001)

	// 1. Stored ASS (index 2) requested as Stream.srt must convert to real SRT (never raw ASS!).
	req := httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/2/Stream.srt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ASS->SRT status = %d: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "[Script Info]") || strings.Contains(body, "Dialogue:") {
		t.Fatalf("raw ASS leaked when SRT was requested: %q", body)
	}
	if !strings.Contains(body, "00:00:02,000 --> 00:00:05,000\nIntro line") || !strings.Contains(body, "Later\nline") {
		t.Fatalf("unexpected ASS->SRT body: %q", body)
	}

	// 2. Stored ASS (index 2) requested as Stream.vtt with startPosTicks=100000000 (10s):
	//    cue 2-5s dropped, cue 8-13.5s clamped to 0-3.5s, cue 15-18s shifted to 5-8s.
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/2/100000000/Stream.vtt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("ASS->VTT shifted status = %d: %s", rec.Code, rec.Body.String())
	}
	vttBody := rec.Body.String()
	if strings.Contains(vttBody, "Intro line") {
		t.Fatalf("cue ending before startPosTicks must be dropped: %q", vttBody)
	}
	if !strings.Contains(vttBody, "00:00:00.000 --> 00:00:03.500\nStraddling line") {
		t.Fatalf("expected clamped cue in shifted VTT, got: %q", vttBody)
	}
	if !strings.Contains(vttBody, "00:00:05.000 --> 00:00:08.000\nLater\nline") {
		t.Fatalf("expected shifted later cue in VTT, got: %q", vttBody)
	}

	// 3. Stored SRT (index 3) requested as Stream.srt with startPosTicks=50000000 (5s).
	req = httptest.NewRequest(http.MethodGet, "/emby/Videos/"+itemHex+"/"+assetHex+"/Subtitles/3/50000000/Stream.srt", nil)
	req.Header.Set("X-Emby-Token", env.aliceToken)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SRT shifted status = %d", rec.Code)
	}
	srtBody := rec.Body.String()
	if strings.Contains(srtBody, "Early") || !strings.Contains(srtBody, "1\n00:00:00,000 --> 00:00:03,500\nClamped") {
		t.Fatalf("unexpected shifted SRT: %q", srtBody)
	}
}

func TestEmbyParentIDLibraryCollisionWithSeriesItem1(t *testing.T) {
	ctx := context.Background()

	// Simulate fresh PostgreSQL sequence collision:
	// libraries.id = 1 AND catalog_items.id = 1 (a Series!).
	catRepo := (&testCatalogRepo{
		shards: map[int64]testLibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Mixed Media", Kind: catalog.LibraryKindMixed, ItemCount: 6},
				Items: []catalog.ItemSummary{
					{ID: 1, LibraryID: 1, Kind: catalog.KindSeries, Title: "Andor", SortTitle: "andor"},
					{ID: 2, LibraryID: 1, Kind: catalog.KindSeason, ParentID: 1, SeriesID: 1, GroupNum: 1, Title: "Season 1", SortTitle: "season 01"},
					{ID: 3, LibraryID: 1, Kind: catalog.KindEpisode, ParentID: 2, SeriesID: 1, GroupNum: 1, ItemNum: 1, Title: "Kassa", SortTitle: "kassa"},
					{ID: 4, LibraryID: 1, Kind: catalog.KindMovie, Title: "Rogue One", SortTitle: "rogue one", ReleaseYear: 2016},
					{ID: 100, LibraryID: 1, Kind: catalog.KindSeries, Title: "Severance", SortTitle: "severance"},
					{ID: 101, LibraryID: 1, Kind: catalog.KindSeason, ParentID: 100, SeriesID: 100, GroupNum: 1, Title: "Season 1", SortTitle: "season 01"},
				},
			},
		},
	}).initPG(t)
	catSvc := catalog.NewService(catRepo)

	idRepo := identity.NewPGRepository(catRepo.pool)
	idSvc := identity.NewService(idRepo, identity.WithBcryptCost(4))
	defer idSvc.Close()

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "viewer-pass-1",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, principal, err := idSvc.Authenticate(ctx, "viewer", "viewer-pass-1", "Infuse", "dev-1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	adapter := NewAdapter(Config{
		ServerName: "Goby",
		Identity:   idSvc,
		Catalog:    catSvc,
	})
	defer adapter.Close()
	handler := adapter.Handler()

	userHex := EncodeHex32(principal.User.ID)
	lib1Hex := EncodeLibraryID(1)
	series1Hex := EncodeHex32(1)
	season2Hex := EncodeHex32(2)
	series100Hex := EncodeHex32(100)

	fetchItems := func(query string) []baseItemDto {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?"+query, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET Items?%s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		var out itemsResultDto
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode Items?%s: %v", query, err)
		}
		return out.Items
	}

	// 1. Disjoint Library #1 ID resolves Library #1 (returning Rogue One), NOT Series #1.
	movies := fetchItems("ParentId=" + lib1Hex + "&IncludeItemTypes=Movie")
	if len(movies) != 1 || movies[0].Name != "Rogue One" {
		t.Fatalf("ParentId=lib1&IncludeItemTypes=Movie = %+v, want [Rogue One]", movies)
	}

	// 2. Disjoint Library #1 ID with IncludeItemTypes=Series returns Andor & Severance.
	series := fetchItems("ParentId=" + lib1Hex + "&IncludeItemTypes=Series")
	if len(series) != 2 || series[0].Name != "Andor" || series[1].Name != "Severance" {
		t.Fatalf("ParentId=lib1&IncludeItemTypes=Series = %+v, want [Andor, Severance]", series)
	}

	// 3. Bare Library #1 ID resolves Library #1 root grid (includes Rogue One), NOT Series #1's seasons.
	allLib1 := fetchItems("ParentId=" + lib1Hex)
	foundMovie := false
	for _, it := range allLib1 {
		if it.Name == "Rogue One" {
			foundMovie = true
		}
	}
	if !foundMovie || len(allLib1) < 2 {
		t.Fatalf("ParentId=lib1 (bare) resolved Series #1 instead of Library #1: %+v", allLib1)
	}

	// 4. Disjoint Series #1 item ID drills directly into Series #1's seasons (even without IncludeItemTypes).
	seasonsOf1 := fetchItems("ParentId=" + series1Hex)
	if len(seasonsOf1) != 1 || seasonsOf1[0].ID != season2Hex {
		t.Fatalf("ParentId=series1 = %+v, want [Season 1 (#2)]", seasonsOf1)
	}
	seasonsOf1Typed := fetchItems("ParentId=" + series1Hex + "&IncludeItemTypes=Season")
	if len(seasonsOf1Typed) != 1 || seasonsOf1Typed[0].ID != season2Hex {
		t.Fatalf("ParentId=series1&IncludeItemTypes=Season = %+v, want [Season 1 (#2)]", seasonsOf1Typed)
	}

	// 5. Non-colliding Series #100 and Season #2 drill-downs work even without IncludeItemTypes.
	seasonsOf100 := fetchItems("ParentId=" + series100Hex)
	if len(seasonsOf100) != 1 || seasonsOf100[0].ID != EncodeHex32(101) {
		t.Fatalf("ParentId=100 = %+v, want [Season 1 (#101)]", seasonsOf100)
	}
	episodesOf2 := fetchItems("ParentId=" + season2Hex)
	if len(episodesOf2) != 1 || episodesOf2[0].Name != "Kassa" {
		t.Fatalf("ParentId=2 = %+v, want [Kassa]", episodesOf2)
	}
}

type singleQueryCountsRepo struct {
	catalog.UnimplementedRepository
	libs        []catalog.LibraryView
	countsByLib map[int64]map[catalog.ItemKind]int
	countCalls  atomic.Int64
	browseCalls atomic.Int64
}

func (r *singleQueryCountsRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return r.libs, nil
}

func (r *singleQueryCountsRepo) GetItemDetail(context.Context, int64) (*catalog.ItemDetail, error) {
	return nil, catalog.ErrNotFound
}

func (r *singleQueryCountsRepo) CountItemsByKind(_ context.Context, _ catalog.UserAccess, libraryIDs []int64) (map[catalog.ItemKind]int, error) {
	r.countCalls.Add(1)
	out := make(map[catalog.ItemKind]int)
	for _, id := range libraryIDs {
		for k, n := range r.countsByLib[id] {
			out[k] += n
		}
	}
	return out, nil
}

func (r *singleQueryCountsRepo) QueryLongTail(context.Context, catalog.UserAccess, catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	r.browseCalls.Add(1)
	return nil, 0, nil
}

func (r *singleQueryCountsRepo) QueryLibrary(context.Context, catalog.UserAccess, int64, catalog.ItemKind, catalog.SortField, bool, int, int) ([]catalog.ItemSummary, int, error) {
	r.browseCalls.Add(1)
	return nil, 0, nil
}

func TestHandleItemCountsSingleQuery(t *testing.T) {
	repo := &singleQueryCountsRepo{
		libs: []catalog.LibraryView{
			{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
			{ID: 2, Name: "TV", Kind: catalog.LibraryKindTV},
			{ID: 3, Name: "Music", Kind: catalog.LibraryKindMusic},
		},
		countsByLib: map[int64]map[catalog.ItemKind]int{
			1: {catalog.KindMovie: 11},
			2: {catalog.KindSeries: 3, catalog.KindSeason: 6, catalog.KindEpisode: 42},
			3: {catalog.KindAlbum: 4, catalog.KindTrack: 50},
		},
	}
	adapter := &Adapter{catalog: catalog.NewService(repo)}

	runCounts := func(principal identity.Principal, target string) itemCountsDto {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req = req.WithContext(withPrincipal(req.Context(), principal))
		rec := httptest.NewRecorder()
		adapter.handleItemCounts(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
		var dto itemCountsDto
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("decode counts: %v", err)
		}
		return dto
	}

	admin := identity.Principal{User: identity.User{ID: 1, Username: "admin", Role: identity.RoleAdmin}}
	got := runCounts(admin, "/emby/Items/Counts")
	if got.MovieCount != 11 || got.SeriesCount != 3 || got.EpisodeCount != 42 || got.AlbumCount != 4 || got.SongCount != 50 || got.ItemCount != 110 {
		t.Fatalf("admin counts = %+v, want {11 3 42 4 50 110}", got)
	}
	if repo.countCalls.Load() != 1 || repo.browseCalls.Load() != 0 {
		t.Fatalf("expected 1 CountItemsByKind call and 0 BrowseLibrary calls across 3 libraries, got count=%d browse=%d",
			repo.countCalls.Load(), repo.browseCalls.Load())
	}

	// Non-admin restricted to library 1 & 2 sees only those counts in a single call.
	viewer := identity.Principal{User: identity.User{ID: 2, Username: "viewer", Role: identity.RoleUser, AllowedLibraries: []int64{1, 2}}}
	gotViewer := runCounts(viewer, "/emby/Users/"+EncodeHex32(2)+"/Items/Counts")
	if gotViewer.MovieCount != 11 || gotViewer.SeriesCount != 3 || gotViewer.EpisodeCount != 42 || gotViewer.AlbumCount != 0 || gotViewer.SongCount != 0 || gotViewer.ItemCount != 56 {
		t.Fatalf("viewer counts = %+v, want {11 3 42 0 0 56}", gotViewer)
	}
	if repo.countCalls.Load() != 2 || repo.browseCalls.Load() != 0 {
		t.Fatalf("expected 2 total CountItemsByKind calls and 0 BrowseLibrary calls, got count=%d browse=%d",
			repo.countCalls.Load(), repo.browseCalls.Load())
	}
}
