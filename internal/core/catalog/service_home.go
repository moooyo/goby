package catalog

import (
	"context"
	"slices"
	"sort"
)

// HomeSectionRepository is an optional Repository capability allowing Emby and
// Native callers that need only one home shelf (Resume, NextUp, or Latest) to
// execute a single targeted SQL query instead of all three home queries.
type HomeSectionRepository interface {
	QueryHomeResume(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
	QueryHomeNextUp(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
	QueryHomeLatest(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) ([]ItemSummary, error)
}

// HomeResume returns only the user's in-progress Resume shelf.
func (s *Service) HomeResume(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	if secRepo, ok := s.repo.(HomeSectionRepository); ok {
		canCache := s.homeCache != nil && !access.HasItemFilters()
		var (
			catGen uint64
			psGen  uint64
		)
		if canCache {
			catGen = s.effectiveCatalogGen(access)
			psGen = s.currentPlaystateGen(access.UserID)
		}

		var libBuf [16]int64
		sortedLibIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
		if err != nil || len(sortedLibIDs) == 0 {
			return nil, err
		}
		if !slices.IsSorted(sortedLibIDs) {
			slices.Sort(sortedLibIDs)
		}

		var cacheKey homeCacheKey
		if canCache {
			cacheKey = homeCacheKey{
				userID:   access.UserID,
				kind:     homeKindResume,
				allLibs:  access.AllLibraries,
				limit:    limit,
				libsHash: hashLibraryIDs(sortedLibIDs),
			}
			if cached, ok := s.homeCache.GetSection(cacheKey, sortedLibIDs, catGen, psGen); ok {
				return cached, nil
			}
			if s.resumeFlight != nil {
				queryLibIDs := slices.Clone(sortedLibIDs)
				flightKey := homeFlightKey{
					cacheKey: cacheKey,
					catGen:   catGen,
					psGen:    psGen,
				}
				items, err, shared := s.resumeFlight.DoShared(ctx, flightKey, func(flightCtx context.Context) ([]ItemSummary, error) {
					if cached, ok := s.homeCache.GetSection(cacheKey, queryLibIDs, catGen, psGen); ok {
						return cached, nil
					}
					loaded, err := secRepo.QueryHomeResume(flightCtx, access, queryLibIDs, limit)
					if err != nil {
						return nil, err
					}
					deltas := s.index.getWriteThroughDeltas(access.UserID)
					loaded = s.overlayWriteThroughResume(flightCtx, access, loaded, deltas, limit)
					if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
						s.homeCache.SetSection(cacheKey, queryLibIDs, catGen, psGen, loaded)
					}
					return loaded, nil
				})
				if err != nil {
					return nil, err
				}
				if shared {
					return cloneItemSummaries(items), nil
				}
				return items, nil
			}
		}

		queryLibIDs := slices.Clone(sortedLibIDs)
		items, err := secRepo.QueryHomeResume(ctx, access, queryLibIDs, limit)
		if err != nil {
			return nil, err
		}
		deltas := s.index.getWriteThroughDeltas(access.UserID)
		items = s.overlayWriteThroughResume(ctx, access, items, deltas, limit)
		if canCache && s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
			s.homeCache.SetSection(cacheKey, sortedLibIDs, catGen, psGen, items)
		}
		return items, nil
	}
	home, err := s.Home(ctx, access, limit)
	if err != nil {
		return nil, err
	}
	return home.Resume, nil
}

// HomeNextUp returns only the user's NextUp episodes shelf.
func (s *Service) HomeNextUp(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	if secRepo, ok := s.repo.(HomeSectionRepository); ok {
		canCache := s.homeCache != nil && !access.HasItemFilters()
		var (
			catGen uint64
			psGen  uint64
		)
		if canCache {
			catGen = s.effectiveCatalogGen(access)
			psGen = s.currentPlaystateGen(access.UserID)
		}

		var libBuf [16]int64
		sortedLibIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
		if err != nil || len(sortedLibIDs) == 0 {
			return nil, err
		}
		if !slices.IsSorted(sortedLibIDs) {
			slices.Sort(sortedLibIDs)
		}

		var cacheKey homeCacheKey
		if canCache {
			cacheKey = homeCacheKey{
				userID:   access.UserID,
				kind:     homeKindNextUp,
				allLibs:  access.AllLibraries,
				limit:    limit,
				libsHash: hashLibraryIDs(sortedLibIDs),
			}
			if cached, ok := s.homeCache.GetSection(cacheKey, sortedLibIDs, catGen, psGen); ok {
				return cached, nil
			}
			if s.nextUpFlight != nil {
				queryLibIDs := slices.Clone(sortedLibIDs)
				flightKey := homeFlightKey{
					cacheKey: cacheKey,
					catGen:   catGen,
					psGen:    psGen,
				}
				items, err, shared := s.nextUpFlight.DoShared(ctx, flightKey, func(flightCtx context.Context) ([]ItemSummary, error) {
					if cached, ok := s.homeCache.GetSection(cacheKey, queryLibIDs, catGen, psGen); ok {
						return cached, nil
					}
					loaded, err := secRepo.QueryHomeNextUp(flightCtx, access, queryLibIDs, limit)
					if err != nil {
						return nil, err
					}
					deltas := s.index.getWriteThroughDeltas(access.UserID)
					loaded = filterWriteThroughNextUp(loaded, deltas)
					if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
						s.homeCache.SetSection(cacheKey, queryLibIDs, catGen, psGen, loaded)
					}
					return loaded, nil
				})
				if err != nil {
					return nil, err
				}
				if shared {
					return cloneItemSummaries(items), nil
				}
				return items, nil
			}
		}

		queryLibIDs := slices.Clone(sortedLibIDs)
		items, err := secRepo.QueryHomeNextUp(ctx, access, queryLibIDs, limit)
		if err != nil {
			return nil, err
		}
		deltas := s.index.getWriteThroughDeltas(access.UserID)
		items = filterWriteThroughNextUp(items, deltas)
		if canCache && s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
			s.homeCache.SetSection(cacheKey, sortedLibIDs, catGen, psGen, items)
		}
		return items, nil
	}
	home, err := s.Home(ctx, access, limit)
	if err != nil {
		return nil, err
	}
	return home.NextUp, nil
}

// HomeLatest returns only the Latest added items shelf.
func (s *Service) HomeLatest(ctx context.Context, access UserAccess, limit int) ([]ItemSummary, error) {
	if limit <= 0 {
		limit = 20
	}
	if secRepo, ok := s.repo.(HomeSectionRepository); ok {
		libs, err := s.ListLibraries(ctx, access)
		if err != nil || len(libs) == 0 {
			return nil, err
		}
		libIDs := make([]int64, len(libs))
		for i, l := range libs {
			libIDs[i] = l.ID
		}
		items, err := secRepo.QueryHomeLatest(ctx, access, libIDs, limit)
		if err != nil {
			return nil, err
		}
		s.overlayWriteThroughList(access.UserID, items)
		return items, nil
	}
	home, err := s.Home(ctx, access, limit)
	if err != nil {
		return nil, err
	}
	return home.Latest, nil
}

// Home aggregates Views, Resume, NextUp, and Latest for the authenticated user.
func (s *Service) Home(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
	if limit <= 0 {
		limit = 20
	}
	canCache := s.homeCache != nil && !access.HasItemFilters()
	var (
		catGen uint64
		psGen  uint64
	)
	if canCache {
		catGen = s.effectiveCatalogGen(access)
		psGen = s.currentPlaystateGen(access.UserID)
	}

	var libBuf [16]int64
	sortedLibIDs, err := s.collectAllowedLibIDsPG(ctx, access, libBuf[:0])
	if err != nil {
		return HomeResult{}, err
	}
	if len(sortedLibIDs) == 0 {
		return HomeResult{}, nil
	}
	if !slices.IsSorted(sortedLibIDs) {
		slices.Sort(sortedLibIDs)
	}

	var cacheKey homeCacheKey
	if canCache {
		cacheKey = homeCacheKey{
			userID:   access.UserID,
			kind:     homeKindFull,
			allLibs:  access.AllLibraries,
			limit:    limit,
			libsHash: hashLibraryIDs(sortedLibIDs),
		}
		if cached, ok := s.homeCache.GetFull(cacheKey, sortedLibIDs, catGen, psGen); ok {
			return cached, nil
		}
		if s.homeFlight != nil {
			queryLibIDs := slices.Clone(sortedLibIDs)
			flightKey := homeFlightKey{
				cacheKey: cacheKey,
				catGen:   catGen,
				psGen:    psGen,
			}
			res, err, shared := s.homeFlight.DoShared(ctx, flightKey, func(flightCtx context.Context) (HomeResult, error) {
				if cached, ok := s.homeCache.GetFull(cacheKey, queryLibIDs, catGen, psGen); ok {
					return cached, nil
				}
				loaded, err := s.loadHomePG(flightCtx, access, limit)
				if err != nil {
					return HomeResult{}, err
				}
				if s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
					s.homeCache.SetFull(cacheKey, queryLibIDs, catGen, psGen, loaded)
				}
				return loaded, nil
			})
			if err != nil {
				return HomeResult{}, err
			}
			if shared {
				return cloneHomeResult(res), nil
			}
			return res, nil
		}
	}

	res, err := s.loadHomePG(ctx, access, limit)
	if err != nil {
		return HomeResult{}, err
	}
	if canCache && s.effectiveCatalogGen(access) == catGen && s.currentPlaystateGen(access.UserID) == psGen {
		s.homeCache.SetFull(cacheKey, sortedLibIDs, catGen, psGen, res)
	}
	return res, nil
}

func (s *Service) loadHomePG(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
	libs, err := s.getLibrariesPG(ctx)
	if err != nil {
		return HomeResult{}, err
	}
	var res HomeResult
	var libIDs []int64
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			res.Views = append(res.Views, lib)
			libIDs = append(libIDs, lib.ID)
		}
	}
	if len(libIDs) == 0 {
		return res, nil
	}
	if fbRepo, ok := s.repo.(HomeFallbackRepository); ok {
		resume, nextUp, latest, err := fbRepo.QueryHomeFallback(ctx, access, libIDs, limit)
		if err != nil {
			return HomeResult{}, err
		}
		res.Resume = resume
		res.NextUp = nextUp
		res.Latest = latest
	}

	deltas := s.index.getWriteThroughDeltas(access.UserID)
	if len(deltas) > 0 {
		res.Resume = s.overlayWriteThroughResume(ctx, access, res.Resume, deltas, limit)
		res.NextUp = filterWriteThroughNextUp(res.NextUp, deltas)
		for i := range res.Latest {
			if d, ok := deltas[res.Latest[i].ID]; ok {
				applyWriteThroughDelta(&res.Latest[i], d)
			}
		}
	}
	return res, nil
}

func (s *Service) overlayWriteThroughResume(
	ctx context.Context,
	access UserAccess,
	items []ItemSummary,
	deltas map[int64]writeThroughDelta,
	limit int,
) []ItemSummary {
	if len(deltas) == 0 {
		return items
	}
	seen := make(map[int64]struct{}, len(items))
	filtered := items[:0]
	for _, it := range items {
		if d, ok := deltas[it.ID]; ok {
			applyWriteThroughDelta(&it, d)
			if it.UserState.Watched || it.UserState.PositionMS == 0 {
				continue
			}
		}
		seen[it.ID] = struct{}{}
		filtered = append(filtered, it)
	}
	items = filtered

	// Promote in-flight write-through in-progress items not yet flushed to PG:
	// serve warm items directly from detailCache (0 DB RTTs, 0 deep clones) and
	// batch any cold misses via BatchDetailRepository in a single PG round-trip.
	// For progress-only deltas not returned by PG's Resume query, point-load their
	// persisted UserState in one batch so already-watched items are not re-promoted
	// into Resume and Favorite/PlayCount stay intact.
	var progressOnlyIDs []int64
	for itemID, d := range deltas {
		if _, already := seen[itemID]; already {
			continue
		}
		if d.state.PositionMS <= 0 || (!d.progressOnly && d.state.Watched) {
			continue
		}
		if d.progressOnly {
			progressOnlyIDs = append(progressOnlyIDs, itemID)
		}
	}
	var baseStates map[int64]UserItemSummary
	if len(progressOnlyIDs) > 0 && access.UserID != 0 {
		if ptLoader, ok := s.repo.(UserItemStatePointLoader); ok {
			if loaded, err := ptLoader.LoadUserItemStates(ctx, access.UserID, progressOnlyIDs); err == nil {
				baseStates = loaded
			}
		}
	}

	var coldIDs []int64
	var coldEpochs map[int64]uint64
	for itemID, d := range deltas {
		if _, already := seen[itemID]; already {
			continue
		}
		if d.state.PositionMS <= 0 || (!d.progressOnly && d.state.Watched) {
			continue
		}
		if d.progressOnly && baseStates[itemID].Watched {
			continue
		}
		if s.detailCache != nil {
			if cached, ok := s.detailCache.GetSummary(itemID); ok {
				if access.AllowsItem(&cached) && access.AllowsTags(cached.Tags) && cached.Kind.IsPlayable() {
					if st, ok := baseStates[itemID]; ok {
						cached.UserState = st
					}
					applyWriteThroughDelta(&cached, d)
					if cached.UserState.PositionMS > 0 && !cached.UserState.Watched {
						items = append(items, cached)
					}
				}
				continue
			}
			if coldEpochs == nil {
				coldEpochs = make(map[int64]uint64)
			}
			coldEpochs[itemID] = s.detailCache.ShardEpoch(itemID)
		}
		coldIDs = append(coldIDs, itemID)
	}
	if len(coldIDs) > 0 {
		if _, ok := s.repo.(BatchDetailRepository); ok {
			if fetched, err := s.fetchBatchDetailsToCache(ctx, coldIDs, coldEpochs); err == nil {
				for _, itemID := range coldIDs {
					det := fetched[itemID]
					if det == nil || !access.AllowsItem(&det.ItemSummary) || !access.AllowsTags(det.Tags) || !det.Kind.IsPlayable() {
						continue
					}
					it := det.ItemSummary
					if st, ok := baseStates[itemID]; ok {
						it.UserState = st
					}
					applyWriteThroughDelta(&it, deltas[itemID])
					if it.UserState.PositionMS > 0 && !it.UserState.Watched {
						items = append(items, it)
					}
				}
			}
		} else {
			for _, itemID := range coldIDs {
				it, err := s.GetItemStaticSummary(ctx, access, itemID)
				if err != nil || !it.Kind.IsPlayable() {
					continue
				}
				if st, ok := baseStates[itemID]; ok {
					it.UserState = st
				}
				applyWriteThroughDelta(&it, deltas[itemID])
				if it.UserState.PositionMS > 0 && !it.UserState.Watched {
					items = append(items, it)
				}
			}
		}
	}
	sortResume(items)
	if len(items) > limit {
		items = items[:limit]
	}
	return items
}

func filterWriteThroughNextUp(items []ItemSummary, deltas map[int64]writeThroughDelta) []ItemSummary {
	if len(deltas) == 0 || len(items) == 0 {
		return items
	}
	filtered := items[:0]
	for _, it := range items {
		if d, ok := deltas[it.ID]; ok {
			applyWriteThroughDelta(&it, d)
			if it.UserState.Watched || it.UserState.PositionMS > 0 {
				continue
			}
		}
		filtered = append(filtered, it)
	}
	return filtered
}

func sortResume(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		return items[i].ID > items[j].ID
	})
}
