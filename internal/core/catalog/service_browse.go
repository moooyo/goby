package catalog

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/textfold"
	"github.com/moooyo/goby/internal/platform/search"
)

// CountItemsByKind returns active item counts grouped by ItemKind across all
// libraries authorized by access in a single grouped indexed query.
func (s *Service) CountItemsByKind(ctx context.Context, access UserAccess) (map[ItemKind]int, error) {
	out := make(map[ItemKind]int)
	if s == nil || s.repo == nil {
		return out, nil
	}
	var libBuf [16]int64
	libIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
	if err != nil {
		return nil, err
	}
	if len(libIDs) == 0 {
		return out, nil
	}
	counts, err := s.repo.CountItemsByKind(ctx, access, libIDs)
	if err != nil {
		return nil, err
	}
	if counts == nil {
		return out, nil
	}
	return counts, nil
}

// BrowseLibrary returns a sorted, paginated slice of items in libraryID directly
// from the backing Repository (PostgreSQL 17 in production).
func (s *Service) BrowseLibrary(
	ctx context.Context,
	access UserAccess,
	libraryID int64,
	kind ItemKind,
	sortBy SortField,
	desc bool,
	offset, limit int,
) ([]ItemSummary, int, error) {
	if !access.AllowsLibrary(libraryID) {
		return nil, 0, ErrForbidden
	}
	if sortBy == "" {
		sortBy = SortBySortTitle
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 {
		limit = 0
	}
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}

	items, total, err := s.repo.QueryLibrary(ctx, access, libraryID, kind, sortBy, desc, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, total, nil
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with live UserState and container progress.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	if seriesID <= 0 || s.repo == nil {
		return nil, ErrNotFound
	}
	items, err := s.repo.QuerySeriesDrillDown(ctx, access, seriesID, seasonID)
	if err != nil {
		return nil, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, nil
}

// SeriesEpisodes returns episodes of seriesID (optionally scoped to seasonID when > 0),
// executing a single PostgreSQL 17 query on *PGRepository and falling back to
// SeriesDrillDown fan-out on minimal in-memory test repositories.
func (s *Service) SeriesEpisodes(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	if seriesID <= 0 || s.repo == nil {
		return nil, ErrNotFound
	}
	if seasonID > 0 {
		return s.SeriesDrillDown(ctx, access, seriesID, seasonID)
	}
	if epRepo, ok := s.repo.(interface {
		QuerySeriesEpisodes(context.Context, UserAccess, int64) ([]ItemSummary, error)
	}); ok {
		items, err := epRepo.QuerySeriesEpisodes(ctx, access, seriesID)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}
	children, err := s.SeriesDrillDown(ctx, access, seriesID, 0)
	if err != nil {
		return nil, err
	}
	episodes := make([]ItemSummary, 0, len(children))
	for _, ch := range children {
		switch ch.Kind {
		case KindEpisode:
			episodes = append(episodes, ch)
		case KindSeason:
			seasonEps, err := s.SeriesDrillDown(ctx, access, seriesID, ch.ID)
			if err != nil {
				continue
			}
			episodes = append(episodes, seasonEps...)
		}
	}
	return episodes, nil
}

// GetItemSummaries hydrates a batch of compact ItemSummary values in a single
// repository round-trip when supported, enforcing UserAccess RBAC and overlaying
// live write-through UserState. Unauthorized or missing IDs are omitted.
func (s *Service) GetItemSummaries(ctx context.Context, access UserAccess, itemIDs []int64) (map[int64]ItemSummary, error) {
	out := make(map[int64]ItemSummary)
	if s == nil || s.repo == nil || len(itemIDs) == 0 {
		return out, nil
	}
	if batchRepo, ok := s.repo.(interface {
		QueryItemSummaries(context.Context, UserAccess, []int64) (map[int64]ItemSummary, error)
	}); ok {
		loaded, err := batchRepo.QueryItemSummaries(ctx, access, itemIDs)
		if err != nil {
			return nil, err
		}
		for id, it := range loaded {
			if !access.AllowsItem(&it) {
				continue
			}
			s.overlayWriteThroughItem(access.UserID, &it)
			out[id] = it
		}
		return out, nil
	}
	seen := make(map[int64]struct{}, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if sum, err := s.GetItemSummary(ctx, access, id); err == nil {
			out[id] = sum
		}
	}
	return out, nil
}

// ListFacets computes distinct genres, tags, and release years scoped to libraryID
// (or all authorized libraries when libraryID == 0) and optional item kinds.
// Production *PGRepository executes this in a single PostgreSQL 17 query.
func (s *Service) ListFacets(ctx context.Context, access UserAccess, libraryID int64, kinds []ItemKind) (CatalogFacets, error) {
	empty := CatalogFacets{
		Genres: []string{},
		Tags:   []string{},
		Years:  []int{},
	}
	if s == nil || s.repo == nil {
		return empty, nil
	}
	if libraryID > 0 && !access.AllowsLibrary(libraryID) {
		return empty, ErrForbidden
	}

	var libIDs []int64
	if libraryID > 0 {
		libIDs = []int64{libraryID}
	} else {
		var buf [16]int64
		var err error
		libIDs, err = s.collectAllowedLibIDsPG(ctx, access, buf[:0])
		if err != nil {
			return empty, err
		}
	}
	if len(libIDs) == 0 {
		return empty, nil
	}
	if !slices.IsSorted(libIDs) {
		slices.Sort(libIDs)
	}

	if facetRepo, ok := s.repo.(interface {
		QueryFacets(context.Context, UserAccess, []int64, []ItemKind) (CatalogFacets, error)
	}); ok {
		if s.queryCache == nil {
			return facetRepo.QueryFacets(ctx, access, libIDs, kinds)
		}
		catGen := s.catalogGenForLibraries(access, libIDs)
		sortedKinds, kindsHash := normalizeCacheKinds(kinds)
		policy, policyHash := normalizeAccessPolicy(access)
		key := facetsCacheKey{
			allLibs:    access.AllLibraries && libraryID == 0,
			libsHash:   hashLibraryIDs(libIDs),
			kindsHash:  kindsHash,
			policyHash: policyHash,
		}
		if cached, hit := s.queryCache.GetFacets(key, libIDs, sortedKinds, policy, catGen); hit {
			return cached, nil
		}
		queryLibs := slices.Clone(libIDs)
		load := func(work context.Context) (CatalogFacets, error) {
			if cached, hit := s.queryCache.GetFacets(key, queryLibs, sortedKinds, policy, catGen); hit {
				return cached, nil
			}
			loaded, qErr := facetRepo.QueryFacets(work, access, queryLibs, sortedKinds)
			if qErr != nil {
				return empty, qErr
			}
			if s.catalogGenForLibraries(access, queryLibs) == catGen {
				s.queryCache.SetFacets(key, queryLibs, sortedKinds, policy, catGen, loaded)
			}
			return loaded, nil
		}
		if s.facetsFlight != nil {
			res, qErr, shared := s.facetsFlight.DoShared(ctx, facetsFlightKey{key: key, catGen: catGen}, load)
			if qErr != nil {
				return empty, qErr
			}
			if shared {
				return cloneCatalogFacets(res), nil
			}
			return res, nil
		}
		return load(ctx)
	}

	// Fallback for minimal in-memory test repositories.
	var (
		rawGenres []string
		rawTags   []string
		yearSet   = make(map[int]struct{})
	)
	if libraryID == 0 && len(kinds) == 0 {
		if ents, _, err := s.ListEntities(ctx, access, "genre", 1000, 0); err == nil {
			for _, ent := range ents {
				rawGenres = append(rawGenres, ent.Name)
			}
		}
	}
	needDetailGenres := len(rawGenres) == 0
	var singleKind ItemKind
	if len(kinds) == 1 {
		singleKind = kinds[0]
	}
	for _, libID := range libIDs {
		const chunkSize = 256
		for off := 0; ; off += chunkSize {
			chunk, libTotal, err := s.BrowseLibrary(ctx, access, libID, singleKind, SortBySortTitle, false, off, chunkSize)
			if err != nil || len(chunk) == 0 {
				break
			}
			var ids []int64
			for _, it := range chunk {
				if len(kinds) > 1 && !slices.Contains(kinds, it.Kind) {
					continue
				}
				if it.ReleaseYear > 0 {
					yearSet[int(it.ReleaseYear)] = struct{}{}
				}
				rawTags = append(rawTags, it.Tags...)
				if needDetailGenres {
					ids = append(ids, it.ID)
				}
			}
			if needDetailGenres && len(ids) > 0 {
				if details, dErr := s.GetDetails(ctx, access, ids); dErr == nil {
					for _, det := range details {
						rawGenres = append(rawGenres, det.Genres...)
						for _, ec := range det.Entities {
							if strings.EqualFold(ec.Kind, "genre") {
								rawGenres = append(rawGenres, ec.Name)
							}
						}
					}
				}
			}
			if off+len(chunk) >= libTotal {
				break
			}
		}
	}
	years := make([]int, 0, len(yearSet))
	for y := range yearSet {
		years = append(years, y)
	}
	slices.SortFunc(years, func(a, b int) int { return cmp.Compare(b, a) })
	return CatalogFacets{
		Genres: dedupSortStringsCI(rawGenres),
		Tags:   dedupSortStringsCI(rawTags),
		Years:  years,
	}, nil
}

// GetItemStaticSummary includes logical duration but never a viewer overlay.
func (s *Service) GetItemStaticSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	if s.detailCache == nil || s.repo == nil {
		return s.GetItemSummary(ctx, access, itemID)
	}
	detail, err := s.loadDetailSnapshot(ctx, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return ItemSummary{}, ErrForbidden
	}
	return copyStaticSummary(detail), nil
}

// GetItemSummary returns a single item's compact summary with live UserState.
func (s *Service) GetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	if itemID <= 0 || s.repo == nil {
		return ItemSummary{}, ErrNotFound
	}
	it, err := s.repo.QueryItemSummary(ctx, access, itemID)
	if err != nil {
		return ItemSummary{}, err
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	s.overlayWriteThroughItem(access.UserID, &it)
	return it, nil
}

// Search executes full-text catalog search across authorized libraries via the
// attached in-process Go SearchEngine. In-memory unit-test repositories
// implementing SearchFallbackRepository remain supported; PostgreSQL production
// deployments return ErrSearchUnavailable when SearchEngine is not yet ready.
func (s *Service) Search(ctx context.Context, access UserAccess, query string, kinds []ItemKind, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 25
	}
	if textfold.NormalizeSearchText(query) == "" {
		return nil, nil
	}
	if s.searchEngine != nil {
		if !s.searchEngine.Ready() {
			return nil, ErrSearchUnavailable
		}
	} else if _, ok := s.repo.(SearchFallbackRepository); !ok {
		return nil, ErrSearchUnavailable
	}

	var buf [16]int64
	libIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil {
		return nil, err
	}
	if len(libIDs) == 0 {
		return nil, nil
	}
	if s.searchEngine != nil {
		items, used, err := s.searchViaEngine(ctx, access, libIDs, query, kinds, limit)
		if err != nil {
			return nil, err
		}
		if used {
			return items, nil
		}
		return nil, ErrSearchUnavailable
	}
	if fbRepo, ok := s.repo.(SearchFallbackRepository); ok {
		items, err := fbRepo.QuerySearchFallback(ctx, access, libIDs, query, kinds, limit)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}
	return nil, ErrSearchUnavailable
}

// SearchIDs returns ranked matching item IDs directly from the in-process
// search engine without hydrating full ItemSummary rows from PostgreSQL.
// Callers that apply secondary SQL filters (such as Emby filtered search) use
// SearchIDs + QueryLongTail to hydrate only the final page once.
func (s *Service) SearchIDs(ctx context.Context, access UserAccess, query string, kinds []ItemKind, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 25
	}
	if textfold.NormalizeSearchText(query) == "" {
		return nil, nil
	}
	if s.searchEngine != nil {
		if !s.searchEngine.Ready() {
			return nil, ErrSearchUnavailable
		}
	} else if _, ok := s.repo.(SearchFallbackRepository); !ok {
		return nil, ErrSearchUnavailable
	}

	var buf [16]int64
	libIDs, err := s.collectAllowedLibIDsPG(ctx, access, buf[:0])
	if err != nil {
		return nil, err
	}
	if len(libIDs) == 0 {
		return nil, nil
	}
	if s.searchEngine != nil {
		return s.searchEngine.Search(ctx, search.SearchQuery{
			Q:      query,
			Access: buildSearchAccessFilter(access, libIDs),
			Kinds:  itemKindsToStrings(kinds),
			Limit:  limit,
		})
	}
	if fbRepo, ok := s.repo.(SearchFallbackRepository); ok {
		items, err := fbRepo.QuerySearchFallback(ctx, access, libIDs, query, kinds, limit)
		if err != nil {
			return nil, err
		}
		ids := make([]int64, 0, len(items))
		for i := range items {
			ids = append(ids, items[i].ID)
		}
		return ids, nil
	}
	return nil, ErrSearchUnavailable
}

// GetDetailStatic returns a shallow top-level copy of the cached, RBAC-checked
// static ItemDetail WITHOUT loading per-user playstate.
// Nested slices, maps, and Versions/Assets/Streams/Markers/Entities are shared
// immutable snapshots; callers MUST NOT mutate them in place.
func (s *Service) GetDetailStatic(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	if s.repo == nil || itemID <= 0 {
		return nil, ErrNotFound
	}
	detail, err := s.loadDetailSnapshot(ctx, itemID)
	if err != nil {
		return nil, err
	}
	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return nil, ErrForbidden
	}
	return shallowCopyItemDetail(detail), nil
}

// PlaybackSources returns the static ItemDetail for source evaluation.
// Nested slices, maps, and media structures are shared immutable snapshots;
// callers MUST NOT mutate them in place.
func (s *Service) PlaybackSources(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	return s.GetDetailStatic(ctx, access, itemID)
}

// Presentation returns technical sources, attachments, and timeline markers,
// optionally overlaying per-user resume state.
// Nested slices, maps, and media structures are shared immutable snapshots;
// callers MUST NOT mutate them in place.
func (s *Service) Presentation(ctx context.Context, access UserAccess, itemID int64, resume bool) (*ItemDetail, error) {
	detail, err := s.GetDetailStatic(ctx, access, itemID)
	if err != nil || !resume {
		return detail, err
	}
	return s.withViewerState(ctx, access, detail)
}

// DeliveryAsset is a compact projection of one asset attached to an item.
type DeliveryAsset struct {
	ID                 int64
	RelPath, Container string
	BitrateBPS         int64
	IsDefault          bool
}

// CheckItemAccess enforces UserAccess policy for itemID.
func (s *Service) CheckItemAccess(ctx context.Context, access UserAccess, itemID int64) error {
	if s.repo == nil || itemID <= 0 {
		return ErrNotFound
	}
	detail, err := s.loadDetailSnapshot(ctx, itemID)
	if err != nil {
		return err
	}
	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return ErrForbidden
	}
	return nil
}

// VisitDeliveryAssets checks UserAccess and visits the item's delivery assets.
func (s *Service) VisitDeliveryAssets(ctx context.Context, access UserAccess, itemID int64, visit func(DeliveryAsset) bool) error {
	if s.repo == nil || itemID <= 0 {
		return ErrNotFound
	}
	detail, err := s.loadDetailSnapshot(ctx, itemID)
	if err != nil {
		return err
	}
	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return ErrForbidden
	}
	for i := range detail.Versions {
		version := &detail.Versions[i]
		for j := range version.Assets {
			asset := &version.Assets[j]
			if !visit(DeliveryAsset{ID: asset.ID, RelPath: asset.RelPath, Container: asset.Container, BitrateBPS: asset.BitrateBPS, IsDefault: version.IsDefault}) {
				return nil
			}
		}
	}
	return nil
}

// GetDetail performs on-demand ItemDetail hydration backed by the flat short-TTL
// detailCache and singleflight coalescing, while enforcing UserAccess and
// overlaying live UserState on a per-call shallow copy.
// Nested slices, maps, and media structures are shared immutable snapshots;
// callers MUST NOT mutate them in place.
func (s *Service) GetDetail(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	detail, err := s.GetDetailStatic(ctx, access, itemID)
	if err != nil {
		return nil, err
	}
	return s.withViewerState(ctx, access, detail)
}

func (s *Service) withViewerState(ctx context.Context, access UserAccess, detail *ItemDetail) (*ItemDetail, error) {
	itemID := detail.ID
	var err error
	if access.UserID != 0 && s.repo != nil {
		if leaf, ok := s.repo.(interface {
			loadPlayableState(context.Context, int64, int64) (UserItemSummary, error)
		}); ok && detail.Kind.IsPlayable() {
			detail.UserState, err = leaf.loadPlayableState(ctx, access.UserID, itemID)
			if err != nil {
				return nil, err
			}
		} else {
			states, err := s.repo.LoadUserItemStates(ctx, access.UserID, []int64{itemID})
			if err != nil {
				return nil, err
			}
			if st, ok := states[itemID]; ok {
				detail.UserState = st
			}
		}
	}
	s.overlayWriteThroughItem(access.UserID, &detail.ItemSummary)
	return detail, nil
}

func (s *Service) loadDetailSnapshot(ctx context.Context, itemID int64) (*ItemDetail, error) {
	var startEpoch uint64
	if s.detailCache != nil {
		var cached *ItemDetail
		var ok bool
		if cached, startEpoch, ok = s.detailCache.snapshotWithEpoch(itemID); ok {
			return cached, nil
		}
	}
	return s.detailFlight.Do(ctx, detailFlightKey{itemID: itemID, epoch: startEpoch}, func(loadCtx context.Context) (*ItemDetail, error) {
		if s.detailCache != nil {
			if cached, ok := s.detailCache.snapshot(itemID); ok {
				return cached, nil
			}
		}
		loaded, err := s.repo.GetItemDetail(loadCtx, itemID)
		if err != nil {
			return nil, err
		}
		if loaded == nil {
			return nil, ErrNotFound
		}
		canonical := *loaded
		normalizeDetailTags(&canonical)
		canonical.UserState = UserItemSummary{}
		if s.detailCache != nil {
			s.detailCache.SetImmutableFenced(&canonical, startEpoch)
		}
		return &canonical, nil
	})
}

func normalizeDetailTags(det *ItemDetail) {
	if len(det.Tags) == 0 && len(det.ItemSummary.Tags) > 0 {
		det.Tags = det.ItemSummary.Tags
	} else if len(det.ItemSummary.Tags) == 0 && len(det.Tags) > 0 {
		det.ItemSummary.Tags = det.Tags
	}
}

func (s *Service) fetchBatchDetailsToCache(
	ctx context.Context,
	misses []int64,
) (map[int64]*ItemDetail, error) {
	if s.repo == nil || len(misses) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(misses)
	slices.Sort(sorted)
	var startEpochs map[int64]uint64
	if s.detailCache != nil {
		startEpochs = make(map[int64]uint64, len(sorted))
	}
	var kb strings.Builder
	for i, id := range sorted {
		if i > 0 {
			kb.WriteByte(',')
		}
		kb.WriteString(strconv.FormatInt(id, 10))
		if s.detailCache != nil {
			ep := s.detailCache.ShardEpoch(id)
			startEpochs[id] = ep
			kb.WriteByte('@')
			kb.WriteString(strconv.FormatUint(ep, 10))
		}
	}
	return s.batchDetailFlight.Do(ctx, kb.String(), func(loadCtx context.Context) (map[int64]*ItemDetail, error) {
		fetched, err := s.repo.GetItemDetails(loadCtx, sorted)
		if err != nil {
			return nil, err
		}
		res := make(map[int64]*ItemDetail, len(fetched))
		for id, det := range fetched {
			canonical := det
			normalizeDetailTags(&canonical)
			canonical.UserState = UserItemSummary{}
			if s.detailCache != nil {
				s.detailCache.SetImmutableFenced(&canonical, startEpochs[id])
			}
			res[id] = &canonical
		}
		return res, nil
	})
}

// GetDetails hydrates multiple ItemDetail records, serving hits from detailCache,
// fetching all uncached misses in a single bulk repository round-trip, enforcing
// UserAccess RBAC, and overlaying live UserState on per-call shallow copies.
// Nested slices, maps, and media structures are shared immutable snapshots;
// callers MUST NOT mutate them in place.
func (s *Service) GetDetails(ctx context.Context, access UserAccess, itemIDs []int64) (map[int64]ItemDetail, error) {
	out := make(map[int64]ItemDetail)
	if s == nil || s.repo == nil || len(itemIDs) == 0 {
		return out, nil
	}

	seen := make(map[int64]struct{}, len(itemIDs))
	uniqueIDs := make([]int64, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	if len(uniqueIDs) == 0 {
		return out, nil
	}

	raw := make(map[int64]*ItemDetail, len(uniqueIDs))
	var misses []int64
	for _, id := range uniqueIDs {
		if s.detailCache != nil {
			if cached, ok := s.detailCache.snapshot(id); ok {
				raw[id] = cached
				continue
			}
		}
		misses = append(misses, id)
	}

	if len(misses) == 1 {
		loaded, err := s.loadDetailSnapshot(ctx, misses[0])
		if err != nil {
			if !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		} else {
			raw[misses[0]] = loaded
		}
	} else if len(misses) > 1 {
		fetched, err := s.fetchBatchDetailsToCache(ctx, misses)
		if err != nil {
			return nil, err
		}
		for id, det := range fetched {
			raw[id] = det
		}
	}

	var states map[int64]UserItemSummary
	if access.UserID != 0 && len(raw) > 0 {
		ids := make([]int64, 0, len(raw))
		for id := range raw {
			ids = append(ids, id)
		}
		var err error
		states, err = s.repo.LoadUserItemStates(ctx, access.UserID, ids)
		if err != nil {
			return nil, err
		}
	}
	for id, det := range raw {
		if det == nil || !access.AllowsItem(&det.ItemSummary) || !access.AllowsTags(det.Tags) {
			continue
		}
		cp := *det
		if st, ok := states[id]; ok {
			cp.UserState = st
		}
		s.overlayWriteThroughItem(access.UserID, &cp.ItemSummary)
		out[id] = cp
	}
	return out, nil
}

// SupportsLongTail reports whether multi-facet QueryLongTail filtering is
// supported by the backing Repository (PostgreSQL 17 in production).
func (s *Service) SupportsLongTail() bool {
	if s == nil || s.repo == nil {
		return false
	}
	return s.repo.SupportsLongTail()
}

// QueryLongTail executes deterministic catalog grids, sorting, and multi-facet
// filtering directly against the backing Repository (PostgreSQL 17 in production).
func (s *Service) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}
	items, total, err := s.repo.QueryLongTail(ctx, access, filter)
	if err != nil {
		return nil, 0, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, total, nil
}
