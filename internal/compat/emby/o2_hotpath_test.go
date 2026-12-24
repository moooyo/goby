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
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestEmbyUserAccessCacheShardedSIEVEAndZeroAllocSteadyState(t *testing.T) {
	a := NewAdapter(Config{})
	t.Cleanup(func() { _ = a.Close() })

	hotUser := identity.User{
		ID:               7,
		Username:         "hot-viewer",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1, 2, 3},
		PolicyVersion:    1,
		AuthGen:          1,
	}

	// Prime cache for hotUser.
	first := a.rememberUserAccess(hotUser)
	if !first.AllowsLibrary(1) || !first.AllowsLibrary(3) || first.AllowsLibrary(9) {
		t.Fatalf("unexpected initial CatalogAccess: %+v", first)
	}

	// Steady-state hit MUST take zero allocations (no u.CatalogAccess() map allocation)
	// and zero write lock.
	if allocs := testing.AllocsPerRun(200, func() {
		got := a.rememberUserAccess(hotUser)
		if !got.AllowsLibrary(2) {
			t.Fatal("missing library 2 on cached hit")
		}
	}); allocs != 0 {
		t.Fatalf("steady-state rememberUserAccess allocs = %.1f, want 0", allocs)
	}

	// Concurrent reads and writes across shards under -race.
	const workers = 16
	const opsPerWorker = 256
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(workerID int) {
			defer wg.Done()
			for i := range opsPerWorker {
				if i%2 == 0 {
					got := a.rememberUserAccess(hotUser)
					if !got.AllowsLibrary(1) {
						t.Errorf("hotUser lost library 1")
					}
					if acc, ok := a.lookupUserAccess(hotUser.ID, hotUser.PolicyVersion, hotUser.AuthGen, false); !ok || !acc.AllowsLibrary(2) {
						t.Errorf("hotUser lookup failed: ok=%v", ok)
					}
				} else {
					uid := int64(1000 + workerID*opsPerWorker + i)
					u := identity.User{
						ID:               uid,
						Role:             identity.RoleUser,
						AllowedLibraries: []int64{1},
						PolicyVersion:    1,
						AuthGen:          1,
					}
					a.rememberUserAccess(u)
				}
			}
		}(w)
	}
	wg.Wait()

	// SIEVE incremental eviction: insert > 4096 cold users while touching hotUser
	// so hotUser stays visited. Unlike full-table clear(), hotUser MUST survive
	// and total cached entries stay strictly bounded.
	for i := int64(10_000); i < 15_000; i++ {
		if i%64 == 0 {
			_, _ = a.lookupUserAccess(hotUser.ID, hotUser.PolicyVersion, hotUser.AuthGen, false)
		}
		a.rememberUserAccess(identity.User{
			ID:               i,
			Role:             identity.RoleUser,
			AllowedLibraries: []int64{1},
			PolicyVersion:    1,
			AuthGen:          1,
		})
	}
	if acc, ok := a.lookupUserAccess(hotUser.ID, hotUser.PolicyVersion, hotUser.AuthGen, false); !ok || !acc.AllowsLibrary(3) {
		t.Fatalf("hotUser was evicted during cold scan (ok=%v)", ok)
	}
	totalEntries := 0
	for i := range a.accessCache.shards {
		sh := &a.accessCache.shards[i]
		sh.mu.RLock()
		n := len(sh.entries)
		sh.mu.RUnlock()
		if n > userAccessCacheShardCapacity {
			t.Fatalf("shard %d exceeded capacity: %d > %d", i, n, userAccessCacheShardCapacity)
		}
		totalEntries += n
	}
	if totalEntries == 0 || totalEntries > userAccessCacheShards*userAccessCacheShardCapacity {
		t.Fatalf("unexpected total cached entries = %d", totalEntries)
	}

	// Bumping PolicyVersion refreshes cached AllowedLibraries immediately.
	hotUser.PolicyVersion = 2
	hotUser.AllowedLibraries = []int64{9}
	updated := a.rememberUserAccess(hotUser)
	if updated.AllowsLibrary(1) || !updated.AllowsLibrary(9) {
		t.Fatalf("policy version bump did not refresh access: %+v", updated)
	}
	if _, ok := a.lookupUserAccess(hotUser.ID, 1, 1, false); ok {
		t.Fatal("stale PolicyVersion=1 unexpectedly matched cache")
	}

	// Policy revocation proactively removes the cached entry.
	a.NotifyRevocation(identity.RevocationEntry{Scope: identity.RevocationPolicy, TargetID: hotUser.ID})
	if _, ok := a.lookupUserAccess(hotUser.ID, 2, 1, false); ok {
		t.Fatal("expected NotifyRevocation to evict user from accessCache")
	}
}

func BenchmarkEmbyAuthSteadyState(b *testing.B) {
	a := NewAdapter(Config{})
	b.Cleanup(func() { _ = a.Close() })

	users := make([]identity.User, 64)
	for i := range users {
		users[i] = identity.User{
			ID:               int64(i + 1),
			Role:             identity.RoleUser,
			AllowedLibraries: []int64{1, 2, 3},
			PolicyVersion:    1,
			AuthGen:          1,
		}
		a.rememberUserAccess(users[i])
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			u := users[i&63]
			_ = a.rememberUserAccess(u)
			i++
		}
	})
}

type countingBatchCatalogRepo struct {
	catalog.UnimplementedRepository
	items       map[int64]catalog.ItemSummary
	details     map[int64]*catalog.ItemDetail
	batchCalls  atomic.Int64
	singleCalls atomic.Int64
	detailCalls atomic.Int64
}

func (r *countingBatchCatalogRepo) ListLibraries(context.Context) ([]catalog.LibraryView, error) {
	return []catalog.LibraryView{{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie}}, nil
}

func (r *countingBatchCatalogRepo) QueryItemSummary(_ context.Context, _ catalog.UserAccess, itemID int64) (catalog.ItemSummary, error) {
	r.singleCalls.Add(1)
	if it, ok := r.items[itemID]; ok {
		return it, nil
	}
	return catalog.ItemSummary{}, catalog.ErrNotFound
}

func (r *countingBatchCatalogRepo) QueryItemSummaries(_ context.Context, _ catalog.UserAccess, itemIDs []int64) (map[int64]catalog.ItemSummary, error) {
	r.batchCalls.Add(1)
	out := make(map[int64]catalog.ItemSummary, len(itemIDs))
	for _, id := range itemIDs {
		if it, ok := r.items[id]; ok {
			out[id] = it
		}
	}
	return out, nil
}

func (r *countingBatchCatalogRepo) GetItemDetail(_ context.Context, itemID int64) (*catalog.ItemDetail, error) {
	r.detailCalls.Add(1)
	if d, ok := r.details[itemID]; ok {
		cp := *d
		return &cp, nil
	}
	return nil, catalog.ErrNotFound
}

func TestEmbyGetSessionsUsesBatchedGetItemSummaries(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	repo := &countingBatchCatalogRepo{
		items: map[int64]catalog.ItemSummary{
			101: {ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune"},
			102: {ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Arrival"},
		},
	}
	catSvc := catalog.NewService(repo)
	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "emby-batch-sessions"})

	// Admit 3 active playing streams (including duplicate item 101) + 1 planned stream (excluded).
	for _, s := range []struct {
		pbID, sessID, uid, itemID int64
		presented                 bool
	}{
		{5001, 201, 1, 101, true},
		{5002, 202, 2, 102, true},
		{5003, 203, 3, 101, true},
		{5004, 204, 4, 102, false}, // planned, must be excluded
	} {
		if _, err := psSvc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{
			PlaybackID: s.pbID, AuthSessionID: s.sessID, UserID: s.uid, ItemID: s.itemID, AssetID: s.itemID * 10, Tier: "direct_play", Now: now,
		}); err != nil {
			t.Fatalf("AdmitPlayback(%d): %v", s.pbID, err)
		}
		if s.presented {
			psSvc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{
				PlaybackID: s.pbID, AuthSessionID: s.sessID, UserID: s.uid, ItemID: s.itemID, Presented: true, PositionMS: 5000, Now: now,
			})
		}
	}

	admin := identity.User{ID: 1, Username: "admin", Role: identity.RoleAdmin, PolicyVersion: 1, AuthGen: 1}
	tok := "admin-sessions-tok"
	tokHash := sha256.Sum256([]byte(tok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{1: admin},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 201, UserID: 1, Protocol: "emby", ClientName: "Infuse", DeviceID: "dev-a", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	adapter := NewAdapter(Config{
		Identity:  idSvc,
		Catalog:   catSvc,
		Playstate: psSvc,
		Now:       clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	req := httptest.NewRequest(http.MethodGet, "/emby/Sessions", nil)
	req.Header.Set("X-Emby-Token", tok)
	rec := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /emby/Sessions status=%d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var sessions []sessionInfoDto
	if err := json.Unmarshal(rec.Body.Bytes(), &sessions); err != nil {
		t.Fatalf("unmarshal sessions: %v", err)
	}
	if len(sessions) != 3 {
		t.Fatalf("len(sessions) = %d, want 3", len(sessions))
	}
	for _, s := range sessions {
		if s.NowPlayingItem == nil || (s.NowPlayingItem.Name != "Dune" && s.NowPlayingItem.Name != "Arrival") {
			t.Fatalf("missing NowPlayingItem on session %+v", s)
		}
	}
	if got := repo.batchCalls.Load(); got != 1 {
		t.Fatalf("QueryItemSummaries batch calls = %d, want 1", got)
	}
	if got := repo.singleCalls.Load(); got != 0 {
		t.Fatalf("QueryItemSummary N+1 calls = %d, want 0", got)
	}
}

func TestEmbyMutateWatchedAndFavoriteUsesRAMCheckItemAccess(t *testing.T) {
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	repo := &countingBatchCatalogRepo{
		details: map[int64]*catalog.ItemDetail{
			101: {ItemSummary: catalog.ItemSummary{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Allowed"}},
			202: {ItemSummary: catalog.ItemSummary{ID: 202, LibraryID: 2, Kind: catalog.KindMovie, Title: "Forbidden"}},
		},
	}
	catSvc := catalog.NewService(repo)
	psSvc := playstate.NewService(nil, playstate.Config{NodeID: "emby-mutate-rbac"})

	viewer := identity.User{ID: 5, Username: "viewer", Role: identity.RoleUser, AllowedLibraries: []int64{1}, PolicyVersion: 1, AuthGen: 1}
	tok := "viewer-mutate-tok"
	tokHash := sha256.Sum256([]byte(tok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{5: viewer},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 501, UserID: 5, Protocol: "emby", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	adapter := NewAdapter(Config{
		Identity:  idSvc,
		Catalog:   catSvc,
		Playstate: psSvc,
		Now:       clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	uidHex := EncodeHex32(5)
	allowedHex := EncodeHex32(101)
	forbiddenHex := EncodeHex32(202)
	missingHex := EncodeHex32(999)

	// Mark watched & favorite twice -> CheckItemAccess loads detail once into RAM cache,
	// zero QueryItemSummary calls!
	for _, target := range []string{
		"/emby/Users/" + uidHex + "/PlayedItems/" + allowedHex,
		"/emby/Users/" + uidHex + "/FavoriteItems/" + allowedHex,
	} {
		req := httptest.NewRequest(http.MethodPost, target, nil)
		req.Header.Set("X-Emby-Token", tok)
		rec := httptest.NewRecorder()
		adapter.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status=%d, want 200 (body=%s)", target, rec.Code, rec.Body.String())
		}
	}
	if repo.singleCalls.Load() != 0 {
		t.Fatalf("expected 0 QueryItemSummary calls, got %d", repo.singleCalls.Load())
	}
	if repo.detailCalls.Load() != 1 {
		t.Fatalf("expected 1 cached detail load for repeated CheckItemAccess, got %d", repo.detailCalls.Load())
	}

	// Forbidden item -> 403.
	reqForb := httptest.NewRequest(http.MethodPost, "/emby/Users/"+uidHex+"/PlayedItems/"+forbiddenHex, nil)
	reqForb.Header.Set("X-Emby-Token", tok)
	recForb := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(recForb, reqForb)
	if recForb.Code != http.StatusForbidden {
		t.Fatalf("forbidden PlayedItems status=%d, want 403", recForb.Code)
	}

	// Missing item -> 404.
	reqMiss := httptest.NewRequest(http.MethodPost, "/emby/Users/"+uidHex+"/FavoriteItems/"+missingHex, nil)
	reqMiss.Header.Set("X-Emby-Token", tok)
	recMiss := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(recMiss, reqMiss)
	if recMiss.Code != http.StatusNotFound {
		t.Fatalf("missing FavoriteItems status=%d, want 404", recMiss.Code)
	}
}

func TestEmbyHeadRoutesWithoutRedundantRegistrations(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_730_000_000, 0).UTC()
	clock := func() time.Time { return now }

	blobStore := blob.NewMemoryStore(blob.WithClock(clock))
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeSmallPNG(t)))
	if err != nil {
		t.Fatalf("put poster: %v", err)
	}
	subKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n")))
	if err != nil {
		t.Fatalf("put subtitle: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"Music/Track.flac": bytes.Repeat([]byte("A"), 128),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	t.Cleanup(func() { _ = memBackend.Close() })

	const (
		userID  int64 = 11
		itemID  int64 = 401
		assetID int64 = 8001
		embyTok       = "head-route-token"
	)
	summary := catalog.ItemSummary{
		ID: itemID, LibraryID: 1, Kind: catalog.KindTrack, Title: "Track", PosterBlobKey: posterKey,
	}
	catSvc := catalog.NewService(&stubCatalogRepo{
		libs:  []catalog.LibraryView{{ID: 1, Name: "Music", Kind: catalog.LibraryKindMusic}},
		items: map[int64]catalog.ItemSummary{itemID: summary},
		details: map[int64]*catalog.ItemDetail{
			itemID: {
				ItemSummary: summary,
				Versions: []catalog.MediaVersion{{
					ID: 1, ItemID: itemID, IsDefault: true,
					Assets: []catalog.MediaAsset{{
						ID: assetID, VersionID: 1, LibraryID: 1, RelPath: "Music/Track.flac", Container: "flac", Status: "active",
						Streams: []catalog.MediaStream{
							{AssetID: assetID, StreamIndex: 2, Kind: "subtitle", Codec: "srt", Language: "eng", BlobKey: subKey},
						},
					}},
				}},
			},
		},
	})

	tokHash := sha256.Sum256([]byte(embyTok))
	idSvc := identity.NewService(&stubIdentityRepo{
		users: map[int64]identity.User{
			userID: {ID: userID, Username: "headuser", Role: identity.RoleUser, AllowedLibraries: []int64{1}, PolicyVersion: 1, AuthGen: 1},
		},
		sessions: map[string]identity.Session{
			string(tokHash[:]): {ID: 77, UserID: userID, Protocol: "emby", ExpiresAt: now.Add(time.Hour)},
		},
	}, identity.WithClock(clock))
	t.Cleanup(func() { _ = idSvc.Close() })

	ring, err := ticket.ParseKeyRing("", strings.Repeat("a", 32))
	if err != nil {
		t.Fatalf("ParseKeyRing: %v", err)
	}
	signer, err := ticket.NewSigner(ring)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(1<<20, "")
	if err != nil {
		t.Fatalf("segcache.NewRingStore: %v", err)
	}
	t.Cleanup(func() { _ = segStore.Close() })

	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Revocations:  idSvc.RevocationCache(),
		Segments:     segStore,
		CustomBlobs:  blobStore,
		DerivedBlobs: blobStore,
		Assets: &testAssetResolver{
			assets:  map[int64]mediaplane.AssetMeta{assetID: {AssetID: assetID, ItemID: itemID, LibraryID: 1, RelPath: "Music/Track.flac", Container: "flac"}},
			backend: memBackend,
		},
		Now: clock,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	t.Cleanup(func() { _ = mpSvc.Close() })

	adapter := NewAdapter(Config{
		Identity:   idSvc,
		Catalog:    catSvc,
		MediaPlane: mpSvc,
		Now:        clock,
	})
	t.Cleanup(func() { _ = adapter.Close() })

	itemHex := EncodeHex32(itemID)
	assetHex := EncodeHex32(assetID)
	headTargets := []string{
		"/emby/Audio/" + itemHex + "/stream?Static=true",
		"/emby/Videos/" + itemHex + "/" + assetHex + "/Subtitles/2/Stream.vtt",
		"/emby/Videos/" + itemHex + "/" + assetHex + "/Subtitles/2/0/Stream.vtt",
		"/emby/Items/" + itemHex + "/Images/Primary",
		"/emby/Items/" + itemHex + "/Images/Primary/0",
	}
	for _, target := range headTargets {
		req := httptest.NewRequest(http.MethodHead, target, nil)
		req.Header.Set("X-Emby-Token", embyTok)
		rec := httptest.NewRecorder()
		adapter.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("HEAD %s status = %d, want 200 (body=%s)", target, rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD %s returned non-empty body len=%d", target, rec.Body.Len())
		}
	}
}

func TestEmbyCanonicalPathAndQueryHelpers(t *testing.T) {
	pathCases := []struct {
		in            string
		wantCanon     string
		wantAlreadyOk bool
	}{
		{"", "/emby/", false},
		{"/", "/emby/", false},
		{"///", "/emby/", false},
		{"/emby", "/emby/", false},
		{"/EMBY", "/emby/", false},
		{"/EMBY/", "/emby/", false},
		{"/emby/", "/emby/", true},
		{"/emby//", "/emby/", false},
		{"/emby/items", "/emby/items", true},
		{"/emby/items/", "/emby/items", false},
		{"/emby//items//123/", "/emby/items/123", false},
		{"/emby/Sessions/Playing/Progress", "/emby/sessions/playing/progress", false},
		{"/Items/123/Images/Primary", "/emby/items/123/images/primary", false},
		{"emby/Items/123", "/emby/items/123", false},
		{"Items/123", "/emby/items/123", false},
		{"/embywebsocket", "/emby/embywebsocket", false},
		{"/emby/Items/Café/", "/emby/items/café", false},
	}
	for _, tc := range pathCases {
		if got := isCanonicalEmbyPath(tc.in); got != tc.wantAlreadyOk {
			t.Errorf("isCanonicalEmbyPath(%q) = %v, want %v", tc.in, got, tc.wantAlreadyOk)
		}
		if got := normalizeEmbyPath(tc.in); got != tc.wantCanon {
			t.Errorf("normalizeEmbyPath(%q) = %q, want %q", tc.in, got, tc.wantCanon)
		}
	}

	// Verify canonical path takes 0 allocs through canonicalizeEmbyPath middleware.
	noop := canonicalizeEmbyPath(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {}))
	canonReq := httptest.NewRequest(http.MethodGet, "/emby/sessions/playing/progress", nil)
	rec := httptest.NewRecorder()
	if allocs := testing.AllocsPerRun(100, func() {
		noop.ServeHTTP(rec, canonReq)
	}); allocs != 0 {
		t.Fatalf("canonicalizeEmbyPath(canonical) allocs = %.1f, want 0", allocs)
	}

	// Verify extractEmbyTokenFromQuery precedence and zero-alloc scanning.
	tokenCases := []struct {
		raw  string
		want string
	}{
		{"", ""},
		{"ticket=b1.abc&tag=xyz&maxWidth=300", ""},
		{"X-MediaBrowser-Token=mb&X-Emby-Token=em&ApiKey=ak&api_key=main", "main"},
		{"API_KEY=ci&api_key=exact", "exact"},
		{"apikey=ci&ApiKey=exact", "exact"},
		{"x-emby-token=em1&x-mediabrowser-token=mb1", "em1"},
		{"X-MediaBrowser-Token=mb%20tok", "mb tok"},
		{"api_key=&ApiKey=fallback", "fallback"},
	}
	for _, tc := range tokenCases {
		if got := extractEmbyTokenFromQuery(tc.raw); got != tc.want {
			t.Errorf("extractEmbyTokenFromQuery(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if got := extractEmbyTokenFromQuery("ticket=b1.abc&tag=xyz&maxWidth=300&quality=90"); got != "" {
			t.Fatalf("unexpected token %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("extractEmbyTokenFromQuery(ticket-only) allocs = %.1f, want 0", allocs)
	}

	// Verify full extractEmbyToken is zero-alloc on ticket-only requests and still
	// extracts X-MediaBrowser-Token headers set with mixed casing.
	mbReq := httptest.NewRequest(http.MethodGet, "/emby/items/1/images/primary", nil)
	mbReq.Header.Set("X-MediaBrowser-Token", "mb-hdr-tok")
	if got := extractEmbyToken(mbReq); got != "mb-hdr-tok" {
		t.Fatalf("extractEmbyToken(X-MediaBrowser-Token) = %q, want mb-hdr-tok", got)
	}
	ticketReq := httptest.NewRequest(http.MethodGet, "/emby/items/1/images/primary?ticket=b1.abc&tag=xyz&maxWidth=300", nil)
	if allocs := testing.AllocsPerRun(100, func() {
		if got := extractEmbyToken(ticketReq); got != "" {
			t.Fatalf("unexpected token %q", got)
		}
	}); allocs != 0 {
		t.Fatalf("extractEmbyToken(ticket-only) allocs = %.1f, want 0", allocs)
	}

	// Verify parseImageRequest accuracy and zero-alloc scanning.
	imgReq := httptest.NewRequest(http.MethodGet, "/emby/items/1/images/primary?ticket=b1.abc&tag=blob1&MAXWIDTH=500&maxWidth=400&width=300&maxHeight=600&quality=85&format=webp", nil)
	gotImg := parseImageRequest(imgReq, "blob1")
	if gotImg.BlobKey != "blob1" || gotImg.MaxWidth != 300 || gotImg.MaxHeight != 600 || gotImg.Quality != 85 || gotImg.Format != "webp" {
		t.Fatalf("parseImageRequest = %+v, want {blob1 300 600 85 webp}", gotImg)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = parseImageRequest(imgReq, "blob1")
	}); allocs != 0 {
		t.Fatalf("parseImageRequest allocs = %.1f, want 0", allocs)
	}
}

func TestEmbyDefaultLoginRateLimiterHonorsTrustedProxies(t *testing.T) {
	adapter := NewAdapter(Config{
		TrustedProxies: []string{"10.0.0.1/32"},
	})
	t.Cleanup(func() { _ = adapter.Close() })

	reqFromTrusted := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", nil)
	reqFromTrusted.RemoteAddr = "10.0.0.1:54321"
	reqFromTrusted.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := adapter.loginLimiter.ClientIP(reqFromTrusted); got != "198.51.100.7" {
		t.Fatalf("trusted proxy ClientIP = %q, want 198.51.100.7", got)
	}

	reqFromUntrusted := httptest.NewRequest(http.MethodPost, "/emby/Users/AuthenticateByName", nil)
	reqFromUntrusted.RemoteAddr = "203.0.113.9:54321"
	reqFromUntrusted.Header.Set("X-Forwarded-For", "198.51.100.7")
	if got := adapter.loginLimiter.ClientIP(reqFromUntrusted); got != "203.0.113.9" {
		t.Fatalf("untrusted proxy ClientIP = %q, want 203.0.113.9", got)
	}
}
