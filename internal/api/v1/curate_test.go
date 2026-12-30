package apiv1_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type stubMediaCurator struct {
	mu      sync.Mutex
	repo    *stubCatalogRepo
	catSvc  *catalog.Service
	uploads int
}

func newStubMediaCurator(repo *stubCatalogRepo, catSvc *catalog.Service) *stubMediaCurator {
	return &stubMediaCurator{repo: repo, catSvc: catSvc}
}

func (c *stubMediaCurator) UpsertManualMarker(ctx context.Context, itemID, libraryID, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		kept := make([]catalog.MediaMarker, 0, len(det.Markers)+1)
		for _, m := range det.Markers {
			if m.AssetID == assetID && m.Kind == marker.Kind {
				continue
			}
			kept = append(kept, m)
		}
		marker.AssetID = assetID
		marker.Source = "manual"
		det.Markers = append(kept, marker)
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return marker, nil
}

func (c *stubMediaCurator) DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		kept := make([]catalog.MediaMarker, 0, len(det.Markers))
		for _, m := range det.Markers {
			if m.AssetID == assetID && m.Kind == kind {
				continue
			}
			kept = append(kept, m)
		}
		det.Markers = kept
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return nil
}

func (c *stubMediaCurator) AddExternalSubtitle(ctx context.Context, itemID, libraryID, assetID int64, upload apiv1.ExternalSubtitleUpload) (catalog.MediaStream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.uploads++
	stream := catalog.MediaStream{
		AssetID:     assetID,
		StreamIndex: int32(100 + c.uploads),
		Kind:        "subtitle",
		Codec:       upload.Codec,
		Language:    upload.Language,
		Title:       upload.Title,
		IsDefault:   upload.IsDefault,
		IsForced:    upload.IsForced,
		IsExternal:  true,
		BlobKey:     "blob-sub-uploaded",
	}
	c.repo.mu.Lock()
	if det, ok := c.repo.details[itemID]; ok {
		for vi := range det.Versions {
			for ai := range det.Versions[vi].Assets {
				if det.Versions[vi].Assets[ai].ID == assetID {
					det.Versions[vi].Assets[ai].Streams = append(det.Versions[vi].Assets[ai].Streams, stream)
				}
			}
		}
	}
	c.repo.mu.Unlock()
	c.catSvc.InvalidateDetail(itemID)
	return stream, nil
}

func TestAdminOnlyMarkersAndExternalSubtitleUpload(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// Create an admin user alongside non-admin alice.
	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "rootadmin",
		Password: "admin-password-1",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin user: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "rootadmin", "admin-password-1", "web", "adm-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth admin: %v", err)
	}
	aliceTok, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "web", "u-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	// 1. Standard non-admin user MUST receive 403 on all 3 curation endpoints.
	if rec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", aliceTok, map[string]any{
		"kind": "intro", "start_ms": 12000, "end_ms": 50000,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin PUT markers status=%d, want 403", rec.Code)
	}
	if rec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/items/101/markers/intro", aliceTok, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin DELETE markers status=%d, want 403", rec.Code)
	}
	vttB64 := base64.StdEncoding.EncodeToString([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:03.000\nHello\n"))
	if rec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", aliceTok, map[string]any{
		"codec": "vtt", "language": "zho", "title": "Chinese", "content_base64": vttB64,
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin POST subtitles status=%d, want 403", rec.Code)
	}

	// 2. Admin upserts manual intro marker -> 200 with source='manual'.
	putRec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 15000, "end_ms": 65000, "title": "Custom Opening",
	})
	if putRec.Code != http.StatusOK {
		t.Fatalf("admin PUT markers status=%d body=%s", putRec.Code, putRec.Body.String())
	}
	var savedMarker catalog.MediaMarker
	if err := json.Unmarshal(putRec.Body.Bytes(), &savedMarker); err != nil {
		t.Fatalf("unmarshal marker: %v", err)
	}
	if savedMarker.Source != "manual" || savedMarker.StartMS != 15000 || savedMarker.EndMS != 65000 {
		t.Fatalf("unexpected savedMarker: %+v", savedMarker)
	}

	// Invalid marker bounds rejected with 400.
	if badRec := doJSON(t, env.mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 50000, "end_ms": 10000,
	}); badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid bounds status=%d, want 400", badRec.Code)
	}

	// 3. Admin deletes intro marker -> 204.
	if delRec := doJSON(t, env.mux, http.MethodDelete, "/api/v1/items/101/markers/intro", adminTok, nil); delRec.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE marker status=%d body=%s", delRec.Code, delRec.Body.String())
	}

	// 4. Admin uploads external .sup (normalized to pgs) & .vtt subtitles -> 201.
	subRec := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec":          "sup",
		"language":       "eng",
		"title":          "Blu-ray PGS",
		"is_default":     true,
		"content_base64": vttB64,
	})
	if subRec.Code != http.StatusCreated {
		t.Fatalf("admin POST subtitle status=%d body=%s", subRec.Code, subRec.Body.String())
	}
	var uploaded catalog.MediaStream
	if err := json.Unmarshal(subRec.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("unmarshal uploaded stream: %v", err)
	}
	if uploaded.Codec != "pgs" || !uploaded.IsExternal || uploaded.BlobKey == "" {
		t.Fatalf("unexpected uploaded stream: %+v", uploaded)
	}

	// Unsupported codec rejected with 400.
	if badSub := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec": "exe", "content_base64": vttB64,
	}); badSub.Code != http.StatusBadRequest {
		t.Fatalf("unsupported codec status=%d, want 400", badSub.Code)
	}
}

func TestAdminCurationRoutesEmitAuditRecords(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "auditadmin",
		Password: "admin-password-audit",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create auditadmin: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "auditadmin", "admin-password-audit", "web", "aud-1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth auditadmin: %v", err)
	}

	type auditEvent struct {
		actor  string
		action string
		target string
		status int
	}
	var events []auditEvent
	h := apiv1.NewHandler(apiv1.Config{
		Identity: env.idSvc,
		Catalog:  env.catSvc,
		Curator:  newStubMediaCurator(env.catRepo, env.catSvc),
		Auditor: func(_ http.ResponseWriter, _ *http.Request, p identity.Principal, action, target string, status int) {
			events = append(events, auditEvent{actor: p.User.Username, action: action, target: target, status: status})
		},
	})
	t.Cleanup(func() { _ = h.Close() })
	mux := h.Routes()

	if rec := doJSON(t, mux, http.MethodPut, "/api/v1/items/101/markers", adminTok, map[string]any{
		"kind": "intro", "start_ms": 1000, "end_ms": 5000,
	}); rec.Code != http.StatusOK {
		t.Fatalf("PUT marker status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doJSON(t, mux, http.MethodDelete, "/api/v1/items/101/markers/intro", adminTok, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE marker status=%d body=%s", rec.Code, rec.Body.String())
	}
	vttB64 := base64.StdEncoding.EncodeToString([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"))
	if rec := doJSON(t, mux, http.MethodPost, "/api/v1/items/101/subtitles", adminTok, map[string]any{
		"codec": "vtt", "language": "eng", "content_base64": vttB64,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("POST subtitle status=%d body=%s", rec.Code, rec.Body.String())
	}

	want := []auditEvent{
		{actor: "auditadmin", action: "item.marker_upsert", target: "item:101:marker:intro", status: http.StatusOK},
		{actor: "auditadmin", action: "item.marker_delete", target: "item:101:marker:intro", status: http.StatusNoContent},
		{actor: "auditadmin", action: "item.subtitle_upload", target: "item:101:subtitle:vtt", status: http.StatusCreated},
	}
	if len(events) != len(want) {
		t.Fatalf("got %d audit events %+v, want %d", len(events), events, len(want))
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("audit[%d] = %+v, want %+v", i, events[i], want[i])
		}
	}
}

func TestAdminOnlySSETelemetrySignals(t *testing.T) {
	env := setupTestEnv(t)
	srv := httptest.NewServer(env.mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "opsadmin",
		Password: "admin-password-2",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create opsadmin: %v", err)
	}
	adminTok, _, err := env.idSvc.Authenticate(ctx, "opsadmin", "admin-password-2", "admin-web", "a1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth opsadmin: %v", err)
	}
	aliceTok, _, err := env.idSvc.Authenticate(ctx, "alice", "secret123", "player-web", "u1", identity.DefaultProtocol, time.Hour)
	if err != nil {
		t.Fatalf("auth alice: %v", err)
	}

	adminR := dialSSE(t, srv.URL+"/api/v1/events?access_token="+adminTok, "")
	userR := dialSSE(t, srv.URL+"/api/v1/events?access_token="+aliceTok, "")

	_ = adminR.next(t, 2*time.Second)
	_ = userR.next(t, 2*time.Second)

	// Emit telemetry signals: admin receives all, standard user receives NONE.
	env.handler.NotifyLiveSessionsChanged()
	env.handler.NotifyJobsChanged()
	env.handler.NotifyJobsChangedWithReason("failed")

	ev0 := adminR.next(t, 2*time.Second)
	ev1 := adminR.next(t, 2*time.Second)
	ev2 := adminR.next(t, 2*time.Second)
	if ev0.Type != apiv1.EventTypeLiveSessionsChanged || ev1.Type != apiv1.EventTypeJobsChanged || ev2.Type != apiv1.EventTypeJobsChanged {
		t.Fatalf("admin telemetry events = %+v, %+v, %+v", ev0, ev1, ev2)
	}
	if ev1.Reason != "completed" {
		t.Fatalf("default NotifyJobsChanged Reason = %q, want completed", ev1.Reason)
	}
	if ev2.Reason != "failed" {
		t.Fatalf("NotifyJobsChangedWithReason(failed) Reason = %q, want failed", ev2.Reason)
	}
	userR.expectNone(t, 150*time.Millisecond)
}

type noopCuratorStore struct{}

func (noopCuratorStore) UpsertManualMarker(_ context.Context, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error) {
	marker.AssetID = assetID
	marker.Source = "manual"
	return marker, nil
}

func (noopCuratorStore) DeleteMarker(context.Context, int64, string) error { return nil }

func (noopCuratorStore) AddExternalSubtitleStream(_ context.Context, assetID int64, stream catalog.MediaStream) (catalog.MediaStream, error) {
	stream.AssetID = assetID
	stream.IsExternal = true
	return stream, nil
}

type spyCuratorAssetResolver struct {
	mu       sync.Mutex
	assets   []int64
	libs     []int64
	allCount int
}

func (s *spyCuratorAssetResolver) ResolveAsset(context.Context, int64) (media.AssetMeta, storage.Backend, error) {
	return media.AssetMeta{}, nil, media.ErrAssetNotFound
}

func (s *spyCuratorAssetResolver) InvalidateAsset(assetID int64) {
	s.mu.Lock()
	s.assets = append(s.assets, assetID)
	s.mu.Unlock()
}

func (s *spyCuratorAssetResolver) InvalidateLibrary(libraryID int64) {
	s.mu.Lock()
	s.libs = append(s.libs, libraryID)
	s.mu.Unlock()
}

func (s *spyCuratorAssetResolver) InvalidateAll() {
	s.mu.Lock()
	s.allCount++
	s.mu.Unlock()
}

type curatorCacheRepo struct {
	catalog.UnimplementedRepository
	mu           sync.Mutex
	details      map[int64]*catalog.ItemDetail
	detailCalls  map[int64]int
	homeCalls    int
	genreQueries map[int64]int
}

func (r *curatorCacheRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{
		{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie},
		{ID: 2, Name: "TV", Kind: catalog.LibraryKindTV},
	}, nil
}

func (r *curatorCacheRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.detailCalls == nil {
		r.detailCalls = make(map[int64]int)
	}
	r.detailCalls[itemID]++
	if d, ok := r.details[itemID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, catalog.ErrNotFound
}

func (r *curatorCacheRepo) QueryHome(context.Context, catalog.UserAccess, []int64, int) ([]catalog.ItemSummary, []catalog.ItemSummary, []catalog.ItemSummary, error) {
	r.mu.Lock()
	r.homeCalls++
	r.mu.Unlock()
	return nil, nil, nil, nil
}

func (r *curatorCacheRepo) QueryLibraryGenres(_ context.Context, libraryID int64) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.genreQueries == nil {
		r.genreQueries = make(map[int64]int)
	}
	r.genreQueries[libraryID]++
	return []string{"drama"}, nil
}

func (r *curatorCacheRepo) QueryCatalogSuggestionsWithGenres(_ context.Context, _ catalog.UserAccess, _ string, genres []string, _ bool) ([]catalog.CatalogSuggestion, error) {
	out := make([]catalog.CatalogSuggestion, 0, len(genres))
	for _, g := range genres {
		out = append(out, catalog.CatalogSuggestion{Kind: "genre", Name: g})
	}
	return out, nil
}

func TestMediaCuratorSubtitleAndMarkersAvoidGlobalAndLibraryAssetWipes(t *testing.T) {
	ctx := context.Background()
	repo := &curatorCacheRepo{
		details: map[int64]*catalog.ItemDetail{
			101: {ItemSummary: catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Warm Film"}},
			102: {ItemSummary: catalog.ItemSummary{ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Cold Film"}},
			201: {ItemSummary: catalog.ItemSummary{ID: 201, LibraryID: 2, Kind: catalog.KindMovie, Title: "Lib2 Film"}},
		},
	}
	catSvc := catalog.NewService(repo)
	assetSpy := &spyCuratorAssetResolver{}
	searchDeltaCount := 0
	projector := media.NewCatalogProjector(media.CatalogSyncConfig{
		NodeID:        "curator-test",
		Catalog:       catSvc,
		AssetResolver: assetSpy,
		OnSearchDelta: func(catalog.CatalogDelta) {
			searchDeltaCount++
		},
	})
	blobStore, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	curator := apiv1.NewMediaCurator(noopCuratorStore{}, blobStore, catSvc, projector)

	allAccess := catalog.UserAccess{UserID: 1, AllLibraries: true}
	lib2Access := catalog.UserAccess{UserID: 2, AllowedLibraries: map[int64]struct{}{2: {}}}

	// Warm item 101 (leave 102 cold/uncached!), item 201, HomeCache, and genres.
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 101); err != nil {
		t.Fatalf("warm 101: %v", err)
	}
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 201); err != nil {
		t.Fatalf("warm 201: %v", err)
	}
	for _, acc := range []catalog.UserAccess{allAccess, lib2Access} {
		if _, err := catSvc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("warm Home: %v", err)
		}
	}
	if _, err := catSvc.SearchCatalogSuggestions(ctx, allAccess, "dra"); err != nil {
		t.Fatalf("warm SearchCatalogSuggestions: %v", err)
	}

	// 1. Upload external subtitle on COLD item 102 / asset 501:
	//    must evict ONLY asset 501 (not library 1), skip search sync, and preserve Home & genre caches.
	if _, err := curator.AddExternalSubtitle(ctx, 102, 1, 501, apiv1.ExternalSubtitleUpload{
		Codec:    "vtt",
		Language: "eng",
		Title:    "English",
		Data:     []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"),
	}); err != nil {
		t.Fatalf("AddExternalSubtitle: %v", err)
	}
	if !slices.Equal(assetSpy.assets, []int64{501}) {
		t.Fatalf("AddExternalSubtitle invalidated assets = %v, want [501]", assetSpy.assets)
	}
	if len(assetSpy.libs) != 0 || assetSpy.allCount != 0 {
		t.Fatalf("AddExternalSubtitle wiped library/all asset cache: libs=%v all=%d", assetSpy.libs, assetSpy.allCount)
	}

	// 2. Upsert and delete manual marker on warm item 101:
	//    must evict item 101 from DetailCache, zero asset cache invalidations, zero search deltas.
	if _, err := curator.UpsertManualMarker(ctx, 101, 1, 501, catalog.MediaMarker{
		Kind: "intro", StartMS: 1000, EndMS: 5000,
	}); err != nil {
		t.Fatalf("UpsertManualMarker: %v", err)
	}
	if err := curator.DeleteMarker(ctx, 101, 1, 501, "intro"); err != nil {
		t.Fatalf("DeleteMarker: %v", err)
	}
	if !slices.Equal(assetSpy.assets, []int64{501}) || len(assetSpy.libs) != 0 || assetSpy.allCount != 0 {
		t.Fatalf("marker updates touched asset cache: assets=%v libs=%v all=%d", assetSpy.assets, assetSpy.libs, assetSpy.allCount)
	}
	if searchDeltaCount != 0 {
		t.Fatalf("curator asset-only mutations triggered %d search deltas, want 0", searchDeltaCount)
	}

	// Verify item 101 reloaded, item 201 stayed cached, Home & genres untouched.
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 101); err != nil {
		t.Fatalf("reload 101: %v", err)
	}
	if _, err := catSvc.GetDetailStatic(ctx, allAccess, 201); err != nil {
		t.Fatalf("cached 201: %v", err)
	}
	for _, acc := range []catalog.UserAccess{allAccess, lib2Access} {
		if _, err := catSvc.Home(ctx, acc, 10); err != nil {
			t.Fatalf("post-curation Home: %v", err)
		}
	}
	if _, err := catSvc.SearchCatalogSuggestions(ctx, allAccess, "dra"); err != nil {
		t.Fatalf("post-curation SearchCatalogSuggestions: %v", err)
	}
	if repo.detailCalls[101] != 2 || repo.detailCalls[201] != 1 {
		t.Fatalf("detailCalls = %v, want 101:2 201:1", repo.detailCalls)
	}
	if repo.homeCalls != 2 {
		t.Fatalf("curator mutations wiped HomeCache: homeCalls=%d, want 2", repo.homeCalls)
	}
	if repo.genreQueries[1] != 1 || repo.genreQueries[2] != 1 {
		t.Fatalf("curator mutations wiped libGenres: genreQueries=%v, want {1:1 2:1}", repo.genreQueries)
	}
}
