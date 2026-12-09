package server

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/cachebus"
	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/events"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

func testDiscardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func waitForCondition(t *testing.T, timeout time.Duration, cond func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestCQRSRuntimeLifecycleSeedAndClose(t *testing.T) {
	baseGoroutines := runtime.NumGoroutine()

	rt := newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
	if rt.Ready() {
		t.Fatal("expected Ready() == false before initial seed")
	}
	if rt.origin == "" {
		t.Fatal("expected non-empty origin ID")
	}
	if st := rt.Stats(); st.Ready || st.DocCount != 0 || st.Rebuilds != 0 {
		t.Fatalf("unexpected initial stats: %+v", st)
	}

	records := []catalogindex.ItemRecord{
		{ID: "series-1", LibraryID: "lib-tv", ParentID: "lib-tv", Type: "Series", Name: "Severance", IsFolder: true, CreatedAtUnix: 100},
		{ID: "season-1", LibraryID: "lib-tv", ParentID: "series-1", Type: "Season", Name: "Season 1", IsFolder: true, EpisodeNumber: 1, CreatedAtUnix: 101},
		{ID: "ep-101", LibraryID: "lib-tv", ParentID: "season-1", Type: "Episode", Name: "Good News About Hell", SeasonNumber: 1, EpisodeNumber: 1, Playable: true, CreatedAtUnix: 102},
		{ID: "movie-1", LibraryID: "lib-movies", ParentID: "lib-movies", Type: "Movie", Name: "Dune", PremiereYear: 2021, Playable: true, CreatedAtUnix: 200},
	}
	resolveCQRSTVParents(records)
	if records[1].SeriesID != "series-1" {
		t.Fatalf("season SeriesID = %q, want series-1", records[1].SeriesID)
	}
	if records[2].SeriesID != "series-1" || records[2].SeasonID != "season-1" {
		t.Fatalf("episode parents = (series=%q, season=%q), want (series-1, season-1)", records[2].SeriesID, records[2].SeasonID)
	}

	rt.Rebuild(records, 7)
	if !rt.Ready() {
		t.Fatal("expected Ready() == true after Rebuild")
	}
	st := rt.Stats()
	if !st.Ready || st.DocCount != 4 || st.Rebuilds != 1 || st.CatalogEpoch != 7 {
		t.Fatalf("unexpected stats after Rebuild: %+v", st)
	}

	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rt.Close(closeCtx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if rt.Ready() {
		t.Fatal("expected Ready() == false after Close")
	}
	// Close must be idempotent.
	if err := rt.Close(closeCtx); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	waitForCondition(t, time.Second, func() bool {
		return runtime.NumGoroutine() <= baseGoroutines+2
	}, "background goroutines to exit after Close")
}

func TestCQRSInvalidationRoutingAndVersionBusCoherence(t *testing.T) {
	bus := cachebus.NewVersionBus()
	var loaderCalls atomic.Uint64
	var epochSeq atomic.Uint64
	epochSeq.Store(10)

	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		versionBus:      bus,
		refreshDebounce: 10 * time.Millisecond,
		loadCatalogFn: func(ctx context.Context) ([]catalogindex.ItemRecord, uint64, bool, error) {
			loaderCalls.Add(1)
			ep := epochSeq.Add(1)
			return []catalogindex.ItemRecord{
				{ID: "movie-stay", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Arrival", Playable: true, CreatedAtUnix: 500},
			}, ep, false, nil
		},
	})
	defer func() { _ = rt.Close(context.Background()) }()

	// Seed initial catalog + tracked user state.
	rt.Rebuild([]catalogindex.ItemRecord{
		{ID: "movie-1", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Dune", Playable: true, CreatedAtUnix: 100},
		{ID: "movie-stay", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Arrival", Playable: true, CreatedAtUnix: 200},
	}, 10)
	rt.engine.SeedUser("user-1", []catalogindex.UserItemState{
		{ItemID: "movie-1", Played: true, LastPlayedUnix: 1000},
	})
	if !rt.engine.HasTrackedUser("user-1") {
		t.Fatal("expected user-1 to be tracked before invalidation")
	}

	// 1. user_data invalidation bumps VersionBus user stripe AND evicts tracked user from CQRS engine.
	beforeUserCommits := bus.Metrics().UserCommits
	rt.handleInvalidation(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  "remote-replica-1",
		Kind:    database.InvalidationKindUserData,
		UserID:  "user-1",
	})
	if bus.Metrics().UserCommits <= beforeUserCommits {
		t.Fatalf("expected VersionBus UserCommits to increase: before=%d after=%d", beforeUserCommits, bus.Metrics().UserCommits)
	}
	if rt.engine.HasTrackedUser("user-1") {
		t.Fatal("expected user-1 to be evicted from CQRS engine on user_data invalidation")
	}

	// 2. item_deleted bumps VersionBus item stripe AND immediately deletes item from engine.
	beforeItemCommits := bus.Metrics().ItemCommits
	rt.handleInvalidation(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  "remote-replica-1",
		Kind:    database.InvalidationKindItemDeleted,
		ItemIDs: []string{"movie-1"},
		Epoch:   11,
	})
	if bus.Metrics().ItemCommits <= beforeItemCommits {
		t.Fatalf("expected VersionBus ItemCommits to increase: before=%d after=%d", beforeItemCommits, bus.Metrics().ItemCommits)
	}
	if _, exists := rt.engine.GetItem("movie-1"); exists {
		t.Fatal("expected movie-1 to be immediately deleted from CQRS engine")
	}

	// Wait for the coalesced refresh triggered by item_deleted to finish.
	waitForCondition(t, 2*time.Second, func() bool {
		return loaderCalls.Load() >= 1
	}, "item_deleted coalesced refresh")

	// 3. Burst of catalog_epoch and full_resync messages coalesces into bounded refreshes
	// and advances VersionBus global catalog commits.
	beforeGlobalCat := bus.Metrics().GlobalCatalogCommits
	callsBeforeBurst := loaderCalls.Load()
	for i := 0; i < 15; i++ {
		rt.handleInvalidation(database.InvalidationMessage{
			Version: database.NotifyProtocolVersion,
			Origin:  "remote-replica-2",
			Kind:    database.InvalidationKindCatalogEpoch,
			Epoch:   uint64(20 + i),
		})
	}
	if bus.Metrics().GlobalCatalogCommits < beforeGlobalCat+15 {
		t.Fatalf("expected 15 GlobalCatalogCommits, before=%d after=%d", beforeGlobalCat, bus.Metrics().GlobalCatalogCommits)
	}

	waitForCondition(t, 2*time.Second, func() bool {
		return loaderCalls.Load() > callsBeforeBurst
	}, "catalog_epoch coalesced refresh")
	if delta := loaderCalls.Load() - callsBeforeBurst; delta > 4 {
		t.Fatalf("expected burst of 15 catalog_epoch events to coalesce, got %d refreshes", delta)
	}

	// 4. full_resync resets VersionBus and triggers refresh.
	catVerBefore, _ := bus.GlobalCatalogVersion()
	callsBeforeResync := loaderCalls.Load()
	rt.handleInvalidation(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  "remote-replica-2",
		Kind:    database.InvalidationKindFullResync,
	})
	catVerAfter, _ := bus.GlobalCatalogVersion()
	if catVerAfter <= catVerBefore {
		t.Fatalf("expected full_resync to advance VersionBus catalog version: before=%d after=%d", catVerBefore, catVerAfter)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return loaderCalls.Load() > callsBeforeResync
	}, "full_resync refresh")

	st := rt.Stats()
	if st.NotifyReceived != 18 {
		t.Fatalf("NotifyReceived = %d, want 18", st.NotifyReceived)
	}
}

func TestCQRSLocalPublishAndNotifierHooks(t *testing.T) {
	var mu sync.Mutex
	var published []database.InvalidationMessage

	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		disableDebounce: true,
		publishFn: func(ctx context.Context, msg database.InvalidationMessage) error {
			mu.Lock()
			published = append(published, msg)
			mu.Unlock()
			return nil
		},
	})
	defer func() { _ = rt.Close(context.Background()) }()

	rt.Rebuild([]catalogindex.ItemRecord{
		{ID: "m1", LibraryID: "lib-1", Type: "Movie", Name: "Interstellar", Playable: true},
	}, 42)
	rt.engine.SeedUser("user-a", []catalogindex.UserItemState{
		{ItemID: "m1", Played: true},
	})

	// Direct PublishCatalogChange + PublishUserDataChange.
	rt.PublishCatalogChange(context.Background())
	rt.PublishUserDataChange(context.Background(), "user-a")

	if rt.engine.HasTrackedUser("user-a") {
		t.Fatal("PublishUserDataChange must evict local user projection")
	}
	if got := rt.Stats().NotifyPublished; got != 2 {
		t.Fatalf("NotifyPublished = %d, want 2", got)
	}

	// Hook into libraryNotifier (alongside SetOnChange) and userDataNotifier (even with zero WS sockets).
	hub, err := events.New(events.Options{})
	if err != nil {
		t.Fatalf("events.New: %v", err)
	}
	defer func() { _ = hub.Close() }()

	libNotif := newLibraryNotifier(nil, hub)
	defer libNotif.Close()
	var otherCallbackFired atomic.Int32
	libNotif.SetOnChange(func() { otherCallbackFired.Add(1) })
	libNotif.AddOnChange(rt.enqueueLocalCatalogChange)

	userNotif := newUserDataNotifier(nil, hub)
	defer userNotif.Close()
	userNotif.AddOnChange(rt.enqueueLocalUserDataChange)

	rt.engine.SeedUser("user-b", []catalogindex.UserItemState{{ItemID: "m1", Favorite: true}})

	libNotif.Enqueue(library.CatalogNotification{
		Changes: []library.CatalogChange{{Kind: library.CatalogAdded, ItemID: "m2", LibraryID: "lib-1"}},
	})
	userNotif.Enqueue("user-b", "m1", false)

	if otherCallbackFired.Load() != 1 {
		t.Fatalf("existing SetOnChange callback fired %d times, want 1", otherCallbackFired.Load())
	}
	if rt.engine.HasTrackedUser("user-b") {
		t.Fatal("userDataNotifier hook must evict local user projection even with no open sockets")
	}

	waitForCondition(t, 2*time.Second, func() bool {
		return rt.Stats().NotifyPublished >= 4
	}, "async notifier publishes to complete")

	mu.Lock()
	defer mu.Unlock()
	if len(published) != 4 {
		t.Fatalf("published len = %d, want 4 (%+v)", len(published), published)
	}
	if published[0].Kind != database.InvalidationKindCatalogEpoch || published[0].Origin != rt.origin {
		t.Fatalf("unexpected msg[0]: %+v", published[0])
	}
	if published[1].Kind != database.InvalidationKindUserData || published[1].UserID != "user-a" {
		t.Fatalf("unexpected msg[1]: %+v", published[1])
	}
	if published[2].Kind != database.InvalidationKindCatalogEpoch || published[3].Kind != database.InvalidationKindUserData || published[3].UserID != "user-b" {
		t.Fatalf("unexpected hooked msgs: %+v %+v", published[2], published[3])
	}
}

func TestCQRSNativeCatalogSearchFastPathAndFallback(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	principal := testNativeCatalogPrincipal()

	seedRecords := []catalogindex.ItemRecord{
		{
			ID:            "movie-dune",
			LibraryID:     "lib-movies",
			ParentID:      "lib-movies",
			Type:          "Movie",
			Name:          "Dune",
			OriginalTitle: "Dune: Part One",
			PremiereYear:  2021,
			RunTimeTicks:  9300 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 1000,
		},
		{
			ID:            "movie-cjk",
			LibraryID:     "lib-movies",
			ParentID:      "lib-movies",
			Type:          "Movie",
			Name:          "流浪地球",
			OriginalTitle: "The Wandering Earth",
			PremiereYear:  2019,
			Playable:      true,
			CreatedAtUnix: 900,
		},
		{
			ID:            "movie-secret",
			LibraryID:     "lib-restricted",
			ParentID:      "lib-restricted",
			Type:          "Movie",
			Name:          "Dune Secret Director Cut",
			PremiereYear:  2024,
			Playable:      true,
			CreatedAtUnix: 1100,
		},
	}

	t.Run("CQRS ready serves search without hitting PG queryItems", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()
		srv.cqrs.Rebuild(seedRecords, 5)

		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				return []library.Library{{ID: "lib-movies", Name: "Movies", CollectionType: "movies"}}, nil
			},
			queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
				t.Fatal("queryItems must NOT be called when CQRS fast path handles search")
				return library.ItemResult{}, nil
			},
			imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
				return map[string][]library.Image{
					"movie-dune": {{ImageType: "Primary", Tag: "dune-p"}, {ImageType: "Backdrop", Tag: "dune-b"}},
				}, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=Dune&types=movie&limit=10&offset=0", nil),
			principal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeCatalogSearch(rec, req, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}

		var resp nativeCatalogSearchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal search response: %v", err)
		}
		if resp.Query != "Dune" || resp.TotalCount != 1 || len(resp.Items) != 1 {
			t.Fatalf("unexpected CQRS search response (must exclude unauthorized library): %+v", resp)
		}
		item := resp.Items[0]
		if item.ID != "movie-dune" || item.PrimaryImageTag != "dune-p" || item.BackdropImageTag != "dune-b" ||
			item.ProductionYear == nil || *item.ProductionYear != 2021 || item.RunTimeTicks != 9300*media.TicksPerSecond {
			t.Fatalf("unexpected CQRS item DTO: %+v", item)
		}
		st := srv.cqrsStatus()
		if st.Hits != 1 || st.Fallbacks != 0 {
			t.Fatalf("expected hits=1 fallbacks=0, got %+v", st)
		}

		// CJK search also hits CQRS fast path.
		reqCJK := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=%E6%B5%81%E6%B5%AA", nil),
			principal,
		)
		recCJK := httptest.NewRecorder()
		srv.handleNativeCatalogSearch(recCJK, reqCJK, deps)
		if recCJK.Code != http.StatusOK {
			t.Fatalf("CJK status = %d, want 200", recCJK.Code)
		}
		var respCJK nativeCatalogSearchResponse
		if err := json.Unmarshal(recCJK.Body.Bytes(), &respCJK); err != nil {
			t.Fatalf("unmarshal CJK response: %v", err)
		}
		if respCJK.TotalCount != 1 || len(respCJK.Items) != 1 || respCJK.Items[0].ID != "movie-cjk" {
			t.Fatalf("unexpected CJK search response: %+v", respCJK)
		}
		if got := srv.cqrsStatus().Hits; got != 2 {
			t.Fatalf("hits = %d, want 2", got)
		}
	})

	t.Run("CQRS not ready falls back cleanly to PG queryItems", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()

		var pgCalled bool
		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				t.Fatal("listUserLibraries should not be called when CQRS is not ready")
				return nil, nil
			},
			queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
				pgCalled = true
				return library.ItemResult{
					Items:            []library.Item{{ID: "movie-pg", Name: "Dune", Type: "Movie"}},
					TotalRecordCount: 1,
				}, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=Dune", nil),
			principal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeCatalogSearch(rec, req, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		if !pgCalled {
			t.Fatal("expected PG queryItems fallback when CQRS is not ready")
		}
		st := srv.cqrsStatus()
		if st.Hits != 0 || st.Fallbacks != 1 {
			t.Fatalf("expected hits=0 fallbacks=1, got %+v", st)
		}
	})

	t.Run("restricted content policy falls back to PG queryItems", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()
		srv.cqrs.Rebuild(seedRecords, 5)

		restrictedPrincipal := principal
		restrictedPrincipal.User.Policy = json.RawMessage(`{"MaxParentalRating":7}`)

		var pgCalled bool
		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				return []library.Library{{ID: "lib-movies", Name: "Movies"}}, nil
			},
			queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
				pgCalled = true
				return library.ItemResult{}, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=Dune", nil),
			restrictedPrincipal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeCatalogSearch(rec, req, deps)
		if rec.Code != http.StatusOK || !pgCalled {
			t.Fatalf("expected fallback to PG for parental-rated policy: status=%d pgCalled=%v", rec.Code, pgCalled)
		}
		if st := srv.cqrsStatus(); st.Hits != 0 || st.Fallbacks != 1 {
			t.Fatalf("expected hits=0 fallbacks=1, got %+v", st)
		}
	})

	t.Run("user with zero allowed libraries returns empty without leaking items", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()
		srv.cqrs.Rebuild(seedRecords, 5)

		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				return []library.Library{}, nil
			},
			queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
				t.Fatal("queryItems must not be called for empty allowed library set")
				return library.ItemResult{}, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=Dune", nil),
			principal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeCatalogSearch(rec, req, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		var resp nativeCatalogSearchResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if resp.TotalCount != 0 || len(resp.Items) != 0 {
			t.Fatalf("expected empty search results for user with zero libraries, got %+v", resp)
		}
	})
}

func TestCQRSNativeHomeLatestFastPathAndFallback(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	principal := testNativeCatalogPrincipal()

	records := []catalogindex.ItemRecord{
		{ID: "series-1", LibraryID: "lib-shows", ParentID: "lib-shows", Type: "Series", Name: "Severance", IsFolder: true, PremiereYear: 2025, CreatedAtUnix: 100},
		{ID: "season-1", LibraryID: "lib-shows", ParentID: "series-1", Type: "Season", Name: "Season 1", IsFolder: true, EpisodeNumber: 1, CreatedAtUnix: 110},
		{ID: "ep-101", LibraryID: "lib-shows", ParentID: "season-1", Type: "Episode", Name: "Ep 1", SeasonNumber: 1, EpisodeNumber: 1, Playable: true, CreatedAtUnix: 500},
		{ID: "ep-102", LibraryID: "lib-shows", ParentID: "season-1", Type: "Episode", Name: "Ep 2", SeasonNumber: 1, EpisodeNumber: 2, Playable: true, CreatedAtUnix: 600},
		{ID: "movie-1", LibraryID: "lib-movies", ParentID: "lib-movies", Type: "Movie", Name: "Blade Runner", Playable: true, CreatedAtUnix: 400},
		{ID: "movie-excluded", LibraryID: "lib-excluded", ParentID: "lib-excluded", Type: "Movie", Name: "Excluded Film", Playable: true, CreatedAtUnix: 700},
	}
	resolveCQRSTVParents(records)

	t.Run("CQRS serves Latest with series grouping and exclusions", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()
		srv.cqrs.Rebuild(records, 9)

		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				return []library.Library{
					{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
					{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
					{ID: "lib-excluded", Name: "Excluded", CollectionType: "movies"},
				}, nil
			},
			userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
				return identity.UserConfiguration{
					LatestItemsExcludes: []string{"lib-excluded"},
				}, nil
			},
			queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
				t.Fatal("queryLatest must NOT be called when CQRS handles Latest")
				return nil, nil
			},
			imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
				return map[string][]library.Image{
					"series-1": {{ImageType: "Primary", Tag: "s1-p"}},
					"movie-1":  {{ImageType: "Primary", Tag: "m1-p"}},
				}, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/home?resumeLimit=0&nextUpLimit=0&latestLimit=5", nil),
			principal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeHome(rec, req, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}

		var resp nativeHomeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal home: %v", err)
		}
		if len(resp.Latest) != 2 {
			t.Fatalf("latest len = %d, want 2 (%+v)", len(resp.Latest), resp.Latest)
		}
		if resp.Latest[0].ID != "series-1" || resp.Latest[0].PrimaryImageTag != "s1-p" ||
			resp.Latest[1].ID != "movie-1" || resp.Latest[1].PrimaryImageTag != "m1-p" {
			t.Fatalf("unexpected latest items: %+v", resp.Latest)
		}
		if st := srv.cqrsStatus(); st.Hits != 1 || st.Fallbacks != 0 {
			t.Fatalf("expected hits=1 fallbacks=0, got %+v", st)
		}
	})

	t.Run("HidePlayedInLatest falls back when user state is untracked, hits when tracked", func(t *testing.T) {
		srv := newNativePlaybackTestServer(t, baseTime)
		srv.cqrs = newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = srv.cqrs.Close(context.Background()) }()
		srv.cqrs.Rebuild(records, 9)

		var latestPGCalls int
		deps := nativeCatalogDeps{
			listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
				return []library.Library{
					{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
					{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
				}, nil
			},
			userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
				return identity.UserConfiguration{HidePlayedInLatest: true}, nil
			},
			queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
				latestPGCalls++
				return nil, nil
			},
		}

		req := withNativeCatalogPrincipal(
			httptest.NewRequest(http.MethodGet, "/api/v1/home?resumeLimit=0&nextUpLimit=0&latestLimit=5", nil),
			principal,
		)
		rec := httptest.NewRecorder()
		srv.handleNativeHome(rec, req, deps)
		if rec.Code != http.StatusOK || latestPGCalls != 1 {
			t.Fatalf("expected fallback when HidePlayedInLatest & untracked user: status=%d pgCalls=%d", rec.Code, latestPGCalls)
		}

		// Now seed user playback state (ep-101 played, ep-102 unplayed, movie-1 played).
		srv.cqrs.engine.SeedUser(principal.User.ID, []catalogindex.UserItemState{
			{ItemID: "ep-101", Played: true},
			{ItemID: "movie-1", Played: true},
		})
		rec2 := httptest.NewRecorder()
		srv.handleNativeHome(rec2, req, deps)
		if rec2.Code != http.StatusOK || latestPGCalls != 1 {
			t.Fatalf("expected CQRS hit when HidePlayedInLatest & user tracked: status=%d pgCalls=%d", rec2.Code, latestPGCalls)
		}
		var resp nativeHomeResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(resp.Latest) != 1 || resp.Latest[0].ID != "series-1" ||
			resp.Latest[0].UserData == nil || resp.Latest[0].UserData.UnplayedItemCount == nil ||
			*resp.Latest[0].UserData.UnplayedItemCount != 1 {
			t.Fatalf("expected series-1 with UnplayedItemCount=1 (movie-1 excluded as played), got %+v", resp.Latest)
		}
	})
}

func TestCQRSConcurrentReadsInvalidationAndCloseRace(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	bus := cachebus.NewVersionBus()
	var ep atomic.Uint64

	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		versionBus:      bus,
		refreshDebounce: 2 * time.Millisecond,
		loadCatalogFn: func(ctx context.Context) ([]catalogindex.ItemRecord, uint64, bool, error) {
			return []catalogindex.ItemRecord{
				{ID: "m-1", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Dune", Playable: true, CreatedAtUnix: 100},
				{ID: "m-2", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Arrival", Playable: true, CreatedAtUnix: 200},
			}, ep.Add(1), false, nil
		},
		publishFn: func(ctx context.Context, msg database.InvalidationMessage) error {
			return nil
		},
	})

	rt.Rebuild([]catalogindex.ItemRecord{
		{ID: "m-1", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Dune", Playable: true, CreatedAtUnix: 100},
		{ID: "m-2", LibraryID: "lib-1", ParentID: "lib-1", Type: "Movie", Name: "Arrival", Playable: true, CreatedAtUnix: 200},
	}, 1)

	srv := newNativePlaybackTestServer(t, baseTime)
	srv.cqrs = rt
	principal := testNativeCatalogPrincipal()
	deps := nativeCatalogDeps{
		listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			return []library.Library{{ID: "lib-1", Name: "Movies"}}, nil
		},
		queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			return library.ItemResult{}, nil
		},
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Concurrent readers.
	for r := 0; r < 6; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					req := withNativeCatalogPrincipal(
						httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=Dune", nil),
						principal,
					)
					rec := httptest.NewRecorder()
					srv.handleNativeCatalogSearch(rec, req, deps)
					_ = srv.cqrsStatus()
				}
			}
		}()
	}

	// Concurrent invalidators & local publishers.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				select {
				case <-stop:
					return
				default:
				}
				switch i % 4 {
				case 0:
					rt.handleInvalidation(database.InvalidationMessage{
						Version: database.NotifyProtocolVersion,
						Origin:  "peer",
						Kind:    database.InvalidationKindCatalogEpoch,
						Epoch:   uint64(i + 1),
					})
				case 1:
					rt.handleInvalidation(database.InvalidationMessage{
						Version: database.NotifyProtocolVersion,
						Origin:  "peer",
						Kind:    database.InvalidationKindItemDeleted,
						ItemIDs: []string{"m-2"},
					})
				case 2:
					rt.engine.SeedUser("u-race", []catalogindex.UserItemState{{ItemID: "m-1", Played: true}})
					rt.handleInvalidation(database.InvalidationMessage{
						Version: database.NotifyProtocolVersion,
						Origin:  "peer",
						Kind:    database.InvalidationKindUserData,
						UserID:  "u-race",
					})
				case 3:
					rt.enqueueLocalCatalogChange()
					rt.enqueueLocalUserDataChange("u-race")
				}
			}
		}(w)
	}

	time.Sleep(40 * time.Millisecond)
	close(stop)
	wg.Wait()

	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := rt.Close(closeCtx); err != nil {
		t.Fatalf("Close failed under concurrency: %v", err)
	}
}

func TestCQRSEnsureUserSeededSingleflightEvictionAndToggle(t *testing.T) {
	t.Run("10 concurrent goroutines coalesce into 1 seed call and re-seed after eviction", func(t *testing.T) {
		var seedCalls atomic.Int32
		releaseSeed := make(chan struct{})
		seedStarted := make(chan struct{}, 1)

		rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
			disableDebounce: true,
			userSeedFn: func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
				call := seedCalls.Add(1)
				if call == 1 {
					select {
					case seedStarted <- struct{}{}:
					default:
					}
					<-releaseSeed
				}
				return []catalogindex.UserItemState{
					{
						ItemID:                "movie-1",
						PlaybackPositionTicks: 600 * media.TicksPerSecond,
						PlayCount:             0,
						LastPlayedUnix:        1700000000,
						Favorite:              true,
					},
				}, nil
			},
		})
		defer func() { _ = rt.Close(context.Background()) }()

		rt.Rebuild([]catalogindex.ItemRecord{
			{
				ID:           "movie-1",
				LibraryID:    "lib-1",
				ParentID:     "lib-1",
				Type:         "Movie",
				Name:         "Dune",
				RunTimeTicks: 3600 * media.TicksPerSecond,
				Playable:     true,
			},
		}, 1)

		const workers = 10
		results := make([]bool, workers)
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				results[idx] = rt.EnsureUserSeeded(context.Background(), "user-sf")
			}(i)
		}

		<-seedStarted
		time.Sleep(15 * time.Millisecond)
		close(releaseSeed)
		wg.Wait()

		for i, ok := range results {
			if !ok {
				t.Fatalf("worker %d EnsureUserSeeded = false, want true", i)
			}
		}
		if got := seedCalls.Load(); got != 1 {
			t.Fatalf("userSeedFn called %d times for 10 concurrent goroutines, want 1", got)
		}
		if st := rt.Stats(); st.UserSeeds != 1 || st.TrackedUsers != 1 {
			t.Fatalf("unexpected stats after singleflight seed: %+v", st)
		}

		// Subsequent calls hit O(1) tracked fast path without invoking userSeedFn.
		if !rt.EnsureUserSeeded(context.Background(), "user-sf") {
			t.Fatal("expected already-seeded user to return true")
		}
		if got := seedCalls.Load(); got != 1 {
			t.Fatalf("userSeedFn called %d times after cached hit, want 1", got)
		}

		// User data invalidation evicts tracked state and auxiliary metadata.
		rt.handleInvalidation(database.InvalidationMessage{
			Version: database.NotifyProtocolVersion,
			Origin:  "remote-peer",
			Kind:    database.InvalidationKindUserData,
			UserID:  "user-sf",
		})
		if rt.engine.HasTrackedUser("user-sf") {
			t.Fatal("expected user-sf to be evicted after user_data invalidation")
		}
		if _, ok := rt.getUserItemMeta("user-sf", "movie-1"); ok {
			t.Fatal("expected auxiliary user metadata to be evicted")
		}

		// Next request lazily re-seeds.
		if !rt.EnsureUserSeeded(context.Background(), "user-sf") {
			t.Fatal("expected re-seed after eviction to succeed")
		}
		if got := seedCalls.Load(); got != 2 {
			t.Fatalf("userSeedFn called %d times after eviction re-seed, want 2", got)
		}
		if st := rt.Stats(); st.UserSeeds != 2 {
			t.Fatalf("UserSeeds = %d, want 2", st.UserSeeds)
		}
	})

	t.Run("eviction during in-flight seed prevents stale commit", func(t *testing.T) {
		inSeed := make(chan struct{})
		finishSeed := make(chan struct{})
		rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
			disableDebounce: true,
			userSeedFn: func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
				close(inSeed)
				<-finishSeed
				return []catalogindex.UserItemState{{ItemID: "movie-1", Played: true}}, nil
			},
		})
		defer func() { _ = rt.Close(context.Background()) }()
		rt.Rebuild([]catalogindex.ItemRecord{{ID: "movie-1", LibraryID: "lib-1", Type: "Movie", Name: "Dune", Playable: true}}, 1)

		done := make(chan bool, 1)
		go func() {
			done <- rt.EnsureUserSeeded(context.Background(), "user-race")
		}()
		<-inSeed
		rt.PublishUserDataChange(context.Background(), "user-race")
		close(finishSeed)

		if ok := <-done; ok {
			t.Fatal("expected EnsureUserSeeded to return false when invalidated mid-flight")
		}
		if rt.engine.HasTrackedUser("user-race") {
			t.Fatal("stale in-flight seed must not populate engine after concurrent eviction")
		}
	})

	t.Run("env toggle and runtime SetDisabled control Ready()", func(t *testing.T) {
		t.Setenv(cqrsEnvIndexEnabled, "false")
		rt := newCQRSRuntime(context.Background(), nil, nil, testDiscardLogger())
		defer func() { _ = rt.Close(context.Background()) }()
		rt.Rebuild([]catalogindex.ItemRecord{{ID: "m1", LibraryID: "lib-1", Type: "Movie", Name: "Dune", Playable: true}}, 1)
		if rt.Ready() || rt.Enabled() {
			t.Fatal("expected Ready() == false and Enabled() == false when GOBY_CQRS_INDEX=false")
		}

		rt.SetEnabled(true)
		if !rt.Ready() || !rt.Enabled() {
			t.Fatal("expected Ready() == true after SetEnabled(true)")
		}

		rt.SetDisabled(true)
		if rt.Ready() || rt.Enabled() {
			t.Fatal("expected Ready() == false after SetDisabled(true)")
		}
	})
}
