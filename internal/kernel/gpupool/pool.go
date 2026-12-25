package gpupool

import (
	"bytes"
	"container/list"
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

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

const (
	// DefaultPoolSize aligns default warm helper capacity with concurrent
	// interactive transcoding workloads while elastic reaping (MinWarmProcs=1)
	// keeps idle memory bounded to a single warm process.
	DefaultPoolSize              = 4
	DefaultMaxJobsPerHelper      = 4096
	defaultStartupTimeout        = 10 * time.Second
	defaultCancelTimeout         = 250 * time.Millisecond
	defaultMultiplexDrainTimeout = 5 * time.Second
	defaultInputPumpDrainWait    = 50 * time.Millisecond
	defaultAcquireWait           = 250 * time.Millisecond
	defaultRespawnBaseBackoff    = 25 * time.Millisecond
	defaultRespawnMaxBackoff     = 30 * time.Second
	defaultSpawnFailCooldown     = 250 * time.Millisecond
	maxIdleReapInterval          = 15 * time.Second
	minIdleReapInterval          = 20 * time.Millisecond
	inputChunkBytes              = 64 << 10
	maxStderrCaptureBytes        = 16 << 10
)

// ErrHelperUnavailable indicates that the warm media helper pool is disabled,
// closed, mismatched with the requested hardware context, or lost its helper
// before dispatching the job.
var ErrHelperUnavailable = errors.New("gpupool: helper unavailable")

// ErrPoolBusy indicates that no idle warm helper became available within AcquireWait.
var ErrPoolBusy = errors.New("gpupool: no idle warm helper available")

// JobError carries a deterministic error code and message emitted by
// goby-media-worker (e.g. code="unsupported" for non-indexable media).
type JobError struct {
	Code    string
	Message string
}

func (e JobError) Error() string {
	return fmt.Sprintf("gpu helper job error (%s): %s", e.Code, e.Message)
}

// Config configures a persistent resident goby-media-worker Pool communicating
// over an inherited anonymous AF_UNIX socketpair with SCM_RIGHTS fd passing
// and optional resident shared memfd slab IPC.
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
	IdleReapTimeout  time.Duration
	MaxJobsPerHelper int
	// MaxConcurrentJobsPerHelper enables bounded in-process concurrency for
	// stateless CPU worker processes (`goby-cpu-worker`). Values <= 1 enforce
	// strict single-slot execution (`1 Process = 1 Fault Domain`, required for
	// GPU video workers).
	MaxConcurrentJobsPerHelper int
	// BackgroundMaxConcurrent caps concurrent `helperwire.LaneBackground` jobs
	// inside a lane-multiplexed CPU pool so background bursts (`probe`,
	// `analyze_video`, `extract_subs`) can never starve live `audio_cmaf` or
	// interactive `resize_image`/`subset_font` jobs. Zero disables lane capping.
	BackgroundMaxConcurrent int
	// EnableSlabIPC negotiates a resident shared memory slab (`memfd` on Linux)
	// during the Hello/Ready handshake for zero-pipe small stateless jobs.
	// Enabled automatically when MaxConcurrentJobsPerHelper > 1.
	EnableSlabIPC         bool
	StartupTimeout        time.Duration
	CancelTimeout         time.Duration
	MultiplexDrainTimeout time.Duration // hard ceiling for healthy siblings to drain on a retiring multiplexed helper (default 5s)
	AcquireWait           time.Duration
	RespawnBaseBackoff    time.Duration
	RespawnMaxBackoff     time.Duration
	CacheDir              string
	Hardware              hwspec.HardwareMatrix
	Logger                *slog.Logger
}

// Stats exposes live operational metrics for a persistent helper Pool.
type Stats struct {
	Enabled         bool   `json:"enabled"`
	Lane            string `json:"lane,omitempty"`
	PoolSize        int    `json:"pool_size"`
	HelperProcesses int    `json:"helper_processes,omitempty"`
	WarmReady       int    `json:"warm_ready"`
	Busy            int    `json:"busy"`
	BackgroundBusy  int    `json:"background_busy,omitempty"`
	BackgroundLimit int    `json:"background_limit,omitempty"`
	JobsServed      int64  `json:"jobs_served"`
	SlabJobsServed  int64  `json:"slab_jobs_served,omitempty"`
	FastCancels     int64  `json:"fast_cancels"`
	Respawns        int64  `json:"respawns"`
	SessionHits     int64  `json:"session_hits"`
	SessionMisses   int64  `json:"session_misses"`
	ShadersWarmed   int    `json:"shaders_warmed"`
	CacheDir        string `json:"cache_dir,omitempty"`
}

// Pool is a process supervisor for resident goby-video-worker / goby-cpu-worker
// subprocesses: spawn, elastic keepalive/reap, health/respawn, socketpair/slab
// I/O, per-job cancel/kill, direct stateful Handle checkout/release, and
// multiplexed interactive/background lane dispatch for stateless CPU jobs.
type Pool struct {
	cfg      Config
	cacheDir string
	cacheEnv []string

	idleMu             sync.Mutex
	idleList           []*warmHelper // LRU ordered: index 0 = oldest, len-1 = most recently used
	liveHelpers        []*warmHelper // all non-retired helpers (guarded by idleMu) for stateless affinity
	interactiveWaiters list.List     // FIFO high-priority interactive/audio waiters
	bgWaiters          list.List     // FIFO low-priority background waiters
	bgBusy             int           // active LaneBackground jobs (guarded by idleMu)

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

	jobSeq         atomic.Uint64
	busy           atomic.Int64
	bgBusyAtomic   atomic.Int64
	waiting        atomic.Int64
	jobsServed     atomic.Int64
	slabJobsServed atomic.Int64
	fastCancels    atomic.Int64
	respawns       atomic.Int64
	sessionHits    atomic.Int64
	sessionMisses  atomic.Int64
	shadersWarmed  atomic.Int32
	lastHelperPID  atomic.Int64
}

type helperReadResult struct {
	msg helperwire.Message
	fds []*os.File
	err error
}

type slotLease struct {
	lane     string
	stateful bool
}

type poolWaiter struct {
	streamKey string
	lease     slotLease
	grantCh   chan *warmHelper
	elem      *list.Element
	granted   bool
	removed   bool
}

type warmHelper struct {
	cmd        *exec.Cmd
	procCancel context.CancelFunc

	conn   *helperwire.Conn
	stderr *syncLimitedBuffer
	slab   *helperSlab

	readyCh    chan helperReadResult
	callMu     sync.Mutex
	activeJobs map[uint64]chan helperReadResult
	readDead   bool
	readErr    error

	stopRead chan struct{}
	waitDone chan struct{}
	waitErr  error

	pid          int
	maxSlots     int
	ready        helperwire.ReadyPayload
	activeJobSeq atomic.Uint64

	// Affinity key and idleList membership are guarded exclusively by Pool.idleMu.
	lastStreamKey string
	inIdleList    bool

	stateMu           sync.Mutex
	statefulBusy      bool
	statelessInFlight int
	inFlight          int
	jobsServed        int
	lastUsedAt        time.Time
	retired           bool
	disposed          bool
	respawned         bool
	drainKillStarted  bool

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
// shader cache directory.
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
	if cfg.MultiplexDrainTimeout <= 0 {
		cfg.MultiplexDrainTimeout = defaultMultiplexDrainTimeout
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
		idleList:     make([]*warmHelper, 0, cfg.PoolSize),
		allHelpers:   make(map[*warmHelper]struct{}, cfg.PoolSize),
		poolCtx:      poolCtx,
		poolCancel:   poolCancel,
	}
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

// CacheDir returns the resolved GPU shader cache directory.
func (p *Pool) CacheDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cacheDir
}

// Enabled reports whether the pool has a configured helper binary.
func (p *Pool) Enabled() bool {
	return p.cfg.HelperBin != ""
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
		PoolSize:        p.cfg.PoolSize,
		HelperProcesses: helperProcs,
		WarmReady:       warmReady,
		Busy:            int(p.busy.Load()),
		BackgroundBusy:  int(p.bgBusyAtomic.Load()),
		BackgroundLimit: p.cfg.BackgroundMaxConcurrent,
		JobsServed:      p.jobsServed.Load(),
		SlabJobsServed:  p.slabJobsServed.Load(),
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

// Start spawns MinWarmProcs resident helper subprocesses in parallel, establishes
// an inherited AF_UNIX socketpair per helper, sends op:"hello" with the lane,
// hardware capability flags, and optional resident slab fd, and waits for op:"ready".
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
			if !p.addHelper(h, false) {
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
				"slab_bytes", h.ready.SlabBytes,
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
		p.mu.Lock()
		for range errs {
			p.startRespawnLocked(false)
		}
		p.mu.Unlock()
	}
	if p.cfg.IdleReapTimeout > 0 {
		p.startBg(p.reapIdleHelpersLoop)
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
	for i, h := range p.idleList {
		if h != nil {
			h.inIdleList = false
		}
		p.idleList[i] = nil
	}
	p.idleList = p.idleList[:0]
	for i := range p.liveHelpers {
		p.liveHelpers[i] = nil
	}
	p.liveHelpers = p.liveHelpers[:0]
	p.idleMu.Unlock()

	for _, h := range p.snapshotHelpers() {
		if h == nil {
			continue
		}
		h.stateMu.Lock()
		h.retired = true
		claim := h.inFlight == 0 && !h.disposed
		if claim {
			h.disposed = true
		}
		h.stateMu.Unlock()
		if !claim {
			continue
		}

		shutdownWG.Add(1)
		go func(helper *warmHelper) {
			defer shutdownWG.Done()
			defer p.unregisterHelper(helper)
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

func (p *Pool) wantSlabIPC() bool {
	return p.cfg.EnableSlabIPC || p.cfg.MaxConcurrentJobsPerHelper > 1
}

func (p *Pool) spawnHelper(ctx context.Context) (*warmHelper, error) {
	parentConn, childFile, err := helperwire.NewSocketPair()
	if err != nil {
		return nil, err
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, p.cfg.HelperBin, p.cfg.HelperArgs...)
	cmd.ExtraFiles = []*os.File{childFile}
	extraEnv := p.cacheEnv
	if mockEnv := selfTestHelperMockEnv(p.cfg.HelperBin, p.cfg.HelperArgs); len(mockEnv) > 0 {
		extraEnv = MergeEnv(extraEnv, mockEnv)
	}
	cmd.Env = SanitizedHelperEnv(extraEnv)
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

	wantSlots := max(1, p.cfg.MaxConcurrentJobsPerHelper)
	var slab *helperSlab
	if p.wantSlabIPC() {
		if s, serr := newHelperSlab(wantSlots); serr == nil {
			slab = s
		} else {
			p.cfg.Logger.Warn("failed to create resident CPU slab; falling back to pipes", "err", serr)
		}
	}

	h := &warmHelper{
		cmd:        cmd,
		procCancel: procCancel,
		conn:       parentConn,
		stderr:     stderrBuf,
		slab:       slab,
		readyCh:    make(chan helperReadResult, 1),
		activeJobs: make(map[uint64]chan helperReadResult, wantSlots),
		stopRead:   make(chan struct{}),
		waitDone:   make(chan struct{}),
		pid:        cmd.Process.Pid,
		maxSlots:   1,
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
		if h.slab != nil {
			h.slab.close()
		}
		close(h.waitDone)
	}()

	xdgCacheDir := ""
	if p.cacheDir != "" {
		xdgCacheDir = filepath.Join(p.cacheDir, "xdg_cache")
	}
	hello := helperwire.Message{
		Op:                helperwire.OpHello,
		Lane:              p.cfg.Lane,
		HWBackend:         p.cfg.Hardware.Backend,
		HWDevice:          p.cfg.Hardware.DevicePath,
		CacheDir:          xdgCacheDir,
		MaxConcurrentJobs: wantSlots,
	}
	var helloFDs []*os.File
	if slab != nil && slab.file != nil {
		hello.FDs = []string{helperwire.FDRoleSlab}
		hello.SlabBytes = slab.totalBytes()
		helloFDs = []*os.File{slab.file}
	}
	if err := h.conn.Send(hello, helloFDs...); err != nil {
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
		if wantSlots > 1 && ready.MaxConcurrentJobs > 1 {
			h.maxSlots = min(wantSlots, ready.MaxConcurrentJobs)
		}
		if h.slab != nil && ready.SlabBytes < h.slab.totalBytes() {
			// Worker did not map the slab (e.g. mock helper or video worker); release immediately.
			h.slab.close()
			h.slab = nil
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
	h.callMu.Lock()
	defer h.callMu.Unlock()
	if h.readDead {
		if h.readErr != nil {
			return nil, h.readErr
		}
		return nil, io.ErrUnexpectedEOF
	}
	ch := make(chan helperReadResult, 1)
	h.activeJobs[seq] = ch
	return ch, nil
}

func (h *warmHelper) unregisterJob(seq uint64) {
	h.callMu.Lock()
	delete(h.activeJobs, seq)
	h.callMu.Unlock()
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
			h.callMu.Lock()
			h.readDead = true
			h.readErr = err
			pending := make([]chan helperReadResult, 0, len(h.activeJobs))
			for seq, ch := range h.activeJobs {
				pending = append(pending, ch)
				delete(h.activeJobs, seq)
			}
			h.callMu.Unlock()
			for _, ch := range pending {
				select {
				case ch <- helperReadResult{err: err}:
				default:
				}
			}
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

		h.callMu.Lock()
		var target chan helperReadResult
		if msg.ID != 0 {
			if ch, ok := h.activeJobs[msg.ID]; ok {
				target = ch
				delete(h.activeJobs, msg.ID)
			}
		} else if len(h.activeJobs) == 1 {
			for seq, ch := range h.activeJobs {
				target = ch
				delete(h.activeJobs, seq)
			}
		}
		h.callMu.Unlock()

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
