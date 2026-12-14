package catalog

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchedDetailInvalidation(t *testing.T) {
	c := newDetailCache(4096)
	c.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 1}})
	keep := c.EstimatedBytes()
	ids := []int64{0, -1}
	for id := int64(2); len(ids) < 81; id++ {
		if detailShardIndex(id) != detailShardIndex(1) {
			continue
		}
		c.Set(&ItemDetail{ItemSummary: ItemSummary{ID: id}})
		ids = append(ids, id, id)
	}
	epoch := c.ShardEpoch(1)
	c.invalidateItems(ids)
	c.SetImmutableIfEpoch(&ItemDetail{ItemSummary: ItemSummary{ID: ids[2]}}, epoch)
	if _, ok := c.Get(1); !ok || c.Len() != 1 || c.EstimatedBytes() != keep {
		t.Fatalf("remaining entries=%d bytes=%d, want one entry of %d bytes", c.Len(), c.EstimatedBytes(), keep)
	}
}

func TestResetRejectsDelayedLatest(t *testing.T) {
	r := NewPGRepository(nil)
	old := r.latestKey([]int64{1}, 12)
	r.storeHomeLatestCache(old, []ItemSummary{{ID: 1}}, false)
	r.resetHomeLatest()
	fresh := r.latestKey([]int64{1}, 12)
	if old == fresh || r.getHomeLatestCache(fresh) != nil {
		t.Fatal("reset reused a previous flight or page")
	}
	r.storeHomeLatestCache(fresh, []ItemSummary{{ID: 2}}, false)
	r.storeHomeLatestCache(old, []ItemSummary{{ID: 1}}, false)
	if got := r.getHomeLatestCache(fresh); got == nil || len(got.items) != 1 || got.items[0].ID != 2 {
		t.Fatalf("late Latest result replaced restored page: %+v", got)
	}
}

type resetRepo struct {
	countingDetailRepo
	fail             atomic.Bool
	pause            string
	entered, release chan struct{}
	paused           atomic.Bool
}

func (r *resetRepo) hold(op string) {
	if op == r.pause && r.paused.CompareAndSwap(false, true) {
		close(r.entered)
		<-r.release
	}
}
func (r *resetRepo) ListLibraries(context.Context) ([]LibraryView, error) {
	if r.fail.Load() {
		return nil, errors.New("navigation unavailable")
	}
	name := r.title.Load().(string)
	r.hold("navigation")
	return []LibraryView{{ID: 1, Name: name}}, nil
}
func (r *resetRepo) GetItemDetail(ctx context.Context, id int64) (*ItemDetail, error) {
	d, err := r.countingDetailRepo.GetItemDetail(ctx, id)
	r.hold("detail")
	return d, err
}
func (r *resetRepo) GetItemDetails(ctx context.Context, ids []int64) (map[int64]ItemDetail, error) {
	out := make(map[int64]ItemDetail)
	for _, id := range ids {
		d, err := r.countingDetailRepo.GetItemDetail(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = *d
	}
	r.hold("batch")
	return out, nil
}

func TestResetSeparatesPendingReads(t *testing.T) {
	for _, op := range []string{"navigation", "detail", "batch"} {
		t.Run(op, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			r := &resetRepo{pause: op, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(r.release) })
			defer release()
			r.title.Store("old")
			s := NewService(nil, r)
			u := UserAccess{AllLibraries: true}
			done := make(chan error, 1)
			go func() {
				var err error
				switch op {
				case "navigation":
					_, err = s.ListLibraries(ctx, u)
				case "detail":
					_, err = s.GetDetailStatic(ctx, u, 1)
				case "batch":
					_, err = s.GetDetails(ctx, u, []int64{1, 2})
				}
				done <- err
			}()
			select {
			case <-r.entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			r.title.Store("new")
			if err := s.RefreshAll(ctx); err != nil {
				t.Fatal(err)
			}
			check := func() {
				t.Helper()
				libs, err := s.ListLibraries(ctx, u)
				if err != nil || len(libs) != 1 || libs[0].Name != "new" {
					t.Fatalf("navigation: %+v %v", libs, err)
				}
				d, err := s.GetDetailStatic(ctx, u, 1)
				if err != nil || d.Title != "new" {
					t.Fatalf("detail: %+v %v", d, err)
				}
			}
			check()
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			check()
		})
	}
}

func TestFailedNavigationRefreshClearsStaleReads(t *testing.T) {
	for _, all := range []bool{true, false} {
		r := &resetRepo{}
		r.title.Store("old")
		s := NewService(nil, r)
		ctx := t.Context()
		u := UserAccess{AllLibraries: true}
		if err := s.RefreshAll(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.GetDetailStatic(ctx, u, 1); err != nil {
			t.Fatal(err)
		}
		r.title.Store("new")
		r.fail.Store(true)
		var err error
		if all {
			err = s.RefreshAll(ctx)
		} else {
			err = s.RefreshLibrary(ctx, 1)
		}
		if err == nil {
			t.Fatal("expected navigation failure")
		}
		if _, err := s.ListLibraries(ctx, u); err == nil {
			t.Fatal("served stale library")
		}
		r.fail.Store(false)
		if libs, err := s.ListLibraries(ctx, u); err != nil || len(libs) != 1 || libs[0].Name != "new" {
			t.Fatalf("retry: %+v %v", libs, err)
		}
		if d, err := s.GetDetailStatic(ctx, u, 1); err != nil || d.Title != "new" {
			t.Fatalf("stale detail: %+v %v", d, err)
		}
	}
}
