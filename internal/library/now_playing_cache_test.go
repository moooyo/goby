package library

import (
	"fmt"
	"sync"
	"testing"
)

func TestNowPlayingCacheClockEvictionNoCliffWipe(t *testing.T) {
	c := &nowPlayingCache{
		subjectCap: 4,
		itemCap:    4,
		imageCap:   4,
	}

	// Fill subjects, items, and images to capacity under (auth=1, catalog=1).
	for i := range 4 {
		c.storeSubject(1, fmt.Sprintf("u%d", i), nowPlayingSubjectEntry{allFolders: true, canPlay: true})
		c.storeItems(1, []Item{{ID: fmt.Sprintf("item-%d", i), LibraryID: "lib-a", Name: fmt.Sprintf("Movie %d", i)}})
		c.storeImages(1,
			map[string]string{fmt.Sprintf("item-%d", i): "lib-a"},
			map[string][]Image{fmt.Sprintf("item-%d", i): {{ImageType: "Primary", Tag: fmt.Sprintf("tag-%d", i)}}},
		)
	}
	if got := c.subjects.len(); got != 4 {
		t.Fatalf("subjects len = %d, want 4", got)
	}
	if got := c.items.len(); got != 4 {
		t.Fatalf("items len = %d, want 4", got)
	}
	if got := c.images.len(); got != 4 {
		t.Fatalf("images len = %d, want 4", got)
	}

	// Touch u0, item-0, and item-1 via lookups so they get Clock second-chance bits.
	if _, items, auth, cat, ok := c.lookupItemsCandidate("u0", []string{"item-0", "item-1"}); !ok || auth != 1 || cat != 1 || len(items) != 2 {
		t.Fatalf("lookupItemsCandidate hot touch = (len=%d auth=%d cat=%d ok=%v)", len(items), auth, cat, ok)
	}
	if imgs, auth, cat, ok := c.lookupImagesCandidate("u0", []string{"item-0", "item-1"}); !ok || auth != 1 || cat != 1 || len(imgs) != 2 {
		t.Fatalf("lookupImagesCandidate hot touch = (len=%d auth=%d cat=%d ok=%v)", len(imgs), auth, cat, ok)
	}

	// Insert new entries under the same epochs: Clock evicts cold entries one by one
	// without wiping the cache; hot entries u0, item-0, item-1 survive.
	c.storeSubject(1, "u4", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	c.storeItems(1, []Item{{ID: "item-4", LibraryID: "lib-a", Name: "Movie 4"}})
	c.storeImages(1,
		map[string]string{"item-4": "lib-a"},
		map[string][]Image{"item-4": {{ImageType: "Primary", Tag: "tag-4"}}},
	)

	if got := c.subjects.len(); got != 4 {
		t.Fatalf("subjects len after eviction = %d, want exact cap 4 (no cliff wipe)", got)
	}
	if got := c.items.len(); got != 4 {
		t.Fatalf("items len after eviction = %d, want exact cap 4 (no cliff wipe)", got)
	}
	if got := c.images.len(); got != 4 {
		t.Fatalf("images len after eviction = %d, want exact cap 4 (no cliff wipe)", got)
	}

	// Hot subject u0 and hot items/images item-0, item-1, plus newly inserted item-4 must hit.
	if _, items, _, _, ok := c.lookupItemsCandidate("u0", []string{"item-0", "item-1", "item-4"}); !ok || len(items) != 3 {
		t.Fatalf("hot items were unexpectedly wiped: len=%d ok=%v", len(items), ok)
	}
	if imgs, _, _, ok := c.lookupImagesCandidate("u0", []string{"item-0", "item-1", "item-4"}); !ok || len(imgs) != 3 {
		t.Fatalf("hot images were unexpectedly wiped: len=%d ok=%v", len(imgs), ok)
	}

	// Cold entries u1, item-2 should have been evicted.
	if _, _, _, _, ok := c.lookupItemsCandidate("u1", []string{"item-0"}); ok {
		t.Fatal("cold subject u1 should have been evicted")
	}
	if _, _, _, _, ok := c.lookupItemsCandidate("u0", []string{"item-2"}); ok {
		t.Fatal("cold item-2 should have been evicted")
	}
	if _, _, _, ok := c.lookupImagesCandidate("u0", []string{"item-2"}); ok {
		t.Fatal("cold image item-2 should have been evicted")
	}
}

func TestNowPlayingCacheDefaultCapsStayBoundedWithoutCliffWipe(t *testing.T) {
	var c nowPlayingCache

	for i := range nowPlayingSubjectCacheCap + 25 {
		c.storeSubject(1, fmt.Sprintf("u-%d", i), nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	}
	if got := c.subjects.len(); got != nowPlayingSubjectCacheCap {
		t.Fatalf("subjects len = %d, want %d", got, nowPlayingSubjectCacheCap)
	}

	itemsBatch := make([]Item, 0, nowPlayingItemCacheCap+25)
	for i := range nowPlayingItemCacheCap + 25 {
		itemsBatch = append(itemsBatch, Item{ID: fmt.Sprintf("i-%d", i), LibraryID: "lib-a"})
	}
	c.storeItems(1, itemsBatch)
	if got := c.items.len(); got != nowPlayingItemCacheCap {
		t.Fatalf("items len = %d, want %d", got, nowPlayingItemCacheCap)
	}

	itemLibs := make(map[string]string, nowPlayingImageCacheCap+25)
	for i := range nowPlayingImageCacheCap + 25 {
		itemLibs[fmt.Sprintf("img-%d", i)] = "lib-a"
	}
	c.storeImages(1, itemLibs, nil)
	if got := c.images.len(); got != nowPlayingImageCacheCap {
		t.Fatalf("images len = %d, want %d", got, nowPlayingImageCacheCap)
	}

	c.clear()
	if c.subjects.len() != 0 || c.items.len() != 0 || c.images.len() != 0 {
		t.Fatalf("clear() did not empty bounded caches: subjects=%d items=%d images=%d",
			c.subjects.len(), c.items.len(), c.images.len())
	}
}

func TestNowPlayingCacheEpochInvalidationAndFiltering(t *testing.T) {
	var c nowPlayingCache

	c.storeSubject(2, "restricted", nowPlayingSubjectEntry{
		allFolders: false,
		canPlay:    false,
		folders:    []string{"lib-a"},
	})
	c.storeSubject(2, "admin", nowPlayingSubjectEntry{
		allFolders: true,
		canPlay:    true,
	})
	c.storeItems(5, []Item{
		{ID: "a1", LibraryID: "lib-a", Name: "Allowed"},
		{ID: "b1", LibraryID: "lib-b", Name: "Hidden"},
		{ID: "theme1", LibraryID: "lib-a", ThemeKind: "music"},
		{ID: "extra1", LibraryID: "lib-a", ExtraKind: "trailer"},
		{ID: "col1", LibraryID: collectionLibraryID},
	})
	c.storeImages(5,
		map[string]string{"a1": "lib-a", "b1": "lib-b", "col1": collectionLibraryID},
		map[string][]Image{
			"a1": {{ImageType: "Primary", Tag: "ta1"}},
			"b1": {{ImageType: "Primary", Tag: "tb1"}},
		},
	)

	// Ineligible items must not be cached.
	if c.items.len() != 2 || c.images.len() != 2 {
		t.Fatalf("unexpected cached counts: items=%d images=%d, want 2, 2", c.items.len(), c.images.len())
	}

	// Folder filtering and CanPlay cloning apply per subject.
	_, restrictedItems, auth, cat, ok := c.lookupItemsCandidate("restricted", []string{"a1", "b1"})
	if !ok || auth != 2 || cat != 5 || len(restrictedItems) != 1 || restrictedItems[0].ID != "a1" || restrictedItems[0].CanPlay {
		t.Fatalf("restricted lookup = (items=%+v auth=%d cat=%d ok=%v)", restrictedItems, auth, cat, ok)
	}
	_, adminItems, _, _, ok := c.lookupItemsCandidate("admin", []string{"a1", "b1"})
	if !ok || len(adminItems) != 2 || !adminItems[0].CanPlay || !adminItems[1].CanPlay {
		t.Fatalf("admin lookup = (items=%+v ok=%v)", adminItems, ok)
	}
	restrictedImgs, _, _, ok := c.lookupImagesCandidate("restricted", []string{"a1", "b1"})
	if !ok || len(restrictedImgs) != 1 || len(restrictedImgs["a1"]) != 1 {
		t.Fatalf("restricted images = (%+v ok=%v)", restrictedImgs, ok)
	}

	// Stale lower epochs must be ignored.
	c.storeSubject(1, "stale-user", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	c.storeItems(4, []Item{{ID: "stale-item", LibraryID: "lib-a"}})
	c.storeImages(4, map[string]string{"stale-img": "lib-a"}, nil)
	if c.subjects.len() != 2 || c.items.len() != 2 || c.images.len() != 2 {
		t.Fatalf("stale epoch writes mutated cache: subjects=%d items=%d images=%d",
			c.subjects.len(), c.items.len(), c.images.len())
	}

	// Advancing authEpoch resets subjects only; items and images survive.
	c.storeSubject(3, "fresh-user", nowPlayingSubjectEntry{allFolders: true, canPlay: true})
	if c.subjects.len() != 1 || c.items.len() != 2 || c.images.len() != 2 {
		t.Fatalf("authEpoch bump had wrong scope: subjects=%d items=%d images=%d",
			c.subjects.len(), c.items.len(), c.images.len())
	}
	if _, _, _, _, ok := c.lookupItemsCandidate("admin", []string{"a1"}); ok {
		t.Fatal("stale subject survived authEpoch bump")
	}
	if _, items, auth, cat, ok := c.lookupItemsCandidate("fresh-user", []string{"a1"}); !ok || auth != 3 || cat != 5 || len(items) != 1 {
		t.Fatalf("fresh-user lookup after authEpoch bump = (len=%d auth=%d cat=%d ok=%v)", len(items), auth, cat, ok)
	}

	// Advancing catalogEpoch resets items and images; subjects survive.
	c.storeItems(6, []Item{{ID: "a2", LibraryID: "lib-a"}})
	if c.subjects.len() != 1 || c.items.len() != 1 || c.images.len() != 0 {
		t.Fatalf("catalogEpoch bump had wrong scope: subjects=%d items=%d images=%d",
			c.subjects.len(), c.items.len(), c.images.len())
	}
	if _, _, _, _, ok := c.lookupItemsCandidate("fresh-user", []string{"a1"}); ok {
		t.Fatal("stale item survived catalogEpoch bump")
	}
	if _, _, _, ok := c.lookupImagesCandidate("fresh-user", []string{"a1"}); ok {
		t.Fatal("stale image survived catalogEpoch bump")
	}
	if _, items, auth, cat, ok := c.lookupItemsCandidate("fresh-user", []string{"a2"}); !ok || auth != 3 || cat != 6 || len(items) != 1 {
		t.Fatalf("fresh-user lookup after catalogEpoch bump = (len=%d auth=%d cat=%d ok=%v)", len(items), auth, cat, ok)
	}
}

func TestNowPlayingCacheConcurrentRaceSafety(t *testing.T) {
	c := &nowPlayingCache{
		subjectCap: 32,
		itemCap:    64,
		imageCap:   64,
	}

	var wg sync.WaitGroup
	// Concurrent readers holding c.mu.RLock() and calling boundedCache.get()
	// (which atomically sets Clock visited bits) alongside writers causing
	// Clock evictions and periodic epoch bumps.
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 400 {
				userID := fmt.Sprintf("u-%d", (id*17+i)%48)
				itemA := fmt.Sprintf("item-%d", (id*31+i)%96)
				itemB := fmt.Sprintf("item-%d", (id*31+i+1)%96)
				_, _, _, _, _ = c.lookupItemsCandidate(userID, []string{itemA, itemB})
				_, _, _, _ = c.lookupImagesCandidate(userID, []string{itemA, itemB})
				_, _ = c.observedEpochs()
			}
		}(g)
	}
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 400 {
				authEpoch := int64(1 + i/100)
				catEpoch := int64(1 + i/80)
				c.observeEpochs(authEpoch, catEpoch)
				userID := fmt.Sprintf("u-%d", (id*13+i)%48)
				c.storeSubject(authEpoch, userID, nowPlayingSubjectEntry{
					allFolders: i%2 == 0,
					canPlay:    true,
					folders:    []string{"lib-a"},
				})
				itemID := fmt.Sprintf("item-%d", (id*29+i)%96)
				c.storeItems(catEpoch, []Item{{ID: itemID, LibraryID: "lib-a", Name: itemID}})
				c.storeImages(catEpoch,
					map[string]string{itemID: "lib-a"},
					map[string][]Image{itemID: {{ImageType: "Primary", Tag: itemID}}},
				)
			}
		}(g)
	}
	wg.Wait()

	if c.subjects.len() > 32 || c.items.len() > 64 || c.images.len() > 64 {
		t.Fatalf("concurrent cache exceeded bounds: subjects=%d items=%d images=%d",
			c.subjects.len(), c.items.len(), c.images.len())
	}
}
