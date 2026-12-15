package apiv1_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type collectionsAPITestEnv struct {
	mux        http.Handler
	adminToken string
	aliceToken string
	bobToken   string
	aliceID    int64
	bobID      int64
	posterKey  string
}

func setupCollectionsAPITestEnv(t *testing.T) *collectionsAPITestEnv {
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
		Password: "password123",
		Role:     identity.RoleAdmin,
	})
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	alice, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "password123",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create alice: %v", err)
	}
	bob, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username:         "bob",
		Password:         "password123",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("create bob: %v", err)
	}

	blobStore := blob.NewMemoryStore()
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeSyntheticPNG(t, 400, 600, color.RGBA{R: 40, G: 80, B: 140, A: 255})))
	if err != nil {
		t.Fatalf("put poster blob: %v", err)
	}

	catRepo := newStubCatalogRepo(t)
	pgtest.SeedUser(t, catRepo.pool, admin.ID, "admin", "admin")
	pgtest.SeedUser(t, catRepo.pool, alice.ID, "alice", "user")
	pgtest.SeedUser(t, catRepo.pool, bob.ID, "bob", "user")
	catRepo.libs[1] = catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKindMovie, ItemCount: 2}
	catRepo.libs[2] = catalog.LibraryView{ID: 2, Name: "Restricted", Kind: catalog.LibraryKindMovie, ItemCount: 1}
	catRepo.shards[1] = []catalog.ItemSummary{
		{ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Arrival", SortTitle: "arrival", ReleaseYear: 2016, PosterBlobKey: posterKey},
		{ID: 102, LibraryID: 1, Kind: catalog.KindMovie, Title: "Dune", SortTitle: "dune", ReleaseYear: 2021},
	}
	catRepo.shards[2] = []catalog.ItemSummary{
		{ID: 201, LibraryID: 2, Kind: catalog.KindMovie, Title: "Secret Film", SortTitle: "secret film", ReleaseYear: 2024},
	}
	catRepo.syncToPG(t)
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	colSvc := collections.NewService(collections.NewPGRepository(catRepo.pool))
	colSvc.SetClock(nowFn)

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: bytes.Repeat([]byte("k"), 32)},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	t.Cleanup(func() { _ = ring.Close() })
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:      signer,
		Revocations: idSvc.RevocationCache(),
		Segments:    ring,
		Blobs:       blobStore,
		Now:         nowFn,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}

	h := apiv1.NewHandler(apiv1.Config{
		NodeID:      "test-node",
		Identity:    idSvc,
		Catalog:     catSvc,
		Collections: colSvc,
		MediaPlane:  mpSvc,
		Now:         nowFn,
	})

	login := func(username string) string {
		tok, _, err := idSvc.Authenticate(ctx, username, "password123", "test", "dev-"+username, identity.DefaultProtocol, identity.DefaultSessionTTL)
		if err != nil {
			t.Fatalf("login %s: %v", username, err)
		}
		return tok
	}

	return &collectionsAPITestEnv{
		mux:        h.Routes(),
		adminToken: login("admin"),
		aliceToken: login("alice"),
		bobToken:   login("bob"),
		aliceID:    alice.ID,
		bobID:      bob.ID,
		posterKey:  posterKey,
	}
}

func (e *collectionsAPITestEnv) doJSON(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.mux.ServeHTTP(rec, req)
	return rec
}

func TestCollectionsEndpointsLifecycleAndACL(t *testing.T) {
	env := setupCollectionsAPITestEnv(t)

	// Unauthenticated -> 401.
	if rec := env.doJSON(t, http.MethodGet, "/api/v1/collections", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list: want 401, got %d", rec.Code)
	}

	// Alice cannot create a collection referencing a restricted item (201 in library 2).
	rec := env.doJSON(t, http.MethodPost, "/api/v1/collections", env.aliceToken, map[string]any{
		"kind":     "playlist",
		"title":    "Sneaky",
		"item_ids": []int64{201},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("alice create with restricted item: want 403, got %d (%s)", rec.Code, rec.Body.String())
	}

	// Alice creates a private playlist with item 101.
	rec = env.doJSON(t, http.MethodPost, "/api/v1/collections", env.aliceToken, map[string]any{
		"kind":            "playlist",
		"title":           "Weekend Watch",
		"overview":        "Sci-Fi picks",
		"visibility":      "private",
		"poster_blob_key": env.posterKey,
		"item_ids":        []int64{101},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("alice create playlist: want 201, got %d (%s)", rec.Code, rec.Body.String())
	}
	var created apiv1.CollectionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if created.ID <= 0 || created.ItemCount != 1 || len(created.Items) != 1 || created.Items[0].Title != "Arrival" {
		t.Fatalf("unexpected created detail: %+v", created)
	}
	if !strings.HasPrefix(created.PosterURL, "/media/v1/images/") {
		t.Fatalf("expected signed collection poster_url, got %q", created.PosterURL)
	}
	if !strings.HasPrefix(created.Items[0].PosterURL, "/media/v1/images/") {
		t.Fatalf("expected signed hydrated item poster_url, got %q", created.Items[0].PosterURL)
	}

	colPath := fmt.Sprintf("/api/v1/collections/%d", created.ID)

	// Bob cannot read private playlist -> 403.
	if rec := env.doJSON(t, http.MethodGet, colPath, env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get private: want 403, got %d", rec.Code)
	}

	// Alice adds item 102 and reorders [102, 101].
	rec = env.doJSON(t, http.MethodPost, colPath+"/items", env.aliceToken, map[string]any{
		"item_ids": []int64{102, 101},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("add items: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	rec = env.doJSON(t, http.MethodPut, colPath+"/items/order", env.aliceToken, map[string]any{
		"item_ids": []int64{102, 101},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder items: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	var reordered apiv1.CollectionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &reordered); err != nil {
		t.Fatalf("decode reorder: %v", err)
	}
	if len(reordered.Items) != 2 || reordered.Items[0].ID != 102 || reordered.Items[1].ID != 101 {
		t.Fatalf("expected [102, 101], got %+v", reordered.Items)
	}

	// Alice shares with Bob read-only.
	sharePath := fmt.Sprintf("%s/shares/%d", colPath, env.bobID)
	rec = env.doJSON(t, http.MethodPut, sharePath, env.aliceToken, map[string]any{"can_edit": false})
	if rec.Code != http.StatusOK {
		t.Fatalf("set share ro: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := env.doJSON(t, http.MethodGet, colPath, env.bobToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("bob get shared ro: want 200, got %d", rec.Code)
	}
	if rec := env.doJSON(t, http.MethodDelete, fmt.Sprintf("%s/items/%d", colPath, 102), env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob remove item on ro share: want 403, got %d", rec.Code)
	}

	// Upgrade Bob to can_edit=true -> Bob can remove item 102 and patch title, but cannot delete collection.
	rec = env.doJSON(t, http.MethodPut, sharePath, env.aliceToken, map[string]any{"can_edit": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("set share rw: want 200, got %d", rec.Code)
	}
	rec = env.doJSON(t, http.MethodDelete, fmt.Sprintf("%s/items/%d", colPath, 102), env.bobToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob remove item on rw share: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	rec = env.doJSON(t, http.MethodPatch, colPath, env.bobToken, map[string]any{"title": "Shared Sci-Fi"})
	if rec.Code != http.StatusOK {
		t.Fatalf("bob patch title on rw share: want 200, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec := env.doJSON(t, http.MethodDelete, colPath, env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob delete collection on rw share: want 403, got %d", rec.Code)
	}

	// Revoke Bob's share -> 403 again.
	if rec := env.doJSON(t, http.MethodDelete, sharePath, env.aliceToken, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("remove share: want 204, got %d", rec.Code)
	}
	if rec := env.doJSON(t, http.MethodGet, colPath, env.bobToken, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob get after share removal: want 403, got %d", rec.Code)
	}

	// Admin creates a public boxset containing both allowed (101) and restricted (201) items.
	rec = env.doJSON(t, http.MethodPost, "/api/v1/collections", env.adminToken, map[string]any{
		"kind":       "boxset",
		"title":      "Curated BoxSet",
		"visibility": "public",
		"item_ids":   []int64{101, 201},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create public boxset: want 201, got %d (%s)", rec.Code, rec.Body.String())
	}
	var adminBox apiv1.CollectionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &adminBox); err != nil {
		t.Fatalf("decode admin boxset: %v", err)
	}
	if len(adminBox.Items) != 2 {
		t.Fatalf("admin should see both items, got %d", len(adminBox.Items))
	}

	// Bob fetches public boxset -> RBAC filters out restricted item 201!
	rec = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d", adminBox.ID), env.bobToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob get public boxset: want 200, got %d", rec.Code)
	}
	var bobBox apiv1.CollectionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &bobBox); err != nil {
		t.Fatalf("decode bob boxset: %v", err)
	}
	if len(bobBox.Items) != 1 || bobBox.Items[0].ID != 101 || bobBox.ItemCount != 1 {
		t.Fatalf("expected RBAC-filtered single item 101 for bob, got %+v", bobBox)
	}

	// List filtered by kind=boxset.
	rec = env.doJSON(t, http.MethodGet, "/api/v1/collections?kind=boxset", env.aliceToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list boxsets: want 200, got %d", rec.Code)
	}
	var listResp apiv1.CollectionListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if listResp.Total != 1 || len(listResp.Collections) != 1 || listResp.Collections[0].Kind != collections.KindBoxSet {
		t.Fatalf("unexpected boxset list: %+v", listResp)
	}

	// Alice deletes her playlist -> 204.
	if rec := env.doJSON(t, http.MethodDelete, colPath, env.aliceToken, nil); rec.Code != http.StatusNoContent {
		t.Fatalf("alice delete own playlist: want 204, got %d", rec.Code)
	}
}
