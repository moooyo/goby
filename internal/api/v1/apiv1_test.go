package apiv1_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/api/httpedge"
	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

type stubAssetResolver struct {
	assets  map[int64]mediaplane.AssetMeta
	backend storage.Backend
}

func (r *stubAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	meta, ok := r.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return meta, r.backend, nil
}

func (r *stubAssetResolver) BackendForLibrary(_ context.Context, libraryID int64) (storage.Backend, error) {
	if libraryID != 1 && libraryID != 2 && libraryID != 3 {
		return nil, mediaplane.ErrAssetNotFound
	}
	return r.backend, nil
}

type testEnv struct {
	now              time.Time
	idSvc            *identity.Service
	catRepo          *stubCatalogRepo
	catSvc           *catalog.Service
	psSvc            *playstate.Service
	mpSvc            *mediaplane.Service
	diagnostics      *playback.DecisionLog
	releasedSessions []int64
	curator          *stubMediaCurator
	handler          *apiv1.Handler
	mux              *http.ServeMux
	subBlobKey       string
	posterBlobKey    string
	backdropBlobKey  string
	secretPosterKey  string
	movieBytes       []byte
	subBytes         []byte
}

func makeSyntheticPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	catRepo := newStubCatalogRepo(t)
	catRepo.libs[1] = catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1}
	catRepo.libs[2] = catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 4}
	catRepo.libs[3] = catalog.LibraryView{ID: 3, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1}

	movieBytes := []byte("synthetic-mp4-direct-play-payload-0123456789")
	memStorage, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/arrival.mp4":                      movieBytes,
		"shows/s01e01.mkv":                        []byte("synthetic-mkv-episode-1"),
		storage.StagePreviewDir + "/101/theme.mp4":  []byte("theme picture fixture"),
		storage.StagePreviewDir + "/101/theme.mp3":  []byte("theme song fixture"),
		storage.StagePreviewDir + "/101/trailer.mp4": []byte("trailer picture fixture"),
		storage.StagePreviewDir + "/301/theme.mp4":  []byte("hidden theme picture fixture"),
	})
	if err != nil {
		t.Fatalf("storage backend: %v", err)
	}

	subBytes := []byte("WEBVTT\n\n00:00:01.000 --> 00:00:04.000\nHello world\n")
	blobStore := blob.NewMemoryStore()
	subBlobKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(subBytes))
	if err != nil {
		t.Fatalf("put subtitle blob: %v", err)
	}
	posterBlobKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(makeSyntheticPNG(t, 800, 1200, color.RGBA{R: 30, G: 90, B: 180, A: 255})))
	if err != nil {
		t.Fatalf("put poster blob: %v", err)
	}
	backdropBlobKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(makeSyntheticPNG(t, 1920, 1080, color.RGBA{R: 20, G: 30, B: 60, A: 255})))
	if err != nil {
		t.Fatalf("put backdrop blob: %v", err)
	}
	secretPosterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(makeSyntheticPNG(t, 800, 1200, color.RGBA{R: 200, G: 20, B: 40, A: 255})))
	if err != nil {
		t.Fatalf("put secret poster blob: %v", err)
	}
	themeVideoBytes := []byte("theme picture fixture")
	themeVideoKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(themeVideoBytes))
	if err != nil {
		t.Fatalf("put theme video blob: %v", err)
	}
	themeAudioBytes := []byte("theme song fixture")
	themeAudioKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(themeAudioBytes))
	if err != nil {
		t.Fatalf("put theme audio blob: %v", err)
	}
	trailerBytes := []byte("trailer picture fixture")
	trailerKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(trailerBytes))
	if err != nil {
		t.Fatalf("put trailer blob: %v", err)
	}

	movieSummary := catalog.ItemSummary{
		ID:              101,
		LibraryID:       1,
		Kind:            catalog.KindMovie,
		Title:           "Arrival",
		SortTitle:       "Arrival",
		ReleaseYear:     2016,
		AddedAtUnix:     now.Add(-time.Hour).UnixMilli(),
		PosterBlobKey:   posterBlobKey,
		BackdropBlobKey: backdropBlobKey,
		DurationMS:      7_000_000,
	}
	catRepo.shards[1] = []catalog.ItemSummary{movieSummary}
	catRepo.details[101] = &catalog.ItemDetail{
		ItemSummary: movieSummary,
		Overview:    "Linguist communicates with extraterrestrial visitors.",
		Genres:      []string{"Sci-Fi", "Drama"},
		Versions: []catalog.MediaVersion{
			{
				ID:        1001,
				ItemID:    101,
				Label:     "1080p",
				IsDefault: true,
				Assets: []catalog.MediaAsset{
					{
						ID:            501,
						VersionID:     1001,
						LibraryID:     1,
						RelPath:       "movies/arrival.mp4",
						FileSize:      int64(len(movieBytes)),
						Container:     "mp4",
						DurationMS:    7_000_000,
						BitrateBPS:    6_000_000,
						MediaRevision: 2,
						Status:        "active",
						Streams: []catalog.MediaStream{
							{AssetID: 501, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: 501, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", Title: "English Stereo", IsDefault: true},
							{AssetID: 501, StreamIndex: 2, Kind: "subtitle", Codec: "vtt", Language: "eng", Title: "English", IsDefault: true, IsExternal: true, BlobKey: subBlobKey},
						},
					},
				},
			},
			{
				ID:        1002,
				ItemID:    101,
				Label:     "4K TrueHD",
				IsDefault: false,
				Assets: []catalog.MediaAsset{
					{
						ID:            502,
						VersionID:     1002,
						LibraryID:     1,
						RelPath:       "shows/s01e01.mkv",
						Container:     "mkv",
						DurationMS:    7_000_000,
						BitrateBPS:    12_000_000,
						MediaRevision: 1,
						Status:        "active",
						Streams: []catalog.MediaStream{
							{AssetID: 502, StreamIndex: 0, Kind: "video", Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 8},
							{AssetID: 502, StreamIndex: 1, Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", IsDefault: true},
						},
					},
				},
			},
		},
		Markers: []catalog.MediaMarker{
			{AssetID: 501, Kind: "intro", StartMS: 10_000, EndMS: 45_000, Title: "Opening"},
			{AssetID: 501, Kind: "credits", StartMS: 6_700_000, EndMS: 7_000_000, Title: "Credits"},
		},
		StagePreviews: []catalog.StagePreviewRecord{
			{Slug: "theme-video", BlobKey: themeVideoKey, Size: int64(len(themeVideoBytes))},
			{Slug: "theme-audio", BlobKey: themeAudioKey, Size: int64(len(themeAudioBytes))},
			{Slug: "trailer", BlobKey: trailerKey, Size: int64(len(trailerBytes))},
		},
	}

	seriesSummary := catalog.ItemSummary{ID: 200, LibraryID: 2, Kind: catalog.KindSeries, Title: "三体 Three-Body", SortTitle: "Three-Body", AddedAtUnix: now.Add(-2 * time.Hour).UnixMilli()}
	seasonSummary := catalog.ItemSummary{ID: 201, LibraryID: 2, Kind: catalog.KindSeason, Title: "Season 1", SortTitle: "Season 01", SeriesID: 200, ParentID: 200, GroupNum: 1, AddedAtUnix: now.Add(-2 * time.Hour).UnixMilli()}
	ep1 := catalog.ItemSummary{ID: 202, LibraryID: 2, Kind: catalog.KindEpisode, Title: "Episode 1", SortTitle: "Episode 01", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1, DurationMS: 2_700_000, AddedAtUnix: now.Add(-90 * time.Minute).UnixMilli()}
	ep2 := catalog.ItemSummary{ID: 203, LibraryID: 2, Kind: catalog.KindEpisode, Title: "Episode 2", SortTitle: "Episode 02", SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 2, DurationMS: 2_700_000, AddedAtUnix: now.Add(-80 * time.Minute).UnixMilli()}
	catRepo.shards[2] = []catalog.ItemSummary{seriesSummary, seasonSummary, ep1, ep2}
	catRepo.shards[3] = []catalog.ItemSummary{
		{ID: 301, LibraryID: 3, Kind: catalog.KindMovie, Title: "Secret Vault", SortTitle: "Secret Vault", PosterBlobKey: secretPosterKey, AddedAtUnix: now.UnixMilli()},
	}
	catRepo.syncToPG(t)

	idRepo := identity.NewPGRepository(catRepo.pool)
	idSvc := identity.NewService(idRepo,
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	// Create normal user with access to libraries 1 and 2 (NOT library 3).
	allowTranscode := true
	_, err = idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "alice",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTranscode,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("create user alice: %v", err)
	}
	noTranscode := false
	_, err = idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "directonly",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &noTranscode,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create user directonly: %v", err)
	}

	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(context.Background()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	psStore := playstate.NewPGStore(catRepo.pool)
	psSvc := playstate.NewService(psStore, playstate.Config{NodeID: "node-test-1"})
	psSvc.OnDelta(func(st playstate.ItemState) {
		sum := catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: st.LastPlayedUnix,
		}
		if st.PartialProgress {
			_ = psStore.UpsertProgressBatch(context.Background(), []playstate.ProgressDelta{{
				UserID:         st.UserID,
				ItemID:         st.ItemID,
				PlaybackID:     st.ActivePlaybackID,
				PositionMS:     st.PositionMS,
				LastPlayedUnix: st.LastPlayedUnix,
			}})
		}
		catSvc.ApplyPlaystate(st.UserID, st.ItemID, sum)
	})

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	resolver := &stubAssetResolver{
		backend: memStorage,
		assets: map[int64]mediaplane.AssetMeta{
			501: {
				AssetID:       501,
				LibraryID:     1,
				RelPath:       "movies/arrival.mp4",
				FileSize:      int64(len(movieBytes)),
				Container:     "mp4",
				DurationMS:    7_000_000,
				MediaRevision: 2,
			},
		},
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		MaxDownloadsPerUser: 4,
		Signer:              signer,
		Revocations:         idSvc.RevocationCache(),
		Assets:              resolver,
		Segments:            segStore,
		CustomBlobs:         blobStore,
		DerivedBlobs:        blobStore,
		Now:                 nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	diagnostics := playback.NewDecisionLog(64)

	env := &testEnv{
		now:             now,
		idSvc:           idSvc,
		catRepo:         catRepo,
		catSvc:          catSvc,
		psSvc:           psSvc,
		mpSvc:           mpSvc,
		diagnostics:     diagnostics,
		subBlobKey:      subBlobKey,
		posterBlobKey:   posterBlobKey,
		backdropBlobKey: backdropBlobKey,
		secretPosterKey: secretPosterKey,
		movieBytes:      movieBytes,
		subBytes:        subBytes,
	}

	curator := newStubMediaCurator(catRepo, catSvc)
	env.curator = curator

	h := apiv1.NewHandler(apiv1.Config{
		NodeID:      "node-test-1",
		Identity:    idSvc,
		Catalog:     catSvc,
		Playstate:   psSvc,
		MediaPlane:  mpSvc,
		Curator:     curator,
		Diagnostics: diagnostics,
		ReleaseSession: func(sessionID int64) {
			env.releasedSessions = append(env.releasedSessions, sessionID)
		},
		TrustedProxies: []string{"192.0.2.1/32"},
		Now:            nowFn,
	})
	t.Cleanup(func() { _ = h.Close() })
	idSvc.OnRevocation(h.NotifyRevocation)
	psSvc.OnDelta(h.NotifyPlaystateChanged)
	psSvc.OnLiveSessionChanged(h.NotifyLiveSessionsChanged)
	env.handler = h

	rootMux := http.NewServeMux()
	rootMux.Handle("/api/v1/", h.Routes())
	rootMux.Handle("/media/v1/", mpSvc.Handler())
	env.mux = rootMux

	return env
}

func doJSON(t *testing.T, handler http.Handler, method, target, bearer string, body any) *httptest.ResponseRecorder {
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

func TestEndToEndNativeLoginBrowsePlaybackAndPlaystateRYW(t *testing.T) {
	env := setupTestEnv(t)

	// 1. Reject unauthenticated requests and ignore legacy non-Bearer headers.
	unauthReq := httptest.NewRequest(http.MethodGet, "/api/v1/home", nil)
	unauthReq.Header.Set("X-Legacy-Token", "ignored")
	unauthRec := httptest.NewRecorder()
	env.mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", unauthRec.Code)
	}

	// 2. Native login -> Bearer token + GET /api/v1/auth/me.
	loginRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username":    "alice",
		"password":    "secret123",
		"client_name": "Goby Web",
		"device_id":   "browser-1",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp apiv1.LoginResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	if loginResp.AccessToken == "" || loginResp.TokenType != "Bearer" || loginResp.User.Username != "alice" {
		t.Fatalf("unexpected login response: %+v", loginResp)
	}
	tok := loginResp.AccessToken

	meRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", tok, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meResp apiv1.MeResponse
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if meResp.SessionID != loginResp.SessionID || meResp.User.ID != loginResp.User.ID {
		t.Fatalf("unexpected me response: %+v", meResp)
	}

	// 3. Home, library browse (with RBAC check), series drill-down, item detail, and CJK search.
	homeRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/home?limit=10", tok, nil)
	if homeRec.Code != http.StatusOK {
		t.Fatalf("home status=%d body=%s", homeRec.Code, homeRec.Body.String())
	}
	var homeResp catalog.HomeResult
	if err := json.Unmarshal(homeRec.Body.Bytes(), &homeResp); err != nil {
		t.Fatalf("decode home: %v", err)
	}
	if len(homeResp.Views) != 2 {
		t.Fatalf("expected 2 authorized library views, got %d", len(homeResp.Views))
	}

	// Library 3 is forbidden for alice.
	forbRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/3/items", tok, nil)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for unauthorized library 3, got %d", forbRec.Code)
	}

	browseRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?sort_by=sort_title&limit=10", tok, nil)
	if browseRec.Code != http.StatusOK {
		t.Fatalf("browse status=%d body=%s", browseRec.Code, browseRec.Body.String())
	}
	var browseResp apiv1.ItemPageResponse
	if err := json.Unmarshal(browseRec.Body.Bytes(), &browseResp); err != nil {
		t.Fatalf("decode browse: %v", err)
	}
	if browseResp.Total != 1 || len(browseResp.Items) != 1 || browseResp.Items[0].ID != 101 {
		t.Fatalf("unexpected browse response: %+v", browseResp)
	}

	seasonsRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/series/200/seasons", tok, nil)
	if seasonsRec.Code != http.StatusOK {
		t.Fatalf("seasons status=%d body=%s", seasonsRec.Code, seasonsRec.Body.String())
	}
	var seasonsResp apiv1.ItemListResponse
	if err := json.Unmarshal(seasonsRec.Body.Bytes(), &seasonsResp); err != nil {
		t.Fatalf("decode seasons: %v", err)
	}
	if seasonsResp.Total != 1 || seasonsResp.Items[0].ID != 201 {
		t.Fatalf("unexpected seasons: %+v", seasonsResp)
	}

	epsAllRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/series/200/episodes", tok, nil)
	if epsAllRec.Code != http.StatusOK {
		t.Fatalf("episodes status=%d body=%s", epsAllRec.Code, epsAllRec.Body.String())
	}
	var epsAll apiv1.ItemListResponse
	if err := json.Unmarshal(epsAllRec.Body.Bytes(), &epsAll); err != nil {
		t.Fatalf("decode episodes: %v", err)
	}
	if epsAll.Total != 2 || epsAll.Items[0].ID != 202 || epsAll.Items[1].ID != 203 {
		t.Fatalf("unexpected episodes: %+v", epsAll)
	}

	epsSeasonRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/series/200/episodes?season_id=201", tok, nil)
	if epsSeasonRec.Code != http.StatusOK {
		t.Fatalf("season episodes status=%d", epsSeasonRec.Code)
	}

	detailRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/101", tok, nil)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailRec.Code, detailRec.Body.String())
	}
	var detailResp catalog.ItemDetail
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detailResp); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detailResp.Title != "Arrival" || len(detailResp.Versions) != 2 {
		t.Fatalf("unexpected detail: %+v", detailResp)
	}

	searchRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/search?q=%E4%B8%89%E4%BD%93&kind=series", tok, nil)
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search status=%d body=%s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp apiv1.ItemListResponse
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if searchResp.Total != 1 || searchResp.Items[0].ID != 200 {
		t.Fatalf("unexpected search results: %+v", searchResp)
	}

	// 4. Playback capabilities & 1-RTT playback session bootstrap -> fetch /media/v1/...
	capRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/playback/capabilities", tok, nil)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status=%d", capRec.Code)
	}
	var caps apiv1.CapabilitiesResponse
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps.ParallelLimit != 4 || caps.MediaBasePath != "/media/v1" || caps.TicketQueryParam != "ticket" || caps.GridDurationMS != 4000 {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	subIdx := 2
	sessRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/sessions", tok, map[string]any{
		"item_id":           101,
		"preferred_sub_idx": subIdx,
		"client": playback.ClientCapability{
			Containers:    []string{"mp4", "mkv", "cmaf"},
			VideoCodecs:   []string{"h264", "hevc"},
			AudioCodecs:   []string{"aac", "opus"},
			MaxWidth:      1920,
			MaxHeight:     1080,
			MaxBitrateBPS: 20_000_000,
			ClientVTT:     true,
		},
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("create playback session status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sessResp apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sessResp); err != nil {
		t.Fatalf("decode playback session: %v", err)
	}
	if sessResp.ParallelLimit != 4 || sessResp.Tier != playback.TierDirectPlay {
		t.Fatalf("expected tier direct_play with parallel_limit=4, got tier=%s limit=%d", sessResp.Tier, sessResp.ParallelLimit)
	}
	if !strings.HasPrefix(sessResp.StreamURL, "/media/v1/assets/501/direct?ticket=") {
		t.Fatalf("unexpected stream_url: %s", sessResp.StreamURL)
	}
	sessClaims, err := env.mpSvc.AuthorizeRequest(httptest.NewRequest(http.MethodGet, sessResp.StreamURL, nil))
	if err != nil {
		t.Fatalf("AuthorizeRequest(StreamURL): %v", err)
	}
	if !sessClaims.HasDirectRoute(501) ||
		sessClaims.LibraryID != 1 ||
		sessClaims.RelPath != "movies/arrival.mp4" ||
		sessClaims.FileSize != int64(len(env.movieBytes)) ||
		sessClaims.ETag != ticket.DirectETag(501, 2, int64(len(env.movieBytes))) ||
		sessClaims.Container != "mp4" ||
		sessClaims.MediaRevision != 2 {
		t.Fatalf("playback session ticket missing stateless route claims: %+v", sessClaims)
	}
	if len(sessResp.AudioTracks) != 1 || len(sessResp.SubtitleTracks) != 1 || len(sessResp.Markers) != 2 {
		t.Fatalf("unexpected tracks/markers: audio=%d sub=%d markers=%d",
			len(sessResp.AudioTracks), len(sessResp.SubtitleTracks), len(sessResp.Markers))
	}
	if !strings.HasPrefix(sessResp.SubtitleTracks[0].URL, "/media/v1/blobs/"+env.subBlobKey+"?ticket=") {
		t.Fatalf("unexpected subtitle blob url: %s", sessResp.SubtitleTracks[0].URL)
	}

	// Fetch signed direct stream URL directly from /media/v1/... without any Bearer token.
	mediaReq := httptest.NewRequest(http.MethodGet, sessResp.StreamURL, nil)
	mediaRec := httptest.NewRecorder()
	env.mux.ServeHTTP(mediaRec, mediaReq)
	if mediaRec.Code != http.StatusOK {
		t.Fatalf("media direct fetch status=%d body=%s", mediaRec.Code, mediaRec.Body.String())
	}
	if !bytes.Equal(mediaRec.Body.Bytes(), env.movieBytes) {
		t.Fatalf("media body mismatch: got %q", mediaRec.Body.String())
	}

	// Fetch signed external subtitle blob URL.
	subReq := httptest.NewRequest(http.MethodGet, sessResp.SubtitleTracks[0].URL, nil)
	subRec := httptest.NewRecorder()
	env.mux.ServeHTTP(subRec, subReq)
	if subRec.Code != http.StatusOK {
		t.Fatalf("subtitle blob fetch status=%d body=%s", subRec.Code, subRec.Body.String())
	}
	if !bytes.Equal(subRec.Body.Bytes(), env.subBytes) {
		t.Fatalf("subtitle body mismatch")
	}

	// Verify Tier 1 (cmaf_remux), Tier 2 (demuxed_hybrid), and Tier 3 (window_transcode) URLs.
	remuxRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/sessions", tok, map[string]any{
		"item_id": 101,
		"client": map[string]any{
			"containers":      []string{"mp4"},
			"video_codecs":    []string{"h264"},
			"audio_codecs":    []string{"aac"},
			"prefer_cmaf_hls": true,
		},
	})
	if remuxRec.Code != http.StatusOK {
		t.Fatalf("remux session status=%d body=%s", remuxRec.Code, remuxRec.Body.String())
	}
	var remuxResp apiv1.PlaybackSessionResponse
	_ = json.Unmarshal(remuxRec.Body.Bytes(), &remuxResp)
	if remuxResp.Tier != playback.TierCMAFRemux || !strings.HasPrefix(remuxResp.StreamURL, "/media/v1/assets/501/remux/master.m3u8?ticket=") {
		t.Fatalf("unexpected remux session: tier=%s url=%s", remuxResp.Tier, remuxResp.StreamURL)
	}

	hybridRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/sessions", tok, map[string]any{
		"item_id":  101,
		"asset_id": 502,
		"client": map[string]any{
			"containers":   []string{"mp4"},
			"video_codecs": []string{"hevc"},
			"audio_codecs": []string{"aac"},
		},
	})
	if hybridRec.Code != http.StatusOK {
		t.Fatalf("hybrid session status=%d body=%s", hybridRec.Code, hybridRec.Body.String())
	}
	var hybridResp apiv1.PlaybackSessionResponse
	_ = json.Unmarshal(hybridRec.Body.Bytes(), &hybridResp)
	if hybridResp.Tier != playback.TierDemuxedHybrid || !strings.Contains(hybridResp.StreamURL, "/media/v1/assets/502/hybrid/") {
		t.Fatalf("unexpected hybrid session: tier=%s url=%s", hybridResp.Tier, hybridResp.StreamURL)
	}

	// Verify AllowTranscode=false policy enforcement (403).
	dtLogin := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "directonly",
		"password": "secret123",
	})
	var dtResp apiv1.LoginResponse
	_ = json.Unmarshal(dtLogin.Body.Bytes(), &dtResp)
	deniedTranscode := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/sessions", dtResp.AccessToken, map[string]any{
		"item_id": 101,
		"client": map[string]any{
			"containers":   []string{"mp4"},
			"video_codecs": []string{"av1"},
			"audio_codecs": []string{"aac"},
		},
	})
	if deniedTranscode.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when transcode disallowed by policy, got %d body=%s", deniedTranscode.Code, deniedTranscode.Body.String())
	}

	// Verify DecisionLog recorded the 3 successful playback plans (not the failed 403).
	diagSum := env.diagnostics.Summary()
	if diagSum.TotalPlans != 3 ||
		diagSum.ByTier[string(playback.TierDirectPlay)] != 1 ||
		diagSum.ByTier[string(playback.TierCMAFRemux)] != 1 ||
		diagSum.ByTier[string(playback.TierDemuxedHybrid)] != 1 ||
		diagSum.ByReason["audio_codec_incompatible"] != 1 {
		t.Fatalf("unexpected native DecisionLog summary: %+v", diagSum)
	}
	diagRecent := env.diagnostics.Recent(10)
	if len(diagRecent) != 3 {
		t.Fatalf("expected 3 recorded native traces, got %d", len(diagRecent))
	}
	if diagRecent[0].Protocol != "native" || diagRecent[0].Tier != playback.TierDemuxedHybrid ||
		diagRecent[0].ItemID != 101 || diagRecent[0].AssetID != 502 ||
		diagRecent[0].TranscodeReason != "audio_codec_incompatible" {
		t.Fatalf("unexpected newest native trace: %+v", diagRecent[0])
	}
	if diagRecent[2].Protocol != "native" || diagRecent[2].Tier != playback.TierDirectPlay ||
		diagRecent[2].AssetID != 501 || diagRecent[2].SubtitleDelivery != playback.SubtitleExternal {
		t.Fatalf("unexpected oldest native trace: %+v", diagRecent[2])
	}

	// 5. Write-Through Read-Your-Writes: progress -> home Resume -> stop (>=90%) -> watched + NextUp.
	progRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/progress", tok, map[string]any{
		"playback_id": sessResp.PlaybackID, "intent_revision": sessResp.IntentRevision, "plan_revision": sessResp.PlanRevision, "event_seq": 1, "presented": true,
		"item_id":     101,
		"asset_id":    501,
		"tier":        "direct_play",
		"position_ms": 1_234_000,
	})
	if progRec.Code != http.StatusNoContent {
		t.Fatalf("progress status=%d body=%s", progRec.Code, progRec.Body.String())
	}

	// Immediately visible in GET /api/v1/home resume section and playback session resume position_ms.
	homeAfterProg := doJSON(t, env.mux, http.MethodGet, "/api/v1/home", tok, nil)
	var homeProg catalog.HomeResult
	_ = json.Unmarshal(homeAfterProg.Body.Bytes(), &homeProg)
	if len(homeProg.Resume) != 1 || homeProg.Resume[0].ID != 101 || homeProg.Resume[0].UserState.PositionMS != 1_234_000 {
		t.Fatalf("expected item 101 in Resume with 1234000ms, got %+v", homeProg.Resume)
	}

	// Stop at 95% -> immediately watched and removed from Resume.
	stopRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/stop", tok, map[string]any{
		"playback_id": sessResp.PlaybackID, "intent_revision": sessResp.IntentRevision, "plan_revision": sessResp.PlanRevision, "event_seq": 2, "presented": true, "terminal_op_id": "test-stop", "reason": "normal",
		"item_id":     101,
		"position_ms": 6_650_000,
	})
	if stopRec.Code != http.StatusOK {
		t.Fatalf("stop status=%d body=%s", stopRec.Code, stopRec.Body.String())
	}
	var stopState apiv1.PlaystateResponse
	_ = json.Unmarshal(stopRec.Body.Bytes(), &stopState)
	if !stopState.Watched || stopState.PositionMS != 0 || stopState.PlayCount != 1 {
		t.Fatalf("unexpected stop playstate: %+v", stopState)
	}
	if len(env.releasedSessions) != 1 || env.releasedSessions[0] <= 0 {
		t.Fatalf("expected /api/v1/playback/stop to release compute session, got %+v", env.releasedSessions)
	}

	// Mark episode 1 watched -> NextUp immediately proposes episode 2.
	watchRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/202/watched", tok, map[string]any{"watched": true})
	if watchRec.Code != http.StatusOK {
		t.Fatalf("watched status=%d body=%s", watchRec.Code, watchRec.Body.String())
	}
	favRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/favorite", tok, map[string]any{"favorite": true})
	if favRec.Code != http.StatusOK {
		t.Fatalf("favorite status=%d body=%s", favRec.Code, favRec.Body.String())
	}
	var favState apiv1.PlaystateResponse
	_ = json.Unmarshal(favRec.Body.Bytes(), &favState)
	if !favState.Favorite {
		t.Fatalf("expected favorite=true, got %+v", favState)
	}

	homeAfterStop := doJSON(t, env.mux, http.MethodGet, "/api/v1/home", tok, nil)
	var homeStop catalog.HomeResult
	_ = json.Unmarshal(homeAfterStop.Body.Bytes(), &homeStop)
	if len(homeStop.Resume) != 0 {
		t.Fatalf("expected empty Resume after stop completion, got %+v", homeStop.Resume)
	}
	if len(homeStop.NextUp) != 1 || homeStop.NextUp[0].ID != 203 {
		t.Fatalf("expected NextUp to contain episode 203, got %+v", homeStop.NextUp)
	}

	// 6. Logout revokes both the bearer session and previously minted media tickets immediately.
	logoutRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/logout", tok, nil)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("logout status=%d", logoutRec.Code)
	}
	meAfterLogout := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", tok, nil)
	if meAfterLogout.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", meAfterLogout.Code)
	}
	mediaAfterLogout := httptest.NewRecorder()
	env.mux.ServeHTTP(mediaAfterLogout, httptest.NewRequest(http.MethodGet, sessResp.StreamURL, nil))
	if mediaAfterLogout.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on revoked session media ticket, got %d", mediaAfterLogout.Code)
	}
}

func TestScopedBlobTicketsEnforceObjectScopeAndRevocation(t *testing.T) {
	env := setupTestEnv(t)

	// 1. Login & /auth/me do NOT emit wildcard global blob_ticket, and /api/v1/media/blob-ticket is gone.
	loginRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username":    "alice",
		"password":    "secret123",
		"client_name": "goby-web-player",
		"device_id":   "web-blob-test",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	if strings.Contains(loginRec.Body.String(), "blob_ticket") {
		t.Fatalf("login response must not contain global blob_ticket: %s", loginRec.Body.String())
	}
	var loginResp apiv1.LoginResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login: %v", err)
	}

	meRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/auth/me", loginResp.AccessToken, nil)
	if meRec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	if strings.Contains(meRec.Body.String(), "blob_ticket") {
		t.Fatalf("/auth/me response must not contain global blob_ticket: %s", meRec.Body.String())
	}

	removedRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/media/blob-ticket", loginResp.AccessToken, nil)
	if removedRec.Code != http.StatusNotFound {
		t.Fatalf("removed /api/v1/media/blob-ticket status = %d, want 404", removedRec.Code)
	}

	// 2. Catalog endpoints return pre-signed object-scoped poster_url / backdrop_url / artwork_urls.
	homeRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/home", loginResp.AccessToken, nil)
	if homeRec.Code != http.StatusOK {
		t.Fatalf("home status=%d body=%s", homeRec.Code, homeRec.Body.String())
	}
	var homeResp catalog.HomeResult
	if err := json.Unmarshal(homeRec.Body.Bytes(), &homeResp); err != nil {
		t.Fatalf("decode home: %v", err)
	}
	var arrivalSummary *catalog.ItemSummary
	for i := range homeResp.Latest {
		if homeResp.Latest[i].ID == 101 {
			arrivalSummary = &homeResp.Latest[i]
			break
		}
	}
	if arrivalSummary == nil {
		t.Fatalf("expected Arrival (101) in home.latest")
	}
	if !strings.HasPrefix(arrivalSummary.PosterURL, "/media/v1/images/"+env.posterBlobKey+"?w=480&q=85&ticket=b1.") {
		t.Fatalf("unexpected home poster_url: %q", arrivalSummary.PosterURL)
	}
	if !strings.HasPrefix(arrivalSummary.BackdropURL, "/media/v1/images/"+env.backdropBlobKey+"?w=1920&q=85&ticket=b1.") {
		t.Fatalf("unexpected home backdrop_url: %q", arrivalSummary.BackdropURL)
	}

	detailRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/101", loginResp.AccessToken, nil)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("item detail status=%d body=%s", detailRec.Code, detailRec.Body.String())
	}
	var detail catalog.ItemDetail
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if detail.ArtworkURLs["poster"] != arrivalSummary.PosterURL || detail.ArtworkURLs["backdrop"] != arrivalSummary.BackdropURL {
		t.Fatalf("detail artwork_urls mismatch: got %+v", detail.ArtworkURLs)
	}

	// 3. Unsigned /media/v1/blobs/{key} and /media/v1/images/{key} return 401 Unauthorized.
	for _, path := range []string{"/media/v1/blobs/" + env.posterBlobKey, "/media/v1/images/" + env.posterBlobKey + "?w=480"} {
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 for unsigned %s, got %d", path, rec.Code)
		}
	}

	// 4. Fetching Arrival's signed PosterURL returns 200 OK with resized 480x720 JPEG.
	posterRec := httptest.NewRecorder()
	env.mux.ServeHTTP(posterRec, httptest.NewRequest(http.MethodGet, arrivalSummary.PosterURL, nil))
	if posterRec.Code != http.StatusOK {
		t.Fatalf("GET signed poster_url status=%d body=%q", posterRec.Code, posterRec.Body.String())
	}
	if ct := posterRec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("expected image/jpeg, got %q", ct)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(posterRec.Body.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode poster: %v", err)
	}
	if decoded.Bounds().Dx() != 480 || decoded.Bounds().Dy() != 720 {
		t.Fatalf("poster bounds = %dx%d, want 480x720", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}

	// 5. Cross-library / cross-object attack: swapping posterBlobKey -> secretPosterKey (Library 3)
	// while keeping Arrival's ?ticket= MUST return 403 Forbidden on BOTH /blobs/ and /images/!
	_, rawQuery, _ := strings.Cut(arrivalSummary.PosterURL, "?")
	posterTok := ticket.ExtractQueryParam(rawQuery, ticket.QueryParam)
	if posterTok == "" {
		t.Fatalf("missing ticket param in %q", arrivalSummary.PosterURL)
	}
	for _, attackURL := range []string{
		"/media/v1/blobs/" + env.secretPosterKey + "?ticket=" + posterTok,
		"/media/v1/images/" + env.secretPosterKey + "?w=480&q=85&ticket=" + posterTok,
		"/media/v1/blobs/" + env.backdropBlobKey + "?ticket=" + posterTok,
		"/media/v1/images/" + env.backdropBlobKey + "?w=480&q=85&ticket=" + posterTok,
	} {
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, attackURL, nil))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cross-object replay %s status=%d, want 403", attackURL, rec.Code)
		}
	}

	// 6. Scoped b1 blob ticket MUST be rejected on non-blob asset routes.
	for _, assetPath := range []string{"/media/v1/assets/1/direct", "/media/v1/assets/501/direct"} {
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, assetPath+"?ticket="+posterTok, nil))
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("expected 401/403 when using b1 blob ticket on %s, got %d", assetPath, rec.Code)
		}
	}

	// 7. Revoking Alice's session via logout immediately invalidates the scoped b1 ticket (401).
	logoutRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/logout", loginResp.AccessToken, nil)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("logout status=%d", logoutRec.Code)
	}
	for _, revokedURL := range []string{
		arrivalSummary.PosterURL,
		"/media/v1/blobs/" + env.posterBlobKey + "?ticket=" + posterTok,
	} {
		rec := httptest.NewRecorder()
		env.mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, revokedURL, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 after session revocation for %s, got %d", revokedURL, rec.Code)
		}
	}
}

func TestPlaybackSessionGridInterlacedAndFontURLs(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	blobStore := blob.NewMemoryStore()
	fontBytes1 := []byte{0x00, 0x01, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04} // TTF magic
	fontKey1, _, err := blobStore.Put(context.Background(), bytes.NewReader(fontBytes1))
	if err != nil {
		t.Fatalf("put font1: %v", err)
	}
	fontBytes2 := []byte("OTTO-font-data")
	fontKey2, _, err := blobStore.Put(context.Background(), bytes.NewReader(fontBytes2))
	if err != nil {
		t.Fatalf("put font2: %v", err)
	}
	coverKey, _, err := blobStore.Put(context.Background(), bytes.NewReader([]byte("jpeg-cover")))
	if err != nil {
		t.Fatalf("put cover: %v", err)
	}

	catRepo := newStubCatalogRepo(t)
	catRepo.libs[1] = catalog.LibraryView{ID: 1, Name: "Anime", Kind: catalog.LibraryKindMovie, ItemCount: 1}
	summary := catalog.ItemSummary{
		ID:          202,
		LibraryID:   1,
		Kind:        catalog.KindMovie,
		Title:       "Interlaced Anime",
		SortTitle:   "Interlaced Anime",
		DurationMS:  120_000,
		AddedAtUnix: now.UnixMilli(),
	}
	catRepo.shards[1] = []catalog.ItemSummary{summary}
	catRepo.details[202] = &catalog.ItemDetail{
		ItemSummary: summary,
		Versions: []catalog.MediaVersion{
			{
				ID:        2001,
				ItemID:    202,
				Label:     "1080i",
				IsDefault: true,
				Assets: []catalog.MediaAsset{
					{
						ID:            601,
						VersionID:     2001,
						LibraryID:     1,
						RelPath:       "anime/1080i.mp4",
						Container:     "mp4",
						DurationMS:    120_000,
						BitrateBPS:    5_000_000,
						MediaRevision: 1,
						Status:        "active",
						Streams: []catalog.MediaStream{
							{AssetID: 601, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, IsInterlaced: true},
							{AssetID: 601, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
						Attachments: []catalog.MediaAttachment{
							{AssetID: 601, Filename: "SubFont.ttf", MimeType: "application/x-truetype-font", BlobKey: fontKey1},
							{AssetID: 601, Filename: "Heading.otf", MimeType: "font/otf", BlobKey: fontKey2},
							{AssetID: 601, Filename: "Duplicate.ttf", MimeType: "font/ttf", BlobKey: fontKey1},
							{AssetID: 601, Filename: "cover.jpg", MimeType: "image/jpeg", BlobKey: coverKey},
						},
					},
				},
			},
		},
	}

	catRepo.syncToPG(t)

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "viewer",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(context.Background()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		Revocations:    idSvc.RevocationCache(),
		DerivedBlobs:   blobStore,
		GridDurationMS: 2000,
		Now:            nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	h := apiv1.NewHandler(apiv1.Config{
		NodeID:         "node-p1-test",
		Identity:       idSvc,
		Catalog:        catSvc,
		MediaPlane:     mpSvc,
		GridDurationMS: 2000,
		Now:            nowFn,
	})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", h.Routes())
	mux.Handle("/media/v1/", mpSvc.Handler())

	loginRec := doJSON(t, mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "viewer",
		"password": "secret123",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp apiv1.LoginResponse
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)

	// 1. Capabilities and playback session MUST agree on GridDurationMS=2000.
	capRec := doJSON(t, mux, http.MethodGet, "/api/v1/playback/capabilities", loginResp.AccessToken, nil)
	var caps apiv1.CapabilitiesResponse
	_ = json.Unmarshal(capRec.Body.Bytes(), &caps)
	if caps.GridDurationMS != 2000 {
		t.Fatalf("capabilities GridDurationMS = %d, want 2000", caps.GridDurationMS)
	}

	// 2. Interlaced video forces Tier 3 transcode even on Direct-Play-capable MP4/H.264/AAC client,
	//    reports GridDurationMS=2000, and returns deduplicated signed font_urls for embedded fonts only.
	sessRec := doJSON(t, mux, http.MethodPost, "/api/v1/playback/sessions", loginResp.AccessToken, apiv1.CreatePlaybackSessionRequest{
		ItemID: 202,
		Client: playback.ClientCapability{
			Containers:       []string{"mp4"},
			VideoCodecs:      []string{"h264"},
			AudioCodecs:      []string{"aac"},
			MaxWidth:         1920,
			MaxHeight:        1080,
			MaxBitrateBPS:    20_000_000,
			MaxAudioChannels: 2,
			ClientASS:        true,
		},
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("session status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sess apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sess.Tier != playback.TierWindowTranscode {
		t.Fatalf("expected interlaced asset to plan TierWindowTranscode, got %s", sess.Tier)
	}
	if sess.GridDurationMS != 2000 {
		t.Fatalf("session GridDurationMS = %d, want 2000", sess.GridDurationMS)
	}
	if len(sess.FontURLs) != 2 {
		t.Fatalf("expected 2 deduplicated font_urls (skipping cover.jpg and duplicate), got %v", sess.FontURLs)
	}

	// Verify both font URLs serve HTTP 200 with exact font bytes via mediaplane blob route.
	wantBlobs := [][]byte{fontBytes1, fontBytes2}
	for i, fu := range sess.FontURLs {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, fu, nil))
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), wantBlobs[i]) {
			t.Fatalf("GET font_urls[%d] (%q) = (%d, %q), want (200, %q)", i, fu, rec.Code, rec.Body.Bytes(), wantBlobs[i])
		}
	}
}

func TestPlaybackSessionPerTrackSubtitleFontURLs(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	blobStore := blob.NewMemoryStore()
	assCHS := "[V4+ Styles]\nFormat: Name, Fontname\nStyle: Default,SubFont\n[Events]\nFormat: Style, Text\nDialogue: Default,字幕测试\n"
	assKey, _, err := blobStore.Put(context.Background(), strings.NewReader(assCHS))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	fontBytes1 := append([]byte{0x00, 0x01, 0x00, 0x00}, bytes.Repeat([]byte("A"), 2048)...)
	fontKey1, _, err := blobStore.Put(context.Background(), bytes.NewReader(fontBytes1))
	if err != nil {
		t.Fatalf("put font1: %v", err)
	}

	catRepo := newStubCatalogRepo(t)
	catRepo.libs[1] = catalog.LibraryView{ID: 1, Name: "Anime", Kind: catalog.LibraryKindMovie, ItemCount: 1}
	summary := catalog.ItemSummary{
		ID:          303,
		LibraryID:   1,
		Kind:        catalog.KindMovie,
		Title:       "Subsetted Anime",
		SortTitle:   "Subsetted Anime",
		DurationMS:  120_000,
		AddedAtUnix: now.UnixMilli(),
	}
	catRepo.shards[1] = []catalog.ItemSummary{summary}
	catRepo.details[303] = &catalog.ItemDetail{
		ItemSummary: summary,
		Versions: []catalog.MediaVersion{{
			ID: 3001, ItemID: 303, Label: "1080p", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: 701, VersionID: 3001, LibraryID: 1, RelPath: "anime/ep1.mp4",
				Container: "mp4", DurationMS: 120_000, BitrateBPS: 4_000_000, MediaRevision: 1, Status: "active",
				Streams: []catalog.MediaStream{
					{AssetID: 701, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
					{AssetID: 701, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
					{AssetID: 701, StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "zh", BlobKey: assKey, IsDefault: true},
					{AssetID: 701, StreamIndex: 3, Kind: "subtitle", Codec: "ass", Language: "en", BlobKey: assKey},
				},
				Attachments: []catalog.MediaAttachment{
					{AssetID: 701, Filename: "SubFont.ttf", MimeType: "font/ttf", BlobKey: fontKey1},
				},
			}},
		}},
	}
	catRepo.syncToPG(t)

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "animefan",
		Password:         "anime-password-123",
		Role:             identity.RoleAdmin,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(context.Background()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep1.mp4": []byte("mp4")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations:  idSvc.RevocationCache(),
		DerivedBlobs: blobStore,
		Assets: &staticTestAssetResolver{
			meta: mediaplane.AssetMeta{
				AssetID:       701,
				RelPath:       "anime/ep1.mp4",
				MediaRevision: 1,
				Subtitles:     []mediaplane.SubtitleMeta{{Index: 2, Codec: "ass", Language: "zh", BlobKey: assKey}},
				Attachments:   []mediaplane.AttachmentMeta{{Filename: "SubFont.ttf", MimeType: "font/ttf", BlobKey: fontKey1}},
			},
			backend: memBackend,
		},
		Now: nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	fakeWOFF2 := []byte("wOF2subset-ok")
	mpSvc.SetExternalFontSubsetter(func(_ context.Context, _ []byte, _ uint32, _ []uint32, _ string) ([]byte, string, error) {
		return fakeWOFF2, "font/woff2", nil
	})

	h := apiv1.NewHandler(apiv1.Config{
		NodeID:     "node-font-test",
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        nowFn,
	})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", h.Routes())
	mux.Handle("/media/v1/", mpSvc.Handler())

	loginRec := doJSON(t, mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "animefan",
		"password": "anime-password-123",
	})
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp apiv1.LoginResponse
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)

	subIdx := 2
	sessRec := doJSON(t, mux, http.MethodPost, "/api/v1/playback/sessions", loginResp.AccessToken, apiv1.CreatePlaybackSessionRequest{
		ItemID:          303,
		PreferredSubIdx: &subIdx,
		Client: playback.ClientCapability{
			Containers:       []string{"mp4"},
			VideoCodecs:      []string{"h264"},
			AudioCodecs:      []string{"aac"},
			MaxWidth:         1920,
			MaxHeight:        1080,
			MaxBitrateBPS:    20_000_000,
			MaxAudioChannels: 2,
			ClientASS:        true,
		},
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("session status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sess apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if len(sess.SubtitleTracks) != 2 || len(sess.SubtitleTracks[0].FontURLs) != 1 || len(sess.SubtitleTracks[1].FontURLs) != 0 {
		t.Fatalf("expected per-track font_urls only on selected ASS track 2 (and omitted on unselected track 3), got %+v", sess.SubtitleTracks)
	}
	if len(sess.FontURLs) != 1 {
		t.Fatalf("expected session-level fallback font_urls populated once, got %v", sess.FontURLs)
	}
	subFontURL := sess.SubtitleTracks[0].FontURLs[0]
	if !strings.Contains(subFontURL, "/media/v1/assets/701/sub/2/fonts/"+fontKey1) {
		t.Fatalf("unexpected per-track font URL: %q", subFontURL)
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, subFontURL, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" || !bytes.Equal(rec.Body.Bytes(), fakeWOFF2) {
		t.Fatalf("GET %q = (%d, %q, %q), want (200, font/woff2, %q)", subFontURL, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Bytes(), fakeWOFF2)
	}
}

type staticTestAssetResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r *staticTestAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func TestPlaybackSessionTicketGrantsAndProgressNotFound(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Create a capped user: AllowTranscode=true, AllowDownload=false, MaxBitrateBPS=4_000_000.
	allowTC := true
	if _, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "capped",
		Password:         "capped-password",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowDownload:    false,
		MaxBitrateBPS:    4_000_000,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser(capped): %v", err)
	}
	cappedTok, _, err := env.idSvc.Authenticate(ctx, "capped", "capped-password", "Web", "dev-cap", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(capped): %v", err)
	}

	// Bootstrap Tier 3 session (asset 501 is 8 Mbps, user cap is 4 Mbps).
	sessRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/sessions", cappedTok, map[string]any{
		"item_id":  101,
		"asset_id": 501,
		"client": map[string]any{
			"containers":   []string{"mp4"},
			"video_codecs": []string{"h264"},
			"audio_codecs": []string{"aac"},
		},
	})
	if sessRec.Code != http.StatusOK {
		t.Fatalf("bootstrap capped session status=%d body=%s", sessRec.Code, sessRec.Body.String())
	}
	var sess apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(sessRec.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sess.Tier != playback.TierWindowTranscode {
		t.Fatalf("expected TierWindowTranscode, got %s", sess.Tier)
	}

	// Ticket MUST block /direct bypass (AllowDirect=false) and forged higher-bitrate rung (20 Mbps).
	directRec := httptest.NewRecorder()
	env.mux.ServeHTTP(directRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/501/direct?ticket="+sess.Ticket, nil))
	if directRec.Code != http.StatusForbidden {
		t.Fatalf("capped transcode ticket /direct status=%d, want 403", directRec.Code)
	}
	forged20M := playback.EncodeProfileToken(playback.ProfileSpec{
		Label: "2160p-20m", VideoCodec: "hevc", AudioCodec: "aac",
		TargetWidth: 3840, TargetHeight: 2160, VideoBitrateBPS: 20_000_000,
		AudioChannels: 2, TargetBitDepth: 10, SelectedAudioIdx: 1, BurnSubtitleIdx: -1,
	})
	forgedRec := httptest.NewRecorder()
	env.mux.ServeHTTP(forgedRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/501/transcode/"+forged20M+"/main.m3u8?ticket="+sess.Ticket, nil))
	if forgedRec.Code != http.StatusForbidden {
		t.Fatalf("forged 20M profile status=%d, want 403", forgedRec.Code)
	}

	// Valid planned StreamURL returns 200 OK.
	okRec := httptest.NewRecorder()
	env.mux.ServeHTTP(okRec, httptest.NewRequest(http.MethodGet, sess.StreamURL, nil))
	if okRec.Code != http.StatusOK {
		t.Fatalf("planned StreamURL %s status=%d, want 200 (body=%s)", sess.StreamURL, okRec.Code, okRec.Body.String())
	}

	// POST /api/v1/playback/progress for a non-existent item MUST return 404 Not Found.
	notFoundRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/playback/progress", cappedTok, map[string]any{
		"item_id":     999999,
		"position_ms": 10_000,
	})
	if notFoundRec.Code != http.StatusNotFound {
		t.Fatalf("progress for missing item status=%d, want 404 (body=%s)", notFoundRec.Code, notFoundRec.Body.String())
	}
}

func TestCreatePlaybackSessionPlayableSegmentsWindowTicket(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// Seed a multi-episode physical file where Episode 2 maps to [30000ms, 60000ms)
	// of a 60s physical MP4 asset.
	const ep2ItemID int64 = 8202
	const sharedAssetID int64 = 9202
	catRepo := newStubCatalogRepo(t)
	catRepo.libs[1] = catalog.LibraryView{ID: 1, Name: "Shows", Kind: catalog.LibraryKindTV}
	catRepo.shards[1] = []catalog.ItemSummary{{
		ID: ep2ItemID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 2", SortTitle: "episode 2", DurationMS: 30_000,
	}}
	catRepo.details[ep2ItemID] = &catalog.ItemDetail{
		ItemSummary: catalog.ItemSummary{
			ID: ep2ItemID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 2", DurationMS: 30_000,
		},
		Versions: []catalog.MediaVersion{{
			ID: 82020, ItemID: ep2ItemID, Label: "1080p", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: sharedAssetID, VersionID: 82020, LibraryID: 1, RelPath: "shows/S01E01-E02.mp4",
				Container: "mp4", DurationMS: 60_000, BitrateBPS: 4_000_000, MediaRevision: 1, Status: "active",
				Streams: []catalog.MediaStream{
					{AssetID: sharedAssetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
					{AssetID: sharedAssetID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
				},
			}},
			Segments: []catalog.PlayableSegment{{
				VersionID: 82020, PartIndex: 0, AssetID: sharedAssetID, StartMS: 30_000, EndMS: 60_000,
			}},
		}},
	}
	catRepo.syncToPG(t)

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool), identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(nowFn))
	defer func() { _ = idSvc.Close() }()

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	userTok, _, err := idSvc.Authenticate(ctx, "viewer", "secret123", "Web", "dev1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	catSvc := catalog.NewService(catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("w"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	// GOPs start every four seconds. The shared source should not be opened to resolve the anchor.
	body := bytes.Repeat([]byte("m"), 256)
	segs := make([]mediaplane.RemuxSegmentEntry, 15)
	for i := range segs {
		segs[i] = mediaplane.RemuxSegmentEntry{
			Index:          i,
			StartMS:        int64(i) * 4000,
			EndMS:          int64(i+1) * 4000,
			KeyframeTimeMS: int64(i) * 4000,
		}
	}
	remuxIdx := &mediaplane.RemuxIndex{
		Container:        "mp4",
		DurationMS:       60000,
		GridMS:           4000,
		VideoStreamIndex: 0,
		VideoTrack: &mediaplane.RemuxVideoTrack{
			StreamIndex: 0,
			Codec:       "h264",
			CMAFMuxable: true,
			Timescale:   1000,
			Width:       1920,
			Height:      1080,
			CodecConfig: []byte{1, 100, 0, 40, 255, 225, 0, 4, 103, 100, 0, 40, 1, 0, 2, 104, 235},
		},
		AudioTracks: []mediaplane.RemuxAudioTrack{{
			StreamIndex: 1,
			Codec:       "aac",
			CMAFMuxable: true,
			Timescale:   48000,
			SampleRate:  48000,
			Channels:    2,
			SampleSize:  16,
			CodecConfig: []byte{0x11, 0x90},
		}},
		Segments: segs,
	}
	backend := storage.NewMemoryBackend()
	defer backend.Close()
	if err := backend.Put("shows/S01E01-E02.mp4", body, 0, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	assets := &staticTestAssetResolver{backend: backend, meta: mediaplane.AssetMeta{
		AssetID: sharedAssetID, MediaRevision: 1, Container: "mp4", RelPath: "shows/S01E01-E02.mp4", DurationMS: 60000, FileSize: int64(len(body)),
		Video: &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264"}, AudioTracks: []mediaplane.TrackMeta{{Index: 1, Codec: "aac"}},
	}}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Now:         nowFn,
		Assets:      assets,
		RemuxEngine: staticIndexRemuxEngine{idx: remuxIdx},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mpSvc.Close()
	handler := apiv1.NewHandler(apiv1.Config{Identity: idSvc, Catalog: catSvc, MediaPlane: mpSvc, Now: nowFn})
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", handler.Routes())

	rec := doJSON(t, mux, http.MethodPost, "/api/v1/playback/sessions", userTok, map[string]any{
		"item_id": ep2ItemID,
		"client": map[string]any{
			"containers":   []string{"mp4"},
			"video_codecs": []string{"h264"},
			"audio_codecs": []string{"aac"},
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/playback/sessions status=%d body=%s", rec.Code, rec.Body.String())
	}
	var sess apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &sess); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	if sess.Tier == playback.TierDirectPlay {
		t.Fatalf("sub-window PlayableSegment must bypass TierDirectPlay so [start_ms, end_ms) is enforced, got %s", sess.Tier)
	}
	if m := sess.NativeStream; sess.SourceStartMS != 30000 || m == nil || m.PrerollMS != 2000 || m.Video == nil || m.Audio == nil || m.Video.TimestampOffsetMS != -28000 || m.Audio.TimestampOffsetMS != -28000 {
		t.Fatalf("expected 28s anchor and 2s preroll for both tracks, got %+v", m)
	}
	if sess.DurationMS != 30_000 {
		t.Fatalf("expected windowed DurationMS=30000, got %d", sess.DurationMS)
	}
	claims, err := signer.VerifyPath(sess.Ticket, "/media/v1/assets/9202/remux/master.m3u8", now)
	if err != nil {
		t.Fatalf("VerifyPath ticket: %v", err)
	}
	if claims.SegmentStartMS != 30_000 || claims.SegmentEndMS != 60_000 {
		t.Fatalf("expected ticket window [30000, 60000), got [%d, %d)", claims.SegmentStartMS, claims.SegmentEndMS)
	}
}

type staticIndexRemuxEngine struct {
	idx *mediaplane.RemuxIndex
}

func (e staticIndexRemuxEngine) BuildIndex(_ context.Context, _ mediaplane.RemuxInput, _ int64, _ int, _ []int) (*mediaplane.RemuxIndex, error) {
	return e.idx, nil
}
func (e staticIndexRemuxEngine) BuildInit(context.Context, mediaplane.RemuxInput, int) ([]byte, error) {
	return nil, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) RemuxSegment(context.Context, mediaplane.RemuxInput, mediaplane.RemuxSegmentRequest) ([]byte, mediaplane.RemuxSegmentResult, error) {
	return nil, mediaplane.RemuxSegmentResult{}, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) RemuxSegmentToArena(context.Context, mediaplane.RemuxInput, mediaplane.RemuxSegmentRequest, *segcache.ArenaFile) (mediaplane.RemuxSegmentResult, error) {
	return mediaplane.RemuxSegmentResult{}, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) RemuxRawAudio(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest) ([]byte, mediaplane.RemuxRawAudioResult, error) {
	return nil, mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) RemuxRawAudioToArena(context.Context, mediaplane.RemuxInput, mediaplane.RemuxRawAudioRequest, *segcache.ArenaFile) (mediaplane.RemuxRawAudioResult, error) {
	return mediaplane.RemuxRawAudioResult{}, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) ExtractTextSubtitles(context.Context, mediaplane.RemuxInput, int, string, int64, int64) (mediaplane.ExtractTextSubsResult, error) {
	return mediaplane.ExtractTextSubsResult{}, cmaf.ErrUnsupported
}
func (e staticIndexRemuxEngine) ExtractPGSWindow(context.Context, mediaplane.RemuxInput, int, int64, int64) (mediaplane.ExtractPGSWindowResult, error) {
	return mediaplane.ExtractPGSWindowResult{}, cmaf.ErrUnsupported
}

func TestLibraryItemsMultiFacetFilteringAndValidation(t *testing.T) {
	env := setupTestEnv(t)
	tok, _, err := env.idSvc.Authenticate(context.Background(), "alice", "secret123", "Web", "dev-facet", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(alice): %v", err)
	}

	// 1. Unfiltered request stays on BrowseLibrary fast path without invoking QueryLongTail.
	fastRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?kind=movie&sort_by=added_at&desc=true&offset=0&limit=24", tok, nil)
	if fastRec.Code != http.StatusOK {
		t.Fatalf("unfiltered browse status=%d body=%s", fastRec.Code, fastRec.Body.String())
	}
	if env.catRepo.longTailCalls != 0 {
		t.Fatalf("expected 0 QueryLongTail calls for unfiltered browse, got %d", env.catRepo.longTailCalls)
	}

	// 2. Multi-facet query routes to QueryLongTail with every facet parsed and preserved.
	env.catRepo.longTailFn = func(_ catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
		return []catalog.ItemSummary{env.catRepo.shards[1][0]}, 1, nil
	}

	facetURL := "/api/v1/libraries/1/items?" +
		"kind=movie&sort_by=premiere_date&desc=true&offset=5&limit=20" +
		"&genre=Sci-Fi,Drama&genre=Thriller" +
		"&tag=4k,hdr&tag=remux" +
		"&year=2016,2017&year=2018" +
		"&year_min=2010&year_max=2019" +
		"&codec=HEVC&min_height=2160&max_height=4320&video_range=DV" +
		"&watched=false&favorite=true&starts_with=A"

	rec := doJSON(t, env.mux, http.MethodGet, facetURL, tok, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-facet browse status=%d body=%s", rec.Code, rec.Body.String())
	}

	var page apiv1.ItemPageResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode page: %v", err)
	}
	if page.Total != 1 || len(page.Items) != 1 || page.Offset != 5 || page.Limit != 20 {
		t.Fatalf("unexpected page response: %+v", page)
	}
	if !strings.HasPrefix(page.Items[0].PosterURL, "/media/v1/images/") {
		t.Fatalf("expected signed poster_url on filtered item, got %q", page.Items[0].PosterURL)
	}
	if env.catRepo.longTailCalls != 1 {
		t.Fatalf("expected 1 QueryLongTail call, got %d", env.catRepo.longTailCalls)
	}

	got := env.catRepo.lastLongTail
	if !slices.Equal(got.LibraryIDs, []int64{1}) {
		t.Fatalf("LibraryIDs = %v, want [1]", got.LibraryIDs)
	}
	if !slices.Equal(got.Kinds, []catalog.ItemKind{catalog.KindMovie}) {
		t.Fatalf("Kinds = %v, want [movie]", got.Kinds)
	}
	if !slices.Equal(got.Genres, []string{"Sci-Fi", "Drama", "Thriller"}) {
		t.Fatalf("Genres = %v, want [Sci-Fi Drama Thriller]", got.Genres)
	}
	if !slices.Equal(got.Tags, []string{"4k", "hdr", "remux"}) {
		t.Fatalf("Tags = %v, want [4k hdr remux]", got.Tags)
	}
	if !slices.Equal(got.Years, []int16{2016, 2017, 2018}) {
		t.Fatalf("Years = %v, want [2016 2017 2018]", got.Years)
	}
	if got.YearMin == nil || *got.YearMin != 2010 {
		t.Fatalf("YearMin = %v, want 2010", got.YearMin)
	}
	if got.YearMax == nil || *got.YearMax != 2019 {
		t.Fatalf("YearMax = %v, want 2019", got.YearMax)
	}
	if got.Codec != "hevc" {
		t.Fatalf("Codec = %q, want %q", got.Codec, "hevc")
	}
	if got.MinHeight != 2160 || got.MaxHeight != 4320 {
		t.Fatalf("Height bounds = [%d, %d], want [2160, 4320]", got.MinHeight, got.MaxHeight)
	}
	if got.VideoRange != catalog.VideoRangeDV {
		t.Fatalf("VideoRange = %q, want %q", got.VideoRange, catalog.VideoRangeDV)
	}
	if !got.AggregateSeriesHeight {
		t.Fatal("expected AggregateSeriesHeight=true when min_height or video_range is set")
	}
	if got.Watched == nil || *got.Watched != false {
		t.Fatalf("Watched = %v, want false", got.Watched)
	}
	if got.Favorite == nil || *got.Favorite != true {
		t.Fatalf("Favorite = %v, want true", got.Favorite)
	}
	if got.NameStartsWith != "A" {
		t.Fatalf("NameStartsWith = %q, want %q", got.NameStartsWith, "A")
	}
	if got.SortBy != catalog.SortByPremiereDate || !got.Desc || got.Offset != 5 || got.Limit != 20 {
		t.Fatalf("sort/page = (%s, %v, %d, %d), want (premiere_date, true, 5, 20)", got.SortBy, got.Desc, got.Offset, got.Limit)
	}

	// 3. Disallowed library returns 403 Forbidden even when multi-facet params are present.
	forbRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/3/items?genre=Sci-Fi&watched=false", tok, nil)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("restricted library filtered browse status=%d, want 403 (body=%s)", forbRec.Code, forbRec.Body.String())
	}
	if env.catRepo.longTailCalls != 1 {
		t.Fatalf("disallowed library must not invoke QueryLongTail; calls=%d", env.catRepo.longTailCalls)
	}

	// 4. Invalid query parameter values return 400 Bad Request.
	badQueries := []string{
		"year=notayear",
		"year=1799",
		"year=2201",
		"year=2020,1700",
		"year_min=1750",
		"year_max=2250",
		"year_min=2025&year_max=2020",
		"min_height=abc",
		"min_height=0",
		"min_height=-1080",
		"max_height=bad",
		"min_height=2160&max_height=1080",
		"video_range=foo",
		"watched=maybe",
		"favorite=yes",
	}
	for _, qs := range badQueries {
		badRec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?"+qs, tok, nil)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status=%d, want 400 (body=%s)", qs, badRec.Code, badRec.Body.String())
		}
	}
}

func TestSessionCookieAuthLoginMeEventsAndLogout(t *testing.T) {
	env := setupTestEnv(t)

	// 1. Login issues HttpOnly, SameSite=Lax goby_session cookie alongside Bearer response.
	loginBody := `{"username":"alice","password":"secret123","client_name":"web-player","device_id":"dev-cookie"}`
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("X-Forwarded-Proto", "https")
	loginRec := httptest.NewRecorder()
	env.mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", loginRec.Code, loginRec.Body.String())
	}

	var loginResp apiv1.LoginResponse
	if err := json.Unmarshal(loginRec.Body.Bytes(), &loginResp); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	var sessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == httpedge.SessionCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatalf("expected %s cookie on login response", httpedge.SessionCookieName)
	}
	if sessionCookie.Value != loginResp.AccessToken || !sessionCookie.HttpOnly || sessionCookie.SameSite != http.SameSiteLaxMode || sessionCookie.Path != "/" || !sessionCookie.Secure || sessionCookie.MaxAge <= 0 {
		t.Fatalf("unexpected session cookie: %+v", sessionCookie)
	}

	// 2. Cookie-authenticated GET /api/v1/auth/me succeeds with no Authorization header.
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	meReq.AddCookie(sessionCookie)
	meRec := httptest.NewRecorder()
	env.mux.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("cookie /auth/me status=%d body=%s", meRec.Code, meRec.Body.String())
	}
	var meResp apiv1.MeResponse
	if err := json.Unmarshal(meRec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if meResp.User.Username != "alice" || meResp.SessionID != loginResp.SessionID {
		t.Fatalf("unexpected /auth/me response: %+v", meResp)
	}

	// 3. Cookie-authenticated GET /api/v1/events succeeds without ?access_token=.
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatalf("new SSE req: %v", err)
	}
	sseReq.AddCookie(sessionCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("cookie SSE dial: %v", err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("cookie SSE status=%d, want 200", sseResp.StatusCode)
	}
	sc := bufio.NewScanner(sseResp.Body)
	var firstEvent apiv1.RealtimeEvent
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &firstEvent); err != nil {
				t.Fatalf("unmarshal SSE event: %v", err)
			}
			break
		}
	}
	sseCancel()
	if firstEvent.Type != apiv1.EventTypeConnected || firstEvent.SessionID != loginResp.SessionID {
		t.Fatalf("first cookie SSE event = %+v, want connected for session %d", firstEvent, loginResp.SessionID)
	}

	// 4. Explicit Authorization: Bearer header takes precedence over goby_session cookie.
	_, err = env.idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username: "bob",
		Password: "bobpassword",
		Role:     identity.RoleUser,
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}
	bobTok, _, err := env.idSvc.Authenticate(context.Background(), "bob", "bobpassword", "cli", "b1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth bob: %v", err)
	}
	precReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	precReq.AddCookie(sessionCookie)
	precReq.Header.Set("Authorization", "Bearer "+bobTok)
	precRec := httptest.NewRecorder()
	env.mux.ServeHTTP(precRec, precReq)
	if precRec.Code != http.StatusOK {
		t.Fatalf("precedence /auth/me status=%d body=%s", precRec.Code, precRec.Body.String())
	}
	var precResp apiv1.MeResponse
	if err := json.Unmarshal(precRec.Body.Bytes(), &precResp); err != nil {
		t.Fatalf("decode precedence me: %v", err)
	}
	if precResp.User.Username != "bob" {
		t.Fatalf("Bearer precedence resolved user=%q, want bob", precResp.User.Username)
	}

	// 5. Cross-origin cookie POST logout is rejected with 403 csrf_rejected.
	csrfLogoutReq := httptest.NewRequest(http.MethodPost, "https://goby.example.com/api/v1/auth/logout", nil)
	csrfLogoutReq.AddCookie(sessionCookie)
	csrfLogoutReq.Header.Set("Sec-Fetch-Site", "same-site")
	csrfLogoutReq.Header.Set("Origin", "https://other.example.com")
	csrfLogoutRec := httptest.NewRecorder()
	env.mux.ServeHTTP(csrfLogoutRec, csrfLogoutReq)
	if csrfLogoutRec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin cookie logout status=%d, want 403 (body=%s)", csrfLogoutRec.Code, csrfLogoutRec.Body.String())
	}

	// 6. Same-origin logout with cookie clears goby_session cookie and revokes the session.
	logoutReq := httptest.NewRequest(http.MethodPost, "https://goby.example.com/api/v1/auth/logout", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutReq.Header.Set("Sec-Fetch-Site", "same-origin")
	logoutReq.Header.Set("Origin", "https://goby.example.com")
	logoutRec := httptest.NewRecorder()
	env.mux.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusNoContent {
		t.Fatalf("cookie logout status=%d body=%s", logoutRec.Code, logoutRec.Body.String())
	}
	var clearedCookie *http.Cookie
	for _, c := range logoutRec.Result().Cookies() {
		if c.Name == httpedge.SessionCookieName {
			clearedCookie = c
		}
	}
	if clearedCookie == nil || clearedCookie.MaxAge >= 0 || !clearedCookie.HttpOnly || clearedCookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("expected cleared %s cookie on logout, got %+v", httpedge.SessionCookieName, clearedCookie)
	}

	afterReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	afterReq.AddCookie(sessionCookie)
	afterRec := httptest.NewRecorder()
	env.mux.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("post-logout cookie /auth/me status=%d, want 401", afterRec.Code)
	}
}
