package apiv1_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

	blobStore := blob.NewMemoryStore()
	posterKey, _, err := blobStore.Put(ctx, bytes.NewReader(makeSyntheticPNG(t, 400, 600, color.RGBA{R: 40, G: 80, B: 140, A: 255})))
	if err != nil {
		t.Fatalf("put poster blob: %v", err)
	}

	catRepo := newStubCatalogRepo(t)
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

	idSvc := identity.NewService(identity.NewPGRepository(catRepo.pool),
		identity.WithBcryptCost(bcrypt.MinCost),
		identity.WithClock(nowFn),
	)
	t.Cleanup(func() { _ = idSvc.Close() })

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{
		Username: "admin",
		Password: "password123",
		Role:     identity.RoleAdmin,
	}); err != nil {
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
	catSvc := catalog.NewService(catRepo)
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
		CustomBlobs: blobStore,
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

type memColRepo struct {
	mu      sync.Mutex
	nextID  int64
	details map[int64]collections.CollectionDetail
}

func newMemColRepo() *memColRepo {
	return &memColRepo{details: make(map[int64]collections.CollectionDetail)}
}

func (r *memColRepo) Create(_ context.Context, col collections.Collection, itemIDs []int64) (collections.Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	col.ID = r.nextID
	entries := make([]collections.Entry, len(itemIDs))
	for i, id := range itemIDs {
		entries[i] = collections.Entry{CollectionID: col.ID, ItemID: id, Position: i, AddedAt: col.CreatedAt}
	}
	r.details[col.ID] = collections.CollectionDetail{Collection: col, Entries: entries}
	return col, nil
}

func (r *memColRepo) GetDetail(_ context.Context, id int64) (collections.CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.details[id]
	if !ok {
		return collections.CollectionDetail{}, collections.ErrNotFound
	}
	return d, nil
}

func (r *memColRepo) ListAccessible(_ context.Context, _ collections.Actor, _ collections.ListFilter) ([]collections.Collection, int, error) {
	return nil, 0, nil
}

func (r *memColRepo) Update(_ context.Context, col collections.Collection) (collections.Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.details[col.ID]
	if !ok {
		return collections.Collection{}, collections.ErrNotFound
	}
	d.Collection = col
	r.details[col.ID] = d
	return col, nil
}

func (r *memColRepo) Delete(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.details, id)
	return nil
}

func (r *memColRepo) AddItems(_ context.Context, id int64, itemIDs []int64, now time.Time) (collections.CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.details[id]
	if !ok {
		return collections.CollectionDetail{}, collections.ErrNotFound
	}
	for _, iid := range itemIDs {
		d.Entries = append(d.Entries, collections.Entry{CollectionID: id, ItemID: iid, Position: len(d.Entries), AddedAt: now})
	}
	r.details[id] = d
	return d, nil
}

func (r *memColRepo) RemoveItems(_ context.Context, id int64, _ []int64, _ time.Time) (collections.CollectionDetail, error) {
	return r.GetDetail(context.Background(), id)
}

func (r *memColRepo) ReorderItems(_ context.Context, id int64, _ []int64, _ time.Time) (collections.CollectionDetail, error) {
	return r.GetDetail(context.Background(), id)
}

func (r *memColRepo) SetShare(_ context.Context, _, _ int64, _ bool, _ time.Time) error { return nil }
func (r *memColRepo) RemoveShare(_ context.Context, _, _ int64, _ time.Time) error      { return nil }

type memBatchCatalogRepo struct {
	catalog.Repository
	items      map[int64]catalog.ItemSummary
	batchCalls int
	batchErr   error
}

func (m *memBatchCatalogRepo) QueryItemSummaries(_ context.Context, _ catalog.UserAccess, itemIDs []int64) (map[int64]catalog.ItemSummary, error) {
	m.batchCalls++
	if m.batchErr != nil {
		return nil, m.batchErr
	}
	out := make(map[int64]catalog.ItemSummary, len(itemIDs))
	for _, id := range itemIDs {
		if it, ok := m.items[id]; ok {
			out[id] = it
		}
	}
	return out, nil
}

func TestCollectionsPosterBlobKeyRBACItemCapAndErrorPropagation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	authRepo := newMemAuthRepo()
	idSvc := identity.NewService(authRepo, identity.WithBcryptCost(bcrypt.MinCost), identity.WithClock(nowFn))
	defer idSvc.Close()

	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "admin", Password: "password123", Role: identity.RoleAdmin}); err != nil {
		t.Fatalf("create admin: %v", err)
	}
	if _, err := idSvc.CreateUser(ctx, identity.CreateUserInput{Username: "alice", Password: "password123", Role: identity.RoleUser, AllowedLibraries: []int64{1}}); err != nil {
		t.Fatalf("create alice: %v", err)
	}
	adminTok, _, _ := idSvc.Authenticate(ctx, "admin", "password123", "test", "a", identity.DefaultProtocol, time.Hour)
	aliceTok, _, _ := idSvc.Authenticate(ctx, "alice", "password123", "test", "u", identity.DefaultProtocol, time.Hour)

	catRepo := &memBatchCatalogRepo{
		items: map[int64]catalog.ItemSummary{
			101: {ID: 101, LibraryID: 1, Kind: catalog.KindMovie, Title: "Allowed", PosterBlobKey: "allowed-poster-blob", BackdropBlobKey: "allowed-backdrop-blob"},
			201: {ID: 201, LibraryID: 2, Kind: catalog.KindMovie, Title: "Secret", PosterBlobKey: "secret-restricted-blob"},
		},
	}
	catSvc := catalog.NewService(catRepo)
	colSvc := collections.NewService(newMemColRepo())
	colSvc.SetClock(nowFn)

	mux := apiv1.NewHandler(apiv1.Config{
		Identity:    idSvc,
		Catalog:     catSvc,
		Collections: colSvc,
		Now:         nowFn,
	}).Routes()

	doReq := func(method, path, token string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Non-admin cannot forge an arbitrary/restricted poster_blob_key on POST /api/v1/collections.
	rec := doReq(http.MethodPost, "/api/v1/collections", aliceTok, map[string]any{
		"kind":            "playlist",
		"title":           "Oracle Attempt",
		"poster_blob_key": "secret-restricted-blob",
		"item_ids":        []int64{101},
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("forged poster_blob_key on create status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// 2. Non-admin CAN use poster/backdrop blob key from an accessible item in the collection,
	//    and verification executes in a single batched GetItemSummaries query.
	catRepo.batchCalls = 0
	rec = doReq(http.MethodPost, "/api/v1/collections", aliceTok, map[string]any{
		"kind":            "playlist",
		"title":           "Legit Playlist",
		"poster_blob_key": "allowed-poster-blob",
		"item_ids":        []int64{101},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("legit create status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	// 1 batch call for verifyCatalogItemAccess + 1 batch call for hydrateCollectionDetail = 2.
	if catRepo.batchCalls != 2 {
		t.Fatalf("expected 2 batched QueryItemSummaries calls, got %d", catRepo.batchCalls)
	}
	var created apiv1.CollectionDetailResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v", err)
	}

	// 3. Non-admin cannot PATCH poster_blob_key to an unauthorized blob key.
	colPath := fmt.Sprintf("/api/v1/collections/%d", created.ID)
	rec = doReq(http.MethodPatch, colPath, aliceTok, map[string]any{
		"poster_blob_key": "secret-restricted-blob",
	})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("forged poster_blob_key on PATCH status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}

	// Non-admin CAN PATCH poster_blob_key to another artwork blob of an accessible item in the collection.
	rec = doReq(http.MethodPatch, colPath, aliceTok, map[string]any{
		"poster_blob_key": "allowed-backdrop-blob",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("legit PATCH poster_blob_key status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	// Admin CAN set any poster_blob_key.
	rec = doReq(http.MethodPost, "/api/v1/collections", adminTok, map[string]any{
		"kind":            "boxset",
		"title":           "Admin Custom",
		"poster_blob_key": "custom-admin-uploaded-blob",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin custom poster_blob_key status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}

	// 4. ItemIDs > 1000 is rejected with 400 on create, add, and reorder.
	tooMany := make([]int64, 1001)
	for i := range tooMany {
		tooMany[i] = int64(i + 1)
	}
	if rec := doReq(http.MethodPost, "/api/v1/collections", aliceTok, map[string]any{"kind": "playlist", "title": "Huge", "item_ids": tooMany}); rec.Code != http.StatusBadRequest {
		t.Fatalf("create with 1001 items status = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPost, colPath+"/items", aliceTok, map[string]any{"item_ids": tooMany}); rec.Code != http.StatusBadRequest {
		t.Fatalf("add 1001 items status = %d, want 400", rec.Code)
	}
	if rec := doReq(http.MethodPut, colPath+"/items/order", aliceTok, map[string]any{"item_ids": tooMany}); rec.Code != http.StatusBadRequest {
		t.Fatalf("reorder 1001 items status = %d, want 400", rec.Code)
	}

	// 5. GetItemSummaries DB error during GET /api/v1/collections/{id} propagates 500 instead of 200 with empty items.
	catRepo.batchErr = errors.New("pg: connection reset by peer")
	rec = doReq(http.MethodGet, colPath, aliceTok, nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("GET collection on GetItemSummaries DB error status = %d, want 500 (body=%s)", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "connection reset") {
		t.Fatalf("GET collection leaked raw DB error: %s", rec.Body.String())
	}
}
