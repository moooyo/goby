package search

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

const defaultCoalesceTimeout = 15 * time.Second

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

	writeMu sync.Mutex
	pending []pendingOp

	indexMu sync.RWMutex
	idx     *memIndex

	revision             atomic.Uint64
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
func (c *Client) Start(_ context.Context) error {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.closed.Load() {
		return errors.New("search: client closed")
	}
	c.started = true
	return nil
}

// Close marks the client closed and releases the in-memory index.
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
	c.pending = nil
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

	c.pending = nil
	c.indexMu.Lock()
	c.idx = newMemIndex(0)
	c.indexMu.Unlock()

	c.revision.Add(1)
	c.recordWatermark(0, false)
	c.ready.Store(false)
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

// InsertBatch buffers documents for bulk cold rebuilds without touching reader locks.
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
		c.pending = append(c.pending, pendingOp{kind: pendingInsert, docs: toks})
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
		c.pending = append(c.pending, pendingOp{kind: pendingUpsert, docs: toks})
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
	ids := slices.Clone(itemIDs)
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.pending = append(c.pending, pendingOp{kind: pendingDelIDs, itemIDs: ids})
	if commit {
		c.commitLocked()
	}
	return nil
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
	c.pending = append(c.pending, pendingOp{kind: pendingDelLib, libraryID: libraryID})
	if commit {
		c.commitLocked()
	}
	return nil
}

// Commit applies buffered writes to the live in-memory index and advances the read revision.
func (c *Client) Commit(ctx context.Context) error {
	if err := c.checkOpen(ctx); err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.commitLocked()
	return nil
}

// SetWatermark records the search high-water mark and ready flag, optionally
// committing buffered writes first.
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
		c.commitLocked()
	}
	c.recordWatermark(lastIndexedAtMS, ready)
	c.ready.Store(ready)
	return nil
}

func (c *Client) commitLocked() {
	if len(c.pending) == 0 {
		c.revision.Add(1)
		return
	}
	ops := c.pending
	c.pending = nil

	// Fast off-lock bulk build path: when the live index is currently empty (e.g.
	// immediately after Reset during FullRebuild) and all pending ops are pure
	// inserts, construct the entire memIndex without blocking concurrent readers
	// and publish via a single pointer swap.
	c.indexMu.RLock()
	emptyLive := c.idx.docCount == 0
	c.indexMu.RUnlock()

	if emptyLive {
		pureInserts := true
		totalDocs := 0
		for i := range ops {
			if ops[i].kind != pendingInsert && ops[i].kind != pendingUpsert {
				pureInserts = false
				break
			}
			totalDocs += len(ops[i].docs)
		}
		if pureInserts {
			fresh := newMemIndex(totalDocs)
			for i := range ops {
				replace := ops[i].kind == pendingUpsert
				for j := range ops[i].docs {
					fresh.insertTokenized(&ops[i].docs[j], replace)
				}
			}
			c.indexMu.Lock()
			c.idx = fresh
			c.indexMu.Unlock()
			c.revision.Add(1)
			return
		}
	}

	c.indexMu.Lock()
	for i := range ops {
		op := &ops[i]
		switch op.kind {
		case pendingInsert:
			for j := range op.docs {
				c.idx.insertTokenized(&op.docs[j], false)
			}
		case pendingUpsert:
			for j := range op.docs {
				c.idx.insertTokenized(&op.docs[j], true)
			}
		case pendingDelIDs:
			for _, id := range op.itemIDs {
				c.idx.deleteItemID(id)
			}
		case pendingDelLib:
			c.idx.deleteLibrary(op.libraryID)
		}
	}
	c.indexMu.Unlock()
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
