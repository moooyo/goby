package search

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/singleflight"
)

const (
	defaultStartupTimeout    = 10 * time.Second
	defaultRequestTimeout    = 15 * time.Second
	defaultWriterHeapMB      = 16
	defaultWriterIdleTimeout = 60 * time.Second
	defaultRestartMinBackoff = 200 * time.Millisecond
	defaultRestartMaxBackoff = 5 * time.Second
	defaultHealthyResetAfter = 30 * time.Second
	maxStderrBytes           = 64 * 1024
)

// cappedBuffer is a goroutine-safe bounded tail buffer used to capture child
// process stderr without data races or unbounded memory growth.
type cappedBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newCappedBuffer(maxBytes int) *cappedBuffer {
	if maxBytes <= 0 {
		maxBytes = maxStderrBytes
	}
	return &cappedBuffer{max: maxBytes}
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if len(p) >= b.max {
		b.buf = append(b.buf[:0], p[len(p)-b.max:]...)
		return len(p), nil
	}
	if overflow := len(b.buf) + len(p) - b.max; overflow > 0 {
		copy(b.buf, b.buf[overflow:])
		b.buf = b.buf[:len(b.buf)-overflow]
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// Config configures the resident Rust goby-search Tantivy subprocess.
type Config struct {
	BinPath           string
	IndexDir          string
	WriterHeapMB      int
	WriterIdleTimeout time.Duration
	ReadThreads       int
	StartupTimeout    time.Duration
	RestartMinBackoff time.Duration
	RestartMaxBackoff time.Duration
	HealthyResetAfter time.Duration
	OnRestart         func()
	Logger            *slog.Logger
}

type queryKey struct {
	generation, revision uint64
	op                   uint8
	query                string
}

type callResult struct {
	resp wireResponse
	err  error
}

// Client manages a resident goby-search Rust subprocess over an inherited
// anonymous AF_UNIX socketpair (fd 3) with full concurrent request multiplexing
// and automatic crash-restart supervision.
type Client struct {
	cfg    Config
	logger *slog.Logger

	lifeMu          sync.Mutex
	cmd             *exec.Cmd
	cancel          context.CancelFunc
	conn            *os.File
	started         bool
	readDone        chan struct{}
	superviseCtx    context.Context
	superviseCancel context.CancelFunc
	superviseWG     sync.WaitGroup
	restartCh       chan struct{}
	lastStartTime   time.Time
	onRestart       func()

	closed     atomic.Bool
	generation atomic.Uint64
	stderr     atomic.Pointer[cappedBuffer]

	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[uint64]chan callResult
	brokenErr error

	revision             atomic.Uint64
	reads                singleflight.Group[queryKey, wireResponse]
	seq                  atomic.Uint64
	ready                atomic.Bool
	persistedWatermarkMS atomic.Int64
	persistedReady       atomic.Bool
}

// NewClient constructs a resident Tantivy Client. Call Start before issuing queries.
func NewClient(cfg Config) *Client {
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.WriterHeapMB <= 0 {
		cfg.WriterHeapMB = defaultWriterHeapMB
	}
	if cfg.WriterIdleTimeout == 0 {
		cfg.WriterIdleTimeout = defaultWriterIdleTimeout
	}
	if cfg.RestartMinBackoff <= 0 {
		cfg.RestartMinBackoff = defaultRestartMinBackoff
	}
	if cfg.RestartMaxBackoff <= 0 {
		cfg.RestartMaxBackoff = defaultRestartMaxBackoff
	}
	if cfg.RestartMaxBackoff < cfg.RestartMinBackoff {
		cfg.RestartMaxBackoff = cfg.RestartMinBackoff
	}
	if cfg.HealthyResetAfter <= 0 {
		cfg.HealthyResetAfter = defaultHealthyResetAfter
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:       cfg,
		reads:     singleflight.Group[queryKey, wireResponse]{Timeout: defaultRequestTimeout},
		logger:    logger,
		onRestart: cfg.OnRestart,
		restartCh: make(chan struct{}, 1),
		pending:   make(map[uint64]chan callResult),
	}
}

// SetOnRestart registers a callback invoked after the supervisor automatically
// respawns a crashed goby-search subprocess and completes its hello handshake.
func (c *Client) SetOnRestart(fn func()) {
	c.lifeMu.Lock()
	c.onRestart = fn
	c.lifeMu.Unlock()
}

// Start spawns the goby-search subprocess, starts the concurrent response demuxer
// and crash-restart supervisor, and completes the hello handshake.
func (c *Client) Start(ctx context.Context) error {
	c.lifeMu.Lock()
	if c.closed.Load() {
		c.lifeMu.Unlock()
		return errors.New("search: client closed")
	}
	if c.started {
		c.lifeMu.Unlock()
		return nil
	}
	if err := c.spawnLocked(); err != nil {
		c.lifeMu.Unlock()
		return err
	}
	c.lifeMu.Unlock()

	helloCtx, helloCancel := context.WithTimeout(ctx, c.cfg.StartupTimeout)
	defer helloCancel()
	resp, err := c.call(helloCtx, wireRequest{Op: opHello})
	if err != nil {
		c.lifeMu.Lock()
		c.killLocked()
		c.lifeMu.Unlock()
		return fmt.Errorf("search: hello handshake failed: %w", err)
	}
	if resp.SchemaVersion != SchemaVersion {
		c.lifeMu.Lock()
		c.killLocked()
		c.lifeMu.Unlock()
		return fmt.Errorf("search: schema version mismatch: got %d, want %d", resp.SchemaVersion, SchemaVersion)
	}
	c.recordWatermark(resp.LastIndexedAtMS, resp.Ready)
	if resp.Ready && resp.LastIndexedAtMS > 0 {
		c.ready.Store(true)
	}

	c.lifeMu.Lock()
	if c.closed.Load() {
		c.killLocked()
		c.lifeMu.Unlock()
		return errors.New("search: client closed")
	}
	c.lastStartTime = time.Now()
	if c.superviseCancel == nil {
		supCtx, supCancel := context.WithCancel(context.Background())
		c.superviseCtx = supCtx
		c.superviseCancel = supCancel
		c.superviseWG.Add(1)
		go c.superviseLoop(supCtx)
	}
	c.pendingMu.Lock()
	broken := c.brokenErr != nil
	c.pendingMu.Unlock()
	if broken {
		select {
		case c.restartCh <- struct{}{}:
		default:
		}
	}
	c.lifeMu.Unlock()
	return nil
}

func (c *Client) spawnLocked() error {
	bin := strings.TrimSpace(c.cfg.BinPath)
	if bin == "" {
		found, err := exec.LookPath("goby-search")
		if err != nil {
			return fmt.Errorf("search: locate goby-search binary: %w", err)
		}
		bin = found
	}

	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return fmt.Errorf("search: socketpair: %w", err)
	}
	parentFile := os.NewFile(uintptr(fds[0]), "goby-search-parent")
	childFile := os.NewFile(uintptr(fds[1]), "goby-search-child")

	args := []string{
		"--writer-heap-mb", fmt.Sprintf("%d", c.cfg.WriterHeapMB),
	}
	if dir := strings.TrimSpace(c.cfg.IndexDir); dir != "" {
		args = append(args, "--index-dir", dir)
	}
	if c.cfg.WriterIdleTimeout > 0 {
		secs := int(c.cfg.WriterIdleTimeout / time.Second)
		if secs <= 0 {
			secs = 1
		}
		args = append(args, "--writer-idle-secs", fmt.Sprintf("%d", secs))
	} else if c.cfg.WriterIdleTimeout < 0 {
		args = append(args, "--writer-idle-secs", "0")
	}
	if c.cfg.ReadThreads > 0 {
		args = append(args, "--read-threads", fmt.Sprintf("%d", c.cfg.ReadThreads))
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, bin, args...)
	cmd.ExtraFiles = []*os.File{childFile} // inherited as fd 3
	stderrBuf := newCappedBuffer(maxStderrBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		procCancel()
		_ = parentFile.Close()
		_ = childFile.Close()
		return fmt.Errorf("search: start %q: %w", bin, err)
	}
	_ = childFile.Close()

	gen := c.generation.Add(1)
	c.cmd = cmd
	c.cancel = procCancel
	c.stderr.Store(stderrBuf)

	c.writeMu.Lock()
	c.conn = parentFile
	c.writeMu.Unlock()

	c.started = true
	c.readDone = make(chan struct{})

	c.pendingMu.Lock()
	c.brokenErr = nil
	c.pending = make(map[uint64]chan callResult)
	c.pendingMu.Unlock()

	// Drain any stale restart token before starting readLoop for this generation.
	select {
	case <-c.restartCh:
	default:
	}

	go c.readLoop(parentFile, stderrBuf, c.readDone, gen)
	return nil
}

func (c *Client) readLoop(conn *os.File, stderrBuf *cappedBuffer, done chan struct{}, gen uint64) {
	defer close(done)
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		resp, err := readFrame(br)
		if err != nil {
			c.failAllPending(c.wrapErrWith(err, stderrBuf))
			if !c.closed.Load() && c.generation.Load() == gen {
				select {
				case c.restartCh <- struct{}{}:
				default:
				}
			}
			return
		}
		c.pendingMu.Lock()
		ch, ok := c.pending[resp.Seq]
		if ok {
			delete(c.pending, resp.Seq)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- callResult{resp: resp}
		}
	}
}

func (c *Client) superviseLoop(supCtx context.Context) {
	defer c.superviseWG.Done()

	backoff := c.cfg.RestartMinBackoff
	for {
		select {
		case <-supCtx.Done():
			return
		case <-c.restartCh:
		}

		c.lifeMu.Lock()
		if c.closed.Load() {
			c.lifeMu.Unlock()
			return
		}
		if !c.lastStartTime.IsZero() && time.Since(c.lastStartTime) >= c.cfg.HealthyResetAfter {
			backoff = c.cfg.RestartMinBackoff
		}
		c.lifeMu.Unlock()

		for {
			timer := time.NewTimer(backoff)
			select {
			case <-supCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			c.lifeMu.Lock()
			if c.closed.Load() {
				c.lifeMu.Unlock()
				return
			}
			c.killLocked()
			spawnErr := c.spawnLocked()
			c.lifeMu.Unlock()

			if spawnErr != nil {
				c.logger.Warn("goby-search respawn failed; backing off", "err", spawnErr, "backoff", backoff)
				backoff = min(backoff*2, c.cfg.RestartMaxBackoff)
				continue
			}

			helloCtx, helloCancel := context.WithTimeout(supCtx, c.cfg.StartupTimeout)
			resp, err := c.call(helloCtx, wireRequest{Op: opHello})
			helloCancel()
			if err != nil || resp.SchemaVersion != SchemaVersion {
				if err == nil {
					err = fmt.Errorf("search: schema version mismatch: got %d, want %d", resp.SchemaVersion, SchemaVersion)
				}
				c.lifeMu.Lock()
				c.killLocked()
				closed := c.closed.Load()
				c.lifeMu.Unlock()
				if closed || supCtx.Err() != nil {
					return
				}
				c.logger.Warn("goby-search respawn handshake failed; backing off", "err", err, "backoff", backoff)
				backoff = min(backoff*2, c.cfg.RestartMaxBackoff)
				continue
			}

			c.lifeMu.Lock()
			if c.closed.Load() {
				c.killLocked()
				c.lifeMu.Unlock()
				return
			}
			c.recordWatermark(resp.LastIndexedAtMS, resp.Ready)
			c.ready.Store(resp.Ready && resp.LastIndexedAtMS > 0)
			c.lastStartTime = time.Now()
			cb := c.onRestart
			c.lifeMu.Unlock()

			c.logger.Info("goby-search subprocess restarted cleanly")
			if cb != nil {
				cb()
			}
			break
		}
	}
}

func (c *Client) failAllPending(err error) {
	c.ready.Store(false)
	c.pendingMu.Lock()
	c.brokenErr = err
	for seq, ch := range c.pending {
		ch <- callResult{err: err}
		delete(c.pending, seq)
	}
	c.pendingMu.Unlock()
}

func (c *Client) recordWatermark(lastIndexedAtMS int64, ready bool) {
	if lastIndexedAtMS < 0 {
		lastIndexedAtMS = 0
	}
	c.persistedWatermarkMS.Store(lastIndexedAtMS)
	c.persistedReady.Store(ready)
}

// PersistedWatermark returns the last watermark and ready flag reported by
// goby-search during hello, stats, or SetWatermark.
func (c *Client) PersistedWatermark() (lastIndexedAtMS int64, ready bool) {
	return c.persistedWatermarkMS.Load(), c.persistedReady.Load()
}

// SetReady marks whether the initial search sync has caught up.
func (c *Client) SetReady(ready bool) {
	c.ready.Store(ready)
}

// Ready reports whether the resident process is running and caught up.
func (c *Client) Ready() bool {
	return c.ready.Load()
}

// Stats returns live Tantivy document counts, segment counts, and persisted watermark.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	resp, err := c.call(ctx, wireRequest{Op: opStats})
	if err != nil {
		return Stats{}, err
	}
	c.recordWatermark(resp.LastIndexedAtMS, resp.Ready)
	return Stats{
		SchemaVersion:   resp.SchemaVersion,
		DocCount:        resp.DocCount,
		SegmentCount:    resp.SegmentCount,
		LastIndexedAtMS: resp.LastIndexedAtMS,
		Ready:           resp.Ready,
	}, nil
}

// Reset wipes the Tantivy index and resets the persisted watermark to (0, false).
func (c *Client) Reset(ctx context.Context) error {
	_, err := c.call(ctx, wireRequest{Op: opReset})
	if err == nil {
		c.recordWatermark(0, false)
		c.ready.Store(false)
	}
	return err
}

// InsertBatch appends documents directly without per-item delete_term tombstones.
// Intended for cold rebuilds immediately following Reset; engages the multi-thread
// bulk writer heap inside goby-search.
func (c *Client) InsertBatch(ctx context.Context, docs []Document, commit bool) error {
	if len(docs) == 0 {
		if !commit {
			return nil
		}
		_, err := c.call(ctx, wireRequest{Op: opCommit})
		return err
	}
	_, err := c.call(ctx, wireRequest{
		Op:     opInsertBatch,
		Docs:   docs,
		Commit: commit,
	})
	return err
}

// SetWatermark persists the search high-water mark and ready flag atomically in
// goby-search, optionally committing buffered writes first.
func (c *Client) SetWatermark(ctx context.Context, lastIndexedAtMS int64, ready bool, commit bool) error {
	if lastIndexedAtMS < 0 {
		lastIndexedAtMS = 0
	}
	_, err := c.call(ctx, wireRequest{
		Op:              opSetWatermark,
		LastIndexedAtMS: lastIndexedAtMS,
		Ready:           ready,
		Commit:          commit,
	})
	if err == nil {
		c.recordWatermark(lastIndexedAtMS, ready)
		c.ready.Store(ready)
	}
	return err
}

// UpsertBatch indexes or replaces docs in Tantivy, optionally committing immediately.
func (c *Client) UpsertBatch(ctx context.Context, docs []Document, commit bool) error {
	if len(docs) == 0 {
		if !commit {
			return nil
		}
		_, err := c.call(ctx, wireRequest{Op: opCommit})
		return err
	}
	_, err := c.call(ctx, wireRequest{
		Op:     opUpsertBatch,
		Docs:   docs,
		Commit: commit,
	})
	return err
}

// DeleteItems removes the specified item IDs from Tantivy.
func (c *Client) DeleteItems(ctx context.Context, itemIDs []int64, commit bool) error {
	if len(itemIDs) == 0 {
		return nil
	}
	_, err := c.call(ctx, wireRequest{
		Op:      opDeleteItems,
		ItemIDs: itemIDs,
		Commit:  commit,
	})
	return err
}

// DeleteLibrary removes all documents belonging to libraryID from Tantivy.
func (c *Client) DeleteLibrary(ctx context.Context, libraryID int64, commit bool) error {
	if libraryID <= 0 {
		return nil
	}
	_, err := c.call(ctx, wireRequest{
		Op:        opDeleteLibrary,
		LibraryID: libraryID,
		Commit:    commit,
	})
	return err
}

// Commit flushes buffered writes and reloads the Tantivy IndexReader.
func (c *Client) Commit(ctx context.Context) error {
	_, err := c.call(ctx, wireRequest{Op: opCommit})
	return err
}

// Coalesce only simultaneous static reads. Use the exact canonical binary query
// payload (including every access filter) as the singleflight key and send those
// same encoded bytes directly on the wire (zero double encoding). No result
// survives the flight; the catalog overlays each caller's playback state independently.
func (c *Client) searchCoalesced(ctx context.Context, q SearchQuery) (wireResponse, error) {
	encoded := encodeSearchQuery(make([]byte, 0, 128), q)
	key := queryKey{
		generation: c.generation.Load(),
		revision:   c.revision.Load(),
		op:         opSearch,
		query:      string(encoded),
	}
	resp, err, shared := c.reads.DoShared(ctx, key, func(work context.Context) (wireResponse, error) {
		// Own the serialized request: a canceled caller can immediately reuse its slices.
		return c.call(work, wireRequest{Op: opSearch, RawQuery: encoded})
	})
	if shared && err == nil {
		resp.ItemIDs = slices.Clone(resp.ItemIDs)
	}
	return resp, err
}

// Search executes full-text / CJK bigram / prefix search and returns BM25-ranked
// item IDs from Tantivy for fresh hydration from PostgreSQL 17.
func (c *Client) Search(ctx context.Context, q SearchQuery) ([]int64, error) {
	resp, err := c.searchCoalesced(ctx, q)
	if err != nil {
		return nil, err
	}
	return resp.ItemIDs, nil
}

// Close gracefully shuts down the resident goby-search subprocess and supervisor.
func (c *Client) Close(ctx context.Context) error {
	c.lifeMu.Lock()
	c.ready.Store(false)
	if c.closed.Swap(true) {
		c.lifeMu.Unlock()
		return nil
	}
	started := c.started
	supCancel := c.superviseCancel
	c.lifeMu.Unlock()

	if supCancel != nil {
		supCancel()
	}

	if started {
		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = c.callRaw(shutCtx, wireRequest{Op: opShutdown})
		cancel()
	}

	c.lifeMu.Lock()
	c.killLocked()
	c.lifeMu.Unlock()

	c.superviseWG.Wait()

	c.lifeMu.Lock()
	c.killLocked()
	c.lifeMu.Unlock()
	return nil
}

func (c *Client) call(ctx context.Context, req wireRequest) (wireResponse, error) {
	if c.closed.Load() {
		return wireResponse{}, errors.New("search: client closed")
	}
	c.lifeMu.Lock()
	started := c.started
	c.lifeMu.Unlock()
	if !started {
		return wireResponse{}, errors.New("search: client not started")
	}
	// Even an interrupted commit may have reloaded the reader. Never let a
	// subsequent read join a request issued before that visibility boundary.
	if req.Commit || req.Op == opCommit || req.Op == opReset {
		defer c.revision.Add(1)
	}
	return c.callRaw(ctx, req)
}

func (c *Client) callRaw(ctx context.Context, req wireRequest) (wireResponse, error) {
	seq := c.seq.Add(1)
	req.Seq = seq
	ch := make(chan callResult, 1)

	c.pendingMu.Lock()
	if c.brokenErr != nil {
		err := c.brokenErr
		c.pendingMu.Unlock()
		return wireResponse{}, err
	}
	c.pending[seq] = ch
	c.pendingMu.Unlock()

	c.writeMu.Lock()
	conn := c.conn
	var writeErr error
	if conn == nil {
		writeErr = errors.New("search: ipc connection closed")
	} else {
		writeErr = writeFrame(conn, req)
	}
	c.writeMu.Unlock()

	if writeErr != nil {
		c.pendingMu.Lock()
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		wrapped := c.wrapErr(writeErr)
		c.failAllPending(wrapped)
		return wireResponse{}, wrapped
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRequestTimeout)
		defer cancel()
	}

	select {
	case res := <-ch:
		if res.err != nil {
			return wireResponse{}, res.err
		}
		if !res.resp.OK {
			return wireResponse{}, fmt.Errorf("search: remote error on %s: %s", opName(req.Op), res.resp.Error)
		}
		return res.resp, nil
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, seq)
		c.pendingMu.Unlock()
		return wireResponse{}, ctx.Err()
	}
}

func (c *Client) wrapErr(err error) error {
	return c.wrapErrWith(err, c.stderr.Load())
}

func (c *Client) wrapErrWith(err error, stderrBuf *cappedBuffer) error {
	if stderrBuf != nil {
		if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
			return fmt.Errorf("%w (stderr: %s)", err, msg)
		}
	}
	return err
}

func (c *Client) killLocked() {
	// Advance generation before closing the socket so an intentional kill never
	// emits a spurious restart signal from the exiting readLoop.
	c.generation.Add(1)

	c.writeMu.Lock()
	conn := c.conn
	c.conn = nil
	c.writeMu.Unlock()

	if conn != nil {
		_ = conn.Close()
	}
	if c.readDone != nil {
		<-c.readDone
		c.readDone = nil
	}
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	if c.cmd != nil {
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.started = false
}
