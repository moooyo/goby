package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17PinyinBrowse(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	env.catRepo.longTailFn = func(access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
		return env.catRepo.PGRepository.QueryLongTail(ctx, access, filter)
	}
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed pinyin: %v", err)
		}
	}
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, release_year, parental_rating, tags) VALUES
		(501, 1, 'movie', '9 Signals', 'signal', 2025, 6, '{}'),
		(502, 1, 'movie', '白日梦想家 2', 'different sort key', 2025, 6, '{}'),
		(503, 1, 'movie', '白日梦想家 10', 'different sort key', 2025, 6, '{}'),
		(504, 1, 'movie', '白日梦想家 10', 'another sort key', 2025, 6, '{}'),
		(505, 1, 'movie', '葬送的芙莉莲', 'different sort key', 2025, 6, '{}'),
		(506, 1, 'movie', 'Dark', 'dark', 2025, 18, '{}'),
		(507, 1, 'movie', 'Hidden', 'hidden', 2025, 6, '{blocked}'),
		(508, 3, 'movie', 'Independent', 'independent', 2025, 6, '{}'),
		(509, 1, 'movie', '上海', 'shanghai', 2024, 6, '{}'),
		(510, 1, 'movie', 'Atlas', 'atlas', 2025, 6, '{}'),
		(511, 1, 'movie', '阿凡达', 'another sort key', 2025, 6, '{}'),
		(512, 1, 'episode', 'Water', 'water', 2025, 6, '{}')`)
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, release_year, parental_rating)
		SELECT 10000 + n, 1, 'movie', 'Cat ' || n, 'cat ' || n, 2025, 6
		FROM generate_series(1, 5200) AS n`)
	rating := int16(12)
	user, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "pinyin-viewer", Password: "pinyin-test-pass", Role: identity.RoleUser,
		AllowedLibraries: []int64{1}, MaxParentalRating: &rating, BlockedTags: []string{"Blocked"}})
	if err != nil {
		t.Fatal(err)
	}
	seed(`INSERT INTO user_item_state (user_id, item_id, favorite) VALUES ($1, 502, true), ($1, 506, true)`, user.ID)
	login := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "pinyin-viewer", "password": "pinyin-test-pass", "client_name": "Native pinyin",
	})
	var response apiv1.LoginResponse
	if login.Code != http.StatusOK || json.Unmarshal(login.Body.Bytes(), &response) != nil || response.AccessToken == "" {
		t.Fatalf("login status=%d body=%s", login.Code, login.Body.String())
	}
	read := func(query string) (apiv1.ItemPageResponse, []int64) {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodGet, "/api/v1/libraries/1/items?pinyin=true&kind=movie&year=2025&"+query, response.AccessToken, nil)
		var page apiv1.ItemPageResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &page) != nil || page.Items == nil {
			t.Fatalf("browse %q status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		ids := make([]int64, 0, len(page.Items))
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		return page, ids
	}
	wantLetters := []string{"#", "A", "B", "C", "Z"}
	if p, ids := read("limit=3"); p.Total != 5207 || !slices.Equal(p.Letters, wantLetters) || !slices.Equal(ids, []int64{501, 511, 510}) {
		t.Fatalf("page total=%d letters=%v ids=%v", p.Total, p.Letters, ids)
	}
	p, ids := read("start_letter=B&limit=2")
	if !slices.Equal(ids, []int64{502, 503}) || p.NextCursor == "" || !slices.Equal(p.Letters, wantLetters) {
		t.Fatalf("seek page=%+v ids=%v", p, ids)
	}
	if next, ids := read("start_letter=B&skip_total=true&limit=2&cursor=" + url.QueryEscape(p.NextCursor)); next.Total != -1 || len(next.Letters) != 0 || !slices.Equal(ids, []int64{504, 10001}) {
		t.Fatalf("cursor page=%+v ids=%v", next, ids)
	}
	if p, ids := read("start_letter=Z&limit=2"); p.Total != 1 || !slices.Equal(ids, []int64{505}) {
		t.Fatalf("seek beyond old 5000-row limit page=%+v ids=%v", p, ids)
	}
	if p, ids := read("favorite=true&limit=2"); !slices.Equal(p.Letters, []string{"B"}) || !slices.Equal(ids, []int64{502}) {
		t.Fatalf("favorite scoped letters and page=%+v ids=%v", p, ids)
	}
	if p, ids := read("desc=true&start_letter=B&limit=2"); !slices.Equal(p.Letters, wantLetters) || !slices.Equal(ids, []int64{504, 503}) {
		t.Fatalf("descending seek page=%+v ids=%v", p, ids)
	}
	if p, _ := read("sort_by=added_at&limit=2"); !slices.Equal(p.Letters, wantLetters) {
		t.Fatalf("letter availability on another sort=%v", p.Letters)
	}
	seed(`UPDATE catalog_items SET title = 'York' WHERE id = 505`)
	if p, ids := read("start_letter=Y&limit=2"); !slices.Equal(p.Letters, []string{"#", "A", "B", "C", "Y"}) || !slices.Equal(ids, []int64{505}) {
		t.Fatalf("updated title index page=%+v ids=%v", p, ids)
	}
	for _, test := range []struct {
		path string
		code int
	}{
		{"/api/v1/libraries/1/items?pinyin=true&start_letter=木", http.StatusBadRequest},
		{"/api/v1/libraries/1/items?pinyin=true&start_letter=B&sort_by=added_at", http.StatusBadRequest},
		{"/api/v1/libraries/3/items?pinyin=true", http.StatusForbidden},
	} {
		if rec := doJSON(t, env.mux, http.MethodGet, test.path, response.AccessToken, nil); rec.Code != test.code {
			t.Fatalf("GET %s status=%d want %d", test.path, rec.Code, test.code)
		}
	}
}
