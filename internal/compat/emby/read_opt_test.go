package emby

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/searchsync"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/search"
	"github.com/moooyo/goby/internal/platform/storage"
)

type readOptCatalogRepo struct {
	*stubCatalogRepo
	searchsync.Store

	batchSummaryCalls atomic.Int64
	loadByIDsCalls    atomic.Int64
	userStateCalls    atomic.Int64
	entityCalls       atomic.Int64

	coldOriginMu   sync.Mutex
	coldOriginSeen []bool

	entitiesFn func(ctx context.Context, access catalog.UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) ([]catalog.EntitySummary, int, error)
}

func (r *readOptCatalogRepo) LoadItemSummariesByIDs(_ context.Context, access catalog.UserAccess, itemIDs []int64) ([]catalog.ItemSummary, error) {
	r.loadByIDsCalls.Add(1)
	out := make([]catalog.ItemSummary, 0, len(itemIDs))
	for _, id := range itemIDs {
		if it, ok := r.items[id]; ok && access.AllowsItem(&it) {
			out = append(out, it)
		}
	}
	return out, nil
}

func (r *readOptCatalogRepo) GetItemDetail(ctx context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.coldOriginMu.Lock()
	r.coldOriginSeen = append(r.coldOriginSeen, storage.IsColdOriginDenied(ctx))
	r.coldOriginMu.Unlock()
	return r.stubCatalogRepo.GetItemDetail(ctx, itemID)
}

func (r *readOptCatalogRepo) QueryItemSummaries(_ context.Context, access catalog.UserAccess, itemIDs []int64) (map[int64]catalog.ItemSummary, error) {
	r.batchSummaryCalls.Add(1)
	out := make(map[int64]catalog.ItemSummary, len(itemIDs))
	for _, id := range itemIDs {
		if it, ok := r.items[id]; ok && access.AllowsItem(&it) {
			out[id] = it
		}
	}
	return out, nil
}

func (r *readOptCatalogRepo) LoadUserItemStates(_ context.Context, _ int64, _ []int64) (map[int64]catalog.UserItemSummary, error) {
	r.userStateCalls.Add(1)
	return map[int64]catalog.UserItemSummary{}, nil
}

func (r *readOptCatalogRepo) ListEntitiesFiltered(ctx context.Context, access catalog.UserAccess, kind, searchTerm, nameStartsWith string, limit, offset int) ([]catalog.EntitySummary, int, error) {
	r.entityCalls.Add(1)
	if r.entitiesFn != nil {
		return r.entitiesFn(ctx, access, kind, searchTerm, nameStartsWith, limit, offset)
	}
	return nil, 0, nil
}

func (r *readOptCatalogRepo) ListEntities(ctx context.Context, access catalog.UserAccess, kind string, limit, offset int) ([]catalog.EntitySummary, int, error) {
	return r.ListEntitiesFiltered(ctx, access, kind, "", "", limit, offset)
}

func (r *readOptCatalogRepo) GetEntity(_ context.Context, _ catalog.UserAccess, _ int64) (catalog.EntitySummary, error) {
	return catalog.EntitySummary{}, catalog.ErrNotFound
}

type stubSearchEngine struct {
	ready       bool
	calls       atomic.Int64
	lastQuery   search.SearchQuery
	mu          sync.Mutex
	returnedIDs []int64
}

func (e *stubSearchEngine) Ready() bool                                              { return e.ready }
func (e *stubSearchEngine) SetReady(ready bool)                                      { e.ready = ready }
func (e *stubSearchEngine) Stats(context.Context) (search.Stats, error)              { return search.Stats{}, nil }
func (e *stubSearchEngine) Reset(context.Context) error                              { return nil }
func (e *stubSearchEngine) UpsertBatch(context.Context, []search.Document, bool) error { return nil }
func (e *stubSearchEngine) DeleteItems(context.Context, []int64, bool) error         { return nil }
func (e *stubSearchEngine) DeleteLibrary(context.Context, int64, bool) error         { return nil }
func (e *stubSearchEngine) Commit(context.Context) error                             { return nil }
func (e *stubSearchEngine) Search(_ context.Context, q search.SearchQuery) ([]int64, error) {
	e.calls.Add(1)
	e.mu.Lock()
	e.lastQuery = q
	e.mu.Unlock()
	return append([]int64(nil), e.returnedIDs...), nil
}

func TestEmbyGETPlaybackInfoColdOriginGuardAndProbeOnly(t *testing.T) {
	now := time.Unix(1_735_000_000, 0).UTC()
	clock := func() time.Time { return now }

	const (
		userID  int64 = 10
		itemID  int64 = 101
		assetID int64 = 201
	)

	repo := &readOptCatalogRepo{
		stubCatalogRepo: &stubCatalogRepo{
			libs: []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}},
			details: map[int64]*catalog.ItemDetail{
				itemID: {
					ItemSummary: catalog.ItemSummary{ID: itemID, LibraryID: 1, Kind: catalog.KindMovie, Title: "Pending Movie"},
					Versions: []catalog.MediaVersion{{
						ID: 1,
						Assets: []catalog.MediaAsset{{
							ID:          assetID,
							LibraryID:   1,
							RelPath:     "movie.mp4",
							Container:   "mp4",
							FileSize:    1024,
							DurationMS:  60_000,
							Status:      "active",
							ProbeSource: "pending",
							Streams: []catalog.MediaStream{
								{Kind: "video", StreamIndex: 0, Codec: "h264", Width: 1920, Height: 1080},
								{Kind: "audio", StreamIndex: 1, Codec: "aac", Channels: 2},
							},
						}},
					}},
				},
			},
		},
	}
	catSvc := catalog.NewService(repo)
	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "emby-cold-guard", Now: clock})

	tok := "cold-guard-token"
	tokHash := sha256.Sum256([]byte(tok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {
				ID:                userID,
				Username:          "viewer",
				Role:              identity.RoleUser,
				AllowedLibraries:  []int64{1},
				MaxActiveSessions: 1,
				PolicyVersion:     1,
				AuthGen:           1,
			},
		},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 301, UserID: userID, Protocol: "emby", ClientName: "Infuse", DeviceID: "dev-1", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	ring, err := ticket.ParseKeyRing("", strings.Repeat("c", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{Signer: signer, Now: clock})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	t.Cleanup(func() { _ = mpSvc.Close() })

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		Playstate:  psSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	var probeCalls atomic.Int32
	adapter.SetOnDemandProber(func(ctx context.Context, _ *catalog.ItemDetail) bool {
		probeCalls.Add(1)
		if storage.IsColdOriginDenied(ctx) {
			t.Errorf("onDemandProber received cold-origin-denied context")
		}
		return false
	})

	h := adapter.Handler()
	itemHex := EncodeHex32(itemID)

	// 1. Read-only GET /PlaybackInfo (IsPlayback omitted) MUST be probe-only + cold-origin denied.
	getReq := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/PlaybackInfo", nil)
	getReq.Header.Set("X-Emby-Token", tok)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET PlaybackInfo status=%d body=%s", getRec.Code, getRec.Body.String())
	}
	var getResp playbackInfoResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("unmarshal GET PlaybackInfo: %v", err)
	}
	if len(getResp.MediaSources) != 1 || getResp.MediaSources[0].DirectStreamURL != "" {
		t.Fatalf("GET PlaybackInfo probe must not mint stream URL: %+v", getResp.MediaSources)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("GET PlaybackInfo invoked onDemandProber %d times, want 0", probeCalls.Load())
	}
	if active := psSvc.ActiveCountForUser(userID, now); active != 0 {
		t.Fatalf("GET PlaybackInfo reserved %d active sessions, want 0", active)
	}
	repo.coldOriginMu.Lock()
	if len(repo.coldOriginSeen) == 0 || !repo.coldOriginSeen[0] {
		t.Fatalf("expected GET PlaybackInfo to pass WithColdOriginDenied context, seen=%v", repo.coldOriginSeen)
	}
	repo.coldOriginMu.Unlock()

	// 2. Explicit GET /PlaybackInfo?IsPlayback=true still negotiates playback and reserves session.
	getPlayReq := httptest.NewRequest(http.MethodGet, "/emby/Items/"+itemHex+"/PlaybackInfo?IsPlayback=true", nil)
	getPlayReq.Header.Set("X-Emby-Token", tok)
	getPlayRec := httptest.NewRecorder()
	h.ServeHTTP(getPlayRec, getPlayReq)
	if getPlayRec.Code != http.StatusOK {
		t.Fatalf("GET PlaybackInfo?IsPlayback=true status=%d body=%s", getPlayRec.Code, getPlayRec.Body.String())
	}
	var getPlayResp playbackInfoResponse
	if err := json.Unmarshal(getPlayRec.Body.Bytes(), &getPlayResp); err != nil {
		t.Fatalf("unmarshal GET IsPlayback=true: %v", err)
	}
	if len(getPlayResp.MediaSources) != 1 || getPlayResp.MediaSources[0].DirectStreamURL == "" {
		t.Fatalf("GET PlaybackInfo?IsPlayback=true must mint stream URL: %+v", getPlayResp.MediaSources)
	}
	if probeCalls.Load() != 1 {
		t.Fatalf("GET PlaybackInfo?IsPlayback=true onDemandProber calls=%d, want 1", probeCalls.Load())
	}
	if active := psSvc.ActiveCountForUser(userID, now); active != 1 {
		t.Fatalf("GET PlaybackInfo?IsPlayback=true active sessions=%d, want 1", active)
	}

	// 3. POST /PlaybackInfo (IsPlayback omitted) remains full playback (not probe-only).
	postReq := httptest.NewRequest(http.MethodPost, "/emby/Items/"+itemHex+"/PlaybackInfo", bytes.NewReader([]byte(`{}`)))
	postReq.Header.Set("X-Emby-Token", tok)
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusOK {
		t.Fatalf("POST PlaybackInfo status=%d body=%s", postRec.Code, postRec.Body.String())
	}
	var postResp playbackInfoResponse
	if err := json.Unmarshal(postRec.Body.Bytes(), &postResp); err != nil {
		t.Fatalf("unmarshal POST PlaybackInfo: %v", err)
	}
	if len(postResp.MediaSources) != 1 || postResp.MediaSources[0].DirectStreamURL == "" {
		t.Fatalf("POST PlaybackInfo must mint stream URL: %+v", postResp.MediaSources)
	}
	if probeCalls.Load() != 2 {
		t.Fatalf("POST PlaybackInfo onDemandProber calls=%d, want 2", probeCalls.Load())
	}
}

func TestEmbyAncestorsMediaSegmentsAndIntroTimestampsUseStaticCache(t *testing.T) {
	now := time.Unix(1_735_000_000, 0).UTC()
	clock := func() time.Time { return now }

	const (
		userID    int64 = 12
		seriesID  int64 = 201
		seasonID  int64 = 202
		episodeID int64 = 203
	)
	seriesSum := catalog.ItemSummary{ID: seriesID, LibraryID: 2, Kind: catalog.KindSeries, Title: "Andor"}
	seasonSum := catalog.ItemSummary{ID: seasonID, LibraryID: 2, Kind: catalog.KindSeason, Title: "Season 1", ParentID: seriesID, SeriesID: seriesID, GroupNum: 1}
	epSum := catalog.ItemSummary{ID: episodeID, LibraryID: 2, Kind: catalog.KindEpisode, Title: "Kassa", ParentID: seasonID, SeriesID: seriesID, GroupNum: 1, ItemNum: 1}

	repo := &readOptCatalogRepo{
		stubCatalogRepo: &stubCatalogRepo{
			libs: []catalog.LibraryView{{ID: 2, Name: "Shows", Kind: catalog.LibraryKindTV}},
			items: map[int64]catalog.ItemSummary{
				seriesID:  seriesSum,
				seasonID:  seasonSum,
				episodeID: epSum,
			},
			details: map[int64]*catalog.ItemDetail{
				seriesID: {ItemSummary: seriesSum},
				seasonID: {ItemSummary: seasonSum},
				episodeID: {
					ItemSummary: epSum,
					Markers: []catalog.MediaMarker{
						{Kind: "recap", StartMS: 5_000, EndMS: 20_000},
						{Kind: "intro", StartMS: 30_000, EndMS: 90_000},
						{Kind: "credits", StartMS: 2_400_000, EndMS: 2_500_000},
					},
				},
			},
		},
	}
	catSvc := catalog.NewService(repo)

	tok := "static-cache-tok"
	tokHash := sha256.Sum256([]byte(tok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {ID: userID, Username: "alice", Role: identity.RoleUser, AllowedLibraries: []int64{2}, PolicyVersion: 1, AuthGen: 1},
		},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 401, UserID: userID, Protocol: "emby", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	adapter := NewAdapter(Config{Identity: idSvc, Catalog: catSvc, Now: clock})
	t.Cleanup(func() { _ = adapter.Close() })
	h := adapter.Handler()
	epHex := EncodeHex32(episodeID)

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. First Ancestors call populates detailCache (Episode, Season, Series) with 0 QueryItemSummary & 0 UserState queries.
	rec1 := doGet("/emby/Items/" + epHex + "/Ancestors")
	if rec1.Code != http.StatusOK {
		t.Fatalf("Ancestors(1) status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var anc []baseItemDto
	if err := json.Unmarshal(rec1.Body.Bytes(), &anc); err != nil {
		t.Fatalf("unmarshal Ancestors: %v", err)
	}
	if len(anc) != 3 || anc[0].Type != "Season" || anc[1].Type != "Series" || anc[2].Type != "CollectionFolder" {
		t.Fatalf("unexpected ancestors: %+v", anc)
	}
	if repo.summaryCalls.Load() != 0 {
		t.Fatalf("Ancestors called uncached QueryItemSummary %d times, want 0", repo.summaryCalls.Load())
	}
	if repo.userStateCalls.Load() != 0 {
		t.Fatalf("Ancestors loaded user playstate %d times, want 0", repo.userStateCalls.Load())
	}
	warmDetails := repo.detailCalls.Load()

	// 2. Second Ancestors call hits detailCache with ZERO repo queries.
	rec2 := doGet("/emby/Items/" + epHex + "/Ancestors")
	if rec2.Code != http.StatusOK {
		t.Fatalf("Ancestors(2) status=%d", rec2.Code)
	}
	if repo.detailCalls.Load() != warmDetails || repo.summaryCalls.Load() != 0 {
		t.Fatalf("warm Ancestors hit repo: details=%d (want %d) summaries=%d (want 0)", repo.detailCalls.Load(), warmDetails, repo.summaryCalls.Load())
	}

	// 3. MediaSegments and IntroTimestamps use GetDetailStatic (0 playstate queries, 0 extra detail loads).
	segRec := doGet("/emby/MediaSegments/" + epHex)
	if segRec.Code != http.StatusOK {
		t.Fatalf("MediaSegments status=%d body=%s", segRec.Code, segRec.Body.String())
	}
	var segs mediaSegmentsResultDto
	if err := json.Unmarshal(segRec.Body.Bytes(), &segs); err != nil || segs.TotalRecordCount != 3 {
		t.Fatalf("unexpected MediaSegments: %+v err=%v", segs, err)
	}

	introRec := doGet("/emby/Episode/" + epHex + "/IntroTimestamps")
	if introRec.Code != http.StatusOK {
		t.Fatalf("IntroTimestamps status=%d body=%s", introRec.Code, introRec.Body.String())
	}
	var intro introTimestampsDto
	if err := json.Unmarshal(introRec.Body.Bytes(), &intro); err != nil || !intro.Valid || intro.IntroStart != 30 || intro.CreditsStart != 2400 {
		t.Fatalf("unexpected IntroTimestamps: %+v err=%v", intro, err)
	}
	if repo.userStateCalls.Load() != 0 {
		t.Fatalf("MediaSegments/IntroTimestamps loaded user playstate %d times, want 0", repo.userStateCalls.Load())
	}
	if repo.detailCalls.Load() != warmDetails {
		t.Fatalf("warm MediaSegments/IntroTimestamps triggered %d extra detail loads, want 0", repo.detailCalls.Load()-warmDetails)
	}
}

func TestEmbyFilteredSearchUsesSearchIDsSingleHydration(t *testing.T) {
	now := time.Unix(1_735_000_000, 0).UTC()
	clock := func() time.Time { return now }

	const userID int64 = 13
	repo := &readOptCatalogRepo{
		stubCatalogRepo: &stubCatalogRepo{
			libs: []catalog.LibraryView{
				{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
				{ID: 2, Name: "Archive", Kind: catalog.LibraryKindMovie},
			},
			items: map[int64]catalog.ItemSummary{
				101: {ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune", ReleaseYear: 2021},
				102: {ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune (1984)", ReleaseYear: 1984},
			},
		},
	}
	catSvc := catalog.NewService(repo)
	engine := &stubSearchEngine{ready: true, returnedIDs: []int64{101, 102}}
	catSvc.SetSearchEngine(engine)

	tok := "search-ids-tok"
	tokHash := sha256.Sum256([]byte(tok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {ID: userID, Username: "searcher", Role: identity.RoleUser, AllowedLibraries: []int64{1, 2}, PolicyVersion: 1, AuthGen: 1},
		},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 501, UserID: userID, Protocol: "emby", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	adapter := NewAdapter(Config{Identity: idSvc, Catalog: catSvc, Now: clock})
	t.Cleanup(func() { _ = adapter.Close() })
	h := adapter.Handler()
	userHex := EncodeHex32(userID)
	lib1Hex := EncodeLibraryID(1)

	// 1. Filtered search (SearchTerm + Years + ParentId) must call SearchIDs -> QueryLongTail with 0 pre-hydration!
	req := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?SearchTerm=dune&Years=2021&ParentId="+lib1Hex, nil)
	req.Header.Set("X-Emby-Token", tok)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered search status=%d body=%s", rec.Code, rec.Body.String())
	}
	var res itemsResultDto
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal filtered search: %v", err)
	}
	if res.TotalRecordCount != 1 || len(res.Items) != 1 || res.Items[0].Name != "Dune" {
		t.Fatalf("filtered search unexpected items: %+v", res)
	}
	if repo.loadByIDsCalls.Load() != 0 || repo.batchSummaryCalls.Load() != 0 || repo.summaryCalls.Load() != 0 {
		t.Fatalf("filtered search double-hydrated summaries: loadByIDs=%d batch=%d single=%d, want 0/0/0",
			repo.loadByIDsCalls.Load(), repo.batchSummaryCalls.Load(), repo.summaryCalls.Load())
	}
	if engine.calls.Load() != 1 || repo.longTailCalls.Load() != 1 {
		t.Fatalf("filtered search calls: engine=%d longTail=%d, want 1/1", engine.calls.Load(), repo.longTailCalls.Load())
	}
	engine.mu.Lock()
	if len(engine.lastQuery.Access.AllowedLibraryIDs) != 1 || engine.lastQuery.Access.AllowedLibraryIDs[0] != 1 {
		t.Fatalf("expected ParentId to scope SearchIDs libraries to [1], got %v", engine.lastQuery.Access.AllowedLibraryIDs)
	}
	engine.mu.Unlock()
	repo.mu.Lock()
	if len(repo.lastLongTail.IDs) != 2 || repo.lastLongTail.IDs[0] != 101 || repo.lastLongTail.IDs[1] != 102 {
		t.Fatalf("expected QueryLongTail to receive SearchIDs [101 102], got %v", repo.lastLongTail.IDs)
	}
	repo.mu.Unlock()

	// 2. Unfiltered search continues to use catalog.Search (hydrating summaries once, 0 QueryLongTail).
	reqPlain := httptest.NewRequest(http.MethodGet, "/emby/Users/"+userHex+"/Items?SearchTerm=dune", nil)
	reqPlain.Header.Set("X-Emby-Token", tok)
	recPlain := httptest.NewRecorder()
	h.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("unfiltered search status=%d body=%s", recPlain.Code, recPlain.Body.String())
	}
	var resPlain itemsResultDto
	if err := json.Unmarshal(recPlain.Body.Bytes(), &resPlain); err != nil || resPlain.TotalRecordCount != 2 {
		t.Fatalf("unfiltered search unexpected items: %+v err=%v", resPlain, err)
	}
	if repo.longTailCalls.Load() != 1 {
		t.Fatalf("unfiltered search unexpectedly called QueryLongTail (%d)", repo.longTailCalls.Load())
	}
	if repo.loadByIDsCalls.Load() != 1 {
		t.Fatalf("unfiltered search loadByIDsCalls=%d, want 1", repo.loadByIDsCalls.Load())
	}
}

func TestEmbyEntityListCacheTTLCoalescingAndRBACIsolation(t *testing.T) {
	var nowMu sync.Mutex
	curNow := time.Unix(1_735_000_000, 0).UTC()
	clock := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	var gateActive atomic.Bool
	gateActive.Store(true)

	repo := &readOptCatalogRepo{
		stubCatalogRepo: &stubCatalogRepo{
			libs: []catalog.LibraryView{
				{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
				{ID: 2, Name: "Kids", Kind: catalog.LibraryKindMovie},
			},
		},
		entitiesFn: func(_ context.Context, access catalog.UserAccess, kind, searchTerm, nameStartsWith string, _, _ int) ([]catalog.EntitySummary, int, error) {
			if gateActive.CompareAndSwap(true, false) {
				entered <- struct{}{}
				<-gate
			}
			if access.AllowsLibrary(1) {
				return []catalog.EntitySummary{{ID: 1, Kind: kind, Name: "Christopher Nolan", ItemCount: 4}}, 1, nil
			}
			return []catalog.EntitySummary{{ID: 2, Kind: kind, Name: "Hayao Miyazaki", ItemCount: 2}}, 1, nil
		},
	}
	catSvc := catalog.NewService(repo)

	tokA := "entity-user-a"
	tokB := "entity-user-b"
	hashA := sha256.Sum256([]byte(tokA))
	hashB := sha256.Sum256([]byte(tokB))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{
			21: {ID: 21, Username: "userA", Role: identity.RoleUser, AllowedLibraries: []int64{1}, PolicyVersion: 1, AuthGen: 1},
			22: {ID: 22, Username: "userB", Role: identity.RoleUser, AllowedLibraries: []int64{2}, PolicyVersion: 1, AuthGen: 1},
		},
		sessions: map[string]identity.Session{
			string(hashA[:]): {ID: 601, UserID: 21, Protocol: "emby", ExpiresAt: curNow.Add(time.Hour)},
			string(hashB[:]): {ID: 602, UserID: 22, Protocol: "emby", ExpiresAt: curNow.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	adapter := NewAdapter(Config{Identity: idSvc, Catalog: catSvc, Now: clock})
	t.Cleanup(func() { _ = adapter.Close() })
	h := adapter.Handler()

	// 1. 8 concurrent identical requests coalesce via singleflight into 1 ListEntitiesFiltered call.
	const workers = 8
	var wg sync.WaitGroup
	var failed atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=nolan&StartIndex=0&Limit=20", nil)
		req.Header.Set("X-Emby-Token", tokA)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Christopher Nolan") {
			failed.Add(1)
		}
	}()
	<-entered
	for range workers - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=nolan&StartIndex=0&Limit=20", nil)
			req.Header.Set("X-Emby-Token", tokA)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Christopher Nolan") {
				failed.Add(1)
			}
		}()
	}
	time.Sleep(15 * time.Millisecond)
	close(gate)
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d concurrent /emby/Persons requests failed", failed.Load())
	}
	if repo.entityCalls.Load() != 1 {
		t.Fatalf("concurrent /emby/Persons singleflight calls = %d, want 1", repo.entityCalls.Load())
	}

	// 2. Subsequent identical request (case-insensitive SearchTerm) hits cache with 0 DB calls.
	recHit := httptest.NewRecorder()
	reqHit := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=NOLAN&StartIndex=0&Limit=20", nil)
	reqHit.Header.Set("X-Emby-Token", tokA)
	h.ServeHTTP(recHit, reqHit)
	if recHit.Code != http.StatusOK || repo.entityCalls.Load() != 1 {
		t.Fatalf("warm /emby/Persons hit: code=%d calls=%d, want 200/1", recHit.Code, repo.entityCalls.Load())
	}

	// 3. Different NameStartsWith misses cache (distinct key).
	recPrefix := httptest.NewRecorder()
	reqPrefix := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=nolan&NameStartsWith=c&StartIndex=0&Limit=20", nil)
	reqPrefix.Header.Set("X-Emby-Token", tokA)
	h.ServeHTTP(recPrefix, reqPrefix)
	if recPrefix.Code != http.StatusOK || repo.entityCalls.Load() != 2 {
		t.Fatalf("NameStartsWith /emby/Persons: code=%d calls=%d, want 200/2", recPrefix.Code, repo.entityCalls.Load())
	}

	// 4. Different user RBAC scope (userB allowed lib 2 only) must NOT read userA's cache entry.
	recB := httptest.NewRecorder()
	reqB := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=nolan&StartIndex=0&Limit=20", nil)
	reqB.Header.Set("X-Emby-Token", tokB)
	h.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK || !strings.Contains(recB.Body.String(), "Hayao Miyazaki") || repo.entityCalls.Load() != 3 {
		t.Fatalf("RBAC isolated /emby/Persons: code=%d calls=%d body=%s", recB.Code, repo.entityCalls.Load(), recB.Body.String())
	}

	// 5. Catalog mutation advances catalogGen and immediately invalidates the cached entity page.
	_ = catSvc.RefreshItems(context.Background(), 1, []int64{10})

	recExp := httptest.NewRecorder()
	reqExp := httptest.NewRequest(http.MethodGet, "/emby/Persons?SearchTerm=nolan&StartIndex=0&Limit=20", nil)
	reqExp.Header.Set("X-Emby-Token", tokA)
	h.ServeHTTP(recExp, reqExp)
	if recExp.Code != http.StatusOK || repo.entityCalls.Load() != 4 {
		t.Fatalf("post-invalidation /emby/Persons: code=%d calls=%d, want 200/4", recExp.Code, repo.entityCalls.Load())
	}
}
