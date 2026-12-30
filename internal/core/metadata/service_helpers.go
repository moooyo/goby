package metadata

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type remoteArtworkCacheKey struct {
	store blob.Store
	url   string
}

type boundedCacheEntry[K comparable, V any] struct {
	key       K
	val       V
	expiresAt time.Time
}

type boundedCache[K comparable, V any] struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	now     func() time.Time
	ll      *list.List
	items   map[K]*list.Element
}

func newBoundedCache[K comparable, V any](maxSize int, ttl time.Duration, now func() time.Time) *boundedCache[K, V] {
	if maxSize <= 0 {
		maxSize = 256
	}
	if now == nil {
		now = time.Now
	}
	return &boundedCache[K, V]{
		maxSize: maxSize,
		ttl:     ttl,
		now:     now,
		ll:      list.New(),
		items:   make(map[K]*list.Element, min(maxSize, 64)),
	}
}

func (c *boundedCache[K, V]) Get(key K) (V, bool) {
	var zero V
	if c == nil {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return zero, false
	}
	ent := elem.Value.(*boundedCacheEntry[K, V])
	if c.ttl > 0 && !c.now().Before(ent.expiresAt) {
		c.ll.Remove(elem)
		delete(c.items, key)
		return zero, false
	}
	c.ll.MoveToFront(elem)
	return ent.val, true
}

func (c *boundedCache[K, V]) Put(key K, val V) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var exp time.Time
	if c.ttl > 0 {
		exp = c.now().Add(c.ttl)
	}
	if elem, ok := c.items[key]; ok {
		ent := elem.Value.(*boundedCacheEntry[K, V])
		ent.val = val
		ent.expiresAt = exp
		c.ll.MoveToFront(elem)
		return
	}
	if c.ll.Len() >= c.maxSize {
		if back := c.ll.Back(); back != nil {
			old := back.Value.(*boundedCacheEntry[K, V])
			c.ll.Remove(back)
			delete(c.items, old.key)
		}
	}
	elem := c.ll.PushFront(&boundedCacheEntry[K, V]{
		key:       key,
		val:       val,
		expiresAt: exp,
	})
	c.items[key] = elem
}

func (s *Service) wireRemoteArtworkCache(
	req *ProviderMetadataRequest,
	artworkLocked bool,
) (cachedSlotKeys map[string]string, downloadedURLs map[string]string) {
	if artworkLocked || s == nil {
		return nil, nil
	}
	artStore := s.scrapedArtworkStore()
	if artStore == nil {
		return nil, nil
	}
	cachedSlotKeys = make(map[string]string, 2)
	downloadedURLs = make(map[string]string, 2)
	req.ResolveCachedArtwork = func(slot, remoteURL string) bool {
		normSlot := strings.ToLower(strings.TrimSpace(slot))
		if normSlot == "" || remoteURL == "" {
			return false
		}
		if key, ok := s.remoteArtCache.Get(remoteArtworkCacheKey{store: artStore, url: remoteURL}); ok && blob.IsValidKey(key) {
			cachedSlotKeys[normSlot] = key
			return true
		}
		return false
	}
	req.ReportDownloadedArtwork = func(slot, remoteURL string) {
		normSlot := strings.ToLower(strings.TrimSpace(slot))
		if normSlot == "" || remoteURL == "" {
			return
		}
		downloadedURLs[normSlot] = remoteURL
	}
	return cachedSlotKeys, downloadedURLs
}

// RunScraper fetches remote metadata and artwork from providerName and merges it
// into itemID while strictly respecting admin field locks.
func (s *Service) RunScraper(
	ctx context.Context,
	itemID int64,
	providerName string,
	req ScrapeRequest,
) (StoredMetadata, error) {
	if err := ctx.Err(); err != nil {
		return StoredMetadata{}, err
	}
	if itemID <= 0 {
		return StoredMetadata{}, ErrInvalidItemID
	}
	if err := s.ensureRepo(); err != nil {
		return StoredMetadata{}, err
	}

	key := strings.ToLower(strings.TrimSpace(providerName))
	s.mu.RLock()
	provider, ok := s.providers[key]
	s.mu.RUnlock()
	if !ok || provider == nil {
		return StoredMetadata{}, fmt.Errorf("%w: %q", ErrUnknownProvider, providerName)
	}

	var (
		existing          StoredMetadata
		parentExternalIDs map[string]string
		hasParentPrecheck bool
		err               error
	)
	if prechecker, ok := s.repo.(ScrapePrecheckReader); ok {
		pre, preErr := prechecker.GetScrapePrecheck(ctx, itemID)
		if preErr != nil {
			if !errors.Is(preErr, ErrNotFound) {
				return StoredMetadata{}, preErr
			}
			existing = StoredMetadata{ItemID: itemID}
		} else {
			existing = StoredMetadata{
				ItemID:       itemID,
				LockedFields: pre.LockedFields,
				Canonical: metacodec.CanonicalMetadata{
					Kind:        pre.Kind,
					Title:       pre.Title,
					ReleaseYear: pre.ReleaseYear,
					Artwork:     pre.Artwork,
					ExternalIDs: pre.ExternalIDs,
				},
			}
			parentExternalIDs = pre.ParentExternalIDs
			hasParentPrecheck = true
		}
	} else {
		existing, err = s.loadOrEmpty(ctx, itemID)
		if err != nil {
			return StoredMetadata{}, err
		}
	}

	if req.ItemID == 0 {
		req.ItemID = itemID
	}
	if req.Kind == "" {
		req.Kind = existing.Canonical.Kind
	}
	if req.Title == "" {
		req.Title = existing.Canonical.Title
	}
	if req.ReleaseYear == 0 {
		req.ReleaseYear = existing.Canonical.ReleaseYear
	}
	if len(existing.Canonical.ExternalIDs) > 0 {
		if len(req.ExternalIDs) == 0 {
			req.ExternalIDs = maps.Clone(existing.Canonical.ExternalIDs)
		} else {
			merged := maps.Clone(req.ExternalIDs)
			for k, v := range existing.Canonical.ExternalIDs {
				if lookupExternalID(merged, k) == "" && strings.TrimSpace(v) != "" {
					merged[k] = v
				}
			}
			req.ExternalIDs = merged
		}
	}

	// For episode and season scrapes, reuse the parent series' TMDB ID directly
	// from catalog_item_external_ids so providers skip redundant /search/tv calls.
	kindNorm := strings.ToLower(strings.TrimSpace(req.Kind))
	if (kindNorm == metacodec.KindEpisode || kindNorm == metacodec.KindSeason) &&
		lookupExternalID(req.ExternalIDs, "tmdb_series") == "" {
		var parentIDs map[string]string
		if hasParentPrecheck {
			parentIDs = parentExternalIDs
		} else if resolver, ok := s.repo.(ParentSeriesExternalIDResolver); ok {
			if resolved, parentErr := resolver.GetParentSeriesExternalIDs(ctx, itemID); parentErr == nil {
				parentIDs = resolved
			}
		}
		if len(parentIDs) > 0 {
			seriesTMDB := lookupExternalID(parentIDs, "tmdb", "tmdb_series")
			parentIMDb := lookupExternalID(parentIDs, "imdb")
			if seriesTMDB != "" || (parentIMDb != "" && lookupExternalID(req.ExternalIDs, "imdb") == "") {
				mergedIDs := maps.Clone(req.ExternalIDs)
				if mergedIDs == nil {
					mergedIDs = make(map[string]string, 2)
				}
				if seriesTMDB != "" {
					mergedIDs["tmdb_series"] = seriesTMDB
				}
				if parentIMDb != "" && lookupExternalID(mergedIDs, "imdb") == "" {
					mergedIDs["imdb"] = parentIMDb
				}
				req.ExternalIDs = mergedIDs
			}
		}
	}

	hadSeriesTMDB := lookupExternalID(req.ExternalIDs, "tmdb_series") != ""

	metaReq := ProviderMetadataRequest{
		ItemID:        req.ItemID,
		ExternalID:    lookupExternalID(req.ExternalIDs, key),
		Kind:          req.Kind,
		Title:         req.Title,
		Year:          req.ReleaseYear,
		Language:      req.Language,
		ExternalIDs:   req.ExternalIDs,
		SeasonNumber:  req.SeasonNumber,
		EpisodeNumber: req.EpisodeNumber,
	}

	artworkLocked := isFieldLocked(existing.LockedFields, "artwork")
	cachedSlotKeys, downloadedURLs := s.wireRemoteArtworkCache(&metaReq, artworkLocked)

	var (
		incoming   metacodec.CanonicalMetadata
		rawArtwork map[string][]byte
	)
	if !artworkLocked {
		if artProvider, ok := provider.(ArtworkMetadataProvider); ok {
			incoming, rawArtwork, err = artProvider.FetchWithArtwork(ctx, metaReq)
		} else {
			incoming, err = provider.Fetch(ctx, metaReq)
		}
	} else {
		incoming, err = provider.Fetch(ctx, metaReq)
	}
	if err != nil {
		return StoredMetadata{}, fmt.Errorf("metadata: provider %q: %w", provider.Name(), err)
	}

	stored, err := s.persistFetchedMetadata(
		ctx,
		itemID,
		fmt.Sprintf("provider %q", provider.Name()),
		existing,
		incoming,
		rawArtwork,
		cachedSlotKeys,
		downloadedURLs,
		false,
		false,
		"scrape",
	)
	if err != nil {
		return StoredMetadata{}, err
	}

	if (kindNorm == metacodec.KindEpisode || kindNorm == metacodec.KindSeason) && !hadSeriesTMDB {
		resolvedSeriesID := lookupExternalID(incoming.ExternalIDs, "tmdb_series")
		if resolvedSeriesID == "" {
			resolvedSeriesID = lookupExternalID(stored.Canonical.ExternalIDs, "tmdb_series")
		}
		if resolvedSeriesID != "" {
			if backfiller, ok := s.repo.(ParentSeriesTMDBBackfiller); ok {
				_ = backfiller.BackfillParentSeriesTMDBID(ctx, itemID, resolvedSeriesID)
			}
		}
	}
	return stored, nil
}

// DetectImageFormat validates magic bytes and returns "jpeg", "png", or "webp".
// Any other header returns ErrInvalidImage.
func DetectImageFormat(data []byte) (string, error) {
	if len(data) >= len(jpegMagic) && bytes.Equal(data[:len(jpegMagic)], jpegMagic) {
		return "jpeg", nil
	}
	if len(data) >= len(pngMagic) && bytes.Equal(data[:len(pngMagic)], pngMagic) {
		return "png", nil
	}
	if len(data) >= 12 && bytes.Equal(data[0:4], riffMagic) && bytes.Equal(data[8:12], webpMagic) {
		return "webp", nil
	}
	return "", fmt.Errorf("%w: expected JPEG, PNG, or WebP magic header", ErrInvalidImage)
}

func (s *Service) ensureRepo() error {
	if s == nil || s.repo == nil {
		return errors.New("metadata: nil repository")
	}
	return nil
}

func (s *Service) loadOrEmpty(ctx context.Context, itemID int64) (StoredMetadata, error) {
	existing, err := s.repo.Get(ctx, itemID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return StoredMetadata{ItemID: itemID}, nil
		}
		return StoredMetadata{}, err
	}
	return existing, nil
}

func (s *Service) publishDelta(ctx context.Context, stored StoredMetadata, reason string) {
	if s.onCatalogDelta != nil {
		s.onCatalogDelta(ctx, CatalogDeltaEvent{
			LibraryID: stored.LibraryID,
			ItemID:    stored.ItemID,
			Reason:    reason,
		})
	}
}

func readBoundedSidecar(ctx context.Context, backend storage.Backend, relPath string, limit int64) ([]byte, error) {
	reqLen := limit + 1
	if limit <= 0 {
		reqLen = 0
	}
	rc, err := backend.OpenRange(ctx, relPath, 0, reqLen)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d byte limit", limit)
	}
	return data, nil
}

func joinRel(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func isFieldLocked(lockedFields []string, field string) bool {
	target := normalizeFieldName(field)
	for _, f := range lockedFields {
		if normalizeFieldName(f) == target {
			return true
		}
	}
	return false
}

func editedFieldsFromPatch(patch metacodec.CanonicalMetadata) []string {
	var fields []string
	if patch.Kind != "" {
		fields = append(fields, "kind")
	}
	if patch.CanonicalKey != "" {
		fields = append(fields, "canonical_key")
	}
	if patch.Title != "" {
		fields = append(fields, "title")
	}
	if patch.SortTitle != "" {
		fields = append(fields, "sort_title")
	}
	if patch.OriginalTitle != "" {
		fields = append(fields, "original_title")
	}
	if patch.Overview != "" {
		fields = append(fields, "overview")
	}
	if patch.Tagline != "" {
		fields = append(fields, "tagline")
	}
	if patch.ReleaseYear != 0 {
		fields = append(fields, "release_year")
	}
	if patch.PremiereDate != "" {
		fields = append(fields, "premiere_date")
	}
	if patch.ParentalRating != "" {
		fields = append(fields, "parental_rating")
	}
	if patch.CommunityRating != 0 {
		fields = append(fields, "community_rating")
	}
	if len(patch.Orderings) > 0 {
		fields = append(fields, "orderings")
	}
	if len(patch.Genres) > 0 {
		fields = append(fields, "genres")
	}
	if len(patch.Tags) > 0 {
		fields = append(fields, "tags")
	}
	if len(patch.Studios) > 0 {
		fields = append(fields, "studios")
	}
	if len(patch.ExternalIDs) > 0 {
		fields = append(fields, "external_ids")
	}
	if len(patch.Ratings) > 0 {
		fields = append(fields, "ratings")
	}
	if len(patch.Entities) > 0 {
		fields = append(fields, "entities")
	}
	if len(patch.Artwork) > 0 {
		fields = append(fields, "artwork")
	}
	if len(patch.Extra) > 0 {
		fields = append(fields, "extra")
	}
	return fields
}

func sortedMapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
