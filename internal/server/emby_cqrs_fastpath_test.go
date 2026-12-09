package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/catalogindex"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

func testEmbyCQRSSeedCatalog() []catalogindex.ItemRecord {
	records := []catalogindex.ItemRecord{
		{
			ID:            "movie-dune",
			LibraryID:     "lib-movies",
			ParentID:      "lib-movies",
			Type:          "Movie",
			Name:          "Dune",
			SortName:      "dune",
			OriginalTitle: "Dune: Part One",
			PremiereYear:  2021,
			RunTimeTicks:  9300 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 1000,
		},
		{
			ID:            "movie-arrival",
			LibraryID:     "lib-movies",
			ParentID:      "lib-movies",
			Type:          "Movie",
			Name:          "Arrival",
			SortName:      "arrival",
			PremiereYear:  2016,
			RunTimeTicks:  6960 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 2000,
		},
		{
			ID:            "movie-short",
			LibraryID:     "lib-movies",
			ParentID:      "lib-movies",
			Type:          "Movie",
			Name:          "Short Clip",
			SortName:      "short clip",
			RunTimeTicks:  60 * media.TicksPerSecond, // < 120s minimum resume duration
			Playable:      true,
			CreatedAtUnix: 1500,
		},
		{
			ID:            "movie-secret",
			LibraryID:     "lib-restricted",
			ParentID:      "lib-restricted",
			Type:          "Movie",
			Name:          "Dune Secret Cut",
			SortName:      "dune secret cut",
			PremiereYear:  2024,
			RunTimeTicks:  7200 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 3000,
		},
		{
			ID:            "series-sev",
			LibraryID:     "lib-shows",
			ParentID:      "lib-shows",
			Type:          "Series",
			Name:          "Severance",
			SortName:      "severance",
			IsFolder:      true,
			PremiereYear:  2022,
			CreatedAtUnix: 500,
		},
		{
			ID:            "season-sev-1",
			LibraryID:     "lib-shows",
			ParentID:      "series-sev",
			Type:          "Season",
			Name:          "Season 1",
			SortName:      "season 1",
			IsFolder:      true,
			EpisodeNumber: 1,
			CreatedAtUnix: 510,
		},
		{
			ID:            "ep-sev-101",
			LibraryID:     "lib-shows",
			ParentID:      "season-sev-1",
			Type:          "Episode",
			Name:          "Good News About Hell",
			SortName:      "001 - good news about hell",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			RunTimeTicks:  3400 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 2100,
		},
		{
			ID:            "ep-sev-102",
			LibraryID:     "lib-shows",
			ParentID:      "season-sev-1",
			Type:          "Episode",
			Name:          "Half Loop",
			SortName:      "002 - half loop",
			SeasonNumber:  1,
			EpisodeNumber: 2,
			RunTimeTicks:  3300 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 2200,
		},
		{
			ID:            "ep-sev-103",
			LibraryID:     "lib-shows",
			ParentID:      "season-sev-1",
			Type:          "Episode",
			Name:          "In Perpetuity",
			SortName:      "003 - in perpetuity",
			SeasonNumber:  1,
			EpisodeNumber: 3,
			RunTimeTicks:  3360 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 2300,
		},
		{
			ID:            "series-hidden",
			LibraryID:     "lib-restricted",
			ParentID:      "lib-restricted",
			Type:          "Series",
			Name:          "Secret Show",
			SortName:      "secret show",
			IsFolder:      true,
			CreatedAtUnix: 520,
		},
		{
			ID:            "ep-hidden-101",
			LibraryID:     "lib-restricted",
			ParentID:      "series-hidden",
			Type:          "Episode",
			Name:          "Hidden Pilot",
			SortName:      "001",
			SeasonNumber:  1,
			EpisodeNumber: 1,
			RunTimeTicks:  3000 * media.TicksPerSecond,
			Playable:      true,
			CreatedAtUnix: 2900,
		},
	}
	resolveCQRSTVParents(records)
	return records
}

func newTestEmbyCQRSServer(
	t *testing.T,
	userSeedFn func(context.Context, string) ([]catalogindex.UserItemState, error),
	allowedLibs []library.Library,
	imageCalls *atomic.Int32,
) *Server {
	t.Helper()
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	srv.serverID = "srv-cqrs-test"
	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		disableDebounce: true,
		userSeedFn:      userSeedFn,
		listLibrariesFn: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			return allowedLibs, nil
		},
		imagesForItemsFn: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			if imageCalls != nil {
				imageCalls.Add(1)
			}
			out := make(map[string][]library.Image, len(ids))
			for _, id := range ids {
				out[id] = []library.Image{
					{ImageType: "Primary", ImageIndex: 0, Tag: "tag-" + id, Width: 1000, Height: 1500},
				}
			}
			return out, nil
		},
	})
	t.Cleanup(func() { _ = rt.Close(context.Background()) })
	rt.Rebuild(testEmbyCQRSSeedCatalog(), 12)
	srv.cqrs = rt
	return srv
}

func withEmbyPrincipal(req *http.Request, principal identity.Principal) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), principalKey, principal))
}

func TestEmbyCQRSSearchHintsFastPathPolicyAndFallback(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	allowed := []library.Library{
		{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
		{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
	}

	var imageBatches atomic.Int32
	srv := newTestEmbyCQRSServer(t, nil, allowed, &imageBatches)

	// 1. Ordinary Search/Hints hits CQRS fast path, enforces library ACL, and returns exact Emby JSON shape.
	req := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Search/Hints?SearchTerm=Dune&Limit=10", nil),
		principal,
	)
	rec := httptest.NewRecorder()
	srv.embySearchHints(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal Search/Hints: %v", err)
	}
	if int(payload["TotalRecordCount"].(float64)) != 1 {
		t.Fatalf("TotalRecordCount = %v, want 1 (must exclude lib-restricted)", payload["TotalRecordCount"])
	}
	hints := payload["SearchHints"].([]any)
	if len(hints) != 1 {
		t.Fatalf("SearchHints len = %d, want 1", len(hints))
	}
	hint := hints[0].(map[string]any)
	if hint["Id"] != "movie-dune" || hint["ItemId"] != "movie-dune" || hint["Name"] != "Dune" ||
		hint["MatchedTerm"] != "Dune" || hint["Type"] != "Movie" ||
		int(hint["ProductionYear"].(float64)) != 2021 ||
		hint["PrimaryImageTag"] != "tag-movie-dune" {
		t.Fatalf("unexpected SearchHint DTO: %#v", hint)
	}
	if imageBatches.Load() != 1 {
		t.Fatalf("image batches = %d, want 1", imageBatches.Load())
	}
	if st := srv.cqrsStatus(); st.Hits != 1 || st.Fallbacks != 0 {
		t.Fatalf("unexpected stats: %+v", st)
	}

	// 2. Parental rating policy falls back cleanly (tryEmbySearchHintsCQRS returns false and increments fallbacks).
	restricted := principal
	restricted.User.Policy = json.RawMessage(`{"MaxParentalRating":7}`)
	reqRestricted := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Search/Hints?SearchTerm=Dune", nil),
		restricted,
	)
	qRestricted, err := parseSearchHintsQuery(reqRestricted.URL.Query())
	if err != nil {
		t.Fatalf("parseSearchHintsQuery: %v", err)
	}
	if srv.tryEmbySearchHintsCQRS(httptest.NewRecorder(), reqRestricted, restricted.User.ID, qRestricted) {
		t.Fatal("expected fallback for MaxParentalRating policy")
	}

	// 3. BlockedTags policy falls back cleanly.
	blocked := principal
	blocked.User.Policy = json.RawMessage(`{"BlockedTags":["nsfw"]}`)
	reqBlocked := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Search/Hints?SearchTerm=Dune", nil),
		blocked,
	)
	if srv.tryEmbySearchHintsCQRS(httptest.NewRecorder(), reqBlocked, blocked.User.ID, qRestricted) {
		t.Fatal("expected fallback for BlockedTags policy")
	}

	// 4. Explicit entity search (IncludePeople=true) falls back cleanly.
	reqPeople := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Search/Hints?SearchTerm=Dune&IncludePeople=true", nil),
		principal,
	)
	qPeople, _ := parseSearchHintsQuery(reqPeople.URL.Query())
	if srv.tryEmbySearchHintsCQRS(httptest.NewRecorder(), reqPeople, principal.User.ID, qPeople) {
		t.Fatal("expected fallback for IncludePeople=true")
	}

	// 5. Disabled CQRS falls back cleanly.
	srv.cqrs.SetDisabled(true)
	if srv.tryEmbySearchHintsCQRS(httptest.NewRecorder(), req, principal.User.ID, qRestricted) {
		t.Fatal("expected fallback when CQRS is disabled")
	}
	if st := srv.cqrsStatus(); st.Fallbacks != 4 {
		t.Fatalf("Fallbacks = %d, want 4", st.Fallbacks)
	}
}

func TestEmbyCQRSItemsSearchFastPathAndFallback(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	allowed := []library.Library{
		{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
		{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
	}

	var seedCalls atomic.Int32
	srv := newTestEmbyCQRSServer(t, func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
		seedCalls.Add(1)
		return []catalogindex.UserItemState{
			{ItemID: "movie-dune", Played: true, Favorite: true, PlayCount: 2, LastPlayedUnix: 1700000100},
		}, nil
	}, allowed, nil)

	// 1. Recursive SearchTerm query hits CQRS with ProductionYear, RunTimeTicks, ImageTags, and hydrated UserData.
	uid := principal.User.ID
	req := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items?SearchTerm=Dune&Recursive=true&Fields=ProductionYear,PrimaryImageAspectRatio", nil),
		principal,
	)
	req.SetPathValue("UserId", uid)
	rec := httptest.NewRecorder()
	srv.embyItems(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal Items: %v", err)
	}
	if int(payload["TotalRecordCount"].(float64)) != 1 {
		t.Fatalf("TotalRecordCount = %v, want 1", payload["TotalRecordCount"])
	}
	items := payload["Items"].([]any)
	item := items[0].(map[string]any)
	if item["Id"] != "movie-dune" || item["Name"] != "Dune" || int(item["ProductionYear"].(float64)) != 2021 ||
		int64(item["RunTimeTicks"].(float64)) != 9300*media.TicksPerSecond {
		t.Fatalf("unexpected item DTO: %#v", item)
	}
	ud := item["UserData"].(map[string]any)
	if ud["Played"] != true || ud["IsFavorite"] != true || int(ud["PlayCount"].(float64)) != 2 {
		t.Fatalf("unexpected UserData: %#v", ud)
	}
	imgTags := item["ImageTags"].(map[string]any)
	if imgTags["Primary"] != "tag-movie-dune" {
		t.Fatalf("unexpected ImageTags: %#v", imgTags)
	}
	if seedCalls.Load() != 1 {
		t.Fatalf("seedCalls = %d, want 1", seedCalls.Load())
	}

	// 2. Unsupported Fields (Overview, MediaSources) fall back cleanly.
	reqOverview := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items?SearchTerm=Dune&Recursive=true&Fields=Overview,MediaSources", nil),
		principal,
	)
	qOverview, ok := readItemQuery(httptest.NewRecorder(), reqOverview, uid)
	if !ok {
		t.Fatal("readItemQuery failed")
	}
	if srv.tryEmbyItemsSearchCQRS(httptest.NewRecorder(), reqOverview, qOverview, false, false) {
		t.Fatal("expected fallback when Fields=Overview,MediaSources")
	}

	// 3. Custom SortBy=DateCreated falls back cleanly.
	reqSort := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items?SearchTerm=Dune&Recursive=true&SortBy=DateCreated", nil),
		principal,
	)
	qSort, _ := readItemQuery(httptest.NewRecorder(), reqSort, uid)
	if srv.tryEmbyItemsSearchCQRS(httptest.NewRecorder(), reqSort, qSort, false, false) {
		t.Fatal("expected fallback for SortBy=DateCreated")
	}

	// 4. Non-search Items request does NOT record a CQRS fallback.
	beforeFB := srv.cqrsStatus().Fallbacks
	reqBrowse := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items?Recursive=true", nil),
		principal,
	)
	qBrowse, _ := readItemQuery(httptest.NewRecorder(), reqBrowse, uid)
	if srv.tryEmbyItemsSearchCQRS(httptest.NewRecorder(), reqBrowse, qBrowse, false, false) {
		t.Fatal("non-search Items must not be handled by search fast path")
	}
	if srv.cqrsStatus().Fallbacks != beforeFB {
		t.Fatalf("non-search Items must not increment CQRS fallbacks: before=%d after=%d", beforeFB, srv.cqrsStatus().Fallbacks)
	}
}

func TestEmbyCQRSLatestFastPathAndFallback(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	uid := principal.User.ID
	allowed := []library.Library{
		{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
		{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
	}

	var seedCalls atomic.Int32
	srv := newTestEmbyCQRSServer(t, func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
		seedCalls.Add(1)
		return []catalogindex.UserItemState{
			{ItemID: "ep-sev-101", Played: true, LastPlayedUnix: 1700000100},
			{ItemID: "movie-arrival", Played: true, LastPlayedUnix: 1700000200},
		}, nil
	}, allowed, nil)

	// 1. Latest with IsPlayed=false lazily seeds user, excludes played items, groups Series with UnplayedItemCount & ChildCount.
	req := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items/Latest?IsPlayed=false&Limit=5", nil),
		principal,
	)
	req.SetPathValue("UserId", uid)
	rec := httptest.NewRecorder()
	srv.embyLatest(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var items []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
		t.Fatalf("unmarshal Latest: %v", err)
	}
	// Expected order (newest unplayed first): series-sev (ep-sev-103 created 2300, 2 unplayed eps), movie-short (1500), movie-dune (1000).
	// movie-arrival (played) and movie-secret (unauthorized lib) must be excluded.
	if len(items) != 3 {
		t.Fatalf("Latest len = %d, want 3 (%#v)", len(items), items)
	}
	if items[0]["Id"] != "series-sev" || items[1]["Id"] != "movie-short" || items[2]["Id"] != "movie-dune" {
		t.Fatalf("unexpected Latest IDs: %v, %v, %v", items[0]["Id"], items[1]["Id"], items[2]["Id"])
	}
	if int(items[0]["ChildCount"].(float64)) != 2 {
		t.Fatalf("series ChildCount = %v, want 2", items[0]["ChildCount"])
	}
	ud := items[0]["UserData"].(map[string]any)
	if int(ud["UnplayedItemCount"].(float64)) != 2 {
		t.Fatalf("series UnplayedItemCount = %v, want 2", ud["UnplayedItemCount"])
	}
	if seedCalls.Load() != 1 {
		t.Fatalf("seedCalls = %d, want 1", seedCalls.Load())
	}

	// 2. Fallback when parental policy is active or CQRS is not ready.
	restricted := principal
	restricted.User.Policy = json.RawMessage(`{"MaxParentalRating":5}`)
	reqRestr := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items/Latest?Limit=5", nil),
		restricted,
	)
	qRestr, _ := readItemQuery(httptest.NewRecorder(), reqRestr, uid)
	if srv.tryEmbyLatestCQRS(httptest.NewRecorder(), reqRestr, qRestr, true, library.LatestPreferences{}, false) {
		t.Fatal("expected fallback for MaxParentalRating policy")
	}
}

func TestEmbyCQRSNextUpFastPathAndFallback(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	uid := principal.User.ID
	allowed := []library.Library{
		{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
		{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
	}

	var seedCalls atomic.Int32
	srv := newTestEmbyCQRSServer(t, func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
		seedCalls.Add(1)
		return []catalogindex.UserItemState{
			{ItemID: "ep-sev-101", Played: true, LastPlayedUnix: 1700001000},
			{ItemID: "ep-hidden-101", Played: false, PlaybackPositionTicks: 500 * media.TicksPerSecond, LastPlayedUnix: 1700002000},
		}, nil
	}, allowed, nil)

	// 1. Shows/NextUp lazily hydrates user and returns ep-sev-102 (never leaks lib-restricted ep-hidden-101).
	req := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Shows/NextUp?UserId="+uid+"&Limit=10", nil),
		principal,
	)
	rec := httptest.NewRecorder()
	srv.nextUpItems(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal NextUp: %v", err)
	}
	if int(payload["TotalRecordCount"].(float64)) != 1 {
		t.Fatalf("TotalRecordCount = %v, want 1", payload["TotalRecordCount"])
	}
	items := payload["Items"].([]any)
	ep := items[0].(map[string]any)
	if ep["Id"] != "ep-sev-102" || ep["Name"] != "Half Loop" ||
		ep["SeriesId"] != "series-sev" || ep["SeriesName"] != "Severance" ||
		ep["SeasonId"] != "season-sev-1" || ep["SeasonName"] != "Season 1" ||
		int(ep["ParentIndexNumber"].(float64)) != 1 || int(ep["IndexNumber"].(float64)) != 2 {
		t.Fatalf("unexpected NextUp episode DTO: %#v", ep)
	}
	if seedCalls.Load() != 1 {
		t.Fatalf("seedCalls = %d, want 1", seedCalls.Load())
	}

	// 2. Custom SeriesId or NextUpDateCutoff falls back cleanly.
	reqSeries := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Shows/NextUp?UserId="+uid+"&SeriesId=series-sev", nil),
		principal,
	)
	qSeries, _ := readItemQuery(httptest.NewRecorder(), reqSeries, uid)
	if srv.tryEmbyNextUpCQRS(httptest.NewRecorder(), reqSeries, uid, qSeries) {
		t.Fatal("expected fallback when SeriesId is supplied")
	}

	reqCutoff := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Shows/NextUp?UserId="+uid+"&NextUpDateCutoff=2026-01-01T00:00:00Z", nil),
		principal,
	)
	qCutoff, _ := readItemQuery(httptest.NewRecorder(), reqCutoff, uid)
	if srv.tryEmbyNextUpCQRS(httptest.NewRecorder(), reqCutoff, uid, qCutoff) {
		t.Fatal("expected fallback when NextUpDateCutoff is supplied")
	}

	// 3. Custom series display orders (DVD/Absolute) fall back cleanly.
	srv.cqrs.hasCustomDisplayOrders.Store(true)
	qPlain, _ := readItemQuery(httptest.NewRecorder(), req, uid)
	if srv.tryEmbyNextUpCQRS(httptest.NewRecorder(), req, uid, qPlain) {
		t.Fatal("expected fallback when custom series display orders exist")
	}
}

func TestEmbyCQRSResumeFastPathAndFallback(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	uid := principal.User.ID
	allowed := []library.Library{
		{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
		{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
	}

	srv := newTestEmbyCQRSServer(t, func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
		return []catalogindex.UserItemState{
			// Eligible (10% of 9300s) - older
			{ItemID: "movie-dune", PlaybackPositionTicks: 930 * media.TicksPerSecond, LastPlayedUnix: 1700001000, Favorite: true},
			// Eligible (30% of 3300s) - newer
			{ItemID: "ep-sev-102", PlaybackPositionTicks: 990 * media.TicksPerSecond, LastPlayedUnix: 1700002000},
			// Ineligible (< 120s runtime)
			{ItemID: "movie-short", PlaybackPositionTicks: 30 * media.TicksPerSecond, LastPlayedUnix: 1700003000},
			// Ineligible (>= 90% watched)
			{ItemID: "movie-arrival", PlaybackPositionTicks: 6500 * media.TicksPerSecond, LastPlayedUnix: 1700004000},
			// Unauthorized library
			{ItemID: "movie-secret", PlaybackPositionTicks: 1000 * media.TicksPerSecond, LastPlayedUnix: 1700005000},
		}, nil
	}, allowed, nil)

	req := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items/Resume?MediaTypes=Video&Limit=10", nil),
		principal,
	)
	req.SetPathValue("UserId", uid)
	rec := httptest.NewRecorder()
	srv.resumeItems(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal Resume: %v", err)
	}
	if int(payload["TotalRecordCount"].(float64)) != 2 {
		t.Fatalf("TotalRecordCount = %v, want 2 (body=%q)", payload["TotalRecordCount"], rec.Body.String())
	}
	items := payload["Items"].([]any)
	first := items[0].(map[string]any)
	second := items[1].(map[string]any)
	if first["Id"] != "ep-sev-102" || second["Id"] != "movie-dune" {
		t.Fatalf("unexpected Resume order: %v, %v", first["Id"], second["Id"])
	}
	udFirst := first["UserData"].(map[string]any)
	if int64(udFirst["PlaybackPositionTicks"].(float64)) != 990*media.TicksPerSecond {
		t.Fatalf("unexpected first UserData: %#v", udFirst)
	}
	udSecond := second["UserData"].(map[string]any)
	if udSecond["IsFavorite"] != true || int64(udSecond["PlaybackPositionTicks"].(float64)) != 930*media.TicksPerSecond {
		t.Fatalf("unexpected second UserData: %#v", udSecond)
	}

	// Limit=0 returns empty Items slice with exact TotalRecordCount.
	reqZero := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items/Resume?Limit=0", nil),
		principal,
	)
	reqZero.SetPathValue("UserId", uid)
	recZero := httptest.NewRecorder()
	srv.resumeItems(recZero, reqZero)
	if recZero.Code != http.StatusOK {
		t.Fatalf("Limit=0 status = %d, want 200", recZero.Code)
	}
	var zeroPayload map[string]any
	_ = json.Unmarshal(recZero.Body.Bytes(), &zeroPayload)
	if int(zeroPayload["TotalRecordCount"].(float64)) != 2 || len(zeroPayload["Items"].([]any)) != 0 {
		t.Fatalf("unexpected Limit=0 Resume response: %#v", zeroPayload)
	}

	// Unsupported Fields fallback.
	reqOv := withEmbyPrincipal(
		httptest.NewRequest(http.MethodGet, "/emby/Users/"+uid+"/Items/Resume?Fields=Overview", nil),
		principal,
	)
	qOv, _ := readItemQuery(httptest.NewRecorder(), reqOv, uid)
	if srv.tryEmbyResumeCQRS(httptest.NewRecorder(), reqOv, uid, qOv, false) {
		t.Fatal("expected fallback when Fields=Overview")
	}
}

func TestNativeHomeAllThreeSectionsCQRSWithSingleUserSeedAndImageBatch(t *testing.T) {
	principal := testNativeCatalogPrincipal()
	var seedCalls atomic.Int32
	var itemImageBatches atomic.Int32

	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	srv.serverID = "srv-home-test"
	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		disableDebounce: true,
		userSeedFn: func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
			seedCalls.Add(1)
			return []catalogindex.UserItemState{
				{ItemID: "movie-dune", PlaybackPositionTicks: 1000 * media.TicksPerSecond, LastPlayedUnix: 1700001000},
				{ItemID: "ep-sev-101", Played: true, LastPlayedUnix: 1700002000},
			}, nil
		},
	})
	defer func() { _ = rt.Close(context.Background()) }()
	rt.Rebuild(testEmbyCQRSSeedCatalog(), 15)
	srv.cqrs = rt

	deps := nativeCatalogDeps{
		listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			return []library.Library{
				{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
				{ID: "lib-shows", Name: "Shows", CollectionType: "tvshows"},
			}, nil
		},
		userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
			return identity.UserConfiguration{HidePlayedInLatest: true}, nil
		},
		queryResume: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			t.Fatal("queryResume must NOT be called when CQRS handles /api/v1/home")
			return library.ItemResult{}, nil
		},
		queryNextUp: func(ctx context.Context, query library.NextUpQuery) (library.ItemResult, error) {
			t.Fatal("queryNextUp must NOT be called when CQRS handles /api/v1/home")
			return library.ItemResult{}, nil
		},
		queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
			t.Fatal("queryLatest must NOT be called when CQRS handles /api/v1/home")
			return nil, nil
		},
		imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			itemImageBatches.Add(1)
			out := make(map[string][]library.Image, len(ids))
			for _, id := range ids {
				out[id] = []library.Image{{ImageType: "Primary", Tag: "p-" + id}}
			}
			return out, nil
		},
	}

	req := withNativeCatalogPrincipal(
		httptest.NewRequest(http.MethodGet, "/api/v1/home?resumeLimit=5&nextUpLimit=5&latestLimit=5", nil),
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
	if len(resp.Resume) != 1 || resp.Resume[0].ID != "movie-dune" || resp.Resume[0].PrimaryImageTag != "p-movie-dune" {
		t.Fatalf("unexpected Resume section: %+v", resp.Resume)
	}
	if len(resp.NextUp) != 1 || resp.NextUp[0].ID != "ep-sev-102" || resp.NextUp[0].SeriesName != "Severance" || resp.NextUp[0].PrimaryImageTag != "p-ep-sev-102" {
		t.Fatalf("unexpected NextUp section: %+v", resp.NextUp)
	}
	if len(resp.Latest) == 0 || resp.Latest[0].ID != "series-sev" || resp.Latest[0].PrimaryImageTag != "p-series-sev" {
		t.Fatalf("unexpected Latest section: %+v", resp.Latest)
	}
	if seedCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 lazy user seed across all 3 home sections, got %d", seedCalls.Load())
	}
	if itemImageBatches.Load() != 1 {
		t.Fatalf("expected 1 shared batched image lookup across Resume+NextUp+Latest, got %d", itemImageBatches.Load())
	}
	st := srv.cqrsStatus()
	if st.Hits != 3 || st.Fallbacks != 0 || st.UserSeeds != 1 {
		t.Fatalf("expected hits=3 fallbacks=0 userSeeds=1, got %+v", st)
	}
}

func TestObservabilityOpenMetricsIncludesCQRSCounters(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	srv.version = "test-cqrs"
	srv.streamSlots = make(chan struct{}, 4)
	srv.subtitleSlots = make(chan struct{}, 2)

	rt := newCQRSRuntimeWithOptions(context.Background(), nil, nil, testDiscardLogger(), cqrsRuntimeOptions{
		disableDebounce: true,
		publishFn: func(ctx context.Context, msg database.InvalidationMessage) error {
			return nil
		},
		userSeedFn: func(ctx context.Context, userID string) ([]catalogindex.UserItemState, error) {
			return []catalogindex.UserItemState{{ItemID: "movie-dune", Played: true}}, nil
		},
	})
	defer func() { _ = rt.Close(context.Background()) }()
	rt.Rebuild(testEmbyCQRSSeedCatalog(), 3)
	if !rt.EnsureUserSeeded(context.Background(), "user-1") {
		t.Fatal("EnsureUserSeeded failed")
	}
	rt.recordHit()
	rt.recordHit()
	rt.recordFallback()
	rt.PublishCatalogChange(context.Background())
	rt.handleInvalidation(database.InvalidationMessage{
		Version: database.NotifyProtocolVersion,
		Origin:  "peer-2",
		Kind:    database.InvalidationKindCatalogEpoch,
		Epoch:   4,
	})
	srv.cqrs = rt

	out := srv.renderOpenMetrics()
	wantLines := []string{
		"goby_cqrs_index_ready 1",
		"goby_cqrs_index_items 11",
		"goby_cqrs_index_tracked_users 1",
		"goby_cqrs_hits_total 2",
		"goby_cqrs_fallbacks_total 1",
		"goby_cqrs_user_seeds_total 1",
		"goby_cqrs_notify_received_total 1",
		"goby_cqrs_notify_published_total 1",
	}
	for _, want := range wantLines {
		if !strings.Contains(out, want) {
			t.Errorf("OpenMetrics output missing %q\nfull CQRS tail:\n%s", want, out[max(0, len(out)-1500):])
		}
	}
}
