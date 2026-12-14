package emby

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- In-memory test doubles for catalog.Repository & mediaplane.AssetResolver ---

type testCatalogRepo struct {
	mu          sync.RWMutex
	shards      map[int64]catalogtest.LibraryData
	details     map[int64]*catalog.ItemDetail
	states      map[int64]map[int64]catalog.UserItemSummary
	detailCalls atomic.Int64
}

func (r *testCatalogRepo) upsertUserState(userID, itemID int64, st catalog.UserItemSummary) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.states == nil {
		r.states = make(map[int64]map[int64]catalog.UserItemSummary)
	}
	if r.states[userID] == nil {
		r.states[userID] = make(map[int64]catalog.UserItemSummary)
	}
	r.states[userID][itemID] = st
}

func (r *testCatalogRepo) itemsByLibLocked() map[int64][]catalog.ItemSummary {
	out := make(map[int64][]catalog.ItemSummary, len(r.shards))
	for id, sh := range r.shards {
		out[id] = sh.Items
	}
	return out
}

func (r *testCatalogRepo) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.LibraryView, 0, len(r.shards))
	for _, s := range r.shards {
		out = append(out, s.Library)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *testCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	r.mu.RLock()
	defer r.mu.RUnlock()
	if d, ok := r.details[itemID]; ok {
		cp := *d
		return &cp, nil
	}
	for _, sh := range r.shards {
		for _, it := range sh.Items {
			if it.ID == itemID {
				return &catalog.ItemDetail{ItemSummary: it, Tags: slices.Clone(it.Tags)}, nil
			}
		}
	}
	return nil, catalog.ErrNotFound
}

func (r *testCatalogRepo) QueryLongTail(_ context.Context, _ catalog.UserAccess, _ catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	return nil, 0, nil
}

func (r *testCatalogRepo) QueryLibraryFallback(_ context.Context, access catalog.UserAccess, libraryID int64, kind catalog.ItemKind, sortBy catalog.SortField, desc bool, offset, limit int) ([]catalog.ItemSummary, int, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sh, ok := r.shards[libraryID]
	if !ok {
		return nil, 0, nil
	}
	items, total := catalogtest.QueryLibrary(sh.Items, r.states[access.UserID], access, kind, sortBy, desc, offset, limit)
	return items, total, nil
}

func (r *testCatalogRepo) QueryHomeFallback(_ context.Context, access catalog.UserAccess, libraryIDs []int64, limit int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	resume, nextUp, latest := catalogtest.QueryHome(r.itemsByLibLocked(), r.states[access.UserID], access, libraryIDs, limit)
	return resume, nextUp, latest, nil
}

func (r *testCatalogRepo) QuerySearchFallback(_ context.Context, access catalog.UserAccess, libraryIDs []int64, query string, kinds []catalog.ItemKind, limit int) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return catalogtest.QuerySearch(r.itemsByLibLocked(), r.states[access.UserID], access, libraryIDs, query, kinds, limit), nil
}

func (r *testCatalogRepo) QuerySeriesDrillDownFallback(_ context.Context, access catalog.UserAccess, seriesID, seasonID int64) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return catalogtest.QuerySeriesDrillDown(r.itemsByLibLocked(), r.states[access.UserID], access, seriesID, seasonID)
}

func (r *testCatalogRepo) QueryAlbumDrillDownFallback(_ context.Context, access catalog.UserAccess, albumID int64) ([]catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return catalogtest.QueryAlbumDrillDown(r.itemsByLibLocked(), r.states[access.UserID], access, albumID)
}

func (r *testCatalogRepo) QueryItemSummaryFallback(_ context.Context, access catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return catalogtest.QueryItemSummary(r.itemsByLibLocked(), r.states[access.UserID], access, itemID)
}

func (r *testCatalogRepo) LoadUserItemStates(_ context.Context, userID int64, itemIDs []int64) (map[int64]catalog.UserItemSummary, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return catalogtest.LoadUserItemStates(r.itemsByLibLocked(), r.states[userID], catalog.UserAccess{UserID: userID, AllLibraries: true}, itemIDs), nil
}

type testAssetResolver struct {
	assets  map[int64]mediaplane.AssetMeta
	backend storage.Backend
}

func (r *testAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	m, ok := r.assets[assetID]
	if !ok {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return m, r.backend, nil
}

// --- Full End-to-End Emby Consumption Flow Test ---

func TestEmbyEndToEndPlaybackBrowseAndPlaystate(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 18, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	eventBus := bus.NewMemoryBus("node-1")
	defer func() { _ = eventBus.Close() }()

	// 1. Identity service with regular user (allowed libraries 1 & 2) and restricted library 3.
	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, eventBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	defer func() { _ = idSvc.Close() }()

	allowTranscode := true
	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTranscode,
		AllowedLibraries: []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	// 2. Blob store (poster PNG + external WebVTT subtitle).
	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterPNG := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53, 0xde,
	}
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(posterPNG))
	if err != nil {
		t.Fatalf("blobStore.Put poster: %v", err)
	}
	subVTT := []byte("WEBVTT\n\n00:00:00.000 --> 00:00:03.000\nHello from Goby!\n")
	subKey, _, err := blobStore.Put(ctx, bytes.NewReader(subVTT))
	if err != nil {
		t.Fatalf("blobStore.Put sub: %v", err)
	}

	// 3. Synthetic playable AV MP4 (H.264 1280x720 + AAC stereo, 8s) stored in memory backend.
	mp4Bytes := buildSyntheticTestMP4()
	memStorage, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/interstellar.mp4": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStorage.Close() }()

	const (
		movieItemID   int64 = 100
		movieAssetID  int64 = 5001
		movie2ItemID  int64 = 101
		seriesItemID  int64 = 200
		season1ItemID int64 = 201
		ep1ItemID     int64 = 202
		ep2ItemID     int64 = 203
		hiddenItemID  int64 = 300
	)

	// 4. Sharded CQRS Catalog service + repository.
	movieSummary := catalog.ItemSummary{
		ID:              movieItemID,
		LibraryID:       1,
		Kind:            catalog.KindMovie,
		Title:           "Interstellar",
		SortTitle:       "Interstellar",
		ReleaseYear:     2014,
		PremiereDate:    "2014-11-07",
		CommunityRating: 8.7,
		AddedAtUnix:     now.Add(-2 * time.Hour).UnixMilli(),
		PosterBlobKey:   posterKey,
		DurationMS:      1_000_000, // 1000s for easy 90% tests
	}
	movie2Summary := catalog.ItemSummary{
		ID:              movie2ItemID,
		LibraryID:       1,
		Kind:            catalog.KindMovie,
		Title:           "Arrival",
		SortTitle:       "Arrival",
		ReleaseYear:     2016,
		PremiereDate:    "2016-11-11",
		CommunityRating: 8.0,
		AddedAtUnix:     now.Add(-1 * time.Hour).UnixMilli(),
		DurationMS:      600_000,
	}
	seriesSummary := catalog.ItemSummary{
		ID:          seriesItemID,
		LibraryID:   2,
		Kind:        catalog.KindSeries,
		Title:       "Andor",
		SortTitle:   "Andor",
		ReleaseYear: 2022,
		AddedAtUnix: now.Add(-3 * time.Hour).UnixMilli(),
	}
	season1Summary := catalog.ItemSummary{
		ID:          season1ItemID,
		LibraryID:   2,
		Kind:        catalog.KindSeason,
		Title:       "Season 1",
		SortTitle:   "Season 01",
		SeriesID:    seriesItemID,
		ParentID:    seriesItemID,
		GroupNum:    1,
		AddedAtUnix: now.Add(-3 * time.Hour).UnixMilli(),
	}
	ep1Summary := catalog.ItemSummary{
		ID:          ep1ItemID,
		LibraryID:   2,
		Kind:        catalog.KindEpisode,
		Title:       "Kassa",
		SortTitle:   "S01E01",
		SeriesID:    seriesItemID,
		ParentID:    season1ItemID,
		GroupNum:    1,
		ItemNum:     1,
		DurationMS:  2_400_000,
		AddedAtUnix: now.Add(-3 * time.Hour).UnixMilli(),
	}
	ep2Summary := catalog.ItemSummary{
		ID:          ep2ItemID,
		LibraryID:   2,
		Kind:        catalog.KindEpisode,
		Title:       "That Would Be Me",
		SortTitle:   "S01E02",
		SeriesID:    seriesItemID,
		ParentID:    season1ItemID,
		GroupNum:    1,
		ItemNum:     2,
		DurationMS:  2_400_000,
		AddedAtUnix: now.Add(-2 * time.Hour).UnixMilli(),
	}
	hiddenSummary := catalog.ItemSummary{
		ID:          hiddenItemID,
		LibraryID:   3,
		Kind:        catalog.KindMovie,
		Title:       "Secret Vault",
		SortTitle:   "Secret Vault",
		AddedAtUnix: now.UnixMilli(),
	}

	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
				Items:   []catalog.ItemSummary{movieSummary, movie2Summary},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKindTV, ItemCount: 4},
				Items:   []catalog.ItemSummary{seriesSummary, season1Summary, ep1Summary, ep2Summary},
			},
			3: {
				Library: catalog.LibraryView{ID: 3, Name: "Private", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{hiddenSummary},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			movieItemID: {
				ItemSummary: movieSummary,
				Overview:    "A team of explorers travel through a wormhole in space.",
				Genres:      []string{"Sci-Fi", "Drama"},
				Studios:     []string{"Syncopy"},
				ExternalIDs: map[string]string{"Tmdb": "157336"},
				Entities: []catalog.EntityCredit{
					{EntityID: 901, Kind: "person", Name: "Matthew McConaughey", Role: "Actor", CharacterName: "Cooper"},
				},
				Versions: []catalog.MediaVersion{
					{
						ID:        4001,
						ItemID:    movieItemID,
						Label:     "720p H.264",
						IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID:            movieAssetID,
								VersionID:     4001,
								LibraryID:     1,
								RelPath:       "movies/interstellar.mp4",
								FileSize:      int64(len(mp4Bytes)),
								Container:     "mp4",
								DurationMS:    8000,
								BitrateBPS:    4_000_000,
								MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{
										AssetID:     movieAssetID,
										StreamIndex: 0,
										Kind:        "video",
										Codec:       "h264",
										Profile:     "High",
										BitDepth:    8,
										Width:       1280,
										Height:      720,
									},
									{
										AssetID:     movieAssetID,
										StreamIndex: 1,
										Kind:        "audio",
										Codec:       "aac",
										Channels:    2,
										SampleRate:  48000,
										Language:    "eng",
										Title:       "English AAC",
										IsDefault:   true,
									},
									{
										AssetID:     movieAssetID,
										StreamIndex: 2,
										Kind:        "subtitle",
										Codec:       "vtt",
										Language:    "eng",
										Title:       "English WebVTT",
										IsExternal:  true,
										BlobKey:     subKey,
									},
								},
							},
						},
					},
				},
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	// 5. Playstate service with synchronous write-through hook wired to catalog.ApplyPlaystate.
	psStore := playstate.NewMemoryStore()
	psSvc := playstate.NewService(psStore, eventBus, playstate.Config{
		NodeID:        "node-1",
		FlushInterval: time.Hour,
		ActiveTTL:     5 * time.Minute,
	})
	psSvc.OnDelta(func(st playstate.ItemState) {
		sum := catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: st.LastPlayedUnix,
		}
		catRepo.upsertUserState(st.UserID, st.ItemID, sum)
		catSvc.ApplyPlaystate(st.UserID, st.ItemID, sum)
	})

	// 6. MediaPlane service with synthetic MP4 + blob store + stateless HMAC signer.
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys: map[uint32][]byte{
			1: []byte("0123456789abcdef0123456789abcdef"),
		},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Revocations:  idSvc.RevocationCache(),
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &testAssetResolver{
			assets: map[int64]mediaplane.AssetMeta{
				movieAssetID: {
					AssetID:       movieAssetID,
					LibraryID:     1,
					RelPath:       "movies/interstellar.mp4",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mp4",
					DurationMS:    8000,
					MediaRevision: 1,
					AudioTracks: []mediaplane.TrackMeta{
						{Index: 1, Codec: "aac", Language: "eng", Title: "English", Channels: 2, IsDefault: true},
					},
				},
			},
			backend: memStorage,
		},
		Blobs: blobStore,
		Now:   clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	// 7. Wire Emby adapter and start httptest server with redirect prevention.
	diagLog := playback.NewDecisionLog(64)
	adapter := NewAdapter(Config{
		ServerName:  "Goby Test Server",
		Identity:    idSvc,
		Catalog:     catSvc,
		Playstate:   psSvc,
		MediaPlane:  mpSvc,
		Bus:         eventBus,
		Diagnostics: diagLog,
		Now:         clock,
	})
	if adapter.Name() != "emby" || adapter.DefaultListenAddr() != ":8096" {
		t.Fatalf("unexpected adapter identity: name=%q addr=%q", adapter.Name(), adapter.DefaultListenAddr())
	}
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	srv := httptest.NewServer(adapter.Handler())
	defer srv.Close()

	// Disable automatic redirect following to assert ZERO HTTP 302 redirects.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	doReq := func(method, rawPath string, body any, headers map[string]string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+rawPath, rdr)
		if err != nil {
			t.Fatalf("NewRequest %s %s: %v", method, rawPath, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, rawPath, err)
		}
		return resp
	}

	// --- Step A: Public info (bare path without /emby prefix, arbitrary casing) ---
	resp := doReq(http.MethodGet, "/System/Info/PUBLIC", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("System/Info/Public status = %d, want 200", resp.StatusCode)
	}
	var pubInfo publicSystemInfoDto
	decodeJSON(t, resp, &pubInfo)
	if pubInfo.ServerName != "Goby Test Server" || len(pubInfo.ID) != 32 {
		t.Fatalf("unexpected public info: %+v", pubInfo)
	}

	// --- Step B: Login via POST /emby/Users/AuthenticateByName ---
	resp = doReq(http.MethodPost, "/emby/Users/AuthenticateByName", map[string]string{
		"Username": "alice",
		"Pw":       "secret123",
	}, map[string]string{
		"X-Emby-Authorization": `MediaBrowser Client="Emby Web", Device="Chrome", DeviceId="dev-alice-1", Version="4.8.10"`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AuthenticateByName status = %d, want 200", resp.StatusCode)
	}
	var authRes authenticationResultDto
	decodeJSON(t, resp, &authRes)
	if authRes.AccessToken == "" {
		t.Fatalf("empty AccessToken")
	}
	userHex := idcodec.EncodeHex32(user.ID)
	if authRes.User.ID != userHex {
		t.Fatalf("User.Id = %q, want %q", authRes.User.ID, userHex)
	}
	token := authRes.AccessToken

	// --- Step C: Verify all 4 token extraction channels ---
	for _, tc := range []struct {
		name    string
		path    string
		headers map[string]string
	}{
		{name: "X-Emby-Token", path: "/emby/Users/" + userHex + "/Views", headers: map[string]string{"X-Emby-Token": token}},
		{name: "X-MediaBrowser-Token", path: "/Users/" + userHex + "/Views", headers: map[string]string{"X-MediaBrowser-Token": token}},
		{name: "Authorization MediaBrowser", path: "/EMBY/users/" + userHex + "/views", headers: map[string]string{"Authorization": fmt.Sprintf(`MediaBrowser Client="Test", Token="%s"`, token)}},
		{name: "api_key query", path: "/emby/Users/" + userHex + "/Views?api_key=" + token},
	} {
		r := doReq(http.MethodGet, tc.path, nil, tc.headers)
		if r.StatusCode != http.StatusOK {
			t.Fatalf("auth channel %s: status = %d, want 200", tc.name, r.StatusCode)
		}
		var views itemsResultDto
		decodeJSON(t, r, &views)
		// Alice only has libraries 1 & 2 (library 3 is forbidden).
		if views.TotalRecordCount != 2 {
			t.Fatalf("auth channel %s: views count = %d, want 2", tc.name, views.TotalRecordCount)
		}
	}

	authHdr := map[string]string{"X-Emby-Token": token}
	lib1Hex := idcodec.EncodeHex32(1)
	movieHex := idcodec.EncodeHex32(movieItemID)
	seriesHex := idcodec.EncodeHex32(seriesItemID)
	ep1Hex := idcodec.EncodeHex32(ep1ItemID)
	ep2Hex := idcodec.EncodeHex32(ep2ItemID)

	// --- Step D: Case-insensitive Items grid + Zero-Redundancy Fields= projection ---
	catRepo.detailCalls.Store(0)
	resp = doReq(http.MethodGet, "/EMBY/users/"+userHex+"/items?ParentId="+lib1Hex+"&SortBy=SortName&SortOrder=Ascending", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Items grid status = %d, want 200", resp.StatusCode)
	}
	var grid itemsResultDto
	decodeJSON(t, resp, &grid)
	if grid.TotalRecordCount != 2 || len(grid.Items) != 2 {
		t.Fatalf("grid = %+v, want 2 items", grid)
	}
	if grid.Items[0].Name != "Arrival" || grid.Items[1].Name != "Interstellar" {
		t.Fatalf("unexpected sort order: %q, %q", grid.Items[0].Name, grid.Items[1].Name)
	}
	if grid.Items[1].Overview != "" {
		t.Fatalf("expected Overview omitted when Fields not requested, got %q", grid.Items[1].Overview)
	}
	if got := catRepo.detailCalls.Load(); got != 0 {
		t.Fatalf("zero-redundancy projection violated: GetItemDetail called %d times on compact list view", got)
	}

	// Now request rich Fields=Overview,Genres,People,Studios -> hydrates ItemDetail on demand.
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items?ParentId="+lib1Hex+"&Fields=Overview,Genres,People,Studios", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Items rich fields status = %d, want 200", resp.StatusCode)
	}
	var richGrid itemsResultDto
	decodeJSON(t, resp, &richGrid)
	if catRepo.detailCalls.Load() == 0 {
		t.Fatalf("expected GetItemDetail hydration when rich Fields requested")
	}
	var foundInterstellar *baseItemDto
	for i := range richGrid.Items {
		if richGrid.Items[i].ID == movieHex {
			foundInterstellar = &richGrid.Items[i]
		}
	}
	if foundInterstellar == nil || foundInterstellar.Overview == "" || len(foundInterstellar.Genres) != 2 || len(foundInterstellar.People) != 1 || len(foundInterstellar.Studios) != 1 {
		t.Fatalf("expected hydrated rich fields on Interstellar, got %+v", foundInterstellar)
	}

	// Verify Latest, Item detail, Seasons, Episodes, Search Hints.
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/Latest?Limit=5", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Latest status = %d, want 200", resp.StatusCode)
	}
	var latestArr []baseItemDto
	decodeJSON(t, resp, &latestArr)
	if len(latestArr) == 0 {
		t.Fatalf("expected non-empty Latest array")
	}

	resp = doReq(http.MethodGet, "/emby/Shows/"+seriesHex+"/Seasons", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Seasons status = %d, want 200", resp.StatusCode)
	}
	var seasonsRes itemsResultDto
	decodeJSON(t, resp, &seasonsRes)
	if seasonsRes.TotalRecordCount != 1 {
		t.Fatalf("Seasons count = %d, want 1", seasonsRes.TotalRecordCount)
	}

	resp = doReq(http.MethodGet, "/emby/Shows/"+seriesHex+"/Episodes", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Episodes status = %d, want 200", resp.StatusCode)
	}
	var epsRes itemsResultDto
	decodeJSON(t, resp, &epsRes)
	if epsRes.TotalRecordCount != 2 || epsRes.Items[0].ID != ep1Hex || epsRes.Items[1].ID != ep2Hex {
		t.Fatalf("unexpected Episodes result: %+v", epsRes)
	}

	resp = doReq(http.MethodGet, "/emby/Search/Hints?SearchTerm=Interstellar", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Search/Hints status = %d, want 200", resp.StatusCode)
	}
	var searchRes searchHintResultDto
	decodeJSON(t, resp, &searchRes)
	if searchRes.TotalRecordCount != 1 || searchRes.SearchHints[0].ItemID != movieHex {
		t.Fatalf("unexpected Search/Hints: %+v", searchRes)
	}

	// --- Step E: PlaybackInfo across all 4 Tiers + stateless /media/v1/... delivery ---

	// Tier 0: Direct Play (mp4 + h264 + aac supported).
	resp = doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", playbackInfoRequest{
		DeviceProfile: &embyDeviceProfile{
			Name: "DirectPlay Client",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
			SubtitleProfiles: []embySubtitleProfile{
				{Format: "vtt", Method: "External"},
			},
		},
	}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo Tier 0 status = %d, want 200", resp.StatusCode)
	}
	var pb0 playbackInfoResponse
	decodeJSON(t, resp, &pb0)
	if len(pb0.MediaSources) != 1 || !pb0.MediaSources[0].SupportsDirectPlay {
		t.Fatalf("Tier 0 expected SupportsDirectPlay=true, got %+v", pb0.MediaSources)
	}
	directURL := pb0.MediaSources[0].DirectStreamURL
	if !strings.HasPrefix(directURL, fmt.Sprintf("/media/v1/assets/%d/direct?ticket=", movieAssetID)) {
		t.Fatalf("Tier 0 unexpected DirectStreamUrl: %q", directURL)
	}

	// Fetch minted /media/v1/assets/{id}/direct?ticket=... with ZERO DB/Emby auth headers!
	resp = doReq(http.MethodGet, directURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", directURL, resp.StatusCode)
	}
	gotMP4, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(gotMP4, mp4Bytes) {
		t.Fatalf("Tier 0 direct bytes mismatch: got %d bytes, want %d", len(gotMP4), len(mp4Bytes))
	}

	// Also verify external subtitle URL minted in MediaStreams works with zero DB auth!
	var subURL string
	for _, st := range pb0.MediaSources[0].MediaStreams {
		if st.Type == "Subtitle" && st.DeliveryURL != "" {
			subURL = st.DeliveryURL
		}
	}
	wantSubPrefix := fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=", movieHex, idcodec.EncodeHex32(movieAssetID))
	if !strings.HasPrefix(subURL, wantSubPrefix) {
		t.Fatalf("unexpected external subtitle DeliveryUrl: %q, want prefix %q", subURL, wantSubPrefix)
	}
	resp = doReq(http.MethodGet, subURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET subtitle %s status = %d, want 200", subURL, resp.StatusCode)
	}
	gotSub, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(gotSub, subVTT) {
		t.Fatalf("subtitle bytes mismatch: got %q, want %q", gotSub, subVTT)
	}

	// Verify direct /media/v1/blobs/{key}?ticket=... keeps working with scoped b1 tickets.
	blobTok, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        user.ID,
		SessionID:     1,
		PolicyVersion: user.PolicyVersion,
		AuthGen:       user.AuthGen,
		BlobKey:       subKey,
		Scope:         ticket.BlobScopeRaw,
	}, time.Minute)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}
	resp = doReq(http.MethodGet, "/media/v1/blobs/"+subKey+"?ticket="+blobTok, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /media/v1/blobs status = %d, want 200", resp.StatusCode)
	}
	gotRawBlob, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(gotRawBlob, subVTT) {
		t.Fatalf("raw blob bytes mismatch: got %q, want %q", gotRawBlob, subVTT)
	}

	// Tier 1: Pure-Go CMAF Remux (container mp4 excluded -> h264+aac compatible -> /remux/master.m3u8).
	resp = doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", playbackInfoRequest{
		DeviceProfile: &embyDeviceProfile{
			Name: "HLS Remux Client",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "webm", VideoCodec: "h264", AudioCodec: "aac"},
			},
		},
	}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo Tier 1 status = %d, want 200", resp.StatusCode)
	}
	var pb1 playbackInfoResponse
	decodeJSON(t, resp, &pb1)
	remuxURL := pb1.MediaSources[0].TranscodingURL
	if pb1.MediaSources[0].SupportsDirectPlay || !strings.HasPrefix(remuxURL, fmt.Sprintf("/media/v1/assets/%d/remux/master.m3u8?ticket=", movieAssetID)) {
		t.Fatalf("Tier 1 unexpected MediaSource: %+v", pb1.MediaSources[0])
	}
	resp = doReq(http.MethodGet, remuxURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Tier 1 remux master status = %d, want 200", resp.StatusCode)
	}
	remuxBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(remuxBody), "#EXTM3U") {
		t.Fatalf("Tier 1 remux master missing #EXTM3U: %s", remuxBody)
	}

	// Tier 2: Demuxed Hybrid (video h264 compatible, audio aac NOT in client opus-only -> /hybrid/{profile}/master.m3u8).
	resp = doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", playbackInfoRequest{
		DeviceProfile: &embyDeviceProfile{
			Name: "Hybrid Client",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "opus"},
			},
		},
	}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo Tier 2 status = %d, want 200", resp.StatusCode)
	}
	var pb2 playbackInfoResponse
	decodeJSON(t, resp, &pb2)
	hybridURL := pb2.MediaSources[0].TranscodingURL
	if !strings.Contains(hybridURL, fmt.Sprintf("/media/v1/assets/%d/hybrid/", movieAssetID)) || !strings.Contains(hybridURL, "master.m3u8?ticket=") {
		t.Fatalf("Tier 2 unexpected TranscodingUrl: %q", hybridURL)
	}
	resp = doReq(http.MethodGet, hybridURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Tier 2 hybrid master status = %d, want 200", resp.StatusCode)
	}
	hybridBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(hybridBody), "#EXTM3U") || !strings.Contains(string(hybridBody), "/remux/video/main.m3u8") {
		t.Fatalf("Tier 2 hybrid master unexpected body: %s", hybridBody)
	}

	// Tier 3: Windowed Transcode (bitrate cap forces downscale -> /transcode/{profile}/master.m3u8).
	resp = doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", playbackInfoRequest{
		MaxStreamingBitrate: 1_500_000,
		DeviceProfile: &embyDeviceProfile{
			Name: "Low-Bitrate Client",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
		},
	}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo Tier 3 status = %d, want 200", resp.StatusCode)
	}
	var pb3 playbackInfoResponse
	decodeJSON(t, resp, &pb3)
	transcodeURL := pb3.MediaSources[0].TranscodingURL
	if !strings.Contains(transcodeURL, fmt.Sprintf("/media/v1/assets/%d/transcode/", movieAssetID)) || !strings.Contains(transcodeURL, "master.m3u8?ticket=") {
		t.Fatalf("Tier 3 unexpected TranscodingUrl: %q", transcodeURL)
	}

	// Verify Emby PlaybackInfo recorded all 4 delivery tier decisions in DecisionLog.
	diagSum := diagLog.Summary()
	if diagSum.TotalPlans != 4 ||
		diagSum.ByTier[string(playback.TierDirectPlay)] != 1 ||
		diagSum.ByTier[string(playback.TierCMAFRemux)] != 1 ||
		diagSum.ByTier[string(playback.TierDemuxedHybrid)] != 1 ||
		diagSum.ByTier[string(playback.TierWindowTranscode)] != 1 ||
		diagSum.ByReason["audio_codec_incompatible"] != 1 ||
		diagSum.ByReason["video_incompatible_or_bitrate"] != 1 {
		t.Fatalf("unexpected Emby DecisionLog summary: %+v", diagSum)
	}
	diagTraces := diagLog.Recent(10)
	if len(diagTraces) != 4 {
		t.Fatalf("expected 4 Emby decision traces, got %d", len(diagTraces))
	}
	if diagTraces[0].Protocol != "emby" || diagTraces[0].Tier != playback.TierWindowTranscode ||
		diagTraces[0].ItemID != movieItemID || diagTraces[0].AssetID != movieAssetID ||
		diagTraces[0].SourceVideoCodec != "h264" || diagTraces[0].SourceWidth != 1280 || diagTraces[0].SourceHeight != 720 {
		t.Fatalf("unexpected newest Emby decision trace: %+v", diagTraces[0])
	}
	if diagTraces[3].Protocol != "emby" || diagTraces[3].Tier != playback.TierDirectPlay {
		t.Fatalf("unexpected oldest Emby decision trace: %+v", diagTraces[3])
	}
	resp = doReq(http.MethodGet, transcodeURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Tier 3 transcode master status = %d, want 200", resp.StatusCode)
	}
	tcBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(tcBody), "#EXTM3U") ||
		!strings.Contains(string(tcBody), "#EXT-X-STREAM-INF") ||
		!strings.Contains(string(tcBody), `CODECS="`) {
		t.Fatalf("Tier 3 transcode master unexpected body: %s", tcBody)
	}
	tcMediaURL := strings.Replace(transcodeURL, "/master.m3u8?", "/main.m3u8?", 1)
	resp = doReq(http.MethodGet, tcMediaURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Tier 3 transcode media playlist status = %d, want 200", resp.StatusCode)
	}
	tcMediaBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(tcMediaBody), "#EXTM3U") || !strings.Contains(string(tcMediaBody), "seg/0.m4s") {
		t.Fatalf("Tier 3 transcode media playlist unexpected body: %s", tcMediaBody)
	}

	// --- Step F: Direct in-process zero-copy stream & image delivery (NO HTTP 302!) ---
	resp = doReq(http.MethodGet, "/emby/Videos/"+movieHex+"/stream", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /emby/Videos/{id}/stream status = %d, want 200 (no 302)", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Fatalf("expected zero HTTP 302 redirects on /Videos/stream, got Location=%q", loc)
	}
	streamBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(streamBytes, mp4Bytes) {
		t.Fatalf("in-process stream bytes mismatch")
	}

	resp = doReq(http.MethodGet, "/emby/Items/"+movieHex+"/Images/Primary", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Images/Primary status = %d, want 200 (no 302)", resp.StatusCode)
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		t.Fatalf("expected zero HTTP 302 redirects on Images/Primary, got Location=%q", loc)
	}
	imgBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(imgBytes, posterPNG) {
		t.Fatalf("in-process image blob mismatch")
	}

	// --- Step G: Playstate Write-Through, Active Sessions & Read-Your-Writes ---
	resp = doReq(http.MethodPost, "/emby/Sessions/Capabilities/Full", capabilitiesRequest{
		SupportsMediaControl: true,
		PlayableMediaTypes:   []string{"Video"},
		SupportedCommands:    []string{"Play", "Pause", "Seek"},
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Capabilities status = %d, want 204", resp.StatusCode)
	}

	if pb0.PlaySessionID == "" || pb0.PlaySessionID == pb1.PlaySessionID {
		t.Fatal("PlaybackInfo must issue distinct playback identifiers")
	}
	// Report playing & progress at 3s into the selected 8s asset (not the item summary duration).
	resp = doReq(http.MethodPost, "/emby/Sessions/Playing", playbackProgressRequest{
		PlaySessionID: pb0.PlaySessionID,
		ItemID:        movieHex,
		MediaSourceID: idcodec.EncodeHex32(movieAssetID),
		PositionTicks: 1_000 * TicksPerMillisecond,
		PlayMethod:    "DirectPlay",
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Sessions/Playing status = %d, want 204", resp.StatusCode)
	}

	resp = doReq(http.MethodPost, "/emby/Sessions/Playing/Progress", playbackProgressRequest{
		PlaySessionID: pb0.PlaySessionID,
		ItemID:        movieHex,
		MediaSourceID: idcodec.EncodeHex32(movieAssetID),
		PositionTicks: 3_000 * TicksPerMillisecond,
		PlayMethod:    "DirectPlay",
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Sessions/Playing/Progress status = %d, want 204", resp.StatusCode)
	}

	// Active Sessions includes the live playback stream + Emby-local remote-control capabilities.
	resp = doReq(http.MethodGet, "/emby/Sessions", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /emby/Sessions status = %d, want 200", resp.StatusCode)
	}
	var sessions []sessionInfoDto
	decodeJSON(t, resp, &sessions)
	if len(sessions) != 1 || sessions[0].NowPlayingItem == nil || sessions[0].NowPlayingItem.ID != movieHex ||
		sessions[0].PlayState == nil || sessions[0].PlayState.PositionTicks != 3_000*TicksPerMillisecond ||
		!sessions[0].SupportsRemoteControl {
		t.Fatalf("unexpected active session snapshot: %+v", sessions)
	}

	// Immediate Read-Your-Writes on Resume after Progress heartbeat!
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/Resume", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Resume status = %d, want 200", resp.StatusCode)
	}
	var resume1 itemsResultDto
	decodeJSON(t, resp, &resume1)
	if resume1.TotalRecordCount != 1 || resume1.Items[0].ID != movieHex ||
		resume1.Items[0].UserData.PlaybackPositionTicks != 3_000*TicksPerMillisecond {
		t.Fatalf("Resume after Progress mismatch: %+v", resume1)
	}

	// Stop movie at 3.6s -> Resume immediately reflects 3.6s.
	resp = doReq(http.MethodPost, "/emby/Sessions/Playing/Stopped", playbackProgressRequest{
		PlaySessionID: pb0.PlaySessionID,
		ItemID:        movieHex,
		PositionTicks: 3_600 * TicksPerMillisecond,
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Stopped movie status = %d, want 204", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/Resume", nil, authHdr)
	var resume2 itemsResultDto
	decodeJSON(t, resp, &resume2)
	if resume2.TotalRecordCount != 1 || resume2.Items[0].UserData.PlaybackPositionTicks != 3_600*TicksPerMillisecond {
		t.Fatalf("Resume after Stopped mismatch: %+v", resume2)
	}

	// Stop Episode 1 at 95% duration (2_280_000 ms) -> immediately watched + NextUp returns Episode 2!
	now = now.Add(5 * time.Second)
	resp = doReq(http.MethodPost, "/emby/Sessions/Playing/Stopped", playbackProgressRequest{
		ItemID:        ep1Hex,
		PositionTicks: 2_280_000 * TicksPerMillisecond,
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Stopped ep1 status = %d, want 204", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, "/emby/Shows/NextUp?UserId="+userHex, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("NextUp status = %d, want 200", resp.StatusCode)
	}
	var nextUp itemsResultDto
	decodeJSON(t, resp, &nextUp)
	if nextUp.TotalRecordCount != 1 || nextUp.Items[0].ID != ep2Hex {
		t.Fatalf("NextUp Read-Your-Writes mismatch: got %+v, want ep2 (%s)", nextUp, ep2Hex)
	}

	// Mark/Unmark Played & Favorite endpoints.
	resp = doReq(http.MethodPost, "/emby/Users/"+userHex+"/FavoriteItems/"+movieHex, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("MarkFavorite status = %d, want 200", resp.StatusCode)
	}
	var ud userItemDataDto
	decodeJSON(t, resp, &ud)
	if !ud.IsFavorite {
		t.Fatalf("expected IsFavorite=true")
	}
	resp = doReq(http.MethodDelete, "/emby/Users/"+userHex+"/FavoriteItems/"+movieHex, nil, authHdr)
	decodeJSON(t, resp, &ud)
	if ud.IsFavorite {
		t.Fatalf("expected IsFavorite=false after DELETE")
	}

	resp = doReq(http.MethodPost, "/emby/Users/"+userHex+"/PlayedItems/"+movieHex, nil, authHdr)
	decodeJSON(t, resp, &ud)
	if !ud.Played || ud.PlaybackPositionTicks != 0 {
		t.Fatalf("expected Played=true and position=0, got %+v", ud)
	}
	resp = doReq(http.MethodDelete, "/emby/Users/"+userHex+"/PlayedItems/"+movieHex, nil, authHdr)
	decodeJSON(t, resp, &ud)
	if ud.Played {
		t.Fatalf("expected Played=false after DELETE")
	}

	// RBAC check: forbidden library 3 item returns 403.
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/"+idcodec.EncodeHex32(hiddenItemID), nil, authHdr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forbidden item status = %d, want 403", resp.StatusCode)
	}
}

func TestEmbySubtitleStreamingAndRealClientCompat(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	eventBus := bus.NewMemoryBus("node-1")
	defer func() { _ = eventBus.Close() }()

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, eventBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	defer func() { _ = idSvc.Close() }()

	allowTranscode := true
	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "pass1234",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTranscode,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}
	otherUser, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "other",
		Password:         "pass1234",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser other: %v", err)
	}

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	rawSRT := []byte("1\r\n00:00:01,500 --> 00:00:03,750\r\n你好，世界！\r\n\r\n2\r\n00:00:05,000 --> 00:00:07,200\r\nSecond line\r\n")
	srtKey, _, err := blobStore.Put(ctx, bytes.NewReader(rawSRT))
	if err != nil {
		t.Fatalf("Put srt: %v", err)
	}
	rawASS := []byte("[Script Info]\nScriptType: v4.00+\n\n[Events]\nFormat: Layer, Start, End, Style, Name, Effect, Text\nDialogue: 0,0:00:04.20,0:00:06.50,Default,,,{\\an8}Second\\NCue\nDialogue: 0,0:00:01.05,0:00:02.10,Default,,,{\\i1}First\\hASS{\\i0}\n")
	assKey, _, err := blobStore.Put(ctx, bytes.NewReader(rawASS))
	if err != nil {
		t.Fatalf("Put ass: %v", err)
	}

	mp4Bytes := buildSyntheticTestMP4()
	memStorage, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"movies/dune.mkv": mp4Bytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer func() { _ = memStorage.Close() }()

	const (
		movieItemID  int64 = 700
		movieAssetID int64 = 7001
		hiddenItemID int64 = 800
	)
	movieSummary := catalog.ItemSummary{
		ID:          movieItemID,
		LibraryID:   1,
		Kind:        catalog.KindMovie,
		Title:       "Dune",
		SortTitle:   "Dune",
		ReleaseYear: 2021,
		AddedAtUnix: now.UnixMilli(),
		DurationMS:  8000,
	}
	hiddenSummary := catalog.ItemSummary{
		ID:          hiddenItemID,
		LibraryID:   2,
		Kind:        catalog.KindMovie,
		Title:       "Restricted",
		SortTitle:   "Restricted",
		AddedAtUnix: now.UnixMilli(),
	}

	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{movieSummary},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "Vault", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{hiddenSummary},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			movieItemID: {
				ItemSummary: movieSummary,
				Overview:    "Arrakis.",
				Versions: []catalog.MediaVersion{
					{
						ID:        7000,
						ItemID:    movieItemID,
						Label:     "4K Remux",
						IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID:            movieAssetID,
								VersionID:     7000,
								LibraryID:     1,
								RelPath:       "movies/dune.mkv",
								FileSize:      int64(len(mp4Bytes)),
								Container:     "mkv",
								DurationMS:    8000,
								BitrateBPS:    12_000_000,
								MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{
										AssetID:     movieAssetID,
										StreamIndex: 0,
										Kind:        "video",
										Codec:       "h264",
										Width:       1280,
										Height:      720,
									},
									{
										AssetID:     movieAssetID,
										StreamIndex: 1,
										Kind:        "audio",
										Codec:       "aac",
										Channels:    2,
										Language:    "eng",
										IsDefault:   true,
									},
									{
										AssetID:     movieAssetID,
										StreamIndex: 2,
										Kind:        "subtitle",
										Codec:       "srt",
										Language:    "zh",
										Title:       "Simplified Chinese",
										IsDefault:   true,
										IsExternal:  true,
										BlobKey:     srtKey,
									},
									{
										AssetID:     movieAssetID,
										StreamIndex: 3,
										Kind:        "subtitle",
										Codec:       "ass",
										Language:    "ja",
										IsForced:    true,
										IsExternal:  true,
										BlobKey:     assKey,
									},
								},
							},
						},
					},
				},
			},
			hiddenItemID: {
				ItemSummary: hiddenSummary,
			},
		},
	}

	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("abcdef0123456789abcdef0123456789")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Revocations:  idSvc.RevocationCache(),
		IndexBuilder: testGoMediaIndexBuilder{},
		Assets: &testAssetResolver{
			assets: map[int64]mediaplane.AssetMeta{
				movieAssetID: {
					AssetID:       movieAssetID,
					LibraryID:     1,
					RelPath:       "movies/dune.mkv",
					FileSize:      int64(len(mp4Bytes)),
					Container:     "mkv",
					DurationMS:    8000,
					MediaRevision: 1,
				},
			},
			backend: memStorage,
		},
		Blobs: blobStore,
		Now:   clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	// Intentionally leave Blobs nil here to also verify seamless fallback via MediaPlane.ServeBlob.
	adapter := NewAdapter(Config{
		ServerName: "Goby Real Client",
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Bus:        eventBus,
		Now:        clock,
	})
	srv := httptest.NewServer(adapter.Handler())
	defer srv.Close()

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	doReq := func(method, rawPath string, body any, headers map[string]string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}
			rdr = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+rawPath, rdr)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, rawPath, err)
		}
		return resp
	}

	// 1. System/Ping (GET & POST) unauthenticated -> 200 "Emby Server"
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		resp := doReq(method, "/emby/System/Ping", nil, nil)
		bodyBytes, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(bodyBytes) != "Emby Server" {
			t.Fatalf("%s /emby/System/Ping = (%d, %q), want (200, \"Emby Server\")", method, resp.StatusCode, string(bodyBytes))
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("%s /emby/System/Ping Content-Type = %q", method, resp.Header.Get("Content-Type"))
		}
	}

	// 2. Users/Public -> 200 []
	resp := doReq(http.MethodGet, "/emby/Users/Public", nil, nil)
	rawPublic, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(rawPublic)) != "[]" {
		t.Fatalf("GET /emby/Users/Public = (%d, %q), want (200, \"[]\")", resp.StatusCode, string(rawPublic))
	}

	// 3. System/Info requires auth -> 401 without token
	resp = doReq(http.MethodGet, "/emby/System/Info", nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /emby/System/Info = %d, want 401", resp.StatusCode)
	}

	// Authenticate
	rawToken, _, err := idSvc.Authenticate(ctx, "viewer", "pass1234", "Infuse", "infuse-1", "emby", 0)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	authHdr := map[string]string{"X-Emby-Token": rawToken}
	userHex := idcodec.EncodeHex32(user.ID)
	otherHex := idcodec.EncodeHex32(otherUser.ID)
	movieHex := idcodec.EncodeHex32(movieItemID)
	assetHex := idcodec.EncodeHex32(movieAssetID)

	// 4. Authenticated System/Info
	resp = doReq(http.MethodGet, "/emby/System/Info", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /emby/System/Info = %d, want 200", resp.StatusCode)
	}
	var sysInfo systemInfoDto
	decodeJSON(t, resp, &sysInfo)
	if sysInfo.ServerName != "Goby Real Client" || sysInfo.OperatingSystem != "Linux" ||
		sysInfo.HasPendingRestart || !sysInfo.SupportsLibraryMonitor || sysInfo.Version == "" || sysInfo.ID == "" {
		t.Fatalf("unexpected SystemInfo: %+v", sysInfo)
	}

	// 5. GET /emby/Users/{userId}
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /emby/Users/{id} = %d, want 200", resp.StatusCode)
	}
	var userDto embyUserDto
	decodeJSON(t, resp, &userDto)
	if userDto.Name != "viewer" || !userDto.Policy.EnableMediaPlayback ||
		!userDto.Policy.EnableAudioPlaybackTranscoding || !userDto.Policy.EnableVideoPlaybackTranscoding ||
		!userDto.Policy.EnablePlaybackRemuxing || userDto.Policy.IsAdministrator || userDto.Policy.IsDisabled {
		t.Fatalf("unexpected User DTO: %+v", userDto)
	}
	// Non-admin accessing another user returns 403.
	resp = doReq(http.MethodGet, "/emby/Users/"+otherHex, nil, authHdr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET other user profile = %d, want 403", resp.StatusCode)
	}

	// 6. GET /emby/Items (without /Users/{userId} prefix — VidHub & Infuse)
	resp = doReq(http.MethodGet, "/emby/Items?IncludeItemTypes=Movie", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /emby/Items = %d, want 200", resp.StatusCode)
	}
	var topItems itemsResultDto
	decodeJSON(t, resp, &topItems)
	if topItems.TotalRecordCount != 1 || topItems.Items[0].ID != movieHex {
		t.Fatalf("unexpected /emby/Items response: %+v", topItems)
	}

	// 7. HEAD /emby/Videos/{id}/stream.mkv (Infuse / AVPlayer / mpv probe)
	resp = doReq(http.MethodHead, "/emby/Videos/"+movieHex+"/stream.mkv", nil, authHdr)
	headBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /emby/Videos/{id}/stream.mkv = %d, want 200", resp.StatusCode)
	}
	if len(headBody) != 0 {
		t.Fatalf("expected empty body for HEAD, got %d bytes", len(headBody))
	}
	if resp.Header.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("HEAD Accept-Ranges = %q, want bytes", resp.Header.Get("Accept-Ranges"))
	}
	if resp.Header.Get("Content-Length") != fmt.Sprintf("%d", len(mp4Bytes)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", resp.Header.Get("Content-Length"), len(mp4Bytes))
	}

	// 8. DELETE /emby/Videos/ActiveEncodings -> 204
	resp = doReq(http.MethodDelete, "/emby/Videos/ActiveEncodings", nil, authHdr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /emby/Videos/ActiveEncodings = %d, want 204", resp.StatusCode)
	}

	// 9. GET /emby/Items/{id}/ThemeMedia -> 200 valid empty ThemeMedia JSON
	resp = doReq(http.MethodGet, "/emby/Items/"+movieHex+"/ThemeMedia", nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET ThemeMedia = %d, want 200", resp.StatusCode)
	}
	var theme themeMediaResultDto
	decodeJSON(t, resp, &theme)
	if theme.ThemeVideosResult.Items == nil || theme.ThemeSongsResult.Items == nil || theme.SoundtrackSongsResult.Items == nil ||
		theme.ThemeVideosResult.TotalRecordCount != 0 || theme.ThemeSongsResult.TotalRecordCount != 0 || theme.SoundtrackSongsResult.TotalRecordCount != 0 {
		t.Fatalf("unexpected ThemeMedia: %+v", theme)
	}

	// 10. GET /emby/Users/{userId}/Items/{itemId} includes populated MediaSources with external subtitle DeliveryUrl & DisplayTitle
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/"+movieHex, nil, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET item detail = %d, want 200", resp.StatusCode)
	}
	var itemDetail baseItemDto
	decodeJSON(t, resp, &itemDetail)
	if len(itemDetail.MediaSources) != 1 {
		t.Fatalf("expected 1 MediaSource on item detail, got %d", len(itemDetail.MediaSources))
	}
	var detailSRTStream, detailASSStream *mediaStreamDto
	for i := range itemDetail.MediaSources[0].MediaStreams {
		st := &itemDetail.MediaSources[0].MediaStreams[i]
		if st.Index == 2 {
			detailSRTStream = st
		}
		if st.Index == 3 {
			detailASSStream = st
		}
	}
	if detailSRTStream == nil || detailASSStream == nil {
		t.Fatalf("missing subtitle streams on item detail MediaSources: %+v", itemDetail.MediaSources[0].MediaStreams)
	}
	if detailSRTStream.DisplayTitle == "" || !detailSRTStream.IsTextSubtitleStream || !detailSRTStream.SupportsExternalStream ||
		detailSRTStream.DeliveryMethod != "External" || !strings.HasPrefix(detailSRTStream.DeliveryURL, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=", movieHex, assetHex)) {
		t.Fatalf("unexpected detail SRT MediaStream: %+v", detailSRTStream)
	}
	if detailASSStream.DisplayTitle != "Japanese - Forced" || !detailASSStream.IsTextSubtitleStream || !detailASSStream.SupportsExternalStream ||
		detailASSStream.DeliveryMethod != "External" || !strings.HasPrefix(detailASSStream.DeliveryURL, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/3/Stream.vtt?ticket=", movieHex, assetHex)) {
		t.Fatalf("unexpected detail ASS MediaStream: %+v", detailASSStream)
	}

	// 11. On-the-fly SRT -> WebVTT conversion via ticket-authenticated DeliveryUrl (zero auth headers!)
	resp = doReq(http.MethodGet, detailSRTStream.DeliveryURL, nil, nil)
	srtVTTBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET SRT->VTT %s = %d, want 200", detailSRTStream.DeliveryURL, resp.StatusCode)
	}
	if resp.Header.Get("Content-Type") != "text/vtt; charset=utf-8" {
		t.Fatalf("SRT->VTT Content-Type = %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Cache-Control") != "private, max-age=86400" {
		t.Fatalf("SRT->VTT Cache-Control = %q", resp.Header.Get("Cache-Control"))
	}
	if !strings.HasPrefix(string(srtVTTBytes), "WEBVTT\n\n") || !strings.Contains(string(srtVTTBytes), "00:00:01.500 --> 00:00:03.750\n你好，世界！") {
		t.Fatalf("unexpected SRT->VTT payload: %q", string(srtVTTBytes))
	}

	// 12. On-the-fly ASS -> WebVTT conversion (including startPosTicks route variant & HEAD)
	resp = doReq(http.MethodGet, detailASSStream.DeliveryURL, nil, nil)
	assVTTBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET ASS->VTT = %d, want 200", resp.StatusCode)
	}
	wantASSVTT := "WEBVTT\n\n00:00:01.050 --> 00:00:02.100\nFirst ASS\n\n00:00:04.200 --> 00:00:06.500\nSecond\nCue\n"
	if string(assVTTBytes) != wantASSVTT {
		t.Fatalf("ASS->VTT mismatch:\ngot:  %q\nwant: %q", string(assVTTBytes), wantASSVTT)
	}

	// Route with startPosTicks segment + Emby auth token
	resp = doReq(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/3/0/Stream.vtt", movieHex, assetHex), nil, authHdr)
	assVTTWithTicks, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(assVTTWithTicks) != wantASSVTT {
		t.Fatalf("GET ASS->VTT with startPosTicks = (%d, %q)", resp.StatusCode, string(assVTTWithTicks))
	}

	// HEAD on subtitle endpoint
	resp = doReq(http.MethodHead, detailASSStream.DeliveryURL, nil, nil)
	subHeadBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(subHeadBody) != 0 || resp.Header.Get("Content-Type") != "text/vtt; charset=utf-8" {
		t.Fatalf("HEAD subtitle = (%d, body=%d, ct=%q)", resp.StatusCode, len(subHeadBody), resp.Header.Get("Content-Type"))
	}

	// 13. PlaybackInfo with Infuse/Emby client advertising External ASS & SRT -> chooses original format!
	resp = doReq(http.MethodPost, "/emby/Items/"+movieHex+"/PlaybackInfo", playbackInfoRequest{
		DeviceProfile: &embyDeviceProfile{
			Name: "Infuse",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
			SubtitleProfiles: []embySubtitleProfile{
				{Format: "ass", Method: "External"},
				{Format: "srt", Method: "External"},
				{Format: "vtt", Method: "External"},
			},
		},
	}, authHdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PlaybackInfo Infuse = %d, want 200", resp.StatusCode)
	}
	var pbInfuse playbackInfoResponse
	decodeJSON(t, resp, &pbInfuse)
	var rawSRTURL, rawASSURL string
	for _, st := range pbInfuse.MediaSources[0].MediaStreams {
		if st.Index == 2 {
			rawSRTURL = st.DeliveryURL
		}
		if st.Index == 3 {
			rawASSURL = st.DeliveryURL
		}
	}
	if !strings.Contains(rawSRTURL, "/Subtitles/2/Stream.srt?ticket=") {
		t.Fatalf("expected Stream.srt for Infuse client, got %q", rawSRTURL)
	}
	if !strings.Contains(rawASSURL, "/Subtitles/3/Stream.ass?ticket=") {
		t.Fatalf("expected Stream.ass for Infuse client, got %q", rawASSURL)
	}

	// Fetch raw ASS passthrough
	resp = doReq(http.MethodGet, rawASSURL, nil, nil)
	gotRawASS, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "text/x-ssa; charset=utf-8" || !bytes.Equal(gotRawASS, rawASS) {
		t.Fatalf("raw ASS passthrough mismatch: status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), string(gotRawASS))
	}

	// Fetch raw SRT passthrough
	resp = doReq(http.MethodGet, rawSRTURL, nil, nil)
	gotRawSRT, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/x-subrip; charset=utf-8" || !bytes.Equal(gotRawSRT, rawSRT) {
		t.Fatalf("raw SRT passthrough mismatch: status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), string(gotRawSRT))
	}

	// 14. Missing stream -> 404, unauthenticated -> 401, forbidden item -> 403
	resp = doReq(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/99/Stream.vtt", movieHex, assetHex), nil, authHdr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing subtitle stream = %d, want 404", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt", movieHex, assetHex), nil, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated subtitle stream = %d, want 401", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt", idcodec.EncodeHex32(hiddenItemID), assetHex), nil, authHdr)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("forbidden item subtitle stream = %d, want 403", resp.StatusCode)
	}
}

func TestTranslateDeviceProfileNonCartesianDirectPlay(t *testing.T) {
	dp := &embyDeviceProfile{
		Name: "Web Browser Matrix",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
			{Type: "Video", Container: "webm", VideoCodec: "vp9", AudioCodec: "opus"},
		},
	}

	cap := translateDeviceProfile(dp, playbackInfoRequest{})
	if len(cap.DirectPlayProfiles) != 2 {
		t.Fatalf("expected 2 structured DirectPlayProfiles, got %d (%+v)", len(cap.DirectPlayProfiles), cap.DirectPlayProfiles)
	}

	// Cross-product combo MP4 + VP9 + AAC must NOT direct-play!
	mp4VP9Plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   1,
			Container: "mp4",
			Video:     &playback.VideoStream{Index: 0, Codec: "vp9", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan MP4+VP9+AAC: %v", err)
	}
	if mp4VP9Plan.Tier == playback.TierDirectPlay {
		t.Fatalf("MP4+VP9+AAC must NOT direct-play across distinct profiles, got %+v", mp4VP9Plan)
	}

	// Valid MP4 + H264 + AAC direct-plays.
	mp4H264Plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   2,
			Container: "mp4",
			Video:     &playback.VideoStream{Index: 0, Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan MP4+H264+AAC: %v", err)
	}
	if mp4H264Plan.Tier != playback.TierDirectPlay {
		t.Fatalf("expected MP4+H264+AAC TierDirectPlay, got %s", mp4H264Plan.Tier)
	}

	// Valid WebM + VP9 + Opus direct-plays.
	webmVP9Plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   3,
			Container: "webm",
			Video:     &playback.VideoStream{Index: 0, Codec: "vp9", Width: 1920, Height: 1080, BitDepth: 8},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "opus", Channels: 2, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan WebM+VP9+Opus: %v", err)
	}
	if webmVP9Plan.Tier != playback.TierDirectPlay {
		t.Fatalf("expected WebM+VP9+Opus TierDirectPlay, got %s", webmVP9Plan.Tier)
	}
}

func TestTranslateDeviceProfilePerCodecConstraints(t *testing.T) {
	dp := &embyDeviceProfile{
		Name: "4K HDR TV with 1080p 8-bit H.264",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264,hevc", AudioCodec: "aac,eac3"},
		},
		CodecProfiles: []embyCodecProfile{
			{
				Type:  "Video",
				Codec: "h264",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "Width", Value: "1920"},
					{Condition: "LessThanEqual", Property: "Height", Value: "1080"},
					{Condition: "LessThanEqual", Property: "VideoBitDepth", Value: "8"},
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR"},
				},
			},
			{
				Type:  "Video",
				Codec: "hevc",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "Width", Value: "3840"},
					{Condition: "LessThanEqual", Property: "Height", Value: "2160"},
					{Condition: "LessThanEqual", Property: "VideoBitDepth", Value: "10"},
					{Condition: "EqualsAny", Property: "VideoRangeType", Value: "SDR|HDR10"},
				},
			},
			{
				Type:  "VideoAudio",
				Codec: "aac",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "AudioChannels", Value: "2"},
				},
			},
			{
				Type:  "VideoAudio",
				Codec: "eac3",
				Conditions: []embyProfileCondition{
					{Condition: "LessThanEqual", Property: "AudioChannels", Value: "6"},
				},
			},
		},
	}

	cap := translateDeviceProfile(dp, playbackInfoRequest{})
	if cap.MaxWidth != 0 || cap.MaxHeight != 0 || cap.Supports10Bit || cap.SupportsHDR || cap.MaxAudioChannels != 0 {
		t.Fatalf("codec-specific CodecProfiles must not leak into global fields: %+v", cap)
	}

	// 1. 4K 10-bit HDR HEVC + EAC3 5.1 direct-plays (not capped by H.264's 1920x1080 limit).
	hevcPlan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   10,
			Container: "mkv",
			Video: &playback.VideoStream{
				Index:    0,
				Codec:    "hevc",
				Width:    3840,
				Height:   2160,
				BitDepth: 10,
				HDR:      true,
			},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "eac3", Channels: 6, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan 4K HDR HEVC: %v", err)
	}
	if hevcPlan.Tier != playback.TierDirectPlay {
		t.Fatalf("expected 4K 10-bit HDR HEVC to direct-play, got %s (%s)", hevcPlan.Tier, hevcPlan.TranscodeReason)
	}

	// 2. 10-bit H.264 (Hi10P) is forced to transcode (HEVC's 10-bit support does not leak to H.264).
	h264Hi10Plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   11,
			Container: "mkv",
			Video: &playback.VideoStream{
				Index:    0,
				Codec:    "h264",
				Width:    1920,
				Height:   1080,
				BitDepth: 10,
			},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan 10-bit H.264: %v", err)
	}
	if h264Hi10Plan.Tier != playback.TierWindowTranscode {
		t.Fatalf("expected 10-bit H.264 to transcode, got %s", h264Hi10Plan.Tier)
	}

	// 3. Per-codec audio constraint: AAC 5.1 triggers Tier 2 hybrid audio transcode while video copies.
	aac51Plan, err := playback.Plan(playback.PlanRequest{
		Asset: playback.AssetDescriptor{
			AssetID:   12,
			Container: "mkv",
			Video: &playback.VideoStream{
				Index:    0,
				Codec:    "h264",
				Width:    1920,
				Height:   1080,
				BitDepth: 8,
			},
			AudioStreams: []playback.AudioStream{
				{Index: 1, Codec: "aac", Channels: 6, IsDefault: true},
			},
		},
		Client:         cap,
		AllowTranscode: true,
	})
	if err != nil {
		t.Fatalf("Plan AAC 5.1: %v", err)
	}
	if aac51Plan.Tier != playback.TierDemuxedHybrid || aac51Plan.TargetChannels != 2 {
		t.Fatalf("expected AAC 5.1 to trigger TierDemuxedHybrid 2ch, got tier=%s ch=%d", aac51Plan.Tier, aac51Plan.TargetChannels)
	}
}

func TestEmbyPlaybackInfoRegistersStructuredTranscodeSpec(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	eventBus := bus.NewMemoryBus("node-spec")
	defer func() { _ = eventBus.Close() }()

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, eventBus, identity.WithBcryptCost(4), identity.WithClock(clock))
	defer func() { _ = idSvc.Close() }()

	allowTranscode := true
	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTranscode,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "bob", "secret123", "TestClient", "dev-spec", "127.0.0.1", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	_ = user

	const (
		itemID  int64 = 700
		assetID int64 = 7001
	)
	summary := catalog.ItemSummary{
		ID:          itemID,
		LibraryID:   1,
		Kind:        catalog.KindMovie,
		Title:       "Ultrawide HDR",
		SortTitle:   "Ultrawide HDR",
		DurationMS:  7_200_000,
		AddedAtUnix: now.UnixMilli(),
	}
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items:   []catalog.ItemSummary{summary},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: summary,
				Versions: []catalog.MediaVersion{
					{
						ID:        7100,
						ItemID:    itemID,
						Label:     "4K HDR Scope",
						IsDefault: true,
						Assets: []catalog.MediaAsset{
							{
								ID:            assetID,
								VersionID:     7100,
								LibraryID:     1,
								RelPath:       "movies/ultrawide.mkv",
								FileSize:      50 << 30,
								Container:     "mkv",
								DurationMS:    7_200_000,
								BitrateBPS:    30_000_000,
								MediaRevision: 1,
								Streams: []catalog.MediaStream{
									{
										AssetID:       assetID,
										StreamIndex:   0,
										Kind:          "video",
										Codec:         "hevc",
										BitDepth:      10,
										Width:         3840,
										Height:        1600,
										ColorTransfer: "smpte2084",
									},
									{
										AssetID:     assetID,
										StreamIndex: 1,
										Kind:        "audio",
										Codec:       "eac3",
										Channels:    6,
										Language:    "eng",
										IsDefault:   true,
									},
									{
										AssetID:     assetID,
										StreamIndex: 2,
										Kind:        "audio",
										Codec:       "aac",
										Channels:    2,
										Language:    "jpn",
									},
									{
										AssetID:     assetID,
										StreamIndex: 3,
										Kind:        "subtitle",
										Codec:       "pgs",
										Language:    "eng",
									},
								},
							},
						},
					},
				},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("catSvc.RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Now:    clock,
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

	audioIdx := 2
	subIdx := 3
	bodyBytes, err := json.Marshal(playbackInfoRequest{
		MaxStreamingBitrate: 8_000_000,
		AudioStreamIndex:    &audioIdx,
		SubtitleStreamIndex: &subIdx,
		DeviceProfile: &embyDeviceProfile{
			Name: "1080p SDR Browser",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
			CodecProfiles: []embyCodecProfile{
				{
					Type:  "Video",
					Codec: "h264",
					Conditions: []embyProfileCondition{
						{Condition: "LessThanEqual", Property: "Width", Value: "1920"},
						{Condition: "LessThanEqual", Property: "Height", Value: "1080"},
						{Condition: "LessThanEqual", Property: "VideoBitDepth", Value: "8"},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/emby/Items/"+idcodec.EncodeHex32(itemID)+"/PlaybackInfo", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", tok)
	rec := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var pb playbackInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pb); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	if len(pb.MediaSources) != 1 {
		t.Fatalf("expected 1 media source, got %d", len(pb.MediaSources))
	}
	tcURL := pb.MediaSources[0].TranscodingURL
	prefix := fmt.Sprintf("/media/v1/assets/%d/transcode/", assetID)
	rest, ok := strings.CutPrefix(tcURL, prefix)
	if !ok {
		t.Fatalf("unexpected TranscodingURL %q", tcURL)
	}
	profileHash, _, ok := strings.Cut(rest, "/master.m3u8")
	if !ok || profileHash == "" {
		t.Fatalf("could not extract profileHash from %q", tcURL)
	}

	// Verify stateless multi-node decoding: a completely fresh mediaplane.Service
	// (simulating Node B with zero shared memory) reconstructs the exact same TranscodeSpec.
	nodeB, err := mediaplane.NewService(mediaplane.Config{Signer: signer})
	if err != nil {
		t.Fatalf("mediaplane.NewService(nodeB): %v", err)
	}
	spec, found := nodeB.LookupTranscodeSpec(profileHash)
	if !found {
		t.Fatalf("expected stateless TranscodeSpec decode on Node B for profileHash %q", profileHash)
	}
	if spec.TargetWidth != 1920 || spec.TargetHeight != 800 {
		t.Fatalf("expected aspect-ratio dimensions 1920x800, got %dx%d", spec.TargetWidth, spec.TargetHeight)
	}
	if spec.VideoCodec != "h264" || spec.AudioCodec != "" || spec.TargetBitDepth != 8 || !spec.ToneMapSDR {
		t.Fatalf("unexpected codec/HDR fields in decoupled video TranscodeSpec: %+v", spec)
	}
	if spec.SelectedAudioIdx != -1 || spec.BurnSubtitleIdx != 3 {
		t.Fatalf("expected decoupled video SelectedAudioIdx=-1, BurnSubtitleIdx=3, got %+v", spec)
	}
	if !strings.Contains(pb.MediaSources[0].TranscodingURL, "audio_profile=audio-aac-c2-a2") {
		t.Fatalf("expected decoupled audio_profile=audio-aac-c2-a2 in TranscodingURL, got %q", pb.MediaSources[0].TranscodingURL)
	}
}

func TestEmbyPlaybackInfoServerVideoCodecsAndInterlaced(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	evBus := bus.NewMemoryBus("emby-p1-bus")
	defer func() { _ = evBus.Close() }()

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()

	allowTC := true
	_, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "embyuser",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "embyuser", "secret123", "EmbyWeb", "dev1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	const itemID int64 = 5501
	const assetID int64 = 6501
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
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

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("e"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, GridDurationMS: 2000})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	diag := playback.NewDecisionLog(16)
	adapter := NewAdapter(Config{
		Identity:          idSvc,
		Catalog:           catSvc,
		MediaPlane:        mpSvc,
		Diagnostics:       diag,
		ServerVideoCodecs: []string{"av1"},
		GridDurationMS:    2000,
		Now:               func() time.Time { return now },
	})

	body := `{"DeviceProfile":{"DirectPlayProfiles":[{"Container":"mp4","VideoCodec":"h264,av1","AudioCodec":"aac","Type":"Video"}]}}`
	req := httptest.NewRequest(http.MethodPost, "/emby/Items/"+idcodec.EncodeHex32(itemID)+"/PlaybackInfo", strings.NewReader(body))
	req.Header.Set("X-Emby-Token", tok)
	rec := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PlaybackInfo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pb playbackInfoResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &pb); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	if len(pb.MediaSources) != 1 || pb.MediaSources[0].SupportsDirectPlay || !strings.Contains(pb.MediaSources[0].TranscodingURL, "-av1-none-") {
		t.Fatalf("expected interlaced asset + ServerVideoCodecs=[av1] to transcode to AV1, got %+v", pb.MediaSources)
	}
}

func TestEmbyRemoteControlOwnershipAndImageAuthorization(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	eventBus := bus.NewMemoryBus("emby-authz-bus")
	defer func() { _ = eventBus.Close() }()

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, eventBus, identity.WithBcryptCost(4), identity.WithClock(nowFn))
	defer func() { _ = idSvc.Close() }()

	alice, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "alice-pass!",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser(alice): %v", err)
	}
	bob, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "bob-pass!",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{2},
	})
	if err != nil {
		t.Fatalf("CreateUser(bob): %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "admin-pass!",
		Role:     identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}

	aliceTok1, aliceP1, err := idSvc.Authenticate(ctx, "alice", "alice-pass!", "iPhone", "alice-phone", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(alice #1): %v", err)
	}
	aliceTok2, aliceP2, err := idSvc.Authenticate(ctx, "alice", "alice-pass!", "AppleTV", "alice-tv", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(alice #2): %v", err)
	}
	bobTok, bobP, err := idSvc.Authenticate(ctx, "bob", "bob-pass!", "Web", "bob-web", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(bob): %v", err)
	}
	adminTok, _, err := idSvc.Authenticate(ctx, "admin", "admin-pass!", "AdminWeb", "admin-web", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate(admin): %v", err)
	}

	blobStore := blob.NewMemoryStore()
	pubPoster := []byte("\x89PNG\r\n\x1a\npublic-poster")
	privPoster := []byte("\x89PNG\r\n\x1a\nprivate-poster")
	pubPosterKey, _, err := blobStore.Put(ctx, bytes.NewReader(pubPoster))
	if err != nil {
		t.Fatalf("Put(pubPoster): %v", err)
	}
	privPosterKey, _, err := blobStore.Put(ctx, bytes.NewReader(privPoster))
	if err != nil {
		t.Fatalf("Put(privPoster): %v", err)
	}

	const (
		pubItemID  int64 = 1001
		privItemID int64 = 2002
	)
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Public Movies", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items: []catalog.ItemSummary{
					{ID: pubItemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Public Film", SortTitle: "Public Film", PosterBlobKey: pubPosterKey},
				},
			},
			2: {
				Library: catalog.LibraryView{ID: 2, Name: "Bob Private", Kind: catalog.LibraryKindMovie, ItemCount: 1},
				Items: []catalog.ItemSummary{
					{ID: privItemID, LibraryID: 2, Kind: catalog.KindMovie, Title: "Private Film", SortTitle: "Private Film", PosterBlobKey: privPosterKey},
				},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	psSvc := playstate.NewService(playstate.NewMemoryStore(), eventBus, playstate.Config{NodeID: "emby-authz-node"})
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
		Blobs:       blobStore,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Bus:        eventBus,
		Now:        nowFn,
	})
	if err := adapter.Start(ctx); err != nil {
		t.Fatalf("adapter.Start: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Track remote control commands published on the bus.
	var (
		cmdMu    sync.Mutex
		commands []remoteControlBusMsg
	)
	unsub := eventBus.Subscribe(topicEmbyRemoteControl, func(_ context.Context, ev bus.Event) {
		var msg remoteControlBusMsg
		if err := json.Unmarshal(ev.Payload, &msg); err == nil && msg.Kind == "command" {
			cmdMu.Lock()
			commands = append(commands, msg)
			cmdMu.Unlock()
		}
	})
	defer unsub()

	doReq := func(method, target, tok string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if tok != "" {
			req.Header.Set("X-Emby-Token", tok)
		}
		rec := httptest.NewRecorder()
		adapter.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Register capabilities for Alice's TV (session 2) and Bob's Web session.
	if rec := doReq(http.MethodPost, "/emby/Sessions/Capabilities/Full", aliceTok2); rec.Code != http.StatusNoContent {
		t.Fatalf("Alice TV capabilities status = %d, want 204", rec.Code)
	}
	if rec := doReq(http.MethodPost, "/emby/Sessions/Capabilities/Full", bobTok); rec.Code != http.StatusNoContent {
		t.Fatalf("Bob capabilities status = %d, want 204", rec.Code)
	}

	bobSessHex := idcodec.EncodeHex32(bobP.SessionID)
	aliceSess1Hex := idcodec.EncodeHex32(aliceP1.SessionID)
	aliceSess2Hex := idcodec.EncodeHex32(aliceP2.SessionID)
	unknownSessHex := idcodec.EncodeHex32(999999)

	// --- 1. Emby Remote Control Ownership ---
	// Cross-user command (Alice -> Bob's session) MUST be 403 Forbidden.
	if rec := doReq(http.MethodPost, "/emby/Sessions/"+bobSessHex+"/Playing/Pause", aliceTok1); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-user remote play command status = %d, want 403", rec.Code)
	}
	// Unknown session ID command by non-admin MUST be 403 Forbidden.
	if rec := doReq(http.MethodPost, "/emby/Sessions/"+unknownSessHex+"/Playing/Pause", aliceTok1); rec.Code != http.StatusForbidden {
		t.Fatalf("unknown session remote play command status = %d, want 403", rec.Code)
	}
	cmdMu.Lock()
	if len(commands) != 0 {
		cmdMu.Unlock()
		t.Fatalf("expected 0 bus commands from unauthorized callers, got %d", len(commands))
	}
	cmdMu.Unlock()

	// Own session command (Alice phone -> Alice phone) succeeds.
	if rec := doReq(http.MethodPost, "/emby/Sessions/"+aliceSess1Hex+"/Playing/Pause", aliceTok1); rec.Code != http.StatusNoContent {
		t.Fatalf("self session remote play command status = %d, want 204", rec.Code)
	}
	// Same user controlling another owned device (Alice phone -> Alice TV) succeeds.
	if rec := doReq(http.MethodPost, "/emby/Sessions/"+aliceSess2Hex+"/Playing/Unpause", aliceTok1); rec.Code != http.StatusNoContent {
		t.Fatalf("same-user secondary device remote play command status = %d, want 204", rec.Code)
	}
	// Admin controlling Bob's session succeeds.
	if rec := doReq(http.MethodPost, "/emby/Sessions/"+bobSessHex+"/Playing/Stop", adminTok); rec.Code != http.StatusNoContent {
		t.Fatalf("admin remote play command status = %d, want 204", rec.Code)
	}

	// --- 2. Emby Image Endpoint Authorization ---
	pubHex := idcodec.EncodeHex32(pubItemID)
	privHex := idcodec.EncodeHex32(privItemID)

	// Anonymous request MUST be rejected with 401 Unauthorized (never AllLibraries=true!).
	if rec := doReq(http.MethodGet, "/emby/Items/"+pubHex+"/Images/Primary", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated public image status = %d, want 401", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/emby/Items/"+privHex+"/Images/Primary", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated private image status = %d, want 401", rec.Code)
	}

	// Alice (granted library 1 only) cannot fetch Bob's private library 2 poster via header or api_key.
	if rec := doReq(http.MethodGet, "/emby/Items/"+privHex+"/Images/Primary", aliceTok1); rec.Code != http.StatusForbidden {
		t.Fatalf("Alice fetching private library image via header status = %d, want 403", rec.Code)
	}
	if rec := doReq(http.MethodGet, "/emby/Items/"+privHex+"/Images/Primary?api_key="+aliceTok1, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("Alice fetching private library image via api_key status = %d, want 403", rec.Code)
	}

	// Alice CAN fetch public library 1 poster via ?api_key= (standard Emby <img> auth).
	rec := doReq(http.MethodGet, "/emby/Items/"+pubHex+"/Images/Primary?api_key="+aliceTok1, "")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), pubPoster) {
		t.Fatalf("Alice fetching allowed image via api_key = (%d, %q), want (200, pubPoster)", rec.Code, rec.Body.String())
	}

	// Valid object-scoped blob ticket authenticates the user and STILL enforces library RBAC + object scope!
	aliceTicket, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        alice.ID,
		SessionID:     aliceP1.SessionID,
		PolicyVersion: alice.PolicyVersion,
		BlobKey:       pubPosterKey,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(alice): %v", err)
	}
	rec = doReq(http.MethodGet, "/emby/Items/"+pubHex+"/Images/Primary?ticket="+aliceTicket, "")
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), pubPoster) {
		t.Fatalf("Alice fetching allowed image via signed ticket = (%d, %q), want (200, pubPoster)", rec.Code, rec.Body.String())
	}
	if rec := doReq(http.MethodGet, "/emby/Items/"+privHex+"/Images/Primary?ticket="+aliceTicket, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("Alice fetching private image via signed ticket status = %d, want 403", rec.Code)
	}

	// Bob CAN fetch Bob's private library 2 poster.
	rec = doReq(http.MethodGet, "/emby/Items/"+privHex+"/Images/Primary", bobTok)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), privPoster) {
		t.Fatalf("Bob fetching own private image = (%d, %q), want (200, privPoster)", rec.Code, rec.Body.String())
	}
	_ = bob
}

type countingIdentityRepo struct {
	identity.Repository
	getUserCalls atomic.Int64
}

func (c *countingIdentityRepo) GetUser(ctx context.Context, userID int64) (identity.User, error) {
	c.getUserCalls.Add(1)
	return c.Repository.GetUser(ctx, userID)
}

func TestEmbyBlobTicketPreAuthNoIdentityLookupAndNilIdentityFailClosed(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()

	baseRepo := identity.NewMemoryRepository()
	countRepo := &countingIdentityRepo{Repository: baseRepo}
	idSvc := identity.NewService(countRepo, nil, identity.WithClock(func() time.Time { return now }))

	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "viewer-pass",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	blobStore := blob.NewMemoryStore()
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("\xff\xd8\xff\xe0poster")))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	subKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n")))
	if err != nil {
		t.Fatalf("put sub: %v", err)
	}

	const (
		itemID  int64 = 101
		assetID int64 = 201
	)
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
				Items: []catalog.ItemSummary{{
					ID:            itemID,
					LibraryID:     1,
					Kind:          catalog.KindMovie,
					Title:         "Safe Movie",
					PosterBlobKey: posterKey,
				}},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: catalog.ItemSummary{
					ID:            itemID,
					LibraryID:     1,
					Kind:          catalog.KindMovie,
					Title:         "Safe Movie",
					PosterBlobKey: posterKey,
				},
				Versions: []catalog.MediaVersion{{
					ID: 1,
					Assets: []catalog.MediaAsset{{
						ID: assetID,
						Streams: []catalog.MediaStream{{
							Kind:        "subtitle",
							StreamIndex: 2,
							Codec:       "vtt",
							BlobKey:     subKey,
						}},
					}},
				}},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	ring, err := ticket.ParseKeyRing("", strings.Repeat("e", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Blobs:  blobStore,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        func() time.Time { return now },
	})
	h := adapter.Handler()

	itemHex := idcodec.EncodeHex32(itemID)
	assetHex := idcodec.EncodeHex32(assetID)

	// Forged blob tickets carrying matching 8-char prefixes and fake 22-char MACs
	// MUST be rejected by HMAC verification with ZERO identity.GetUserByID calls!
	forgedPosterTok := fmt.Sprintf("b1.1.%d.0.0.%d.%s.AAAAAAAAAAAAAAAAAAAAAA", user.ID, now.Add(time.Hour).Unix(), posterKey[:8])
	forgedSubTok := fmt.Sprintf("b1.1.%d.0.0.%d.%s.AAAAAAAAAAAAAAAAAAAAAA", user.ID, now.Add(time.Hour).Unix(), subKey[:8])

	countBefore := countRepo.getUserCalls.Load()
	imgRec := httptest.NewRecorder()
	h.ServeHTTP(imgRec, httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/Images/Primary?ticket="+forgedPosterTok, nil))
	if imgRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged poster ticket status = %d, want 401", imgRec.Code)
	}
	subRec := httptest.NewRecorder()
	h.ServeHTTP(subRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemHex, assetHex, forgedSubTok), nil))
	if subRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged subtitle ticket status = %d, want 401", subRec.Code)
	}
	if delta := countRepo.getUserCalls.Load() - countBefore; delta != 0 {
		t.Fatalf("forged blob tickets triggered %d identity GetUserByID calls before HMAC verification, want 0", delta)
	}

	// Nil identity service MUST fail closed (503) on subtitle ticket requests (never AllLibraries: true).
	validSubTok, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        user.ID,
		SessionID:     1,
		PolicyVersion: user.PolicyVersion,
		BlobKey:       subKey,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}
	noIDAdapter := NewAdapter(Config{
		Identity:   nil,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        func() time.Time { return now },
	})
	nilRec := httptest.NewRecorder()
	noIDAdapter.Handler().ServeHTTP(nilRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemHex, assetHex, validSubTok), nil))
	if nilRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("subtitle request with nil identity status = %d, want 503 (fail-closed)", nilRec.Code)
	}
}

type countingCatalogRepo struct {
	*testCatalogRepo
	getDetailCalls atomic.Int64
}

func (r *countingCatalogRepo) GetItemDetail(ctx context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.getDetailCalls.Add(1)
	return r.testCatalogRepo.GetItemDetail(ctx, itemID)
}

func TestEmbyBlobTicketPreAuthNoCatalogLookupAndCrossObjectReplay(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()

	baseIDRepo := identity.NewMemoryRepository()
	countIDRepo := &countingIdentityRepo{Repository: baseIDRepo}
	idSvc := identity.NewService(countIDRepo, nil, identity.WithClock(func() time.Time { return now }))

	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "viewer-pass",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	blobStore := blob.NewMemoryStore()
	posterAKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("\xff\xd8\xff\xe0poster-a")))
	if err != nil {
		t.Fatalf("put poster A: %v", err)
	}
	posterBKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("\xff\xd8\xff\xe0poster-b")))
	if err != nil {
		t.Fatalf("put poster B: %v", err)
	}
	subAKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nSub A\n")))
	if err != nil {
		t.Fatalf("put sub A: %v", err)
	}
	subBKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nSub B\n")))
	if err != nil {
		t.Fatalf("put sub B: %v", err)
	}

	const (
		itemAID   int64 = 301
		itemBID   int64 = 302
		missingID int64 = 999999
		assetAID  int64 = 401
		assetBID  int64 = 402
	)
	baseCatRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: "movie"},
				Items: []catalog.ItemSummary{
					{ID: itemAID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Movie A", PosterBlobKey: posterAKey},
					{ID: itemBID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Movie B", PosterBlobKey: posterBKey},
				},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemAID: {
				ItemSummary: catalog.ItemSummary{ID: itemAID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Movie A", PosterBlobKey: posterAKey},
				Versions: []catalog.MediaVersion{{
					ID: 1,
					Assets: []catalog.MediaAsset{{
						ID: assetAID,
						Streams: []catalog.MediaStream{{
							Kind: "subtitle", StreamIndex: 2, Codec: "vtt", BlobKey: subAKey,
						}},
					}},
				}},
			},
			itemBID: {
				ItemSummary: catalog.ItemSummary{ID: itemBID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Movie B", PosterBlobKey: posterBKey},
				Versions: []catalog.MediaVersion{{
					ID: 2,
					Assets: []catalog.MediaAsset{{
						ID: assetBID,
						Streams: []catalog.MediaStream{{
							Kind: "subtitle", StreamIndex: 2, Codec: "vtt", BlobKey: subBKey,
						}},
					}},
				}},
			},
		},
	}
	countCatRepo := &countingCatalogRepo{testCatalogRepo: baseCatRepo}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), countCatRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	ring, err := ticket.ParseKeyRing("", strings.Repeat("k", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer: signer,
		Blobs:  blobStore,
		Now:    func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        func() time.Time { return now },
	})
	h := adapter.Handler()

	itemAHex := idcodec.EncodeHex32(itemAID)
	itemBHex := idcodec.EncodeHex32(itemBID)
	missingHex := idcodec.EncodeHex32(missingID)
	assetAHex := idcodec.EncodeHex32(assetAID)
	assetBHex := idcodec.EncodeHex32(assetBID)

	// Mint an expired b1 ticket using Signer directly with a past timestamp.
	expiredSubTok, _, err := signer.SignBlob(ticket.BlobClaims{
		UserID:        user.ID,
		SessionID:     1,
		PolicyVersion: user.PolicyVersion,
		BlobKey:       subAKey,
	}, now.Add(-2*time.Hour), time.Hour)
	if err != nil {
		t.Fatalf("SignBlob(expired): %v", err)
	}

	badTickets := []struct {
		name string
		tok  string
	}{
		{name: "garbage", tok: "not-a-valid-ticket"},
		{name: "malformed_b1", tok: "b1.1.1.0.0.notanumber.abcd1234.AAAAAAAAAAAAAAAAAAAAAA"},
		{name: "bad_mac_b64", tok: fmt.Sprintf("b1.1.%d.0.0.%d.%s.!!!invalid-base64!!!!", user.ID, now.Add(time.Hour).Unix(), subAKey[:8])},
		{name: "unknown_epoch", tok: fmt.Sprintf("b1.999.%d.0.0.%d.%s.AAAAAAAAAAAAAAAAAAAAAA", user.ID, now.Add(time.Hour).Unix(), subAKey[:8])},
		{name: "expired", tok: expiredSubTok},
	}

	detailBefore := countCatRepo.getDetailCalls.Load()
	userBefore := countIDRepo.getUserCalls.Load()

	for _, tc := range badTickets {
		subRec := httptest.NewRecorder()
		h.ServeHTTP(subRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemAHex, assetAHex, tc.tok), nil))
		if subRec.Code != http.StatusUnauthorized {
			t.Fatalf("subtitle bad ticket %s status = %d, want 401", tc.name, subRec.Code)
		}

		// Use missingID on handleItemImage so any unguarded resolveItemSummary
		// would miss the in-memory index and call catalog.GetDetail.
		imgRec := httptest.NewRecorder()
		h.ServeHTTP(imgRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?ticket=%s", missingHex, tc.tok), nil))
		if imgRec.Code != http.StatusUnauthorized {
			t.Fatalf("image bad ticket %s status = %d, want 401", tc.name, imgRec.Code)
		}
	}

	if delta := countCatRepo.getDetailCalls.Load() - detailBefore; delta != 0 {
		t.Fatalf("bad tickets triggered %d catalog.GetDetail calls before ticket verification, want 0", delta)
	}
	if delta := countIDRepo.getUserCalls.Load() - userBefore; delta != 0 {
		t.Fatalf("bad tickets triggered %d identity.GetUser calls before ticket verification, want 0", delta)
	}

	// Cross-object replay: valid ticket for Item A MUST succeed on Item A (200)
	// and MUST fail with 403 Forbidden when replayed against Item B.
	posterATok, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        user.ID,
		SessionID:     1,
		PolicyVersion: user.PolicyVersion,
		BlobKey:       posterAKey,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(posterA): %v", err)
	}
	subATok, _, err := mpSvc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:        user.ID,
		SessionID:     1,
		PolicyVersion: user.PolicyVersion,
		BlobKey:       subAKey,
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(subA): %v", err)
	}

	okImgRec := httptest.NewRecorder()
	h.ServeHTTP(okImgRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?ticket=%s", itemAHex, posterATok), nil))
	if okImgRec.Code != http.StatusOK {
		t.Fatalf("valid posterA ticket on Item A status = %d, want 200", okImgRec.Code)
	}
	replayImgRec := httptest.NewRecorder()
	h.ServeHTTP(replayImgRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Items/%s/Images/Primary?ticket=%s", itemBHex, posterATok), nil))
	if replayImgRec.Code != http.StatusForbidden {
		t.Fatalf("posterA ticket replayed on Item B status = %d, want 403", replayImgRec.Code)
	}

	okSubRec := httptest.NewRecorder()
	h.ServeHTTP(okSubRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemAHex, assetAHex, subATok), nil))
	if okSubRec.Code != http.StatusOK {
		t.Fatalf("valid subA ticket on Item A status = %d, want 200", okSubRec.Code)
	}
	replaySubRec := httptest.NewRecorder()
	h.ServeHTTP(replaySubRec, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/emby/Videos/%s/%s/Subtitles/2/Stream.vtt?ticket=%s", itemBHex, assetBHex, subATok), nil))
	if replaySubRec.Code != http.StatusForbidden {
		t.Fatalf("subA ticket replayed on Item B status = %d, want 403", replaySubRec.Code)
	}
}

func TestEmbyBaseItemChaptersExcludeNonChapterMarkers(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()

	idSvc := identity.NewService(identity.NewMemoryRepository(), nil, identity.WithClock(func() time.Time { return now }))
	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "chapterviewer",
		Password:         "chapter-pass",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "chapterviewer", "chapter-pass", "TestClient", "dev1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	const (
		mixedItemID    int64 = 501
		segmentsOnlyID int64 = 502
	)
	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Shows", Kind: "series"},
				Items: []catalog.ItemSummary{
					{ID: mixedItemID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 1"},
					{ID: segmentsOnlyID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 2"},
				},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			mixedItemID: {
				ItemSummary: catalog.ItemSummary{ID: mixedItemID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 1"},
				Markers: []catalog.MediaMarker{
					{AssetID: 601, Kind: "chapter", StartMS: 0, EndMS: 30_000, Title: "Prologue"},
					{AssetID: 601, Kind: "recap", StartMS: 10_000, EndMS: 30_000, Title: "Previously On"},
					{AssetID: 601, Kind: "intro", StartMS: 30_000, EndMS: 90_000, Title: "Opening"},
					{AssetID: 601, Kind: "chapter", StartMS: 90_000, EndMS: 600_000, Title: "Act I"},
					{AssetID: 601, Kind: "credits", StartMS: 2_400_000, EndMS: 2_500_000, Title: "End Credits"},
				},
			},
			segmentsOnlyID: {
				ItemSummary: catalog.ItemSummary{ID: segmentsOnlyID, LibraryID: 1, Kind: catalog.KindEpisode, Title: "Episode 2"},
				Markers: []catalog.MediaMarker{
					{AssetID: 602, Kind: "intro", StartMS: 15_000, EndMS: 75_000, Title: "Opening"},
					{AssetID: 602, Kind: "credits", StartMS: 2_000_000, EndMS: 2_100_000, Title: "Credits"},
				},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	adapter := NewAdapter(Config{
		Identity: idSvc,
		Catalog:  catSvc,
		Now:      func() time.Time { return now },
	})
	h := adapter.Handler()

	userHex := idcodec.EncodeHex32(user.ID)
	mixedHex := idcodec.EncodeHex32(mixedItemID)
	segOnlyHex := idcodec.EncodeHex32(segmentsOnlyID)

	doAuthGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Mixed item detail: Chapters MUST only include Kind == "chapter".
	rec := doAuthGet(fmt.Sprintf("/emby/Users/%s/Items/%s?Fields=Chapters", userHex, mixedHex))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET mixed item detail status = %d, want 200", rec.Code)
	}
	var mixedDto baseItemDto
	if err := json.Unmarshal(rec.Body.Bytes(), &mixedDto); err != nil {
		t.Fatalf("unmarshal mixed item detail: %v", err)
	}
	if len(mixedDto.Chapters) != 2 {
		t.Fatalf("mixed item Chapters len = %d (%+v), want 2 chapter-only entries", len(mixedDto.Chapters), mixedDto.Chapters)
	}
	if mixedDto.Chapters[0].Name != "Prologue" || mixedDto.Chapters[0].StartPositionTicks != 0 {
		t.Fatalf("chapter[0] = %+v, want {Name:Prologue, StartPositionTicks:0}", mixedDto.Chapters[0])
	}
	if mixedDto.Chapters[1].Name != "Act I" || mixedDto.Chapters[1].StartPositionTicks != msToTicks(90_000) {
		t.Fatalf("chapter[1] = %+v, want {Name:Act I, StartPositionTicks:%d}", mixedDto.Chapters[1], msToTicks(90_000))
	}

	// 2. Segments-only item detail: Chapters MUST be empty / omitted.
	rec = doAuthGet(fmt.Sprintf("/emby/Users/%s/Items/%s?Fields=Chapters", userHex, segOnlyHex))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET segments-only item detail status = %d, want 200", rec.Code)
	}
	var segOnlyDto baseItemDto
	if err := json.Unmarshal(rec.Body.Bytes(), &segOnlyDto); err != nil {
		t.Fatalf("unmarshal segments-only item detail: %v", err)
	}
	if len(segOnlyDto.Chapters) != 0 {
		t.Fatalf("segments-only item Chapters = %+v, want empty", segOnlyDto.Chapters)
	}

	// 3. Dedicated MediaSegments and IntroTimestamps endpoints MUST still serve intro/recap/credits.
	segRec := doAuthGet(fmt.Sprintf("/emby/MediaSegments/%s", mixedHex))
	if segRec.Code != http.StatusOK {
		t.Fatalf("GET MediaSegments status = %d, want 200", segRec.Code)
	}
	var segRes mediaSegmentsResultDto
	if err := json.Unmarshal(segRec.Body.Bytes(), &segRes); err != nil {
		t.Fatalf("unmarshal MediaSegments: %v", err)
	}
	if segRes.TotalRecordCount != 3 {
		t.Fatalf("MediaSegments TotalRecordCount = %d (%+v), want 3 (Recap, Intro, Outro)", segRes.TotalRecordCount, segRes.Items)
	}

	introRec := doAuthGet(fmt.Sprintf("/emby/Episode/%s/IntroTimestamps", mixedHex))
	if introRec.Code != http.StatusOK {
		t.Fatalf("GET IntroTimestamps status = %d, want 200", introRec.Code)
	}
	var introDto introTimestampsDto
	if err := json.Unmarshal(introRec.Body.Bytes(), &introDto); err != nil {
		t.Fatalf("unmarshal IntroTimestamps: %v", err)
	}
	if !introDto.Valid || introDto.IntroStart != 30 || introDto.IntroEnd != 90 || introDto.RecapStart != 10 || introDto.CreditsStart != 2400 {
		t.Fatalf("IntroTimestamps = %+v, want valid intro(30-90), recap(10-30), credits(2400-2500)", introDto)
	}
}

type batchLongTailCatalogRepo struct {
	*testCatalogRepo
	supportsLongTail bool
	batchCalls       atomic.Int64
	longTailCalls    atomic.Int64
	muState          sync.Mutex
	lastBatchLen     int
	lastFilter       catalog.LongTailFilter
}

func (r *batchLongTailCatalogRepo) SupportsLongTail() bool {
	return r.supportsLongTail
}

func (r *batchLongTailCatalogRepo) GetItemDetails(_ context.Context, itemIDs []int64) (map[int64]catalog.ItemDetail, error) {
	r.batchCalls.Add(1)
	r.muState.Lock()
	r.lastBatchLen = len(itemIDs)
	r.muState.Unlock()

	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[int64]catalog.ItemDetail, len(itemIDs))
	for _, id := range itemIDs {
		if d, ok := r.details[id]; ok {
			out[id] = *d
		}
	}
	return out, nil
}

func (r *batchLongTailCatalogRepo) QueryLongTail(_ context.Context, access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
	r.longTailCalls.Add(1)
	r.muState.Lock()
	r.lastFilter = filter
	r.muState.Unlock()

	r.mu.RLock()
	defer r.mu.RUnlock()
	var matched []catalog.ItemSummary
	for libID, sh := range r.shards {
		if !access.AllowsLibrary(libID) {
			continue
		}
		if len(filter.LibraryIDs) > 0 {
			allowed := false
			for _, id := range filter.LibraryIDs {
				if id == libID {
					allowed = true
					break
				}
			}
			if !allowed {
				continue
			}
		}
		for _, it := range sh.Items {
			if !access.AllowsItem(&it) {
				continue
			}
			if len(filter.Years) > 0 {
				yrOK := false
				for _, yr := range filter.Years {
					if it.ReleaseYear == yr {
						yrOK = true
						break
					}
				}
				if !yrOK {
					continue
				}
			}
			if len(filter.Genres) > 0 {
				det := r.details[it.ID]
				if det == nil {
					continue
				}
				gOK := false
				for _, g := range det.Genres {
					for _, want := range filter.Genres {
						if strings.EqualFold(g, want) {
							gOK = true
							break
						}
					}
					if gOK {
						break
					}
				}
				if !gOK {
					continue
				}
			}
			matched = append(matched, it)
		}
	}
	total := len(matched)
	if filter.Offset >= total || filter.Limit == 0 {
		return nil, total, nil
	}
	end := min(filter.Offset+filter.Limit, total)
	return matched[filter.Offset:end], total, nil
}

func TestEmbyProjectItemsBatchGetDetailsAndLongTailDeN1(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	eventBus := bus.NewMemoryBus("node-emby-batch")
	defer func() { _ = eventBus.Close() }()

	idRepo := identity.NewMemoryRepository()
	idSvc := identity.NewService(idRepo, eventBus, identity.WithBcryptCost(4), identity.WithClock(func() time.Time { return now }))
	defer func() { _ = idSvc.Close() }()

	user, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	token, _, err := idSvc.Authenticate(ctx, "viewer", "secret123", "EmbyWeb", "dev1", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// Build 10,250 items (> old 10,000 cap); items 10,201..10,250 have year=2025 and genre="Action".
	const totalItems = 10250
	items := make([]catalog.ItemSummary, totalItems)
	details := make(map[int64]*catalog.ItemDetail, totalItems)
	for i := 0; i < totalItems; i++ {
		id := int64(i + 1)
		yr := int16(2020)
		genres := []string{"Drama"}
		if i >= 10200 {
			yr = 2025
			genres = []string{"Action", "Sci-Fi"}
		}
		sum := catalog.ItemSummary{
			ID:          id,
			LibraryID:   1,
			Kind:        catalog.KindMovie,
			Title:       fmt.Sprintf("Movie %05d", id),
			SortTitle:   fmt.Sprintf("movie %05d", id),
			ReleaseYear: yr,
			AddedAtUnix: 1700000000000 + id,
			DurationMS:  5400000,
		}
		items[i] = sum
		details[id] = &catalog.ItemDetail{
			ItemSummary: sum,
			Overview:    fmt.Sprintf("Overview %05d", id),
			Genres:      genres,
			Entities: []catalog.EntityCredit{
				{EntityID: 500 + id%10, Kind: "person", Name: "Actor One", Role: "Actor"},
			},
			Versions: []catalog.MediaVersion{{
				ID: 90000 + id, ItemID: id, Label: "1080p", IsDefault: true,
				Assets: []catalog.MediaAsset{{
					ID: 190000 + id, VersionID: 90000 + id, LibraryID: 1, Container: "mkv", DurationMS: 5400000,
					Streams: []catalog.MediaStream{
						{AssetID: 190000 + id, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080},
					},
				}},
			}},
		}
	}

	baseRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: totalItems},
				Items:   items,
			},
		},
		details: details,
	}

	userHex := idcodec.EncodeHex32(user.ID)
	lib1Hex := idcodec.EncodeHex32(1)

	// 1. LongTail-capable repo (production PostgreSQL path):
	//    - projectItems with Fields=Overview,Genres,People,MediaSources issues 1 batch GetDetails call (0 serial GetItemDetail calls!)
	//    - Genres=Action&Years=2025 routes through QueryLongTail with 0 N+1 and finds all 50 items beyond index 10,000!
	ltRepo := &batchLongTailCatalogRepo{testCatalogRepo: baseRepo, supportsLongTail: true}
	ltCatSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), ltRepo)
	if err := ltCatSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("lt RefreshAll: %v", err)
	}
	ltHandler := NewAdapter(Config{
		Identity: idSvc,
		Catalog:  ltCatSvc,
		Now:      func() time.Time { return now },
	}).Handler()

	req := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?ParentId="+lib1Hex+"&Limit=50&Fields=Overview,Genres,People,MediaSources", nil)
	req.Header.Set("X-Emby-Token", token)
	rec := httptest.NewRecorder()
	ltHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Items batch fields status = %d: %s", rec.Code, rec.Body.String())
	}
	var pageRes itemsResultDto
	if err := json.Unmarshal(rec.Body.Bytes(), &pageRes); err != nil {
		t.Fatalf("unmarshal pageRes: %v", err)
	}
	if len(pageRes.Items) != 50 || pageRes.TotalRecordCount != totalItems {
		t.Fatalf("expected 50 items / %d total, got %d / %d", totalItems, len(pageRes.Items), pageRes.TotalRecordCount)
	}
	if pageRes.Items[0].Overview == "" || len(pageRes.Items[0].Genres) == 0 || len(pageRes.Items[0].People) == 0 || len(pageRes.Items[0].MediaSources) == 0 {
		t.Fatalf("expected hydrated Overview/Genres/People/MediaSources on item[0], got %+v", pageRes.Items[0])
	}
	if ltRepo.detailCalls.Load() != 0 {
		t.Fatalf("expected 0 serial GetItemDetail calls for 50-item page, got %d", ltRepo.detailCalls.Load())
	}
	if ltRepo.batchCalls.Load() != 1 {
		t.Fatalf("expected 1 batch GetItemDetails call for 50-item page, got %d", ltRepo.batchCalls.Load())
	}

	// Now query Genres=Action&Years=2025 -> routed to QueryLongTail with 1 batch GetDetails for page fields.
	ltRepo.batchCalls.Store(0)
	req2 := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?ParentId="+lib1Hex+"&Genres=Action&Years=2025&Limit=20&Fields=Overview,Genres", nil)
	req2.Header.Set("X-Emby-Token", token)
	rec2 := httptest.NewRecorder()
	ltHandler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("LongTail Genres+Years status = %d: %s", rec2.Code, rec2.Body.String())
	}
	var ltRes itemsResultDto
	if err := json.Unmarshal(rec2.Body.Bytes(), &ltRes); err != nil {
		t.Fatalf("unmarshal ltRes: %v", err)
	}
	if ltRes.TotalRecordCount != 50 || len(ltRes.Items) != 20 {
		t.Fatalf("LongTail Genres=Action&Years=2025 got total=%d len=%d, want 50 / 20", ltRes.TotalRecordCount, len(ltRes.Items))
	}
	if ltRepo.longTailCalls.Load() != 1 {
		t.Fatalf("expected 1 QueryLongTail call, got %d", ltRepo.longTailCalls.Load())
	}
	if ltRepo.detailCalls.Load() != 0 || ltRepo.batchCalls.Load() != 1 {
		t.Fatalf("expected 0 serial GetItemDetail and 1 batch GetItemDetails call, got single=%d batch=%d",
			ltRepo.detailCalls.Load(), ltRepo.batchCalls.Load())
	}
	if ltRes.Items[0].Name != "Movie 10201" {
		t.Fatalf("expected first matching item beyond 10k cap to be Movie 10201, got %q", ltRes.Items[0].Name)
	}

	// 2. Non-LongTail repo fallback: MUST still find all 50 items beyond 10,000 cap (no 10k truncation)
	//    and MUST batch GetDetails for Genres= (0 serial GetItemDetail calls!).
	fbRepo := &batchLongTailCatalogRepo{testCatalogRepo: baseRepo, supportsLongTail: false}
	fbCatSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), fbRepo)
	if err := fbCatSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("fb RefreshAll: %v", err)
	}
	fbHandler := NewAdapter(Config{
		Identity: idSvc,
		Catalog:  fbCatSvc,
		Now:      func() time.Time { return now },
	}).Handler()

	fbRepo.detailCalls.Store(0)
	req3 := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?ParentId="+lib1Hex+"&Years=2025&Genres=Action&Limit=50", nil)
	req3.Header.Set("X-Emby-Token", token)
	rec3 := httptest.NewRecorder()
	fbHandler.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("Fallback paginated Genres+Years status = %d: %s", rec3.Code, rec3.Body.String())
	}
	var fbRes itemsResultDto
	if err := json.Unmarshal(rec3.Body.Bytes(), &fbRes); err != nil {
		t.Fatalf("unmarshal fbRes: %v", err)
	}
	if fbRes.TotalRecordCount != 50 || len(fbRes.Items) != 50 {
		t.Fatalf("fallback Genres=Action&Years=2025 got total=%d len=%d, want 50/50 (no 10k truncation)", fbRes.TotalRecordCount, len(fbRes.Items))
	}
	if fbRepo.detailCalls.Load() != 0 {
		t.Fatalf("fallback Genres filter made %d serial GetItemDetail calls, want 0 (must batch GetDetails)", fbRepo.detailCalls.Load())
	}
	if fbRepo.batchCalls.Load() != 1 {
		t.Fatalf("fallback Genres filter made %d batch GetItemDetails calls for 50 candidates, want 1", fbRepo.batchCalls.Load())
	}
}

func TestEmbyRFCv6E1AndE2DeviceProfileAndPlaybackInfo(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	t.Run("translateDeviceProfile separates DirectPlayProfiles from HLS TranscodingProfiles and honors EnableDirectStream", func(t *testing.T) {
		dp := &embyDeviceProfile{
			Name: "Synthetic E2 Profile",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mkv", VideoCodec: "hevc,h264", AudioCodec: "aac,eac3"},
			},
			TranscodingProfiles: []embyTranscodingProfile{
				{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac", MaxAudioChannels: 2},
			},
		}
		dpFalse := false
		dsFalse := false
		cap := translateDeviceProfile(dp, playbackInfoRequest{
			EnableDirectPlay:   &dpFalse,
			EnableDirectStream: &dsFalse,
		})
		if cap.AllowDirectPlay == nil || *cap.AllowDirectPlay {
			t.Fatalf("expected AllowDirectPlay=false, got %v", cap.AllowDirectPlay)
		}
		if cap.AllowDirectStream == nil || *cap.AllowDirectStream {
			t.Fatalf("expected AllowDirectStream=false, got %v", cap.AllowDirectStream)
		}
		if len(cap.TranscodeVideoCodecs) != 1 || cap.TranscodeVideoCodecs[0] != "h264" {
			t.Fatalf("expected TranscodeVideoCodecs=[h264], got %+v", cap.TranscodeVideoCodecs)
		}
		if len(cap.TranscodeAudioCodecs) != 1 || cap.TranscodeAudioCodecs[0] != "aac" {
			t.Fatalf("expected TranscodeAudioCodecs=[aac], got %+v", cap.TranscodeAudioCodecs)
		}
		if cap.TranscodeMaxAudioChannels != 2 || cap.MaxAudioChannels != 0 {
			t.Fatalf("expected TranscodeMaxAudioChannels=2 without leaking onto direct MaxAudioChannels, got tc=%d direct=%d", cap.TranscodeMaxAudioChannels, cap.MaxAudioChannels)
		}
	})

	evBus := bus.NewMemoryBus("emby-rfc6-bus")
	defer func() { _ = evBus.Close() }()

	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()

	allowTC := true
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "rfc6user",
		Password:         "secret123",
		Role:             identity.RoleUser,
		AllowTranscode:   &allowTC,
		AllowedLibraries: []int64{1},
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	tok, _, err := idSvc.Authenticate(ctx, "rfc6user", "secret123", "EmbyClient", "dev-rfc6", "emby", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	const (
		itemOrderA int64 = 7101
		itemOrderB int64 = 7102
		asset4KID  int64 = 8101
		asset1080  int64 = 8102
	)
	hevc4K := catalog.MediaAsset{
		ID: asset4KID, VersionID: 1, LibraryID: 1, RelPath: "movie.4k.mkv",
		Container: "mkv", DurationMS: 600_000, BitrateBPS: 25_000_000, MediaRevision: 1, Status: "active", ProbeSource: "rust",
		Streams: []catalog.MediaStream{
			{AssetID: asset4KID, StreamIndex: 0, Kind: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10},
			{AssetID: asset4KID, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
		},
	}
	h2641080 := catalog.MediaAsset{
		ID: asset1080, VersionID: 2, LibraryID: 1, RelPath: "movie.1080p.mkv",
		Container: "mkv", DurationMS: 600_000, BitrateBPS: 8_000_000, MediaRevision: 1, Status: "active", ProbeSource: "rust",
		Streams: []catalog.MediaStream{
			{AssetID: asset1080, StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
			{AssetID: asset1080, StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
		},
	}

	catRepo := &testCatalogRepo{
		shards: map[int64]catalogtest.LibraryData{
			1: {
				Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
				Items: []catalog.ItemSummary{
					{ID: itemOrderA, LibraryID: 1, Kind: catalog.KindMovie, Title: "Order A", DurationMS: 600_000},
					{ID: itemOrderB, LibraryID: 1, Kind: catalog.KindMovie, Title: "Order B", DurationMS: 600_000},
				},
			},
		},
		details: map[int64]*catalog.ItemDetail{
			itemOrderA: {
				ItemSummary: catalog.ItemSummary{ID: itemOrderA, LibraryID: 1, Kind: catalog.KindMovie, Title: "Order A", DurationMS: 600_000},
				Versions: []catalog.MediaVersion{
					{ID: 1, ItemID: itemOrderA, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{hevc4K}},
					{ID: 2, ItemID: itemOrderA, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{h2641080}},
				},
			},
			itemOrderB: {
				ItemSummary: catalog.ItemSummary{ID: itemOrderB, LibraryID: 1, Kind: catalog.KindMovie, Title: "Order B", DurationMS: 600_000},
				Versions: []catalog.MediaVersion{
					{ID: 2, ItemID: itemOrderB, Label: "1080p", IsDefault: false, Assets: []catalog.MediaAsset{h2641080}},
					{ID: 1, ItemID: itemOrderB, Label: "4K", IsDefault: true, Assets: []catalog.MediaAsset{hevc4K}},
				},
			},
		},
	}
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{ActiveEpoch: 1, Keys: map[uint32][]byte{1: bytes.Repeat([]byte("r"), 32)}})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, GridDurationMS: 4000})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	mkAdapter := func(serverCodecs []string) http.Handler {
		return NewAdapter(Config{
			Identity:          idSvc,
			Catalog:           catSvc,
			MediaPlane:        mpSvc,
			ServerVideoCodecs: serverCodecs,
			GridDurationMS:    4000,
			Now:               func() time.Time { return now },
		}).Handler()
	}

	postPlaybackInfo := func(h http.Handler, itemID int64, payload playbackInfoRequest) *httptest.ResponseRecorder {
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/emby/Items/"+idcodec.EncodeHex32(itemID)+"/PlaybackInfo", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	e2Profile := &embyDeviceProfile{
		Name: "MKV HEVC / HLS H264",
		DirectPlayProfiles: []embyDirectPlayProfile{
			{Type: "Video", Container: "mkv", VideoCodec: "hevc,h264", AudioCodec: "aac"},
		},
		TranscodingProfiles: []embyTranscodingProfile{
			{Type: "Video", Protocol: "hls", Container: "mp4", VideoCodec: "h264", AudioCodec: "aac"},
		},
	}

	t.Run("E2: MKV HEVC direct profile + H264-only HLS transcode profile selects H264 output and rejects empty intersection", func(t *testing.T) {
		dpFalse := false
		// Server only has H.264 encoder: must transcode 4K HEVC to H.264, never HEVC.
		hH264 := mkAdapter([]string{"h264"})
		rec := postPlaybackInfo(hH264, itemOrderA, playbackInfoRequest{
			MediaSourceID:    idcodec.EncodeHex32(asset4KID),
			EnableDirectPlay: &dpFalse,
			DeviceProfile:    e2Profile,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("E2 H264 server status=%d body=%s", rec.Code, rec.Body.String())
		}
		var pb playbackInfoResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &pb); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(pb.MediaSources) != 1 || !strings.Contains(pb.MediaSources[0].TranscodingURL, "-h264-none-") {
			t.Fatalf("expected H264 HLS transcode URL, got %+v", pb.MediaSources)
		}

		// Server only has AV1 encoder: empty intersection with HLS H.264 profile must fail (403), never speculate!
		hAV1 := mkAdapter([]string{"av1"})
		recEmpty := postPlaybackInfo(hAV1, itemOrderA, playbackInfoRequest{
			MediaSourceID:    idcodec.EncodeHex32(asset4KID),
			EnableDirectPlay: &dpFalse,
			DeviceProfile:    e2Profile,
		})
		if recEmpty.Code != http.StatusForbidden {
			t.Fatalf("empty encoder intersection status=%d body=%s, want 403", recEmpty.Code, recEmpty.Body.String())
		}
	})

	t.Run("E2: toggling EnableDirectStream with EnableDirectPlay=false switches between remux and transcode", func(t *testing.T) {
		hH264 := mkAdapter([]string{"h264"})
		dpFalse := false
		dsTrue := true
		dsFalse := false
		tcFalse := false

		// EnableDirectStream=true -> Tier 1 Remux (/remux/master.m3u8)
		recRemux := postPlaybackInfo(hH264, itemOrderA, playbackInfoRequest{
			MediaSourceID:      idcodec.EncodeHex32(asset1080),
			EnableDirectPlay:   &dpFalse,
			EnableDirectStream: &dsTrue,
			DeviceProfile:      e2Profile,
		})
		if recRemux.Code != http.StatusOK {
			t.Fatalf("remux status=%d body=%s", recRemux.Code, recRemux.Body.String())
		}
		var pbRemux playbackInfoResponse
		_ = json.Unmarshal(recRemux.Body.Bytes(), &pbRemux)
		if len(pbRemux.MediaSources) != 1 || !pbRemux.MediaSources[0].SupportsDirectStream || !strings.Contains(pbRemux.MediaSources[0].TranscodingURL, "/remux/master.m3u8") {
			t.Fatalf("expected /remux/master.m3u8 when EnableDirectStream=true, got %+v", pbRemux.MediaSources)
		}

		// EnableDirectStream=false -> Tier 3 Transcode (/transcode/.../master.m3u8)
		recTC := postPlaybackInfo(hH264, itemOrderA, playbackInfoRequest{
			MediaSourceID:      idcodec.EncodeHex32(asset1080),
			EnableDirectPlay:   &dpFalse,
			EnableDirectStream: &dsFalse,
			DeviceProfile:      e2Profile,
		})
		if recTC.Code != http.StatusOK {
			t.Fatalf("transcode status=%d body=%s", recTC.Code, recTC.Body.String())
		}
		var pbTC playbackInfoResponse
		_ = json.Unmarshal(recTC.Body.Bytes(), &pbTC)
		if len(pbTC.MediaSources) != 1 || pbTC.MediaSources[0].SupportsDirectStream || !strings.Contains(pbTC.MediaSources[0].TranscodingURL, "/transcode/") {
			t.Fatalf("expected /transcode/ with SupportsDirectStream=false when EnableDirectStream=false, got %+v", pbTC.MediaSources)
		}

		// EnableDirectPlay=false + EnableDirectStream=false + EnableTranscoding=false -> 403
		recNone := postPlaybackInfo(hH264, itemOrderA, playbackInfoRequest{
			MediaSourceID:      idcodec.EncodeHex32(asset1080),
			EnableDirectPlay:   &dpFalse,
			EnableDirectStream: &dsFalse,
			EnableTranscoding:  &tcFalse,
			DeviceProfile:      e2Profile,
		})
		if recNone.Code != http.StatusForbidden {
			t.Fatalf("all methods disabled status=%d body=%s, want 403", recNone.Code, recNone.Body.String())
		}
	})

	t.Run("E1: PlaybackInfo skips bad candidate in both orders and honors explicit MediaSourceId pin", func(t *testing.T) {
		hH264 := mkAdapter([]string{"h264"})
		tcFalse := false
		h264Profile := &embyDeviceProfile{
			Name: "H264 Only",
			DirectPlayProfiles: []embyDirectPlayProfile{
				{Type: "Video", Container: "mkv,mp4", VideoCodec: "h264", AudioCodec: "aac"},
			},
		}

		for _, itemID := range []int64{itemOrderA, itemOrderB} {
			rec := postPlaybackInfo(hH264, itemID, playbackInfoRequest{
				EnableTranscoding: &tcFalse,
				DeviceProfile:     h264Profile,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("item %d PlaybackInfo status=%d body=%s, want 200", itemID, rec.Code, rec.Body.String())
			}
			var pb playbackInfoResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &pb); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if len(pb.MediaSources) != 1 || pb.MediaSources[0].ID != idcodec.EncodeHex32(asset1080) {
				t.Fatalf("item %d expected only compatible 1080p asset %s, got %+v", itemID, idcodec.EncodeHex32(asset1080), pb.MediaSources)
			}
		}

		// Pinning the incompatible 4K source via MediaSourceId must still fail with 403.
		recPin := postPlaybackInfo(hH264, itemOrderA, playbackInfoRequest{
			MediaSourceID:     idcodec.EncodeHex32(asset4KID),
			EnableTranscoding: &tcFalse,
			DeviceProfile:     h264Profile,
		})
		if recPin.Code != http.StatusForbidden {
			t.Fatalf("pinned incompatible 4K MediaSourceId status=%d body=%s, want 403", recPin.Code, recPin.Body.String())
		}
	})
}

func decodeJSON(t *testing.T, resp *http.Response, dst any) {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode JSON (%s): %v", string(raw), err)
	}
}

// --- Synthetic AV MP4 builder (lockstep fixture registered in cmaftest) ---

func buildSyntheticTestMP4() []byte {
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

	data, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  8000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     1000,
				Width:         1280,
				Height:        720,
				Language:      "und",
				CodecConfig:   makeTestAVCC(),
				NALLengthSize: 4,
			},
			Samples: videoSamples,
			STTS:    []cmaftest.MP4STTSEntry{{Count: 8, Delta: 1000}},
			STSS:    []uint32{1, 5},
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48000,
					SampleRate:  48000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: []byte{0x11, 0x90},
				},
				Samples: audioSamples,
				STTS:    []cmaftest.MP4STTSEntry{{Count: 8, Delta: 48000}},
			},
		},
	})
	cmaftest.RegisterFixture(data, built)
	return data
}

func makeTestAVCC() []byte {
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

func TestEmbyJSONBodySizeLimit(t *testing.T) {
	ctx := context.Background()
	eventBus := bus.NewMemoryBus("node-limit")
	defer func() { _ = eventBus.Close() }()

	idSvc := identity.NewService(identity.NewMemoryRepository(), eventBus, identity.WithBcryptCost(4))
	defer func() { _ = idSvc.Close() }()

	_, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "alice",
		Password: "alice-password-123",
		Role:     identity.RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	adapter := NewAdapter(Config{
		ServerID:   "srv-limit",
		ServerName: "LimitTest",
		Identity:   idSvc,
	})
	ts := httptest.NewServer(adapter.Handler())
	defer ts.Close()

	// Authenticate normally to obtain an Emby token.
	authResp, err := http.Post(ts.URL+"/Users/AuthenticateByName", "application/json", strings.NewReader(`{"Username":"alice","Pw":"alice-password-123"}`))
	if err != nil {
		t.Fatalf("POST AuthenticateByName (valid): %v", err)
	}
	var authBody struct {
		AccessToken string `json:"AccessToken"`
	}
	decodeJSON(t, authResp, &authBody)
	if authBody.AccessToken == "" {
		t.Fatal("expected non-empty AccessToken")
	}

	oversized := `{"Username":"alice","Pw":"` + strings.Repeat("A", int(maxEmbyJSONBodyBytes)+64) + `"}`

	// 1. Unauthenticated /Users/AuthenticateByName rejects >1 MiB body with 413.
	resp, err := http.Post(ts.URL+"/Users/AuthenticateByName", "application/json", strings.NewReader(oversized))
	if err != nil {
		t.Fatalf("POST AuthenticateByName (oversized): %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("AuthenticateByName oversized status = %d, want 413", resp.StatusCode)
	}

	// 2. Authenticated /Sessions/Capabilities rejects >1 MiB body with 413.
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/Sessions/Capabilities", strings.NewReader(oversized))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", authBody.AccessToken)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST Capabilities: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("Capabilities oversized status = %d, want 413", resp2.StatusCode)
	}
}
