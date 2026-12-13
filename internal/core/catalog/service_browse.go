package catalog

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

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

	if s.pgDirect {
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

	sh, ok := s.index.getShardSnapshot(libraryID)
	if !ok || sh.degraded {
		if s.repo == nil {
			return nil, 0, ErrNotFound
		}
		items, total, err := s.repo.QueryLibraryFallback(ctx, access, libraryID, kind, sortBy, desc, offset, limit)
		if err != nil {
			return nil, 0, err
		}
		if access.UserID != 0 && len(items) > 0 {
			states, err := s.hydrateUser(ctx, access.UserID)
			if err != nil {
				return nil, 0, err
			}
			for i := range items {
				overlayFallbackItemState(&items[i], states)
			}
		}
		return items, total, nil
	}

	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, 0, err
	}

	matched := make([]ItemSummary, 0, len(sh.items))
	for _, it := range sh.items {
		if kind != "" && it.Kind != kind {
			continue
		}
		if !access.AllowsItem(&it) {
			continue
		}
		matched = append(matched, it)
	}
	sortMemItems(matched, sortBy, desc)
	total := len(matched)
	if offset >= total || limit == 0 {
		return nil, total, nil
	}
	end := min(offset+limit, total)
	page := matched[offset:end]
	for i := range page {
		page[i].UserState = hydrateMemItemState(sh, &page[i], states, access)
	}
	return page, total, nil
}

// SeriesDrillDown returns the seasons of seriesID (when seasonID == 0) or the episodes
// of seasonID (when seasonID != 0), each hydrated with live UserState and container progress.
func (s *Service) SeriesDrillDown(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error) {
	if seriesID <= 0 {
		return nil, ErrNotFound
	}
	if s.pgDirect {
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

	sh, series, ok := s.index.findItemSnapshot(seriesID)
	if !ok {
		if s.index.allAccessibleShardsHealthy(access) {
			return nil, ErrNotFound
		}
		if s.repo != nil {
			if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
				items, err := fbRepo.QuerySeriesDrillDownFallback(ctx, access, seriesID, seasonID)
				if err != nil {
					return nil, err
				}
				if access.UserID != 0 && len(items) > 0 {
					states, err := s.hydrateUser(ctx, access.UserID)
					if err != nil {
						return nil, err
					}
					for i := range items {
						overlayFallbackItemState(&items[i], states)
					}
				}
				return items, nil
			}
		}
		return nil, ErrNotFound
	}
	if series.Kind != KindSeries {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&series) {
		return nil, ErrForbidden
	}

	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	if seasonID == 0 {
		children := sh.seasonsForSeries(seriesID)
		if len(children) == 0 {
			children = sh.episodesForSeries(seriesID)
		}
		out := make([]ItemSummary, 0, len(children))
		for _, c := range children {
			if !access.AllowsItem(&c) {
				continue
			}
			c.UserState = hydrateMemItemState(sh, &c, states, access)
			out = append(out, c)
		}
		return out, nil
	}

	season, ok := sh.items[seasonID]
	if !ok || season.Kind != KindSeason || (season.SeriesID != seriesID && season.ParentID != seriesID) {
		return nil, ErrNotFound
	}
	if !access.AllowsItem(&season) {
		return nil, ErrForbidden
	}

	eps := sh.episodesForSeason(seasonID)
	out := make([]ItemSummary, 0, len(eps))
	for _, ep := range eps {
		if !access.AllowsItem(&ep) {
			continue
		}
		ep.UserState = hydrateMemItemState(sh, &ep, states, access)
		out = append(out, ep)
	}
	return out, nil
}

// GetItemSummary returns a single item's compact summary with live UserState.
// GetItemStaticSummary returns the static ItemSummary (for RBAC and DurationMS
// checks on high-frequency playback heartbeats/stops) directly from detailCache
// with zero PostgreSQL round trips on warm items, without loading UserState.
func (s *Service) GetItemStaticSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	if s.pgDirect {
		if s.detailCache != nil {
			if cached, ok := s.detailCache.GetSummary(itemID); ok {
				if !access.AllowsItem(&cached) || !access.AllowsTags(cached.Tags) {
					return ItemSummary{}, ErrForbidden
				}
				return cached, nil
			}
			if s.repo != nil {
				loaded, err := s.loadDetailSingleflight(ctx, itemID)
				if err != nil {
					return ItemSummary{}, err
				}
				it := loaded.ItemSummary
				if !access.AllowsItem(&it) || !access.AllowsTags(it.Tags) {
					return ItemSummary{}, ErrForbidden
				}
				return it, nil
			}
		}
	}
	return s.GetItemSummary(ctx, access, itemID)
}

func (s *Service) GetItemSummary(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error) {
	if itemID <= 0 {
		return ItemSummary{}, ErrNotFound
	}
	if s.pgDirect {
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

	sh, it, ok := s.index.findItemSnapshot(itemID)
	if !ok {
		if s.index.allAccessibleShardsHealthy(access) {
			return ItemSummary{}, ErrNotFound
		}
		if s.repo != nil {
			if fbRepo, ok := s.repo.(DrillDownFallbackRepository); ok {
				it, err := fbRepo.QueryItemSummaryFallback(ctx, access, itemID)
				if err != nil {
					return ItemSummary{}, err
				}
				if !access.AllowsItem(&it) {
					return ItemSummary{}, ErrForbidden
				}
				if access.UserID != 0 {
					states, err := s.hydrateUser(ctx, access.UserID)
					if err != nil {
						return ItemSummary{}, err
					}
					overlayFallbackItemState(&it, states)
				}
				return it, nil
			}
		}
		return ItemSummary{}, ErrNotFound
	}
	if !access.AllowsItem(&it) {
		return ItemSummary{}, ErrForbidden
	}
	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return ItemSummary{}, err
	}
	it.UserState = hydrateMemItemState(sh, &it, states, access)
	return it, nil
}

// Search executes catalog search across authorized libraries.
// In PG-direct mode, queries the attached SearchEngine (Tantivy) when ready,
// falling back to PostgreSQL 17 directly.
func (s *Service) Search(ctx context.Context, access UserAccess, query string, kinds []ItemKind, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 25
	}
	qNorm := textfold.NormalizeSearchText(query)
	if qNorm == "" {
		return nil, nil
	}

	if s.pgDirect {
		libs, err := s.getLibrariesPG(ctx)
		if err != nil {
			return nil, err
		}
		var libIDs []int64
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				libIDs = append(libIDs, lib.ID)
			}
		}
		if len(libIDs) == 0 {
			return nil, nil
		}
		if items, used, err := s.searchViaEngine(ctx, access, libIDs, query, kinds, limit); err == nil && used {
			return items, nil
		}
		fbRepo, ok := s.repo.(SearchFallbackRepository)
		if !ok {
			return nil, nil
		}
		items, err := fbRepo.QuerySearchFallback(ctx, access, libIDs, query, kinds, limit)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}

	qTokens := strings.Fields(qNorm)
	qYear := parseQueryYear(qNorm)
	var kindSet map[ItemKind]struct{}
	if len(kinds) > 0 {
		kindSet = make(map[ItemKind]struct{}, len(kinds))
		for _, k := range kinds {
			kindSet[k] = struct{}{}
		}
	}

	shards := s.index.snapshotShards()
	var activeShards []*memLibraryShard
	var degradedLibIDs []int64

	if len(shards) > 0 {
		for _, sh := range shards {
			if !access.AllowsLibrary(sh.library.ID) {
				continue
			}
			if sh.degraded || sh.searchDegraded {
				degradedLibIDs = append(degradedLibIDs, sh.library.ID)
			} else {
				activeShards = append(activeShards, sh)
			}
		}
	} else if s.repo != nil {
		libs, err := s.repo.ListLibraries(ctx)
		if err != nil {
			return nil, err
		}
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				degradedLibIDs = append(degradedLibIDs, lib.ID)
			}
		}
	}

	type searchHit struct {
		sh        *memLibraryShard
		it        ItemSummary
		score     int
		sortTitle string
	}
	var hits []searchHit
	seenIDs := make(map[int64]struct{})

	for _, sh := range activeShards {
		for _, it := range sh.items {
			if len(kindSet) > 0 {
				if _, ok := kindSet[it.Kind]; !ok {
					continue
				}
			}
			if !access.AllowsItem(&it) {
				continue
			}
			score := scoreMemSearchItem(&it, qNorm, qTokens, qYear)
			if score > 0 {
				st := it.SortTitle
				if st == "" {
					st = it.Title
				}
				seenIDs[it.ID] = struct{}{}
				hits = append(hits, searchHit{sh: sh, it: it, score: score, sortTitle: st})
			}
		}
	}

	// Fuzzy fallback when exact matching returns 0 hits and query >= 4 runes.
	if len(hits) == 0 && utf8.RuneCountInString(qNorm) >= 4 {
		qRunes := []rune(qNorm)
		maxDist := 1
		if len(qRunes) >= 7 {
			maxDist = 2
		}
		for _, sh := range activeShards {
			for _, it := range sh.items {
				if len(kindSet) > 0 {
					if _, ok := kindSet[it.Kind]; !ok {
						continue
					}
				}
				if !access.AllowsItem(&it) {
					continue
				}
				score := scoreMemFuzzyItem(&it, qRunes, maxDist)
				if score > 0 {
					st := it.SortTitle
					if st == "" {
						st = it.Title
					}
					seenIDs[it.ID] = struct{}{}
					hits = append(hits, searchHit{sh: sh, it: it, score: score, sortTitle: st})
				}
			}
		}
	}

	if len(degradedLibIDs) > 0 && s.repo != nil {
		if fbRepo, ok := s.repo.(SearchFallbackRepository); ok {
			fbItems, err := fbRepo.QuerySearchFallback(ctx, access, degradedLibIDs, query, kinds, limit)
			if err != nil {
				return nil, err
			}
			for _, it := range fbItems {
				if len(kindSet) > 0 {
					if _, ok := kindSet[it.Kind]; !ok {
						continue
					}
				}
				if !access.AllowsItem(&it) {
					continue
				}
				if _, dup := seenIDs[it.ID]; dup {
					continue
				}
				seenIDs[it.ID] = struct{}{}
				score := scoreMemSearchItem(&it, qNorm, qTokens, qYear)
				if score == 0 {
					score = 10
				}
				st := it.SortTitle
				if st == "" {
					st = it.Title
				}
				hits = append(hits, searchHit{it: it, score: score, sortTitle: st})
			}
		}
	}

	if len(hits) == 0 {
		return nil, nil
	}

	sort.Slice(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		if cmp := compareLower(hits[i].sortTitle, hits[j].sortTitle); cmp != 0 {
			return cmp < 0
		}
		return hits[i].it.ID < hits[j].it.ID
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}

	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}

	out := make([]ItemSummary, len(hits))
	for i, h := range hits {
		it := h.it
		if h.sh != nil {
			it.UserState = hydrateMemItemState(h.sh, &it, states, access)
		} else if sh, _, found := s.index.findItemSnapshot(it.ID); found {
			it.UserState = hydrateMemItemState(sh, &it, states, access)
		} else {
			overlayFallbackItemState(&it, states)
		}
		out[i] = it
	}
	return out, nil
}

// GetDetail performs on-demand ItemDetail hydration backed by a bounded sharded
// LRU cache with safety TTL, deep-copy isolation, and per-item singleflight
// coalescing on cache misses, while always enforcing UserAccess policies and
// overlaying live UserState.
// GetDetailStatic returns the cached, RBAC-checked static ItemDetail (metadata,
// versions, assets, streams, subtitles, chapters) WITHOUT loading per-user
// playstate from PostgreSQL. Hot playback/delivery paths (PlaybackInfo, direct
// stream, remux/subtitle delivery) use this to stay strictly zero-DB-RTT on
// DetailCache hits.
func (s *Service) GetDetailStatic(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	if s.repo == nil {
		return nil, ErrNotFound
	}
	var detail *ItemDetail
	if s.detailCache != nil {
		if cached, ok := s.detailCache.Get(itemID); ok {
			detail = cached
		}
	}
	if detail == nil {
		loaded, err := s.loadDetailSingleflight(ctx, itemID)
		if err != nil {
			return nil, err
		}
		detail = loaded
	}

	if !access.AllowsItem(&detail.ItemSummary) || !access.AllowsTags(detail.Tags) {
		return nil, ErrForbidden
	}

	if hasPendingProbeAsset(detail) {
		if prober := s.getOnDemandProber(); prober != nil && prober(ctx, detail) {
			s.InvalidateDetail(itemID)
			if reloaded, rerr := s.loadDetailSingleflight(ctx, itemID); rerr == nil && reloaded != nil {
				detail = reloaded
			}
		}
	}
	return detail, nil
}

func (s *Service) GetDetail(ctx context.Context, access UserAccess, itemID int64) (*ItemDetail, error) {
	detail, err := s.GetDetailStatic(ctx, access, itemID)
	if err != nil {
		return nil, err
	}

	if s.pgDirect {
		if access.UserID != 0 {
			if ptLoader, ok := s.repo.(UserItemStatePointLoader); ok {
				states, err := ptLoader.LoadUserItemStates(ctx, access.UserID, []int64{itemID})
				if err != nil {
					return nil, err
				}
				if st, ok := states[itemID]; ok {
					detail.UserState = st
				}
				s.overlayWriteThroughItem(access.UserID, &detail.ItemSummary)
				return detail, nil
			}
			states, err := s.hydrateUser(ctx, access.UserID)
			if err != nil {
				return nil, err
			}
			if st, ok := states[itemID]; ok {
				detail.UserState = st
			}
		}
		s.overlayWriteThroughItem(access.UserID, &detail.ItemSummary)
		return detail, nil
	}

	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return nil, err
	}
	if sh, _, found := s.index.findItemSnapshot(itemID); found {
		detail.UserState = hydrateMemItemState(sh, &detail.ItemSummary, states, access)
		return detail, nil
	}
	if st, ok := states[itemID]; ok {
		detail.UserState = st
	}
	return detail, nil
}

func (s *Service) loadDetailSingleflight(ctx context.Context, itemID int64) (*ItemDetail, error) {
	s.detailFlightMu.Lock()
	if s.detailCache != nil {
		if cached, ok := s.detailCache.Get(itemID); ok {
			s.detailFlightMu.Unlock()
			return cached, nil
		}
	}
	call, joining := s.detailInflight[itemID]
	if !joining {
		if err := ctx.Err(); err != nil {
			s.detailFlightMu.Unlock()
			return nil, err
		}
		var shardEpoch uint64
		if s.detailCache != nil {
			shardEpoch = s.detailCache.ShardEpoch(itemID)
		}
		call = &detailLoadCall{done: make(chan struct{})}
		s.detailInflight[itemID] = call
		s.detailFlightMu.Unlock()

		loadCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), singleflightLoadTimeout)
		go func(c *detailLoadCall) {
			defer cancel()
			var canonical *ItemDetail
			var loadErr error
			defer func() {
				s.detailFlightMu.Lock()
				if s.detailInflight[itemID] == c {
					delete(s.detailInflight, itemID)
				}
				c.detail = canonical
				c.err = loadErr
				close(c.done)
				s.detailFlightMu.Unlock()
			}()

			loaded, err := s.repo.GetItemDetail(loadCtx, itemID)
			if err == nil && loaded == nil {
				err = ErrNotFound
			}
			loadErr = err
			if err == nil {
				normalizeDetailTags(loaded)
				canonical = cloneItemDetail(loaded)
				canonical.UserState = UserItemSummary{}
				if s.detailCache != nil {
					s.detailCache.SetImmutableIfEpoch(canonical, shardEpoch)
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
		return cloneItemDetail(call.detail), nil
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
	_ map[int64]uint64,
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
		if s.detailCache != nil {
			if cached, hit := s.detailCache.Get(id); hit {
				out[id] = cached
				continue
			}
		}
		if existing, joining := s.detailInflight[id]; joining {
			waitCalls = append(waitCalls, waitDetailCall{id: id, call: existing})
			continue
		}
		var shardEpoch uint64
		if s.detailCache != nil {
			shardEpoch = s.detailCache.ShardEpoch(id)
		}
		call := &detailLoadCall{done: make(chan struct{})}
		s.detailInflight[id] = call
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
					if s.detailInflight[item.id] == item.call {
						delete(s.detailInflight, item.id)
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
			epochByID := make(map[int64]uint64, len(owned))
			for _, item := range owned {
				epochByID[item.id] = item.epoch
			}
			for id, det := range fetched {
				normalizeDetailTags(&det)
				canonical := cloneItemDetail(&det)
				canonical.UserState = UserItemSummary{}
				if s.detailCache != nil {
					s.detailCache.SetImmutableIfEpoch(canonical, epochByID[id])
				}
				canonicals[id] = canonical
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
	var missEpochs map[int64]uint64
	for _, id := range uniqueIDs {
		if !s.pgDirect {
			if _, it, found := s.index.findItemSnapshot(id); found && !access.AllowsItem(&it) {
				continue
			}
		}
		if s.detailCache != nil {
			if cached, ok := s.detailCache.Get(id); ok {
				raw[id] = cached
				continue
			}
			if missEpochs == nil {
				missEpochs = make(map[int64]uint64, len(uniqueIDs))
			}
			missEpochs[id] = s.detailCache.ShardEpoch(id)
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
			fetched, err := s.fetchBatchDetailsToCache(ctx, misses, missEpochs)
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
		var err error
		if s.pgDirect {
			if ptLoader, ok := s.repo.(UserItemStatePointLoader); ok {
				ids := make([]int64, 0, len(raw))
				for id := range raw {
					ids = append(ids, id)
				}
				states, err = ptLoader.LoadUserItemStates(ctx, access.UserID, ids)
			} else {
				states, err = s.hydrateUser(ctx, access.UserID)
			}
		} else {
			states, err = s.hydrateUser(ctx, access.UserID)
		}
		if err != nil {
			return nil, err
		}
	}
	for id, det := range raw {
		if det == nil || !access.AllowsItem(&det.ItemSummary) || !access.AllowsTags(det.Tags) {
			continue
		}
		if !s.pgDirect {
			if sh, _, found := s.index.findItemSnapshot(id); found {
				det.UserState = hydrateMemItemState(sh, &det.ItemSummary, states, access)
				out[id] = *det
				continue
			}
		}
		if st, ok := states[id]; ok {
			det.UserState = st
		}
		if s.pgDirect {
			s.overlayWriteThroughItem(access.UserID, &det.ItemSummary)
		}
		out[id] = *det
	}
	return out, nil
}

// SupportsLongTail reports whether the backing Repository implements full
// multi-facet QueryLongTail filtering against persistence.
func (s *Service) SupportsLongTail() bool {
	if s == nil || s.repo == nil {
		return false
	}
	if capRepo, ok := s.repo.(LongTailCapableRepository); ok {
		return capRepo.SupportsLongTail()
	}
	return false
}

// isPureUserStateGridFilter reports whether filter is a pure user-state browse
// (Watched / Favorite only, without static multi-facet predicates). Such queries
// execute directly on PG17's indexed streaming semi/anti-joins instead of
// fetching all user watched/favorite IDs and shipping them over IPC to Tantivy.
func isPureUserStateGridFilter(f LongTailFilter) bool {
	if f.Watched == nil && f.Favorite == nil {
		return false
	}
	return len(f.Genres) == 0 &&
		len(f.Tags) == 0 &&
		f.EntityID == 0 &&
		f.Codec == "" &&
		f.MinHeight == 0 &&
		f.MaxHeight == 0 &&
		len(f.Years) == 0 &&
		f.YearMin == nil &&
		f.YearMax == nil &&
		strings.TrimSpace(f.NameStartsWith) == ""
}

// QueryLongTail routes multi-facet queries directly to Repository (or Tantivy for
// static/hybrid multi-facet grids) and overlays live UserState.
func (s *Service) QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error) {
	if s.repo == nil {
		return nil, 0, ErrNotFound
	}
	if s.pgDirect && s.searchEngine != nil && s.searchEngine.Ready() && !isPureUserStateGridFilter(filter) {
		if items, total, used, err := s.queryGridViaEngine(ctx, access, filter); err == nil && used {
			return items, total, nil
		}
	}
	items, total, err := s.repo.QueryLongTail(ctx, access, filter)
	if err != nil {
		return nil, 0, err
	}
	if s.pgDirect {
		s.overlayWriteThroughList(access.UserID, items)
		return items, total, nil
	}
	if access.UserID != 0 && len(items) > 0 {
		states, err := s.hydrateUser(ctx, access.UserID)
		if err != nil {
			return nil, 0, err
		}
		for i := range items {
			if sh, _, ok := s.index.findItemSnapshot(items[i].ID); ok {
				items[i].UserState = hydrateMemItemState(sh, &items[i], states, access)
			} else {
				overlayFallbackItemState(&items[i], states)
			}
		}
	}
	return items, total, nil
}
