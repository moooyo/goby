package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17NativeViewingStatistics(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const path = "/api/v1/auth/me/viewing-statistics"
	const password = "stats-fixture-password"
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO libraries (id, name, kind, storage_uri) VALUES (9, 'Removed', 'mixed', '/removed')`)
	limit := int16(12)
	viewer, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "viewing-stats-viewer", Password: password, Role: identity.RoleUser,
		AllowedLibraries: []int64{1, 2, 9}, MaxParentalRating: &limit, BlockedTags: []string{"Explicit"},
	})
	if err != nil {
		t.Fatal(err)
	}
	peer, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "viewing-stats-peer", Password: password, Role: identity.RoleUser, AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	noGrant, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "viewing-stats-no-grant", Password: password, Role: identity.RoleUser,
	})
	if err != nil {
		t.Fatal(err)
	}
	seed(`UPDATE libraries SET deleted_at = now() WHERE id = 9`)
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, parental_rating, tags, deleted_at) VALUES
		(601, 1, 'movie', 'Unknown Runtime', 'Unknown Runtime', NULL, '{}', NULL),
		(602, 1, 'movie', 'Above Age Limit', 'Above Age Limit', 18, '{}', NULL),
		(603, 2, 'episode', 'Blocked Tag', 'Blocked Tag', NULL, '{explicit}', NULL),
		(604, 1, 'movie', 'Removed Item', 'Removed Item', NULL, '{}', now()),
		(605, 9, 'movie', 'Removed Library', 'Removed Library', NULL, '{}', NULL),
		(606, 2, 'episode', 'Unknown Partial', 'Unknown Partial', NULL, '{}', NULL),
		(607, 2, 'episode', 'Completed Episode', 'Completed Episode', NULL, '{}', NULL),
		(608, 2, 'episode', 'Zero Partial', 'Zero Partial', NULL, '{}', NULL)`)
	seed(`UPDATE media_versions SET duration_ms = CASE WHEN id = 1001 THEN 7200000 ELSE 18000000 END,
		primary_asset_id = CASE WHEN id = 1001 THEN 501 ELSE 502 END WHERE item_id = 101`)
	// Use one local synthetic media asset for these synthetic logical version lengths.
	seed(`INSERT INTO media_versions (id, item_id, label, is_default, duration_ms, primary_asset_id) VALUES
		(20101, 202, 'stats', false, 2700000, 501),
		(20102, 203, 'stats', false, 3000000, 501),
		(20103, 607, 'stats', true, 2500000, 501),
		(20104, 608, 'stats', true, 0, 501)`)
	seed(`INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count) VALUES
		($1, 101, true, 1000000, 5), ($1, 202, false, 9000000, 3), ($1, 203, false, 300000, 1),
		($1, 607, true, 0, 2), ($1, 601, true, 0, 2),
		($1, 200, true, 800000, 1), ($1, 301, true, 0, 1),
		($1, 602, true, 0, 1), ($1, 603, true, 0, 1), ($1, 604, true, 0, 1), ($1, 605, true, 0, 1),
		($1, 606, false, 800000, 1), ($1, 608, false, 800000, 1),
		($2, 101, false, 240000, 3), ($3, 101, true, 1000, 3)`, viewer.ID, peer.ID, noGrant.ID)
	login := func(username string) string {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"username": username, "password": password, "client_name": "Native viewing statistics",
		})
		var response apiv1.LoginResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.AccessToken == "" {
			t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
		}
		return response.AccessToken
	}
	if rec := doJSON(t, env.mux, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", rec.Code)
	}
	check := func(username, target string, want apiv1.ViewingStatisticsResponse) {
		t.Helper()
		rec := doJSON(t, env.mux, http.MethodGet, target, login(username), nil)
		var got apiv1.ViewingStatisticsResponse
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got != want {
			t.Fatalf("%s status=%d body=%s want=%+v", username, rec.Code, rec.Body.String(), want)
		}
		if rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("unexpected cache header: %v", rec.Header())
		}
	}
	check(viewer.Username, path, apiv1.ViewingStatisticsResponse{
		WatchedMovies: 2, WatchedEpisodes: 1, EstimatedContentMS: 7200000 + 2700000 + 300000 + 2500000,
	})
	// A caller-supplied user ID cannot alter the principal used for aggregation.
	check(peer.Username, path+"?user_id="+strconv.FormatInt(viewer.ID, 10), apiv1.ViewingStatisticsResponse{EstimatedContentMS: 240000})
	check(noGrant.Username, path, apiv1.ViewingStatisticsResponse{})
}
