package search

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	defaultStartupTimeout = 10 * time.Second
	defaultRequestTimeout = 15 * time.Second
	defaultWriterHeapMB   = 32
)

// Config configures the resident Rust goby-search Tantivy subprocess.
type Config struct {
	BinPath        string
	IndexDir       string
	WriterHeapMB   int
	ReadThreads    int
	StartupTimeout time.Duration
	Logger         *slog.Logger
}

type callResult struct {
	resp wireResponse
	err  error
}

// Client manages a resident goby-search Rust subprocess over an inherited
// anonymous AF_UNIX socketpair (fd 3) with full concurrent request multiplexing:
// writes serialize only the frame emission while a background readLoop demuxes
// responses by seq across all concurrent callers.
type Client struct {
	cfg    Config
	logger *slog.Logger

	lifeMu   sync.Mutex
	cmd      *exec.Cmd
	cancel   context.CancelFunc
	conn     *os.File
	stderr   *bytes.Buffer
	started  bool
	closed   bool
	readDone chan struct{}

	writeMu   sync.Mutex
	pendingMu sync.Mutex
	pending   map[uint64]chan callResult
	brokenErr error

	seq   atomic.Uint64
	ready atomic.Bool
}

// NewClient constructs a resident Tantivy Client. Call Start before issuing queries.
func NewClient(cfg Config) *Client {
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.WriterHeapMB <= 0 {
		cfg.WriterHeapMB = defaultWriterHeapMB
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Client{
		cfg:     cfg,
		logger:  logger,
		pending: make(map[uint64]chan callResult),
	}
}

// IndexDir returns the configured persistent index directory (empty for in-RAM mode).
func (c *Client) IndexDir() string {
	return strings.TrimSpace(c.cfg.IndexDir)
}

// Start spawns the goby-search subprocess, starts the concurrent response demuxer,
// and completes the hello handshake.
func (c *Client) Start(ctx context.Context) error {
	c.lifeMu.Lock()
	if c.closed {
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
	resp, err := c.call(helloCtx, wireRequest{Op: "hello"})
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
	if c.cfg.ReadThreads > 0 {
		args = append(args, "--read-threads", fmt.Sprintf("%d", c.cfg.ReadThreads))
	}
	if dir := strings.TrimSpace(c.cfg.IndexDir); dir != "" {
		args = append(args, "--index-dir", dir)
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, bin, args...)
	cmd.ExtraFiles = []*os.File{childFile} // inherited as fd 3
	var stderrBuf bytes.Buffer
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		procCancel()
		_ = parentFile.Close()
		_ = childFile.Close()
		return fmt.Errorf("search: start %q: %w", bin, err)
	}
	_ = childFile.Close()

	c.cmd = cmd
	c.cancel = procCancel
	c.conn = parentFile
	c.stderr = &stderrBuf
	c.started = true
	c.readDone = make(chan struct{})

	c.pendingMu.Lock()
	c.brokenErr = nil
	c.pending = make(map[uint64]chan callResult)
	c.pendingMu.Unlock()

	go c.readLoop(parentFile, c.readDone)
	return nil
}

func (c *Client) readLoop(conn *os.File, done chan struct{}) {
	defer close(done)
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		resp, err := readFrame(br)
		if err != nil {
			c.failAllPending(c.wrapErr(err))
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

// SetReady marks whether the initial search_seq sync has caught up.
func (c *Client) SetReady(ready bool) {
	c.ready.Store(ready)
}

// Ready reports whether the resident process is running and caught up.
func (c *Client) Ready() bool {
	return c.ready.Load()
}

// Stats returns live Tantivy document and segment counts.
func (c *Client) Stats(ctx context.Context) (Stats, error) {
	resp, err := c.call(ctx, wireRequest{Op: "stats"})
	if err != nil {
		return Stats{}, err
	}
	return Stats{
		SchemaVersion: resp.SchemaVersion,
		DocCount:      resp.DocCount,
		SegmentCount:  resp.SegmentCount,
	}, nil
}

// Reset clears all indexed documents from Tantivy.
func (c *Client) Reset(ctx context.Context) error {
	_, err := c.call(ctx, wireRequest{Op: "reset"})
	return err
}

// UpsertBatch indexes or replaces docs in Tantivy, optionally committing immediately.
func (c *Client) UpsertBatch(ctx context.Context, docs []Document, commit bool) error {
	if len(docs) == 0 {
		if !commit {
			return nil
		}
		_, err := c.call(ctx, wireRequest{Op: "commit"})
		return err
	}
	_, err := c.call(ctx, wireRequest{
		Op:     "upsert_batch",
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
		Op:      "delete_items",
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
		Op:        "delete_library",
		LibraryID: libraryID,
		Commit:    commit,
	})
	return err
}

// Commit flushes buffered writes and reloads the Tantivy IndexReader.
func (c *Client) Commit(ctx context.Context) error {
	_, err := c.call(ctx, wireRequest{Op: "commit"})
	return err
}

// Search executes full-text / CJK bigram / prefix search and returns stored
// static Summary projections directly from Tantivy (zero PG static JOINs).
func (c *Client) Search(ctx context.Context, q SearchQuery) ([]Summary, error) {
	resp, err := c.call(ctx, wireRequest{
		Op:    "search",
		Query: q,
	})
	if err != nil {
		return nil, err
	}
	return resp.Summaries, nil
}

// QueryGrid executes multi-facet filtering, sorting, and pagination, returning
// stored static Summary projections and the exact total match count.
func (c *Client) QueryGrid(ctx context.Context, q GridQuery) ([]Summary, int, error) {
	resp, err := c.call(ctx, wireRequest{
		Op:    "query_grid",
		Query: q,
	})
	if err != nil {
		return nil, 0, err
	}
	return resp.Summaries, resp.Total, nil
}

// Close gracefully shuts down the resident goby-search subprocess.
func (c *Client) Close(ctx context.Context) error {
	c.lifeMu.Lock()
	c.ready.Store(false)
	if c.closed {
		c.lifeMu.Unlock()
		return nil
	}
	c.closed = true
	started := c.started
	c.lifeMu.Unlock()

	if started {
		shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, _ = c.callRaw(shutCtx, wireRequest{Op: "shutdown"})
		cancel()
	}

	c.lifeMu.Lock()
	c.killLocked()
	c.lifeMu.Unlock()
	return nil
}

func (c *Client) call(ctx context.Context, req wireRequest) (wireResponse, error) {
	c.lifeMu.Lock()
	closed := c.closed
	started := c.started
	c.lifeMu.Unlock()
	if closed {
		return wireResponse{}, errors.New("search: client closed")
	}
	if !started {
		return wireResponse{}, errors.New("search: client not started")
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
		c.failAllPending(c.wrapErr(writeErr))
		return wireResponse{}, c.wrapErr(writeErr)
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
			return wireResponse{}, fmt.Errorf("search: remote error on %s: %s", req.Op, res.resp.Error)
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
	if c.stderr != nil {
		if msg := strings.TrimSpace(c.stderr.String()); msg != "" {
			return fmt.Errorf("%w (stderr: %s)", err, msg)
		}
	}
	return err
}

func (c *Client) killLocked() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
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
