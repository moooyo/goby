package catalog

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type gatedDeliveryRepo struct {
	Repository
	first, release chan struct{}
	reads          atomic.Int32
}

func (r *gatedDeliveryRepo) loadDelivery(ctx context.Context, id int64) (*deliveryProjection, error) {
	n := r.reads.Add(1)
	if n == 1 {
		close(r.first)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.release:
		}
	}
	return &deliveryProjection{policy: ItemSummary{ID: id, LibraryID: 1}, assets: []DeliveryAsset{{ID: int64(n)}}}, nil
}

func TestDeliveryGenerationSeparatesLateLoads(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := &gatedDeliveryRepo{first: make(chan struct{}), release: make(chan struct{})}
	s := NewService(nil, r)
	load := func() int64 {
		var got int64
		err := s.VisitDeliveryAssets(ctx, UserAccess{AllLibraries: true}, 1, func(a DeliveryAsset) bool { got = a.ID; return false })
		if err != nil {
			t.Errorf("delivery: %v", err)
		}
		return got
	}
	done := make(chan int64, 1)
	go func() { done <- load() }()
	select {
	case <-r.first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	s.InvalidateDetail(1)
	got := load()
	close(r.release)
	<-done
	if got != 2 || load() != 2 || r.reads.Load() != 2 {
		t.Fatalf("stale load joined or cached: id=%d reads=%d", got, r.reads.Load())
	}
	if err := s.VisitDeliveryAssets(ctx, UserAccess{}, 1, func(DeliveryAsset) bool { t.Fatal("unauthorized visit"); return false }); !errors.Is(err, ErrForbidden) {
		t.Fatal(err)
	}
}

func TestDeliverySharesDetailCapacityAndExpiry(t *testing.T) {
	now := time.Unix(100, 0)
	c := newDetailCacheWithOptions(16, time.Minute, func() time.Time { return now })
	route := &deliveryProjection{policy: ItemSummary{ID: 1, LibraryID: 1, Tags: []string{"sample"}}, assets: []DeliveryAsset{{ID: 11}}}
	c.publishDelivery(1, route, 0)
	if _, ok := c.Get(1); ok {
		t.Fatal("incomplete detail hit")
	}
	if _, ok := c.GetSummary(1); ok {
		t.Fatal("incomplete summary hit")
	}
	if c.Len() != 1 || c.EstimatedBytes() <= 0 {
		t.Fatal("missing delivery accounting")
	}
	c.Set(&ItemDetail{ItemSummary: ItemSummary{ID: 1, LibraryID: 1, Title: "full"}})
	fullBytes := c.EstimatedBytes()
	now = now.Add(30 * time.Second)
	c.publishDelivery(1, route, 0)
	if d, ok := c.Get(1); !ok || d.Title != "full" || c.Len() != 1 || c.EstimatedBytes() != fullBytes {
		t.Fatal("late load downgraded full entry")
	}
	now = now.Add(30 * time.Second)
	if d, p, _ := c.lookup(1); d != nil || p != nil || c.EstimatedBytes() != 0 {
		t.Fatal("late load extended TTL")
	}
	c.publishDelivery(1, route, 0)
	c.InvalidateLibrary(1)
	c.publishDelivery(1, route, 0)
	if c.Len() != 0 || c.EstimatedBytes() != 0 {
		t.Fatal("stale library generation published")
	}
	c.publishDelivery(1, route, c.ShardEpoch(1))
	c.InvalidateAll()
	if c.Len() != 0 || c.EstimatedBytes() != 0 {
		t.Fatal("projection survived reset")
	}
}
