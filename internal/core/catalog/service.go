package catalog

import (
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/kernel/textfold"
	"github.com/moooyo/goby/internal/platform/bus"
)

// Repository defines the persistence boundary for core/catalog.
// Production deployments backed by PostgreSQL 17 (*PGRepository) serve all
// catalog reads directly from PG17 as the single source of truth; in-memory
// unit-test stubs use the lightweight mem_index.go helper.
type Repository interface {
	ListLibraries(ctx context.Context) ([]LibraryView, error)
	LoadLibraryShard(ctx context.Context, libraryID int64) (LibraryShardData, error)
	LoadUserState(ctx context.Context, userID int64) (map[int64]UserItemSummary, error)
	GetItemDetail(ctx context.Context, itemID int64) (*ItemDetail, error)
	QueryLongTail(ctx context.Context, access UserAccess, filter LongTailFilter) ([]ItemSummary, int, error)
	QueryLibraryFallback(ctx context.Context, access UserAccess, libraryID int64, kind ItemKind, sortBy SortField, desc bool, offset, limit int) ([]ItemSummary, int, error)
}

// HomeFallbackRepository is an optional extension of Repository that serves Home
// sections (Resume, NextUp, Latest) directly from persistence.
type HomeFallbackRepository interface {
	QueryHomeFallback(ctx context.Context, access UserAccess, libraryIDs []int64, limit int) (resume []ItemSummary, nextUp []ItemSummary, latest []ItemSummary, err error)
}

// SearchFallbackRepository is an optional extension of Repository that executes
// search directly against persistence.
type SearchFallbackRepository interface {
	QuerySearchFallback(ctx context.Context, access UserAccess, libraryIDs []int64, query string, kinds []ItemKind, limit int) ([]ItemSummary, error)
}

// DrillDownFallbackRepository is an optional extension of Repository that serves
// SeriesDrillDown and GetItemSummary directly from persistence.
type DrillDownFallbackRepository interface {
	QuerySeriesDrillDownFallback(ctx context.Context, access UserAccess, seriesID, seasonID int64) ([]ItemSummary, error)
	QueryItemSummaryFallback(ctx context.Context, access UserAccess, itemID int64) (ItemSummary, error)
}

// AlbumDrillDownFallbackRepository is an optional extension of Repository that
// serves AlbumDrillDown directly from persistence.
type AlbumDrillDownFallbackRepository interface {
	QueryAlbumDrillDownFallback(ctx context.Context, access UserAccess, albumID int64) ([]ItemSummary, error)
}

// ItemSummaryLoader is an optional extension of Repository that loads a small targeted
// set of compact ItemSummary projections for incremental patching in stub mode.
type ItemSummaryLoader interface {
	LoadItemSummaries(ctx context.Context, libraryID int64, itemIDs []int64) ([]ItemSummary, error)
}

// BatchDetailRepository is an optional extension of Repository that hydrates
// multiple ItemDetail records in a single pipelined database round-trip.
type BatchDetailRepository interface {
	GetItemDetails(ctx context.Context, itemIDs []int64) (map[int64]ItemDetail, error)
}

// LongTailCapableRepository is an optional extension of Repository indicating
// that QueryLongTail executes full multi-facet filtering against persistence.
type LongTailCapableRepository interface {
	SupportsLongTail() bool
}

// pgSingleSourceRepo marks a Repository (such as *PGRepository) that serves
// all catalog reads directly from PostgreSQL 17 without Go-heap library shards.
type pgSingleSourceRepo interface {
	IsPGSingleSource() bool
}

type detailLoadCall struct {
	done   chan struct{}
	detail *ItemDetail // immutable canonical detail (UserState cleared)
	err    error
}

// Service serves protocol-neutral catalog queries. When backed by *PGRepository,
// Service queries PostgreSQL 17 directly as the single source of truth while
// keeping DetailCache for hot ItemDetail reads and write-through playstate
// overlays for instant Read-Your-Writes. When backed by an in-memory test stub,
// Service serves from the lightweight Index in mem_index.go.
type Service struct {
	index        *Index
	repo         Repository
	detailCache  *detailCache
	homeCache    *userHomeCache
	eventBus     bus.Bus
	searchEngine SearchEngine
	pgDirect     bool

	catalogGen       atomic.Uint64
	userPlaystateGen [playstateGenBuckets]atomic.Uint64
	playstateAllGen  atomic.Uint64

	libsMu           sync.RWMutex
	cachedLibs       []LibraryView
	cachedLibsLoaded bool

	detailFlightMu sync.Mutex
	detailInflight map[int64]*detailLoadCall

	probeHookMu    sync.RWMutex
	onDemandProber func(ctx context.Context, detail *ItemDetail) bool
}

// SetOnDemandProber registers an optional callback invoked by GetDetailStatic
// when an RBAC-authorized item contains active assets with probe_source='pending'.
// Returning true signals that probe facts were persisted so GetDetailStatic
// invalidates DetailCache and reloads the freshly probed ItemDetail once.
func (s *Service) SetOnDemandProber(fn func(ctx context.Context, detail *ItemDetail) bool) {
	if s == nil {
		return
	}
	s.probeHookMu.Lock()
	s.onDemandProber = fn
	s.probeHookMu.Unlock()
}

func (s *Service) getOnDemandProber() func(ctx context.Context, detail *ItemDetail) bool {
	if s == nil {
		return nil
	}
	s.probeHookMu.RLock()
	fn := s.onDemandProber
	s.probeHookMu.RUnlock()
	return fn
}

func hasPendingProbeAsset(detail *ItemDetail) bool {
	if detail == nil {
		return false
	}
	for i := range detail.Versions {
		for j := range detail.Versions[i].Assets {
			a := &detail.Versions[i].Assets[j]
			if a.Status == "active" && a.ProbeSource == "pending" {
				return true
			}
		}
	}
	return false
}

// SetEventBus attaches a cluster event bus so transactional mutations (such as
// identity merge/split) publish compact TopicCatalogDelta notifications.
func (s *Service) SetEventBus(b bus.Bus) {
	if s != nil {
		s.eventBus = b
	}
}

// NewService creates a catalog Service backed by idx and repo, sharing idx's
// detailCache.
func NewService(idx *Index, repo Repository) *Service {
	if idx == nil {
		idx = NewIndex(DefaultIndexConfig())
	}
	pgDirect := false
	if r, ok := repo.(pgSingleSourceRepo); ok && r.IsPGSingleSource() {
		pgDirect = true
	}
	return &Service{
		index:          idx,
		repo:           repo,
		detailCache:    idx.detailCache,
		homeCache:      newUserHomeCache(defaultHomeCacheCap),
		pgDirect:       pgDirect,
		detailInflight: make(map[int64]*detailLoadCall),
	}
}

func (s *Service) bumpCatalogGen() {
	if s != nil {
		s.catalogGen.Add(1)
	}
}

func (s *Service) bumpUserPlaystateGen(userID int64) {
	if s == nil {
		return
	}
	if userID == 0 {
		s.playstateAllGen.Add(1)
		return
	}
	s.userPlaystateGen[uint64(userID)&(playstateGenBuckets-1)].Add(1)
}

func (s *Service) bumpAllPlaystateGen() {
	if s != nil {
		s.playstateAllGen.Add(1)
	}
}

func (s *Service) currentPlaystateGen(userID int64) uint64 {
	if s == nil {
		return 0
	}
	slot := uint64(userID) & (playstateGenBuckets - 1)
	gen := s.userPlaystateGen[slot].Load() + s.playstateAllGen.Load()
	if s.index != nil {
		gen += s.index.userInvalidGen[slot].Load() + s.index.userInvalidAllGen.Load()
	}
	return gen
}

// InvalidateDetail evicts a single item's cached ItemDetail on catalog delta events.
func (s *Service) InvalidateDetail(itemID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateItem(itemID)
	}
	s.bumpCatalogGen()
}

// InvalidateLibraryDetails evicts all cached ItemDetails belonging to libraryID.
func (s *Service) InvalidateLibraryDetails(libraryID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpCatalogGen()
}

// InvalidateUser evicts cached playstate, write-through deltas, and cached Home
// results for userID.
func (s *Service) InvalidateUser(userID int64) {
	if s == nil {
		return
	}
	if s.index != nil {
		s.index.InvalidateUser(userID)
	}
	s.bumpUserPlaystateGen(userID)
}

// InvalidateAllUsers evicts cached playstate and cached Home results for all users.
func (s *Service) InvalidateAllUsers() {
	if s == nil {
		return
	}
	if s.index != nil {
		s.index.InvalidateAllUsers()
	}
	s.bumpAllPlaystateGen()
}

// Index returns the underlying Index.
func (s *Service) Index() *Index {
	return s.index
}

// Stats returns live operational metrics from Index and DetailCache.
func (s *Service) Stats() IndexStats {
	if s == nil || s.index == nil {
		return IndexStats{}
	}
	return s.index.Stats()
}

func (s *Service) refreshCachedLibraries(ctx context.Context) ([]LibraryView, error) {
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	cp := slices.Clone(libs)
	s.libsMu.Lock()
	s.cachedLibs = cp
	s.cachedLibsLoaded = true
	s.libsMu.Unlock()
	return slices.Clone(cp), nil
}

func (s *Service) getLibrariesPG(ctx context.Context) ([]LibraryView, error) {
	s.libsMu.RLock()
	if s.cachedLibsLoaded {
		cp := slices.Clone(s.cachedLibs)
		s.libsMu.RUnlock()
		return cp, nil
	}
	s.libsMu.RUnlock()
	return s.refreshCachedLibraries(ctx)
}

func (s *Service) collectAllowedLibIDsPG(ctx context.Context, access UserAccess, dst []int64) ([]int64, error) {
	s.libsMu.RLock()
	if s.cachedLibsLoaded {
		for _, lib := range s.cachedLibs {
			if access.AllowsLibrary(lib.ID) {
				dst = append(dst, lib.ID)
			}
		}
		s.libsMu.RUnlock()
		return dst, nil
	}
	s.libsMu.RUnlock()

	libs, err := s.refreshCachedLibraries(ctx)
	if err != nil {
		return nil, err
	}
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			dst = append(dst, lib.ID)
		}
	}
	return dst, nil
}

// RefreshAll refreshes library navigation views and invalidates DetailCache.
// In PG-direct mode, no full-library items are loaded into Go heap.
func (s *Service) RefreshAll(ctx context.Context) error {
	if s.repo == nil {
		return nil
	}
	if s.pgDirect {
		if _, err := s.refreshCachedLibraries(ctx); err != nil {
			return err
		}
		if s.detailCache != nil {
			s.detailCache.InvalidateAll()
		}
		s.bumpCatalogGen()
		return nil
	}
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return err
	}
	for _, lib := range libs {
		data, err := s.repo.LoadLibraryShard(ctx, lib.ID)
		if err != nil {
			return err
		}
		s.index.ReplaceLibrary(data)
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateAll()
	}
	s.bumpCatalogGen()
	return nil
}

// RefreshLibrary refreshes a single library's metadata and invalidates its DetailCache entries.
// In PG-direct mode, no full-library items are loaded into Go heap.
func (s *Service) RefreshLibrary(ctx context.Context, libraryID int64) error {
	if s.repo == nil {
		return ErrNotFound
	}
	if s.pgDirect {
		if _, err := s.refreshCachedLibraries(ctx); err != nil {
			return err
		}
		if s.detailCache != nil {
			s.detailCache.InvalidateLibrary(libraryID)
		}
		s.bumpCatalogGen()
		return nil
	}
	data, err := s.repo.LoadLibraryShard(ctx, libraryID)
	if err != nil {
		return err
	}
	s.index.ReplaceLibrary(data)
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpCatalogGen()
	return nil
}

// RemoveLibrary removes a deleted library from cached views / in-memory index
// and evicts any cached item details belonging to that library.
func (s *Service) RemoveLibrary(libraryID int64) {
	if s == nil {
		return
	}
	s.libsMu.Lock()
	if len(s.cachedLibs) > 0 {
		filtered := s.cachedLibs[:0]
		for _, lib := range s.cachedLibs {
			if lib.ID != libraryID {
				filtered = append(filtered, lib)
			}
		}
		s.cachedLibs = filtered
	}
	s.libsMu.Unlock()
	if s.index != nil {
		s.index.RemoveLibrary(libraryID)
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpCatalogGen()
}

// RefreshItems invalidates cached ItemDetails for itemIDs. In PG-direct mode,
// PostgreSQL 17 is already authoritative so no Go-heap shard patching is performed.
func (s *Service) RefreshItems(ctx context.Context, libraryID int64, itemIDs []int64) error {
	if s.detailCache != nil {
		for _, id := range itemIDs {
			if id > 0 {
				s.detailCache.InvalidateItem(id)
			}
		}
	}
	if s.pgDirect {
		s.bumpCatalogGen()
		return nil
	}
	if s.repo == nil {
		return s.RefreshLibrary(ctx, libraryID)
	}

	uniqueIDs := make([]int64, 0, len(itemIDs))
	seen := make(map[int64]struct{}, len(itemIDs))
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
	if len(uniqueIDs) == 0 || len(uniqueIDs) > maxPatchItems {
		return s.RefreshLibrary(ctx, libraryID)
	}

	sh, ok := s.index.getShardSnapshot(libraryID)
	if !ok || sh.degraded {
		return s.RefreshLibrary(ctx, libraryID)
	}

	if loader, ok := s.repo.(ItemSummaryLoader); ok {
		loaded, err := loader.LoadItemSummaries(ctx, libraryID, uniqueIDs)
		if err == nil {
			var missingIDs []int64
			if len(loaded) < len(uniqueIDs) {
				present := make(map[int64]struct{}, len(loaded))
				for i := range loaded {
					present[loaded[i].ID] = struct{}{}
				}
				for _, id := range uniqueIDs {
					if _, ok := present[id]; !ok {
						missingIDs = append(missingIDs, id)
					}
				}
			}
			if s.index.ApplyDelta(libraryID, loaded, missingIDs) {
				s.bumpCatalogGen()
				return nil
			}
		}
	}

	return s.RefreshLibrary(ctx, libraryID)
}

// ApplyPlaystate synchronously writes a playstate transition into the write-through
// overlay for instant Read-Your-Writes across all catalog reads.
func (s *Service) ApplyPlaystate(userID, itemID int64, state UserItemSummary) {
	s.index.ApplyUserStateDelta(userID, itemID, state)
	s.bumpUserPlaystateGen(userID)
}

// ApplyProgressDelta synchronously merges an incremental playback position update
// into the write-through overlay without overwriting Watched, Favorite, or PlayCount.
func (s *Service) ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix int64) {
	s.index.ApplyProgressDelta(userID, itemID, positionMS, lastPlayedUnix)
	s.bumpUserPlaystateGen(userID)
}

func (s *Service) hydrateUser(ctx context.Context, userID int64) (map[int64]UserItemSummary, error) {
	if userID == 0 {
		return nil, nil
	}
	var loader func(context.Context, int64) (map[int64]UserItemSummary, error)
	if s.repo != nil {
		loader = s.repo.LoadUserState
	}
	return s.index.getOrLoadUserStates(ctx, userID, loader)
}

func (s *Service) overlayWriteThroughList(userID int64, items []ItemSummary) {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 || len(items) == 0 {
		return
	}
	for i := range items {
		if d, ok := deltas[items[i].ID]; ok {
			applyWriteThroughDelta(&items[i], d)
		}
	}
}

func (s *Service) overlayWriteThroughItem(userID int64, it *ItemSummary) {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 || it == nil {
		return
	}
	if d, ok := deltas[it.ID]; ok {
		applyWriteThroughDelta(it, d)
	}
}

func overlayFallbackItemState(it *ItemSummary, states map[int64]UserItemSummary) {
	if len(states) == 0 {
		return
	}
	st, ok := states[it.ID]
	if !ok {
		return
	}
	if it.Kind.IsContainer() {
		st.UnplayedCount = it.UserState.UnplayedCount
		st.PlayedPercent = it.UserState.PlayedPercent
		if it.UserState.Watched {
			st.Watched = true
		}
	}
	it.UserState = st
}

// UserItemStatePointLoader is an optional Repository capability that loads
// live UserItemSummary records strictly for the requested itemIDs instead of
// scanning a user's entire watch history.
type UserItemStatePointLoader interface {
	LoadUserItemStates(ctx context.Context, userID int64, itemIDs []int64) (map[int64]UserItemSummary, error)
}

// ListLibraries returns the libraries visible to access from the in-memory
// library cache (zero PostgreSQL round trips on warm reads).
func (s *Service) ListLibraries(ctx context.Context, access UserAccess) ([]LibraryView, error) {
	if s.pgDirect {
		libs, err := s.getLibrariesPG(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]LibraryView, 0, len(libs))
		for _, lib := range libs {
			if access.AllowsLibrary(lib.ID) {
				out = append(out, lib)
			}
		}
		return out, nil
	}
	shards := s.index.snapshotShards()
	if len(shards) > 0 {
		out := make([]LibraryView, 0, len(shards))
		for _, sh := range shards {
			if access.AllowsLibrary(sh.library.ID) {
				out = append(out, sh.library)
			}
		}
		return out, nil
	}
	if s.repo == nil {
		return nil, nil
	}
	libs, err := s.repo.ListLibraries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LibraryView, 0, len(libs))
	for _, lib := range libs {
		if access.AllowsLibrary(lib.ID) {
			out = append(out, lib)
		}
	}
	return out, nil
}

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
				catGen = s.catalogGen.Load()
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
					limit:    limit,
					libsHash: hashLibraryIDs(sortedLibIDs),
				}
				if cached, ok := s.homeCache.GetSection(cacheKey, sortedLibIDs, catGen, psGen); ok {
					return cached, nil
				}
			}

			queryLibIDs := slices.Clone(sortedLibIDs)
			items, err := secRepo.QueryHomeResume(ctx, access, queryLibIDs, limit)
			if err != nil {
				return nil, err
			}
			deltas := s.index.getWriteThroughDeltas(access.UserID)
			items = s.overlayWriteThroughResume(ctx, access, items, deltas, limit)
			if canCache && s.catalogGen.Load() == catGen && s.currentPlaystateGen(access.UserID) == psGen {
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
				catGen = s.catalogGen.Load()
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
					limit:    limit,
					libsHash: hashLibraryIDs(sortedLibIDs),
				}
				if cached, ok := s.homeCache.GetSection(cacheKey, sortedLibIDs, catGen, psGen); ok {
					return cached, nil
				}
			}

			queryLibIDs := slices.Clone(sortedLibIDs)
			items, err := secRepo.QueryHomeNextUp(ctx, access, queryLibIDs, limit)
			if err != nil {
				return nil, err
			}
			deltas := s.index.getWriteThroughDeltas(access.UserID)
			items = filterWriteThroughNextUp(items, deltas)
			if canCache && s.catalogGen.Load() == catGen && s.currentPlaystateGen(access.UserID) == psGen {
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
		catGen = s.catalogGen.Load()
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
			limit:    limit,
			libsHash: hashLibraryIDs(sortedLibIDs),
		}
		if cached, ok := s.homeCache.GetFull(cacheKey, sortedLibIDs, catGen, psGen); ok {
			return cached, nil
		}
	}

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

	if canCache && s.catalogGen.Load() == catGen && s.currentPlaystateGen(access.UserID) == psGen {
		s.homeCache.SetFull(cacheKey, sortedLibIDs, catGen, psGen, res)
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
	missEpochs map[int64]uint64,
) (map[int64]*ItemDetail, error) {
	batchRepo, ok := s.repo.(BatchDetailRepository)
	if !ok || len(misses) == 0 {
		return nil, nil
	}
	fetched, err := batchRepo.GetItemDetails(ctx, misses)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]*ItemDetail, len(fetched))
	for id, det := range fetched {
		normalizeDetailTags(&det)
		canonical := cloneItemDetail(&det)
		canonical.UserState = UserItemSummary{}
		if s.detailCache != nil {
			s.detailCache.SetImmutableIfEpoch(canonical, missEpochs[id])
		}
		out[id] = cloneItemDetail(canonical)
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

	if len(misses) > 0 {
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
					if err == ErrNotFound {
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
