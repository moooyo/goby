package catalog

import (
	"testing"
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
	c.invalidateItems(ids)
	if _, ok := c.Get(1); !ok || c.Len() != 1 || c.EstimatedBytes() != keep {
		t.Fatalf("remaining entries=%d bytes=%d, want one entry of %d bytes", c.Len(), c.EstimatedBytes(), keep)
	}
}

func TestResetRejectsDelayedLatest(t *testing.T) {
	r := NewPGRepository(nil)
	old := r.latestKey([]int64{1}, 12)
	r.storeHomeLatestCache(old, []int64{1}, []ItemSummary{{ID: 1}}, false)
	r.resetHomeLatest()
	fresh := r.latestKey([]int64{1}, 12)
	if old == fresh || r.getHomeLatestCache(fresh) != nil {
		t.Fatal("reset reused a previous flight or page")
	}
	r.storeHomeLatestCache(fresh, []int64{1}, []ItemSummary{{ID: 2}}, false)
	r.storeHomeLatestCache(old, []int64{1}, []ItemSummary{{ID: 1}}, false)
	if got := r.getHomeLatestCache(fresh); got == nil || len(got.items) != 1 || got.items[0].ID != 2 {
		t.Fatalf("late Latest result replaced restored page: %+v", got)
	}
}
