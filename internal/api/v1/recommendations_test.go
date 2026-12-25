package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17NativeItemRecommendations(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatalf("seed recommendations: %v", err)
		}
	}
	seed(`UPDATE catalog_items SET genres = '{aurora,beacon}', canonical_key = 'movie:source' WHERE id = 101`)
	seed(`INSERT INTO libraries (id, name, kind, storage_uri, deleted_at) VALUES (9, 'Removed', 'mixed', '/removed', now())`)
	seed(`INSERT INTO catalog_items (id, library_id, kind, canonical_key, title, sort_title, genres, parental_rating, tags, artwork, deleted_at) VALUES
		(501, 2, 'series', 'series:shared', 'Shared Genre and Person', 'A', '{aurora}', 8, '{}', jsonb_build_object('poster', $1::text), NULL),
		(502, 1, 'movie', 'movie:multiple', 'Two Genres', 'B', '{aurora,beacon}', 8, '{}', '{}', NULL),
		(503, 1, 'movie', NULL, 'Person Only', 'C', '{}', 8, '{}', '{}', NULL),
		(504, 1, 'movie', 'movie:single', 'One Genre', 'D', '{aurora}', 8, '{}', '{}', NULL),
		(505, 2, 'movie', 'movie:source', 'Another Copy of Source', 'E', '{aurora,beacon}', 8, '{}', '{}', NULL),
		(506, 1, 'movie', NULL, 'Unrelated', 'F', '{other}', 8, '{}', '{}', NULL),
		(507, 1, 'movie', NULL, 'Blocked Age', 'G', '{aurora,beacon}', 18, '{}', '{}', NULL),
		(508, 1, 'movie', NULL, 'Blocked Tag', 'H', '{aurora,beacon}', 8, '{explicit}', '{}', NULL),
		(509, 3, 'movie', NULL, 'Hidden Library', 'I', '{aurora,beacon}', 8, '{}', '{}', NULL),
		(510, 9, 'movie', NULL, 'Removed Library', 'J', '{aurora,beacon}', 8, '{}', '{}', NULL),
		(511, 1, 'movie', NULL, 'Removed Item', 'K', '{aurora,beacon}', 8, '{}', '{}', now()),
		(512, 2, 'episode', NULL, 'Child', 'L', '{aurora,beacon}', 8, '{}', '{}', NULL),
		(513, 2, 'movie', 'movie:single', 'Duplicate Result', 'M', '{aurora}', 8, '{}', '{}', NULL),
		(514, 1, 'movie', NULL, 'Shared Studio Only', 'N', '{}', 8, '{}', '{}', NULL)`, env.posterBlobKey)
	seed(`INSERT INTO entities (id, kind, name, norm_name) VALUES (9001, 'person', 'Known Actor', 'known actor'), (9002, 'studio', 'Shared Studio', 'shared studio')`)
	seed(`INSERT INTO item_entities (item_id, entity_id, role) VALUES
		(101, 9001, 'actor'), (101, 9001, 'director'), (501, 9001, 'actor'), (503, 9001, 'actor'),
		(101, 9002, ''), (514, 9002, ''), (508, 9001, 'actor')`)

	rating := int16(12)
	if _, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "related-viewer", Password: "related-test-pass", Role: identity.RoleUser,
		AllowedLibraries: []int64{1, 2, 9}, MaxParentalRating: &rating, BlockedTags: []string{"Explicit"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
		"username": "related-viewer", "password": "related-test-pass", "client_name": "Native recommendation shelf",
	})
	var login apiv1.LoginResponse
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &login) != nil || login.AccessToken == "" {
		t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
	}
	token := login.AccessToken
	path := "/api/v1/items/101/recommendations"
	if unauthorized := doJSON(t, env.mux, http.MethodGet, path, "", nil); unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d", unauthorized.Code)
	}
	read := func(path string) apiv1.ItemListResponse {
		t.Helper()
		r := doJSON(t, env.mux, http.MethodGet, path, token, nil)
		var result apiv1.ItemListResponse
		if r.Code != http.StatusOK || json.Unmarshal(r.Body.Bytes(), &result) != nil || result.Items == nil || result.Total != len(result.Items) {
			t.Fatalf("recommendations %s status=%d body=%s", path, r.Code, r.Body.String())
		}
		return result
	}
	result := read(path)
	var ids []int64
	for _, item := range result.Items {
		ids = append(ids, item.ID)
	}
	if !slices.Equal(ids, []int64{501, 502, 503, 504}) {
		t.Fatalf("unexpected recommendation order or visibility: %v", ids)
	}
	if !strings.HasPrefix(result.Items[0].PosterURL, "/media/v1/images/"+env.posterBlobKey+"?") {
		t.Fatalf("missing signed recommendation artwork: %q", result.Items[0].PosterURL)
	}
	for _, source := range []string{"507", "508", "509", "510", "511", "99999"} {
		r := doJSON(t, env.mux, http.MethodGet, "/api/v1/items/"+source+"/recommendations", token, nil)
		if r.Code != http.StatusNotFound {
			t.Fatalf("unavailable source %s status=%d body=%s", source, r.Code, r.Body.String())
		}
	}
	for _, source := range []string{"506", "512"} {
		if r := read("/api/v1/items/" + source + "/recommendations"); r.Total != 0 {
			t.Fatalf("unrelated or child source %s results=%+v", source, r)
		}
	}
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, genres)
		SELECT id, 1, 'movie', 'Related', 'Related', '{aurora}' FROM generate_series(600, 640) AS id`)
	env.catSvc.InvalidateLibraryDetails(1)
	if r := read(path); r.Total != 16 {
		t.Fatalf("expected bounded shelf, got %d", r.Total)
	}
}
