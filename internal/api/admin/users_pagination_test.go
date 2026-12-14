package adminapi_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"testing"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
)

func TestAdminListUsersCursorPaginationAndSearch(t *testing.T) {
	env := setupAdminEnv(t)

	// setupAdminEnv already seeds: id=1 "admin" (admin, active), id=2 "viewer" (user, active).
	extra := []map[string]any{
		{"username": "alice", "password": "secret-password-0", "role": "user", "disabled": false},
		{"username": "Alice-Kids", "password": "secret-password-1", "role": "user", "disabled": false},
		{"username": "alicia", "password": "secret-password-2", "role": "user", "disabled": true},
		{"username": "bob", "password": "secret-password-3", "role": "admin", "disabled": true},
		{"username": "charlie", "password": "secret-password-4", "role": "user", "disabled": false},
	}
	for _, payload := range extra {
		rec := doAdminJSON(t, env.routes, http.MethodPost, "/admin/v1/users", env.adminToken, payload)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %v: status=%d body=%s", payload["username"], rec.Code, rec.Body.String())
		}
	}

	// 1. Default response includes pagination metadata and bounded limit.
	defaultRec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/users", env.adminToken, nil)
	if defaultRec.Code != http.StatusOK {
		t.Fatalf("default list status=%d body=%s", defaultRec.Code, defaultRec.Body.String())
	}
	var defaultResp adminapi.UsersResponse
	if err := json.Unmarshal(defaultRec.Body.Bytes(), &defaultResp); err != nil {
		t.Fatalf("unmarshal default list: %v", err)
	}
	if defaultResp.Total != 7 || defaultResp.Limit != identity.DefaultListUsersLimit || defaultResp.HasMore || defaultResp.NextCursor != "" {
		t.Fatalf("unexpected default response: %+v", defaultResp)
	}

	// 2. Paginate through all 6 users with limit=2.
	var traversed []string
	cursor := ""
	pageCount := 0
	for {
		path := "/admin/v1/users?limit=2"
		if cursor != "" {
			path += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := doAdminJSON(t, env.routes, http.MethodGet, path, env.adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d status=%d body=%s", pageCount, rec.Code, rec.Body.String())
		}
		var resp adminapi.UsersResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal page %d: %v", pageCount, err)
		}
		if resp.Limit != 2 || resp.Total != len(resp.Users) {
			t.Fatalf("page %d metadata mismatch: %+v", pageCount, resp)
		}
		for _, u := range resp.Users {
			traversed = append(traversed, u.Username)
		}
		pageCount++
		if !resp.HasMore {
			break
		}
		cursor = resp.NextCursor
	}
	if pageCount != 4 {
		t.Fatalf("pageCount = %d, want 4", pageCount)
	}
	wantAll := []string{"admin", "viewer", "alice", "Alice-Kids", "alicia", "bob", "charlie"}
	if !slices.Equal(traversed, wantAll) {
		t.Fatalf("traversed = %v, want %v", traversed, wantAll)
	}

	// 3. Search prefix + cursor pagination.
	var searchUsers []string
	searchCursor := ""
	for {
		path := "/admin/v1/users?q=ALI&limit=2"
		if searchCursor != "" {
			path += "&cursor=" + url.QueryEscape(searchCursor)
		}
		rec := doAdminJSON(t, env.routes, http.MethodGet, path, env.adminToken, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("search status=%d body=%s", rec.Code, rec.Body.String())
		}
		var resp adminapi.UsersResponse
		_ = json.Unmarshal(rec.Body.Bytes(), &resp)
		for _, u := range resp.Users {
			searchUsers = append(searchUsers, u.Username)
		}
		if !resp.HasMore {
			break
		}
		searchCursor = resp.NextCursor
	}
	if !slices.Equal(searchUsers, []string{"alice", "Alice-Kids", "alicia"}) {
		t.Fatalf("searchUsers = %v, want [alice Alice-Kids alicia]", searchUsers)
	}

	// 4. Role + status filter.
	rec := doAdminJSON(t, env.routes, http.MethodGet, "/admin/v1/users?role=admin&status=disabled", env.adminToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered status=%d body=%s", rec.Code, rec.Body.String())
	}
	var filtered adminapi.UsersResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &filtered)
	if len(filtered.Users) != 1 || filtered.Users[0].Username != "bob" {
		t.Fatalf("unexpected filtered response: %+v", filtered)
	}

	// 5. Limit clamping and invalid query parameter validation (400).
	clampRec := doAdminJSON(t, env.routes, http.MethodGet, fmt.Sprintf("/admin/v1/users?limit=%d", identity.MaxListUsersLimit+100), env.adminToken, nil)
	if clampRec.Code != http.StatusOK {
		t.Fatalf("clamp status=%d", clampRec.Code)
	}
	var clampResp adminapi.UsersResponse
	_ = json.Unmarshal(clampRec.Body.Bytes(), &clampResp)
	if clampResp.Limit != identity.MaxListUsersLimit {
		t.Fatalf("clamped limit = %d, want %d", clampResp.Limit, identity.MaxListUsersLimit)
	}

	invalidPaths := []string{
		"/admin/v1/users?limit=0",
		"/admin/v1/users?limit=-5",
		"/admin/v1/users?limit=notanint",
		"/admin/v1/users?role=superadmin",
		"/admin/v1/users?status=suspended",
		"/admin/v1/users?cursor=invalid-cursor-token",
	}
	for _, p := range invalidPaths {
		badRec := doAdminJSON(t, env.routes, http.MethodGet, p, env.adminToken, nil)
		if badRec.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400 (body=%s)", p, badRec.Code, badRec.Body.String())
		}
	}
}
