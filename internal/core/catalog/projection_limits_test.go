package catalog

import "testing"

func TestProjectionSummaryBoundsDistinctKeys(t *testing.T) {
	a := newProjectionAccumulator()
	a.recordEntry(SearchOutboxEntry{Op: SearchOutboxOpUpsertItem, LibraryID: 1, ItemIDs: []int64{10}})
	for i := int64(1); i <= maxProjectionKeys+1000; i++ {
		a.recordEntry(SearchOutboxEntry{Op: SearchOutboxOpInvalidate, LibraryID: 2, ItemIDs: []int64{i}, AssetIDs: []int64{i}, AffectedUserIDs: []int64{i}})
	}
	b := a.build(false, false)
	if len(b.Libraries) != 2 || b.FullReset || len(b.Libraries[0].UpsertedItemIDs) != 1 || !b.InvalidateAllUsers || len(b.AffectedUserIDs) != 0 {
		t.Fatalf("scope: libraries=%d allUsers=%t", len(b.Libraries), b.InvalidateAllUsers)
	}
	if l := b.Libraries[1]; !l.LibraryOnly || l.AssetOnly || len(l.InvalidatedItems)+len(l.AssetIDs) != 0 || len(b.AssetIDs) > maxProjectionKeys {
		t.Fatal("oversized delta not promoted to library-wide invalidation")
	}
	a.recordEntry(SearchOutboxEntry{Op: SearchOutboxOpDeleteLibrary, LibraryID: 2})
	if !a.build(false, false).Libraries[1].Deleted {
		t.Fatal("lost delete after promotion")
	}
}

func TestProjectionRepeatedEditsStayTargeted(t *testing.T) {
	a := newProjectionAccumulator()
	for range maxProjectionKeys * 2 {
		a.recordEntry(SearchOutboxEntry{Op: SearchOutboxOpUpsertItem, LibraryID: 1, ItemIDs: []int64{1}, AssetIDs: []int64{2}})
	}
	if l := a.build(false, false).Libraries[0]; l.LibraryOnly || len(l.UpsertedItemIDs) != 1 || len(l.AssetIDs) != 1 {
		t.Fatal("duplicate edits inflated the summary")
	}
}
