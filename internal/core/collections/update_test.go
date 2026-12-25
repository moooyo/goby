package collections

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type memCollectionRepo struct {
	cols   map[int64]CollectionDetail
	nextID int64
}

func newMemCollectionRepo() *memCollectionRepo {
	return &memCollectionRepo{cols: make(map[int64]CollectionDetail)}
}

func (r *memCollectionRepo) Create(_ context.Context, col Collection, _ []int64) (Collection, error) {
	r.nextID++
	col.ID = r.nextID
	r.cols[col.ID] = CollectionDetail{Collection: col}
	return col, nil
}

func (r *memCollectionRepo) GetDetail(_ context.Context, id int64) (CollectionDetail, error) {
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
	updateAuthCalls int
}

func (r *txMemCollectionRepo) UpdateAuthorized(_ context.Context, actor Actor, id int64, input UpdateInput, now time.Time) (Collection, error) {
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
