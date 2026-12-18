package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17NativeGenreCardsAndBrowse(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	env.catRepo.longTailFn = func(access catalog.UserAccess, filter catalog.LongTailFilter) ([]catalog.ItemSummary, int, error) {
		return env.catRepo.PGRepository.QueryLongTail(ctx, access, filter)
	}
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed genres: %v", err)
		}
	}
	seed(`UPDATE catalog_items SET genres = '{drama,sci-fi}' WHERE id = 101`)
	seed(`UPDATE catalog_items SET genres = '{drama,sci-fi}' WHERE id = 200`)
	seed(`UPDATE catalog_items SET genres = '{drama,episode-only}' WHERE id = 202`)
	seed(`UPDATE catalog_items SET genres = '{drama,private-only}' WHERE id = 301`)
	seed(`INSERT INTO libraries (id, name, kind, storage_uri, deleted_at) VALUES (9, 'Removed', 'mixed', '/removed', now())`)
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, genres, parental_rating, tags, artwork, deleted_at) VALUES
		(501, 1, 'movie', 'High Rating', 'AAA', '{drama,age-only}', 18, '{}', jsonb_build_object('backdrop', $1::text), NULL),
		(502, 2, 'series', 'Blocked Tag', 'AAB', '{drama,tag-only}', 8, '{explicit}', jsonb_build_object('backdrop', $1::text), NULL),
		(503, 1, 'movie', 'Removed Item', 'AAC', '{drama,removed-only}', 4, '{}', '{}', now()),
		(504, 9, 'movie', 'Removed Library', 'AAD', '{drama,stale-library}', 4, '{}', '{}', NULL),
		(505, 2, 'series', 'Science Documentary', 'Science Documentary', '{documentary,科幻}', NULL, '{}', jsonb_build_object('poster', $2::text), NULL),
		(506, 1, 'track', 'Genre Music', 'Genre Music', '{drama,music-only}', NULL, '{}', '{}', NULL),
		(507, 1, 'movie', 'Other Genre', 'Other Genre', '{adventure,comedy,crime,family,history,western}', NULL, '{}', '{}', NULL)`, env.secretPosterKey, env.posterBlobKey)

	rating := int16(12)
	if _, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "genre-viewer", Password: "genre-test-pass", Role: identity.RoleUser,
		AllowedLibraries: []int64{1, 2, 9}, MaxParentalRating: &rating, BlockedTags: []string{"Explicit"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "genre-empty", Password: "genre-test-pass", Role: identity.RoleUser,
	}); err != nil {
		t.Fatal(err)
	}
	login := func(username string) string {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"username": username, "password": "genre-test-pass", "client_name": "Native genre cards",
		})
		var response apiv1.LoginResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.AccessToken == "" {
			t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
		}
		return response.AccessToken
	}
	token := login("genre-viewer")
	for _, path := range []string{"/api/v1/genres", "/api/v1/genres/items?genre=drama"} {
		if rec := doJSON(t, env.mux, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status=%d", path, rec.Code)
		}
	}
	getCards := func(bearer string) []apiv1.GenreCard {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodGet, "/api/v1/genres", bearer, nil)
		var response apiv1.GenreCardsResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Genres == nil {
			t.Fatalf("genre cards status=%d body=%s", rec.Code, rec.Body.String())
		}
		return response.Genres
	}
	cards := getCards(token)
	wantNames := []string{"drama", "sci-fi", "adventure", "comedy", "crime", "documentary", "family", "history"}
	var names []string
	for _, card := range cards {
		names = append(names, card.Name)
		wantCount := 1
		if card.Name == "drama" || card.Name == "sci-fi" {
			wantCount = 2
		}
		if card.Count != wantCount {
			t.Fatalf("genre %q count=%d, want %d", card.Name, card.Count, wantCount)
		}
	}
	if !slices.Equal(names, wantNames) {
		t.Fatalf("top genres=%v, want %v", names, wantNames)
	}
	if !strings.HasPrefix(cards[0].BackdropURL, "/media/v1/images/"+env.backdropBlobKey+"?w=1920&q=85&ticket=b1.") ||
		!strings.HasPrefix(cards[5].PosterURL, "/media/v1/images/"+env.posterBlobKey+"?w=480&q=85&ticket=b1.") || cards[5].BackdropURL != "" {
		t.Fatalf("unexpected signed or fallback artwork: drama=%+v documentary=%+v", cards[0], cards[5])
	}

	browse := func(bearer, name, pagination string, total, offset, limit int, wantIDs ...int64) {
		t.Helper()
		path := "/api/v1/genres/items?genre=" + url.QueryEscape(name) + pagination
		rec := doJSON(t, env.mux, http.MethodGet, path, bearer, nil)
		var response apiv1.ItemPageResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Items == nil {
			t.Fatalf("browse %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		var ids []int64
		for _, item := range response.Items {
			ids = append(ids, item.ID)
		}
		if !slices.Equal(ids, wantIDs) || response.Total != total || response.Offset != offset || response.Limit != limit {
			t.Fatalf("browse %s ids=%v total=%d offset=%d limit=%d", path, ids, response.Total, response.Offset, response.Limit)
		}
	}
	browse(token, "  DrAmA  ", "", 2, 0, 40, 101, 200)
	browse(token, "drama", "&offset=1&limit=1", 2, 1, 1, 200)
	browse(token, "drama", "&offset=5&limit=1", 2, 5, 1)
	browse(token, "drama", "&offset=-1&limit=101", 2, 0, 100, 101, 200)
	browse(token, "sci", "", 0, 0, 40)
	browse(token, "科幻", "", 1, 0, 40, 505)
	for _, path := range []string{
		"/api/v1/genres/items", "/api/v1/genres/items?genre=", "/api/v1/genres/items?genre=drama&genre=sci-fi",
		"/api/v1/genres/items?genre=%00", "/api/v1/genres/items?genre=%ff", "/api/v1/genres/items?genre=drama&limit=invalid",
		"/api/v1/genres/items?genre=drama&offset=invalid",
	} {
		if rec := doJSON(t, env.mux, http.MethodGet, path, token, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	noLibraries := login("genre-empty")
	if got := getCards(noLibraries); len(got) != 0 {
		t.Fatalf("no library grant leaked genre cards: %v", got)
	}
	browse(noLibraries, "drama", "", 0, 0, 40)
}
