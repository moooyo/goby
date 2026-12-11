package plex_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/moooyo/goby/internal/compat/plex"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/platform/bus"
)

type plexColTestEnv struct {
	handler    http.Handler
	colSvc     *collections.Service
	adminID    int64
	aliceID    int64
	bobID      int64
	adminToken string
	aliceToken string
	bobToken   string
}

func setupPlexCollectionTestEnv(t *testing.T) *plexColTestEnv {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	evBus := bus.NewMemoryBus("plex-col-test")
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

	idx := catalog.NewIndex(catalog.DefaultIndexConfig())
	idx.ReplaceLibrary(catalog.LibraryShardData{
		Library: catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2},
		Items: []catalog.ItemSummary{
			{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Arrival", SortTitle: "arrival", ReleaseYear: 2016},
			{ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune", SortTitle: "dune", ReleaseYear: 2021},
		},
	})
	idx.ReplaceLibrary(catalog.LibraryShardData{
		Library: catalog.LibraryView{ID: 2, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1},
		Items: []catalog.ItemSummary{
			{ID: 201, LibraryID: 2, Kind: catalog.KindMovie, Title: "Secret", SortTitle: "secret", ReleaseYear: 2024},
		},
	})
	catSvc := catalog.NewService(idx, nil)
	colSvc := collections.NewService(collections.NewMemoryRepository())
	colSvc.SetClock(nowFn)

	adapter := plex.NewAdapter(plex.Config{
		Identity:    idSvc,
		Catalog:     catSvc,
		Collections: colSvc,
		Now:         nowFn,
	})

	login := func(username string) string {
		tok, _, err := idSvc.Authenticate(ctx, username, "secret", "PlexWeb", "dev-"+username, "plex", identity.DefaultSessionTTL)
		if err != nil {
			t.Fatalf("login %s: %v", username, err)
		}
		return tok
	}

	return &plexColTestEnv{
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

func (e *plexColTestEnv) do(t *testing.T, method, path, token, accept string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("X-Plex-Token", token)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func TestPlexPlaylistsAndSectionCollections(t *testing.T) {
	env := setupPlexCollectionTestEnv(t)

	// 1. Alice creates a playlist using Plex URI format.
	uri := url.QueryEscape("server://goby-plex-local/com.plexapp.plugins.library/library/metadata/101")
	rec := env.do(t, http.MethodPost, "/playlists?title=SciFi+Queue&type=video&uri="+uri, env.aliceToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /playlists: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var createdEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &createdEnv); err != nil {
		t.Fatalf("decode create playlist: %v", err)
	}
	if createdEnv.MediaContainer.Size != 1 || createdEnv.MediaContainer.Metadata[0].Title != "SciFi Queue" || createdEnv.MediaContainer.Metadata[0].LeafCount != 1 {
		t.Fatalf("unexpected created playlist: %+v", createdEnv.MediaContainer)
	}
	plKey := createdEnv.MediaContainer.Metadata[0].RatingKey

	// 2. GET /playlists in XML emits <Playlist ...>.
	rec = env.do(t, http.MethodGet, "/playlists", env.aliceToken, "application/xml")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<Playlist ") {
		t.Fatalf("GET /playlists XML: want 200 with <Playlist>, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 3. PUT /playlists/{id}/items appends item 102.
	uri2 := url.QueryEscape("server://goby-plex-local/com.plexapp.plugins.library/library/metadata/102")
	rec = env.do(t, http.MethodPut, fmt.Sprintf("/playlists/%s/items?uri=%s", plKey, uri2), env.aliceToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /playlists/{id}/items: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}

	// 4. GET /playlists/{id}/items returns both items with playlistItemID.
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/playlists/%s/items", plKey), env.aliceToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /playlists/{id}/items: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var itemsEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &itemsEnv); err != nil {
		t.Fatalf("decode playlist items: %v", err)
	}
	if itemsEnv.MediaContainer.TotalSize != 2 || itemsEnv.MediaContainer.Metadata[0].Title != "Arrival" || itemsEnv.MediaContainer.Metadata[0].PlaylistItemID != "101" {
		t.Fatalf("unexpected playlist items: %+v", itemsEnv.MediaContainer)
	}

	// Bob cannot read or delete Alice's private playlist.
	if rec := env.do(t, http.MethodGet, fmt.Sprintf("/playlists/%s/items", plKey), env.bobToken, "application/json"); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get private playlist: want 403, got %d", rec.Code)
	}
	if rec := env.do(t, http.MethodDelete, fmt.Sprintf("/playlists/%s", plKey), env.bobToken, "application/json"); rec.Code != http.StatusForbidden {
		t.Fatalf("bob delete private playlist: want 403, got %d", rec.Code)
	}

	// 5. DELETE /playlists/{id}/items/101 removes Arrival.
	rec = env.do(t, http.MethodDelete, fmt.Sprintf("/playlists/%s/items/101", plKey), env.aliceToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE playlist item: want 200, got %d", rec.Code)
	}
	rec = env.do(t, http.MethodGet, fmt.Sprintf("/playlists/%s/items", plKey), env.aliceToken, "application/json")
	if err := json.Unmarshal(rec.Body.Bytes(), &itemsEnv); err != nil {
		t.Fatalf("decode playlist items after remove: %v", err)
	}
	if itemsEnv.MediaContainer.TotalSize != 1 || itemsEnv.MediaContainer.Metadata[0].Title != "Dune" {
		t.Fatalf("expected only Dune remaining, got %+v", itemsEnv.MediaContainer)
	}

	// 6. DELETE /playlists/{id} removes playlist.
	rec = env.do(t, http.MethodDelete, fmt.Sprintf("/playlists/%s", plKey), env.aliceToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE playlist: want 200, got %d", rec.Code)
	}
	if rec := env.do(t, http.MethodGet, fmt.Sprintf("/playlists/%s/items", plKey), env.aliceToken, "application/json"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET deleted playlist: want 404, got %d", rec.Code)
	}

	// 7. GET /library/sections/{id}/collections lists accessible boxsets.
	_, err := env.colSvc.Create(context.Background(), collections.Actor{UserID: env.adminID, IsAdmin: true}, collections.CreateInput{
		Kind:       collections.KindBoxSet,
		Visibility: collections.VisibilityPublic,
		Title:      "Villeneuve Films",
		ItemIDs:    []int64{101, 102},
	})
	if err != nil {
		t.Fatalf("create public boxset: %v", err)
	}
	_, err = env.colSvc.Create(context.Background(), collections.Actor{UserID: env.adminID, IsAdmin: true}, collections.CreateInput{
		Kind:       collections.KindBoxSet,
		Visibility: collections.VisibilityPrivate,
		Title:      "Admin Private BoxSet",
		ItemIDs:    []int64{201},
	})
	if err != nil {
		t.Fatalf("create private boxset: %v", err)
	}

	rec = env.do(t, http.MethodGet, "/library/sections/1/collections", env.bobToken, "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET section collections JSON: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var colsEnv struct {
		MediaContainer plex.MediaContainer `json:"MediaContainer"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &colsEnv); err != nil {
		t.Fatalf("decode section collections: %v", err)
	}
	if colsEnv.MediaContainer.TotalSize != 1 || colsEnv.MediaContainer.Metadata[0].Title != "Villeneuve Films" || colsEnv.MediaContainer.Metadata[0].Type != "collection" {
		t.Fatalf("expected only Villeneuve Films for bob, got %+v", colsEnv.MediaContainer)
	}

	// XML check for section collections (<Directory ... type="collection">).
	rec = env.do(t, http.MethodGet, "/library/sections/1/collections", env.bobToken, "application/xml")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `<Directory `) || !strings.Contains(rec.Body.String(), `type="collection"`) {
		t.Fatalf("GET section collections XML: unexpected output %d (%s)", rec.Code, rec.Body.String())
	}

	// Bob forbidden from accessing section 2 collections.
	if rec := env.do(t, http.MethodGet, "/library/sections/2/collections", env.bobToken, "application/json"); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get forbidden section collections: want 403, got %d", rec.Code)
	}
}
