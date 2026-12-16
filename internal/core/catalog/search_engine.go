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
	defaultSearchSweepInterval = 5 * time.Minute
	searchSweepOverlap         = 10 * time.Second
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

// searchClockStore is an optional SearchStore extension returning PostgreSQL's
// current server timestamp so incremental search_updated_at sweeps stay in
// PostgreSQL's clock domain.
type searchClockStore interface {
	SearchServerNow(ctx context.Context) (time.Time, error)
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

// SearchSyncerConfig tunes the stateless Tantivy incremental sweeper.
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

// SearchSyncer keeps the stateless in-RAM Tantivy index synchronized with
// PostgreSQL 17 using two simple paths:
//  1. Cold boot / subprocess crash-restart: FullRebuild streams all active
//     libraries from PostgreSQL via keyset pagination (search returns
//     ErrSearchUnavailable while rebuilding).
//  2. Steady state: EnqueueDelta wakes a single coalesced incremental sweep of
//     catalog_items.search_updated_at (with a 10s overlap window) plus O(1)
//     eviction for hard-deleted items/libraries, backed by a 5-minute safety-net sweep.
type SearchSyncer struct {
	store         SearchStore
	engine        SearchEngine
	logger        *slog.Logger
	flushInterval time.Duration
	sweepInterval time.Duration
	batchSize     int

	syncMu sync.Mutex // serializes Tantivy writes / rebuilds

	mu                sync.Mutex
	needsFullRebuild  bool
	needsSweep        bool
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

// NewSearchSyncer constructs a stateless single-node SearchSyncer.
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
		needsFullRebuild:  true,
		pendingDeleteIDs:  make(map[int64]struct{}),
		pendingDeleteLibs: make(map[int64]struct{}),
		wakeCh:            make(chan struct{}, 1),
	}
	if ra, ok := engine.(restartAwareSearchEngine); ok {
		ra.SetOnRestart(func() {
			engine.SetReady(false)
			sy.mu.Lock()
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
// Soft-deletes and upserts are picked up via catalog_items.search_updated_at;
// hard-deleted libraries/items (e.g. DeleteLibraryRecord, MergeItems) are
// tracked explicitly so evicted rows leave zero ghosts.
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
						sy.pendingDeleteIDs[id] = struct{}{}
					}
				}
			}
			changed = true
		}
		if delta.Reindexed && delta.LibraryID > 0 {
			sy.needsFullRebuild = true
			changed = true
		} else if len(delta.ItemIDs) > 0 || delta.LibraryID > 0 {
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
	return sy.needsFullRebuild ||
		sy.needsSweep ||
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
		len(sy.pendingDeleteIDs) == 0 && len(sy.pendingDeleteLibs) == 0 {
		sy.dirtySince = time.Time{}
	}
	sy.mu.Unlock()
}

// Sync applies any pending full rebuild, hard-delete evictions, or incremental
// search_updated_at sweep into the stateless in-RAM Tantivy index.
func (sy *SearchSyncer) Sync(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}

	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	sy.mu.Lock()
	if sy.needsFullRebuild || sy.lastIndexedAt.IsZero() {
		sy.mu.Unlock()
		return sy.fullRebuildLocked(ctx, eng)
	}
	delLibs := mapKeysInt64(sy.pendingDeleteLibs)
	delIDs := mapKeysInt64(sy.pendingDeleteIDs)
	needSweep := sy.needsSweep
	since := sy.lastIndexedAt.Add(-searchSweepOverlap)
	clear(sy.pendingDeleteLibs)
	clear(sy.pendingDeleteIDs)
	sy.needsSweep = false
	sy.mu.Unlock()

	if len(delLibs) == 0 && len(delIDs) == 0 && !needSweep {
		return nil
	}

	failSync := func(err error, hadHardDeletes bool) error {
		sy.mu.Lock()
		if hadHardDeletes {
			// Stateless recovery: avoid requeue bookkeeping by promoting failed hard deletes to FullRebuild.
			sy.needsFullRebuild = true
		} else {
			sy.needsSweep = true
		}
		if sy.dirtySince.IsZero() {
			sy.dirtySince = time.Now()
		}
		sy.mu.Unlock()
		sy.recordError(err)
		return err
	}

	hadHardDeletes := len(delLibs) > 0 || len(delIDs) > 0
	dirty := false
	for _, libID := range delLibs {
		if err := eng.DeleteLibrary(ctx, libID, false); err != nil {
			return failSync(err, true)
		}
		dirty = true
	}
	if len(delIDs) > 0 {
		if err := eng.DeleteItems(ctx, delIDs, false); err != nil {
			return failSync(err, true)
		}
		dirty = true
	}

	var syncedAt time.Time
	if needSweep {
		var sweepDirty bool
		var err error
		sweepDirty, syncedAt, err = sy.sweepSinceLocked(ctx, eng, since)
		if err != nil {
			return failSync(err, hadHardDeletes)
		}
		dirty = dirty || sweepDirty
	}

	if dirty {
		if err := eng.Commit(ctx); err != nil {
			return failSync(err, hadHardDeletes)
		}
	}
	eng.SetReady(true)
	sy.recordSynced(syncedAt, dirty)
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
	if sy.needsFullRebuild || sy.lastIndexedAt.IsZero() {
		sy.mu.Unlock()
		return sy.fullRebuildLocked(ctx, eng)
	}
	since := sy.lastIndexedAt.Add(-searchSweepOverlap)
	sy.needsSweep = false
	sy.mu.Unlock()

	dirty, serverNow, err := sy.sweepSinceLocked(ctx, eng, since)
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
	if dirty {
		if err := eng.Commit(ctx); err != nil {
			sy.mu.Lock()
			sy.needsSweep = true
			if sy.dirtySince.IsZero() {
				sy.dirtySince = time.Now()
			}
			sy.mu.Unlock()
			sy.recordError(err)
			return err
		}
	}
	eng.SetReady(true)
	sy.recordSynced(serverNow, dirty)
	return nil
}

func (sy *SearchSyncer) sweepSinceLocked(
	ctx context.Context,
	eng SearchEngine,
	since time.Time,
) (bool, time.Time, error) {
	upsertIDs, deleteIDs, serverNow, err := sy.store.FetchSearchItemIDsUpdatedSince(ctx, since, 0)
	if err != nil {
		return false, time.Time{}, err
	}
	if serverNow.IsZero() {
		serverNow = time.Now().UTC()
	}

	dirty := false
	if len(deleteIDs) > 0 {
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			return false, time.Time{}, err
		}
		dirty = true
	}
	for start := 0; start < len(upsertIDs); start += sy.batchSize {
		end := min(start+sy.batchSize, len(upsertIDs))
		docs, missing, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs[start:end])
		if err != nil {
			return false, time.Time{}, err
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				return false, time.Time{}, err
			}
			dirty = true
		}
		if len(missing) > 0 {
			if err := eng.DeleteItems(ctx, missing, false); err != nil {
				return false, time.Time{}, err
			}
			dirty = true
		}
	}
	return dirty, serverNow, nil
}

// FullRebuild resets the in-RAM Tantivy index and streams all active libraries
// from PostgreSQL 17 using keyset pagination. Search returns ErrSearchUnavailable
// while rebuilding.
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
	sy.rebuilding = true
	sy.needsFullRebuild = false
	sy.needsSweep = false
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
	libIDs, err := sy.store.ListActiveSearchLibraryIDs(ctx)
	if err != nil {
		return failRebuild(err)
	}
	for _, libID := range libIDs {
		if err := sy.streamLibraryLocked(ctx, eng, libID); err != nil {
			return failRebuild(err)
		}
	}
	if err := eng.Commit(ctx); err != nil {
		return failRebuild(err)
	}
	sy.mu.Lock()
	sy.lastIndexedAt = time.Time{}
	sy.mu.Unlock()
	eng.SetReady(true)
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
