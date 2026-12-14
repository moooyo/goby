package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/kernel/textfold"
)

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

	if s.searchEngine != nil && s.searchEngine.Ready() {
		var kinds []ItemKind
		if kind != "" {
			kinds = []ItemKind{kind}
		}
		if items, total, used, err := s.queryGridViaEngine(ctx, access, LongTailFilter{
			LibraryIDs: []int64{libraryID},
			Kinds:      kinds,
			SortBy:     sortBy,
			Desc:       desc,
			Offset:     offset,
			Limit:      limit,
		}); err == nil && used {
			return items, total, nil
		}
	}

	items, total, err := s.repo.QueryLibraryFallback(ctx, access, libraryID, kind, sortBy, desc, offset, limit)
	if err != nil {
		return nil, 0, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, total, nil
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
	detail, _, _ := s.detailCache.lookupLevel(itemID, sourceDetail)
	if detail == nil {
		var err error
		detail, err = s.loadSnapshot(ctx, itemID, sourceDetail)
		if err != nil {
			return ItemSummary{}, err
		}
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

// GetDetailStatic returns the cached, RBAC-checked static ItemDetail (metadata,
// versions, assets, streams, subtitles, chapters) WITHOUT loading per-user
// playstate. Playback and delivery request narrower projections instead.
func (s *Service) GetDetailStatic(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	return s.authorizedSnapshot(ctx, access, itemID, fullDetail)
}

// PlaybackSources returns only the information needed to evaluate sources.
func (s *Service) PlaybackSources(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	return s.authorizedSnapshot(ctx, access, itemID, sourceDetail)
}

// Presentation returns technical sources, attachments and timeline markers.
// Resume state is always joined outside the shared snapshot.
func (s *Service) Presentation(ctx context.Context, access UserAccess, itemID int64, resume bool) (*ItemDetail, error) {
	detail, err := s.authorizedSnapshot(ctx, access, itemID, presentationDetail)
	if err != nil || !resume {
		return detail, err
	}
	return s.withViewerState(ctx, access, detail)
}

func (s *Service) authorizedSnapshot(ctx context.Context, access UserAccess, itemID int64, level detailLevel) (*ItemDetail, error) {
	if s.repo == nil || itemID <= 0 {
		return nil, ErrNotFound
	}
	detail, _, _ := s.detailCache.lookupLevel(itemID, level)
	if detail == nil {
		var err error
		detail, err = s.loadSnapshot(ctx, itemID, level)
		if err != nil {
			return nil, err
		}
	}
	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return nil, ErrForbidden
	}
	return cloneDetailLevel(detail, level), nil
}

// DeliveryAsset is an immutable projection without streams, attachments or user state.
type DeliveryAsset struct {
	ID                 int64
	RelPath, Container string
	IsDefault          bool
}

// CheckItemAccess never promotes a route hit to a track or display lookup.
func (s *Service) CheckItemAccess(ctx context.Context, access UserAccess, itemID int64) error {
	_, err := s.authorizedDelivery(ctx, access, itemID)
	return err
}

func (s *Service) authorizedDelivery(ctx context.Context, access UserAccess, itemID int64) (deliverySnapshot, error) {
	if s.repo == nil || itemID <= 0 {
		return deliverySnapshot{}, ErrNotFound
	}
	snapshot, err := s.deliveryFor(ctx, itemID)
	if err != nil {
		return deliverySnapshot{}, err
	}
	if route := snapshot.route; route != nil {
		if !access.AllowsItem(&route.policy) {
			return deliverySnapshot{}, ErrForbidden
		}
	} else if d := snapshot.detail; !access.AllowsItem(&d.ItemSummary) || !access.AllowsTags(d.Tags) {
		return deliverySnapshot{}, ErrForbidden
	}
	return snapshot, nil
}

// VisitDeliveryAssets checks the same policy as GetDetailStatic but exposes
// only scalar values. A repeated Range needs no copy of the media tree.
func (s *Service) VisitDeliveryAssets(ctx context.Context, access UserAccess, itemID int64, visit func(DeliveryAsset) bool) error {
	snapshot, err := s.authorizedDelivery(ctx, access, itemID)
	if err != nil {
		return err
	}
	if route := snapshot.route; route != nil {
		for _, asset := range route.assets {
			if !visit(asset) {
				break
			}
		}
		return nil
	}
	detail := snapshot.detail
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

// GetDetail performs on-demand ItemDetail hydration backed by a bounded sharded
// LRU cache with safety TTL, deep-copy isolation, and per-item singleflight
// coalescing on cache misses, while always enforcing UserAccess policies and
// overlaying live UserState.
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

func (s *Service) loadDetailSingleflight(ctx context.Context, itemID int64) (*ItemDetail, error) {
	detail, err := s.loadSnapshot(ctx, itemID, fullDetail)
	if err != nil {
		return nil, err
	}
	return cloneItemDetail(detail), nil
}

// loadSnapshot returns immutable data. A new generation must not join a load
// that started before the item, library or dataset was invalidated.
func (s *Service) loadSnapshot(ctx context.Context, itemID int64, level detailLevel) (*ItemDetail, error) {
	repo, projected := s.repo.(interface {
		loadDetail(context.Context, int64, detailLevel) (*ItemDetail, error)
	})
	if !projected {
		level = fullDetail
	}
	s.detailFlightMu.Lock()
	cached, _, epoch := s.detailCache.lookupLevel(itemID, level)
	if cached != nil {
		s.detailFlightMu.Unlock()
		return cached, nil
	}
	key := detailLoadKey{itemID, epoch, level}
	call, joining := s.detailInflight[key]
	if !joining {
		if err := ctx.Err(); err != nil {
			s.detailFlightMu.Unlock()
			return nil, err
		}
		call = &detailLoadCall{done: make(chan struct{})}
		s.detailInflight[key] = call
		s.detailFlightMu.Unlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		go func(c *detailLoadCall) {
			defer cancel()
			var canonical *ItemDetail
			var loadErr error
			defer func() {
				s.detailFlightMu.Lock()
				if s.detailInflight[key] == c {
					delete(s.detailInflight, key)
				}
				c.detail = canonical
				c.err = loadErr
				close(c.done)
				s.detailFlightMu.Unlock()
			}()

			var loaded *ItemDetail
			var err error
			if projected {
				loaded, err = repo.loadDetail(loadCtx, itemID, level)
			} else {
				loaded, err = s.repo.GetItemDetail(loadCtx, itemID)
			}
			if err == nil && loaded == nil {
				err = ErrNotFound
			}
			loadErr = err
			if err == nil {
				normalizeDetailTags(loaded)
				canonical = loaded
				if !projected {
					canonical = cloneItemDetail(loaded)
				}
				canonical.UserState = UserItemSummary{}
				if s.detailCache != nil {
					s.detailCache.publishDetail(canonical, level, epoch, true)
				}
			}
		}(call)
	} else {
		s.detailFlightMu.Unlock()
	}

	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		if call.detail == nil {
			return nil, ErrNotFound
		}
		return call.detail, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type ownedDetailCall struct {
		id    int64
		call  *detailLoadCall
		epoch uint64
	}
	type waitDetailCall struct {
		id   int64
		call *detailLoadCall
	}

	out := make(map[int64]*ItemDetail, len(misses))
	var owned []ownedDetailCall
	var ownedIDs []int64
	var waitCalls []waitDetailCall

	s.detailFlightMu.Lock()
	if err := ctx.Err(); err != nil {
		s.detailFlightMu.Unlock()
		return nil, err
	}
	for _, id := range misses {
		cached, _, shardEpoch := s.detailCache.lookupLevel(id, fullDetail)
		if cached != nil {
			out[id] = cloneItemDetail(cached)
			continue
		}
		key := detailLoadKey{id, shardEpoch, fullDetail}
		if existing, joining := s.detailInflight[key]; joining {
			waitCalls = append(waitCalls, waitDetailCall{id: id, call: existing})
			continue
		}
		call := &detailLoadCall{done: make(chan struct{})}
		s.detailInflight[key] = call
		owned = append(owned, ownedDetailCall{id: id, call: call, epoch: shardEpoch})
		ownedIDs = append(ownedIDs, id)
	}
	s.detailFlightMu.Unlock()

	if len(owned) > 0 {
		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		go func() {
			defer cancel()
			var (
				canonicals map[int64]*ItemDetail
				batchErr   error
			)
			defer func() {
				if r := recover(); r != nil {
					batchErr = fmt.Errorf("catalog: batch detail load panic: %v", r)
				}
				s.detailFlightMu.Lock()
				for _, item := range owned {
					key := detailLoadKey{item.id, item.epoch, fullDetail}
					if s.detailInflight[key] == item.call {
						delete(s.detailInflight, key)
					}
					if batchErr != nil {
						item.call.err = batchErr
					} else if canonical, found := canonicals[item.id]; found {
						item.call.detail = canonical
					} else {
						item.call.err = ErrNotFound
					}
					close(item.call.done)
				}
				s.detailFlightMu.Unlock()
			}()

			fetched, err := batchRepo.GetItemDetails(loadCtx, ownedIDs)
			if err != nil {
				batchErr = err
				return
			}
			canonicals = make(map[int64]*ItemDetail, len(fetched))
			for _, item := range owned {
				det, ok := fetched[item.id]
				if !ok {
					continue
				}
				normalizeDetailTags(&det)
				canonical := cloneItemDetail(&det)
				canonical.UserState = UserItemSummary{}
				s.detailCache.SetImmutableIfEpoch(canonical, item.epoch)
				canonicals[item.id] = canonical
			}
		}()
	}

	awaitCall := func(id int64, call *detailLoadCall) error {
		select {
		case <-call.done:
			if call.err != nil {
				if errors.Is(call.err, ErrNotFound) {
					return nil
				}
				return call.err
			}
			if call.detail != nil {
				out[id] = cloneItemDetail(call.detail)
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	for _, item := range owned {
		if err := awaitCall(item.id, item.call); err != nil {
			return nil, err
		}
	}
	for _, w := range waitCalls {
		if err := awaitCall(w.id, w.call); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetDetails hydrates multiple ItemDetail records, serving hits from detailCache,
// fetching all uncached misses in a single bulk repository round-trip when supported,
// enforcing UserAccess RBAC, and overlaying live UserState.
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
			if cached, ok := s.detailCache.Get(id); ok {
				raw[id] = cached
				continue
			}
		}
		misses = append(misses, id)
	}

	if len(misses) == 1 {
		loaded, err := s.loadDetailSingleflight(ctx, misses[0])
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
				loaded, err := s.loadDetailSingleflight(ctx, id)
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
		if st, ok := states[id]; ok {
			det.UserState = st
		}
		s.overlayWriteThroughItem(access.UserID, &det.ItemSummary)
		out[id] = *det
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

// HasStaticFacet reports whether f carries any static multi-facet predicate
// (genres, tags, entity, codec, resolution, year, or title prefix) that belongs
// exclusively to Tantivy rather than PostgreSQL.
func HasStaticFacet(f LongTailFilter) bool {
	return len(f.Genres) > 0 ||
		len(f.Tags) > 0 ||
		f.EntityID != 0 ||
		f.Codec != "" ||
		f.MinHeight > 0 ||
		f.MaxHeight > 0 ||
		len(f.Years) > 0 ||
		f.YearMin != nil ||
		f.YearMax != nil ||
		strings.TrimSpace(f.NameStartsWith) != ""
}

// isPureUserStateGridFilter reports whether filter is a pure user-state browse
// (Watched / Favorite only, without static multi-facet predicates). Such queries
// execute directly on PG17's indexed streaming semi/anti-joins instead of
// fetching all user watched/favorite IDs and shipping them over IPC to Tantivy.
func isPureUserStateGridFilter(f LongTailFilter) bool {
	if f.Watched == nil && f.Favorite == nil {
		return false
	}
	return !HasStaticFacet(f)
}

// QueryLongTail routes static/hybrid multi-facet grids strictly to Tantivy when
// attached (failing fast with ErrSearchUnavailable or the engine error instead
// of falling back to PG), while routing pure user-state (Watched/Favorite) and
// unfiltered browses directly to PostgreSQL 17 indexes.
func (s *Service) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}
	if s.searchEngine != nil && !isPureUserStateGridFilter(filter) {
		if HasStaticFacet(filter) {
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
		if s.searchEngine.Ready() {
			if items, total, used, err := s.queryGridViaEngine(ctx, access, filter); err == nil && used {
				return items, total, nil
			}
		}
	}
	items, total, err := s.repo.QueryLongTail(ctx, access, filter)
	if err != nil {
		return nil, 0, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, total, nil
}
