package catalog

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// boundary backed by node-local Tantivy.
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
	Search(ctx context.Context, q search.SearchQuery) ([]int64, error)
}

type restartAwareSearchEngine interface {
	SetOnRestart(fn func())
}

// searchClockStore is an optional SearchStore extension returning PostgreSQL's
// current server timestamp so sync.ts stays strictly in PostgreSQL's clock domain.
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

// SetSearchEngine attaches the embedded Tantivy SearchEngine to Service.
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
//     EnqueueDelta and flushed every 250ms.
//  2. Safety net: a startup + 5-minute sweep of catalog_items.search_updated_at
//     with a 10-second overlap window.
//  3. Recovery: full paginated rebuild if the local index is missing/corrupt.
type SearchSyncer struct {
	store         SearchStore
	engine        SearchEngine
	logger        *slog.Logger
	flushInterval time.Duration
	sweepInterval time.Duration
	batchSize     int

	syncMu sync.Mutex // serializes Tantivy writes / rebuilds

	mu                   sync.Mutex
	pendingUpsert        map[int64]struct{}
	pendingDelete        map[int64]struct{}
	pendingDeleteLibs    map[int64]struct{}
	pendingReindexLibs   map[int64]struct{}
	needsSweep           bool
	needsRestartRecovery bool
	needsFullRebuild     bool
	dirtySince           time.Time
	lastIndexedAt      time.Time
	lastCommitAt       time.Time
	commits            int64
	rebuilding         bool
	degraded           bool
	consecutiveErrs    int
	lastErr            string
	cancel             context.CancelFunc
	wg                 sync.WaitGroup
	wakeCh             chan struct{}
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	sy := &SearchSyncer{
		store:              store,
		engine:             engine,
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
			sy.needsRestartRecovery = true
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

// EnqueueItems marks item IDs for incremental Tantivy upsert on the next flush.
func (sy *SearchSyncer) EnqueueItems(itemIDs []int64) {
	if sy == nil || len(itemIDs) == 0 {
		return
	}
	sy.mu.Lock()
	if len(sy.pendingUpsert)+len(sy.pendingDelete)+len(itemIDs) > maxCoalescedDirtyItems {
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
	if len(sy.pendingUpsert)+len(sy.pendingDelete)+len(itemIDs) > maxCoalescedDirtyItems {
		clear(sy.pendingUpsert)
		clear(sy.pendingDelete)
		sy.needsFullRebuild = true
	} else {
		for _, id := range itemIDs {
			if id > 0 {
				delete(sy.pendingUpsert, id)
				sy.pendingDelete[id] = struct{}{}
			}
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

// EnqueueDelta queues a typed catalog mutation for the next Tantivy flush.
func (sy *SearchSyncer) EnqueueDelta(delta CatalogDelta) {
	if sy == nil || delta.AssetOnly {
		return
	}
	if delta.Deleted && delta.LibraryID > 0 {
		sy.EnqueueDeleteLibrary(delta.LibraryID)
		return
	}
	if len(delta.DeletedItemIDs) > 0 {
		sy.EnqueueDeleteItems(delta.DeletedItemIDs)
	}
	if len(delta.ItemIDs) > 0 {
		sy.EnqueueItems(delta.ItemIDs)
		return
	}
	if delta.Reindexed && delta.LibraryID > 0 {
		sy.EnqueueReindexLibrary(delta.LibraryID)
		return
	}
	if delta.LibraryID > 0 && len(delta.DeletedItemIDs) == 0 {
		// Library-wide scan/mutation without explicit item list -> trigger a
		// timestamp sweep on the next flush tick.
		sy.mu.Lock()
		sy.needsSweep = true
		if sy.dirtySince.IsZero() {
			sy.dirtySince = time.Now()
		}
		sy.mu.Unlock()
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

func (sy *SearchSyncer) shouldFlushNow() bool {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	if sy.needsFullRebuild || sy.needsRestartRecovery {
		return true
	}
	return len(sy.pendingUpsert)+len(sy.pendingDelete) >= sy.batchSize
}

// Start launches the in-process coalescing flusher and 5-minute safety-net sweep.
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
		// Initial startup catch-up or cold rebuild.
		_ = sy.CatchUp(runCtx)

		flushTicker := time.NewTicker(sy.flushInterval)
		defer flushTicker.Stop()
		sweepTicker := time.NewTicker(sy.sweepInterval)
		defer sweepTicker.Stop()

		debounce := sy.wakeDebounce()
		var (
			wakeTimer       *time.Timer
			wakeTimerC      <-chan time.Time
			lastFlushFailed bool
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

		runFlush := func() {
			stopWakeTimer()
			if !sy.hasPendingWork() {
				lastFlushFailed = false
				return
			}
			lastFlushFailed = sy.FlushDirty(runCtx) != nil
		}

		for {
			select {
			case <-runCtx.Done():
				return
			case <-flushTicker.C:
				runFlush()
			case <-wakeTimerC:
				wakeTimer = nil
				wakeTimerC = nil
				runFlush()
			case <-sy.wakeCh:
				// Pace retries via flushTicker after transient errors so bursts cannot busy-loop.
				if lastFlushFailed || !sy.hasPendingWork() {
					continue
				}
				if sy.shouldFlushNow() {
					runFlush()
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
		sy.needsRestartRecovery ||
		sy.needsSweep ||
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

func (sy *SearchSyncer) removePersistedTimestamp(eng SearchEngine) {
	if eng == nil || strings.TrimSpace(eng.IndexDir()) == "" {
		return
	}
	_ = os.Remove(filepath.Join(eng.IndexDir(), searchTimestampFileName))
}

func (sy *SearchSyncer) recordError(err error) {
	sy.mu.Lock()
	sy.consecutiveErrs++
	sy.degraded = true
	sy.lastErr = err.Error()
	sy.mu.Unlock()
}

func (sy *SearchSyncer) persistCommitWatermark(eng SearchEngine, ts time.Time) {
	sy.mu.Lock()
	sy.consecutiveErrs = 0
	sy.degraded = false
	sy.lastErr = ""
	sy.commits++
	sy.lastCommitAt = time.Now().UTC()
	if !ts.IsZero() && ts.After(sy.lastIndexedAt) {
		sy.lastIndexedAt = ts.UTC()
	}
	effectiveTS := sy.lastIndexedAt
	if !sy.needsFullRebuild && !sy.needsRestartRecovery && !sy.needsSweep &&
		len(sy.pendingUpsert) == 0 && len(sy.pendingDelete) == 0 &&
		len(sy.pendingDeleteLibs) == 0 && len(sy.pendingReindexLibs) == 0 {
		sy.dirtySince = time.Time{}
	}
	sy.mu.Unlock()

	if !effectiveTS.IsZero() {
		sy.persistTimestamp(eng, effectiveTS)
	}
}

func (sy *SearchSyncer) requeueDirty(delLibs, reindexLibs, deletes, upserts []int64) {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	if sy.needsFullRebuild {
		return
	}
	for _, libID := range delLibs {
		if _, newerReindex := sy.pendingReindexLibs[libID]; !newerReindex {
			sy.pendingDeleteLibs[libID] = struct{}{}
		}
	}
	for _, libID := range reindexLibs {
		if _, newerDel := sy.pendingDeleteLibs[libID]; !newerDel {
			sy.pendingReindexLibs[libID] = struct{}{}
		}
	}
	if len(sy.pendingUpsert)+len(sy.pendingDelete)+len(upserts)+len(deletes) > maxCoalescedDirtyItems {
		clear(sy.pendingUpsert)
		clear(sy.pendingDelete)
		sy.needsFullRebuild = true
	} else {
		for _, id := range upserts {
			if _, newerDel := sy.pendingDelete[id]; !newerDel {
				sy.pendingUpsert[id] = struct{}{}
			}
		}
		for _, id := range deletes {
			if _, newerUpsert := sy.pendingUpsert[id]; !newerUpsert {
				sy.pendingDelete[id] = struct{}{}
			}
		}
	}
	if sy.dirtySince.IsZero() {
		sy.dirtySince = time.Now()
	}
}

func (sy *SearchSyncer) recoverAfterRestart(ctx context.Context, eng SearchEngine) error {
	persisted, hasTS := sy.loadPersistedTimestamp(eng)
	if !hasTS {
		sy.mu.Lock()
		sy.needsRestartRecovery = false
		sy.lastIndexedAt = time.Time{}
		sy.mu.Unlock()
		return sy.FullRebuild(ctx)
	}

	stats, err := eng.Stats(ctx)
	if err != nil {
		sy.recordError(err)
		return err
	}
	if stats.DocCount == 0 {
		sy.mu.Lock()
		sy.needsRestartRecovery = false
		sy.lastIndexedAt = time.Time{}
		sy.mu.Unlock()
		return sy.FullRebuild(ctx)
	}

	sy.mu.Lock()
	sy.needsRestartRecovery = false
	sy.lastIndexedAt = persisted
	sy.needsSweep = true
	sy.mu.Unlock()

	return sy.SweepUpdated(ctx)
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
	needsRestart := sy.needsRestartRecovery
	sy.mu.Unlock()

	if needsRebuild {
		return sy.FullRebuild(ctx)
	}
	if needsRestart {
		if err := sy.recoverAfterRestart(ctx, eng); err != nil {
			return err
		}
		return sy.FlushDirty(ctx)
	}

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
		stats, err := eng.Stats(ctx)
		if err != nil || stats.DocCount == 0 {
			needsRebuild = true
		}
	}

	if needsRebuild {
		return sy.FullRebuild(ctx)
	}
	sy.mu.Lock()
	sy.needsSweep = true
	sy.mu.Unlock()
	if err := sy.SweepUpdated(ctx); err != nil {
		return err
	}
	if err := sy.FlushDirty(ctx); err != nil {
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
	needsRebuild := sy.needsFullRebuild
	needsRestart := sy.needsRestartRecovery
	sy.mu.Unlock()

	if needsRebuild {
		return sy.FullRebuild(ctx)
	}
	if needsRestart {
		if err := sy.recoverAfterRestart(ctx, eng); err != nil {
			return err
		}
		if !sy.hasPendingWork() {
			return nil
		}
	}

	sy.mu.Lock()
	if sy.needsFullRebuild {
		sy.mu.Unlock()
		return sy.FullRebuild(ctx)
	}
	needsSweep := sy.needsSweep
	sy.mu.Unlock()

	// Run any pending sweep before explicit dirty flushes so explicit flushes
	// cannot advance sync.ts past an un-swept window.
	if needsSweep {
		if err := sy.SweepUpdated(ctx); err != nil {
			return err
		}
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

	if len(upserts) > 0 || len(deletes) > 0 || len(delLibs) > 0 || len(reindexLibs) > 0 {
		if err := sy.flushExplicitDirty(ctx, eng, delLibs, reindexLibs, deletes, upserts); err != nil {
			sy.requeueDirty(delLibs, reindexLibs, deletes, upserts)
			return err
		}
	}
	return nil
}

func (sy *SearchSyncer) flushExplicitDirty(ctx context.Context, eng SearchEngine, delLibs, reindexLibs, deletes, upserts []int64) error {
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()

	watermark, err := sy.serverNow(ctx)
	if err != nil {
		sy.recordError(err)
		return err
	}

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
		sy.persistCommitWatermark(eng, watermark)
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
	hadSweep := sy.needsSweep
	sy.needsSweep = false
	sy.mu.Unlock()
	if since.IsZero() {
		return sy.fullRebuildLocked(ctx, eng)
	}
	since = since.Add(-searchSweepOverlap)

	restoreSweepOnErr := func(err error) error {
		if hadSweep {
			sy.mu.Lock()
			sy.needsSweep = true
			if sy.dirtySince.IsZero() {
				sy.dirtySince = time.Now()
			}
			sy.mu.Unlock()
		}
		sy.recordError(err)
		return err
	}

	upsertIDs, deleteIDs, serverNow, err := sy.store.FetchSearchItemIDsUpdatedSince(ctx, since, 0)
	if err != nil {
		return restoreSweepOnErr(err)
	}
	if serverNow.IsZero() {
		serverNow = time.Now().UTC()
	}

	dirty := false
	if len(deleteIDs) > 0 {
		if err := eng.DeleteItems(ctx, deleteIDs, false); err != nil {
			return restoreSweepOnErr(err)
		}
		dirty = true
	}
	for start := 0; start < len(upsertIDs); start += sy.batchSize {
		end := min(start+sy.batchSize, len(upsertIDs))
		docs, missing, err := sy.store.FetchSearchDocsByItemIDs(ctx, upsertIDs[start:end])
		if err != nil {
			return restoreSweepOnErr(err)
		}
		if len(docs) > 0 {
			if err := eng.UpsertBatch(ctx, docs, false); err != nil {
				return restoreSweepOnErr(err)
			}
			dirty = true
		}
		if len(missing) > 0 {
			if err := eng.DeleteItems(ctx, missing, false); err != nil {
				return restoreSweepOnErr(err)
			}
			dirty = true
		}
	}
	if dirty {
		if err := eng.Commit(ctx); err != nil {
			return restoreSweepOnErr(err)
		}
	}
	eng.SetReady(true)
	sy.persistCommitWatermark(eng, serverNow)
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
	sy.needsRestartRecovery = false
	sy.needsSweep = false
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
	sy.removePersistedTimestamp(eng)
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
	sy.persistCommitWatermark(eng, rebuildStart)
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
