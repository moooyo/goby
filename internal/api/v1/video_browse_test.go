package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17CrossLibraryVideoBrowse(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	env.catRepo.longTailFn = func(access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
		return env.catRepo.PGRepository.QueryLongTail(ctx, access, filter)
	}
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed browse: %v", err)
		}
	}
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, release_year, max_video_height, has_hdr, has_hlg, has_dolby_vision, genres, parental_rating, tags) VALUES
		(501, 1, 'movie', 'First', 'Alice First', 2025, 2160, TRUE, FALSE, TRUE, '{alice genre,drama}', 8, '{}'),
		(502, 2, 'series', 'Second', 'Alice Second', 2025, 0, FALSE, FALSE, FALSE, '{drama}', 8, '{}'),
		(503, 2, 'episode', 'Episode', 'Episode', 2024, 2160, TRUE, TRUE, FALSE, '{}', 8, '{}'),
		(504, 2, 'series', 'Child is Hidden', 'Child is Hidden', 2025, 0, FALSE, FALSE, FALSE, '{drama}', 8, '{}'),
		(505, 2, 'episode', 'Hidden Episode', 'Hidden Episode', 2025, 2160, TRUE, TRUE, TRUE, '{}', 18, '{blocked}'),
		(506, 3, 'movie', 'Private', 'Private', 2025, 2160, TRUE, TRUE, TRUE, '{alice private}', 8, '{}'),
		(507, 1, 'movie', 'Hidden Age', 'Hidden Age', 2025, 2160, TRUE, TRUE, TRUE, '{alice age}', 18, '{}'),
		(508, 1, 'movie', 'Different Year', 'Different Year', 2026, 2160, FALSE, FALSE, FALSE, '{drama}', 8, '{}')`)
	seed(`INSERT INTO catalog_orderings (item_id, scheme, series_id, parent_id, group_num, item_num) VALUES (503, 'aired', 502, 502, 1, 1), (505, 'aired', 504, 504, 1, 1)`)
	seed(`INSERT INTO entities (id, kind, name, norm_name) VALUES (9001, 'person', 'Alice Visible', 'alice visible'), (9002, 'person', 'Alice Private', 'alice private'), (9003, 'studio', 'Alice Studio', 'alice studio')`)
	seed(`INSERT INTO item_entities (item_id, entity_id, role) VALUES (501, 9001, 'actor'), (502, 9001, 'actor'), (506, 9002, 'actor'), (501, 9003, '')`)
	rating := int16(12)
	user, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "video-viewer", Password: "video-test-pass", Role: identity.RoleUser,
		AllowedLibraries: []int64{1, 2}, MaxParentalRating: &rating, BlockedTags: []string{"Blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	seed(`INSERT INTO user_item_state (user_id, item_id, favorite, watched) SELECT $1, id, true, id = 501 FROM unnest(ARRAY[501,502,503,506,507]::bigint[]) AS id`, user.ID)
	login := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "video-viewer", "password": "video-test-pass", "client_name": "Native browse",
	})
	var response apiv1.LoginResponse
	if login.Code != http.StatusOK || json.Unmarshal(login.Body.Bytes(), &response) != nil || response.AccessToken == "" {
		t.Fatalf("login status=%d body=%s", login.Code, login.Body.String())
	}
	token := response.AccessToken
	read := func(query string) (apiv1.CatalogBrowseResponse, []int64) {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodGet, "/api/v1/browse?"+query, token, nil)
		var page apiv1.CatalogBrowseResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Items == nil {
			t.Fatalf("browse %q status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		ids := make([]int64, 0, len(page.Items))
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		return page, ids
	}
	if p, ids := read("favorite=true&limit=1&offset=1"); p.Total != 2 || !slices.Equal(ids, []int64{502}) || p.KindCounts == nil || p.KindCounts.Movie != 1 || p.KindCounts.Series != 1 {
		t.Fatalf("favorites page=%+v ids=%v", p, ids)
	}
	if p, ids := read("favorite=true&kind=movie"); p.Total != 1 || !slices.Equal(ids, []int64{501}) || p.KindCounts == nil || p.KindCounts.Series != 1 {
		t.Fatalf("movie favorites page=%+v ids=%v", p, ids)
	}
	if p, ids := read("year=2025&min_height=2160"); p.Total != 2 || !slices.Equal(ids, []int64{501, 502}) {
		t.Fatalf("year and quality page=%+v ids=%v", p, ids)
	}
	if p, ids := read("year=2025&kind=series&min_height=2160"); p.Total != 1 || !slices.Equal(ids, []int64{502}) {
		t.Fatalf("series quality page=%+v ids=%v", p, ids)
	}
	if p, ids := read("video_range=hdr"); p.Total != 2 || !slices.Equal(ids, []int64{501, 502}) {
		t.Fatalf("hdr video_range page=%+v ids=%v", p, ids)
	}
	if p, ids := read("video_range=hlg"); p.Total != 1 || !slices.Equal(ids, []int64{502}) {
		t.Fatalf("hlg video_range page=%+v ids=%v", p, ids)
	}
	if p, ids := read("video_range=DV"); p.Total != 1 || !slices.Equal(ids, []int64{501}) {
		t.Fatalf("dv video_range page=%+v ids=%v", p, ids)
	}
	if p, ids := read("person_id=" + strconv.Itoa(9001)); p.Total != 2 || !slices.Equal(ids, []int64{501, 502}) {
		t.Fatalf("person works page=%+v ids=%v", p, ids)
	}
	if p, _ := read("person_id=9003"); p.Total != 0 {
		t.Fatalf("studio accepted as person: %+v", p)
	}
	rec := doJSON(t, env.mux, http.MethodGet, "/api/v1/search/suggestions?q=Alice", token, nil)
	var hints apiv1.CatalogSuggestionsResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &hints) != nil || !slices.Equal(hints.Suggestions, []catalog.CatalogSuggestion{
		{Kind: "genre", Name: "alice genre"}, {Kind: "person", Name: "Alice Visible", PersonID: 9001},
	}) {
		t.Fatalf("metadata hints status=%d body=%s", rec.Code, rec.Body.String())
	}
	if p, ids := read("kind=movie&watched=true"); p.Total != 1 || !slices.Equal(ids, []int64{501}) {
		t.Fatalf("watched movies page=%+v ids=%v", p, ids)
	}
	if p, ids := read("kind=movie&watched=false"); p.Total != 2 || !slices.Equal(ids, []int64{101, 508}) {
		t.Fatalf("unwatched movies page=%+v ids=%v", p, ids)
	}
	for _, route := range []string{"/api/v1/browse?library_id=3", "/api/v1/browse?kind=episode", "/api/v1/browse?min_height=-1", "/api/v1/browse?video_range=foo", "/api/v1/browse?watched=maybe"} {
		if rec := doJSON(t, env.mux, http.MethodGet, route, token, nil); rec.Code != http.StatusForbidden && rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid or forbidden %s status=%d", route, rec.Code)
		}
	}
}
