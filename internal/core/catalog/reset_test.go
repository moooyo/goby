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
	repo := newHomeCacheTestRepo()
	svc := NewService(repo)
	access := UserAccess{UserID: 1, AllLibraries: true}
	key := homeCacheKey{userID: 1, kind: homeKindLatest, allLibs: true, limit: 12, libsHash: hashLibraryIDs([]int64{1, 2})}

	var noPolicy accessPolicyKey
	oldGen := svc.effectiveCatalogGen(access)
	psGen := svc.currentPlaystateGen(access.UserID)
	svc.homeCache.SetSection(key, []int64{1, 2}, noPolicy, oldGen, psGen, []ItemSummary{{ID: 1}})

	if err := svc.RefreshAll(t.Context()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	freshGen := svc.effectiveCatalogGen(access)
	if oldGen == freshGen {
		t.Fatal("RefreshAll did not advance catalog generation")
	}
	if _, hit := svc.homeCache.GetSection(key, []int64{1, 2}, noPolicy, freshGen, psGen); hit {
		t.Fatal("RefreshAll reused a previous cached Latest page")
	}
	svc.homeCache.SetSection(key, []int64{1, 2}, noPolicy, freshGen, psGen, []ItemSummary{{ID: 2}})
	// A delayed write with the pre-reset catalog generation must be rejected.
	svc.homeCache.SetSection(key, []int64{1, 2}, noPolicy, oldGen, psGen, []ItemSummary{{ID: 1}})
	got, hit := svc.homeCache.GetSection(key, []int64{1, 2}, noPolicy, freshGen, psGen)
	if !hit || len(got) != 1 || got[0].ID != 2 {
		t.Fatalf("late Latest result replaced restored page: hit=%v got=%+v", hit, got)
	}
}
