package library

import (
	"context"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5"
)

const (
	nowPlayingSubjectCacheCap = 2048
	nowPlayingItemCacheCap    = 4096
	nowPlayingImageCacheCap   = 4096
)

const readAuthAndCatalogFenceSQL = `SELECT
	(SELECT last_value FROM runtime_invalidation_epochs_auth_epoch_seq),
	(SELECT last_value FROM runtime_invalidation_epochs_catalog_epoch_seq),
	(pg_snapshot_xmin(pg_current_snapshot())::text = pg_snapshot_xmax(pg_current_snapshot())::text)`

type nowPlayingSubjectEntry struct {
	allFolders bool
	canPlay    bool
	folders    []string
}

type nowPlayingItemEntry struct {
	item Item
}

type nowPlayingImageEntry struct {
	libraryID string
	images    []Image
}

// nowPlayingCache is a linearizable, factored (auth_epoch, catalog_epoch) cache
// for unrestricted NowPlaying item projections and item artwork tags. Entries
// are populated only when pg_snapshot_xmin == pg_snapshot_xmax before and after
// loading and both epochs remain unchanged across the load; every hit verifies
// the live sequence epochs before returning.
type nowPlayingCache struct {
	mu              sync.RWMutex
	observedAuth    int64
	observedCatalog int64
	authEpoch       int64
	catalogEpoch    int64
	subjectCap      int
	itemCap         int
	imageCap        int
	subjects        boundedCache[string, nowPlayingSubjectEntry]
	items           boundedCache[string, nowPlayingItemEntry]
	images          boundedCache[string, nowPlayingImageEntry]
}

func (c *nowPlayingCache) subjectLimit() int {
	if c.subjectCap > 0 {
		return c.subjectCap
	}
	return nowPlayingSubjectCacheCap
}

func (c *nowPlayingCache) itemLimit() int {
	if c.itemCap > 0 {
		return c.itemCap
	}
	return nowPlayingItemCacheCap
}

func (c *nowPlayingCache) imageLimit() int {
	if c.imageCap > 0 {
		return c.imageCap
	}
	return nowPlayingImageCacheCap
}

func (c *nowPlayingCache) clear() {
	c.mu.Lock()
	c.observedAuth = 0
	c.observedCatalog = 0
	c.authEpoch = 0
	c.catalogEpoch = 0
	c.subjects.clear()
	c.items.clear()
	c.images.clear()
	c.mu.Unlock()
}

func (c *nowPlayingCache) observedEpochs() (int64, int64) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.observedAuth, c.observedCatalog
}

func (c *nowPlayingCache) observeEpochs(authEpoch, catalogEpoch int64) {
	if authEpoch <= 0 || catalogEpoch <= 0 {
		return
	}
	c.mu.Lock()
	if authEpoch > c.observedAuth {
		c.observedAuth = authEpoch
	}
	if catalogEpoch > c.observedCatalog {
		c.observedCatalog = catalogEpoch
	}
	c.mu.Unlock()
}

func (c *nowPlayingCache) lookupItemsCandidate(userID string, ids []string) (nowPlayingSubjectEntry, []Item, int64, int64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.authEpoch == 0 || c.catalogEpoch == 0 || len(ids) == 0 {
		return nowPlayingSubjectEntry{}, nil, 0, 0, false
	}
	subj, ok := c.subjects.get(userID)
	if !ok {
		return nowPlayingSubjectEntry{}, nil, 0, 0, false
	}
	out := make([]Item, 0, len(ids))
	for _, id := range ids {
		entry, found := c.items.get(id)
		if !found {
			return nowPlayingSubjectEntry{}, nil, 0, 0, false
		}
		if !subj.allFolders && !slices.Contains(subj.folders, entry.item.LibraryID) {
			continue
		}
		cloned := cloneNowPlayingItem(entry.item, subj.canPlay)
		out = append(out, cloned)
	}
	return subj, out, c.authEpoch, c.catalogEpoch, true
}

func (c *nowPlayingCache) lookupImagesCandidate(userID string, ids []string) (map[string][]Image, int64, int64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.authEpoch == 0 || c.catalogEpoch == 0 || len(ids) == 0 {
		return nil, 0, 0, false
	}
	subj, ok := c.subjects.get(userID)
	if !ok {
		return nil, 0, 0, false
	}
	out := make(map[string][]Image, len(ids))
	for _, id := range ids {
		entry, found := c.images.get(id)
		if !found {
			return nil, 0, 0, false
		}
		if !subj.allFolders && !slices.Contains(subj.folders, entry.libraryID) {
			continue
		}
		if len(entry.images) > 0 {
			out[id] = slices.Clone(entry.images)
		}
	}
	return out, c.authEpoch, c.catalogEpoch, true
}

func (c *nowPlayingCache) storeSubject(authEpoch int64, userID string, entry nowPlayingSubjectEntry) {
	if authEpoch <= 0 || userID == "" {
		return
	}
	stored := nowPlayingSubjectEntry{
		allFolders: entry.allFolders,
		canPlay:    entry.canPlay,
		folders:    slices.Clone(entry.folders),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if authEpoch < c.authEpoch {
		return
	}
	if authEpoch > c.authEpoch {
		c.authEpoch = authEpoch
		c.subjects.clear()
	}
	c.subjects.put(c.subjectLimit(), userID, stored)
}

func (c *nowPlayingCache) storeItems(catalogEpoch int64, items []Item) {
	if catalogEpoch <= 0 || len(items) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if catalogEpoch < c.catalogEpoch {
		return
	}
	if catalogEpoch > c.catalogEpoch {
		c.catalogEpoch = catalogEpoch
		c.items.clear()
		c.images.clear()
	}
	limit := c.itemLimit()
	for _, item := range items {
		if item.ID == "" || item.ThemeKind != "" || item.ExtraKind != "" || item.Collection != nil ||
			item.LibraryID == collectionLibraryID || item.UserData != nil {
			continue
		}
		c.items.put(limit, item.ID, nowPlayingItemEntry{item: cloneNowPlayingItem(item, false)})
	}
}

func (c *nowPlayingCache) storeImages(catalogEpoch int64, itemLibraries map[string]string, images map[string][]Image) {
	if catalogEpoch <= 0 || len(itemLibraries) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if catalogEpoch < c.catalogEpoch {
		return
	}
	if catalogEpoch > c.catalogEpoch {
		c.catalogEpoch = catalogEpoch
		c.items.clear()
		c.images.clear()
	}
	limit := c.imageLimit()
	for id, libID := range itemLibraries {
		if id == "" || libID == "" || libID == collectionLibraryID {
			continue
		}
		c.images.put(limit, id, nowPlayingImageEntry{
			libraryID: libID,
			images:    slices.Clone(images[id]),
		})
	}
}

func cloneNowPlayingItem(src Item, canPlay bool) Item {
	dst := src
	dst.CanPlay = canPlay
	if len(src.Subtitles) > 0 {
		dst.Subtitles = slices.Clone(src.Subtitles)
	}
	if len(src.BitmapSubtitles) > 0 {
		dst.BitmapSubtitles = slices.Clone(src.BitmapSubtitles)
	}
	if len(src.bitmapSubtitleFacts) > 0 {
		dst.bitmapSubtitleFacts = slices.Clone(src.bitmapSubtitleFacts)
	}
	if len(src.DetectedCredits) > 0 {
		dst.DetectedCredits = slices.Clone(src.DetectedCredits)
	}
	return dst
}

func (s *Store) readAuthAndCatalogFence(ctx context.Context) (int64, int64, bool) {
	if s == nil || s.pool == nil {
		return 0, 0, false
	}
	var authEpoch, catEpoch int64
	var stable bool
	var row pgx.Row
	if usePoolCachedStatement(s.pool) {
		row = s.pool.QueryRow(ctx, readAuthAndCatalogFenceSQL, pgx.QueryExecModeCacheStatement)
	} else {
		row = s.pool.QueryRow(ctx, readAuthAndCatalogFenceSQL)
	}
	if err := row.Scan(&authEpoch, &catEpoch, &stable); err != nil {
		return 0, 0, false
	}
	return authEpoch, catEpoch, stable
}

func (s *Store) readCurrentAuthAndCatalogEpochs(ctx context.Context) (int64, int64, bool) {
	if s == nil || s.pool == nil {
		return 0, 0, false
	}
	authEpoch, catEpoch, err := s.readRuntimeEpochsLinearizable(ctx)
	if err != nil {
		return 0, 0, false
	}
	return authEpoch, catEpoch, true
}

func isUnrestrictedAccess(access libraryAccess) bool {
	return access.hasUnrestrictedContentPolicy()
}
