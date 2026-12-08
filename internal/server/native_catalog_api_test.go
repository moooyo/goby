package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/metadata"
)

func testNativeCatalogPrincipal() identity.Principal {
	return identity.Principal{
		SessionID: "sess-catalog-1",
		User: identity.User{
			ID:   "user-catalog-1",
			Name: "alice",
		},
	}
}

func withNativeCatalogPrincipal(req *http.Request, principal identity.Principal) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), principalKey, principal))
}

func TestNativePlaybackCapabilitiesIncludesHomeAndCatalogFlags(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)

	req := withNativeCatalogPrincipal(
		httptest.NewRequest(http.MethodGet, "/api/v1/playback/capabilities", nil),
		testNativeCatalogPrincipal(),
	)
	rec := httptest.NewRecorder()
	srv.nativePlaybackCapabilities(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	var got map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	expected := []string{
		"NativePlaybackV1",
		"DemuxedMultiAudioHLS",
		"NativeFMP4Remux",
		"SignedMediaTickets",
		"ClientPGSExternal",
		"ClientASSExternal",
		"SingleRTTPlaybackSession",
		"NativeHomeV1",
		"NativeCatalogSearchV1",
	}
	for _, flag := range expected {
		if !got[flag] {
			t.Errorf("capability %q = %v, want true", flag, got[flag])
		}
	}
}

func TestNativeCatalogAPIUnauthorizedRejection(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	handler := srv.Handler()

	paths := []string{
		"/api/v1/home",
		"/api/v1/catalog/search?q=dune",
		"/api/v1/catalog/items/movie-1",
	}
	for _, target := range paths {
		t.Run(target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, target, nil)
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("GET %s status = %d, want 401 (body=%q)", target, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestNativeCatalogValidationErrors(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	principal := testNativeCatalogPrincipal()
	deps := nativeCatalogDeps{}

	t.Run("home query bounds", func(t *testing.T) {
		cases := []struct {
			name string
			url  string
		}{
			{"negative resumeLimit", "/api/v1/home?resumeLimit=-1"},
			{"excessive resumeLimit", "/api/v1/home?resumeLimit=999"},
			{"non-integer resumeLimit", "/api/v1/home?resumeLimit=abc"},
			{"negative nextUpLimit", "/api/v1/home?nextUpLimit=-2"},
			{"excessive nextUpLimit", "/api/v1/home?nextUpLimit=51"},
			{"negative latestLimit", "/api/v1/home?latestLimit=-1"},
			{"excessive latestLimit", "/api/v1/home?latestLimit=51"},
			{"traversal parentId", "/api/v1/home?parentId=.."},
			{"slash parentId", "/api/v1/home?parentId=lib/1"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, tc.url, nil), principal)
				rec := httptest.NewRecorder()
				srv.handleNativeHome(rec, req, deps)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("%s: status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("search query validation", func(t *testing.T) {
		tooLong := strings.Repeat("a", 201)
		cases := []struct {
			name string
			url  string
		}{
			{"missing q", "/api/v1/catalog/search"},
			{"empty q", "/api/v1/catalog/search?q="},
			{"whitespace q", "/api/v1/catalog/search?q=%20%20%09"},
			{"q over 200 chars", "/api/v1/catalog/search?q=" + tooLong},
			{"duplicate q", "/api/v1/catalog/search?q=one&q=two"},
			{"unknown type", "/api/v1/catalog/search?q=dune&types=InvalidType"},
			{"empty type element", "/api/v1/catalog/search?q=dune&types=Movie,"},
			{"invalid parentId", "/api/v1/catalog/search?q=dune&parentId=.."},
			{"zero limit", "/api/v1/catalog/search?q=dune&limit=0"},
			{"negative limit", "/api/v1/catalog/search?q=dune&limit=-5"},
			{"limit over 100", "/api/v1/catalog/search?q=dune&limit=101"},
			{"non-integer limit", "/api/v1/catalog/search?q=dune&limit=many"},
			{"negative offset", "/api/v1/catalog/search?q=dune&offset=-1"},
			{"offset over 10000", "/api/v1/catalog/search?q=dune&offset=10001"},
			{"non-integer offset", "/api/v1/catalog/search?q=dune&offset=start"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, tc.url, nil), principal)
				rec := httptest.NewRecorder()
				srv.handleNativeCatalogSearch(rec, req, deps)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("%s: status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
				}
			})
		}
	})

	t.Run("item id validation", func(t *testing.T) {
		badIDs := []string{"", ".", "..", "movie/1", `movie\1`, "movie 1", strings.Repeat("x", 129)}
		for _, badID := range badIDs {
			t.Run("id="+badID, func(t *testing.T) {
				req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/catalog/items/placeholder", nil), principal)
				req.SetPathValue("itemId", badID)
				rec := httptest.NewRecorder()
				srv.handleNativeCatalogItem(rec, req, deps)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("itemId=%q: status = %d, want 400 (body=%q)", badID, rec.Code, rec.Body.String())
				}
			})
		}
	})
}

func TestNativeHomeHappyPathAndPreferences(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	srv.serverID = "goby-srv-42"
	principal := testNativeCatalogPrincipal()

	year2024 := 2024
	year2025 := 2025
	unplayedCount := 3

	var capturedResumeQuery library.Query
	var capturedNextUpQuery library.NextUpQuery
	var capturedLatestQuery library.Query
	var capturedLatestPrefs []library.LatestPreferences
	var capturedImageIDs []string

	deps := nativeCatalogDeps{
		listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			if subject.UserID != principal.User.ID {
				t.Fatalf("listUserLibraries subject.UserID = %q, want %q", subject.UserID, principal.User.ID)
			}
			return []library.Library{
				{ID: "lib-shows", Name: "TV Shows", CollectionType: "tvshows"},
				{ID: "lib-hidden", Name: "Hidden", CollectionType: "movies"},
				{ID: "lib-movies", Name: "Movies", CollectionType: "movies"},
				{ID: "lib-mixed", Name: "Mixed", CollectionType: "mixed"},
			}, nil
		},
		userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
			return identity.UserConfiguration{
				MyMediaExcludes:     []string{"lib-hidden"},
				OrderedViews:        []string{"lib-movies", "lib-shows"},
				HidePlayedInLatest:  true,
				LatestItemsExcludes: []string{"lib-mixed"},
			}, nil
		},
		queryResume: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			capturedResumeQuery = query
			return library.ItemResult{
				Items: []library.Item{
					{
						ID:   "movie-1",
						Name: "Blade Runner",
						Type: "Movie",
						Metadata: &metadata.Metadata{
							ProductionYear: &year2024,
						},
						Media: &media.Info{DurationTicks: 7200 * media.TicksPerSecond},
						UserData: &library.UserData{
							Played:                false,
							IsFavorite:            true,
							PlaybackPositionTicks: 1800 * media.TicksPerSecond,
						},
					},
				},
				TotalRecordCount: 1,
			}, nil
		},
		queryNextUp: func(ctx context.Context, query library.NextUpQuery) (library.ItemResult, error) {
			capturedNextUpQuery = query
			return library.ItemResult{
				Items: []library.Item{
					{
						ID:                "ep-102",
						Name:              "The Second Act",
						Type:              "Episode",
						Series:            &library.TVParentRef{ID: "series-1", Name: "Severance"},
						Season:            &library.TVParentRef{ID: "season-1", Name: "Season 1"},
						ParentIndexNumber: 1,
						IndexNumber:       2,
						Media:             &media.Info{DurationTicks: 3100 * media.TicksPerSecond},
						UserData:          &library.UserData{Played: false},
					},
				},
				TotalRecordCount: 1,
			}, nil
		},
		queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
			capturedLatestQuery = query
			capturedLatestPrefs = preferences
			if !group {
				t.Fatalf("expected queryLatest group=true")
			}
			return []library.LatestItem{
				{
					Item: library.Item{
						ID:   "series-1",
						Name: "Severance",
						Type: "Series",
						Metadata: &metadata.Metadata{
							ProductionYear: &year2025,
						},
						UserData: &library.UserData{
							UnplayedItemCount: &unplayedCount,
						},
					},
					ChildCount: 3,
				},
				{
					Item: library.Item{
						ID:   "movie-1",
						Name: "Blade Runner",
						Type: "Movie",
					},
				},
			}, nil
		},
		imagesForCollectionFolders: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			return map[string][]library.Image{
				"lib-movies": {{ImageType: "Primary", Tag: "view-movies-p"}},
			}, nil
		},
		imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			capturedImageIDs = append([]string(nil), ids...)
			return map[string][]library.Image{
				"movie-1": {
					{ImageType: "Primary", Tag: "m1-primary"},
					{ImageType: "Backdrop", Tag: "m1-backdrop"},
				},
				"ep-102": {
					{ImageType: "Primary", Tag: "ep-primary"},
				},
				"series-1": {
					{ImageType: "Primary", Tag: "s1-primary"},
					{ImageType: "Backdrop", Tag: "s1-backdrop"},
				},
			}, nil
		},
	}

	req := withNativeCatalogPrincipal(
		httptest.NewRequest(http.MethodGet, "/api/v1/home?resumeLimit=5&nextUpLimit=6&latestLimit=8", nil),
		principal,
	)
	rec := httptest.NewRecorder()
	srv.handleNativeHome(rec, req, deps)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	var resp nativeHomeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal home response: %v", err)
	}
	if resp.ServerID != "goby-srv-42" || resp.UserID != "user-catalog-1" {
		t.Fatalf("header mismatch: %+v", resp)
	}
	if len(resp.Views) != 3 {
		t.Fatalf("views len = %d, want 3 (%+v)", len(resp.Views), resp.Views)
	}
	if resp.Views[0].ID != "lib-movies" || resp.Views[0].PrimaryImageTag != "view-movies-p" ||
		resp.Views[1].ID != "lib-shows" || resp.Views[2].ID != "lib-mixed" || resp.Views[2].CollectionType != "" {
		t.Fatalf("unexpected views order/shape: %+v", resp.Views)
	}
	if capturedResumeQuery.Limit != 5 || capturedNextUpQuery.Limit != 6 || capturedLatestQuery.Limit != 8 {
		t.Fatalf("limits mismatch: resume=%d nextUp=%d latest=%d", capturedResumeQuery.Limit, capturedNextUpQuery.Limit, capturedLatestQuery.Limit)
	}
	if capturedLatestQuery.IsPlayed == nil || *capturedLatestQuery.IsPlayed {
		t.Fatalf("expected HidePlayedInLatest to set IsPlayed=false, got %v", capturedLatestQuery.IsPlayed)
	}
	if len(capturedLatestPrefs) != 1 || len(capturedLatestPrefs[0].ExcludedLibraryIDs) != 1 || capturedLatestPrefs[0].ExcludedLibraryIDs[0] != "lib-mixed" {
		t.Fatalf("unexpected latest preferences: %+v", capturedLatestPrefs)
	}
	// Deduplicated item IDs: movie-1 appears in both Resume and Latest.
	if len(capturedImageIDs) != 3 {
		t.Fatalf("expected 3 unique item IDs in image lookup, got %v", capturedImageIDs)
	}
	if len(resp.Resume) != 1 || resp.Resume[0].ID != "movie-1" || resp.Resume[0].PrimaryImageTag != "m1-primary" ||
		resp.Resume[0].BackdropImageTag != "m1-backdrop" || resp.Resume[0].ProductionYear == nil || *resp.Resume[0].ProductionYear != 2024 ||
		resp.Resume[0].UserData == nil || !resp.Resume[0].UserData.IsFavorite || resp.Resume[0].UserData.PlaybackPositionTicks != 1800*media.TicksPerSecond {
		t.Fatalf("unexpected resume item: %+v", resp.Resume)
	}
	if len(resp.NextUp) != 1 || resp.NextUp[0].SeriesID != "series-1" || resp.NextUp[0].SeriesName != "Severance" ||
		resp.NextUp[0].SeasonName != "Season 1" || resp.NextUp[0].ParentIndexNumber == nil || *resp.NextUp[0].ParentIndexNumber != 1 ||
		resp.NextUp[0].IndexNumber == nil || *resp.NextUp[0].IndexNumber != 2 {
		t.Fatalf("unexpected nextUp item: %+v", resp.NextUp)
	}
	if len(resp.Latest) != 2 || resp.Latest[0].UserData == nil || resp.Latest[0].UserData.UnplayedItemCount == nil || *resp.Latest[0].UserData.UnplayedItemCount != 3 {
		t.Fatalf("unexpected latest items: %+v", resp.Latest)
	}
}

func TestNativeHomeZeroSectionLimitsAndParentFilter(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	principal := testNativeCatalogPrincipal()

	var latestParent string
	var latestExcludes []string
	deps := nativeCatalogDeps{
		listUserLibraries: func(ctx context.Context, subject library.Subject) ([]library.Library, error) {
			return []library.Library{}, nil
		},
		userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
			return identity.UserConfiguration{LatestItemsExcludes: []string{"lib-other"}}, nil
		},
		queryResume: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			t.Fatal("queryResume must not be called when resumeLimit=0")
			return library.ItemResult{}, nil
		},
		queryNextUp: func(ctx context.Context, query library.NextUpQuery) (library.ItemResult, error) {
			t.Fatal("queryNextUp must not be called when nextUpLimit=0")
			return library.ItemResult{}, nil
		},
		queryLatest: func(ctx context.Context, query library.Query, group bool, preferences ...library.LatestPreferences) ([]library.LatestItem, error) {
			latestParent = query.ParentID
			if len(preferences) > 0 {
				latestExcludes = preferences[0].ExcludedLibraryIDs
			}
			return nil, nil
		},
	}

	req := withNativeCatalogPrincipal(
		httptest.NewRequest(http.MethodGet, "/api/v1/home?resumeLimit=0&nextUpLimit=0&latestLimit=4&parentId=lib-movies", nil),
		principal,
	)
	rec := httptest.NewRecorder()
	srv.handleNativeHome(rec, req, deps)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	if latestParent != "lib-movies" {
		t.Fatalf("latest ParentID = %q, want lib-movies", latestParent)
	}
	if len(latestExcludes) != 0 {
		t.Fatalf("expected LatestItemsExcludes omitted when parentId is specified, got %v", latestExcludes)
	}
	if strings.Contains(rec.Body.String(), ":null") {
		t.Fatalf("expected non-null empty arrays in JSON, got %s", rec.Body.String())
	}
}

func TestNativeCatalogSearchHappyPath(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	principal := testNativeCatalogPrincipal()

	year := 2021
	var capturedQuery library.Query
	deps := nativeCatalogDeps{
		userConfiguration: func(ctx context.Context, r *http.Request, userID string) (identity.UserConfiguration, error) {
			return identity.UserConfiguration{DisplayMissingEpisodes: true}, nil
		},
		queryItems: func(ctx context.Context, query library.Query) (library.ItemResult, error) {
			capturedQuery = query
			return library.ItemResult{
				Items: []library.Item{
					{
						ID:   "movie-dune",
						Name: "Dune",
						Type: "Movie",
						Metadata: &metadata.Metadata{
							ProductionYear: &year,
						},
						Media: &media.Info{DurationTicks: 9300 * media.TicksPerSecond},
						UserData: &library.UserData{
							Played: true,
						},
					},
				},
				TotalRecordCount: 42,
			}, nil
		},
		imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
			return map[string][]library.Image{
				"movie-dune": {{ImageType: "Primary", Tag: "dune-poster"}},
			}, nil
		},
	}

	req := withNativeCatalogPrincipal(
		httptest.NewRequest(http.MethodGet, "/api/v1/catalog/search?q=%20Dune%20&types=movie,series&parentId=lib-1&limit=10&offset=20", nil),
		principal,
	)
	rec := httptest.NewRecorder()
	srv.handleNativeCatalogSearch(rec, req, deps)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	if capturedQuery.UserID != principal.User.ID || capturedQuery.SearchTerm != "Dune" ||
		capturedQuery.ParentID != "lib-1" || capturedQuery.Limit != 10 || capturedQuery.StartIndex != 20 ||
		!capturedQuery.Recursive || !capturedQuery.DisplayMissingEpisodes {
		t.Fatalf("unexpected library query: %+v", capturedQuery)
	}
	if len(capturedQuery.IncludeItemTypes) != 2 || capturedQuery.IncludeItemTypes[0] != "Movie" || capturedQuery.IncludeItemTypes[1] != "Series" {
		t.Fatalf("unexpected IncludeItemTypes: %v", capturedQuery.IncludeItemTypes)
	}

	var resp nativeCatalogSearchResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal search response: %v", err)
	}
	if resp.Query != "Dune" || resp.TotalCount != 42 || resp.Limit != 10 || resp.Offset != 20 {
		t.Fatalf("unexpected search metadata: %+v", resp)
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != "movie-dune" || resp.Items[0].PrimaryImageTag != "dune-poster" ||
		resp.Items[0].UserData == nil || !resp.Items[0].UserData.Played {
		t.Fatalf("unexpected search items: %+v", resp.Items)
	}
}

func TestNativeCatalogItemDetailAndAuthErrorMapping(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := newNativePlaybackTestServer(t, baseTime)
	principal := testNativeCatalogPrincipal()

	year := 2023
	rating := 8.4
	premiere := time.Date(2023, 7, 21, 0, 0, 0, 0, time.UTC)

	t.Run("happy path detail", func(t *testing.T) {
		deps := nativeCatalogDeps{
			getItemDetail: func(ctx context.Context, actor identity.Principal, subject library.Subject, itemID string, projection library.QueryProjection) (library.Item, *library.ItemCapabilities, error) {
				if actor.SessionID != principal.SessionID || subject.UserID != principal.User.ID || itemID != "movie-opp" {
					t.Fatalf("unexpected getItemDetail args: actor=%+v subject=%+v itemID=%q", actor, subject, itemID)
				}
				return library.Item{
					ID:        "movie-opp",
					ParentID:  "lib-movies",
					LibraryID: "lib-movies",
					Name:      "Oppenheimer",
					Type:      "Movie",
					Path:      "/secret/internal/path/oppenheimer.mkv",
					Overview:  "Historical biographical drama.",
					CanPlay:   true,
					Metadata: &metadata.Metadata{
						OriginalTitle:   "Oppenheimer",
						ProductionYear:  &year,
						PremiereDate:    &premiere,
						OfficialRating:  "R",
						CommunityRating: &rating,
						Genres:          []string{"Drama", "History"},
					},
					UserData: &library.UserData{
						Played:                false,
						IsFavorite:            true,
						PlaybackPositionTicks: 600 * media.TicksPerSecond,
					},
					Media: &media.Info{
						Container:     "matroska,webm",
						DurationTicks: 10800 * media.TicksPerSecond,
						Bitrate:       22_000_000,
						Size:          30_000_000_000,
						Streams: []media.Stream{
							{Index: 0, CodecType: "video", Codec: "hevc", Width: 3840, Height: 2160, VideoRangeKnown: true, VideoRange: "HDR10"},
							{Index: 1, CodecType: "audio", Codec: "dts", Channels: 6},
							{Index: 2, CodecType: "audio", Codec: "ac3", Channels: 6},
							{Index: 3, CodecType: "subtitle", Codec: "subrip"},
						},
					},
				}, nil, nil
			},
			imagesForItems: func(ctx context.Context, subject library.Subject, ids []string) (map[string][]library.Image, error) {
				return map[string][]library.Image{
					"movie-opp": {
						{ImageType: "Primary", Tag: "opp-p"},
						{ImageType: "Backdrop", Tag: "opp-b1"},
						{ImageType: "Backdrop", Tag: "opp-b2"},
						{ImageType: "Logo", Tag: "opp-logo"},
					},
				}, nil
			},
		}

		req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/catalog/items/movie-opp", nil), principal)
		req.SetPathValue("itemId", "movie-opp")
		rec := httptest.NewRecorder()
		srv.handleNativeCatalogItem(rec, req, deps)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "/secret/internal/path") {
			t.Fatalf("item detail response leaked server filesystem path: %s", rec.Body.String())
		}

		var dto nativeCatalogItemDetailDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("unmarshal item detail: %v", err)
		}
		if dto.ID != "movie-opp" || dto.Overview != "Historical biographical drama." ||
			dto.OfficialRating != "R" || dto.ProductionYear == nil || *dto.ProductionYear != 2023 ||
			len(dto.Genres) != 2 || dto.Genres[0] != "Drama" || dto.Genres[1] != "History" {
			t.Fatalf("unexpected item metadata: %+v", dto)
		}
		if dto.Media == nil || dto.Media.Container != "mkv" || dto.Media.VideoCodec != "hevc" ||
			dto.Media.Width != 3840 || dto.Media.Height != 2160 || dto.Media.VideoRange != "HDR10" ||
			dto.Media.AudioCodec != "dts" || dto.Media.AudioChannels != 6 ||
			dto.Media.AudioStreamCount != 2 || dto.Media.SubtitleStreamCount != 1 {
			t.Fatalf("unexpected media summary: %+v", dto.Media)
		}
		if dto.PrimaryImageTag != "opp-p" || dto.BackdropImageTag != "opp-b1" ||
			len(dto.Artwork.BackdropTags) != 2 || dto.Artwork.LogoTag != "opp-logo" {
			t.Fatalf("unexpected artwork DTO: %+v", dto.Artwork)
		}
		if dto.UserData == nil || !dto.UserData.IsFavorite || dto.UserData.PlaybackPositionTicks != 600*media.TicksPerSecond {
			t.Fatalf("unexpected userData DTO: %+v", dto.UserData)
		}
	})

	t.Run("error mapping 404 403 503", func(t *testing.T) {
		cases := []struct {
			name       string
			err        error
			wantStatus int
		}{
			{"not found", library.ErrNotFound, http.StatusNotFound},
			{"forbidden", library.ErrForbidden, http.StatusForbidden},
			{"unavailable", library.ErrUnavailable, http.StatusServiceUnavailable},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				deps := nativeCatalogDeps{
					getItemDetail: func(ctx context.Context, actor identity.Principal, subject library.Subject, itemID string, projection library.QueryProjection) (library.Item, *library.ItemCapabilities, error) {
						return library.Item{}, nil, tc.err
					},
				}
				req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/catalog/items/movie-missing", nil), principal)
				req.SetPathValue("itemId", "movie-missing")
				rec := httptest.NewRecorder()
				srv.handleNativeCatalogItem(rec, req, deps)
				if rec.Code != tc.wantStatus {
					t.Fatalf("%s: status = %d, want %d (body=%q)", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
				}
			})
		}
	})

	t.Run("nil library store fails closed with 503", func(t *testing.T) {
		req := withNativeCatalogPrincipal(httptest.NewRequest(http.MethodGet, "/api/v1/catalog/items/movie-1", nil), principal)
		req.SetPathValue("itemId", "movie-1")
		rec := httptest.NewRecorder()
		srv.nativeCatalogItem(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil library status = %d, want 503 (body=%q)", rec.Code, rec.Body.String())
		}
	})
}
