package gpupool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

const (
	// DefaultPoolSize aligns default warm helper capacity with concurrent
	// interactive transcoding workloads while elastic reaping (MinWarmProcs=1)
	// keeps idle memory bounded to a single warm process.
	DefaultPoolSize           = 4
	DefaultMaxJobsPerHelper   = 256
	defaultStartupTimeout     = 10 * time.Second
	defaultCancelTimeout      = 1 * time.Second
	defaultInputPumpDrainWait = 50 * time.Millisecond
	defaultAcquireWait        = 250 * time.Millisecond
	defaultAffinityGraceWait  = 15 * time.Millisecond
	defaultRespawnBaseBackoff = 25 * time.Millisecond
	defaultRespawnMaxBackoff  = 30 * time.Second
	defaultSpawnFailCooldown  = 250 * time.Millisecond
	maxIdleReapInterval       = 15 * time.Second
	minIdleReapInterval       = 20 * time.Millisecond
	inputChunkBytes           = 64 << 10
	ctrlMsgBufferSize         = 32
	maxStderrCaptureBytes     = 16 << 10
)

// ErrFallbackRequired indicates that a job could not be executed by the warm
// media helper pool (helper absent, busy, or declined with FallbackOK before
// emitting any output or consuming input).
var ErrFallbackRequired = errors.New("gpupool: helper unavailable or declined")

// FallbackError wraps a reason with ErrFallbackRequired so callers can match
// errors.Is(err, gpupool.ErrFallbackRequired) while preserving diagnostics.
type FallbackError struct {
	Reason string
}

func (e FallbackError) Error() string {
	if e.Reason == "" {
		return ErrFallbackRequired.Error()
	}
	return fmt.Sprintf("%s: %s", ErrFallbackRequired.Error(), e.Reason)
}

func (e FallbackError) Unwrap() error { return ErrFallbackRequired }

// JobError carries a deterministic non-fallback error code and message emitted
// by goby-gpu-helper (e.g. code="unsupported" for non-indexable media).
type JobError struct {
	Code    string
	Message string
}

func (e JobError) Error() string {
	return fmt.Sprintf("gpu helper job error (%s): %s", e.Code, e.Message)
}

// Config configures a persistent resident goby-gpu-helper Pool communicating
// over an inherited anonymous AF_UNIX socketpair with SCM_RIGHTS fd passing.
type Config struct {
	HelperBin  string
	HelperArgs []string
	Lane       string
	PoolSize   int
	// MinWarmProcs is the minimum number of resident helper processes kept warm
	// at idle when elastic scaling is enabled (IdleReapTimeout > 0 or
	// MinWarmProcs > 0). When both MinWarmProcs <= 0 and IdleReapTimeout <= 0,
	// all PoolSize processes are spawned eagerly and never reaped.
	MinWarmProcs int
	// IdleReapTimeout enables elastic on-demand scaling: Startup only spawns
	// MinWarmProcs helpers (which may be 0 for scale-to-zero), additional
	// helpers up to PoolSize spawn on demand when jobs arrive, and idle helpers
	// above MinWarmProcs are gracefully retired after IdleReapTimeout.
	IdleReapTimeout    time.Duration
	MaxJobsPerHelper   int
	StartupTimeout     time.Duration
	CancelTimeout      time.Duration
	AcquireWait        time.Duration
	RespawnBaseBackoff time.Duration
	RespawnMaxBackoff  time.Duration
	CacheDir           string
	Hardware           ffmpeg.HardwareMatrix
	Logger             *slog.Logger
}

// Stats exposes live operational metrics for a persistent GPU helper Pool.
type Stats struct {
	Enabled         bool   `json:"enabled"`
	Lane            string `json:"lane,omitempty"`
	PoolSize        int    `json:"pool_size"`
	HelperProcesses int    `json:"helper_processes,omitempty"`
	WarmReady       int    `json:"warm_ready"`
	Busy            int    `json:"busy"`
	JobsServed      int64  `json:"jobs_served"`
	FallbackJobs    int64  `json:"fallback_jobs"`
	FastCancels     int64  `json:"fast_cancels"`
	Respawns        int64  `json:"respawns"`
	SessionHits     int64  `json:"session_hits"`
	SessionMisses   int64  `json:"session_misses"`
	ShadersWarmed   int    `json:"shaders_warmed"`
	CacheDir        string `json:"cache_dir,omitempty"`
}

// Pool manages resident goby-gpu-helper subprocesses that keep GPU device
// contexts, Vulkan derivations, shader caches, decoder surface pools,
// stream-scoped AVFilterGraphs, and stateful StreamSessions warm across jobs
// and seeks, with multi-session micro-sharding and session-pinned LRU acquisition.
type Pool struct {
	cfg      Config
	cacheDir string
	cacheEnv []string

	idleMu       sync.Mutex
	idleList     []*helperSlot // LRU ordered: index 0 = oldest, len-1 = most recently used
	busyByStream map[string]*helperSlot
	idleWake     chan struct{} // closed and replaced under idleMu whenever idleList changes

	mu                 sync.Mutex
	started            bool
	closed             bool
	minWarmProcs       int
	spawning           int
	spawnCooldownUntil time.Time
	allHelpers         map[*warmHelper]struct{}

	poolCtx    context.Context
	poolCancel context.CancelFunc
	bgWG       sync.WaitGroup

	jobSeq        atomic.Uint64
	busy          atomic.Int64
	waiting       atomic.Int64
	jobsServed    atomic.Int64
	fallbackJobs  atomic.Int64
	fastCancels   atomic.Int64
	respawns      atomic.Int64
	sessionHits   atomic.Int64
	sessionMisses atomic.Int64
	shadersWarmed atomic.Int32
	lastHelperPID atomic.Int64
}

type helperReadResult struct {
	msg helperwire.Message
	fds []*os.File
	err error
}

// helperSlot represents one concurrent session slot hosted by a resident
// warmHelper subprocess. Multiple slots share a single OS PID and warm GPU
// device context while keeping independent stream_key affinity.
type helperSlot struct {
	helper          *warmHelper
	lastStreamKey   string // protected by Pool.idleMu
	activeStreamKey string // protected by Pool.idleMu
}

type warmHelper struct {
	cmd        *exec.Cmd
	procCancel context.CancelFunc

	conn   *helperwire.Conn
	stderr *syncLimitedBuffer

	readyCh   chan helperReadResult
	pendingMu sync.Mutex
	pending   map[uint64]chan helperReadResult
	readDead  bool
	readErr   error

	stopRead chan struct{}
	waitDone chan struct{}
	waitErr  error

	pid   int
	ready helperwire.ReadyPayload

	stateMu    sync.Mutex
	activeJobs int
	jobsServed int
	lastUsedAt time.Time
	draining   bool
	respawned  bool
	retired    bool

	stopOnce  sync.Once
	killOnce  sync.Once
	closeOnce sync.Once
}

type syncLimitedBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func (b *syncLimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		_, _ = b.buf.Write(p)
	}
	return n, nil
}

func (b *syncLimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type trackingOutputReader struct {
	r       io.Reader
	emitted *atomic.Bool
	hitEOF  *atomic.Bool
}

func (t *trackingOutputReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.emitted.Store(true)
	}
	if errors.Is(err, io.EOF) {
		t.hitEOF.Store(true)
	}
	return n, err
}

// New constructs a Pool with safe defaults and prepares its persistent GPU
// shader cache directory. Each slot is backed by its own isolated resident
// helper process (`1 Process = 1 Fault Domain`).
func New(cfg Config) *Pool {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = DefaultPoolSize
	}
	if cfg.MaxJobsPerHelper <= 0 {
		cfg.MaxJobsPerHelper = DefaultMaxJobsPerHelper
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultStartupTimeout
	}
	if cfg.CancelTimeout <= 0 {
		cfg.CancelTimeout = defaultCancelTimeout
	}
	if cfg.AcquireWait <= 0 {
		cfg.AcquireWait = defaultAcquireWait
	}
	if cfg.RespawnBaseBackoff <= 0 {
		cfg.RespawnBaseBackoff = defaultRespawnBaseBackoff
	}
	if cfg.RespawnMaxBackoff <= 0 {
		cfg.RespawnMaxBackoff = defaultRespawnMaxBackoff
	}
	if cfg.RespawnMaxBackoff < cfg.RespawnBaseBackoff {
		cfg.RespawnMaxBackoff = cfg.RespawnBaseBackoff
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	cfg.Lane = strings.TrimSpace(cfg.Lane)
	if cfg.Lane == "" {
		cfg.Lane = helperwire.LaneInteractive
	}
	cfg.HelperBin = strings.TrimSpace(cfg.HelperBin)
	cfg.HelperArgs = append([]string(nil), cfg.HelperArgs...)

	resolvedDir, cacheEnv, err := PrepareGPUCacheEnv(cfg.CacheDir)
	if err != nil {
		cfg.Logger.Warn("failed to prepare GPU shader cache directory", "dir", cfg.CacheDir, "err", err)
	}

	minWarm := cfg.PoolSize
	if cfg.IdleReapTimeout > 0 || cfg.MinWarmProcs > 0 {
		minWarm = cfg.MinWarmProcs
		if minWarm < 0 {
			minWarm = 0
		}
		if minWarm > cfg.PoolSize {
			minWarm = cfg.PoolSize
		}
	}

	poolCtx, poolCancel := context.WithCancel(context.Background())
	return &Pool{
		cfg:          cfg,
		minWarmProcs: minWarm,
		cacheDir:     resolvedDir,
		cacheEnv:     cacheEnv,
		idleList:     make([]*helperSlot, 0, cfg.PoolSize),
		busyByStream: make(map[string]*helperSlot, cfg.PoolSize),
		idleWake:     make(chan struct{}),
		allHelpers:   make(map[*warmHelper]struct{}, cfg.PoolSize),
		poolCtx:      poolCtx,
		poolCancel:   poolCancel,
	}
}

func (p *Pool) maxSlots() int {
	return p.cfg.PoolSize
}

// SetWarmupResult records shader warmup statistics reported by WarmupGPUCaches.
func (p *Pool) SetWarmupResult(res WarmupResult) {
	p.shadersWarmed.Store(int32(res.ShadersWarmed))
	if res.CacheDir != "" {
		p.mu.Lock()
		p.cacheDir = res.CacheDir
		p.mu.Unlock()
	}
}

// RecordFallback increments the fallback job counter when a caller bypasses the
// pool before invoking RunJob (for example after an explicit pre-check).
func (p *Pool) RecordFallback() {
	p.fallbackJobs.Add(1)
}

// CacheDir returns the resolved GPU shader cache directory.
func (p *Pool) CacheDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cacheDir
}

// CacheEnv returns a copy of the GPU shader cache environment overlay.
func (p *Pool) CacheEnv() []string {
	return append([]string(nil), p.cacheEnv...)
}

// Lane returns the lane identifier configured for this pool.
func (p *Pool) Lane() string {
	return p.cfg.Lane
}

// Enabled reports whether the pool has a configured helper binary.
func (p *Pool) Enabled() bool {
	return p.cfg.HelperBin != ""
}

// Hardware returns the hardware matrix bound to this pool.
func (p *Pool) Hardware() ffmpeg.HardwareMatrix {
	return p.cfg.Hardware
}

// Stats returns a point-in-time snapshot of warm pool utilization and counters.
func (p *Pool) Stats() Stats {
	p.mu.Lock()
	cacheDir := p.cacheDir
	helperProcs := len(p.allHelpers)
	p.mu.Unlock()
	p.idleMu.Lock()
	warmReady := len(p.idleList)
	p.idleMu.Unlock()
	return Stats{
		Enabled:         p.cfg.HelperBin != "",
		Lane:            p.cfg.Lane,
		PoolSize:        p.maxSlots(),
		HelperProcesses: helperProcs,
		WarmReady:       warmReady,
		Busy:            int(p.busy.Load()),
		JobsServed:      p.jobsServed.Load(),
		FallbackJobs:    p.fallbackJobs.Load(),
		FastCancels:     p.fastCancels.Load(),
		Respawns:        p.respawns.Load(),
		SessionHits:     p.sessionHits.Load(),
		SessionMisses:   p.sessionMisses.Load(),
		ShadersWarmed:   int(p.shadersWarmed.Load()),
		CacheDir:        cacheDir,
	}
}

// LastHelperPID returns the OS PID of the most recent resident helper that
// handled a job, or 0 if no helper job has run yet.
func (p *Pool) LastHelperPID() int {
	return int(p.lastHelperPID.Load())
}

// ActiveHelperPIDs returns the OS PIDs of all currently registered resident helpers.
func (p *Pool) ActiveHelperPIDs() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	pids := make([]int, 0, len(p.allHelpers))
	for h := range p.allHelpers {
		pids = append(pids, h.pid)
	}
	return pids
}

// Start spawns PoolSize resident helper subprocesses in parallel, establishes
// an inherited AF_UNIX socketpair per helper, sends op:"hello" with the lane
// and hardware capability flags, and waits for each helper to reply op:"ready".
// When HelperBin is empty, Start is a no-op.
func (p *Pool) Start(ctx context.Context) error {
	if p.cfg.HelperBin == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if p.started || p.closed {
		p.mu.Unlock()
		return nil
	}
	p.started = true
	p.mu.Unlock()

	var (
		wg      sync.WaitGroup
		errMu   sync.Mutex
		errs    []error
		spawned int
	)

	for i := 0; i < p.minWarmProcs; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			h, err := p.spawnHelper(ctx)
			if err != nil {
				errMu.Lock()
				errs = append(errs, fmt.Errorf("slot %d: %w", slot, err))
				errMu.Unlock()
				return
			}
			if !p.addIdleHelper(h) {
				h.shutdown(p.cfg.CancelTimeout)
				return
			}
			errMu.Lock()
			spawned++
			errMu.Unlock()
			p.cfg.Logger.Info("warm GPU helper ready",
				"lane", p.cfg.Lane,
				"slot", slot,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_device", h.ready.HWDevice,
				"hw_context_warm", h.ready.HWContextWarm,
			)
		}(i)
	}
	wg.Wait()

	if p.minWarmProcs > 0 && len(errs) > 0 && spawned == 0 {
		return errors.Join(errs...)
	}
	if len(errs) > 0 {
		p.cfg.Logger.Warn("warm GPU helper pool started partially; scheduling background recovery for missing slots",
			"lane", p.cfg.Lane,
			"ready", spawned,
			"target", p.minWarmProcs,
			"missing", len(errs),
			"err", errors.Join(errs...),
		)
		for range errs {
			p.bgWG.Add(1)
			go func() {
				defer p.bgWG.Done()
				p.respawnOne()
			}()
		}
	}
	if p.cfg.IdleReapTimeout > 0 {
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			p.reapIdleHelpersLoop()
		}()
	}
	return nil
}

// Close sends op:"shutdown" to all idle helpers, kills any stragglers after
// ctx or CancelTimeout expires, and waits for all background helper goroutines.
func (p *Pool) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()

	p.poolCancel()

	var shutdownWG sync.WaitGroup
	p.idleMu.Lock()
	p.idleList = p.idleList[:0]
	p.notifyIdleLocked()
	p.idleMu.Unlock()

	for _, h := range p.snapshotHelpers() {
		if h == nil {
			continue
		}
		h.stateMu.Lock()
		h.draining = true
		active := h.activeJobs
		if active == 0 && !h.retired {
			h.retired = true
		} else {
			h.stateMu.Unlock()
			continue
		}
		h.stateMu.Unlock()

		p.unregisterHelper(h)
		shutdownWG.Add(1)
		go func(helper *warmHelper) {
			defer shutdownWG.Done()
			helper.shutdown(p.shutdownTimeoutFor(ctx))
		}(h)
	}

	bgDone := make(chan struct{})
	go func() {
		shutdownWG.Wait()
		p.bgWG.Wait()
		close(bgDone)
	}()

	select {
	case <-bgDone:
	case <-ctx.Done():
		for _, h := range p.snapshotHelpers() {
			h.kill()
			p.unregisterHelper(h)
		}
		<-bgDone
		return ctx.Err()
	}

	remaining := p.snapshotHelpers()
	if len(remaining) > 0 {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for len(remaining) > 0 {
			select {
			case <-ctx.Done():
				for _, h := range remaining {
					h.kill()
					p.unregisterHelper(h)
				}
				return ctx.Err()
			case <-ticker.C:
				remaining = p.snapshotHelpers()
			}
		}
	}
	return nil
}

func (p *Pool) shutdownTimeoutFor(ctx context.Context) time.Duration {
	timeout := p.cfg.CancelTimeout
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem < timeout {
			if rem <= 0 {
				return 10 * time.Millisecond
			}
			return rem
		}
	}
	return timeout
}

func (p *Pool) spawnHelper(ctx context.Context) (*warmHelper, error) {
	parentConn, childFile, err := helperwire.NewSocketPair()
	if err != nil {
		return nil, err
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, p.cfg.HelperBin, p.cfg.HelperArgs...)
	cmd.ExtraFiles = []*os.File{childFile}
	if len(p.cacheEnv) > 0 {
		cmd.Env = MergeEnv(os.Environ(), p.cacheEnv)
	}
	cmd.Stdout = io.Discard
	stderrBuf := &syncLimitedBuffer{limit: maxStderrCaptureBytes}
	cmd.Stderr = stderrBuf

	startErr := cmd.Start()
	_ = childFile.Close()
	if startErr != nil {
		procCancel()
		_ = parentConn.Close()
		return nil, fmt.Errorf("start helper %q: %w", p.cfg.HelperBin, startErr)
	}

	procDone := make(chan struct{})
	var procWaitErr error
	go func() {
		procWaitErr = cmd.Wait()
		close(procDone)
	}()

	h := &warmHelper{
		cmd:        cmd,
		procCancel: procCancel,
		conn:       parentConn,
		stderr:     stderrBuf,
		readyCh:    make(chan helperReadResult, 1),
		pending:    make(map[uint64]chan helperReadResult, 1),
		stopRead:   make(chan struct{}),
		waitDone:   make(chan struct{}),
		pid:        cmd.Process.Pid,
		lastUsedAt: time.Now(),
	}

	var readWG sync.WaitGroup
	readWG.Add(1)
	go func() {
		defer readWG.Done()
		h.readLoop()
	}()
	go func() {
		<-procDone
		h.waitErr = procWaitErr
		h.closeConn()
		readWG.Wait()
		h.procCancel()
		close(h.waitDone)
	}()

	xdgCacheDir := ""
	if p.cacheDir != "" {
		xdgCacheDir = filepath.Join(p.cacheDir, "xdg_cache")
	}
	hello := helperwire.Message{
		Op:                      helperwire.OpHello,
		Lane:                    p.cfg.Lane,
		HWBackend:               p.cfg.Hardware.Backend,
		HWDevice:                p.cfg.Hardware.DevicePath,
		CacheDir:                xdgCacheDir,
		VAAPIVulkanReverseHWMap: p.cfg.Hardware.Filters.VAAPIVulkanReverseHWMap,
		MaxConcurrentJobs:       1,
	}
	if err := h.conn.Send(hello); err != nil {
		h.kill()
		return nil, fmt.Errorf("send helper hello: %w", err)
	}

	timer := time.NewTimer(p.cfg.StartupTimeout)
	defer timer.Stop()

	select {
	case res, ok := <-h.readyCh:
		closeFiles(res.fds)
		if !ok || res.err != nil {
			h.kill()
			if msg := strings.TrimSpace(h.stderr.String()); msg != "" {
				return nil, fmt.Errorf("helper exited before ready: %v (stderr: %s)", res.err, msg)
			}
			return nil, fmt.Errorf("helper exited before ready: %v", res.err)
		}
		if res.msg.Op != helperwire.OpReady {
			h.kill()
			return nil, fmt.Errorf("expected op %q, got %q", helperwire.OpReady, res.msg.Op)
		}
		ready := res.msg.ReadyPayload()
		h.ready = ready
		if ready.PID > 0 {
			h.pid = ready.PID
		}
		return h, nil

	case <-timer.C:
		h.kill()
		return nil, fmt.Errorf("helper startup timed out after %s", p.cfg.StartupTimeout)

	case <-ctx.Done():
		h.kill()
		return nil, ctx.Err()
	}
}

func (h *warmHelper) registerJob(seq uint64) (chan helperReadResult, error) {
	h.pendingMu.Lock()
	defer h.pendingMu.Unlock()
	if h.readDead {
		if h.readErr != nil {
			return nil, h.readErr
		}
		return nil, io.ErrUnexpectedEOF
	}
	ch := make(chan helperReadResult, 1)
	h.pending[seq] = ch
	return ch, nil
}

func (h *warmHelper) unregisterJob(seq uint64) {
	h.pendingMu.Lock()
	delete(h.pending, seq)
	h.pendingMu.Unlock()
}

func (h *warmHelper) readLoop() {
	readySent := false
	defer func() {
		if !readySent {
			close(h.readyCh)
		}
	}()

	for {
		msg, fds, err := h.conn.RecvMessage()
		if err != nil {
			closeFiles(fds)
			if !readySent {
				readySent = true
				select {
				case h.readyCh <- helperReadResult{err: err}:
				case <-h.stopRead:
				}
			}
			h.pendingMu.Lock()
			h.readDead = true
			h.readErr = err
			for id, ch := range h.pending {
				select {
				case ch <- helperReadResult{err: err}:
				default:
				}
				delete(h.pending, id)
			}
			h.pendingMu.Unlock()
			return
		}

		if !readySent {
			readySent = true
			select {
			case h.readyCh <- helperReadResult{msg: msg, fds: fds}:
			case <-h.stopRead:
				closeFiles(fds)
				return
			}
			continue
		}

		if msg.Op == helperwire.OpPong {
			closeFiles(fds)
			continue
		}

		h.pendingMu.Lock()
		var target chan helperReadResult
		var targetID uint64
		if msg.ID != 0 {
			if ch, ok := h.pending[msg.ID]; ok {
				target = ch
				targetID = msg.ID
			}
		} else if len(h.pending) == 1 {
			for id, ch := range h.pending {
				target = ch
				targetID = id
			}
		}
		if target != nil {
			delete(h.pending, targetID)
		}
		h.pendingMu.Unlock()

		if target != nil {
			select {
			case target <- helperReadResult{msg: msg, fds: fds}:
			case <-h.stopRead:
				closeFiles(fds)
				return
			}
		} else {
			closeFiles(fds)
		}
	}
}

func (h *warmHelper) closeConn() {
	h.closeOnce.Do(func() {
		if h.conn != nil {
			_ = h.conn.Close()
		}
	})
}

func (h *warmHelper) shutdown(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultCancelTimeout
	}
	done := make(chan struct{})
	go func() {
		h.stopOnce.Do(func() {
			_ = h.conn.Send(helperwire.Message{Op: helperwire.OpShutdown})
		})
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-h.waitDone:
	case <-timer.C:
		h.kill()
	}
	<-done
}

func (h *warmHelper) kill() {
	h.killOnce.Do(func() {
		close(h.stopRead)
		h.procCancel()
		if h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
		h.closeConn()
	})
	<-h.waitDone
}
