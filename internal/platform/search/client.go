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
	StartupTimeout time.Duration
	Logger         *slog.Logger
}

// Client manages a single resident goby-search Rust subprocess communicating
// over an inherited anonymous AF_UNIX socketpair (fd 3).
type Client struct {
	cfg    Config
	logger *slog.Logger

	mu      sync.Mutex
	cmd     *exec.Cmd
	cancel  context.CancelFunc
	conn    *os.File
	reader  *bufio.Reader
	stderr  *bytes.Buffer
	started bool
	closed  bool
	seq     atomic.Uint64
	ready   atomic.Bool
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
		cfg:    cfg,
		logger: logger,
	}
}

// Start spawns the goby-search subprocess and completes the hello handshake.
func (c *Client) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("search: client closed")
	}
	if c.started {
		return nil
	}
	return c.spawnLocked(ctx)
}

func (c *Client) spawnLocked(ctx context.Context) error {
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
	// Parent closes its duplicate of child fd after fork.
	_ = childFile.Close()

	c.cmd = cmd
	c.cancel = procCancel
	c.conn = parentFile
	c.reader = bufio.NewReaderSize(parentFile, 64*1024)
	c.stderr = &stderrBuf
	c.started = true

	helloCtx, helloCancel := context.WithTimeout(ctx, c.cfg.StartupTimeout)
	defer helloCancel()
	resp, err := c.roundTripLocked(helloCtx, wireRequest{
		Op:  "hello",
		Seq: c.seq.Add(1),
	})
	if err != nil {
		c.killLocked()
		return fmt.Errorf("search: hello handshake failed: %w", err)
	}
	if resp.SchemaVersion != SchemaVersion {
		c.killLocked()
		return fmt.Errorf("search: schema version mismatch: got %d, want %d", resp.SchemaVersion, SchemaVersion)
	}
	return nil
}

// SetReady marks whether the initial cold index build has finished.
func (c *Client) SetReady(ready bool) {
	c.ready.Store(ready)
}

// Ready reports whether the resident process is running and has finished initial sync.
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

// Search executes full-text / CJK bigram / prefix search and returns ordered item IDs.
func (c *Client) Search(ctx context.Context, q SearchQuery) ([]int64, error) {
	resp, err := c.call(ctx, wireRequest{
		Op:    "search",
		Query: q,
	})
	if err != nil {
		return nil, err
	}
	return resp.ItemIDs, nil
}

// QueryGrid executes multi-facet filtering, sorting, and pagination, returning
// the page's ordered item IDs and exact total match count.
func (c *Client) QueryGrid(ctx context.Context, q GridQuery) ([]int64, int, error) {
	resp, err := c.call(ctx, wireRequest{
		Op:    "query_grid",
		Query: q,
	})
	if err != nil {
		return nil, 0, err
	}
	return resp.ItemIDs, resp.Total, nil
}

// Close gracefully shuts down the resident goby-search subprocess.
func (c *Client) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ready.Store(false)
	if c.closed {
		return nil
	}
	c.closed = true
	if !c.started {
		return nil
	}

	shutCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = c.roundTripLocked(shutCtx, wireRequest{
		Op:  "shutdown",
		Seq: c.seq.Add(1),
	})
	c.killLocked()
	return nil
}

func (c *Client) call(ctx context.Context, req wireRequest) (wireResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return wireResponse{}, errors.New("search: client closed")
	}
	if !c.started {
		return wireResponse{}, errors.New("search: client not started")
	}
	req.Seq = c.seq.Add(1)
	resp, err := c.roundTripLocked(ctx, req)
	if err != nil {
		c.ready.Store(false)
		return wireResponse{}, err
	}
	return resp, nil
}

func (c *Client) roundTripLocked(ctx context.Context, req wireRequest) (wireResponse, error) {
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = time.Now().Add(defaultRequestTimeout)
	}
	_ = c.conn.SetDeadline(deadline)
	defer func() { _ = c.conn.SetDeadline(time.Time{}) }()

	if err := writeFrame(c.conn, req); err != nil {
		return wireResponse{}, c.wrapErrLocked(err)
	}
	resp, err := readFrame(c.reader)
	if err != nil {
		return wireResponse{}, c.wrapErrLocked(err)
	}
	if !resp.OK {
		return wireResponse{}, fmt.Errorf("search: remote error on %s: %s", req.Op, resp.Error)
	}
	return resp, nil
}

func (c *Client) wrapErrLocked(err error) error {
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
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	if c.cmd != nil {
		_ = c.cmd.Wait()
		c.cmd = nil
	}
	c.reader = nil
	c.started = false
}
