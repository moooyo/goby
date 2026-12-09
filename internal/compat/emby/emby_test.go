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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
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
	shards      map[int64]catalog.LibraryShardData
	details     map[int64]*catalog.ItemDetail
	detailCalls atomic.Int64
}

func (r *testCatalogRepo) ListLibraries(_ context.Context) ([]catalog.LibraryView, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]catalog.LibraryView, 0, len(r.shards))
	for _, s := range r.shards {
		out = append(out, s.Library)
	}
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

func (r *testCatalogRepo) LoadUserState(_ context.Context, _ int64) (map[int64]catalog.UserItemSummary, error) {
	return map[int64]catalog.UserItemSummary{}, nil
}

func (r *testCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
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
		shards: map[int64]catalog.LibraryShardData{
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
		catSvc.ApplyPlaystate(st.UserID, st.ItemID, catalog.UserItemSummary{
			Watched:        st.Watched,
			PositionMS:     st.PositionMS,
			PlayCount:      st.PlayCount,
			Favorite:       st.Favorite,
			LastPlayedUnix: st.LastPlayedUnix * 1000,
		})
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
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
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
	adapter := NewAdapter(Config{
		ServerName: "Goby Test Server",
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Bus:        eventBus,
		Now:        clock,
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
	if !strings.HasPrefix(subURL, "/media/v1/blobs/"+subKey+"?ticket=") {
		t.Fatalf("unexpected external subtitle DeliveryUrl: %q", subURL)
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

	// Tier 3: Windowed Transcode (bitrate cap forces downscale -> /transcode/{profile}/main.m3u8).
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
	if !strings.Contains(transcodeURL, fmt.Sprintf("/media/v1/assets/%d/transcode/", movieAssetID)) || !strings.Contains(transcodeURL, "main.m3u8?ticket=") {
		t.Fatalf("Tier 3 unexpected TranscodingUrl: %q", transcodeURL)
	}
	resp = doReq(http.MethodGet, transcodeURL, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET Tier 3 transcode playlist status = %d, want 200", resp.StatusCode)
	}
	tcBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(tcBody), "#EXTM3U") || !strings.Contains(string(tcBody), "seg/0.m4s") {
		t.Fatalf("Tier 3 transcode playlist unexpected body: %s", tcBody)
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

	// Report playing & progress at 300s (300_000 ms = 3_000_000_000 ticks).
	resp = doReq(http.MethodPost, "/emby/Sessions/Playing", playbackProgressRequest{
		ItemID:        movieHex,
		MediaSourceID: idcodec.EncodeHex32(movieAssetID),
		PositionTicks: 100_000 * TicksPerMillisecond,
		PlayMethod:    "DirectPlay",
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Sessions/Playing status = %d, want 204", resp.StatusCode)
	}

	resp = doReq(http.MethodPost, "/emby/Sessions/Playing/Progress", playbackProgressRequest{
		ItemID:        movieHex,
		MediaSourceID: idcodec.EncodeHex32(movieAssetID),
		PositionTicks: 300_000 * TicksPerMillisecond,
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
		sessions[0].PlayState == nil || sessions[0].PlayState.PositionTicks != 300_000*TicksPerMillisecond ||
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
		resume1.Items[0].UserData.PlaybackPositionTicks != 300_000*TicksPerMillisecond {
		t.Fatalf("Resume after Progress mismatch: %+v", resume1)
	}

	// Stop movie at 360s -> Resume immediately reflects 360s.
	resp = doReq(http.MethodPost, "/emby/Sessions/Playing/Stopped", playbackProgressRequest{
		ItemID:        movieHex,
		PositionTicks: 360_000 * TicksPerMillisecond,
	}, authHdr)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("Stopped movie status = %d, want 204", resp.StatusCode)
	}
	resp = doReq(http.MethodGet, "/emby/Users/"+userHex+"/Items/Resume", nil, authHdr)
	var resume2 itemsResultDto
	decodeJSON(t, resp, &resume2)
	if resume2.TotalRecordCount != 1 || resume2.Items[0].UserData.PlaybackPositionTicks != 360_000*TicksPerMillisecond {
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

// --- Synthetic AV MP4 builder (parseable by kernel/cmaf pure-Go remuxer) ---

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

	avcC := makeTestAVCC()
	esds := makeTestESDS(2, 3, 2)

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
			handler: "vide", fourCC: "avc1", timescale: 1000, delta: 1000,
			width: 1280, height: 720, lang: "und",
			cfgType: "avcC", cfgPayload: avcC, samples: videoSamples, stss: []uint32{1, 5},
		},
		{
			handler: "soun", fourCC: "mp4a", timescale: 48000, delta: 48000,
			channels: 2, sampleRate: 48000, lang: "eng",
			cfgType: "esds", cfgPayload: esds, samples: audioSamples,
		},
	}

	var ftypBuf bytes.Buffer
	writeTestMP4Box(&ftypBuf, "ftyp", func(b *bytes.Buffer) {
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
	writeTestMP4Box(&out, "mdat", func(b *bytes.Buffer) { b.Write(mdatPayload) })

	identityMatrix := []byte{
		0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0, 0, 0, 0,
		0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0x00, 0x00, 0x00,
	}

	writeTestMP4Box(&out, "moov", func(moov *bytes.Buffer) {
		writeTestMP4FullBox(moov, "mvhd", 0, 0, func(b *bytes.Buffer) {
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
			writeTestMP4Box(moov, "trak", func(trak *bytes.Buffer) {
				writeTestMP4FullBox(trak, "tkhd", 0, 3, func(b *bytes.Buffer) {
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

				writeTestMP4Box(trak, "mdia", func(mdia *bytes.Buffer) {
					writeTestMP4FullBox(mdia, "mdhd", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						_ = binary.Write(b, binary.BigEndian, tr.timescale)
						_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples))*tr.delta)
						_ = binary.Write(b, binary.BigEndian, encodeTestLang(tr.lang))
						_ = binary.Write(b, binary.BigEndian, uint16(0))
					})

					writeTestMP4FullBox(mdia, "hdlr", 0, 0, func(b *bytes.Buffer) {
						_ = binary.Write(b, binary.BigEndian, uint32(0))
						b.WriteString(tr.handler)
						b.Write(make([]byte, 12))
						b.WriteByte(0)
					})

					writeTestMP4Box(mdia, "minf", func(minf *bytes.Buffer) {
						writeTestMP4Box(minf, "stbl", func(stbl *bytes.Buffer) {
							writeTestMP4FullBox(stbl, "stsd", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								writeTestMP4Box(b, tr.fourCC, func(se *bytes.Buffer) {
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
									writeTestMP4Box(se, tr.cfgType, func(cb *bytes.Buffer) { cb.Write(tr.cfgPayload) })
								})
							})

							writeTestMP4FullBox(stbl, "stts", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								_ = binary.Write(b, binary.BigEndian, tr.delta)
							})

							if len(tr.stss) > 0 {
								writeTestMP4FullBox(stbl, "stss", 0, 0, func(b *bytes.Buffer) {
									_ = binary.Write(b, binary.BigEndian, uint32(len(tr.stss)))
									for _, idx := range tr.stss {
										_ = binary.Write(b, binary.BigEndian, idx)
									}
								})
							}

							writeTestMP4FullBox(stbl, "stsc", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
								_ = binary.Write(b, binary.BigEndian, uint32(1))
							})

							writeTestMP4FullBox(stbl, "stsz", 0, 0, func(b *bytes.Buffer) {
								_ = binary.Write(b, binary.BigEndian, uint32(0))
								_ = binary.Write(b, binary.BigEndian, uint32(len(tr.samples)))
								for _, s := range tr.samples {
									_ = binary.Write(b, binary.BigEndian, uint32(len(s)))
								}
							})

							writeTestMP4FullBox(stbl, "stco", 0, 0, func(b *bytes.Buffer) {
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

func makeTestESDS(aot, srIdx, ch int) []byte {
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

func writeTestMP4Box(dst *bytes.Buffer, boxType string, fn func(*bytes.Buffer)) {
	var body bytes.Buffer
	fn(&body)
	_ = binary.Write(dst, binary.BigEndian, uint32(8+body.Len()))
	dst.WriteString(boxType)
	dst.Write(body.Bytes())
}

func writeTestMP4FullBox(dst *bytes.Buffer, boxType string, version byte, flags uint32, fn func(*bytes.Buffer)) {
	writeTestMP4Box(dst, boxType, func(b *bytes.Buffer) {
		b.WriteByte(version)
		b.WriteByte(byte(flags >> 16))
		b.WriteByte(byte(flags >> 8))
		b.WriteByte(byte(flags))
		fn(b)
	})
}

func encodeTestLang(lang string) uint16 {
	if len(lang) != 3 {
		lang = "und"
	}
	return uint16(lang[0]-0x60)<<10 | uint16(lang[1]-0x60)<<5 | uint16(lang[2]-0x60)
}
