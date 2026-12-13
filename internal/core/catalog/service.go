package catalog

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/singleflight"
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

	globalCatalogGen  atomic.Uint64
	allLibsCatalogGen atomic.Uint64
	libCatalogGen     [libraryGenBuckets]atomic.Uint64
	userPlaystateGen  [playstateGenBuckets]atomic.Uint64
	playstateAllGen   atomic.Uint64

	homeFlight   *singleflight.Group[homeFlightKey, HomeResult]
	resumeFlight *singleflight.Group[homeFlightKey, []ItemSummary]
	nextUpFlight *singleflight.Group[homeFlightKey, []ItemSummary]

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
		homeFlight:     singleflight.New[homeFlightKey, HomeResult](singleflightLoadTimeout),
		resumeFlight:   singleflight.New[homeFlightKey, []ItemSummary](singleflightLoadTimeout),
		nextUpFlight:   singleflight.New[homeFlightKey, []ItemSummary](singleflightLoadTimeout),
		pgDirect:       pgDirect,
		detailInflight: make(map[int64]*detailLoadCall),
	}
}

func (s *Service) bumpGlobalCatalogGen() {
	if s != nil {
		s.globalCatalogGen.Add(1)
	}
}

func (s *Service) bumpLibraryCatalogGen(libraryID int64) {
	if s == nil {
		return
	}
	if libraryID <= 0 {
		s.globalCatalogGen.Add(1)
		return
	}
	s.libCatalogGen[uint64(libraryID)&(libraryGenBuckets-1)].Add(1)
	s.allLibsCatalogGen.Add(1)
}

func (s *Service) effectiveCatalogGen(access UserAccess) uint64 {
	if s == nil {
		return 0
	}
	gen := s.globalCatalogGen.Load()
	if access.AllLibraries {
		return gen + s.allLibsCatalogGen.Load()
	}
	for libID := range access.AllowedLibraries {
		if libID > 0 {
			gen += s.libCatalogGen[uint64(libID)&(libraryGenBuckets-1)].Load()
		}
	}
	return gen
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
	s.bumpGlobalCatalogGen()
}

// InvalidateLibraryDetails evicts all cached ItemDetails belonging to libraryID.
func (s *Service) InvalidateLibraryDetails(libraryID int64) {
	if s == nil {
		return
	}
	if s.detailCache != nil {
		s.detailCache.InvalidateLibrary(libraryID)
	}
	s.bumpLibraryCatalogGen(libraryID)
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
		s.bumpGlobalCatalogGen()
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
	s.bumpGlobalCatalogGen()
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
		s.bumpLibraryCatalogGen(libraryID)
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
	s.bumpLibraryCatalogGen(libraryID)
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
	s.bumpGlobalCatalogGen()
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
		s.bumpLibraryCatalogGen(libraryID)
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
				s.bumpLibraryCatalogGen(libraryID)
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
