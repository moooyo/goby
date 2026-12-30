package search

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

const (
	defaultCoalesceTimeout       = 15 * time.Second
	snapshotFormatVersion uint32 = 1
)

type indexSnapshot struct {
	Version       uint32
	SchemaVersion uint32
	WatermarkMS   int64
	Docs          []Document
}

type pendingOpKind uint8

const (
	pendingInsert pendingOpKind = 1
	pendingUpsert pendingOpKind = 2
	pendingDelIDs pendingOpKind = 3
	pendingDelLib pendingOpKind = 4
)

type pendingOp struct {
	kind      pendingOpKind
	docs      []tokenizedDoc
	itemIDs   []int64
	libraryID int64
}

type queryKey struct {
	revision uint64
	query    string
}

// Client is an in-process pure-Go memory-resident BM25 + CJK bigram + edge-prefix
// + RBAC search engine. Reads execute concurrently under RLock with singleflight
// coalescing for identical simultaneous queries; bulk cold rebuilds construct the
// inverted index completely off-lock before an O(1) pointer swap on Commit.
type Client struct {
	cfg    Config
	logger *slog.Logger

	lifeMu    sync.Mutex
	started   bool
	onRestart func()
	closed    atomic.Bool

	writeMu         sync.Mutex
	staging         *memIndex
	pending         []pendingOp
	deferredCompact bool
	snapshotDirty   bool

	indexMu sync.RWMutex
	idx     *memIndex

	revision             atomic.Uint64
	compactionCount      atomic.Int64
	denseCompactions     atomic.Int64
	reads                singleflight.Group[queryKey, []int64]
	ready                atomic.Bool
	persistedWatermarkMS atomic.Int64
	persistedReady       atomic.Bool
}

// NewClient constructs an in-process memory-resident search Client. Call Start
// before issuing queries.
func NewClient(cfg Config) *Client {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:       cfg,
		logger:    logger,
		onRestart: cfg.OnRestart,
		idx:       newMemIndex(0),
		reads:     singleflight.Group[queryKey, []int64]{Timeout: defaultCoalesceTimeout},
	}
}

// SetOnRestart stores fn for interface compatibility. Because the search engine
// runs in-process without a subprocess, crashes/restarts do not occur.
func (c *Client) SetOnRestart(fn func()) {
	c.lifeMu.Lock()
	c.onRestart = fn
	c.lifeMu.Unlock()
}

// Start activates the in-process search engine immediately with zero IPC.
// When Config.SnapshotPath is configured and a valid snapshot exists on disk,
// the index is rebuilt off-lock from the snapshot so Syncer takes the warm
// incremental catch-up path instead of a full cold rebuild from PostgreSQL.
func (c *Client) Start(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.closed.Load() {
		return errors.New("search: client closed")
	}
	if c.started {
		return nil
	}
	if c.cfg.SnapshotPath != "" {
		c.loadSnapshotOnStart()
	}
	c.started = true
	return nil
}

func (c *Client) loadSnapshotOnStart() {
	start := time.Now()
	snap, err := loadSnapshot(c.cfg.SnapshotPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			c.logger.Warn("search snapshot unreadable; falling back to cold rebuild",
				"path", c.cfg.SnapshotPath,
				"err", err,
			)
		}
		return
	}

	fresh := newMemIndex(len(snap.Docs))
	for i := range snap.Docs {
		if snap.Docs[i].ItemID <= 0 {
			continue
		}
		td := tokenizeDocument(snap.Docs[i])
		fresh.insertTokenized(&td, false)
	}

	c.writeMu.Lock()
	c.staging = nil
	c.pending = nil
	c.deferredCompact = false
	c.snapshotDirty = false
	c.indexMu.Lock()
	c.idx = fresh
	c.indexMu.Unlock()
	c.revision.Add(1)
	if snap.WatermarkMS > 0 {
		c.recordWatermark(snap.WatermarkMS, true)
		c.ready.Store(true)
	}
	c.writeMu.Unlock()

	c.logger.Info("search snapshot loaded",
		"path", c.cfg.SnapshotPath,
		"docs", fresh.docCount,
		"watermark_ms", snap.WatermarkMS,
		"duration_ms", time.Since(start).Milliseconds(),
	)
}

func loadSnapshot(path string) (indexSnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return indexSnapshot{}, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(bufio.NewReaderSize(f, 64*1024))
	if err != nil {
		return indexSnapshot{}, err
	}
	defer gz.Close()

	var snap indexSnapshot
	if err := gob.NewDecoder(gz).Decode(&snap); err != nil {
		return indexSnapshot{}, err
	}
	if err := gz.Close(); err != nil {
		return indexSnapshot{}, err
	}
	if snap.Version != snapshotFormatVersion {
		return indexSnapshot{}, fmt.Errorf("unsupported snapshot version %d (want %d)", snap.Version, snapshotFormatVersion)
	}
	if snap.SchemaVersion != SchemaVersion {
		return indexSnapshot{}, fmt.Errorf("snapshot schema version %d != %d", snap.SchemaVersion, SchemaVersion)
	}
	if snap.WatermarkMS < 0 {
		return indexSnapshot{}, fmt.Errorf("invalid negative snapshot watermark %d", snap.WatermarkMS)
	}
	return snap, nil
}

func writeSnapshotAtomic(path string, snap indexSnapshot) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmpPath := path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	bw := bufio.NewWriterSize(f, 64*1024)
	gw, err := gzip.NewWriterLevel(bw, gzip.BestSpeed)
	if err != nil {
		cleanup()
		return err
	}
	if err := gob.NewEncoder(gw).Encode(&snap); err != nil {
		_ = gw.Close()
		cleanup()
		return err
	}
	if err := gw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := bw.Flush(); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// maybeSaveSnapshotLocked atomically persists the current live documents and
// watermark to Config.SnapshotPath when dirty. Caller must hold c.writeMu and
// MUST NOT hold c.indexMu so concurrent Search readers never block on disk I/O.
func (c *Client) maybeSaveSnapshotLocked() {
	if c.cfg.SnapshotPath == "" || !c.snapshotDirty {
		return
	}
	c.indexMu.RLock()
	docs := c.idx.extractLiveDocuments()
	c.indexMu.RUnlock()

	snap := indexSnapshot{
		Version:       snapshotFormatVersion,
		SchemaVersion: SchemaVersion,
		WatermarkMS:   c.persistedWatermarkMS.Load(),
		Docs:          docs,
	}
	if err := writeSnapshotAtomic(c.cfg.SnapshotPath, snap); err != nil {
		c.logger.Warn("search snapshot write failed",
			"path", c.cfg.SnapshotPath,
			"docs", len(docs),
			"err", err,
		)
		return
	}
	c.snapshotDirty = false
}

// Close flushes any dirty snapshot/watermark state to disk (when configured),
// marks the client closed, and releases the in-memory index.
func (c *Client) Close(_ context.Context) error {
	c.lifeMu.Lock()
	c.ready.Store(false)
	if c.closed.Swap(true) {
		c.lifeMu.Unlock()
		return nil
	}
	c.started = false
	c.lifeMu.Unlock()

	c.writeMu.Lock()
	if c.cfg.SnapshotPath != "" && c.snapshotDirty {
		c.indexMu.RLock()
		hasDocs := c.idx.docCount > 0
		c.indexMu.RUnlock()
		if hasDocs || c.persistedReady.Load() {
			c.maybeSaveSnapshotLocked()
		}
	}
	c.staging = nil
	c.pending = nil
	c.deferredCompact = false
	c.snapshotDirty = false
	c.indexMu.Lock()
	c.idx = newMemIndex(0)
	c.indexMu.Unlock()
	c.revision.Add(1)
	c.writeMu.Unlock()
	return nil
}

func (c *Client) checkOpen(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if c.closed.Load() {
		return errors.New("search: client closed")
	}
	c.lifeMu.Lock()
	started := c.started
	c.lifeMu.Unlock()
	if !started {
		return errors.New("search: client not started")
	}
	return nil
}

func (c *Client) recordWatermark(lastIndexedAtMS int64, ready bool) {
	if lastIndexedAtMS < 0 {
		lastIndexedAtMS = 0
	}
	c.persistedWatermarkMS.Store(lastIndexedAtMS)
	c.persistedReady.Store(ready)
}

// PersistedWatermark returns the last watermark and ready flag recorded via SetWatermark.
func (c *Client) PersistedWatermark() (lastIndexedAtMS int64, ready bool) {
	return c.persistedWatermarkMS.Load(), c.persistedReady.Load()
}

// SetReady marks whether the initial search sync has caught up.
func (c *Client) SetReady(ready bool) {
	c.ready.Store(ready)
}

// Ready reports whether the search engine is caught up and serving queries.
func (c *Client) Ready() bool {
	return c.ready.Load()
}

// Stats returns live document counts and watermark metadata.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	if err := c.checkOpen(ctx); err != nil {
		return Stats{}, err
	}
	c.indexMu.RLock()
	docCount := uint64(c.idx.docCount)
	c.indexMu.RUnlock()

	segments := 0
	if docCount > 0 {
		segments = 1
	}
	wm, ready := c.PersistedWatermark()
	return Stats{
		SchemaVersion:   SchemaVersion,
		DocCount:        docCount,
		SegmentCount:    segments,
		LastIndexedAtMS: wm,
		Ready:           ready,
	}, nil
}

// Reset wipes the in-memory index and resets the watermark to (0, false).
func (c *Client) Reset(ctx context.Context) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()

	c.staging = nil
	c.pending = nil
	c.deferredCompact = false
	c.snapshotDirty = false
	c.indexMu.Lock()
	c.idx = newMemIndex(0)
	c.indexMu.Unlock()

	c.revision.Add(1)
	c.recordWatermark(0, false)
	c.ready.Store(false)
	if c.cfg.SnapshotPath != "" {
		_ = os.Remove(c.cfg.SnapshotPath)
	}
	return nil
}

func preTokenizeDocs(docs []Document) []tokenizedDoc {
	out := make([]tokenizedDoc, 0, len(docs))
	for i := range docs {
		if docs[i].ItemID <= 0 {
			continue
		}
		out = append(out, tokenizeDocument(docs[i]))
	}
	return out
}

// ensureStagingLocked streams cold-rebuild writes directly into an off-lock
// staging memIndex when the live index is empty, avoiding buffering all
// tokenizedDoc batches in c.pending and allocating a second full copy on Commit.
func (c *Client) ensureStagingLocked(docHint int) bool {
	if c.staging != nil {
		return true
	}
	if len(c.pending) > 0 {
		return false
	}
	c.indexMu.RLock()
	emptyLive := c.idx.docCount == 0
	c.indexMu.RUnlock()
	if !emptyLive {
		return false
	}
	c.staging = newMemIndex(docHint)
	return true
}

// InsertBatch streams documents directly into a staging index during bulk cold
// rebuilds (without holding reader locks or buffering all tokenized batches),
// or queues them for incremental commit when the live index is non-empty.
func (c *Client) InsertBatch(ctx context.Context, docs []Document, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	toks := preTokenizeDocs(docs)
	if len(toks) == 0 && !commit {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(toks) > 0 {
		if c.ensureStagingLocked(len(toks)) {
			for i := range toks {
				c.staging.insertTokenized(&toks[i], false)
			}
		} else {
			c.pending = append(c.pending, pendingOp{kind: pendingInsert, docs: toks})
		}
	}
	if commit {
		c.commitLocked()
	}
	return nil
}

// UpsertBatch indexes or replaces docs, optionally committing immediately.
func (c *Client) UpsertBatch(ctx context.Context, docs []Document, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	toks := preTokenizeDocs(docs)
	if len(toks) == 0 && !commit {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if len(toks) > 0 {
		if c.ensureStagingLocked(len(toks)) {
			for i := range toks {
				c.staging.insertTokenized(&toks[i], true)
			}
		} else {
			c.pending = append(c.pending, pendingOp{kind: pendingUpsert, docs: toks})
		}
	}
	if commit {
		c.commitLocked()
	}
	return nil
}

// DeleteItems removes the specified item IDs from the search index.
func (c *Client) DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	if len(itemIDs) == 0 {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.staging != nil {
		for _, id := range itemIDs {
			c.staging.deleteItemID(id)
		}
	} else {
		c.pending = append(c.pending, pendingOp{kind: pendingDelIDs, itemIDs: slices.Clone(itemIDs)})
	}
	if commit {
		c.commitLocked()
	}
	return nil
}

// DeleteExistingItems removes only those itemIDs currently present in the live
// index, staging index, or pending write queue and returns the number matched.
// When 0 items match, no pending op is queued and no commit is triggered.
func (c *Client) DeleteExistingItems(ctx context.Context, itemIDs []int64, commit bool) (int, error) {
	if err := c.checkOpen(ctx); err != nil {
		return 0, err
	}
	if len(itemIDs) == 0 {
		return 0, nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.staging != nil {
		deleted := 0
		for _, id := range itemIDs {
			if c.staging.deleteItemID(id) {
				deleted++
			}
		}
		if commit && deleted > 0 {
			c.commitLocked()
		}
		return deleted, nil
	}

	var present []int64
	c.indexMu.RLock()
	for _, id := range itemIDs {
		if id <= 0 {
			continue
		}
		if _, ok := c.idx.itemToDoc[id]; ok {
			present = append(present, id)
		}
	}
	c.indexMu.RUnlock()

	if len(c.pending) > 0 && len(present) < len(itemIDs) {
		presentSet := make(map[int64]struct{}, len(present))
		for _, id := range present {
			presentSet[id] = struct{}{}
		}
		wantSet := make(map[int64]struct{}, len(itemIDs))
		for _, id := range itemIDs {
			if id > 0 {
				if _, already := presentSet[id]; !already {
					wantSet[id] = struct{}{}
				}
			}
		}
		if len(wantSet) > 0 {
			for i := range c.pending {
				op := &c.pending[i]
				if op.kind == pendingInsert || op.kind == pendingUpsert {
					for j := range op.docs {
						id := op.docs[j].itemID
						if _, want := wantSet[id]; want {
							present = append(present, id)
							delete(wantSet, id)
						}
					}
				}
			}
		}
	}

	if len(present) == 0 {
		return 0, nil
	}
	c.pending = append(c.pending, pendingOp{kind: pendingDelIDs, itemIDs: present})
	if commit {
		c.commitLocked()
	}
	return len(present), nil
}

// DeleteIDs is an alias for DeleteItems.
func (c *Client) DeleteIDs(ctx context.Context, itemIDs []int64, commit bool) error {
	return c.DeleteItems(ctx, itemIDs, commit)
}

// DeleteLibrary removes all documents belonging to libraryID.
func (c *Client) DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	if libraryID <= 0 {
		return nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.staging != nil {
		c.staging.deleteLibrary(libraryID)
	} else {
		c.pending = append(c.pending, pendingOp{kind: pendingDelLib, libraryID: libraryID})
	}
	if commit {
		c.commitLocked()
	}
	return nil
}

// Commit applies buffered writes to the live in-memory index, runs compaction
// when needed, advances the read revision, and persists the disk snapshot.
func (c *Client) Commit(ctx context.Context) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.commitLocked()
	return nil
}

// CommitNoCompact applies buffered writes to the live in-memory index and
// advances the read revision without running off-lock compaction or writing
// the disk snapshot. Follow up with Commit or SetWatermark(..., commit=true)
// once a multi-page sweep completes.
func (c *Client) CommitNoCompact(ctx context.Context) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.commitIndexLocked(false)
	return nil
}

// SetWatermark records the search high-water mark and ready flag, optionally
// committing buffered writes, running compaction, and persisting the snapshot.
func (c *Client) SetWatermark(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	if lastIndexedAtMS < 0 {
		lastIndexedAtMS = 0
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if commit {
		c.commitIndexLocked(true)
	}
	prevWM, prevReady := c.PersistedWatermark()
	c.recordWatermark(lastIndexedAtMS, ready)
	c.ready.Store(ready)
	if lastIndexedAtMS != prevWM || ready != prevReady {
		c.snapshotDirty = true
	}
	if commit {
		c.maybeSaveSnapshotLocked()
	}
	return nil
}

// SetWatermarkDeferred records the search high-water mark and ready flag,
// optionally applying buffered writes without triggering full compaction or
// disk snapshot I/O. Used on intermediate pages of multi-page sweeps.
func (c *Client) SetWatermarkDeferred(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	if lastIndexedAtMS < 0 {
		lastIndexedAtMS = 0
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if commit {
		c.commitIndexLocked(false)
	}
	prevWM, prevReady := c.PersistedWatermark()
	c.recordWatermark(lastIndexedAtMS, ready)
	c.ready.Store(ready)
	if lastIndexedAtMS != prevWM || ready != prevReady {
		c.snapshotDirty = true
	}
	return nil
}

func (c *Client) commitLocked() {
	c.commitIndexLocked(true)
	c.maybeSaveSnapshotLocked()
}

func (c *Client) commitIndexLocked(allowCompact bool) {
	if c.staging != nil {
		fresh := c.staging
		c.staging = nil
		c.pending = nil
		c.deferredCompact = false
		if allowCompact {
			fresh.maybeCompact(true)
		} else if fresh.needsCompact(true) {
			c.deferredCompact = true
		}
		c.indexMu.Lock()
		c.idx = fresh
		c.indexMu.Unlock()
		c.snapshotDirty = true
		c.revision.Add(1)
		return
	}
	if len(c.pending) == 0 {
		if allowCompact && c.deferredCompact {
			c.runDeferredCompactionLocked()
			return
		}
		c.revision.Add(1)
		return
	}
	ops := c.pending
	c.pending = nil

	c.indexMu.Lock()
	beforeTombstones := len(c.idx.tombstonedSlots)
	hadLibDelete := false
	mutated := false
	for i := range ops {
		op := &ops[i]
		switch op.kind {
		case pendingInsert:
			for j := range op.docs {
				c.idx.insertTokenized(&op.docs[j], false)
				mutated = true
			}
		case pendingUpsert:
			for j := range op.docs {
				c.idx.insertTokenized(&op.docs[j], true)
				mutated = true
			}
		case pendingDelIDs:
			for _, id := range op.itemIDs {
				if c.idx.deleteItemID(id) {
					mutated = true
				}
			}
		case pendingDelLib:
			if c.idx.deleteLibrary(op.libraryID) > 0 {
				hadLibDelete = true
				mutated = true
			}
		}
	}
	if mutated {
		c.snapshotDirty = true
	}
	batchTombstones := len(c.idx.tombstonedSlots) - beforeTombstones
	forceCompact := hadLibDelete || batchTombstones >= compactBatchTombstones || c.deferredCompact
	needCompact := false
	if c.idx.needsCompact(forceCompact) {
		if c.idx.docCount == 0 {
			c.idx.resetEmpty()
			c.deferredCompact = false
		} else if allowCompact {
			needCompact = true
		} else {
			c.deferredCompact = true
		}
	} else if allowCompact {
		c.deferredCompact = false
	}
	c.indexMu.Unlock()
	c.revision.Add(1)

	if needCompact {
		c.executeOffLockCompactionLocked()
	}
}

func (c *Client) runDeferredCompactionLocked() {
	c.indexMu.Lock()
	needCompact := false
	if c.idx.needsCompact(true) {
		if c.idx.docCount == 0 {
			c.idx.resetEmpty()
			c.deferredCompact = false
		} else {
			needCompact = true
		}
	} else {
		c.deferredCompact = false
	}
	c.indexMu.Unlock()
	if needCompact {
		c.executeOffLockCompactionLocked()
	} else {
		c.revision.Add(1)
	}
}

func (c *Client) executeOffLockCompactionLocked() {
	// writeMu serializes all writers, so prepareCompaction can safely read c.idx
	// and build copy-on-write replacement slices (or a dense remapped memIndex)
	// without holding indexMu.Lock().
	plan := c.idx.prepareCompaction()
	c.indexMu.Lock()
	if plan.dense != nil {
		c.idx = plan.dense
		c.denseCompactions.Add(1)
	} else {
		c.idx.applyCompaction(plan)
	}
	c.deferredCompact = false
	c.indexMu.Unlock()
	c.compactionCount.Add(1)
	c.revision.Add(1)
}

// Search executes full-text / CJK bigram / prefix search and returns BM25-ranked
// item IDs for hydration from PostgreSQL 17.
func (c *Client) Search(ctx context.Context, q SearchQuery) ([]int64, error) {
	if err := c.checkOpen(ctx); err != nil {
		return nil, err
	}
	encoded := encodeSearchQuery(make([]byte, 0, 128), q)
	key := queryKey{
		revision: c.revision.Load(),
		query:    string(encoded),
	}
	ids, err, shared := c.reads.DoShared(ctx, key, func(_ context.Context) ([]int64, error) {
		c.indexMu.RLock()
		res := c.idx.search(q)
		c.indexMu.RUnlock()
		return res, nil
	})
	if err != nil {
		return nil, err
	}
	if shared && len(ids) > 0 {
		return slices.Clone(ids), nil
	}
	return ids, nil
}
