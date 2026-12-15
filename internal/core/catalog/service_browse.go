package catalog

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

// ItemKindCountRepository is an optional extension of Repository that counts
// active items grouped by ItemKind across authorized libraries in a single query.
type ItemKindCountRepository interface {
	CountItemsByKind(ctx context.Context, access UserAccess, libraryIDs []int64) (map[ItemKind]int, error)
}

// CountItemsByKind returns active item counts grouped by ItemKind across all
// libraries authorized by access. When the backing repository implements
// ItemKindCountRepository (such as *PGRepository), it runs a single grouped
// indexed query instead of per-library, per-kind BrowseLibrary calls.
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
	if cntRepo, ok := s.repo.(ItemKindCountRepository); ok {
		counts, err := cntRepo.CountItemsByKind(ctx, access, libIDs)
		if err != nil {
			return nil, err
		}
		if counts == nil {
			return out, nil
		}
		return counts, nil
	}
	for _, libID := range libIDs {
		for _, kind := range []ItemKind{KindMovie, KindSeries, KindEpisode, KindAlbum, KindTrack, KindOther} {
			if _, n, err := s.BrowseLibrary(ctx, access, libID, kind, SortBySortTitle, false, 0, 0); err == nil && n > 0 {
				out[kind] += n
			}
		}
	}
	return out, nil
}

// BrowseLibrary returns a sorted, paginated slice of items in libraryID.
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

	if s.searchEngine != nil {
		if !s.searchEngine.Ready() {
			return nil, 0, ErrSearchUnavailable
		}
		var kinds []ItemKind
		if kind != "" {
			kinds = []ItemKind{kind}
		}
		items, total, used, err := s.queryGridViaEngine(ctx, access, LongTailFilter{
			LibraryIDs: []int64{libraryID},
			Kinds:      kinds,
			SortBy:     sortBy,
			Desc:       desc,
			Offset:     offset,
			Limit:      limit,
		})
		if err != nil {
			return nil, 0, err
		}
		if used {
			return items, total, nil
		}
		return nil, 0, ErrSearchUnavailable
	}

	if fbRepo, ok := s.repo.(GridFallbackRepository); ok {
		items, total, err := fbRepo.QueryLibraryFallback(ctx, access, libraryID, kind, sortBy, desc, offset, limit)
		if err != nil {
			return nil, 0, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, total, nil
	}
	return nil, 0, ErrSearchUnavailable
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with live UserState and container progress.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	if seriesID <= 0 {
		return nil, ErrNotFound
	}
	if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
		items, err := fbRepo.QuerySeriesDrillDownFallback(ctx, access, seriesID, seasonID)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}
	return nil, ErrNotFound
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
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
		it, err := fbRepo.QueryItemSummaryFallback(ctx, access, itemID)
		if err != nil {
			return ItemSummary{}, err
		}
		if !access.AllowsItem(&it) {
			return ItemSummary{}, ErrForbidden
		}
		s.overlayWriteThroughItem(access.UserID, &it)
		return it, nil
	}
	return ItemSummary{}, ErrNotFound
}

// Search executes full-text catalog search across authorized libraries via the
// attached node-local Tantivy SearchEngine. In-memory unit-test repositories
// implementing SearchFallbackRepository remain supported; PostgreSQL production
// deployments return ErrSearchUnavailable when Tantivy is not yet ready.
func (s *Service) Search(ctx context.Context, access UserAccess, query string, kinds []ItemKind, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 25
	}
	if textfold.NormalizeSearchText(query) == "" {
		return nil, nil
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
		if !s.searchEngine.Ready() {
			return nil, ErrSearchUnavailable
		}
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
			if !visit(DeliveryAsset{ID: asset.ID, RelPath: asset.RelPath, Container: asset.Container, IsDefault: version.IsDefault}) {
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
	if access.UserID != 0 {
		if leaf, ok := s.repo.(interface {
			loadPlayableState(context.Context, int64, int64) (UserItemSummary, error)
		}); ok && detail.Kind.IsPlayable() {
			detail.UserState, err = leaf.loadPlayableState(ctx, access.UserID, itemID)
			if err != nil {
				return nil, err
			}
		} else if ptLoader, ok := s.repo.(UserItemStatePointLoader); ok {
			states, err := ptLoader.LoadUserItemStates(ctx, access.UserID, []int64{itemID})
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
	if s.detailCache != nil {
		if cached, ok := s.detailCache.snapshot(itemID); ok {
			return cached, nil
		}
	}
	return s.detailFlight.Do(ctx, itemID, func(loadCtx context.Context) (*ItemDetail, error) {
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
			s.detailCache.SetImmutable(&canonical)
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
	batchRepo, ok := s.repo.(BatchDetailRepository)
	if !ok || len(misses) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(misses)
	slices.Sort(sorted)
	var kb strings.Builder
	for i, id := range sorted {
		if i > 0 {
			kb.WriteByte(',')
		}
		kb.WriteString(strconv.FormatInt(id, 10))
	}
	return s.batchDetailFlight.Do(ctx, kb.String(), func(loadCtx context.Context) (map[int64]*ItemDetail, error) {
		fetched, err := batchRepo.GetItemDetails(loadCtx, sorted)
		if err != nil {
			return nil, err
		}
		res := make(map[int64]*ItemDetail, len(fetched))
		for id, det := range fetched {
			canonical := det
			normalizeDetailTags(&canonical)
			canonical.UserState = UserItemSummary{}
			if s.detailCache != nil {
				s.detailCache.SetImmutable(&canonical)
			}
			res[id] = &canonical
		}
		return res, nil
	})
}

// GetDetails hydrates multiple ItemDetail records, serving hits from detailCache,
// fetching all uncached misses in a single bulk repository round-trip when supported,
// enforcing UserAccess RBAC, and overlaying live UserState on per-call shallow copies.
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
		if _, ok := s.repo.(BatchDetailRepository); ok {
			fetched, err := s.fetchBatchDetailsToCache(ctx, misses)
			if err != nil {
				return nil, err
			}
			for id, det := range fetched {
				raw[id] = det
			}
		} else {
			for _, id := range misses {
				loaded, err := s.loadDetailSnapshot(ctx, id)
				if err != nil {
					if errors.Is(err, ErrNotFound) {
						continue
					}
					return nil, err
				}
				raw[id] = loaded
			}
		}
	}

	var states map[int64]UserItemSummary
	if access.UserID != 0 && len(raw) > 0 {
		if ptLoader, ok := s.repo.(UserItemStatePointLoader); ok {
			ids := make([]int64, 0, len(raw))
			for id := range raw {
				ids = append(ids, id)
			}
			var err error
			states, err = ptLoader.LoadUserItemStates(ctx, access.UserID, ids)
			if err != nil {
				return nil, err
			}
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

// SupportsLongTail reports whether multi-facet QueryLongTail filtering is available
// (via the attached Tantivy search engine or a LongTailCapableRepository).
func (s *Service) SupportsLongTail() bool {
	if s == nil || s.repo == nil {
		return false
	}
	if s.searchEngine != nil {
		return true
	}
	if capRepo, ok := s.repo.(LongTailCapableRepository); ok {
		return capRepo.SupportsLongTail()
	}
	return false
}

// QueryLongTail routes all production catalog grids (unfiltered, static-facet,
// hybrid, and pure Watched/Favorite) strictly to Tantivy when attached, failing
// fast with ErrSearchUnavailable while Tantivy is unavailable or rebuilding.
// In-memory unit-test repositories implementing GridFallbackRepository remain
// supported when no SearchEngine is attached.
func (s *Service) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}
	if s.searchEngine != nil {
		if !s.searchEngine.Ready() {
			return nil, 0, ErrSearchUnavailable
		}
		items, total, used, err := s.queryGridViaEngine(ctx, access, filter)
		if err != nil {
			return nil, 0, err
		}
		if used {
			return items, total, nil
		}
		return nil, 0, ErrSearchUnavailable
	}
	if fbRepo, ok := s.repo.(GridFallbackRepository); ok {
		items, total, err := fbRepo.QueryLongTail(ctx, access, filter)
		if err != nil {
			return nil, 0, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, total, nil
	}
	return nil, 0, ErrSearchUnavailable
}
