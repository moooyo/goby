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
	if s.pgDirect {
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
	if s.pgDirect {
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
	if s.pgDirect {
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
	if s.pgDirect {
		return s.homePG(ctx, access, limit)
	}
	return s.homeMem(ctx, access, limit)
}

func (s *Service) homePG(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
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
	var coldIDs []int64
	var coldEpochs map[int64]uint64
	for itemID, d := range deltas {
		if _, already := seen[itemID]; already {
			continue
		}
		if d.state.PositionMS <= 0 || (!d.progressOnly && d.state.Watched) {
			continue
		}
		if s.detailCache != nil {
			if cached, ok := s.detailCache.GetSummary(itemID); ok {
				if access.AllowsItem(&cached) && access.AllowsTags(cached.Tags) && cached.Kind.IsPlayable() {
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

func (s *Service) homeMem(ctx context.Context, access UserAccess, limit int) (HomeResult, error) {
	states, err := s.hydrateUser(ctx, access.UserID)
	if err != nil {
		return HomeResult{}, err
	}

	shards := s.index.snapshotShards()
	var res HomeResult
	var degradedLibIDs []int64

	if len(shards) > 0 {
		for _, sh := range shards {
			if access.AllowsLibrary(sh.library.ID) {
				res.Views = append(res.Views, sh.library)
			}
		}
	} else if s.repo != nil {
		libs, err := s.repo.ListLibraries(ctx)
		if err != nil {
			return HomeResult{}, err
		}
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				res.Views = append(res.Views, lib)
				degradedLibIDs = append(degradedLibIDs, lib.ID)
			}
		}
	}

	activeShards := make([]*memLibraryShard, 0, len(shards))
	for _, sh := range shards {
		if !access.AllowsLibrary(sh.library.ID) {
			continue
		}
		if sh.degraded {
			degradedLibIDs = append(degradedLibIDs, sh.library.ID)
		} else {
			activeShards = append(activeShards, sh)
		}
	}

	// Resume & NextUp over active shards.
	if len(states) > 0 && len(activeShards) > 0 {
		for _, sh := range activeShards {
			watchedSeries := make(map[int64]struct{})
			for _, it := range sh.items {
				st, ok := states[it.ID]
				if !ok {
					continue
				}
				if it.Kind.IsPlayable() && st.PositionMS > 0 && !st.Watched && access.AllowsItem(&it) {
					cp := it
					cp.UserState = st
					res.Resume = append(res.Resume, cp)
				}
				if it.Kind == KindEpisode && st.Watched {
					sid := it.SeriesID
					if sid == 0 {
						sid = it.ParentID
					}
					if sid > 0 {
						watchedSeries[sid] = struct{}{}
					}
				}
			}

			for seriesID := range watchedSeries {
				series, ok := sh.items[seriesID]
				if !ok || !access.AllowsItem(&series) {
					continue
				}
				eps := sh.episodesForSeries(seriesID)
				if len(eps) == 0 {
					continue
				}
				lastWatchedIdx := -1
				var seriesLastPlayed int64
				for i := range eps {
					if !access.AllowsItem(&eps[i]) {
						continue
					}
					st := states[eps[i].ID]
					if !st.Watched {
						continue
					}
					if lastWatchedIdx == -1 ||
						st.LastPlayedUnix > seriesLastPlayed ||
						(st.LastPlayedUnix == seriesLastPlayed && i > lastWatchedIdx) {
						lastWatchedIdx = i
						seriesLastPlayed = st.LastPlayedUnix
					}
				}
				if lastWatchedIdx < 0 {
					continue
				}
				for i := lastWatchedIdx + 1; i < len(eps); i++ {
					ep := eps[i]
					if !access.AllowsItem(&ep) {
						continue
					}
					epSt := states[ep.ID]
					if epSt.Watched {
						continue
					}
					if epSt.PositionMS > 0 {
						break
					}
					epSt.LastPlayedUnix = seriesLastPlayed
					ep.UserState = epSt
					res.NextUp = append(res.NextUp, ep)
					break
				}
			}
		}
	}

	sortResume(res.Resume)
	if len(res.Resume) > limit {
		res.Resume = res.Resume[:limit]
	}
	sortNextUp(res.NextUp)
	if len(res.NextUp) > limit {
		res.NextUp = res.NextUp[:limit]
	}

	// Latest across active shards.
	var latestPool []struct {
		sh *memLibraryShard
		it ItemSummary
	}
	for _, sh := range activeShards {
		for _, it := range sh.items {
			if it.Kind == KindSeason || !access.AllowsItem(&it) {
				continue
			}
			latestPool = append(latestPool, struct {
				sh *memLibraryShard
				it ItemSummary
			}{sh: sh, it: it})
		}
	}
	sort.Slice(latestPool, func(i, j int) bool {
		if latestPool[i].it.AddedAtUnix != latestPool[j].it.AddedAtUnix {
			return latestPool[i].it.AddedAtUnix > latestPool[j].it.AddedAtUnix
		}
		return latestPool[i].it.ID > latestPool[j].it.ID
	})
	if len(latestPool) > limit {
		latestPool = latestPool[:limit]
	}
	res.Latest = make([]ItemSummary, len(latestPool))
	for i, c := range latestPool {
		it := c.it
		it.UserState = hydrateMemItemState(c.sh, &it, states, access)
		res.Latest[i] = it
	}

	// Degraded-shard fallback merge.
	if len(degradedLibIDs) > 0 && s.repo != nil {
		if fbRepo, ok := s.repo.(HomeFallbackRepository); ok {
			fbResume, fbNextUp, fbLatest, err := fbRepo.QueryHomeFallback(ctx, access, degradedLibIDs, limit)
			if err != nil {
				return HomeResult{}, err
			}
			if len(fbResume) > 0 {
				if len(states) > 0 {
					filtered := fbResume[:0]
					for _, it := range fbResume {
						if st, ok := states[it.ID]; ok {
							if st.Watched || st.PositionMS == 0 {
								continue
							}
							if st.LastPlayedUnix >= it.UserState.LastPlayedUnix {
								it.UserState = st
							}
						}
						filtered = append(filtered, it)
					}
					fbResume = filtered
				}
				res.Resume = append(res.Resume, fbResume...)
				sortResume(res.Resume)
				if len(res.Resume) > limit {
					res.Resume = res.Resume[:limit]
				}
			}
			if len(fbNextUp) > 0 {
				res.NextUp = append(res.NextUp, fbNextUp...)
				sortNextUp(res.NextUp)
				if len(res.NextUp) > limit {
					res.NextUp = res.NextUp[:limit]
				}
			}
			if len(fbLatest) > 0 {
				for i := range fbLatest {
					overlayFallbackItemState(&fbLatest[i], states)
				}
				res.Latest = append(res.Latest, fbLatest...)
				sortLatest(res.Latest)
				if len(res.Latest) > limit {
					res.Latest = res.Latest[:limit]
				}
			}
		}
	}

	return res, nil
}

func sortResume(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		return items[i].ID > items[j].ID
	})
}

func sortNextUp(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].UserState.LastPlayedUnix != items[j].UserState.LastPlayedUnix {
			return items[i].UserState.LastPlayedUnix > items[j].UserState.LastPlayedUnix
		}
		if items[i].SeriesID != items[j].SeriesID {
			return items[i].SeriesID < items[j].SeriesID
		}
		return items[i].ID < items[j].ID
	})
}

func sortLatest(items []ItemSummary) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].AddedAtUnix != items[j].AddedAtUnix {
			return items[i].AddedAtUnix > items[j].AddedAtUnix
		}
		return items[i].ID > items[j].ID
	})
}
