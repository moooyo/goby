package apiv1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestPG17NativeRecentViewing(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	const path = "/api/v1/auth/me/recent-viewing"
	const password = "recent-fixture-password"
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := env.catRepo.pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	viewer := func(name string, libraries []int64) identity.User {
		t.Helper()
		age := int16(12)
		user, err := env.idSvc.CreateUser(ctx, identity.CreateUserInput{
			Username: name, Password: password, Role: identity.RoleUser,
			AllowedLibraries: libraries, MaxParentalRating: &age, BlockedTags: []string{"Explicit"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return user
	}
	owner := viewer("history-owner", []int64{1, 2})
	peer := viewer("history-peer", []int64{1})
	seed(`UPDATE catalog_items SET artwork = jsonb_build_object('poster', $1::text) WHERE id = 200`, env.posterBlobKey)
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title, parental_rating, tags) VALUES
		(601, 1, 'movie', 'Manual-only', 'Manual-only', NULL, '{}'),
		(602, 1, 'movie', 'Age restricted', 'Age restricted', 18, '{}'),
		(603, 2, 'season', 'Restricted season', 'Restricted season', NULL, '{explicit}'),
		(604, 2, 'episode', 'Child of restricted season', 'Restricted child', NULL, '{}'),
		(605, 2, 'series', 'Restricted series', 'Restricted series', NULL, '{explicit}'),
		(606, 2, 'episode', 'Child of restricted series', 'Restricted child', NULL, '{}'),
		(607, 2, 'season', 'Removed season', 'Removed season', NULL, '{}'),
		(608, 2, 'episode', 'Child of removed season', 'Removed child', NULL, '{}')`)
	seed(`UPDATE catalog_items SET deleted_at = now() WHERE id = 607`)
	seed(`INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id) VALUES
		(604, 'aired', 603, 200), (606, 'aired', 605, 605), (608, 'aired', 607, 200)`)
	seed(`INSERT INTO user_item_state (user_id, item_id, position_ms, last_played_at, active_playback_id, last_stopped_at) VALUES
		($1, 101, 1000, '2026-12-09T07:00Z', 0, '2026-12-09T07:00Z'),
		($1, 202, 500, '2026-12-09T08:00Z', 0, '2026-12-09T08:00Z'),
		($1, 203, 2000, '2026-12-09T09:00Z', 42, NULL),
		($1, 301, 500, '2026-12-09T10:00Z', 0, '2026-12-09T10:00Z'),
		($1, 602, 500, '2026-12-09T10:00Z', 0, '2026-12-09T10:00Z'),
		($1, 604, 500, '2026-12-09T10:00Z', 0, '2026-12-09T10:00Z'),
		($1, 606, 500, '2026-12-09T10:00Z', 0, '2026-12-09T10:00Z'),
		($1, 608, 500, '2026-12-09T10:00Z', 0, '2026-12-09T10:00Z'),
		($2, 101, 99000, '2026-12-09T11:00Z', 0, '2026-12-09T11:00Z')`, owner.ID, peer.ID)
	login := func(username string) string {
		t.Helper()
		res := doJSON(t, env.mux, http.MethodPost, "/api/v1/auth/login", "", map[string]string{
			"username": username, "password": password, "client_name": "Native recent viewing",
		})
		var payload apiv1.LoginResponse
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &payload) != nil || payload.AccessToken == "" {
			t.Fatalf("login status=%d body=%s", res.Code, res.Body.String())
		}
		return payload.AccessToken
	}
	if res := doJSON(t, env.mux, http.MethodGet, path, "", nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", res.Code)
	}
	token := login(owner.Username)
	for _, id := range []string{"101", "601"} {
		res := doJSON(t, env.mux, http.MethodPost, "/api/v1/items/"+id+"/watched", token, map[string]bool{"watched": true})
		if res.Code != http.StatusOK {
			t.Fatalf("manual mark status=%d body=%s", res.Code, res.Body.String())
		}
	}
	get := func(token, target string) apiv1.RecentViewingResponse {
		t.Helper()
		res := doJSON(t, env.mux, http.MethodGet, target, token, nil)
		var payload apiv1.RecentViewingResponse
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &payload) != nil || payload.Items == nil {
			t.Fatalf("recent status=%d body=%s", res.Code, res.Body.String())
		}
		if res.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("unexpected cache header: %v", res.Header())
		}
		return payload
	}
	recent := get(token, path)
	if len(recent.Items) != 2 || recent.Items[0].Item.ID != 203 || recent.Items[0].Series == nil || recent.Items[0].Series.ID != 200 ||
		recent.Items[1].Item.ID != 101 || recent.Items[1].Series != nil {
		t.Fatalf("unexpected history after manual marks: %+v", recent.Items)
	}
	if !strings.HasPrefix(recent.Items[0].Series.PosterURL, "/media/v1/images/"+env.posterBlobKey+"?") {
		t.Fatalf("missing signed series poster: %q", recent.Items[0].Series.PosterURL)
	}
	own := get(login(peer.Username), path+"?user_id="+strconv.FormatInt(owner.ID, 10))
	if len(own.Items) != 1 || own.Items[0].Item.ID != 101 || own.Items[0].Item.UserState.PositionMS != 99000 {
		t.Fatalf("history does not match peer principal: %+v", own.Items)
	}
	seed(`INSERT INTO catalog_items (id, library_id, kind, title, sort_title)
		SELECT id, 1, 'movie', 'Recent ' || id, 'Recent ' || id FROM generate_series(700, 706) AS id`)
	seed(`INSERT INTO user_item_state (user_id, item_id, last_stopped_at)
		SELECT $1, id, '2026-12-09T09:00Z'::timestamptz FROM generate_series(700, 706) AS id`, owner.ID)
	capped := get(token, path)
	var ids []int64
	for _, row := range capped.Items {
		ids = append(ids, row.Item.ID)
	}
	if !slices.Equal(ids, []int64{706, 705, 704, 703, 702, 701}) {
		t.Fatalf("history limit/order: %v", ids)
	}
}
