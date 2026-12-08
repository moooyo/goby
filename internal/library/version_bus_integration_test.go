package library

import (
	"context"
	"testing"
	"time"
)

func TestStoreVersionBusWriteThroughAndCloseReset(t *testing.T) {
	ctx, _, store, root, _ := libraryIntegrationStore(t, &libraryFixtureProber{})

	bus := store.VersionBus()
	if bus == nil {
		t.Fatal("Store.VersionBus() returned nil on initialized store")
	}

	beforeMetrics := store.Metrics().VersionBus
	beforeGlobal, stable := bus.GlobalCatalogVersion()
	if !stable {
		t.Fatal("GlobalCatalogVersion not stable before writes")
	}

	// 1. Library creation commits a CollectionFolder change (GlobalCatalog + Library).
	created, err := store.CreateLibrary(ctx, "VersionBus Movies", "movies", []string{root})
	if err != nil {
		t.Fatalf("CreateLibrary: %v", err)
	}
	afterCreate := store.Metrics().VersionBus
	if afterCreate.GlobalCatalogCommits != beforeMetrics.GlobalCatalogCommits+1 {
		t.Fatalf("GlobalCatalogCommits after CreateLibrary = %d, want %d",
			afterCreate.GlobalCatalogCommits, beforeMetrics.GlobalCatalogCommits+1)
	}
	if afterCreate.LibraryCommits != beforeMetrics.LibraryCommits+1 {
		t.Fatalf("LibraryCommits after CreateLibrary = %d, want %d",
			afterCreate.LibraryCommits, beforeMetrics.LibraryCommits+1)
	}
	afterGlobal, stable := bus.GlobalCatalogVersion()
	if !stable || afterGlobal <= beforeGlobal {
		t.Fatalf("GlobalCatalogVersion did not advance on CreateLibrary: before=%d after=%d stable=%v",
			beforeGlobal, afterGlobal, stable)
	}

	// 2. Owned catalog transaction brackets Commit with VersionBus write fences.
	beforeLibVer, stable := bus.LibraryVersion(created.ID)
	if !stable {
		t.Fatal("LibraryVersion not stable before item commit")
	}
	beforeItemVer, stable := bus.ItemVersion("vb-item-1")
	if !stable {
		t.Fatal("ItemVersion not stable before item commit")
	}

	tx, driver := ownedCompletionObserve(t, ctx, store)
	fencedDuringCommit := false
	driver.beforeCommit = func() {
		_, libStable := bus.LibraryVersion(created.ID)
		_, itemStable := bus.ItemVersion("vb-item-1")
		fencedDuringCommit = !libStable && !itemStable
	}
	if err := recordCatalogChanges(tx,
		CatalogChange{Kind: CatalogUpdated, ItemID: "vb-item-1", LibraryID: created.ID},
		CatalogChange{Kind: CatalogUpdated, ItemID: "vb-item-2", LibraryID: created.ID},
	); err != nil {
		t.Fatalf("recordCatalogChanges: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("tx.Commit: %v", err)
	}
	if !fencedDuringCommit {
		t.Fatal("VersionBus stripes were not fenced during PostgreSQL Commit")
	}
	afterItemCommit := store.Metrics().VersionBus
	if afterItemCommit.LibraryCommits != afterCreate.LibraryCommits+1 ||
		afterItemCommit.ItemCommits != afterCreate.ItemCommits+2 {
		t.Fatalf("metrics after 2-item commit = %+v, want LibraryCommits=%d ItemCommits=%d",
			afterItemCommit, afterCreate.LibraryCommits+1, afterCreate.ItemCommits+2)
	}
	afterLibVer, stable := bus.LibraryVersion(created.ID)
	if !stable || afterLibVer <= beforeLibVer {
		t.Fatalf("LibraryVersion did not advance after commit: before=%d after=%d stable=%v",
			beforeLibVer, afterLibVer, stable)
	}
	afterItemVer, stable := bus.ItemVersion("vb-item-1")
	if !stable || afterItemVer <= beforeItemVer {
		t.Fatalf("ItemVersion did not advance after commit: before=%d after=%d stable=%v",
			beforeItemVer, afterItemVer, stable)
	}

	// 3. Rolled-back owned transaction does not advance VersionBus metrics or versions.
	rbTx := beginCatalogTestTransaction(t, ctx, store)
	if err := recordCatalogChanges(rbTx, CatalogChange{Kind: CatalogUpdated, ItemID: "vb-item-rb", LibraryID: created.ID}); err != nil {
		t.Fatalf("recordCatalogChanges before rollback: %v", err)
	}
	if err := rbTx.Rollback(ctx); err != nil {
		t.Fatalf("rbTx.Rollback: %v", err)
	}
	if got := store.Metrics().VersionBus; got != afterItemCommit {
		t.Fatalf("rolled-back tx changed VersionBus metrics: before=%+v after=%+v", afterItemCommit, got)
	}

	// 4. Store.Close() calls ResetAll() so previously observed versions are invalidated.
	preCloseGlobal, _ := bus.GlobalCatalogVersion()
	preCloseLib, _ := bus.LibraryVersion(created.ID)
	preCloseItem, _ := bus.ItemVersion("vb-item-1")

	closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.Close(closeCtx); err != nil {
		t.Fatalf("store.Close: %v", err)
	}

	postCloseGlobal, stable := bus.GlobalCatalogVersion()
	if !stable || postCloseGlobal <= preCloseGlobal {
		t.Fatalf("Close did not reset GlobalCatalogVersion: before=%d after=%d stable=%v",
			preCloseGlobal, postCloseGlobal, stable)
	}
	postCloseLib, stable := bus.LibraryVersion(created.ID)
	if !stable || postCloseLib <= preCloseLib {
		t.Fatalf("Close did not reset LibraryVersion: before=%d after=%d stable=%v",
			preCloseLib, postCloseLib, stable)
	}
	postCloseItem, stable := bus.ItemVersion("vb-item-1")
	if !stable || postCloseItem <= preCloseItem {
		t.Fatalf("Close did not reset ItemVersion: before=%d after=%d stable=%v",
			preCloseItem, postCloseItem, stable)
	}
}
