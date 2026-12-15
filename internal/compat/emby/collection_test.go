package emby_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/compat/emby"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

type embyColTestEnv struct {
	handler    http.Handler
	colSvc     *collections.Service
	adminID    int64
	aliceID    int64
	bobID      int64
	adminToken string
	aliceToken string
	bobToken   string
}

func setupEmbyCollectionTestEnv(t *testing.T) *embyColTestEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	idSvc := identity.NewService(identity.NewMemoryRepository(),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	admin, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "secret",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	alice, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "secret",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "secret",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, admin.ID, "admin", "admin")
	pgtest.SeedUser(t, pool, alice.ID, "alice", "user")
	pgtest.SeedUser(t, pool, bob.ID, "bob", "user")
	pgtest.SeedLibrary(t, pool, 1, "Movies", "movie", "/media/movies")
	pgtest.SeedLibrary(t, pool, 2, "Restricted", "movie", "/media/restricted")
	pgtest.SeedItem(t, pool, 1, 1, "movie", "Arrival")
	pgtest.SeedItem(t, pool, 2, 1, "movie", "Dune")
	pgtest.SeedItem(t, pool, 3, 2, "movie", "Top Secret")
	if _, err := pool.Exec(ctx, `
		UPDATE catalog_items SET release_year = 2016 WHERE id = 1;
		UPDATE catalog_items SET release_year = 2021 WHERE id = 2;
		UPDATE catalog_items SET release_year = 2025 WHERE id = 3;`); err != nil {
		t.Fatalf("seed release years: %v", err)
	}
	catRepo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	colSvc := collections.NewService(collections.NewPGRepository(pool))
	colSvc.SetClock(nowFn)

	adapter := emby.NewAdapter(emby.Config{
		Identity:    idSvc,
		Catalog:     catSvc,
		Collections: colSvc,
		Now:         nowFn,
	})

	login := func(username string) string {
		tok, _, err := idSvc.Authenticate(ctx, username, "secret", "EmbyWeb", "dev-"+username, "emby", identity.DefaultSessionTTL)
		if err != nil {
			t.Fatalf("login %s: %v", username, err)
		}
		return tok
	}

	return &embyColTestEnv{
		handler:    adapter.Handler(),
		colSvc:     colSvc,
		adminID:    admin.ID,
		aliceID:    alice.ID,
		bobID:      bob.ID,
		adminToken: login("admin"),
		aliceToken: login("alice"),
		bobToken:   login("bob"),
	}
}

func (e *embyColTestEnv) do(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatalf("encode body: %v", err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("X-Emby-Token", token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func TestEmbyCollectionsAndPlaylistsLifecycle(t *testing.T) {
	env := setupEmbyCollectionTestEnv(t)

	aliceHex := idcodec.EncodeHex32(env.aliceID)
	bobHex := idcodec.EncodeHex32(env.bobID)
	item1Hex := idcodec.EncodeHex32(1)
	item2Hex := idcodec.EncodeHex32(2)

	ctx := context.Background()
	aliceActor := collections.Actor{UserID: env.aliceID}

	// 1. Seed Alice's private BoxSet via native collections.Service and browse read-only via Emby.
	boxCol, err := env.colSvc.Create(ctx, aliceActor, collections.CreateInput{
		Kind:       collections.KindBoxSet,
		Visibility: collections.VisibilityPrivate,
		Title:      "Sci-Fi Box",
		ItemIDs:    []int64{1, 2},
	})
	if err != nil {
		t.Fatalf("seed boxset: %v", err)
	}

	// List BoxSets via GET /emby/Users/{u}/Items?IncludeItemTypes=BoxSet.
	rec := env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?IncludeItemTypes=BoxSet", aliceHex), env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET BoxSets: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var listRes struct {
		Items []struct {
			ID         string `json:"Id"`
			Name       string `json:"Name"`
			Type       string `json:"Type"`
			IsFolder   bool   `json:"IsFolder"`
			ChildCount int    `json:"ChildCount"`
		} `json:"Items"`
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("decode boxset list: %v", err)
	}
	if listRes.TotalRecordCount != 1 || len(listRes.Items) != 1 || listRes.Items[0].Type != "BoxSet" || listRes.Items[0].ChildCount != 2 || listRes.Items[0].Name != boxCol.Title {
		t.Fatalf("unexpected boxset list: %+v", listRes)
	}
	boxEmbyID := listRes.Items[0].ID

	// Fetch BoxSet children via GET /emby/Users/{u}/Items?ParentId=<boxsetId>.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", aliceHex, boxEmbyID), env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET boxset children: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var childrenRes struct {
		Items []struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"Items"`
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &childrenRes); err != nil {
		t.Fatalf("decode boxset children: %v", err)
	}
	if childrenRes.TotalRecordCount != 2 || childrenRes.Items[0].Name != "Arrival" || childrenRes.Items[1].Name != "Dune" {
		t.Fatalf("unexpected boxset children: %+v", childrenRes)
	}

	// Bob cannot access Alice's private BoxSet.
	if rec := env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", bobHex, boxEmbyID), env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get alice private boxset: want 403, got %d", rec.Code)
	}

	// 2. Seed Alice's Playlist via native collections.Service and browse read-only via Emby.
	if _, err := env.colSvc.Create(ctx, aliceActor, collections.CreateInput{
		Kind:       collections.KindPlaylist,
		Visibility: collections.VisibilityPrivate,
		Title:      "Late Night",
		ItemIDs:    []int64{1, 2},
	}); err != nil {
		t.Fatalf("seed playlist: %v", err)
	}

	// List Playlists via IncludeItemTypes=Playlist.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?IncludeItemTypes=Playlist", aliceHex), env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET Playlists: want 200, got %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("decode playlist list: %v", err)
	}
	if listRes.TotalRecordCount != 1 || listRes.Items[0].Type != "Playlist" || listRes.Items[0].ChildCount != 2 {
		t.Fatalf("unexpected playlist list: %+v", listRes)
	}
	plEmbyID := listRes.Items[0].ID

	// GET /emby/Playlists/{id}/Items returns PlaylistItemId.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Playlists/%s/Items", plEmbyID), env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET playlist items: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var plItems struct {
		Items []struct {
			ID             string `json:"Id"`
			Name           string `json:"Name"`
			PlaylistItemID string `json:"PlaylistItemId"`
		} `json:"Items"`
		TotalRecordCount int `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &plItems); err != nil {
		t.Fatalf("decode playlist items: %v", err)
	}
	if plItems.TotalRecordCount != 2 || plItems.Items[0].PlaylistItemID == "" {
		t.Fatalf("unexpected playlist items: %+v", plItems)
	}
	_, _ = item1Hex, item2Hex

	// 3. Admin creates public BoxSet with allowed item 1 and restricted item 3 -> Bob sees only item 1.
	pubCol, err := env.colSvc.Create(context.Background(), collections.Actor{UserID: env.adminID, IsAdmin: true}, collections.CreateInput{
		Kind:       collections.KindBoxSet,
		Visibility: collections.VisibilityPublic,
		Title:      "Public Curated",
		ItemIDs:    []int64{1, 3},
	})
	if err != nil {
		t.Fatalf("create public boxset: %v", err)
	}
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?IncludeItemTypes=BoxSet", bobHex), env.bobToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob list boxsets: want 200, got %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listRes); err != nil {
		t.Fatalf("decode bob boxsets: %v", err)
	}
	if listRes.TotalRecordCount != 1 || listRes.Items[0].Name != pubCol.Title {
		t.Fatalf("expected only Public Curated for bob, got %+v", listRes)
	}
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", bobHex, listRes.Items[0].ID), env.bobToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob get public boxset children: want 200, got %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &childrenRes); err != nil {
		t.Fatalf("decode bob children: %v", err)
	}
	if childrenRes.TotalRecordCount != 1 || childrenRes.Items[0].Name != "Arrival" {
		t.Fatalf("expected RBAC-filtered Arrival only for bob, got %+v", childrenRes)
	}
}
