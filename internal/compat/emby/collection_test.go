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
	"github.com/moooyo/goby/internal/core/catalog/catalogtest"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/platform/bus"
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

	evBus := bus.NewMemoryBus("emby-col-test")
	idSvc := identity.NewService(identity.NewMemoryRepository(), evBus,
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

	catRepo := catalogtest.NewMemoryRepository()
	catRepo.SetLibrary(
		catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
		[]catalog.ItemSummary{
			{ID: 1, LibraryID: 1, Kind: catalog.KindMovie, Title: "Arrival", SortTitle: "arrival", ReleaseYear: 2016},
			{ID: 2, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune", SortTitle: "dune", ReleaseYear: 2021},
		},
	)
	catRepo.SetLibrary(
		catalog.LibraryView{ID: 2, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1},
		[]catalog.ItemSummary{
			{ID: 3, LibraryID: 2, Kind: catalog.KindMovie, Title: "Top Secret", SortTitle: "top secret", ReleaseYear: 2025},
		},
	)
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	colSvc := collections.NewService(collections.NewMemoryRepository())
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

	// 1. Alice creates a BoxSet via POST /emby/Collections.
	rec := env.do(t, http.MethodPost, "/emby/Collections?Name=Sci-Fi+Box&Ids="+item1Hex, env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /emby/Collections: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var boxCreate struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &boxCreate); err != nil {
		t.Fatalf("decode boxset create: %v", err)
	}
	if len(boxCreate.ID) != 32 || boxCreate.Name != "Sci-Fi Box" {
		t.Fatalf("unexpected boxset create result: %+v", boxCreate)
	}

	// Add item 2 to BoxSet.
	rec = env.do(t, http.MethodPost, fmt.Sprintf("/emby/Collections/%s/Items?Ids=%s", boxCreate.ID, item2Hex), env.aliceToken, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST collection items: want 204, got %d (%s)", rec.Code, rec.Body.String())
	}

	// List BoxSets via GET /emby/Users/{u}/Items?IncludeItemTypes=BoxSet.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?IncludeItemTypes=BoxSet", aliceHex), env.aliceToken, nil)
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
	if listRes.TotalRecordCount != 1 || len(listRes.Items) != 1 || listRes.Items[0].Type != "BoxSet" || listRes.Items[0].ChildCount != 2 {
		t.Fatalf("unexpected boxset list: %+v", listRes)
	}

	// Fetch BoxSet children via GET /emby/Users/{u}/Items?ParentId=<boxsetId> (no collision with library 1 / item 1!).
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", aliceHex, boxCreate.ID), env.aliceToken, nil)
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

	// Remove item 1 from BoxSet.
	rec = env.do(t, http.MethodDelete, fmt.Sprintf("/emby/Collections/%s/Items?Ids=%s", boxCreate.ID, item1Hex), env.aliceToken, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE collection items: want 204, got %d (%s)", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", aliceHex, boxCreate.ID), env.aliceToken, nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &childrenRes); err != nil {
		t.Fatalf("decode children after delete: %v", err)
	}
	if childrenRes.TotalRecordCount != 1 || childrenRes.Items[0].Name != "Dune" {
		t.Fatalf("expected only Dune after delete, got %+v", childrenRes)
	}

	// Bob cannot access Alice's private BoxSet.
	if rec := env.do(t, http.MethodGet, fmt.Sprintf("/emby/Users/%s/Items?ParentId=%s", bobHex, boxCreate.ID), env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get alice private boxset: want 403, got %d", rec.Code)
	}

	// 2. Alice creates a Playlist via POST /emby/Playlists.
	rec = env.do(t, http.MethodPost, "/emby/Playlists", env.aliceToken, map[string]any{
		"Name": "Late Night",
		"Ids":  []string{item1Hex, item2Hex},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /emby/Playlists: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var plCreate struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &plCreate); err != nil {
		t.Fatalf("decode playlist create: %v", err)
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

	// GET /emby/Playlists/{id}/Items returns PlaylistItemId.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Playlists/%s/Items", plCreate.ID), env.aliceToken, nil)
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

	// DELETE /emby/Playlists/{id}/Items?EntryIds=<PlaylistItemId>.
	rec = env.do(t, http.MethodDelete, fmt.Sprintf("/emby/Playlists/%s/Items?EntryIds=%s", plCreate.ID, plItems.Items[0].PlaylistItemID), env.aliceToken, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE playlist entry: want 204, got %d (%s)", rec.Code, rec.Body.String())
	}
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/emby/Playlists/%s/Items", plCreate.ID), env.aliceToken, nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &plItems); err != nil {
		t.Fatalf("decode playlist items after delete: %v", err)
	}
	if plItems.TotalRecordCount != 1 || plItems.Items[0].Name != "Dune" {
		t.Fatalf("expected only Dune in playlist, got %+v", plItems)
	}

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
