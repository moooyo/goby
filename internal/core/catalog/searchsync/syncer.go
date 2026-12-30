package searchsync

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
	DefaultFlushInterval   = 250 * time.Millisecond
	DefaultWakeDebounce    = 25 * time.Millisecond
	DefaultBatchSize       = 1000
	DefaultSweepPageSize   = 2000
	DefaultSweepInterval   = 5 * time.Minute
	SweepOverlap           = 10 * time.Second
	maxCoalescedDirtyItems = 65536
	maxDeltaIndexedEntries = 200000
)

// Engine is the protocol-neutral pure full-text / CJK / prefix matcher boundary
// backed by the node-local in-process search engine.
type Engine interface {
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

type restartAwareEngine interface {
	SetOnRestart(fn func())
}

type bulkInsertEngine interface {
	InsertBatch(ctx context.Context, docs []search.Document, commit bool) error
}

type watermarkEngine interface {
	SetWatermark(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error
}

type deferredWatermarkEngine interface {
	SetWatermarkDeferred(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error
}

type countingDeleteEngine interface {
	DeleteExistingItems(ctx context.Context, itemIDs []int64, commit bool) (int, error)
}

type warmRestartEngine interface {
	PersistedWatermark() (lastIndexedAtMS int64, ready bool)
}

// ClockStore is an optional Store extension returning PostgreSQL's current
// server timestamp so incremental search_updated_at sweeps stay in
// PostgreSQL's clock domain.
type ClockStore interface {
	SearchServerNow(ctx context.Context) (time.Time, error)
}

// SweepCursor identifies the keyset position (search_updated_at, id) when
// paginating catalog_items updated since a watermark.
type SweepCursor struct {
	UpdatedAt time.Time
	ItemID    int64
}

// SweepRow pairs a catalog item's ID, search_updated_at timestamp, and
// soft-deleted flag so Syncer can skip items already indexed via EnqueueDelta.
type SweepRow struct {
	ItemID    int64
	UpdatedAt time.Time
	Deleted   bool
}

// TimestampedDocStore extends Store by returning each fetched document's
// search_updated_at timestamp in the same query.
type TimestampedDocStore interface {
	FetchSearchDocsWithTimestampsByItemIDs(
		ctx context.Context,
		itemIDs []int64,
	) (docs []search.Document, updatedAt map[int64]time.Time, missingIDs []int64, err error)
}

// TimestampedSweepStore extends Store by returning per-row search_updated_at
// timestamps during keyset pagination.
type TimestampedSweepStore interface {
	FetchSearchItemRowsUpdatedPage(
		ctx context.Context,
		afterUpdatedAt time.Time,
		afterItemID int64,
		limit int,
	) (rows []SweepRow, nextCursor SweepCursor, serverNow time.Time, err error)
}

// PagedSweepStore is an optional Store extension that keyset-paginates updated
// catalog items by (search_updated_at, id) so large bulk scans never
// materialize unbounded ID slices in a single query.
type PagedSweepStore interface {
	FetchSearchItemIDsUpdatedPage(
		ctx context.Context,
		afterUpdatedAt time.Time,
		afterItemID int64,
		limit int,
	) (upsertIDs []int64, deleteIDs []int64, nextCursor SweepCursor, rowCount int, serverNow time.Time, err error)
}

// Store defines the PostgreSQL document loading and incremental sweep queries
// required to synchronize the node-local in-process search engine.
type Store interface {
	FetchSearchItemIDsUpdatedSince(ctx context.Context, since time.Time, limit int) (upsertIDs []int64, deleteIDs []int64, serverNow time.Time, err error)
	FetchSearchDocsByItemIDs(ctx context.Context, itemIDs []int64) (docs []search.Document, missingIDs []int64, err error)
	FetchSearchDocsPage(ctx context.Context, libraryID int64, afterItemID int64, limit int) (docs []search.Document, maxItemID int64, err error)
	ListActiveSearchLibraryIDs(ctx context.Context) ([]int64, error)
}

// Delta describes the search-relevant fields of a committed catalog mutation.
type Delta struct {
	LibraryID      int64
	Deleted        bool
	Reindexed      bool
	ItemIDs        []int64
	DeletedItemIDs []int64
	AssetOnly      bool
}

// Config tunes the incremental search index syncer.
type Config struct {
	FlushInterval time.Duration
	SweepInterval time.Duration
	BatchSize     int
	SweepPageSize int
	Logger        *slog.Logger
}

// Status reports local in-process search sync state and lag for observability.
type Status struct {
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

type deltaIndexedEntry struct {
	updatedAt time.Time
	deleted   bool
}

// Syncer keeps the node-local in-process search index synchronized with PostgreSQL 17:
//  1. Warm startup: if the engine already reports ready with a persisted watermark,
//     search serves immediately and runs a bounded incremental catch-up sweep from
//     watermark - 10s.
//  2. Cold boot / empty index: FullRebuild streams all active items from PostgreSQL
//     via primary-key keyset pagination using InsertBatch and records the pre-rebuild
//     high-water mark atomically.
//  3. Steady state: EnqueueDelta wakes a coalesced direct-PK delta update or bounded
//     keyset incremental sweep of catalog_items.search_updated_at (with a 10s overlap
//     window) plus O(1) eviction for hard-deleted items/libraries, backed by a 5-minute
//     safety-net sweep.
type Syncer struct {
	store         Store
	engine        Engine
	logger        *slog.Logger
	flushInterval time.Duration
	sweepInterval time.Duration
	batchSize     int
	sweepPageSize int

	syncMu       sync.Mutex                  // serializes search engine writes / rebuilds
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

// NewSyncer constructs a single-node search Syncer.
func NewSyncer(store Store, engine Engine, cfg Config) *Syncer {
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = DefaultFlushInterval
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = DefaultSweepInterval
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = DefaultBatchSize
	}
	if cfg.SweepPageSize <= 0 {
		cfg.SweepPageSize = DefaultSweepPageSize
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	sy := &Syncer{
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
	if ra, ok := engine.(restartAwareEngine); ok {
		ra.SetOnRestart(func() {
			if wr, ok := engine.(warmRestartEngine); ok {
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

// DetachEngine detaches the search engine (for example when startup fails).
func (sy *Syncer) DetachEngine() {
	if sy == nil {
		return
	}
	sy.mu.Lock()
	sy.engine = nil
	sy.mu.Unlock()
}

// LastSeq returns the monotonic local commit counter (used for metrics).
func (sy *Syncer) LastSeq() int64 {
	if sy == nil {
		return 0
	}
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.commits
}

// Status returns a snapshot of the local search syncer status.
func (sy *Syncer) Status() Status {
	if sy == nil {
		return Status{}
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
	return Status{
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

func (sy *Syncer) signalWake() {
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
func (sy *Syncer) EnqueueDelta(delta Delta) {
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

func (sy *Syncer) wakeDebounce() time.Duration {
	d := min(DefaultWakeDebounce, sy.flushInterval/4)
	if d <= 0 {
		return time.Millisecond
	}
	return d
}

// Start launches the startup FullRebuild, event-driven coalesced sync loop,
// and 5-minute safety-net sweep.
func (sy *Syncer) Start(ctx context.Context) {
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

		sweepTicker := time.NewTicker(sy.sweepInterval)
		defer sweepTicker.Stop()

		debounce := sy.wakeDebounce()
		var (
			wakeTimer      *time.Timer
			wakeTimerC     <-chan time.Time
			retryTimer     *time.Timer
			retryTimerC    <-chan time.Time
			lastSyncFailed bool
		)
		stopTimer := func(t **time.Timer, c *<-chan time.Time) {
			if *t != nil {
				if !(*t).Stop() {
					select {
					case <-(*t).C:
					default:
					}
				}
				*t = nil
				*c = nil
			}
		}
		defer func() {
			stopTimer(&wakeTimer, &wakeTimerC)
			stopTimer(&retryTimer, &retryTimerC)
		}()

		armRetry := func() {
			if retryTimer == nil {
				retryTimer = time.NewTimer(sy.flushInterval)
				retryTimerC = retryTimer.C
			}
		}

		runSync := func() {
			stopTimer(&wakeTimer, &wakeTimerC)
			stopTimer(&retryTimer, &retryTimerC)
			if !sy.HasPendingWork() {
				lastSyncFailed = false
				return
			}
			if sy.Sync(runCtx) != nil {
				lastSyncFailed = true
				armRetry()
				return
			}
			lastSyncFailed = false
			if sy.HasPendingWork() {
				if sy.NeedsRebuildNow() {
					sy.signalWake()
				} else if wakeTimer == nil {
					wakeTimer = time.NewTimer(debounce)
					wakeTimerC = wakeTimer.C
				}
			}
		}

		runSync()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-retryTimerC:
				retryTimer = nil
				retryTimerC = nil
				runSync()
			case <-wakeTimerC:
				wakeTimer = nil
				wakeTimerC = nil
				runSync()
			case <-sy.wakeCh:
				if lastSyncFailed || !sy.HasPendingWork() {
					continue
				}
				if sy.NeedsRebuildNow() {
					runSync()
					continue
				}
				if wakeTimer == nil {
					wakeTimer = time.NewTimer(debounce)
					wakeTimerC = wakeTimer.C
				}
			case <-sweepTicker.C:
				if sy.SweepUpdated(runCtx) != nil {
					lastSyncFailed = true
					armRetry()
				}
			}
		}
	}()
}

// Close stops background indexing loops cleanly.
func (sy *Syncer) Close() {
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

// HasPendingWork reports whether the syncer has queued deltas, sweeps, or rebuild work.
func (sy *Syncer) HasPendingWork() bool {
	if sy == nil {
		return false
	}
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return !sy.bootstrapped ||
		sy.needsFullRebuild ||
		sy.needsSweep ||
		len(sy.pendingUpsertIDs) > 0 ||
		len(sy.pendingDeleteIDs) > 0 ||
		len(sy.pendingDeleteLibs) > 0
}

// NeedsRebuildNow reports whether a full index rebuild is pending.
func (sy *Syncer) NeedsRebuildNow() bool {
	if sy == nil {
		return false
	}
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.needsFullRebuild
}

// DeltaIndexedCount returns the number of items tracked in the overlap dedup map.
func (sy *Syncer) DeltaIndexedCount() int {
	if sy == nil {
		return 0
	}
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()
	return len(sy.deltaIndexed)
}

func (sy *Syncer) getEngine() Engine {
	sy.mu.Lock()
	defer sy.mu.Unlock()
	return sy.engine
}

func (sy *Syncer) serverNow(ctx context.Context) (time.Time, error) {
	if clk, ok := sy.store.(ClockStore); ok {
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

func (sy *Syncer) recordError(err error) {
	sy.mu.Lock()
	sy.consecutiveErrs++
	sy.degraded = true
	sy.lastErr = err.Error()
	sy.mu.Unlock()
}

func (sy *Syncer) recordSynced(ts time.Time, committed bool) {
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

func (sy *Syncer) advancePageProgress(ts time.Time, committed bool) {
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

func insertBatchToEngine(ctx context.Context, eng Engine, docs []search.Document, commit bool) error {
	if bi, ok := eng.(bulkInsertEngine); ok {
		return bi.InsertBatch(ctx, docs, commit)
	}
	return eng.UpsertBatch(ctx, docs, commit)
}

func deleteItemsFromEngine(ctx context.Context, eng Engine, itemIDs []int64, commit bool) (bool, error) {
	if len(itemIDs) == 0 {
		return false, nil
	}
	if ce, ok := eng.(countingDeleteEngine); ok {
		deleted, err := ce.DeleteExistingItems(ctx, itemIDs, commit)
		return deleted > 0, err
	}
	if err := eng.DeleteItems(ctx, itemIDs, commit); err != nil {
		return false, err
	}
	return true, nil
}

func persistWatermarkToEngine(ctx context.Context, eng Engine, ts time.Time, ready bool, commit bool) error {
	if wm, ok := eng.(watermarkEngine); ok {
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

func persistWatermarkPageToEngine(ctx context.Context, eng Engine, ts time.Time, ready bool, commit bool) (deferred bool, err error) {
	if dwm, ok := eng.(deferredWatermarkEngine); ok {
		var ms int64
		if !ts.IsZero() {
			ms = ts.UTC().UnixMilli()
		}
		return true, dwm.SetWatermarkDeferred(ctx, ms, ready, commit)
	}
	return false, persistWatermarkToEngine(ctx, eng, ts, ready, commit)
}

// bootstrapLocked inspects the search engine's persisted watermark once on
// startup. If the index is already ready with last_indexed_at_ms > 0, search
// continues serving live traffic and immediately runs an incremental catch-up
// sweep instead of rebuilding from scratch.
func (sy *Syncer) bootstrapLocked(ctx context.Context, eng Engine) error {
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
// or bounded incremental search_updated_at sweeps into the local search index.
func (sy *Syncer) Sync(ctx context.Context) error {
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
	since := sy.lastIndexedAt.Add(-SweepOverlap)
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
	var pendingDeltaStamps map[int64]deltaIndexedEntry
	if len(delIDs) > 0 {
		deleted, err := deleteItemsFromEngine(ctx, eng, delIDs, false)
		if err != nil {
			return failSync(err, true, nil, false)
		}
		if deleted {
			preDirty = true
		}
		delNow, nowErr := sy.serverNow(ctx)
		if nowErr != nil || delNow.IsZero() {
			delNow = time.Now().UTC()
		}
		pendingDeltaStamps = make(map[int64]deltaIndexedEntry, len(delIDs))
		for _, id := range delIDs {
			pendingDeltaStamps[id] = deltaIndexedEntry{updatedAt: delNow, deleted: true}
		}
	}
	if len(upsertIDs) > 0 {
		upsertDirty, upsertStamps, err := sy.applySweepItemsWithTimestamps(ctx, eng, upsertIDs, nil)
		if err != nil {
			return failSync(err, hadHardDeletes, upsertIDs, needSweep)
		}
		if upsertDirty {
			preDirty = true
		}
		if len(upsertStamps) > 0 {
			if pendingDeltaStamps == nil {
				pendingDeltaStamps = upsertStamps
			} else {
				for id, st := range upsertStamps {
					pendingDeltaStamps[id] = st
				}
			}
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
	}
	if len(delLibs) > 0 {
		clear(sy.deltaIndexed)
	}
	sy.recordDeltaStampsLocked(pendingDeltaStamps)
	eng.SetReady(true)
	sy.recordSynced(lastWatermark, preDirty)
	return nil
}

func (sy *Syncer) recordDeltaStampsLocked(stamps map[int64]deltaIndexedEntry) {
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

func (sy *Syncer) pruneDeltaIndexedLocked(watermark time.Time) {
	if len(sy.deltaIndexed) == 0 || watermark.IsZero() {
		return
	}
	cutoff := watermark.Add(-SweepOverlap)
	for id, entry := range sy.deltaIndexed {
		if !entry.updatedAt.After(cutoff) {
			delete(sy.deltaIndexed, id)
		}
	}
}

// SweepUpdated indexes any catalog_items whose search_updated_at >= last_indexed_at - 10s.
func (sy *Syncer) SweepUpdated(ctx context.Context) error {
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
	since := sy.lastIndexedAt.Add(-SweepOverlap)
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

func (sy *Syncer) applySweepItemsWithTimestamps(
	ctx context.Context,
	eng Engine,
	upsertIDs []int64,
	deleteIDs []int64,
) (bool, map[int64]deltaIndexedEntry, error) {
	tsStore, hasTS := sy.store.(TimestampedDocStore)
	if !hasTS {
		dirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
		return dirty, nil, err
	}
	dirty := false
	if len(deleteIDs) > 0 {
		deleted, err := deleteItemsFromEngine(ctx, eng, deleteIDs, false)
		if err != nil {
			return false, nil, err
		}
		if deleted {
			dirty = true
		}
	}
	var (
		stamps map[int64]deltaIndexedEntry
		delNow time.Time
	)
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
			deleted, err := deleteItemsFromEngine(ctx, eng, missing, false)
			if err != nil {
				return false, nil, err
			}
			if deleted {
				dirty = true
			}
			if delNow.IsZero() {
				var nowErr error
				delNow, nowErr = sy.serverNow(ctx)
				if nowErr != nil || delNow.IsZero() {
					delNow = time.Now().UTC()
				}
			}
			if stamps == nil {
				stamps = make(map[int64]deltaIndexedEntry, len(missing))
			}
			for _, id := range missing {
				stamps[id] = deltaIndexedEntry{updatedAt: delNow, deleted: true}
			}
		}
	}
	return dirty, stamps, nil
}

func (sy *Syncer) applySweepItems(
	ctx context.Context,
	eng Engine,
	upsertIDs []int64,
	deleteIDs []int64,
) (bool, error) {
	dirty := false
	if len(deleteIDs) > 0 {
		deleted, err := deleteItemsFromEngine(ctx, eng, deleteIDs, false)
		if err != nil {
			return false, err
		}
		if deleted {
			dirty = true
		}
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
			deleted, err := deleteItemsFromEngine(ctx, eng, missing, false)
			if err != nil {
				return false, err
			}
			if deleted {
				dirty = true
			}
		}
	}
	return dirty, nil
}

func (sy *Syncer) sweepSinceLocked(
	ctx context.Context,
	eng Engine,
	since time.Time,
	preDirty bool,
	inFlightStamps map[int64]deltaIndexedEntry,
) (finalCommitted bool, finalWatermark time.Time, preDirtyCommitted bool, err error) {
	flushDeferred := func(deferredDirty bool) {
		if deferredDirty && ctx.Err() == nil {
			_ = eng.Commit(ctx)
		}
	}

	if tsSweep, ok := sy.store.(TimestampedSweepStore); ok {
		cursor := SweepCursor{UpdatedAt: since.UTC(), ItemID: 0}
		pageSize := sy.sweepPageSize
		deferredDirty := false
		for {
			rows, nextCursor, serverNow, err := tsSweep.FetchSearchItemRowsUpdatedPage(
				ctx, cursor.UpdatedAt, cursor.ItemID, pageSize,
			)
			if err != nil {
				flushDeferred(deferredDirty)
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
				flushDeferred(deferredDirty)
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

			if hasMore {
				usedDeferred, err := persistWatermarkPageToEngine(ctx, eng, pageWatermark, true, needCommit)
				if err != nil {
					flushDeferred(deferredDirty)
					return false, time.Time{}, preDirtyCommitted, err
				}
				if needCommit && usedDeferred {
					deferredDirty = true
				}
				if needCommit && preDirty {
					preDirty = false
					preDirtyCommitted = true
				}
				sy.advancePageProgress(pageWatermark, needCommit)
				cursor = nextCursor
				continue
			}

			finalCommit := needCommit || deferredDirty
			if err := persistWatermarkToEngine(ctx, eng, pageWatermark, true, finalCommit); err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if finalCommit && preDirty {
				preDirtyCommitted = true
			}
			return finalCommit, pageWatermark, preDirtyCommitted, nil
		}
	}

	if ps, ok := sy.store.(PagedSweepStore); ok {
		cursor := SweepCursor{UpdatedAt: since.UTC(), ItemID: 0}
		pageSize := sy.sweepPageSize
		deferredDirty := false
		for {
			upsertIDs, deleteIDs, nextCursor, rowCount, serverNow, err := ps.FetchSearchItemIDsUpdatedPage(
				ctx, cursor.UpdatedAt, cursor.ItemID, pageSize,
			)
			if err != nil {
				flushDeferred(deferredDirty)
				return false, time.Time{}, preDirtyCommitted, err
			}
			if serverNow.IsZero() {
				serverNow = time.Now().UTC()
			}
			pageDirty, err := sy.applySweepItems(ctx, eng, upsertIDs, deleteIDs)
			if err != nil {
				flushDeferred(deferredDirty)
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

			if hasMore {
				usedDeferred, err := persistWatermarkPageToEngine(ctx, eng, pageWatermark, true, needCommit)
				if err != nil {
					flushDeferred(deferredDirty)
					return false, time.Time{}, preDirtyCommitted, err
				}
				if needCommit && usedDeferred {
					deferredDirty = true
				}
				if needCommit && preDirty {
					preDirty = false
					preDirtyCommitted = true
				}
				sy.advancePageProgress(pageWatermark, needCommit)
				cursor = nextCursor
				continue
			}

			finalCommit := needCommit || deferredDirty
			if err := persistWatermarkToEngine(ctx, eng, pageWatermark, true, finalCommit); err != nil {
				return false, time.Time{}, preDirtyCommitted, err
			}
			if finalCommit && preDirty {
				preDirtyCommitted = true
			}
			return finalCommit, pageWatermark, preDirtyCommitted, nil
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

// FullRebuild resets the local search index and streams all active libraries
// from PostgreSQL 17 using keyset pagination and non-deleting InsertBatch.
// Search returns ErrSearchUnavailable while rebuilding.
func (sy *Syncer) FullRebuild(ctx context.Context) error {
	eng := sy.getEngine()
	if eng == nil || sy.store == nil {
		return nil
	}
	sy.syncMu.Lock()
	defer sy.syncMu.Unlock()
	return sy.fullRebuildLocked(ctx, eng)
}

func (sy *Syncer) fullRebuildLocked(ctx context.Context, eng Engine) error {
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
	// catalog_items_pkey (SearchDocsPageAllSQL) instead of looping per library.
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

func (sy *Syncer) streamLibraryLocked(ctx context.Context, eng Engine, libraryID int64) error {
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
