package plex_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/compat"
	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- In-memory test doubles ---

type testCatalogRepo struct {
	mu      sync.RWMutex
	libs    []catalog.LibraryView
	shards  map[int64]catalog.LibraryShardData
	details map[int64]*catalog.ItemDetail
	states  map[int64]map[int64]catalog.UserItemSummary
}

func (r *testCatalogRepo) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.LibraryView, len(r.libs))
	copy(out, r.libs)
	return out, nil
}

func (r *testCatalogRepo) LoadLibraryShard(_ context.Context, libraryID int64) (catalog.LibraryShardData, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sh, ok := r.shards[libraryID]
	if !ok {
		return catalog.LibraryShardData{}, catalog.ErrNotFound
	}
	return sh, nil
}

func (r *testCatalogRepo) LoadUserState(_ context.Context, userID int64) (map[int64]catalog.UserItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.states[userID]
	out := make(map[int64]catalog.UserItemSummary, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out, nil
}

func (r *testCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.details[itemID]
	if !ok {
		return nil, catalog.ErrNotFound
	}
	cp := *d
	return &cp, nil
}

func (r *testCatalogRepo) QueryLongTail(_ context.Context, _ catalog.UserAccess, _ catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *testCatalogRepo) QueryLibraryFallback(_ context.Context, _ catalog.UserAccess, _ int64, _ catalog.ItemKind, _ catalog.SortField, _ bool, _, _ int) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

type testAssetResolver struct {
	mu      sync.RWMutex
	assets  map[int64]mediaplane.AssetMeta
	backend storage.Backend
}

func (r *testAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	m, ok := r.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return m, r.backend, nil
}

type testTranscoder struct{}

func (testTranscoder) EnsureSegment(_ context.Context, req mediaplane.TranscodeRequest) ([]byte, error) {
	return []byte(fmt.Sprintf("tc:%s:%s:seg=%d", req.Mode, req.ProfileHash, req.SegmentIndex)), nil
}

func (testTranscoder) ServeProgressive(_ context.Context, w http.ResponseWriter, _ *http.Request, _ mediaplane.ProgressiveRequest) error {
	w.WriteHeader(http.StatusOK)
	return nil
}

// --- Test harness ---

type plexTestEnv struct {
	adapter     *plex.Adapter
	handler     http.Handler
	identitySvc *identity.Service
	catalogSvc  *catalog.Service
	playstate   *playstate.Service
	mediaPlane  *mediaplane.Service
	token       string
	userID      int64
	posterKey   string
	mp4Bytes    []byte
	nowUnix     atomic.Int64
}

func newPlexTestEnv(t *testing.T) *plexTestEnv {
	t.Helper()

	env := &plexTestEnv{}
	env.nowUnix.Store(1700000100)
	nowFn := func() time.Time { return time.Unix(env.nowUnix.Load(), 0).UTC() }

	// 1. Identity service + authenticated user.
	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, nil, identity.WithBcryptCost(4), identity.WithClock(nowFn))
	t.Cleanup(func() { _ = idSvc.Close() })

	allowTC := true
	user, err := idSvc.CreateUser(context.Background(), identity.CreateUserInput{
		Username:         "alice",
		Password:         "secret-pass",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	rawTok, _, err := idSvc.Authenticate(context.Background(), "alice", "secret-pass", "Infuse", "appletv-1", "plex", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// 2. Blob store with sample JPEG poster.
	blobStore := blob.NewMemoryStore()
	posterBytes := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xFF, 0xD9}
	posterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("blob Put: %v", err)
	}

	// 3. Synthetic MP4 asset & storage backend.
	mp4Bytes := buildSyntheticAVMP4()
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/interstellar.mp4": mp4Bytes,
		"movies/bluray.mp4":       mp4Bytes,
		"movies/highbitrate.mp4":  mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memStore.Close() })

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	resolver := &testAssetResolver{
		backend: memStore,
		assets: map[int64]mediaplane.AssetMeta{
			9001: {
				AssetID:       9001,
				ItemID:        100,
				LibraryID:     1,
				RelPath:       "movies/interstellar.mp4",
				FileSize:      int64(len(mp4Bytes)),
				Container:     "mp4",
				DurationMS:    8000,
				MediaRevision: 1,
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Title: "AAC Stereo", Channels: 2, IsDefault: true}},
			},
			9002: {
				AssetID:       9002,
				ItemID:        101,
				LibraryID:     1,
				RelPath:       "movies/bluray.mp4",
				FileSize:      int64(len(mp4Bytes)),
				Container:     "mp4",
				DurationMS:    8000,
				MediaRevision: 1,
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "truehd", Language: "eng", Title: "TrueHD 7.1", Channels: 8, IsDefault: true}},
			},
			9003: {
				AssetID:       9003,
				ItemID:        102,
				LibraryID:     1,
				RelPath:       "movies/highbitrate.mp4",
				FileSize:      int64(len(mp4Bytes)),
				Container:     "mp4",
				DurationMS:    20000,
				MediaRevision: 1,
				AudioTracks:   []mediaplane.TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
			},
		},
	}

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
		Assets:      resolver,
		Blobs:       blobStore,
		Transcoder:  testTranscoder{},
		Now:         nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	// 4. Catalog fixtures (Movies lib 1, TV lib 2, Restricted lib 3).
	movie100 := catalog.ItemSummary{
		ID: 100, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Interstellar", SortTitle: "Interstellar",
		ReleaseYear: 2014, PremiereDate: "2014-11-07", CommunityRating: 8.7,
		AddedAtUnix: 1700000001000, PosterBlobKey: posterKey, DurationMS: 8000,
	}
	movie101 := catalog.ItemSummary{
		ID: 101, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "Bluray Demo", SortTitle: "Bluray Demo",
		ReleaseYear: 2024, PremiereDate: "2024-05-01", CommunityRating: 8.1,
		AddedAtUnix: 1700000002000, DurationMS: 8000,
	}
	movie102 := catalog.ItemSummary{
		ID: 102, LibraryID: 1, Kind: catalog.KindMovie,
		Title: "三体电影", SortTitle: "三体电影",
		ReleaseYear: 2025, PremiereDate: "2025-01-01", CommunityRating: 8.9,
		AddedAtUnix: 1700000003000, DurationMS: 20000,
	}

	series200 := catalog.ItemSummary{
		ID: 200, LibraryID: 2, Kind: catalog.KindSeries,
		Title: "Severance", SortTitle: "Severance", ReleaseYear: 2022,
		AddedAtUnix: 1700000004000, PosterBlobKey: posterKey,
	}
	season201 := catalog.ItemSummary{
		ID: 201, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 1", SortTitle: "Season 01",
		SeriesID: 200, ParentID: 200, GroupNum: 1, AddedAtUnix: 1700000004000,
	}
	ep202 := catalog.ItemSummary{
		ID: 202, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Good News About Hell", SortTitle: "Good News About Hell",
		SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 1,
		DurationMS: 3000000, AddedAtUnix: 1700000004000,
	}
	ep203 := catalog.ItemSummary{
		ID: 203, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Half Loop", SortTitle: "Half Loop",
		SeriesID: 200, ParentID: 201, GroupNum: 1, ItemNum: 2,
		DurationMS: 3000000, AddedAtUnix: 1700000005000,
	}

	series300 := catalog.ItemSummary{
		ID: 300, LibraryID: 2, Kind: catalog.KindSeries,
		Title: "Andor", SortTitle: "Andor", ReleaseYear: 2022,
		AddedAtUnix: 1700000006000,
	}
	season301 := catalog.ItemSummary{
		ID: 301, LibraryID: 2, Kind: catalog.KindSeason,
		Title: "Season 1", SortTitle: "Season 01",
		SeriesID: 300, ParentID: 300, GroupNum: 1, AddedAtUnix: 1700000006000,
	}
	ep302 := catalog.ItemSummary{
		ID: 302, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "Kassa", SortTitle: "Kassa",
		SeriesID: 300, ParentID: 301, GroupNum: 1, ItemNum: 1,
		DurationMS: 2400000, AddedAtUnix: 1700000006000,
	}
	ep303 := catalog.ItemSummary{
		ID: 303, LibraryID: 2, Kind: catalog.KindEpisode,
		Title: "That Would Be Me", SortTitle: "That Would Be Me",
		SeriesID: 300, ParentID: 301, GroupNum: 1, ItemNum: 2,
		DurationMS: 2400000, AddedAtUnix: 1700000007000,
	}

	secretMovie := catalog.ItemSummary{
		ID: 400, LibraryID: 3, Kind: catalog.KindMovie,
		Title: "Restricted Film", SortTitle: "Restricted Film",
		AddedAtUnix: 1700000008000, DurationMS: 5000,
	}

	libMovies := catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 3}
	libTV := catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 8}
	libSecret := catalog.LibraryView{ID: 3, Name: "Private", Kind: catalog.LibraryKindMovie, ItemCount: 1}

	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{libMovies, libTV, libSecret},
		shards: map[int64]catalog.LibraryShardData{
			1: {Library: libMovies, Items: []catalog.ItemSummary{movie100, movie101, movie102}},
			2: {Library: libTV, Items: []catalog.ItemSummary{series200, season201, ep202, ep203, series300, season301, ep302, ep303}},
			3: {Library: libSecret, Items: []catalog.ItemSummary{secretMovie}},
		},
		details: map[int64]*catalog.ItemDetail{
			100: {
				ItemSummary: movie100,
				Overview:    "A team of explorers travel through a wormhole in space.",
				Tagline:     "Mankind was born on Earth. It was never meant to die here.",
				Genres:      []string{"Sci-Fi", "Drama"},
				Studios:     []string{"Paramount"},
				ExternalIDs: map[string]string{"tmdb": "157336", "imdb": "tt0816692"},
				Entities: []catalog.EntityCredit{
					{EntityID: 1, Kind: "person", Name: "Christopher Nolan", Role: "Director"},
					{EntityID: 2, Kind: "person", Name: "Matthew McConaughey", Role: "Actor", CharacterName: "Cooper"},
				},
				Markers: []catalog.MediaMarker{
					{AssetID: 9001, Kind: "credits", StartMS: 7000, EndMS: 8000},
				},
				Versions: []catalog.MediaVersion{
					{
						ID: 5001, ItemID: 100, Label: "720p H.264", IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID: 9001, VersionID: 5001, LibraryID: 1,
								RelPath: "movies/interstellar.mp4", FileSize: int64(len(mp4Bytes)),
								Container: "mp4", DurationMS: 8000, BitrateBPS: 4_000_000, MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{AssetID: 9001, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1280, Height: 720, BitDepth: 8},
									{AssetID: 9001, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "eng", IsDefault: true},
								},
							},
						},
					},
				},
			},
			101: {
				ItemSummary: movie101,
				Versions: []catalog.MediaVersion{
					{
						ID: 5002, ItemID: 101, Label: "TrueHD Hybrid", IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID: 9002, VersionID: 5002, LibraryID: 1,
								RelPath: "movies/bluray.mp4", FileSize: int64(len(mp4Bytes)),
								Container: "mp4", DurationMS: 8000, BitrateBPS: 8_000_000, MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{AssetID: 9002, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1280, Height: 720, BitDepth: 8},
									{AssetID: 9002, StreamIndex: 1, Kind: "audio", Codec: "truehd", Channels: 8, SampleRate: 48000, Language: "eng", IsDefault: true},
								},
							},
						},
					},
				},
			},
			102: {
				ItemSummary: movie102,
				Versions: []catalog.MediaVersion{
					{
						ID: 5003, ItemID: 102, Label: "4K High Bitrate", IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID: 9003, VersionID: 5003, LibraryID: 1,
								RelPath: "movies/highbitrate.mp4", FileSize: int64(len(mp4Bytes)),
								Container: "mp4", DurationMS: 20000, BitrateBPS: 40_000_000, MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{AssetID: 9003, StreamIndex: 0, Kind: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
									{AssetID: 9003, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, SampleRate: 48000, Language: "zho", IsDefault: true},
								},
							},
						},
					},
				},
			},
		},
		states: map[int64]map[int64]catalog.UserItemSummary{
			user.ID: {
				// Resume #1 (newest): ep303 at t=5000
				303: {Watched: false, PositionMS: 600_000, LastPlayedUnix: 5000},
				// NextUp #1 (middle): ep202 watched at t=4000 -> ep203 NextUp with LastPlayedUnix=4000
				202: {Watched: true, PlayCount: 1, LastPlayedUnix: 4000},
				// Resume #2 (oldest): movie100 at t=3000
				100: {Watched: false, PositionMS: 2000, LastPlayedUnix: 3000},
				// Prior watched episode of series 300 (does not produce NextUp because ep303 is in-progress Resume)
				302: {Watched: true, PlayCount: 1, LastPlayedUnix: 2000},
			},
		},
	}

	catIdx := catalog.NewIndex(catalog.DefaultIndexConfig())
	catSvc := catalog.NewService(catIdx, catRepo)
	if err := catSvc.RefreshAll(context.Background()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// 5. Playstate service wired synchronously via OnDelta to catalog CQRS index for Read-Your-Writes.
	psStore := playstate.NewMemoryStore()
	psSvc := playstate.NewService(psStore, nil, playstate.Config{NodeID: "test-node"})
	psSvc.OnDelta(func(st playstate.ItemState) {
		catSvc.ApplyPlaystate(st.UserID, st.ItemID, catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: st.LastPlayedUnix,
		})
	})

	adapter := plex.NewAdapter(plex.Config{
		MachineIdentifier: "goby-test-server-id",
		FriendlyName:      "Goby Test Plex",
		Version:           "1.41.0-test",
		Identity:          idSvc,
		Catalog:           catSvc,
		Playstate:         psSvc,
		MediaPlane:        mpSvc,
		Now:               nowFn,
	})

	env.adapter = adapter
	env.handler = adapter.Handler()
	env.identitySvc = idSvc
	env.catalogSvc = catSvc
	env.playstate = psSvc
	env.mediaPlane = mpSvc
	env.token = rawTok
	env.userID = user.ID
	env.posterKey = posterKey
	env.mp4Bytes = mp4Bytes
	return env
}

func (e *plexTestEnv) doReq(method, target string, accept string, useQueryToken bool, extraHeaders map[string]string) *httptest.ResponseRecorder {
	if useQueryToken && e.token != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target += sep + "X-Plex-Token=" + e.token
	}
	req := httptest.NewRequest(method, target, nil)
	if !useQueryToken && e.token != "" {
		req.Header.Set("X-Plex-Token", e.token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

// --- Tests ---

func TestAdapterContractAndLifecycle(t *testing.T) {
	env := newPlexTestEnv(t)
	var a compat.Adapter = env.adapter
	if a.Name() != "plex" {
		t.Fatalf("Name() = %q, want plex", a.Name())
	}
	if a.DefaultListenAddr() != ":32400" {
		t.Fatalf("DefaultListenAddr() = %q, want :32400", a.DefaultListenAddr())
	}
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := a.Start(context.Background()); err == nil {
		t.Fatal("expected Start after Close to return error")
	}
}

func TestIdentityRootAndAuthMiddleware(t *testing.T) {
	env := newPlexTestEnv(t)

	// 1. /identity works without auth in XML (default).
	req := httptest.NewRequest(http.MethodGet, "/identity", nil)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /identity XML status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/xml") {
		t.Fatalf("GET /identity Content-Type=%q, want application/xml", ct)
	}
	var xmlIdent struct {
		XMLName           xml.Name `xml:"MediaContainer"`
		MachineIdentifier string   `xml:"machineIdentifier,attr"`
		FriendlyName      string   `xml:"friendlyName,attr"`
		Version           string   `xml:"version,attr"`
		MyPlex            int      `xml:"myPlex,attr"`
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &xmlIdent); err != nil {
		t.Fatalf("unmarshal /identity XML: %v\n%s", err, rec.Body.String())
	}
	if xmlIdent.MachineIdentifier != "goby-test-server-id" || xmlIdent.FriendlyName != "Goby Test Plex" || xmlIdent.Version != "1.41.0-test" || xmlIdent.MyPlex != 0 {
		t.Fatalf("unexpected /identity XML: %+v", xmlIdent)
	}
	if !strings.Contains(rec.Body.String(), `myPlex="0"`) {
		t.Fatalf("expected explicit myPlex=\"0\" in XML: %s", rec.Body.String())
	}

	// 2. /identity works in JSON when Accept: application/json.
	reqJSON := httptest.NewRequest(http.MethodGet, "/identity", nil)
	reqJSON.Header.Set("Accept", "application/json")
	recJSON := httptest.NewRecorder()
	env.handler.ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /identity JSON status=%d", recJSON.Code)
	}
	if ct := recJSON.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /identity JSON Content-Type=%q", ct)
	}
	var jsonIdent struct {
		MediaContainer struct {
			MachineIdentifier string `json:"machineIdentifier"`
			FriendlyName      string `json:"friendlyName"`
			Version           string `json:"version"`
			MyPlex            *int   `json:"myPlex"`
		} `json:"MediaContainer"`
	}
	if err := json.Unmarshal(recJSON.Body.Bytes(), &jsonIdent); err != nil {
		t.Fatalf("unmarshal /identity JSON: %v", err)
	}
	if jsonIdent.MediaContainer.MachineIdentifier != "goby-test-server-id" || jsonIdent.MediaContainer.MyPlex == nil || *jsonIdent.MediaContainer.MyPlex != 0 {
		t.Fatalf("unexpected /identity JSON: %+v", jsonIdent)
	}

	// 3. Protected routes reject missing/invalid tokens.
	unauthRec := httptest.NewRecorder()
	env.handler.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/library/sections", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	badTokReq := httptest.NewRequest(http.MethodGet, "/library/sections", nil)
	badTokReq.Header.Set("X-Plex-Token", "invalid-token")
	badTokRec := httptest.NewRecorder()
	env.handler.ServeHTTP(badTokRec, badTokReq)
	if badTokRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with bad token, got %d", badTokRec.Code)
	}

	// 4. GET / accepts query param X-Plex-Token.
	rootRec := env.doReq(http.MethodGet, "/", "application/json", true, nil)
	if rootRec.Code != http.StatusOK {
		t.Fatalf("GET / status=%d body=%s", rootRec.Code, rootRec.Body.String())
	}
	if !strings.Contains(rootRec.Body.String(), `"machineIdentifier":"goby-test-server-id"`) || !strings.Contains(rootRec.Body.String(), `"myPlex":0`) {
		t.Fatalf("unexpected GET / JSON: %s", rootRec.Body.String())
	}
}

func TestDualXMLAndJSONSectionsBrowseMetadataChildrenAndSearch(t *testing.T) {
	env := newPlexTestEnv(t)

	// 1. /library/sections in XML and JSON (verifying RBAC hides library 3).
	for _, accept := range []string{"", "application/json"} {
		rec := env.doReq(http.MethodGet, "/library/sections", accept, false, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /library/sections accept=%q status=%d", accept, rec.Code)
		}
		if accept == "application/json" {
			var envJSON struct {
				MediaContainer plex.MediaContainer `json:"MediaContainer"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &envJSON); err != nil {
				t.Fatalf("unmarshal sections JSON: %v", err)
			}
			if envJSON.MediaContainer.Size != 2 || len(envJSON.MediaContainer.Directory) != 2 {
				t.Fatalf("expected 2 authorized sections, got %+v", envJSON.MediaContainer.Directory)
			}
		} else {
			var envXML struct {
				XMLName   xml.Name             `xml:"MediaContainer"`
				Size      int                  `xml:"size,attr"`
				Directory []plex.PlexDirectory `xml:"Directory"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &envXML); err != nil {
				t.Fatalf("unmarshal sections XML: %v", err)
			}
			if envXML.Size != 2 || len(envXML.Directory) != 2 {
				t.Fatalf("expected 2 XML sections, got %+v", envXML.Directory)
			}
		}
	}

	// 2. /library/sections/1/all with Plex pagination headers.
	pageRec := env.doReq(http.MethodGet, "/library/sections/1/all", "application/json", false, map[string]string{
		"X-Plex-Container-Start": "1",
		"X-Plex-Container-Size":  "2",
	})
	if pageRec.Code != http.StatusOK {
		t.Fatalf("GET /library/sections/1/all status=%d body=%s", pageRec.Code, pageRec.Body.String())
	}
	var pageJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(pageRec.Body.Bytes(), &pageJSON); err != nil {
		t.Fatalf("unmarshal section all JSON: %v", err)
	}
	if pageJSON.MediaContainer.TotalSize != 3 || pageJSON.MediaContainer.Offset != 1 || pageJSON.MediaContainer.Size != 2 {
		t.Fatalf("unexpected pagination metadata: total=%d offset=%d size=%d",
			pageJSON.MediaContainer.TotalSize, pageJSON.MediaContainer.Offset, pageJSON.MediaContainer.Size)
	}

	// Restricted section 3 returns 403.
	forbRec := env.doReq(http.MethodGet, "/library/sections/3/all", "application/json", false, nil)
	if forbRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for restricted section 3, got %d", forbRec.Code)
	}

	// 3. /library/metadata/{ratingKey} using canonical int64 PK directly (XML + JSON).
	metaXMLRec := env.doReq(http.MethodGet, "/library/metadata/100", "", false, nil)
	if metaXMLRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata/100 XML status=%d", metaXMLRec.Code)
	}
	var metaXML struct {
		XMLName xml.Name `xml:"MediaContainer"`
		Size    int      `xml:"size,attr"`
		Videos  []struct {
			RatingKey string           `xml:"ratingKey,attr"`
			Title     string           `xml:"title,attr"`
			Summary   string           `xml:"summary,attr"`
			Media     []plex.PlexMedia `xml:"Media"`
		} `xml:"Video"`
	}
	if err := xml.Unmarshal(metaXMLRec.Body.Bytes(), &metaXML); err != nil {
		t.Fatalf("unmarshal metadata XML: %v\n%s", err, metaXMLRec.Body.String())
	}
	if metaXML.Size != 1 || len(metaXML.Videos) != 1 || metaXML.Videos[0].RatingKey != "100" || metaXML.Videos[0].Title != "Interstellar" {
		t.Fatalf("unexpected metadata XML: %+v", metaXML)
	}
	if len(metaXML.Videos[0].Media) != 1 || len(metaXML.Videos[0].Media[0].Part) != 1 || metaXML.Videos[0].Media[0].Part[0].Key != "/library/parts/9001/file" {
		t.Fatalf("unexpected Media/Part in metadata XML: %+v", metaXML.Videos[0].Media)
	}

	metaJSONRec := env.doReq(http.MethodGet, "/library/metadata/100", "application/json", false, nil)
	if metaJSONRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata/100 JSON status=%d", metaJSONRec.Code)
	}
	var metaJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(metaJSONRec.Body.Bytes(), &metaJSON); err != nil {
		t.Fatalf("unmarshal metadata JSON: %v", err)
	}
	if len(metaJSON.MediaContainer.Metadata) != 1 || metaJSON.MediaContainer.Metadata[0].RatingKey != "100" || len(metaJSON.MediaContainer.Metadata[0].Guid) != 2 {
		t.Fatalf("unexpected metadata JSON: %+v", metaJSON.MediaContainer.Metadata)
	}

	// 4. /library/metadata/{ratingKey}/children (Series -> Seasons -> Episodes).
	seasonsRec := env.doReq(http.MethodGet, "/library/metadata/200/children", "application/json", false, nil)
	if seasonsRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata/200/children status=%d", seasonsRec.Code)
	}
	var seasonsJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(seasonsRec.Body.Bytes(), &seasonsJSON); err != nil {
		t.Fatalf("unmarshal seasons JSON: %v", err)
	}
	if len(seasonsJSON.MediaContainer.Metadata) != 1 || seasonsJSON.MediaContainer.Metadata[0].RatingKey != "201" || seasonsJSON.MediaContainer.Metadata[0].Type != "season" {
		t.Fatalf("unexpected seasons children: %+v", seasonsJSON.MediaContainer.Metadata)
	}

	epsRec := env.doReq(http.MethodGet, "/library/metadata/201/children", "application/json", false, nil)
	if epsRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata/201/children status=%d", epsRec.Code)
	}
	var epsJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(epsRec.Body.Bytes(), &epsJSON); err != nil {
		t.Fatalf("unmarshal episodes JSON: %v", err)
	}
	if len(epsJSON.MediaContainer.Metadata) != 2 || epsJSON.MediaContainer.Metadata[0].RatingKey != "202" || epsJSON.MediaContainer.Metadata[1].RatingKey != "203" {
		t.Fatalf("unexpected episode children: %+v", epsJSON.MediaContainer.Metadata)
	}

	// 5. /search (EN + CJK, XML + JSON).
	searchXMLRec := env.doReq(http.MethodGet, "/search?query=Interstellar", "", false, nil)
	if searchXMLRec.Code != http.StatusOK || !strings.Contains(searchXMLRec.Body.String(), `ratingKey="100"`) {
		t.Fatalf("GET /search XML failed: %d %s", searchXMLRec.Code, searchXMLRec.Body.String())
	}

	searchCJKRec := env.doReq(http.MethodGet, "/search?query=%E4%B8%89%E4%BD%93", "application/json", false, nil)
	if searchCJKRec.Code != http.StatusOK {
		t.Fatalf("GET /search CJK JSON status=%d", searchCJKRec.Code)
	}
	var searchJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(searchCJKRec.Body.Bytes(), &searchJSON); err != nil {
		t.Fatalf("unmarshal search JSON: %v", err)
	}
	if len(searchJSON.MediaContainer.Metadata) != 1 || searchJSON.MediaContainer.Metadata[0].RatingKey != "102" {
		t.Fatalf("unexpected CJK search results: %+v", searchJSON.MediaContainer.Metadata)
	}
}

func TestContinueWatchingMergeOrderXMLAndJSON(t *testing.T) {
	env := newPlexTestEnv(t)

	// Expected exact O(k) merge of Resume [303 (t=5000), 100 (t=3000)] + NextUp [203 (t=4000)]:
	// Order MUST be: 303 (t=5000), 203 (t=4000), 100 (t=3000).
	wantOrder := []string{"303", "203", "100"}

	// JSON verification.
	recJSON := env.doReq(http.MethodGet, "/hubs/continueWatching", "application/json", false, nil)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /hubs/continueWatching JSON status=%d body=%s", recJSON.Code, recJSON.Body.String())
	}
	var cwJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(recJSON.Body.Bytes(), &cwJSON); err != nil {
		t.Fatalf("unmarshal continueWatching JSON: %v", err)
	}
	if len(cwJSON.MediaContainer.Hub) != 1 || cwJSON.MediaContainer.Hub[0].HubIdentifier != "home.continue" {
		t.Fatalf("unexpected hubs JSON: %+v", cwJSON.MediaContainer.Hub)
	}
	items := cwJSON.MediaContainer.Hub[0].Metadata
	if len(items) != len(wantOrder) {
		t.Fatalf("expected %d Continue Watching items, got %d: %+v", len(wantOrder), len(items), items)
	}
	for i, wantRK := range wantOrder {
		if items[i].RatingKey != wantRK {
			t.Fatalf("JSON Continue Watching[%d]: got ratingKey=%q (lastViewedAt=%d), want %q",
				i, items[i].RatingKey, items[i].LastViewedAt, wantRK)
		}
	}

	// XML verification.
	recXML := env.doReq(http.MethodGet, "/hubs/continueWatching", "", false, nil)
	if recXML.Code != http.StatusOK {
		t.Fatalf("GET /hubs/continueWatching XML status=%d", recXML.Code)
	}
	var cwXML struct {
		XMLName xml.Name `xml:"MediaContainer"`
		Hubs    []struct {
			HubIdentifier string `xml:"hubIdentifier,attr"`
			Title         string `xml:"title,attr"`
			Videos        []struct {
				RatingKey    string `xml:"ratingKey,attr"`
				LastViewedAt int64  `xml:"lastViewedAt,attr"`
			} `xml:"Video"`
		} `xml:"Hub"`
	}
	if err := xml.Unmarshal(recXML.Body.Bytes(), &cwXML); err != nil {
		t.Fatalf("unmarshal continueWatching XML: %v\n%s", err, recXML.Body.String())
	}
	if len(cwXML.Hubs) != 1 || len(cwXML.Hubs[0].Videos) != len(wantOrder) {
		t.Fatalf("unexpected Continue Watching XML: %+v", cwXML)
	}
	for i, wantRK := range wantOrder {
		if cwXML.Hubs[0].Videos[i].RatingKey != wantRK {
			t.Fatalf("XML Continue Watching[%d]: got ratingKey=%q, want %q", i, cwXML.Hubs[0].Videos[i].RatingKey, wantRK)
		}
	}

	// /hubs also contains Continue Watching + Recently Added.
	hubsRec := env.doReq(http.MethodGet, "/hubs", "application/json", false, nil)
	if hubsRec.Code != http.StatusOK {
		t.Fatalf("GET /hubs status=%d", hubsRec.Code)
	}
	var hubsJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(hubsRec.Body.Bytes(), &hubsJSON); err != nil {
		t.Fatalf("unmarshal /hubs JSON: %v", err)
	}
	if len(hubsJSON.MediaContainer.Hub) < 2 || hubsJSON.MediaContainer.Hub[0].HubIdentifier != "home.continue" {
		t.Fatalf("expected Continue Watching + Recently Added hubs, got %+v", hubsJSON.MediaContainer.Hub)
	}
}

func TestTimelineReadYourWritesAndScrobble(t *testing.T) {
	env := newPlexTestEnv(t)

	// 1. Report playing heartbeat on movie 101 (t=1700000100 > all seed timestamps) -> immediately tops Continue Watching.
	hbRec := env.doReq(http.MethodGet, "/:/timeline?ratingKey=101&state=playing&time=3200&duration=8000", "application/json", false, nil)
	if hbRec.Code != http.StatusOK {
		t.Fatalf("GET /:/timeline playing status=%d body=%s", hbRec.Code, hbRec.Body.String())
	}

	cw1 := fetchContinueWatchingJSON(t, env)
	if len(cw1) == 0 || cw1[0].RatingKey != "101" || cw1[0].ViewOffset != 3200 {
		t.Fatalf("expected movie 101 at top of Continue Watching with viewOffset=3200, got %+v", cw1)
	}

	// 2. Report stopped at 95% on movie 101 -> marks watched synchronously and removes from Continue Watching!
	env.nowUnix.Add(10)
	stopRec := env.doReq(http.MethodGet, "/:/timeline?ratingKey=101&state=stopped&time=7600&duration=8000", "application/json", false, nil)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("GET /:/timeline stopped status=%d body=%s", stopRec.Code, stopRec.Body.String())
	}

	cw2 := fetchContinueWatchingJSON(t, env)
	for _, item := range cw2 {
		if item.RatingKey == "101" {
			t.Fatalf("expected completed movie 101 to leave Continue Watching, still present: %+v", item)
		}
	}

	// Verify movie 101 metadata now reports ViewCount >= 1 and ViewOffset == 0.
	metaRec := env.doReq(http.MethodGet, "/library/metadata/101", "application/json", false, nil)
	var metaJSON struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(metaRec.Body.Bytes(), &metaJSON); err != nil {
		t.Fatalf("unmarshal metadata 101: %v", err)
	}
	if metaJSON.MediaContainer.Metadata[0].ViewCount < 1 || metaJSON.MediaContainer.Metadata[0].ViewOffset != 0 {
		t.Fatalf("expected movie 101 watched with viewOffset=0, got %+v", metaJSON.MediaContainer.Metadata[0])
	}

	// 3. /:/unscrobble resets watched; /:/scrobble marks watched again.
	unscRec := env.doReq(http.MethodGet, "/:/unscrobble?key=101", "application/json", false, nil)
	if unscRec.Code != http.StatusOK {
		t.Fatalf("GET /:/unscrobble status=%d", unscRec.Code)
	}
	scRec := env.doReq(http.MethodGet, "/:/scrobble?key=/library/metadata/101", "application/json", false, nil)
	if scRec.Code != http.StatusOK {
		t.Fatalf("GET /:/scrobble status=%d", scRec.Code)
	}
}

func fetchContinueWatchingJSON(t *testing.T, env *plexTestEnv) []plex.PlexMetadata {
	t.Helper()
	rec := env.doReq(http.MethodGet, "/hubs/continueWatching", "application/json", false, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /hubs/continueWatching status=%d", rec.Code)
	}
	var out struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal continueWatching: %v", err)
	}
	if len(out.MediaContainer.Hub) == 0 {
		return nil
	}
	return out.MediaContainer.Hub[0].Metadata
}

func TestInProcessMediaPlaneDelegationZeroRedirects(t *testing.T) {
	env := newPlexTestEnv(t)

	// 1. Direct Play Range (206 Partial Content) on /library/parts/9001/file with ZERO 302 redirects!
	rangeRec := env.doReq(http.MethodGet, "/library/parts/9001/file", "", false, map[string]string{
		"Range": "bytes=0-15",
	})
	if rangeRec.Code != http.StatusPartialContent {
		t.Fatalf("GET /library/parts/9001/file Range status=%d body=%s", rangeRec.Code, rangeRec.Body.String())
	}
	if loc := rangeRec.Header().Get("Location"); loc != "" {
		t.Fatalf("expected zero HTTP redirects, got Location=%q", loc)
	}
	if !bytes.Equal(rangeRec.Body.Bytes(), env.mp4Bytes[:16]) {
		t.Fatalf("206 partial bytes mismatch: got %x, want %x", rangeRec.Body.Bytes(), env.mp4Bytes[:16])
	}
	if cr := rangeRec.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-15/") {
		t.Fatalf("unexpected Content-Range=%q", cr)
	}

	// 2. Artwork /library/metadata/100/thumb delegated in-process to mediaplane.ServeBlob + 304 ETag.
	thumbRec := env.doReq(http.MethodGet, "/library/metadata/100/thumb", "", false, nil)
	if thumbRec.Code != http.StatusOK {
		t.Fatalf("GET /library/metadata/100/thumb status=%d", thumbRec.Code)
	}
	etag := thumbRec.Header().Get("ETag")
	if etag == "" || !strings.Contains(thumbRec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("unexpected thumb caching headers: ETag=%q Cache-Control=%q", etag, thumbRec.Header().Get("Cache-Control"))
	}
	thumb304 := env.doReq(http.MethodGet, "/library/metadata/100/thumb", "", false, map[string]string{
		"If-None-Match": etag,
	})
	if thumb304.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified on thumb ETag match, got %d", thumb304.Code)
	}

	// 3. Universal Transcode Tier 1 CMAF Remux (H.264 + AAC) -> direct #EXTM3U with zero 302 redirects!
	t1Rec := env.doReq(http.MethodGet, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/100", "", false, nil)
	if t1Rec.Code != http.StatusOK {
		t.Fatalf("Tier 1 start.m3u8 status=%d body=%s", t1Rec.Code, t1Rec.Body.String())
	}
	if loc := t1Rec.Header().Get("Location"); loc != "" {
		t.Fatalf("expected zero 302 redirect on start.m3u8, got Location=%q", loc)
	}
	if tier := t1Rec.Header().Get("X-Goby-Playback-Tier"); tier != "cmaf_remux" {
		t.Fatalf("expected cmaf_remux tier, got %q", tier)
	}
	m3u8 := t1Rec.Body.String()
	if !strings.HasPrefix(m3u8, "#EXTM3U") || !strings.Contains(m3u8, "/media/v1/assets/9001/remux/video/main.m3u8?ticket=") {
		t.Fatalf("unexpected Tier 1 master playlist:\n%s", m3u8)
	}

	// Follow the rewritten video playlist URI directly against the adapter (stateless ticket auth, no X-Plex-Token needed!).
	var videoPlaylistURI string
	for _, line := range strings.Split(m3u8, "\n") {
		if strings.HasPrefix(line, "/media/v1/assets/9001/remux/video/main.m3u8") {
			videoPlaylistURI = strings.TrimSpace(line)
			break
		}
	}
	if videoPlaylistURI == "" {
		t.Fatalf("could not find video playlist URI in:\n%s", m3u8)
	}
	vpRec := httptest.NewRecorder()
	env.handler.ServeHTTP(vpRec, httptest.NewRequest(http.MethodGet, videoPlaylistURI, nil))
	if vpRec.Code != http.StatusOK || !strings.HasPrefix(vpRec.Body.String(), "#EXTM3U") {
		t.Fatalf("follow-up video playlist failed: %d %s", vpRec.Code, vpRec.Body.String())
	}

	// 4. Universal Transcode Tier 2 Demuxed Hybrid (H.264 + TrueHD with stereo AAC client).
	t2Rec := env.doReq(http.MethodGet, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/101&directStreamAudio=0", "", false, nil)
	if t2Rec.Code != http.StatusOK {
		t.Fatalf("Tier 2 start.m3u8 status=%d body=%s", t2Rec.Code, t2Rec.Body.String())
	}
	if tier := t2Rec.Header().Get("X-Goby-Playback-Tier"); tier != "demuxed_hybrid" {
		t.Fatalf("expected demuxed_hybrid tier, got %q", tier)
	}
	t2Body := t2Rec.Body.String()
	if !strings.HasPrefix(t2Body, "#EXTM3U") ||
		!strings.Contains(t2Body, "/media/v1/assets/9002/remux/video/main.m3u8?ticket=") ||
		!strings.Contains(t2Body, "/media/v1/assets/9002/hybrid/") {
		t.Fatalf("unexpected Tier 2 hybrid master playlist:\n%s", t2Body)
	}

	// 5. Universal Transcode Tier 3 Deterministic Grid Transcode (4K 10-bit HEVC -> 720p H.264 bitrate cap).
	t3Rec := env.doReq(http.MethodGet, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/102&maxVideoBitrate=3000&videoResolution=1280x720&videoCodec=h264", "", false, nil)
	if t3Rec.Code != http.StatusOK {
		t.Fatalf("Tier 3 start.m3u8 status=%d body=%s", t3Rec.Code, t3Rec.Body.String())
	}
	if tier := t3Rec.Header().Get("X-Goby-Playback-Tier"); tier != "window_transcode" {
		t.Fatalf("expected window_transcode tier, got %q", tier)
	}
	t3Body := t3Rec.Body.String()
	if !strings.HasPrefix(t3Body, "#EXTM3U") ||
		!strings.Contains(t3Body, "#EXT-X-MEDIA:TYPE=AUDIO") ||
		!strings.Contains(t3Body, "/media/v1/assets/9003/transcode/") ||
		!strings.Contains(t3Body, "/video/main.m3u8") {
		t.Fatalf("unexpected Tier 3 decoupled transcode master playlist:\n%s", t3Body)
	}
}

func TestConcurrentPlexRequestsRace(t *testing.T) {
	env := newPlexTestEnv(t)

	var wg sync.WaitGroup
	errs := make(chan error, 64)

	for i := range 8 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			accept := ""
			if worker%2 == 0 {
				accept = "application/json"
			}
			for step := range 5 {
				pos := int64((worker*10 + step + 1) * 100)
				rec := env.doReq(http.MethodGet, fmt.Sprintf("/:/timeline?ratingKey=100&state=playing&time=%d&duration=8000", pos), accept, false, nil)
				if rec.Code != http.StatusOK {
					errs <- fmt.Errorf("timeline status=%d", rec.Code)
					return
				}
				rec = env.doReq(http.MethodGet, "/hubs/continueWatching", accept, false, nil)
				if rec.Code != http.StatusOK {
					errs <- fmt.Errorf("continueWatching status=%d", rec.Code)
					return
				}
				rec = env.doReq(http.MethodGet, "/library/parts/9001/file", "", false, map[string]string{"Range": "bytes=0-7"})
				if rec.Code != http.StatusPartialContent {
					errs <- fmt.Errorf("part range status=%d", rec.Code)
					return
				}
				rec = env.doReq(http.MethodGet, "/video/:/transcode/universal/start.m3u8?path=/library/metadata/100", "", false, nil)
				if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "#EXTM3U") {
					errs <- fmt.Errorf("start.m3u8 status=%d", rec.Code)
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestPlexPartFileEnforcesParentalRatingBlockedTagsAndLibraryWithoutRatingKey(t *testing.T) {
	ctx := context.Background()
	nowFn := func() time.Time { return time.Unix(1700000100, 0).UTC() }

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, nil, identity.WithBcryptCost(4), identity.WithClock(nowFn))
	t.Cleanup(func() { _ = idSvc.Close() })

	maxPG13 := int16(13)
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:          "kid",
		Password:          "kid-pass!",
		Role:              identity.RoleUser,
		MaxParentalRating: &maxPG13,
		BlockedTags:       []string{"horror"},
		AllowedLibraries:  []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser(kid): %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-pass!",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}

	kidTok, _, err := idSvc.Authenticate(ctx, "kid", "kid-pass!", "PlexWeb", "dev-kid", "plex", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(kid): %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-pass!", "PlexWeb", "dev-admin", "plex", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(admin): %v", err)
	}

	mp4Bytes := buildSyntheticAVMP4()
	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/family.mp4":  mp4Bytes,
		"movies/adult.mp4":   mp4Bytes,
		"movies/horror.mp4":  mp4Bytes,
		"private/secret.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memStore.Close() })

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}

	resolver := &testAssetResolver{
		backend: memStore,
		assets: map[int64]mediaplane.AssetMeta{
			9100: {AssetID: 9100, ItemID: 500, LibraryID: 1, RelPath: "movies/family.mp4", FileSize: int64(len(mp4Bytes)), Container: "mp4", DurationMS: 8000, MediaRevision: 1},
			9101: {AssetID: 9101, ItemID: 501, LibraryID: 1, RelPath: "movies/adult.mp4", FileSize: int64(len(mp4Bytes)), Container: "mp4", DurationMS: 8000, MediaRevision: 1},
			9102: {AssetID: 9102, ItemID: 502, LibraryID: 1, RelPath: "movies/horror.mp4", FileSize: int64(len(mp4Bytes)), Container: "mp4", DurationMS: 8000, MediaRevision: 1},
			9103: {AssetID: 9103, ItemID: 503, LibraryID: 2, RelPath: "private/secret.mp4", FileSize: int64(len(mp4Bytes)), Container: "mp4", DurationMS: 8000, MediaRevision: 1},
			// Unowned asset (ItemID=0) must fail closed.
			9104: {AssetID: 9104, ItemID: 0, LibraryID: 1, RelPath: "movies/family.mp4", FileSize: int64(len(mp4Bytes)), Container: "mp4", DurationMS: 8000, MediaRevision: 1},
		},
	}

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
		Assets:      resolver,
		Blobs:       blob.NewMemoryStore(),
		Now:         nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	familyMovie := catalog.ItemSummary{ID: 500, LibraryID: 1, Kind: catalog.KindMovie, Title: "Family Film", SortTitle: "Family Film", ParentalRating: 7, Tags: []string{"family"}}
	adultMovie := catalog.ItemSummary{ID: 501, LibraryID: 1, Kind: catalog.KindMovie, Title: "R-Rated Film", SortTitle: "R-Rated Film", ParentalRating: 18}
	horrorMovie := catalog.ItemSummary{ID: 502, LibraryID: 1, Kind: catalog.KindMovie, Title: "Spooky Film", SortTitle: "Spooky Film", ParentalRating: 10, Tags: []string{"horror"}}
	privateMovie := catalog.ItemSummary{ID: 503, LibraryID: 2, Kind: catalog.KindMovie, Title: "Private Film", SortTitle: "Private Film", ParentalRating: 7}

	libPublic := catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 3}
	libPrivate := catalog.LibraryView{ID: 2, Name: "Private", Kind: catalog.LibraryKindMovie, ItemCount: 1}
	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{libPublic, libPrivate},
		shards: map[int64]catalog.LibraryShardData{
			1: {Library: libPublic, Items: []catalog.ItemSummary{familyMovie, adultMovie, horrorMovie}},
			2: {Library: libPrivate, Items: []catalog.ItemSummary{privateMovie}},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	adapter := plex.NewAdapter(plex.Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        nowFn,
	})

	doPartReq := func(path, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Plex-Token", tok)
		rec := httptest.NewRecorder()
		adapter.Handler().ServeHTTP(rec, req)
		return rec
	}

	// 1. Kid can stream family movie WITHOUT ?ratingKey=.
	if rec := doPartReq("/library/parts/9100/file", kidTok); rec.Code != http.StatusOK {
		t.Fatalf("kid allowed family part status = %d, want 200", rec.Code)
	}

	// 2. Kid CANNOT bypass MaxParentalRating by omitting ?ratingKey=.
	if rec := doPartReq("/library/parts/9101/file", kidTok); rec.Code != http.StatusForbidden {
		t.Fatalf("kid parental-blocked part without ratingKey status = %d, want 403", rec.Code)
	}

	// 3. Kid CANNOT bypass BlockedTags ("horror") by omitting ?ratingKey=.
	if rec := doPartReq("/library/parts/9102/file", kidTok); rec.Code != http.StatusForbidden {
		t.Fatalf("kid tag-blocked part without ratingKey status = %d, want 403", rec.Code)
	}

	// 4. Kid CANNOT bypass by supplying a forged allowed ?ratingKey=500 for restricted asset 9101.
	if rec := doPartReq("/library/parts/9101/file?ratingKey=500", kidTok); rec.Code != http.StatusForbidden {
		t.Fatalf("kid forged ratingKey bypass status = %d, want 403", rec.Code)
	}

	// 5. Kid CANNOT access asset in an unauthorized private library without ?ratingKey=.
	if rec := doPartReq("/library/parts/9103/file", kidTok); rec.Code != http.StatusForbidden {
		t.Fatalf("kid unauthorized library part status = %d, want 403", rec.Code)
	}

	// 6. Unowned asset (ItemID=0) fails closed even without ?ratingKey=.
	if rec := doPartReq("/library/parts/9104/file", kidTok); rec.Code != http.StatusForbidden {
		t.Fatalf("unowned asset without ratingKey status = %d, want 403", rec.Code)
	}

	// 7. Admin can stream all owned assets without ?ratingKey=.
	for _, assetPath := range []string{"/library/parts/9101/file", "/library/parts/9102/file", "/library/parts/9103/file"} {
		if rec := doPartReq(assetPath, adminTok); rec.Code != http.StatusOK {
			t.Fatalf("admin %s status = %d, want 200", assetPath, rec.Code)
		}
	}
}

func TestPlexUniversalTranscodeServerVideoCodecsGridAndInterlaced(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	idSvc := identity.NewService(identity.NewMemoryRepository(), nil, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()

	allowTC := true
	_, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "plexuser",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "plexuser", "secret123", "PlexClient", "dev1", "plex", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	const itemID int64 = 7701
	const assetID int64 = 8701
	catRepo := &testCatalogRepo{
		libs: []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}},
		shards: map[int64]catalog.LibraryShardData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
				Items:   []catalog.ItemSummary{{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Interlaced", SortTitle: "Interlaced", DurationMS: 60_000}},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Interlaced", DurationMS: 60_000},
				Versions: []catalog.MediaVersion{{
					ID: 1, ItemID: itemID, Label: "1080i", IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: assetID, VersionID: 1, LibraryID: 1, RelPath: "interlaced.mp4",
						Container: "mp4", DurationMS: 60_000, BitrateBPS: 4_000_000, MediaRevision: 1, Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: assetID, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8, IsInterlaced: true},
							{AssetID: assetID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, IsDefault: true},
						},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.IndexConfig{MaxMemoryBytes: 8 << 20}), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	memStore, err := storage.NewMemoryBackendFromMap(map[string][]byte{"interlaced.mp4": []byte("stub")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("p"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:         signer,
		GridDurationMS: 2000,
		Assets: &testAssetResolver{
			assets: map[int64]mediaplane.AssetMeta{
				assetID: {AssetID: assetID, ItemID: itemID, LibraryID: 1, RelPath: "interlaced.mp4", Container: "mp4", DurationMS: 60_000, MediaRevision: 1},
			},
			backend: memStore,
		},
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := plex.NewAdapter(plex.Config{
		Identity:          idSvc,
		Catalog:           catSvc,
		MediaPlane:        mpSvc,
		ServerVideoCodecs: []string{"av1"},
		GridDurationMS:    2000,
		Now:               func() time.Time { return now },
	})

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/video/:/transcode/universal/start.m3u8?path=/library/metadata/%d&videoCodec=h264,av1&X-Plex-Token=%s", itemID, tok), nil)
	rec := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("start.m3u8 status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Goby-Playback-Tier") != string(playback.TierWindowTranscode) {
		t.Fatalf("expected TierWindowTranscode for interlaced asset, got %q", rec.Header().Get("X-Goby-Playback-Tier"))
	}
	body := rec.Body.String()
	if !strings.Contains(body, "-av1-none-") || !strings.Contains(body, "/video/main.m3u8") {
		t.Fatalf("expected decoupled AV1 canonical token in Plex start.m3u8:\n%s", body)
	}
}

// --- Synthetic MP4 fixture builder (pure stdlib, zero FFmpeg) ---

func buildSyntheticAVMP4() []byte {
	videoSamples := make([][]byte, 8)
	for i := range videoSamples {
		nalType := byte(0x41)
		if i == 0 || i == 4 {
			nalType = 0x65
		}
		nal := []byte{nalType, 0x88, 0x84, byte(i), 0xAA, 0xBB}
		sample := make([]byte, 4+len(nal))
		binary.BigEndian.PutUint32(sample[0:4], uint32(len(nal)))
		copy(sample[4:], nal)
		videoSamples[i] = sample
	}

	audioSamples := make([][]byte, 8)
	for i := range audioSamples {
		audioSamples[i] = []byte{0x21, 0x10, 0x04, 0x60, 0x8C, 0x1C, byte(i), 0x55}
	}

	type trackDef struct {
		handler    string
		fourCC     string
		timescale  uint32
		delta      uint32
		width      uint16
		height     uint16
		channels   uint16
		sampleRate uint32
		lang       string
		cfgType    string
		cfgPayload []byte
		samples    [][]byte
		stss       []uint32
	}

	tracks := []trackDef{
		{
			handler:    "vide",
			fourCC:     "avc1",
			timescale:  1000,
			delta:      1000,
			width:      1280,
			height:     720,
			lang:       "und",
			cfgType:    "avcC",
			cfgPayload: makeSampleAVCC(),
			samples:    videoSamples,
			stss:       []uint32{1, 5},
		},
		{
			handler:    "soun",
			fourCC:     "mp4a",
			timescale:  48000,
			delta:      48000,
			channels:   2,
			sampleRate: 48000,
			lang:       "eng",
			cfgType:    "esds",
			cfgPayload: makeSampleESDS(2, 3, 2),
			samples:    audioSamples,
		},
	}

	var ftypBuf bytes.Buffer
	writeMP4Box(&ftypBuf, "ftyp", func(b *bytes.Buffer) {
		b.WriteString("isom")
		_ = binary.Write(b, binary.BigEndian, uint32(0))
		b.WriteString("isom")
	})
	ftypBytes := ftypBuf.Bytes()

	mdatBase := len(ftypBytes) + 8
	var mdatPayload []byte
	chunkOffsets := make([][]uint32, len(tracks))
	for ti, tr := range tracks {
		offs := make([]uint32, len(tr.samples))
		for si, s := range tr.samples {
			offs[si] = uint32(mdatBase + len(mdatPayload))
			mdatPayload = append(mdatPayload, s...)
		}
		chunkOffsets[ti] = offs
	}

	var out bytes.Buffer
	out.Write(ftypBytes)
	writeMP4Box(&out, "mdat", func(b *bytes.Buffer) {
		b.Write(mdatPayload)
	})

	identityMatrix := []byte{
		0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
	}

	writeMP4Box(&out, "moov", func(moov *bytes.Buffer) {
		writeMP4FullBox(moov, "mvhd", 0, 0, func(b *bytes.Buffer) {
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(0))
			_ = binary.Write(b, binary.BigEndian, uint32(1000))
			_ = binary.Write(b, binary.BigEndian, uint32(8000))
			_ = binary.Write(b, binary.BigEndian, int32(0x00010000))
			_ = binary.Write(b, binary.BigEndian, int16(0x0100))
			b.Write(make([]byte, 10))
			b.Write(identityMatrix)
			b.Write(make([]byte, 24))
			_ = binary.Write(b, binary.BigEndian, uint32(len(tracks)+1))
		})

		for ti, tr := range tracks {
			writeMP4Box(moov, "trak", func(trak *bytes.Buffer) {
				writeMP4FullBox(trak, "tkhd", 0, 3, func(b *bytes.Buffer) {
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(ti+1))
					_ = binary.Write(b, binary.BigEndian, uint32(0))
					_ = binary.Write(b, binary.BigEndian, uint32(8000))
					b.Write(make([]byte, 8))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, int16(0))
					_ = binary.Write(b, binary.BigEndian, uint16(0))
					b.Write(identityMatrix)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.width)<<16)
					_ = binary.Write(b, binary.BigEndian, uint32(tr.height)<<16)
				})

				writeMP4Box(trak, "mdia", func(mdia *bytes.Buffer) {
					writeMP4FullBox(mdia, "mdhd", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, tr.timescale)
						_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples))*tr.delta)
						_ = binary.Write(b, binary.BigEndian, encodeLang(tr.lang))
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					})

					writeMP4FullBox(mdia, "hdlr", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						b.WriteString(tr.handler)
						b.Write(make([]byte, 12))
						b.WriteByte(0)
					})

					writeMP4Box(mdia, "minf", func(minf *bytes.Buffer) {
						writeMP4Box(minf, "stbl", func(stbl *bytes.Buffer) {
							writeMP4FullBox(stbl, "stsd", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								writeMP4Box(b, tr.fourCC, func(se *bytes.Buffer) {
									if tr.handler == "vide" {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 16))
										_ = binary.Write(se, binary.BigEndian, tr.width)
										_ = binary.Write(se, binary.BigEndian, tr.height)
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0x00480000))
										_ = binary.Write(se, binary.BigEndian, uint32(0))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 32))
										_ = binary.Write(se, binary.BigEndian, uint16(0x0018))
										_ = binary.Write(se, binary.BigEndian, uint16(0xFFFF))
									} else {
										se.Write(make([]byte, 6))
										_ = binary.Write(se, binary.BigEndian, uint16(1))
										se.Write(make([]byte, 8))
										_ = binary.Write(se, binary.BigEndian, tr.channels)
										_ = binary.Write(se, binary.BigEndian, uint16(16))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, uint16(0))
										_ = binary.Write(se, binary.BigEndian, tr.sampleRate<<16)
									}
									writeMP4Box(se, tr.cfgType, func(cb *bytes.Buffer) {
										cb.Write(tr.cfgPayload)
									})
								})
							})

							writeMP4FullBox(stbl, "stts", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								_ = binary.Write(b, binary.BigEndian, tr.delta)
							})

							if len(tr.stss) > 0 {
								writeMP4FullBox(stbl, "stss", 0, 0, func(b *bytes.Buffer) {
									_ = binary.Write(b, binary.BigEndian, uint32(len(tr.stss)))
									for _, idx := range tr.stss {
										_ = binary.Write(b, binary.BigEndian, idx)
									}
								})
							}

							writeMP4FullBox(stbl, "stsc", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
							})

							writeMP4FullBox(stbl, "stsz", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(0))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								for _, s := range tr.samples {
									_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
								}
							})

							writeMP4FullBox(stbl, "stco", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(len(chunkOffsets[ti])))
								for _, off := range chunkOffsets[ti] {
									_ = binary.Write(b, binary.BigEndian, off)
								}
							})
						})
					})
				})
			})
		}
	})

	return out.Bytes()
}

func makeSampleAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

func makeSampleESDS(aot, srIdx, ch int) []byte {
	asc := []byte{
		byte(aot<<3) | byte((srIdx>>1)&0x07),
		byte((srIdx&1)<<7) | byte((ch&0x0F)<<3),
	}
	return []byte{
		0, 0, 0, 0,
		0x03, 0x19, 0x00, 0x02, 0x00,
		0x04, 0x11, 0x40, 0x15, 0x00, 0x00, 0x00,
		0x00, 0x01, 0xF4, 0x00, 0x00, 0x01, 0xF4, 0x00,
		0x05, 0x02, asc[0], asc[1],
		0x06, 0x01, 0x02,
	}
}

func writeMP4Box(dst *bytes.Buffer, typ string, bodyFn func(*bytes.Buffer)) {
	var body bytes.Buffer
	bodyFn(&body)
	_ = binary.Write(dst, binary.BigEndian, uint32(8+body.Len()))
	dst.WriteString(typ)
	dst.Write(body.Bytes())
}

func writeMP4FullBox(dst *bytes.Buffer, typ string, version byte, flags uint32, bodyFn func(*bytes.Buffer)) {
	writeMP4Box(dst, typ, func(b *bytes.Buffer) {
		vf := (uint32(version) << 24) | (flags & 0x00FFFFFF)
		_ = binary.Write(b, binary.BigEndian, vf)
		bodyFn(b)
	})
}

func encodeLang(lang string) uint16 {
	if len(lang) != 3 {
		lang = "und"
	}
	return uint16((lang[0]-0x60)&0x1F)<<10 | uint16((lang[1]-0x60)&0x1F)<<5 | uint16((lang[2]-0x60)&0x1F)
}
