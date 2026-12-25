package collections

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type memCollectionRepo struct {
	mu             sync.Mutex
	cols           map[int64]CollectionDetail
	nextID         int64
	getDetailCalls int
}

func newMemCollectionRepo() *memCollectionRepo {
	return &memCollectionRepo{cols: make(map[int64]CollectionDetail)}
}

func (r *memCollectionRepo) Create(_ context.Context, col Collection, itemIDs []int64) (Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	col.ID = r.nextID
	entries := make([]Entry, len(itemIDs))
	for i, id := range itemIDs {
		entries[i] = Entry{CollectionID: col.ID, ItemID: id, Position: i, AddedAt: col.CreatedAt}
	}
	col.ItemCount = len(entries)
	r.cols[col.ID] = CollectionDetail{Collection: col, Entries: entries}
	return col, nil
}

func (r *memCollectionRepo) GetDetail(_ context.Context, id int64) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getDetailCalls++
	d, ok := r.cols[id]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}
	return d, nil
}

func (r *memCollectionRepo) ListAccessible(context.Context, Actor, ListFilter) ([]Collection, int, error) {
	return nil, 0, nil
}

func (r *memCollectionRepo) Update(_ context.Context, col Collection) (Collection, error) {
	d, ok := r.cols[col.ID]
	if !ok {
		return Collection{}, ErrNotFound
	}
	d.Collection = col
	r.cols[col.ID] = d
	return col, nil
}

func (r *memCollectionRepo) Delete(context.Context, int64) error { return nil }
func (r *memCollectionRepo) AddItems(context.Context, int64, []int64, time.Time) (CollectionDetail, error) {
	return CollectionDetail{}, nil
}
func (r *memCollectionRepo) RemoveItems(context.Context, int64, []int64, time.Time) (CollectionDetail, error) {
	return CollectionDetail{}, nil
}
func (r *memCollectionRepo) ReorderItems(context.Context, int64, []int64, time.Time) (CollectionDetail, error) {
	return CollectionDetail{}, nil
}
func (r *memCollectionRepo) SetShare(context.Context, int64, int64, bool, time.Time) error { return nil }
func (r *memCollectionRepo) RemoveShare(context.Context, int64, int64, time.Time) error {
	return nil
}

type txMemCollectionRepo struct {
	*memCollectionRepo
	updateAuthCalls      int
	deleteAuthCalls      int
	addItemsAuthCalls    int
	removeItemsAuthCalls int
	reorderAuthCalls     int
	setShareAuthCalls    int
	removeShareAuthCalls int
	beforeEditHook       func()
}

var _ transactionalMutationRepository = (*txMemCollectionRepo)(nil)

func (r *txMemCollectionRepo) UpdateAuthorized(_ context.Context, actor Actor, id int64, input UpdateInput, now time.Time) (Collection, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.updateAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return Collection{}, ErrNotFound
	}
	next, err := applyCollectionUpdate(actor, d.Collection, d.Shares, input, now)
	if err != nil {
		return Collection{}, err
	}
	d.Collection = next
	r.cols[id] = d
	return next, nil
}

func (r *txMemCollectionRepo) DeleteAuthorized(_ context.Context, actor Actor, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.deleteAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return ErrNotFound
	}
	if !canManage(actor, d.Collection) {
		return ErrForbidden
	}
	delete(r.cols, id)
	return nil
}

func (r *txMemCollectionRepo) AddItemsAuthorized(_ context.Context, actor Actor, id int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	hook := r.beforeEditHook
	r.beforeEditHook = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.addItemsAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}
	if !canEdit(actor, d.Collection, d.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	seen := make(map[int64]struct{}, len(d.Entries))
	for _, e := range d.Entries {
		seen[e.ItemID] = struct{}{}
	}
	for _, iid := range itemIDs {
		if _, dup := seen[iid]; dup {
			continue
		}
		seen[iid] = struct{}{}
		d.Entries = append(d.Entries, Entry{CollectionID: id, ItemID: iid, Position: len(d.Entries), AddedAt: now})
	}
	d.Collection.UpdatedAt = now
	d.Collection.ItemCount = len(d.Entries)
	r.cols[id] = d
	return d, nil
}

func (r *txMemCollectionRepo) RemoveItemsAuthorized(_ context.Context, actor Actor, id int64, itemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeItemsAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}
	if !canEdit(actor, d.Collection, d.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	drop := make(map[int64]struct{}, len(itemIDs))
	for _, iid := range itemIDs {
		drop[iid] = struct{}{}
	}
	compacted := make([]Entry, 0, len(d.Entries))
	for _, e := range d.Entries {
		if _, rm := drop[e.ItemID]; rm {
			continue
		}
		e.Position = len(compacted)
		compacted = append(compacted, e)
	}
	d.Entries = compacted
	d.Collection.UpdatedAt = now
	d.Collection.ItemCount = len(compacted)
	r.cols[id] = d
	return d, nil
}

func (r *txMemCollectionRepo) ReorderItemsAuthorized(_ context.Context, actor Actor, id int64, orderedItemIDs []int64, now time.Time) (CollectionDetail, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reorderAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return CollectionDetail{}, ErrNotFound
	}
	if !canEdit(actor, d.Collection, d.Shares) {
		return CollectionDetail{}, ErrForbidden
	}
	reordered, err := buildReorderedEntries(id, d.Entries, orderedItemIDs)
	if err != nil {
		return CollectionDetail{}, err
	}
	d.Entries = reordered
	d.Collection.UpdatedAt = now
	d.Collection.ItemCount = len(reordered)
	r.cols[id] = d
	return d, nil
}

func (r *txMemCollectionRepo) SetShareAuthorized(_ context.Context, actor Actor, id, targetUserID int64, allowEdit bool, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setShareAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return ErrNotFound
	}
	if !canManage(actor, d.Collection) {
		return ErrForbidden
	}
	if d.Collection.OwnerUserID > 0 && targetUserID == d.Collection.OwnerUserID {
		return ErrInvalidInput
	}
	updated := false
	for i := range d.Shares {
		if d.Shares[i].UserID == targetUserID {
			d.Shares[i].CanEdit = allowEdit
			updated = true
		}
	}
	if !updated {
		d.Shares = append(d.Shares, Share{CollectionID: id, UserID: targetUserID, CanEdit: allowEdit})
	}
	d.Collection.UpdatedAt = now
	r.cols[id] = d
	return nil
}

func (r *txMemCollectionRepo) RemoveShareAuthorized(_ context.Context, actor Actor, id, targetUserID int64, now time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeShareAuthCalls++
	d, ok := r.cols[id]
	if !ok {
		return ErrNotFound
	}
	if !canManage(actor, d.Collection) {
		return ErrForbidden
	}
	d.Shares = slices.DeleteFunc(d.Shares, func(s Share) bool { return s.UserID == targetUserID })
	d.Collection.UpdatedAt = now
	r.cols[id] = d
	return nil
}

func TestUpdateRecomputesSortTitleAndUsesTransactionalLockSQL(t *testing.T) {
	if !strings.Contains(lockCollectionForUpdateSQL, "FOR UPDATE") {
		t.Fatalf("lockCollectionForUpdateSQL missing FOR UPDATE:\n%s", lockCollectionForUpdateSQL)
	}

	ctx := context.Background()
	owner := Actor{UserID: 10}
	strPtr := func(s string) *string { return &s }

	// 1. Default sort_title recomputes automatically when Title changes and SortTitle == nil.
	repo := &txMemCollectionRepo{memCollectionRepo: newMemCollectionRepo()}
	svc := NewService(repo)
	created, err := svc.Create(ctx, owner, CreateInput{Kind: KindPlaylist, Title: "Alpha List"})
	if err != nil || created.SortTitle != "alpha list" {
		t.Fatalf("Create default = (%+v, %v)", created, err)
	}
	renamed, err := svc.Update(ctx, owner, created.ID, UpdateInput{Title: strPtr("Zeta Classics")})
	if err != nil {
		t.Fatalf("Update rename: %v", err)
	}
	if renamed.Title != "Zeta Classics" || renamed.SortTitle != "zeta classics" {
		t.Fatalf("renamed = %+v, want SortTitle='zeta classics'", renamed)
	}
	if repo.updateAuthCalls != 1 {
		t.Fatalf("expected Service.Update to use transactionalUpdateRepository, got %d calls", repo.updateAuthCalls)
	}

	// 2. Explicit custom sort_title is preserved when only Title changes.
	custom, err := svc.Create(ctx, owner, CreateInput{Kind: KindBoxSet, Title: "Sci-Fi", SortTitle: "001 sci-fi"})
	if err != nil {
		t.Fatalf("Create custom: %v", err)
	}
	renamedCustom, err := svc.Update(ctx, owner, custom.ID, UpdateInput{Title: strPtr("Science Fiction")})
	if err != nil {
		t.Fatalf("Update custom rename: %v", err)
	}
	if renamedCustom.SortTitle != "001 sci-fi" {
		t.Fatalf("custom SortTitle = %q, want '001 sci-fi' preserved", renamedCustom.SortTitle)
	}

	// 3. Shared editor cannot change visibility (ErrForbidden) and plain Repository fallback works.
	plain := newMemCollectionRepo()
	plainSvc := NewService(plain)
	c2, _ := plainSvc.Create(ctx, owner, CreateInput{Kind: KindPlaylist, Title: "Old Title"})
	d := plain.cols[c2.ID]
	d.Shares = []Share{{CollectionID: c2.ID, UserID: 20, CanEdit: true}}
	plain.cols[c2.ID] = d
	vis := VisibilityPublic
	if _, err := plainSvc.Update(ctx, Actor{UserID: 20}, c2.ID, UpdateInput{Visibility: &vis}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("editor visibility change err = %v, want ErrForbidden", err)
	}
	updatedPlain, err := plainSvc.Update(ctx, Actor{UserID: 20}, c2.ID, UpdateInput{Title: strPtr("New Title")})
	if err != nil || updatedPlain.SortTitle != "new title" {
		t.Fatalf("plain fallback Update = (%+v, %v), want SortTitle='new title'", updatedPlain, err)
	}
}

func TestAllMutatorsEnforceAtomicACLAndRejectConcurrentRevocation(t *testing.T) {
	ctx := context.Background()
	repo := &txMemCollectionRepo{memCollectionRepo: newMemCollectionRepo()}
	svc := NewService(repo)

	owner := Actor{UserID: 10}
	editor := Actor{UserID: 20}
	viewer := Actor{UserID: 30}
	outsider := Actor{UserID: 40}
	admin := Actor{UserID: 99, IsAdmin: true}

	col, err := svc.Create(ctx, owner, CreateInput{
		Kind:    KindPlaylist,
		Title:   "Shared List",
		ItemIDs: []int64{101, 102},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Owner grants edit share to editor and read-only share to viewer.
	if err := svc.SetShare(ctx, owner, col.ID, editor.UserID, true); err != nil {
		t.Fatalf("SetShare(editor): %v", err)
	}
	if err := svc.SetShare(ctx, owner, col.ID, viewer.UserID, false); err != nil {
		t.Fatalf("SetShare(viewer): %v", err)
	}
	// Owner cannot share with themselves.
	if err := svc.SetShare(ctx, owner, col.ID, owner.UserID, true); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("SetShare(self) = %v, want ErrInvalidInput", err)
	}

	// Shared editor cannot manage shares or delete the collection.
	if err := svc.SetShare(ctx, editor, col.ID, outsider.UserID, true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("editor SetShare = %v, want ErrForbidden", err)
	}
	if err := svc.RemoveShare(ctx, editor, col.ID, viewer.UserID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("editor RemoveShare = %v, want ErrForbidden", err)
	}
	if err := svc.Delete(ctx, editor, col.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("editor Delete = %v, want ErrForbidden", err)
	}

	// Read-only viewer and outsider cannot mutate entries.
	for _, actor := range []Actor{viewer, outsider} {
		if _, err := svc.AddItems(ctx, actor, col.ID, []int64{103}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("actor %+v AddItems = %v, want ErrForbidden", actor, err)
		}
		if _, err := svc.RemoveItems(ctx, actor, col.ID, []int64{101}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("actor %+v RemoveItems = %v, want ErrForbidden", actor, err)
		}
		if _, err := svc.ReorderItems(ctx, actor, col.ID, []int64{102, 101}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("actor %+v ReorderItems = %v, want ErrForbidden", actor, err)
		}
	}

	// Editor succeeds on AddItems / ReorderItems / RemoveItems while share is active.
	added, err := svc.AddItems(ctx, editor, col.ID, []int64{103})
	if err != nil || len(added.Entries) != 3 {
		t.Fatalf("editor AddItems = (%+v, %v)", added, err)
	}
	reordered, err := svc.ReorderItems(ctx, editor, col.ID, []int64{103, 101})
	if err != nil || reordered.Entries[0].ItemID != 103 {
		t.Fatalf("editor ReorderItems = (%+v, %v)", reordered, err)
	}
	removed, err := svc.RemoveItems(ctx, editor, col.ID, []int64{102})
	if err != nil || len(removed.Entries) != 2 {
		t.Fatalf("editor RemoveItems = (%+v, %v)", removed, err)
	}

	// Concurrent revocation race: owner revokes editor's share right as editor's
	// AddItems arrives before taking the row lock -> must fail with ErrForbidden
	// and leave entries unchanged!
	repo.beforeEditHook = func() {
		if rErr := svc.RemoveShare(ctx, owner, col.ID, editor.UserID); rErr != nil {
			t.Errorf("concurrent RemoveShare: %v", rErr)
		}
	}
	if _, err := svc.AddItems(ctx, editor, col.ID, []int64{999}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("AddItems after concurrent share revocation = %v, want ErrForbidden", err)
	}
	if gotLen := len(repo.cols[col.ID].Entries); gotLen != 2 {
		t.Fatalf("entries mutated despite concurrent revocation: len=%d, want 2", gotLen)
	}

	// Admin can delete atomically.
	if err := svc.Delete(ctx, admin, col.ID); err != nil {
		t.Fatalf("admin Delete: %v", err)
	}

	// Every single mutator must have bypassed pre-tx GetDetail completely (0 TOCTOU calls).
	if repo.getDetailCalls != 0 {
		t.Fatalf("GetDetail called %d times during atomic mutations, want 0", repo.getDetailCalls)
	}
	if repo.deleteAuthCalls == 0 || repo.addItemsAuthCalls == 0 || repo.removeItemsAuthCalls == 0 ||
		repo.reorderAuthCalls == 0 || repo.setShareAuthCalls == 0 || repo.removeShareAuthCalls == 0 {
		t.Fatalf("expected all 6 atomic mutators exercised: del=%d add=%d rem=%d reord=%d setSh=%d remSh=%d",
			repo.deleteAuthCalls, repo.addItemsAuthCalls, repo.removeItemsAuthCalls,
			repo.reorderAuthCalls, repo.setShareAuthCalls, repo.removeShareAuthCalls)
	}
}

