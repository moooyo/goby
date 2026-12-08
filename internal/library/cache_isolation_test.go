package library

import (
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/cachebus"
)

func TestImageTokenInspectCacheDomainIsolationAndClockEviction(t *testing.T) {
	now := time.Now()
	c := &imageTokenInspectCache{
		sessionCap:    4,
		descriptorCap: 4,
	}

	sessKey := func(name string) imageSessionCacheKey {
		return imageSessionCacheKey{tokenDigest: sha256.Sum256([]byte(name)), localPeer: true}
	}
	descKey := func(itemID string) imageDescriptorCacheKey {
		return imageDescriptorCacheKey{itemID: itemID, imageType: "Primary", index: 0}
	}
	liveSess := func(userID string) imageSessionCacheEntry {
		return imageSessionCacheEntry{
			userID:     userID,
			allFolders: true,
			expiresAt:  now.Add(time.Hour),
			touchDueAt: now.Add(time.Minute),
		}
	}
	descEntry := func(libID, tag string) imageDescriptorCacheEntry {
		return imageDescriptorCacheEntry{
			libraryID: libID,
			image:     Image{ImageType: "Primary", Tag: tag},
		}
	}

	// Populate both sessions and descriptors at (auth=1, cat=1).
	for i := range 4 {
		c.storeSession(1, sessKey(fmt.Sprintf("tok-%d", i)), liveSess(fmt.Sprintf("u-%d", i)))
		c.storeDescriptor(1, descKey(fmt.Sprintf("item-%d", i)), descEntry("lib-a", fmt.Sprintf("tag-%d", i)))
	}
	if c.sessions.len() != 4 || c.descriptors.len() != 4 {
		t.Fatalf("unexpected initial lengths: sessions=%d descriptors=%d", c.sessions.len(), c.descriptors.len())
	}

	// Touch hot entries tok-0 and item-0 so Clock gives them second chance.
	if sess, desc, authEp, catEp, ok := c.lookupCandidates(sessKey("tok-0"), descKey("item-0"), now); !ok ||
		sess.userID != "u-0" || desc.image.Tag != "tag-0" || authEp != 1 || catEp != 1 {
		t.Fatalf("initial hot lookup failed: sess=%+v desc=%+v auth=%d cat=%d ok=%v", sess, desc, authEp, catEp, ok)
	}

	// Inserting past capacity uses Clock eviction without cliff-wiping hot entries.
	c.storeSession(1, sessKey("tok-4"), liveSess("u-4"))
	c.storeDescriptor(1, descKey("item-4"), descEntry("lib-a", "tag-4"))
	if c.sessions.len() != 4 || c.descriptors.len() != 4 {
		t.Fatalf("capacity overflow cliff-wiped entries: sessions=%d descriptors=%d", c.sessions.len(), c.descriptors.len())
	}
	if _, _, _, _, ok := c.lookupCandidates(sessKey("tok-0"), descKey("item-0"), now); !ok {
		t.Fatal("hot session/descriptor evicted on capacity overflow")
	}

	// Advancing authEpoch clears ONLY sessions; descriptors remain intact at catEpoch=1.
	c.storeSession(2, sessKey("tok-new"), liveSess("u-new"))
	if got := c.sessions.len(); got != 1 {
		t.Fatalf("sessions len after authEpoch advance = %d, want 1", got)
	}
	if got := c.descriptors.len(); got != 4 {
		t.Fatalf("authEpoch advance cleared descriptors: len=%d, want 4", got)
	}
	if sess, desc, authEp, catEp, ok := c.lookupCandidates(sessKey("tok-new"), descKey("item-0"), now); !ok ||
		sess.userID != "u-new" || desc.image.Tag != "tag-0" || authEp != 2 || catEp != 1 {
		t.Fatalf("existing descriptor should survive auth churn: sess=%+v desc=%+v auth=%d cat=%d ok=%v", sess, desc, authEp, catEp, ok)
	}
	if _, _, _, _, ok := c.lookupCandidates(sessKey("tok-0"), descKey("item-0"), now); ok {
		t.Fatal("old session from authEpoch=1 survived authEpoch advance")
	}

	// Stale authEpoch write is ignored without disturbing either domain.
	c.storeSession(1, sessKey("tok-stale"), liveSess("u-stale"))
	if c.sessions.len() != 1 || c.descriptors.len() != 4 {
		t.Fatalf("stale auth write mutated cache: sessions=%d descriptors=%d", c.sessions.len(), c.descriptors.len())
	}

	// Advancing catalogEpoch clears ONLY descriptors; sessions remain intact at authEpoch=2.
	c.storeDescriptor(2, descKey("item-new"), descEntry("lib-a", "tag-new"))
	if got := c.descriptors.len(); got != 1 {
		t.Fatalf("descriptors len after catEpoch advance = %d, want 1", got)
	}
	if got := c.sessions.len(); got != 1 {
		t.Fatalf("catEpoch advance cleared sessions: len=%d, want 1", got)
	}
	if sess, desc, authEp, catEp, ok := c.lookupCandidates(sessKey("tok-new"), descKey("item-new"), now); !ok ||
		sess.userID != "u-new" || desc.image.Tag != "tag-new" || authEp != 2 || catEp != 2 {
		t.Fatalf("existing session should survive catalog churn: sess=%+v desc=%+v auth=%d cat=%d ok=%v", sess, desc, authEp, catEp, ok)
	}
	if _, _, _, _, ok := c.lookupCandidates(sessKey("tok-new"), descKey("item-0"), now); ok {
		t.Fatal("old descriptor from catEpoch=1 survived catEpoch advance")
	}

	// clear() empties both domains and resets epochs.
	c.clear()
	if c.sessions.len() != 0 || c.descriptors.len() != 0 || c.authEpoch != 0 || c.catEpoch != 0 {
		t.Fatalf("clear() left residual state: sessions=%d descriptors=%d auth=%d cat=%d",
			c.sessions.len(), c.descriptors.len(), c.authEpoch, c.catEpoch)
	}
}

func TestNowPlayingCacheDomainIsolation(t *testing.T) {
	var c nowPlayingCache

	c.storeSubject(1, "user-1", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	c.storeSubject(1, "user-2", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	c.storeItems(1, []Item{
		{ID: "item-1", LibraryID: "lib-a", Name: "Movie 1"},
		{ID: "item-2", LibraryID: "lib-a", Name: "Movie 2"},
	})
	c.storeImages(1,
		map[string]string{"item-1": "lib-a", "item-2": "lib-a"},
		map[string][]Image{
			"item-1": {{ImageType: "Primary", Tag: "t1"}},
			"item-2": {{ImageType: "Primary", Tag: "t2"}},
		},
	)

	// Auth churn: advancing authEpoch clears ONLY subjects, leaving items and images intact.
	c.storeSubject(2, "user-3", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	if c.subjects.len() != 1 {
		t.Fatalf("subjects len after auth churn = %d, want 1", c.subjects.len())
	}
	if c.items.len() != 2 || c.images.len() != 2 {
		t.Fatalf("auth churn cleared catalog entries: items=%d images=%d, want 2/2", c.items.len(), c.images.len())
	}
	if _, items, authEp, catEp, ok := c.lookupItemsCandidate("user-3", []string{"item-1", "item-2"}); !ok ||
		len(items) != 2 || authEp != 2 || catEp != 1 {
		t.Fatalf("cached items should survive auth churn: len=%d auth=%d cat=%d ok=%v", len(items), authEp, catEp, ok)
	}
	if imgs, authEp, catEp, ok := c.lookupImagesCandidate("user-3", []string{"item-1", "item-2"}); !ok ||
		len(imgs) != 2 || authEp != 2 || catEp != 1 {
		t.Fatalf("cached images should survive auth churn: len=%d auth=%d cat=%d ok=%v", len(imgs), authEp, catEp, ok)
	}

	// Catalog churn: advancing catalogEpoch clears ONLY items and images, leaving subjects intact.
	c.storeItems(2, []Item{{ID: "item-3", LibraryID: "lib-a", Name: "Movie 3"}})
	if c.subjects.len() != 1 {
		t.Fatalf("catalog churn cleared subjects: len=%d, want 1", c.subjects.len())
	}
	if c.items.len() != 1 || c.images.len() != 0 {
		t.Fatalf("catalog churn did not clear old catalog entries cleanly: items=%d images=%d", c.items.len(), c.images.len())
	}
	if _, items, authEp, catEp, ok := c.lookupItemsCandidate("user-3", []string{"item-3"}); !ok ||
		len(items) != 1 || authEp != 2 || catEp != 2 {
		t.Fatalf("cached subject should survive catalog churn: len=%d auth=%d cat=%d ok=%v", len(items), authEp, catEp, ok)
	}

	// Advancing catalogEpoch via storeImages also leaves subjects intact.
	c.storeImages(3,
		map[string]string{"item-4": "lib-a"},
		map[string][]Image{"item-4": {{ImageType: "Primary", Tag: "t4"}}},
	)
	if c.subjects.len() != 1 {
		t.Fatalf("storeImages catalog churn cleared subjects: len=%d, want 1", c.subjects.len())
	}
	if imgs, authEp, catEp, ok := c.lookupImagesCandidate("user-3", []string{"item-4"}); !ok ||
		len(imgs) != 1 || authEp != 2 || catEp != 3 {
		t.Fatalf("cached subject should survive storeImages catalog churn: len=%d auth=%d cat=%d ok=%v", len(imgs), authEp, catEp, ok)
	}
}

func TestItemCapabilityCacheDomainIsolation(t *testing.T) {
	var c itemCapabilityCache

	// Establish initial epoch watermarks and promote both actors and items at (auth=1, cat=1).
	c.observeAndPromoteActor(0, 1, true, "actor-1", &itemCapActorEntry{all: true, canDownloadPolicy: true})
	c.observeAndPromoteItems(0, 1, true, map[string]*itemCapItemEntry{
		"item-1": {found: true, libraryID: "lib-a", canDownloadEligible: true},
	})
	c.observeAndPromoteActor(1, 1, true, "actor-1", &itemCapActorEntry{all: true, canDownloadPolicy: true})
	c.observeAndPromoteItems(1, 1, true, map[string]*itemCapItemEntry{
		"item-1": {found: true, libraryID: "lib-a", canDownloadEligible: true},
		"item-2": {found: true, libraryID: "lib-a", canDownloadEligible: true},
	})
	if c.actors.len() != 1 || c.items.len() != 2 {
		t.Fatalf("unexpected initial counts: actors=%d items=%d", c.actors.len(), c.items.len())
	}

	// Auth churn: deleting stale actor and promoting at auth=2 leaves cached items intact at cat=1.
	c.actors.delete("actor-1")
	c.observeAndPromoteActor(1, 2, true, "actor-2", &itemCapActorEntry{all: true})
	c.observeAndPromoteActor(2, 2, true, "actor-2", &itemCapActorEntry{all: true})
	if c.items.len() != 2 {
		t.Fatalf("auth churn cleared item capability entries: len=%d, want 2", c.items.len())
	}
	if entry, ok := c.items.get("item-1"); !ok || entry.catalogEpoch != 1 {
		t.Fatalf("item-1 lost during auth churn: entry=%+v ok=%v", entry, ok)
	}

	// Catalog churn: deleting stale item and promoting at cat=2 leaves cached actors intact at auth=2.
	c.items.delete("item-1")
	c.observeAndPromoteItems(1, 2, true, map[string]*itemCapItemEntry{
		"item-3": {found: true, libraryID: "lib-a", canDownloadEligible: true},
	})
	c.observeAndPromoteItems(2, 2, true, map[string]*itemCapItemEntry{
		"item-3": {found: true, libraryID: "lib-a", canDownloadEligible: true},
	})
	if c.actors.len() != 1 {
		t.Fatalf("catalog churn cleared actor capability entries: len=%d, want 1", c.actors.len())
	}
	if entry, ok := c.actors.get("actor-2"); !ok || entry.authEpoch != 2 {
		t.Fatalf("actor-2 lost during catalog churn: entry=%+v ok=%v", entry, ok)
	}
}

func TestStoreVersionBusMetricsAndFenceUnit(t *testing.T) {
	// Nil store and nil VersionBus must be completely safe.
	var nilStore *Store
	if got := nilStore.Metrics().VersionBus; got != (cachebus.VersionBusMetrics{}) {
		t.Fatalf("nil store VersionBus metrics = %+v, want zero", got)
	}
	nilStore.notifyCatalogChanges(CatalogNotification{Resync: true})

	zeroStore := &Store{}
	zeroStore.notifyCatalogChanges(CatalogNotification{
		Changes: []CatalogChange{{Kind: CatalogUpdated, ItemID: "i1", LibraryID: "lib1"}},
	})
	if got := zeroStore.Metrics().VersionBus; got != (cachebus.VersionBusMetrics{}) {
		t.Fatalf("store with nil versions returned %+v, want zero", got)
	}

	// Active store with VersionBus: verify batch deduplication, fencing, abort, commit, and ResetAll.
	bus := cachebus.NewVersionBus()
	store := &Store{versions: bus}

	// Empty notification is a no-op.
	store.notifyCatalogChanges(CatalogNotification{})
	if got := store.Metrics().VersionBus; got != (cachebus.VersionBusMetrics{}) {
		t.Fatalf("empty notification bumped VersionBus: %+v", got)
	}

	// Multi-item batch in one library increments LibraryCommits once and ItemCommits per distinct item.
	batch := CatalogNotification{
		Changes: []CatalogChange{
			{Kind: CatalogAdded, ItemID: "item-1", LibraryID: "lib-1"},
			{Kind: CatalogAdded, ItemID: "item-2", LibraryID: "lib-1"},
			{Kind: CatalogUpdated, ItemID: "item-1", LibraryID: "lib-1"},
		},
	}
	beforeLibVer, stable := bus.LibraryVersion("lib-1")
	if !stable {
		t.Fatal("expected stable library version before write")
	}
	beforeItemVer, stable := bus.ItemVersion("item-1")
	if !stable {
		t.Fatal("expected stable item version before write")
	}

	// Two-phase fence: abort must release fence without incrementing versions or commit counters.
	fence := buildCatalogVersionFence(batch)
	fence.begin(bus)
	if _, stable := bus.LibraryVersion("lib-1"); stable {
		t.Fatal("library stripe reported stable while fenced")
	}
	if _, stable := bus.ItemVersion("item-1"); stable {
		t.Fatal("item stripe reported stable while fenced")
	}
	fence.abort(bus)
	afterAbortLib, stable := bus.LibraryVersion("lib-1")
	if !stable || afterAbortLib != beforeLibVer {
		t.Fatalf("abort altered library version: got=(%d,%v) want=(%d,true)", afterAbortLib, stable, beforeLibVer)
	}
	if got := store.Metrics().VersionBus; got != (cachebus.VersionBusMetrics{}) {
		t.Fatalf("abort incremented commit counters: %+v", got)
	}

	// Commit advances versions and increments deduplicated counters.
	fence.begin(bus)
	fence.commit(bus)
	m := store.Metrics().VersionBus
	if m.LibraryCommits != 1 || m.ItemCommits != 2 || m.GlobalCatalogCommits != 0 {
		t.Fatalf("batch commit metrics = %+v, want LibraryCommits=1 ItemCommits=2 GlobalCatalogCommits=0", m)
	}
	afterCommitLib, stable := bus.LibraryVersion("lib-1")
	if !stable || afterCommitLib <= beforeLibVer {
		t.Fatalf("library version did not advance: before=%d after=%d stable=%v", beforeLibVer, afterCommitLib, stable)
	}
	afterCommitItem, stable := bus.ItemVersion("item-1")
	if !stable || afterCommitItem <= beforeItemVer {
		t.Fatalf("item version did not advance: before=%d after=%d stable=%v", beforeItemVer, afterCommitItem, stable)
	}

	// CollectionFolder change advances both GlobalCatalog and Library commits.
	store.notifyCatalogChanges(CatalogNotification{
		Changes: []CatalogChange{{
			Kind: CatalogAdded, ItemID: "lib-2", LibraryID: "lib-2", IsFolder: true, IsCollectionFolder: true,
		}},
	})
	m = store.Metrics().VersionBus
	if m.GlobalCatalogCommits != 1 || m.LibraryCommits != 2 || m.ItemCommits != 2 {
		t.Fatalf("collection folder commit metrics = %+v, want Global=1 Library=2 Item=2", m)
	}

	// Resync notification advances GlobalCatalog commits.
	store.notifyCatalogChanges(CatalogNotification{Resync: true})
	m = store.Metrics().VersionBus
	if m.GlobalCatalogCommits != 2 || m.LibraryCommits != 2 || m.ItemCommits != 2 {
		t.Fatalf("resync commit metrics = %+v, want Global=2 Library=2 Item=2", m)
	}
}
