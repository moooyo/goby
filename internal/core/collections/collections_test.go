package collections_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/collections"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
)

func TestServiceCRUDAndItemOrdering(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 10, "alice", "user")
	for _, id := range []int64{101, 102, 103, 104, 105} {
		pgtest.SeedItem(t, pool, id, 1, "movie", "")
	}
	svc := collections.NewService(collections.NewPGRepository(pool))

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tick := 0
	svc.SetClock(func() time.Time {
		tick++
		return baseTime.Add(time.Duration(tick) * time.Minute)
	})

	alice := collections.Actor{UserID: 10}

	col, err := svc.Create(ctx, alice, collections.CreateInput{
		Kind:       collections.KindPlaylist,
		Title:      "Sci-Fi Night",
		Overview:   "Late night marathon",
		Visibility: collections.VisibilityPrivate,
		ItemIDs:    []int64{101, 102, 101, 103},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if col.ID <= 0 || col.Kind != collections.KindPlaylist || col.SortTitle != "sci-fi night" {
		t.Fatalf("unexpected created collection: %+v", col)
	}
	if col.ItemCount != 3 || !col.CanEdit {
		t.Fatalf("expected 3 deduplicated items and CanEdit=true, got %+v", col)
	}

	// Add items (102 duplicate, 104 and 105 new).
	detail, err := svc.AddItems(ctx, alice, col.ID, []int64{102, 104, 105, 104})
	if err != nil {
		t.Fatalf("AddItems: %v", err)
	}
	gotIDs := extractItemIDs(detail.Entries)
	assertInt64Slice(t, gotIDs, []int64{101, 102, 103, 104, 105})
	assertCompactPositions(t, detail.Entries)
	origAdded101 := detail.Entries[0].AddedAt

	// Remove middle items and verify compact sequential positions.
	detail, err = svc.RemoveItems(ctx, alice, col.ID, []int64{102, 104})
	if err != nil {
		t.Fatalf("RemoveItems: %v", err)
	}
	assertInt64Slice(t, extractItemIDs(detail.Entries), []int64{101, 103, 105})
	assertCompactPositions(t, detail.Entries)

	// Reorder items (partial prefix + full reorder) preserving AddedAt.
	detail, err = svc.ReorderItems(ctx, alice, col.ID, []int64{105, 101})
	if err != nil {
		t.Fatalf("ReorderItems: %v", err)
	}
	assertInt64Slice(t, extractItemIDs(detail.Entries), []int64{105, 101, 103})
	assertCompactPositions(t, detail.Entries)
	if !detail.Entries[1].AddedAt.Equal(origAdded101) {
		t.Fatalf("expected AddedAt for item 101 to be preserved (%v vs %v)", detail.Entries[1].AddedAt, origAdded101)
	}

	// Reorder rejecting unknown item ID.
	if _, err := svc.ReorderItems(ctx, alice, col.ID, []int64{999}); !errors.Is(err, collections.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for unknown reorder item, got %v", err)
	}

	// Update metadata.
	newTitle := "Classic Sci-Fi"
	newOverview := "Updated overview"
	newVis := collections.VisibilityPublic
	updated, err := svc.Update(ctx, alice, col.ID, collections.UpdateInput{
		Title:      &newTitle,
		Overview:   &newOverview,
		Visibility: &newVis,
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Title != newTitle || updated.Overview != newOverview || updated.Visibility != collections.VisibilityPublic {
		t.Fatalf("unexpected updated collection: %+v", updated)
	}
	if updated.ItemCount != 3 {
		t.Fatalf("expected ItemCount=3 after update, got %d", updated.ItemCount)
	}

	// Delete collection.
	if err := svc.Delete(ctx, alice, col.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Get(ctx, alice, col.ID); !errors.Is(err, collections.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestServiceACLEnforcement(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 1, "owner", "user")
	pgtest.SeedUser(t, pool, 2, "bob", "user")
	pgtest.SeedUser(t, pool, 3, "charlie", "user")
	pgtest.SeedUser(t, pool, 99, "admin", "admin")
	for _, id := range []int64{10, 20, 25, 30, 31, 99} {
		pgtest.SeedItem(t, pool, id, 1, "movie", "")
	}
	svc := collections.NewService(collections.NewPGRepository(pool))

	owner := collections.Actor{UserID: 1}
	bob := collections.Actor{UserID: 2}
	charlie := collections.Actor{UserID: 3}
	admin := collections.Actor{UserID: 99, IsAdmin: true}

	priv, err := svc.Create(ctx, owner, collections.CreateInput{
		Kind:       collections.KindPlaylist,
		Title:      "Private List",
		Visibility: collections.VisibilityPrivate,
		ItemIDs:    []int64{10, 20},
	})
	if err != nil {
		t.Fatalf("Create private: %v", err)
	}

	pub, err := svc.Create(ctx, owner, collections.CreateInput{
		Kind:       collections.KindBoxSet,
		Title:      "Public BoxSet",
		Visibility: collections.VisibilityPublic,
		ItemIDs:    []int64{30},
	})
	if err != nil {
		t.Fatalf("Create public: %v", err)
	}

	// 1. Private collection: Bob cannot read/edit/delete/share; Admin can read/edit.
	if _, err := svc.Get(ctx, bob, priv.ID); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob Get private: want ErrForbidden, got %v", err)
	}
	if _, err := svc.AddItems(ctx, bob, priv.ID, []int64{99}); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob AddItems private: want ErrForbidden, got %v", err)
	}
	if err := svc.Delete(ctx, bob, priv.ID); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob Delete private: want ErrForbidden, got %v", err)
	}
	if err := svc.SetShare(ctx, bob, priv.ID, charlie.UserID, true); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob SetShare private: want ErrForbidden, got %v", err)
	}
	if _, err := svc.Get(ctx, admin, priv.ID); err != nil {
		t.Fatalf("admin Get private: %v", err)
	}

	// 2. Public collection: Bob can read (CanEdit=false) but cannot mutate.
	pubDetail, err := svc.Get(ctx, bob, pub.ID)
	if err != nil {
		t.Fatalf("bob Get public: %v", err)
	}
	if pubDetail.CanEdit {
		t.Fatalf("expected CanEdit=false for non-owner on public collection")
	}
	if _, err := svc.AddItems(ctx, bob, pub.ID, []int64{31}); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob AddItems public: want ErrForbidden, got %v", err)
	}

	// Bob's List only sees public collection so far.
	bobList, bobTotal, err := svc.List(ctx, bob, collections.ListFilter{})
	if err != nil {
		t.Fatalf("bob List: %v", err)
	}
	if bobTotal != 1 || len(bobList) != 1 || bobList[0].ID != pub.ID || bobList[0].CanEdit {
		t.Fatalf("unexpected bob initial list: total=%d items=%+v", bobTotal, bobList)
	}

	// 3. Share private collection read-only with Bob.
	if err := svc.SetShare(ctx, owner, priv.ID, bob.UserID, false); err != nil {
		t.Fatalf("SetShare read-only: %v", err)
	}
	roDetail, err := svc.Get(ctx, bob, priv.ID)
	if err != nil {
		t.Fatalf("bob Get shared read-only: %v", err)
	}
	if roDetail.CanEdit {
		t.Fatalf("expected CanEdit=false for read-only share")
	}
	if _, err := svc.AddItems(ctx, bob, priv.ID, []int64{25}); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob AddItems read-only share: want ErrForbidden, got %v", err)
	}
	// Charlie still forbidden.
	if _, err := svc.Get(ctx, charlie, priv.ID); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("charlie Get shared with bob: want ErrForbidden, got %v", err)
	}

	// 4. Upgrade Bob's share to can_edit=true.
	if err := svc.SetShare(ctx, owner, priv.ID, bob.UserID, true); err != nil {
		t.Fatalf("SetShare can_edit=true: %v", err)
	}
	rwDetail, err := svc.AddItems(ctx, bob, priv.ID, []int64{25})
	if err != nil {
		t.Fatalf("bob AddItems editable share: %v", err)
	}
	if !rwDetail.CanEdit || len(rwDetail.Entries) != 3 {
		t.Fatalf("unexpected editable share detail: %+v", rwDetail)
	}
	newTitle := "Collaborative List"
	if _, err := svc.Update(ctx, bob, priv.ID, collections.UpdateInput{Title: &newTitle}); err != nil {
		t.Fatalf("bob Update title on editable share: %v", err)
	}
	// Editable share still CANNOT change visibility, delete, or manage shares.
	wantPub := collections.VisibilityPublic
	if _, err := svc.Update(ctx, bob, priv.ID, collections.UpdateInput{Visibility: &wantPub}); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob Update visibility on editable share: want ErrForbidden, got %v", err)
	}
	if err := svc.Delete(ctx, bob, priv.ID); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob Delete editable share: want ErrForbidden, got %v", err)
	}
	if err := svc.SetShare(ctx, bob, priv.ID, charlie.UserID, false); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob SetShare on editable share: want ErrForbidden, got %v", err)
	}

	// Owner sees all shares.
	ownerDetail, err := svc.Get(ctx, owner, priv.ID)
	if err != nil {
		t.Fatalf("owner Get: %v", err)
	}
	if len(ownerDetail.Shares) != 1 || ownerDetail.Shares[0].UserID != bob.UserID || !ownerDetail.Shares[0].CanEdit {
		t.Fatalf("unexpected owner shares: %+v", ownerDetail.Shares)
	}

	// 5. Revoke Bob's share -> immediate ErrForbidden.
	if err := svc.RemoveShare(ctx, owner, priv.ID, bob.UserID); err != nil {
		t.Fatalf("RemoveShare: %v", err)
	}
	if _, err := svc.Get(ctx, bob, priv.ID); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("bob Get after RemoveShare: want ErrForbidden, got %v", err)
	}

	// 6. Admin can delete any collection.
	if err := svc.Delete(ctx, admin, priv.ID); err != nil {
		t.Fatalf("admin Delete: %v", err)
	}
}

func TestServiceListFilteringAndValidation(t *testing.T) {
	ctx := context.Background()
	pool := pgtest.Open(t)
	pgtest.SeedUser(t, pool, 5, "u5", "user")
	svc := collections.NewService(collections.NewPGRepository(pool))
	u := collections.Actor{UserID: 5}

	// Validation errors.
	if _, err := svc.Create(ctx, collections.Actor{}, collections.CreateInput{Kind: collections.KindPlaylist, Title: "x"}); !errors.Is(err, collections.ErrForbidden) {
		t.Fatalf("unauthenticated Create: want ErrForbidden, got %v", err)
	}
	if _, err := svc.Create(ctx, u, collections.CreateInput{Kind: "invalid", Title: "x"}); !errors.Is(err, collections.ErrInvalidInput) {
		t.Fatalf("invalid kind: want ErrInvalidInput, got %v", err)
	}
	if _, err := svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindBoxSet, Title: "   "}); !errors.Is(err, collections.ErrInvalidInput) {
		t.Fatalf("blank title: want ErrInvalidInput, got %v", err)
	}
	if _, err := svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindBoxSet, Title: "x", Visibility: "friends"}); !errors.Is(err, collections.ErrInvalidInput) {
		t.Fatalf("invalid visibility: want ErrInvalidInput, got %v", err)
	}
	if _, err := svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindBoxSet, Title: "x", ItemIDs: []int64{0}}); !errors.Is(err, collections.ErrInvalidInput) {
		t.Fatalf("non-positive item id: want ErrInvalidInput, got %v", err)
	}

	_, _ = svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindBoxSet, Title: "B Box"})
	_, _ = svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindBoxSet, Title: "A Box"})
	_, _ = svc.Create(ctx, u, collections.CreateInput{Kind: collections.KindPlaylist, Title: "C Playlist"})

	boxes, total, err := svc.List(ctx, u, collections.ListFilter{Kind: collections.KindBoxSet, Limit: 1, Offset: 0})
	if err != nil {
		t.Fatalf("List boxsets: %v", err)
	}
	if total != 2 || len(boxes) != 1 || boxes[0].Title != "A Box" {
		t.Fatalf("expected sorted first boxset 'A Box' (total=2), got total=%d items=%+v", total, boxes)
	}
	boxesPage2, total2, err := svc.List(ctx, u, collections.ListFilter{Kind: collections.KindBoxSet, Limit: 1, Offset: 1})
	if err != nil {
		t.Fatalf("List boxsets page 2: %v", err)
	}
	if total2 != 2 || len(boxesPage2) != 1 || boxesPage2[0].Title != "B Box" {
		t.Fatalf("expected second boxset 'B Box', got total=%d items=%+v", total2, boxesPage2)
	}

	// Out-of-range offset returns empty page with exact non-zero total.
	boxesPastEnd, totalPastEnd, err := svc.List(ctx, u, collections.ListFilter{Kind: collections.KindBoxSet, Limit: 10, Offset: 5})
	if err != nil {
		t.Fatalf("List boxsets past end: %v", err)
	}
	if totalPastEnd != 2 || len(boxesPastEnd) != 0 {
		t.Fatalf("past-end non-admin kind page: total=%d len=%d, want total=2 len=0", totalPastEnd, len(boxesPastEnd))
	}

	admin := collections.Actor{UserID: 99, IsAdmin: true}
	adminAll, adminTotal, err := svc.List(ctx, admin, collections.ListFilter{Limit: 2, Offset: 0})
	if err != nil || adminTotal != 3 || len(adminAll) != 2 {
		t.Fatalf("admin List page 1: total=%d len=%d err=%v, want total=3 len=2", adminTotal, len(adminAll), err)
	}
	adminPastEnd, adminPastTotal, err := svc.List(ctx, admin, collections.ListFilter{Limit: 10, Offset: 10})
	if err != nil || adminPastTotal != 3 || len(adminPastEnd) != 0 {
		t.Fatalf("admin List past end: total=%d len=%d err=%v, want total=3 len=0", adminPastTotal, len(adminPastEnd), err)
	}
	adminBoxPastEnd, adminBoxPastTotal, err := svc.List(ctx, admin, collections.ListFilter{Kind: collections.KindBoxSet, Limit: 10, Offset: 10})
	if err != nil || adminBoxPastTotal != 2 || len(adminBoxPastEnd) != 0 {
		t.Fatalf("admin List kind past end: total=%d len=%d err=%v, want total=2 len=0", adminBoxPastTotal, len(adminBoxPastEnd), err)
	}

	// Empty result set at offset 0 returns total=0 cleanly in a single query.
	emptyActor := collections.Actor{UserID: 777}
	emptyCols, emptyTotal, err := svc.List(ctx, emptyActor, collections.ListFilter{Limit: 10, Offset: 0})
	if err != nil || emptyTotal != 0 || len(emptyCols) != 0 {
		t.Fatalf("empty List: total=%d len=%d err=%v, want total=0 len=0", emptyTotal, len(emptyCols), err)
	}
}

func extractItemIDs(entries []collections.Entry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.ItemID
	}
	return out
}

func assertInt64Slice(t *testing.T, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("slice length mismatch: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("slice mismatch at %d: got %v, want %v", i, got, want)
		}
	}
}

func assertCompactPositions(t *testing.T, entries []collections.Entry) {
	t.Helper()
	for i, e := range entries {
		if e.Position != i {
			t.Fatalf("non-compact position at index %d: got %d (entries=%+v)", i, e.Position, entries)
		}
	}
}
