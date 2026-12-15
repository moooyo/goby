package catalog

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/search"
)

const (
	defaultSearchFlushInterval = 250 * time.Millisecond
	defaultSearchBatchSize     = 1000
	defaultSearchSweepInterval = 5 * time.Minute
	searchSweepOverlap         = 10 * time.Second
	searchTimestampFileName    = "sync.ts"
	maxCoalescedDirtyItems     = 65536
)

// LibraryProjectionDelta describes the committed mutations for one library.
type LibraryProjectionDelta struct {
	LibraryID        int64
	Deleted          bool
	Reindexed        bool
	LibraryOnly      bool
	UpsertedItemIDs  []int64
	DeletedItemIDs   []int64
	InvalidatedItems []int64
	AssetIDs         []int64
	AssetOnly        bool
}

// CatalogProjectionBatch aggregates local cache & SSE notifications for a
// committed catalog or asset mutation.
type CatalogProjectionBatch struct {
	FullReset          bool
	InvalidateAllUsers bool
	InitialCatchUp     bool
	CacheOnly          bool
	AssetIDs           []int64
	AffectedUserIDs    []int64
	Reason             string
	Libraries          []LibraryProjectionDelta
}

// IsEmpty reports whether the batch contains no catalog or asset work.
func (b CatalogProjectionBatch) IsEmpty() bool {
	return !b.FullReset &&
		!b.InvalidateAllUsers &&
		len(b.Libraries) == 0 &&
		len(b.AssetIDs) == 0 &&
		len(b.AffectedUserIDs) == 0
}

// SearchEngine is the protocol-neutral search and multi-facet grid boundary.
type SearchEngine interface {
	IndexDir() string
	Ready() bool
	SetReady(ready bool)
	Stats(ctx context.Context) (search.Stats, error)
	Reset(ctx context.Context) error
	UpsertBatch(ctx context.Context, docs []search.Document, commit bool) error
	DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error
	DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error
	Commit(ctx context.Context) error
	Search(ctx context.Context, q search.SearchQuery) ([]search.Summary, error)
	QueryGrid(ctx context.Context, q search.GridQuery) ([]search.Summary, int, error)
}

type restartAwareSearchEngine interface {
	SetOnRestart(fn func())
}

// SearchStore extends Repository with timestamp-based sweep queries,
// keyset cold-build streaming, zero-catalog-JOIN user state overlay, and sparse
// watched/favorite ID sets.
type SearchStore interface {
	FetchSearchItemIDsUpdatedSince(ctx context.Context, since time.Time, limit int) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error)
	FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) (docs []search.Document, missingIDs []int64, err error)
	FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) (docs []search.Document, maxItemID int64, err error)
	ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error)
	LoadUserStatesForSummaries(ctx context.Context, userID int64, items []ItemSummary) error
	FetchUserWatchedItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
	FetchUserFavoriteItemIDs(ctx context.Context, userID int64, libraryIDs []int64) ([]int64, error)
}

// SetSearchEngine attaches the embedded Tantivy SearchEngine to Service.
func (s *Service) SetSearchEngine(engine SearchEngine) {
	if s != nil {
		s.searchEngine = engine
	}
}

func summariesToItemSummaries(src []search.Summary) []ItemSummary {
	if len(src) == 0 {
		return nil
	}
	out := make([]ItemSummary, len(src))
	for i, ss := range src {
		out[i] = ItemSummary{
			ID:              ss.ID,
			LibraryID:       ss.LibraryID,
			Kind:            ItemKind(ss.Kind),
			Title:           ss.Title,
			SortTitle:       ss.SortTitle,
			OriginalTitle:   ss.OriginalTitle,
			ReleaseYear:     ss.ReleaseYear,
			PremiereDate:    ss.PremiereDate,
			ParentalRating:  ss.ParentalRating,
			CommunityRating: ss.CommunityRating,
			AddedAtUnix:     ss.AddedAtUnix,
			PosterBlobKey:   ss.PosterBlobKey,
			BackdropBlobKey: ss.BackdropBlobKey,
			DurationMS:      ss.DurationMS,
			SeriesID:        ss.SeriesID,
			ParentID:        ss.ParentID,
			GroupNum:        ss.GroupNum,
			ItemNum:         ss.ItemNum,
			Tags:            ss.Tags,
		}
	}
	return out
}

func buildSearchAccessFilter(access UserAccess, allowedLibIDs []int64) search.AccessFilter {
	af := search.AccessFilter{
		AllLibraries:      access.AllLibraries && len(allowedLibIDs) == 0,
		MaxParentalRating: access.MaxParentalRating,
		BlockedTags:       access.BlockedTags,
	}
	if len(allowedLibIDs) > 0 {
		af.AllLibraries = false
		af.AllowedLibraryIDs = allowedLibIDs
	} else if !access.AllLibraries {
		ids := make([]int64, 0, len(access.AllowedLibraries))
		for id := range access.AllowedLibraries {
			ids = append(ids, id)
		}
		af.AllowedLibraryIDs = ids
	}
	return af
}

func itemKindsToStrings(kinds []ItemKind) []string {
	if len(kinds) == 0 {
		return nil
	}
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if k != "" {
			out = append(out, string(k))
		}
	}
	return out
}

func (s *Service) searchViaEngine(
	ctx context.Context,
	access UserAccess,
	libIDs []int64,
	query string,
	kinds []ItemKind,
	limit int,
) ([]ItemSummary, bool, error) {
	if s.searchEngine == nil || !s.searchEngine.Ready() {
		return nil, false, nil
	}
	store, ok := s.repo.(SearchStore)
	if !ok {
		return nil, false, nil
	}
	raw, err := s.searchEngine.Search(ctx, search.SearchQuery{
		Q:      query,
		Access: buildSearchAccessFilter(access, libIDs),
		Kinds:  itemKindsToStrings(kinds),
		Limit:  limit,
	})
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, true, nil
	}
	items := summariesToItemSummaries(raw)
	if access.UserID > 0 {
		if err := store.LoadUserStatesForSummaries(ctx, access.UserID, items); err != nil {
			return nil, false, err
		}
		s.overlayWriteThroughList(access.UserID, items)
	}
	return items, true, nil
}

func (s *Service) queryGridViaEngine(
	ctx context.Context,
	access UserAccess,
	filter LongTailFilter,
) ([]ItemSummary, int, bool, error) {
	if s.searchEngine == nil || !s.searchEngine.Ready() {
		return nil, 0, false, nil
	}
	store, ok := s.repo.(SearchStore)
	if !ok {
		return nil, 0, false, nil
	}

	var allowedLibs []int64
	if len(filter.LibraryIDs) > 0 {
		for _, id := range filter.LibraryIDs {
			if access.AllowsLibrary(id) {
				allowedLibs = append(allowedLibs, id)
			}
		}
	} else {
		var err error
		allowedLibs, err = s.collectAllowedLibIDsPG(ctx, access, nil)
		if err != nil {
			return nil, 0, false, err
		}
	}
	if len(allowedLibs) == 0 {
		return nil, 0, true, nil
	}
	allowedLibs = normalizeSortedUniqueIDs(allowedLibs)

	var includeIDs *[]int64
	var excludeIDs []int64

	if filter.Watched != nil && access.UserID > 0 {
		watchedIDs, err := s.loadUserStateIDSet(ctx, store, access.UserID, allowedLibs, userSetWatched)
		if err != nil {
			return nil, 0, false, err
		}
		if *filter.Watched {
			cp := watchedIDs
			includeIDs = &cp
		} else {
			excludeIDs = watchedIDs
		}
	}

	if filter.Favorite != nil && access.UserID > 0 {
		favIDs, err := s.loadUserStateIDSet(ctx, store, access.UserID, allowedLibs, userSetFavorite)
		if err != nil {
			return nil, 0, false, err
		}
		if *filter.Favorite {
			if includeIDs != nil {
				inter := intersectSortedIDs(*includeIDs, favIDs)
				includeIDs = &inter
			} else {
				cp := favIDs
				includeIDs = &cp
			}
		} else if len(excludeIDs) == 0 {
			excludeIDs = favIDs
		} else if len(favIDs) > 0 {
			excludeIDs = unionSortedIDs(excludeIDs, favIDs)
		}
	}

	sortBy := filter.SortBy
	if sortBy == "" {
		sortBy = SortBySortTitle
	}

	raw, total, err := s.searchEngine.QueryGrid(ctx, search.GridQuery{
		Access:         buildSearchAccessFilter(access, allowedLibs),
		LibraryIDs:     allowedLibs,
		Kinds:          itemKindsToStrings(filter.Kinds),
		Genres:         filter.Genres,
		Tags:           filter.Tags,
		EntityID:       filter.EntityID,
		YearMin:        filter.YearMin,
		YearMax:        filter.YearMax,
		Years:          filter.Years,
		NameStartsWith: filter.NameStartsWith,
		Codec:          filter.Codec,
		MinHeight:      filter.MinHeight,
		MaxHeight:      filter.MaxHeight,
		IncludeIDs:     includeIDs,
		ExcludeIDs:     excludeIDs,
		SortBy:         string(sortBy),
		Desc:           filter.Desc,
		Offset:         filter.Offset,
		Limit:          filter.Limit,
	})
	if err != nil {
		return nil, 0, false, err
	}
	if len(raw) == 0 {
		return nil, total, true, nil
	}
	items := summariesToItemSummaries(raw)
	if access.UserID > 0 {
		if err := store.LoadUserStatesForSummaries(ctx, access.UserID, items); err != nil {
			return nil, 0, false, err
		}
		s.overlayWriteThroughList(access.UserID, items)
	}
	return items, total, true, nil
}

func (s *Service) applyWriteThroughWatchedSet(userID int64, base []int64) []int64 {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 {
		return base
	}
	set := make(map[int64]struct{}, len(base)+len(deltas))
	for _, id := range base {
		set[id] = struct{}{}
	}
	for id, d := range deltas {
		if d.progressOnly {
			continue
		}
		if d.state.Watched {
			set[id] = struct{}{}
		} else {
			delete(set, id)
		}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func (s *Service) applyWriteThroughFavoriteSet(userID int64, base []int64) []int64 {
	deltas := s.index.getWriteThroughDeltas(userID)
	if len(deltas) == 0 {
		return base
	}
	set := make(map[int64]struct{}, len(base)+len(deltas))
	for _, id := range base {
		set[id] = struct{}{}
	}
	for id, d := range deltas {
		if d.progressOnly {
			continue
		}
		if d.state.Favorite {
			set[id] = struct{}{}
		} else {
			delete(set, id)
		}
	}
	out := make([]int64, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	return out
}

func (s *Service) loadUserStateIDSet(
	ctx context.Context,
	store SearchStore,
	userID int64,
	sortedLibs []int64,
	kind userSetKind,
) ([]int64, error) {
	if userID <= 0 || len(sortedLibs) == 0 {
		return nil, nil
	}
	loadFresh := func(work context.Context) ([]int64, error) {
		var (
			raw []int64
			err error
		)
		if kind == userSetWatched {
			raw, err = store.FetchUserWatchedItemIDs(work, userID, sortedLibs)
			if err != nil {
				return nil, err
			}
			raw = s.applyWriteThroughWatchedSet(userID, raw)
		} else {
			raw, err = store.FetchUserFavoriteItemIDs(work, userID, sortedLibs)
			if err != nil {
				return nil, err
			}
			raw = s.applyWriteThroughFavoriteSet(userID, raw)
		}
		return normalizeSortedUniqueIDs(raw), nil
	}
	if s.userSetCache == nil || s.userSetFlight == nil {
		return loadFresh(ctx)
	}
	catGen := s.effectiveCatalogGenForLibs(sortedLibs)
	psGen := s.currentPlaystateGen(userID)
	key := userSetCacheKey{
		userID:   userID,
		kind:     kind,
		libsHash: hashLibraryIDs(sortedLibs),
	}
	if cached, hit := s.userSetCache.Get(key, sortedLibs, catGen, psGen); hit {
		return cached, nil
	}
	flightKey := userSetFlightKey{cacheKey: key, catGen: catGen, psGen: psGen}
	ids, err, _ := s.userSetFlight.DoShared(ctx, flightKey, func(work context.Context) ([]int64, error) {
		if cached, hit := s.userSetCache.Get(key, sortedLibs, catGen, psGen); hit {
			return cached, nil
		}
		loaded, err := loadFresh(work)
		if err != nil {
			return nil, err
		}
		if s.effectiveCatalogGenForLibs(sortedLibs) == catGen && s.currentPlaystateGen(userID) == psGen {
			s.userSetCache.Set(key, sortedLibs, catGen, psGen, loaded)
		}
		return loaded, nil
	})
	return ids, err
}

func intersectSortedIDs(a, b []int64) []int64 {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make([]int64, 0, min(len(a), len(b)))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	return out
}

func unionSortedIDs(a, b []int64) []int64 {
	out := make([]int64, 0, len(a)+len(b))
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] < b[j]:
			out = append(out, a[i])
			i++
		case a[i] > b[j]:
			out = append(out, b[j])
			j++
		default:
			out = append(out, a[i])
			i++
			j++
		}
	}
	out = append(out, a[i:]...)
	out = append(out, b[j:]...)
	return out
}

// SearchSyncerConfig tunes the single-node Tantivy dirty-queue flusher and
// periodic search_updated_at safety-net sweep.
type SearchSyncerConfig struct {
	FlushInterval time.Duration
	SweepInterval time.Duration
	BatchSize     int
	Logger        *slog.Logger
}

// SearchSyncerStatus reports local Tantivy sync state and lag for observability.
type SearchSyncerStatus struct {
	SearchAttached          bool
	SearchReady             bool
	SearchRebuilding        bool
	SearchDegraded          bool
	SearchConsecutiveErrors int
	LastSearchError         string
	LastIndexedAt           time.Time
	LastSearchCommitAt      time.Time
	InvalidationAge         time.Duration
	SearchVisibilityLag     time.Duration
}

// SearchSyncer keeps the local single-node Tantivy index synchronized with
// PostgreSQL 17 using:
//  1. Fast path: a bounded, coalescing in-process dirty queue fed by
//     bus.TopicCatalogWakeup and flushed every 250ms.
//  2. Safety net: a startup + 5-minute sweep of catalog_items.search_updated_at
//     with a 10-second overlap window.
//  3. Recovery: full paginated rebuild if the local index is missing/corrupt.
type SearchSyncer struct {
	store         SearchStore
	engine        SearchEngine
	eventBus      bus.Bus
	logger        *slog.Logger
	flushInterval time.Duration
	sweepInterval time.Duration
	batchSize     int

	syncMu sync.Mutex // serializes Tantivy writes / rebuilds

	mu                 sync.Mutex
	pendingUpsert      map[int64]struct{}
	pendingDelete      map[int64]struct{}
	pendingDeleteLibs  map[int64]struct{}
	pendingReindexLibs map[int64]struct{}
	needsFullRebuild   bool
	dirtySince         time.Time
	lastIndexedAt      time.Time
	lastCommitAt       time.Time
	commits            int64
	rebuilding         bool
	degraded           bool
	consecutiveErrs    int
	lastErr            string
	unsubWakeup        func()
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
	wakeCh             chan struct{}
}

// NewSearchSyncer constructs a single-node SearchSyncer.
func NewSearchSyncer(store SearchStore, engine SearchEngine, eventBus bus.Bus, cfg SearchSyncerConfig) *SearchSyncer {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultSearchFlushInterval
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSearchSweepInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultSearchBatchSize
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	sy := &SearchSyncer{
		store:              store,
		engine:             engine,
		eventBus:           eventBus,
		logger:             logger,
		flushInterval:      cfg.FlushInterval,
		sweepInterval:      cfg.SweepInterval,
		batchSize:          cfg.BatchSize,
		pendingUpsert:      make(map[int64]struct{}),
		pendingDelete:      make(map[int64]struct{}),
		pendingDeleteLibs:  make(map[int64]struct{}),
		pendingReindexLibs: make(map[int64]struct{}),
		wakeCh:             make(chan struct{}, 1),
	}
	if ra, ok := engine.(restartAwareSearchEngine); ok {
		ra.SetOnRestart(func() {
			sy.mu.Lock()
			sy.needsFullRebuild = true
			sy.mu.Unlock()
			sy.signalWake()
		})
	}
	return sy
}

// DetachEngine detaches the Tantivy engine (e.g. when goby-search fails to start).
func (sy *SearchSyncer) DetachEngine() {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	sy.engine = nil
	sy.mu.Unlock()
}

// LastSeq returns the monotonic local commit counter (used for metrics).
func (sy *SearchSyncer) LastSeq() int64 {
	if sy == nil {
		return 0
	}
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.commits
}

// Status returns a snapshot of the local search syncer status.
func (sy *SearchSyncer) Status() SearchSyncerStatus {
	if sy == nil {
		return SearchSyncerStatus{}
	}
	sy.mu.Lock()
	eng := sy.engine
	rebuilding := sy.rebuilding
	degraded := sy.degraded
	errs := sy.consecutiveErrs
	lastErr := sy.lastErr
	lastIndexed := sy.lastIndexedAt
	lastCommit := sy.lastCommitAt
	dirtySince := sy.dirtySince
	sy.mu.Unlock()

	var lag time.Duration
	if !dirtySince.IsZero() {
		lag = max(time.Since(dirtySince), 0)
	}
	return SearchSyncerStatus{
		SearchAttached:          eng != nil,
		SearchReady:             eng != nil && eng.Ready(),
		SearchRebuilding:        rebuilding,
		SearchDegraded:          degraded,
		SearchConsecutiveErrors: errs,
		LastSearchError:         lastErr,
		LastIndexedAt:           lastIndexed,
		LastSearchCommitAt:      lastCommit,
		SearchVisibilityLag:     lag,
	}
}

func (sy *SearchSyncer) signalWake() {
	select {
	case sy.wakeCh <- struct{}{}:
	default:
	}
}

// EnqueueItems marks item IDs for incremental Tantivy upsert on the next flush.
func (sy *SearchSyncer) EnqueueItems(itemIDs []int64) {
	if sy == nil || len(itemIDs) == 0 {
		return
	}
	sy.mu.Lock()
	if len(sy.pendingUpsert)+len(itemIDs) > maxCoalescedDirtyItems {
		clear(sy.pendingUpsert)
		clear(sy.pendingDelete)
		sy.needsFullRebuild = true
	} else {
		for _, id := range itemIDs {
			if id > 0 {
				delete(sy.pendingDelete, id)
				sy.pendingUpsert[id] = struct{}{}
			}
		}
	}
	if sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
	sy.mu.Unlock()
	sy.signalWake()
}

// EnqueueDeleteItems marks item IDs for Tantivy deletion on the next flush.
func (sy *SearchSyncer) EnqueueDeleteItems(itemIDs []int64) {
	if sy == nil || len(itemIDs) == 0 {
		return
	}
	sy.mu.Lock()
	for _, id := range itemIDs {
		if id > 0 {
			delete(sy.pendingUpsert, id)
			sy.pendingDelete[id] = struct{}{}
		}
	}
	if sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
	sy.mu.Unlock()
	sy.signalWake()
}

// EnqueueDeleteLibrary marks a library for full eviction from Tantivy.
func (sy *SearchSyncer) EnqueueDeleteLibrary(libraryID int64) {
	if sy == nil || libraryID <= 0 {
		return
	}
	sy.mu.Lock()
	delete(sy.pendingReindexLibs, libraryID)
	sy.pendingDeleteLibs[libraryID] = struct{}{}
	if sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
	sy.mu.Unlock()
	sy.signalWake()
}

// EnqueueReindexLibrary marks a library for full Tantivy re-streaming.
func (sy *SearchSyncer) EnqueueReindexLibrary(libraryID int64) {
	if sy == nil || libraryID <= 0 {
		return
	}
	sy.mu.Lock()
	sy.pendingReindexLibs[libraryID] = struct{}{}
	if sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
	sy.mu.Unlock()
	sy.signalWake()
}

func (sy *SearchSyncer) handleCatalogWakeup(ev bus.Event) {
	var payload struct {
		LibraryID      int64   `json:"library_id"`
		Deleted        bool    `json:"deleted"`
		Reindexed      bool    `json:"reindexed"`
		ItemID         int64   `json:"item_id"`
		ItemIDs        []int64 `json:"item_ids"`
		DeletedItemIDs []int64 `json:"deleted_item_ids"`
		AssetOnly      bool    `json:"asset_only"`
	}
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &payload)
	}
	if payload.AssetOnly {
		return
	}
	if payload.Deleted && payload.LibraryID > 0 {
		sy.EnqueueDeleteLibrary(payload.LibraryID)
		return
	}
	if len(payload.DeletedItemIDs) > 0 {
		sy.EnqueueDeleteItems(payload.DeletedItemIDs)
	}
	var upserts []int64
	if payload.ItemID > 0 {
		upserts = append(upserts, payload.ItemID)
	}
	upserts = append(upserts, payload.ItemIDs...)
	if len(upserts) > 0 {
		sy.EnqueueItems(upserts)
		return
	}
	if payload.Reindexed && payload.LibraryID > 0 {
		sy.EnqueueReindexLibrary(payload.LibraryID)
		return
	}
	if payload.LibraryID > 0 {
		// Library-wide scan/mutation without explicit item list -> trigger a
		// timestamp sweep on the next flush tick.
		sy.signalWake()
	}
}

// Start launches the in-process coalescing flusher and 5-minute safety-net sweep.
func (sy *SearchSyncer) Start(ctx context.Context) {
	if sy == nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	sy.mu.Lock()
	sy.cancel = cancel
	if sy.eventBus != nil {
		sy.unsubWakeup = sy.eventBus.Subscribe(bus.TopicCatalogWakeup, func(_ context.Context, ev bus.Event) {
			sy.handleCatalogWakeup(ev)
		})
	}
	sy.mu.Unlock()

	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()
		// Initial startup catch-up or cold rebuild.
		_ = sy.CatchUp(runCtx)

		flushTicker := time.NewTicker(sy.flushInterval)
		defer flushTicker.Stop()
		sweepTicker := time.NewTicker(sy.sweepInterval)
		defer sweepTicker.Stop()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-flushTicker.C:
				if sy.hasPendingWork() {
					_ = sy.FlushDirty(runCtx)
				}
			case <-sy.wakeCh:
				// Coalesce bursts briefly via the flushTicker, or flush after one interval.
			case <-sweepTicker.C:
				_ = sy.SweepUpdated(runCtx)
			}
		}
	}()
}

// Close stops background indexing loops cleanly.
func (sy *SearchSyncer) Close() {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	cancel := sy.cancel
	unsub := sy.unsubWakeup
	sy.cancel = nil
	sy.unsubWakeup = nil
	sy.mu.Unlock()

	if unsub != nil {
		unsub()
	}
	if cancel != nil {
		cancel()
	}
	sy.wg.Wait()
}

func (sy *SearchSyncer) hasPendingWork() bool {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.needsFullRebuild ||
		len(sy.pendingUpsert) > 0 ||
		len(sy.pendingDelete) > 0 ||
		len(sy.pendingDeleteLibs) > 0 ||
		len(sy.pendingReindexLibs) > 0
}

func (sy *SearchSyncer) getEngine() SearchEngine {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.engine
}

func (sy *SearchSyncer) loadPersistedTimestamp(eng SearchEngine) (time.Time, bool) {
	if eng == nil || strings.TrimSpace(eng.IndexDir()) == "" {
		return time.Time{}, false
	}
	raw, err := os.ReadFile(filepath.Join(eng.IndexDir(), searchTimestampFileName))
	if err != nil {
		return time.Time{}, false
	}
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil || ts.IsZero() {
		return time.Time{}, false
	}
	return ts.UTC(), true
}

func (sy *SearchSyncer) persistTimestamp(eng SearchEngine, ts time.Time) {
	if eng == nil || strings.TrimSpace(eng.IndexDir()) == "" || ts.IsZero() {
		return
	}
	path := filepath.Join(eng.IndexDir(), searchTimestampFileName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(ts.UTC().Format(time.RFC3339Nano)+"\n"), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (sy *SearchSyncer) recordError(err error) {
	sy.mu.Lock()
	sy.consecutiveErrs++
	sy.degraded = true
	sy.lastErr = err.Error()
	sy.mu.Unlock()
}

func (sy *SearchSyncer) recordCommit(ts time.Time) {
	sy.mu.Lock()
	sy.consecutiveErrs = 0
	sy.degraded = false
	sy.lastErr = ""
	sy.commits++
	sy.lastCommitAt = time.Now().UTC()
	if !ts.IsZero() && ts.After(sy.lastIndexedAt) {
		sy.lastIndexedAt = ts.UTC()
	}
	if !sy.needsFullRebuild && len(sy.pendingUpsert) == 0 && len(sy.pendingDelete) == 0 && len(sy.pendingDeleteLibs) == 0 && len(sy.pendingReindexLibs) == 0 {
		sy.dirtySince = time.Time{}
	}
	sy.mu.Unlock()
}

// CatchUp initializes the local Tantivy index (running FullRebuild when the
// persisted sync timestamp is missing or the index is empty/corrupt) and sweeps
// any catalog_items changed since last_indexed_at - 10s.
func (sy *SearchSyncer) CatchUp(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.mu.Lock()
	lastTS := sy.lastIndexedAt
	needsRebuild := sy.needsFullRebuild
	sy.mu.Unlock()

	if lastTS.IsZero() {
		if persisted, ok := sy.loadPersistedTimestamp(eng); ok {
			lastTS = persisted
			sy.mu.Lock()
			sy.lastIndexedAt = persisted
			sy.mu.Unlock()
		} else {
			needsRebuild = true
		}
	}

	if !needsRebuild {
		if _, err := eng.Stats(ctx); err != nil {
			needsRebuild = true
		}
	}

	if needsRebuild {
		return sy.FullRebuild(ctx)
	}
	if err := sy.FlushDirty(ctx); err != nil {
		return err
	}
	if err := sy.SweepUpdated(ctx); err != nil {
		return err
	}
	eng.SetReady(true)
	return nil
}

// FlushDirty drains the coalesced in-process dirty queue into local Tantivy.
func (sy *SearchSyncer) FlushDirty(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.mu.Lock()
	if sy.needsFullRebuild {
		sy.mu.Unlock()
		return sy.FullRebuild(ctx)
	}
	upserts := mapKeysInt64(sy.pendingUpsert)
	deletes := mapKeysInt64(sy.pendingDelete)
	delLibs := mapKeysInt64(sy.pendingDeleteLibs)
	reindexLibs := mapKeysInt64(sy.pendingReindexLibs)
	clear(sy.pendingUpsert)
	clear(sy.pendingDelete)
	clear(sy.pendingDeleteLibs)
	clear(sy.pendingReindexLibs)
	sy.mu.Unlock()

	if len(upserts) == 0 && len(deletes) == 0 && len(delLibs) == 0 && len(reindexLibs) == 0 {
		return nil
	}

	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	var dirty bool
	for _, libID := range delLibs {
		if err := eng.DeleteLibrary(ctx, libID, false); err != nil {
			sy.recordError(err)
			return err
		}
		dirty = true
	}
	for _, libID := range reindexLibs {
		if err := sy.reindexLibraryLocked(ctx, eng, libID); err != nil {
			sy.recordError(err)
			return err
		}
		dirty = true
	}
	if len(deletes) > 0 {
		if err := eng.DeleteItems(ctx, deletes, false); err != nil {
			sy.recordError(err)
			return err
		}
		dirty = true
	}
	if len(upserts) > 0 {
		for start := 0; start < len(upserts); start += sy.batchSize {
			end := min(start+sy.batchSize, len(upserts))
			docs, missing, err := sy.store.FetchSearchDocsByItemIDs(ctx, upserts[start:end])
			if err != nil {
				sy.recordError(err)
				return err
			}
			if len(docs) > 0 {
				if err := eng.UpsertBatch(ctx, docs, false); err != nil {
					sy.recordError(err)
					return err
				}
				dirty = true
			}
			if len(missing) > 0 {
				if err := eng.DeleteItems(ctx, missing, false); err != nil {
					sy.recordError(err)
					return err
				}
				dirty = true
			}
		}
	}
	if dirty {
		if err := eng.Commit(ctx); err != nil {
			sy.recordError(err)
			return err
		}
		eng.SetReady(true)
		now := time.Now().UTC()
		sy.persistTimestamp(eng, now)
		sy.recordCommit(now)
	}
	return nil
}

// SweepUpdated indexes any catalog_items whose search_updated_at >= last_indexed_at - 10s.
func (sy *SearchSyncer) SweepUpdated(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	sy.mu.Lock()
	since := sy.lastIndexedAt
	sy.mu.Unlock()
	if since.IsZero() {
		return sy.fullRebuildLocked(ctx, eng)
	}
	since = since.Add(-searchSweepOverlap)

	upsertIDs, deleteIDs, serverNow, err := sy.store.FetchSearchItemIDsUpdatedSince(ctx, since, 0)
	if err != nil {
		sy.recordError(err)
		return err
	}

	dirty := false
	if len(deleteIDs) > 0 {
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			sy.recordError(err)
			return err
		}
		dirty = true
	}
	for start := 0; start < len(upsertIDs); start += sy.batchSize {
		end := min(start+sy.batchSize, len(upsertIDs))
		docs, missing, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs[start:end])
		if err != nil {
			sy.recordError(err)
			return err
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				sy.recordError(err)
				return err
			}
			dirty = true
		}
		if len(missing) > 0 {
			if err := eng.DeleteItems(ctx, missing, false); err != nil {
				sy.recordError(err)
				return err
			}
			dirty = true
		}
	}
	if dirty {
		if err := eng.Commit(ctx); err != nil {
			sy.recordError(err)
			return err
		}
	}
	eng.SetReady(true)
	sy.persistTimestamp(eng, serverNow)
	sy.recordCommit(serverNow)
	return nil
}

// FullRebuild resets the local Tantivy index and re-streams all active libraries
// from PostgreSQL 17 using keyset pagination.
func (sy *SearchSyncer) FullRebuild(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()
	return sy.fullRebuildLocked(ctx, eng)
}

func (sy *SearchSyncer) fullRebuildLocked(ctx context.Context, eng SearchEngine) error {
	sy.mu.Lock()
	sy.rebuilding = true
	sy.needsFullRebuild = false
	clear(sy.pendingUpsert)
	clear(sy.pendingDelete)
	clear(sy.pendingDeleteLibs)
	clear(sy.pendingReindexLibs)
	sy.mu.Unlock()
	defer func() {
		sy.mu.Lock()
		sy.rebuilding = false
		sy.mu.Unlock()
	}()

	rebuildStart := time.Now().UTC()
	if err := eng.Reset(ctx); err != nil {
		sy.recordError(err)
		return err
	}
	libIDs, err := sy.store.ListActiveSearchLibraryIDs(ctx)
	if err != nil {
		sy.recordError(err)
		return err
	}
	for _, libID := range libIDs {
		if err := sy.streamLibraryLocked(ctx, eng, libID); err != nil {
			sy.recordError(err)
			return err
		}
	}
	if err := eng.Commit(ctx); err != nil {
		sy.recordError(err)
		return err
	}
	eng.SetReady(true)
	sy.persistTimestamp(eng, rebuildStart)
	sy.recordCommit(rebuildStart)
	return nil
}

func (sy *SearchSyncer) reindexLibraryLocked(ctx context.Context, eng SearchEngine, libraryID int64) error {
	if err := eng.DeleteLibrary(ctx, libraryID, false); err != nil {
		return err
	}
	return sy.streamLibraryLocked(ctx, eng, libraryID)
}

func (sy *SearchSyncer) streamLibraryLocked(ctx context.Context, eng SearchEngine, libraryID int64) error {
	var afterID int64
	for {
		docs, maxID, err := sy.store.FetchSearchDocsPage(ctx, libraryID, afterID, sy.batchSize)
		if err != nil {
			return err
		}
		if len(docs) == 0 {
			break
		}
		if err := eng.UpsertBatch(ctx, docs, false); err != nil {
			return err
		}
		if maxID <= afterID || len(docs) < sy.batchSize {
			break
		}
		afterID = maxID
	}
	return nil
}

func mapKeysInt64(m map[int64]struct{}) []int64 {
	if len(m) == 0 {
		return nil
	}
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}
