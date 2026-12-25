package catalog

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/moooyo/goby/internal/platform/search"
)

const (
	defaultSearchFlushInterval = 250 * time.Millisecond
	defaultSearchWakeDebounce  = 25 * time.Millisecond
	defaultSearchBatchSize     = 1000
	defaultSearchSweepPageSize = 2000
	defaultSearchSweepInterval = 5 * time.Minute
	searchSweepOverlap         = 10 * time.Second
	maxCoalescedDirtyItems = 65536
	maxDeltaIndexedEntries = 200000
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
	Upserted         int
	MarkedMissing    int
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

// SearchEngine is the protocol-neutral pure full-text / CJK / prefix matcher
// boundary backed by the stateless node-local in-RAM Tantivy subprocess.
type SearchEngine interface {
	Ready() bool
	SetReady(ready bool)
	Stats(ctx context.Context) (search.Stats, error)
	Reset(ctx context.Context) error
	UpsertBatch(ctx context.Context, docs []search.Document, commit bool) error
	DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error
	DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error
	Commit(ctx context.Context) error
	Search(ctx context.Context, q search.SearchQuery) ([]int64, error)
}

type restartAwareSearchEngine interface {
	SetOnRestart(fn func())
}

type bulkInsertSearchEngine interface {
	InsertBatch(ctx context.Context, docs []search.Document, commit bool) error
}

type watermarkSearchEngine interface {
	SetWatermark(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error
}

type warmRestartSearchEngine interface {
	PersistedWatermark() (lastIndexedAtMS int64, ready bool)
}

// searchClockStore is an optional SearchStore extension returning PostgreSQL's
// current server timestamp so incremental search_updated_at sweeps stay in
// PostgreSQL's clock domain.
type searchClockStore interface {
	SearchServerNow(ctx context.Context) (time.Time, error)
}

// searchSweepCursor identifies the keyset position (search_updated_at, id)
// when paginating catalog_items updated since a watermark.
type searchSweepCursor struct {
	UpdatedAt time.Time
	ItemID    int64
}

// searchSweepRow pairs a catalog item's ID, search_updated_at timestamp, and
// soft-deleted flag so SearchSyncer can skip items already indexed via EnqueueDelta.
type searchSweepRow struct {
	ItemID    int64
	UpdatedAt time.Time
	Deleted   bool
}

// timestampedSearchDocStore extends SearchStore by returning each fetched
// document's search_updated_at timestamp in the same query.
type timestampedSearchDocStore interface {
	FetchSearchDocsWithTimestampsByItemIDs(
		ctx context.Context,
		itemIDs []int64,
	) (docs []search.Document, updatedAt map[int64]time.Time, missingIDs []int64, err error)
}

// timestampedSearchSweepStore extends SearchStore by returning per-row
// search_updated_at timestamps during keyset pagination.
type timestampedSearchSweepStore interface {
	FetchSearchItemRowsUpdatedPage(
		ctx context.Context,
		afterUpdatedAt time.Time,
		afterItemID int64,
		limit int,
	) (rows []searchSweepRow, nextCursor searchSweepCursor, serverNow time.Time, err error)
}

type deltaIndexedEntry struct {
	updatedAt time.Time
	deleted   bool
}

// pagedSearchSweepStore is an optional SearchStore extension that keyset-paginates
// updated catalog items by (search_updated_at, id) so large bulk scans never
// materialize unbounded ID slices in a single query.
type pagedSearchSweepStore interface {
	FetchSearchItemIDsUpdatedPage(
		ctx context.Context,
		afterUpdatedAt time.Time,
		afterItemID int64,
		limit int,
	) (upsertIDs []int64, deleteIDs []int64, nextCursor searchSweepCursor, rowCount int, serverNow time.Time, err error)
}

// SearchStore extends Repository with timestamp-based sweep queries,
// keyset cold-build streaming, and ranked PK hydration for search hits.
type SearchStore interface {
	FetchSearchItemIDsUpdatedSince(ctx context.Context, since time.Time, limit int) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error)
	FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) (docs []search.Document, missingIDs []int64, err error)
	FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) (docs []search.Document, maxItemID int64, err error)
	ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error)
	LoadItemSummariesByIDs(ctx context.Context, access UserAccess, itemIDs []int64) ([]ItemSummary, error)
}

// SetSearchEngine attaches the local Tantivy SearchEngine to Service.
func (s *Service) SetSearchEngine(engine SearchEngine) {
	if s != nil {
		s.searchEngine = engine
	}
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
	itemIDs, err := s.searchEngine.Search(ctx, search.SearchQuery{
		Q:      query,
		Access: buildSearchAccessFilter(access, libIDs),
		Kinds:  itemKindsToStrings(kinds),
		Limit:  limit,
	})
	if err != nil {
		return nil, false, err
	}
	if len(itemIDs) == 0 {
		return nil, true, nil
	}
	items, err := store.LoadItemSummariesByIDs(ctx, access, itemIDs)
	if err != nil {
		return nil, false, err
	}
	s.overlayWriteThroughList(access.UserID, items)
	return items, true, nil
}

// SearchSyncerConfig tunes the Tantivy incremental sweeper.
type SearchSyncerConfig struct {
	FlushInterval time.Duration
	SweepInterval time.Duration
	BatchSize     int
	SweepPageSize int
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

// SearchSyncer keeps the node-local Tantivy index synchronized with PostgreSQL 17:
//  1. Warm startup / restart: when the disk-backed mmap index already reports
//     ready with a persisted watermark, search serves immediately with zero
//     downtime and runs a bounded incremental catch-up sweep from watermark - 10s.
//  2. Cold boot / empty or corrupt index: FullRebuild streams all active
//     libraries from PostgreSQL via keyset pagination using non-deleting
//     InsertBatch and persists the pre-rebuild high-water mark atomically.
//  3. Steady state: EnqueueDelta wakes a coalesced, keyset-paginated incremental
//     sweep of catalog_items.search_updated_at (with a 10s overlap window) plus
//     O(1) eviction for hard-deleted items/libraries, backed by a 5-minute
//     safety-net sweep.
type SearchSyncer struct {
	store         SearchStore
	engine        SearchEngine
	logger        *slog.Logger
	flushInterval time.Duration
	sweepInterval time.Duration
	batchSize     int
	sweepPageSize int

	syncMu       sync.Mutex                 // serializes search engine writes / rebuilds
	deltaIndexed map[int64]deltaIndexedEntry // guarded by syncMu: items already committed via delta sync

	mu                sync.Mutex
	bootstrapped      bool
	needsFullRebuild  bool
	needsSweep        bool
	pendingUpsertIDs  map[int64]struct{}
	pendingDeleteIDs  map[int64]struct{}
	pendingDeleteLibs map[int64]struct{}
	dirtySince        time.Time
	lastIndexedAt     time.Time
	lastCommitAt      time.Time
	commits           int64
	rebuilding        bool
	degraded          bool
	consecutiveErrs   int
	lastErr           string
	cancel            context.CancelFunc
	wg                sync.WaitGroup
	wakeCh            chan struct{}
}

// NewSearchSyncer constructs a single-node SearchSyncer.
func NewSearchSyncer(store SearchStore, engine SearchEngine, cfg SearchSyncerConfig) *SearchSyncer {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = defaultSearchFlushInterval
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSearchSweepInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultSearchBatchSize
	}
	if cfg.SweepPageSize <= 0 {
		cfg.SweepPageSize = defaultSearchSweepPageSize
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	sy := &SearchSyncer{
		store:             store,
		engine:            engine,
		logger:            logger,
		flushInterval:     cfg.FlushInterval,
		sweepInterval:     cfg.SweepInterval,
		batchSize:         cfg.BatchSize,
		sweepPageSize:     cfg.SweepPageSize,
		pendingUpsertIDs:  make(map[int64]struct{}),
		pendingDeleteIDs:  make(map[int64]struct{}),
		pendingDeleteLibs: make(map[int64]struct{}),
		deltaIndexed:      make(map[int64]deltaIndexedEntry),
		wakeCh:            make(chan struct{}, 1),
	}
	if ra, ok := engine.(restartAwareSearchEngine); ok {
		ra.SetOnRestart(func() {
			if wr, ok := engine.(warmRestartSearchEngine); ok {
				if wmMS, ready := wr.PersistedWatermark(); ready && wmMS > 0 {
					engine.SetReady(true)
					sy.mu.Lock()
					sy.bootstrapped = true
					sy.needsFullRebuild = false
					sy.needsSweep = true
					sy.lastIndexedAt = time.UnixMilli(wmMS).UTC()
					if sy.dirtySince.IsZero() {
						sy.dirtySince = time.Now()
					}
					sy.mu.Unlock()
					sy.signalWake()
					return
				}
			}
			engine.SetReady(false)
			sy.mu.Lock()
			sy.bootstrapped = true
			sy.needsFullRebuild = true
			sy.lastIndexedAt = time.Time{}
			if sy.dirtySince.IsZero() {
				sy.dirtySince = time.Now()
			}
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

// EnqueueDelta notifies the syncer of a committed catalog mutation.
// Explicit ItemIDs are queued for direct PK fetch via FetchSearchDocsByItemIDs
// (avoiding search_updated_at sweeps on the hot write path); library-wide
// deltas without item IDs trigger a bounded catch-up sweep, and hard-deleted
// libraries/items are evicted directly.
func (sy *SearchSyncer) EnqueueDelta(delta CatalogDelta) {
	if sy == nil || delta.AssetOnly {
		return
	}
	sy.mu.Lock()
	changed := false
	if delta.Deleted && delta.LibraryID > 0 {
		sy.pendingDeleteLibs[delta.LibraryID] = struct{}{}
		changed = true
	} else {
		if len(delta.DeletedItemIDs) > 0 {
			if len(sy.pendingDeleteIDs)+len(delta.DeletedItemIDs) > maxCoalescedDirtyItems {
				clear(sy.pendingDeleteIDs)
				sy.needsFullRebuild = true
			} else {
				for _, id := range delta.DeletedItemIDs {
					if id > 0 {
						delete(sy.pendingUpsertIDs, id)
						sy.pendingDeleteIDs[id] = struct{}{}
					}
				}
			}
			changed = true
		}
		if delta.Reindexed && delta.LibraryID > 0 {
			sy.needsFullRebuild = true
			changed = true
		} else if len(delta.ItemIDs) > 0 {
			if len(sy.pendingUpsertIDs)+len(delta.ItemIDs) > maxCoalescedDirtyItems {
				clear(sy.pendingUpsertIDs)
				sy.needsSweep = true
			} else {
				for _, id := range delta.ItemIDs {
					if id > 0 {
						delete(sy.pendingDeleteIDs, id)
						sy.pendingUpsertIDs[id] = struct{}{}
					}
				}
			}
			changed = true
		} else if delta.LibraryID > 0 {
			sy.needsSweep = true
			changed = true
		}
	}
	if changed && sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
	sy.mu.Unlock()
	if changed {
		sy.signalWake()
	}
}

func (sy *SearchSyncer) wakeDebounce() time.Duration {
	d := min(defaultSearchWakeDebounce, sy.flushInterval/4)
	if d <= 0 {
		return time.Millisecond
	}
	return d
}

// Start launches the startup FullRebuild, event-driven coalesced sync loop,
// and 5-minute safety-net sweep.
func (sy *SearchSyncer) Start(ctx context.Context) {
	if sy == nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	sy.mu.Lock()
	sy.cancel = cancel
	sy.mu.Unlock()

	sy.wg.Add(1)
	go func() {
		defer sy.wg.Done()
		_ = sy.Sync(runCtx)

		flushTicker := time.NewTicker(sy.flushInterval)
		defer flushTicker.Stop()
		sweepTicker := time.NewTicker(sy.sweepInterval)
		defer sweepTicker.Stop()

		debounce := sy.wakeDebounce()
		var (
			wakeTimer      *time.Timer
			wakeTimerC     <-chan time.Time
			lastSyncFailed bool
		)
		stopWakeTimer := func() {
			if wakeTimer != nil {
				if !wakeTimer.Stop() {
					select {
					case <-wakeTimer.C:
					default:
					}
				}
				wakeTimer = nil
				wakeTimerC = nil
			}
		}
		defer stopWakeTimer()

		runSync := func() {
			stopWakeTimer()
			if !sy.hasPendingWork() {
				lastSyncFailed = false
				return
			}
			lastSyncFailed = sy.Sync(runCtx) != nil
		}

		for {
			select {
			case <-runCtx.Done():
				return
			case <-flushTicker.C:
				runSync()
			case <-wakeTimerC:
				wakeTimer = nil
				wakeTimerC = nil
				runSync()
			case <-sy.wakeCh:
				if lastSyncFailed || !sy.hasPendingWork() {
					continue
				}
				if sy.needsRebuildNow() {
					runSync()
					continue
				}
				if wakeTimer == nil {
					wakeTimer = time.NewTimer(debounce)
					wakeTimerC = wakeTimer.C
				}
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
	sy.cancel = nil
	sy.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	sy.wg.Wait()
}

func (sy *SearchSyncer) hasPendingWork() bool {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return !sy.bootstrapped ||
		sy.needsFullRebuild ||
		sy.needsSweep ||
		len(sy.pendingUpsertIDs) > 0 ||
		len(sy.pendingDeleteIDs) > 0 ||
		len(sy.pendingDeleteLibs) > 0
}

func (sy *SearchSyncer) needsRebuildNow() bool {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.needsFullRebuild
}

func (sy *SearchSyncer) getEngine() SearchEngine {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.engine
}

func (sy *SearchSyncer) serverNow(ctx context.Context) (time.Time, error) {
	if clk, ok := sy.store.(searchClockStore); ok {
		ts, err := clk.SearchServerNow(ctx)
		if err != nil {
			return time.Time{}, err
		}
		if !ts.IsZero() {
			return ts.UTC(), nil
		}
	}
	return time.Now().UTC(), nil
}

func (sy *SearchSyncer) recordError(err error) {
	sy.mu.Lock()
	sy.consecutiveErrs++
	sy.degraded = true
	sy.lastErr = err.Error()
	sy.mu.Unlock()
}

func (sy *SearchSyncer) recordSynced(ts time.Time, committed bool) {
	sy.mu.Lock()
	sy.consecutiveErrs = 0
	sy.degraded = false
	sy.lastErr = ""
	if committed {
		sy.commits++
		sy.lastCommitAt = time.Now().UTC()
	}
	if !ts.IsZero() && ts.After(sy.lastIndexedAt) {
		sy.lastIndexedAt = ts.UTC()
	}
	if !sy.needsFullRebuild && !sy.needsSweep &&
		len(sy.pendingUpsertIDs) == 0 && len(sy.pendingDeleteIDs) == 0 && len(sy.pendingDeleteLibs) == 0 {
		sy.dirtySince = time.Time{}
	}
	sy.mu.Unlock()
}

func (sy *SearchSyncer) advancePageProgress(ts time.Time, committed bool) {
	sy.mu.Lock()
	if committed {
		sy.commits++
		sy.lastCommitAt = time.Now().UTC()
	}
	if !ts.IsZero() && ts.After(sy.lastIndexedAt) {
		sy.lastIndexedAt = ts.UTC()
	}
	sy.mu.Unlock()
}

func insertBatchToEngine(ctx context.Context, eng SearchEngine, docs []search.Document, commit bool) error {
	if bi, ok := eng.(bulkInsertSearchEngine); ok {
		return bi.InsertBatch(ctx, docs, commit)
	}
	return eng.UpsertBatch(ctx, docs, commit)
}

func persistWatermarkToEngine(ctx context.Context, eng SearchEngine, ts time.Time, ready bool, commit bool) error {
	if wm, ok := eng.(watermarkSearchEngine); ok {
		var ms int64
		if !ts.IsZero() {
			ms = ts.UTC().UnixMilli()
		}
		return wm.SetWatermark(ctx, ms, ready, commit)
	}
	if commit {
		if err := eng.Commit(ctx); err != nil {
			return err
		}
	}
	eng.SetReady(ready)
	return nil
}

// bootstrapLocked inspects goby-search's persisted watermark once on startup.
// If the disk-backed mmap index is already ready with last_indexed_at_ms > 0,
// we keep search serving live traffic with zero downtime and immediately run an
// incremental catch-up sweep instead of wiping and rebuilding from scratch.
func (sy *SearchSyncer) bootstrapLocked(ctx context.Context, eng SearchEngine) error {
	sy.mu.Lock()
	if sy.bootstrapped || sy.needsFullRebuild || !sy.lastIndexedAt.IsZero() {
		sy.bootstrapped = true
		sy.mu.Unlock()
		return nil
	}
	sy.mu.Unlock()

	st, err := eng.Stats(ctx)
	if err != nil {
		sy.recordError(err)
		return err
	}

	sy.mu.Lock()
	defer sy.mu.Unlock()
	sy.bootstrapped = true
	if sy.needsFullRebuild {
		return nil
	}
	if st.Ready && st.LastIndexedAtMS > 0 {
		sy.lastIndexedAt = time.UnixMilli(st.LastIndexedAtMS).UTC()
		sy.needsSweep = true
		eng.SetReady(true)
		return nil
	}
	sy.needsFullRebuild = true
	return nil
}

// Sync applies startup bootstrap, pending full rebuild, hard-delete evictions,
// or bounded incremental search_updated_at sweeps into the local Tantivy index.
func (sy *SearchSyncer) Sync(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	if err := sy.bootstrapLocked(ctx, eng); err != nil {
		return err
	}

	sy.mu.Lock()
	if sy.needsFullRebuild || sy.lastIndexedAt.IsZero() {
		sy.mu.Unlock()
		return sy.fullRebuildLocked(ctx, eng)
	}
	delLibs := mapKeysInt64(sy.pendingDeleteLibs)
	delIDs := mapKeysInt64(sy.pendingDeleteIDs)
	upsertIDs := mapKeysInt64(sy.pendingUpsertIDs)
	needSweep := sy.needsSweep
	lastWatermark := sy.lastIndexedAt
	since := sy.lastIndexedAt.Add(-searchSweepOverlap)
	clear(sy.pendingDeleteLibs)
	clear(sy.pendingDeleteIDs)
	clear(sy.pendingUpsertIDs)
	sy.needsSweep = false
	sy.mu.Unlock()

	if len(delLibs) == 0 && len(delIDs) == 0 && len(upsertIDs) == 0 && !needSweep {
		return nil
	}

	failSync := func(err error, promoteFullRebuild bool, requeueUpserts []int64, retainSweep bool) error {
		sy.mu.Lock()
		if promoteFullRebuild {
			// Avoid requeue bookkeeping by promoting uncommitted hard deletes to FullRebuild.
			sy.needsFullRebuild = true
		} else {
			if retainSweep {
				sy.needsSweep = true
			}
			if len(requeueUpserts) > 0 {
				if len(sy.pendingUpsertIDs)+len(requeueUpserts) > maxCoalescedDirtyItems {
					clear(sy.pendingUpsertIDs)
					sy.needsSweep = true
				} else {
					for _, id := range requeueUpserts {
						sy.pendingUpsertIDs[id] = struct{}{}
					}
				}
			}
		}
		if sy.dirtySince.IsZero() {
			sy.dirtySince = time.Now()
		}
		sy.mu.Unlock()
		sy.recordError(err)
		return err
	}

	hadHardDeletes := len(delLibs) > 0 || len(delIDs) > 0
	preDirty := false
	for _, libID := range delLibs {
		if err := eng.DeleteLibrary(ctx, libID, false); err != nil {
			return failSync(err, true, nil, false)
		}
		preDirty = true
	}
	if len(delIDs) > 0 {
		if err := eng.DeleteItems(ctx, delIDs, false); err != nil {
			return failSync(err, true, nil, false)
		}
		preDirty = true
	}
	var pendingDeltaStamps map[int64]deltaIndexedEntry
	if len(upsertIDs) > 0 {
		var (
			upsertDirty bool
			err         error
		)
		upsertDirty, pendingDeltaStamps, err = sy.applySweepItemsWithTimestamps(ctx, eng, upsertIDs, nil)
		if err != nil {
			return failSync(err, hadHardDeletes, upsertIDs, needSweep)
		}
		if upsertDirty {
			preDirty = true
		}
	}

	if needSweep {
		finalCommitted, syncedAt, preDirtyCommitted, err := sy.sweepSinceLocked(ctx, eng, since, preDirty, pendingDeltaStamps)
		if err != nil {
			if preDirtyCommitted {
				if len(delLibs) > 0 {
					clear(sy.deltaIndexed)
				}
				sy.recordDeltaStampsLocked(pendingDeltaStamps)
			}
			return failSync(err, hadHardDeletes && !preDirtyCommitted, nil, true)
		}
		if len(delLibs) > 0 {
			clear(sy.deltaIndexed)
		}
		sy.recordDeltaStampsLocked(pendingDeltaStamps)
		sy.pruneDeltaIndexedLocked(syncedAt)
		sy.recordSynced(syncedAt, finalCommitted)
		return nil
	}

	if preDirty {
		if err := persistWatermarkToEngine(ctx, eng, lastWatermark, true, true); err != nil {
			return failSync(err, hadHardDeletes, upsertIDs, false)
		}
		if len(delLibs) > 0 {
			clear(sy.deltaIndexed)
		}
		for _, id := range delIDs {
			delete(sy.deltaIndexed, id)
		}
		sy.recordDeltaStampsLocked(pendingDeltaStamps)
	}
	eng.SetReady(true)
	sy.recordSynced(lastWatermark, preDirty)
	return nil
}

func (sy *SearchSyncer) recordDeltaStampsLocked(stamps map[int64]deltaIndexedEntry) {
	if len(stamps) == 0 {
		return
	}
	if sy.deltaIndexed == nil {
		sy.deltaIndexed = make(map[int64]deltaIndexedEntry, min(len(stamps), maxDeltaIndexedEntries))
	}
	for id, entry := range stamps {
		if existing, ok := sy.deltaIndexed[id]; ok {
			if !entry.updatedAt.Before(existing.updatedAt) {
				sy.deltaIndexed[id] = entry
			}
			continue
		}
		if len(sy.deltaIndexed) >= maxDeltaIndexedEntries {
			continue
		}
		sy.deltaIndexed[id] = entry
	}
}

func (sy *SearchSyncer) pruneDeltaIndexedLocked(watermark time.Time) {
	if len(sy.deltaIndexed) == 0 || watermark.IsZero() {
		return
	}
	cutoff := watermark.Add(-searchSweepOverlap)
	for id, entry := range sy.deltaIndexed {
		if !entry.updatedAt.After(cutoff) {
			delete(sy.deltaIndexed, id)
		}
	}
}

// SweepUpdated indexes any catalog_items whose search_updated_at >= last_indexed_at - 10s.
func (sy *SearchSyncer) SweepUpdated(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	if err := sy.bootstrapLocked(ctx, eng); err != nil {
		return err
	}

	sy.mu.Lock()
	if sy.needsFullRebuild || sy.lastIndexedAt.IsZero() {
		sy.mu.Unlock()
		return sy.fullRebuildLocked(ctx, eng)
	}
	since := sy.lastIndexedAt.Add(-searchSweepOverlap)
	sy.needsSweep = false
	sy.mu.Unlock()

	finalCommitted, serverNow, _, err := sy.sweepSinceLocked(ctx, eng, since, false, nil)
	if err != nil {
		sy.mu.Lock()
		sy.needsSweep = true
		if sy.dirtySince.IsZero() {
			sy.dirtySince = time.Now()
		}
		sy.mu.Unlock()
		sy.recordError(err)
		return err
	}
	sy.pruneDeltaIndexedLocked(serverNow)
	sy.recordSynced(serverNow, finalCommitted)
	return nil
}

func (sy *SearchSyncer) applySweepItemsWithTimestamps(
	ctx context.Context,
	eng SearchEngine,
	upsertIDs []int64,
	deleteIDs []int64,
) (bool, map[int64]deltaIndexedEntry, error) {
	tsStore, hasTS := sy.store.(timestampedSearchDocStore)
	if !hasTS {
		dirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
		return dirty, nil, err
	}
	dirty := false
	if len(deleteIDs) > 0 {
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			return false, nil, err
		}
		dirty = true
	}
	var stamps map[int64]deltaIndexedEntry
	for start := 0; start < len(upsertIDs); start += sy.batchSize {
		end := min(start+sy.batchSize, len(upsertIDs))
		docs, updatedAt, missing, err := tsStore.FetchSearchDocsWithTimestampsByItemIDs(ctx, upsertIDs[start:end])
		if err != nil {
			return false, nil, err
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				return false, nil, err
			}
			dirty = true
			if stamps == nil {
				stamps = make(map[int64]deltaIndexedEntry, len(docs))
			}
			for id, ts := range updatedAt {
				if !ts.IsZero() {
					stamps[id] = deltaIndexedEntry{updatedAt: ts.UTC(), deleted: false}
				}
			}
		}
		if len(missing) > 0 {
			if err := eng.DeleteItems(ctx, missing, false); err != nil {
				return false, nil, err
			}
			dirty = true
		}
	}
	return dirty, stamps, nil
}

func (sy *SearchSyncer) applySweepItems(
	ctx context.Context,
	eng SearchEngine,
	upsertIDs []int64,
	deleteIDs []int64,
) (bool, error) {
	dirty := false
	if len(deleteIDs) > 0 {
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			return false, err
		}
		dirty = true
	}
	for start := 0; start < len(upsertIDs); start += sy.batchSize {
		end := min(start+sy.batchSize, len(upsertIDs))
		docs, missing, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs[start:end])
		if err != nil {
			return false, err
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				return false, err
			}
			dirty = true
		}
		if len(missing) > 0 {
			if err := eng.DeleteItems(ctx, missing, false); err != nil {
				return false, err
			}
			dirty = true
		}
	}
	return dirty, nil
}

func (sy *SearchSyncer) sweepSinceLocked(
	ctx context.Context,
	eng SearchEngine,
	since time.Time,
	preDirty bool,
	inFlightStamps map[int64]deltaIndexedEntry,
) (finalCommitted bool, finalWatermark time.Time, preDirtyCommitted bool, err error) {
	if tsSweep, ok := sy.store.(timestampedSearchSweepStore); ok {
		cursor := searchSweepCursor{UpdatedAt: since.UTC(), ItemID: 0}
		pageSize := sy.sweepPageSize
		for {
			rows, nextCursor, serverNow, err := tsSweep.FetchSearchItemRowsUpdatedPage(
				ctx, cursor.UpdatedAt, cursor.ItemID, pageSize,
			)
			if err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if serverNow.IsZero() {
				serverNow = time.Now().UTC()
			}
			var upsertIDs, deleteIDs []int64
			for _, row := range rows {
				if entry, seen := inFlightStamps[row.ItemID]; seen &&
					entry.deleted == row.Deleted &&
					!row.UpdatedAt.After(entry.updatedAt) {
					continue
				}
				if entry, seen := sy.deltaIndexed[row.ItemID]; seen &&
					entry.deleted == row.Deleted &&
					!row.UpdatedAt.After(entry.updatedAt) {
					continue
				}
				if row.Deleted {
					deleteIDs = append(deleteIDs, row.ItemID)
				} else {
					upsertIDs = append(upsertIDs, row.ItemID)
				}
			}
			pageDirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
			if err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			needCommit := preDirty || pageDirty
			hasMore := len(rows) >= pageSize &&
				(nextCursor.UpdatedAt.After(cursor.UpdatedAt) || nextCursor.ItemID > cursor.ItemID)

			pageWatermark := serverNow.UTC()
			if hasMore && !nextCursor.UpdatedAt.IsZero() {
				pageWatermark = nextCursor.UpdatedAt.UTC()
			} else if !nextCursor.UpdatedAt.IsZero() && nextCursor.UpdatedAt.After(pageWatermark) {
				pageWatermark = nextCursor.UpdatedAt.UTC()
			}

			if err := persistWatermarkToEngine(ctx, eng, pageWatermark, true, needCommit); err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if needCommit && preDirty {
				preDirty = false
				preDirtyCommitted = true
			}
			if !hasMore {
				return needCommit, pageWatermark, preDirtyCommitted, nil
			}
			sy.advancePageProgress(pageWatermark, needCommit)
			cursor = nextCursor
		}
	}

	if ps, ok := sy.store.(pagedSearchSweepStore); ok {
		cursor := searchSweepCursor{UpdatedAt: since.UTC(), ItemID: 0}
		pageSize := sy.sweepPageSize
		for {
			upsertIDs, deleteIDs, nextCursor, rowCount, serverNow, err := ps.FetchSearchItemIDsUpdatedPage(
				ctx, cursor.UpdatedAt, cursor.ItemID, pageSize,
			)
			if err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if serverNow.IsZero() {
				serverNow = time.Now().UTC()
			}
			pageDirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
			if err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			needCommit := preDirty || pageDirty
			hasMore := rowCount >= pageSize &&
				(nextCursor.UpdatedAt.After(cursor.UpdatedAt) || nextCursor.ItemID > cursor.ItemID)

			pageWatermark := serverNow.UTC()
			if hasMore && !nextCursor.UpdatedAt.IsZero() {
				pageWatermark = nextCursor.UpdatedAt.UTC()
			} else if !nextCursor.UpdatedAt.IsZero() && nextCursor.UpdatedAt.After(pageWatermark) {
				pageWatermark = nextCursor.UpdatedAt.UTC()
			}

			if err := persistWatermarkToEngine(ctx, eng, pageWatermark, true, needCommit); err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if needCommit && preDirty {
				preDirty = false
				preDirtyCommitted = true
			}
			if !hasMore {
				return needCommit, pageWatermark, preDirtyCommitted, nil
			}
			// Advance in-memory watermark and commit counter for completed intermediate pages.
			sy.advancePageProgress(pageWatermark, needCommit)
			cursor = nextCursor
		}
	}

	upsertIDs, deleteIDs, serverNow, err := sy.store.FetchSearchItemIDsUpdatedSince(ctx, since, sy.sweepPageSize)
	if err != nil {
		return false, time.Time{}, false, err
	}
	if serverNow.IsZero() {
		serverNow = time.Now().UTC()
	}
	pageDirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
	if err != nil {
		return false, time.Time{}, false, err
	}
	needCommit := preDirty || pageDirty
	if err := persistWatermarkToEngine(ctx, eng, serverNow, true, needCommit); err != nil {
		return false, time.Time{}, false, err
	}
	return needCommit, serverNow, preDirty, nil
}

// FullRebuild resets the local Tantivy index and streams all active libraries
// from PostgreSQL 17 using keyset pagination and non-deleting InsertBatch.
// Search returns ErrSearchUnavailable while rebuilding.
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
	eng.SetReady(false)
	sy.mu.Lock()
	sy.bootstrapped = true
	sy.rebuilding = true
	sy.needsFullRebuild = false
	sy.needsSweep = false
	clear(sy.pendingUpsertIDs)
	clear(sy.pendingDeleteIDs)
	clear(sy.pendingDeleteLibs)
	sy.mu.Unlock()
	defer func() {
		sy.mu.Lock()
		sy.rebuilding = false
		sy.mu.Unlock()
	}()

	failRebuild := func(err error) error {
		sy.mu.Lock()
		sy.needsFullRebuild = true
		if sy.dirtySince.IsZero() {
			sy.dirtySince = time.Now()
		}
		sy.mu.Unlock()
		sy.recordError(err)
		return err
	}

	rebuildStart, err := sy.serverNow(ctx)
	if err != nil {
		return failRebuild(err)
	}
	if err := eng.Reset(ctx); err != nil {
		return failRebuild(err)
	}
	clear(sy.deltaIndexed)
	// Stream all active libraries in a single indexed keyset pass over
	// catalog_items_pkey (searchDocsPageAllSQL) instead of looping per library
	// over unindexed (library_id, id).
	if err := sy.streamLibraryLocked(ctx, eng, 0); err != nil {
		return failRebuild(err)
	}
	if err := persistWatermarkToEngine(ctx, eng, rebuildStart, true, true); err != nil {
		return failRebuild(err)
	}
	sy.mu.Lock()
	sy.lastIndexedAt = time.Time{}
	sy.mu.Unlock()
	sy.recordSynced(rebuildStart, true)
	return nil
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
		if err := insertBatchToEngine(ctx, eng, docs, false); err != nil {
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
