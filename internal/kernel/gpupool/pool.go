package gpupool

import (
	"bytes"
	"context"
	"encoding/json"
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
	DefaultPoolSize           = 2
	DefaultSessionsPerHelper  = 1
	MaxSessionsPerHelper      = 8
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
// GPU helper pool (helper absent, busy, or declined with FallbackOK before
// emitting any output or consuming input) and the caller should transparently
// fall back to CLI FFmpeg.
var ErrFallbackRequired = errors.New("gpupool: fallback to CLI ffmpeg required")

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

// Config configures a persistent resident goby-gpu-helper Pool communicating
// over an inherited anonymous AF_UNIX socketpair with SCM_RIGHTS fd passing.
type Config struct {
	HelperBin          string
	HelperArgs         []string
	Lane               string
	PoolSize           int
	// MinWarmProcs is the minimum number of resident helper processes kept warm
	// at idle when elastic scaling is enabled (IdleReapTimeout > 0 or
	// MinWarmProcs > 0). When both MinWarmProcs <= 0 and IdleReapTimeout <= 0,
	// all PoolSize processes are spawned eagerly and never reaped.
	MinWarmProcs       int
	// IdleReapTimeout enables elastic on-demand scaling: Startup only spawns
	// MinWarmProcs helpers (which may be 0 for scale-to-zero), additional
	// helpers up to PoolSize spawn on demand when jobs arrive, and idle helpers
	// above MinWarmProcs are gracefully retired after IdleReapTimeout.
	IdleReapTimeout    time.Duration
	SessionsPerHelper  int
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
	Enabled           bool   `json:"enabled"`
	Lane              string `json:"lane,omitempty"`
	PoolSize          int    `json:"pool_size"`
	HelperProcesses   int    `json:"helper_processes,omitempty"`
	SessionsPerHelper int    `json:"sessions_per_helper,omitempty"`
	WarmReady         int    `json:"warm_ready"`
	Busy              int    `json:"busy"`
	JobsServed        int64  `json:"jobs_served"`
	FallbackJobs      int64  `json:"fallback_jobs"`
	FastCancels       int64  `json:"fast_cancels"`
	Respawns          int64  `json:"respawns"`
	SessionHits       int64  `json:"session_hits"`
	SessionMisses     int64  `json:"session_misses"`
	ShadersWarmed     int    `json:"shaders_warmed"`
	CacheDir          string `json:"cache_dir,omitempty"`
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

	pid         int
	ready       helperwire.ReadyPayload
	maxSessions int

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
// shader cache directory.
func New(cfg Config) *Pool {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = DefaultPoolSize
	}
	if cfg.SessionsPerHelper <= 0 {
		cfg.SessionsPerHelper = DefaultSessionsPerHelper
	}
	if cfg.SessionsPerHelper > MaxSessionsPerHelper {
		cfg.SessionsPerHelper = MaxSessionsPerHelper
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

	maxSlots := cfg.PoolSize * cfg.SessionsPerHelper
	poolCtx, poolCancel := context.WithCancel(context.Background())
	return &Pool{
		cfg:          cfg,
		minWarmProcs: minWarm,
		cacheDir:     resolvedDir,
		cacheEnv:     cacheEnv,
		idleList:     make([]*helperSlot, 0, maxSlots),
		busyByStream: make(map[string]*helperSlot, maxSlots),
		idleWake:     make(chan struct{}),
		allHelpers:   make(map[*warmHelper]struct{}, cfg.PoolSize),
		poolCtx:      poolCtx,
		poolCancel:   poolCancel,
	}
}

func (p *Pool) maxSlots() int {
	return p.cfg.PoolSize * p.cfg.SessionsPerHelper
}

// ShardSlots splits a target total concurrency slot count across resident
// helper processes with up to maxSessionsPerHelper concurrent sessions each.
// When maxSessionsPerHelper <= 0, it defaults to DefaultSessionsPerHelper (1),
// isolating each session in its own OS process fault domain. Explicit values
// in [1, MaxSessionsPerHelper] remain supported (e.g. ShardSlots(8, 4) -> (2, 4)).
func ShardSlots(totalSlots, maxSessionsPerHelper int) (processes, sessionsPerHelper int) {
	if totalSlots <= 0 {
		totalSlots = DefaultPoolSize
	}
	if maxSessionsPerHelper <= 0 {
		maxSessionsPerHelper = DefaultSessionsPerHelper
	}
	if maxSessionsPerHelper > MaxSessionsPerHelper {
		maxSessionsPerHelper = MaxSessionsPerHelper
	}
	if totalSlots <= maxSessionsPerHelper {
		return 1, totalSlots
	}
	processes = (totalSlots + maxSessionsPerHelper - 1) / maxSessionsPerHelper
	sessionsPerHelper = (totalSlots + processes - 1) / processes
	if sessionsPerHelper > MaxSessionsPerHelper {
		sessionsPerHelper = MaxSessionsPerHelper
	}
	return processes, sessionsPerHelper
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
		Enabled:           p.cfg.HelperBin != "",
		Lane:              p.cfg.Lane,
		PoolSize:          p.maxSlots(),
		HelperProcesses:   helperProcs,
		SessionsPerHelper: p.cfg.SessionsPerHelper,
		WarmReady:         warmReady,
		Busy:              int(p.busy.Load()),
		JobsServed:        p.jobsServed.Load(),
		FallbackJobs:      p.fallbackJobs.Load(),
		FastCancels:       p.fastCancels.Load(),
		Respawns:          p.respawns.Load(),
		SessionHits:       p.sessionHits.Load(),
		SessionMisses:     p.sessionMisses.Load(),
		ShadersWarmed:     int(p.shadersWarmed.Load()),
		CacheDir:          cacheDir,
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

// RunJob executes one transcode job on a pre-warmed resident helper subprocess.
// Bulk output bytes from the per-job output pipe are fed into consumeOutput(r).
// If consumeOutput returns early (earlyStop=true, err=nil) or ctx is canceled,
// RunJob closes the per-job pipes and sends an instant op:"cancel" over the
// control socketpair, returning the helper warm to the pool.
func (p *Pool) RunJob(
	ctx context.Context,
	payload helperwire.JobStartPayload,
	input io.Reader,
	consumeOutput func(r io.Reader) (earlyStop bool, err error),
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if consumeOutput == nil {
		return errors.New("gpupool: consumeOutput callback is required")
	}

	if p.cfg.HelperBin == "" || !HelperSupportsJob(payload, p.cfg.Hardware, nil) {
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: "helper disabled or job unsupported"}
	}

	var inFile *os.File
	if f, ok := input.(*os.File); ok && f != nil && (payload.InputMode == "fd" || payload.InputMode == "local_file") {
		// Pass caller-owned confined *os.File directly via SCM_RIGHTS without
		// spawning an input pipe or reopening by path (eliminates symlink TOCTOU).
		inFile = f
		input = nil
	} else if payload.InputMode == "local_file" && input == nil && payload.InputURL != "" {
		if f, err := os.Open(payload.InputURL); err == nil {
			inFile = f
			defer inFile.Close()
		}
	}
	if payload.InputMode == "demux_stream" && input == nil && inFile == nil {
		input = bytes.NewReader(nil)
	}

	_, err := p.runJobWithFDs(
		ctx,
		helperwire.JobKindTranscode,
		payload,
		inFile,
		input,
		true,
		consumeOutput,
		func(ready *helperwire.ReadyPayload) bool {
			return HelperSupportsJob(payload, p.cfg.Hardware, ready)
		},
	)
	return err
}

// RunJobWithFDs dispatches a generic media job of the given kind over the
// control socketpair, passing optional input (either a read-only *os.File for
// zero-copy pread/mmap or a streaming io.Reader via os.Pipe) and optional
// streaming output (os.Pipe consumed by consumeOutput) using SCM_RIGHTS.
func (p *Pool) RunJobWithFDs(
	ctx context.Context,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
) (json.RawMessage, error) {
	return p.runJobWithFDs(ctx, kind, spec, inFile, input, wantOutput, consumeOutput, nil)
}

func (p *Pool) runJobWithFDs(
	ctx context.Context,
	kind string,
	spec any,
	inFile *os.File,
	input io.Reader,
	wantOutput bool,
	consumeOutput func(io.Reader) (bool, error),
	validateReady func(*helperwire.ReadyPayload) bool,
) (json.RawMessage, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if wantOutput && consumeOutput == nil {
		return nil, errors.New("gpupool: consumeOutput callback is required when wantOutput is true")
	}
	if p.cfg.HelperBin == "" {
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "helper disabled"}
	}

	var specJSON json.RawMessage
	if spec != nil {
		if raw, ok := spec.(json.RawMessage); ok {
			specJSON = raw
		} else {
			b, err := json.Marshal(spec)
			if err != nil {
				return nil, fmt.Errorf("gpupool: marshal job spec: %w", err)
			}
			specJSON = b
		}
	}

	streamKey := extractStreamKeyFromSpec(spec)
	slot, ok := p.acquireSlotForStream(ctx, streamKey)
	if !ok {
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "no idle warm helper available"}
	}
	h := slot.helper

	// Guard against helpers that exited while sitting idle in the pool.
	select {
	case <-h.waitDone:
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "idle helper exited unexpectedly"}
	default:
	}

	if validateReady != nil && !validateReady(&h.ready) {
		p.releaseSlot(slot, false, false)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: "warm helper hardware context mismatch"}
	}

	var (
		fdRoles []string
		sendFDs []*os.File
		inR     *os.File
		inW     *os.File
		outR    *os.File
		outW    *os.File
		err     error
	)

	if inFile != nil {
		fdRoles = append(fdRoles, helperwire.FDRoleIn)
		sendFDs = append(sendFDs, inFile)
	} else if input != nil {
		inR, inW, err = os.Pipe()
		if err != nil {
			p.releaseSlot(slot, false, false)
			return nil, fmt.Errorf("gpupool: create input pipe: %w", err)
		}
		fdRoles = append(fdRoles, helperwire.FDRoleIn)
		sendFDs = append(sendFDs, inR)
	}

	if wantOutput {
		outR, outW, err = os.Pipe()
		if err != nil {
			if inR != nil {
				_ = inR.Close()
			}
			if inW != nil {
				_ = inW.Close()
			}
			p.releaseSlot(slot, false, false)
			return nil, fmt.Errorf("gpupool: create output pipe: %w", err)
		}
		fdRoles = append(fdRoles, helperwire.FDRoleOut)
		sendFDs = append(sendFDs, outW)
	}

	seq := p.jobSeq.Add(1)
	respCh, regErr := h.registerJob(seq)
	if regErr != nil {
		if inR != nil {
			_ = inR.Close()
		}
		if inW != nil {
			_ = inW.Close()
		}
		if outR != nil {
			_ = outR.Close()
		}
		if outW != nil {
			_ = outW.Close()
		}
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: fmt.Sprintf("helper closed before dispatch: %v", regErr)}
	}
	defer h.unregisterJob(seq)

	sendErr := h.conn.Send(helperwire.Message{
		Op:   helperwire.OpRun,
		ID:   seq,
		Kind: kind,
		FDs:  fdRoles,
		Spec: specJSON,
	}, sendFDs...)

	// Immediately close child-side pipe ends in the parent process so EOF and
	// EPIPE propagate cleanly as soon as the child closes its descriptors.
	if inR != nil {
		_ = inR.Close()
		inR = nil
	}
	if outW != nil {
		_ = outW.Close()
		outW = nil
	}

	if sendErr != nil {
		if inW != nil {
			_ = inW.Close()
		}
		if outR != nil {
			_ = outR.Close()
		}
		p.retireSlotAndRespawn(slot, true)
		p.fallbackJobs.Add(1)
		return nil, FallbackError{Reason: fmt.Sprintf("send run failed: %v", sendErr)}
	}

	p.lastHelperPID.Store(int64(h.pid))

	var (
		emittedAny    atomic.Bool
		outputHitEOF  atomic.Bool
		inputConsumed atomic.Bool
		stopInputOnce sync.Once
		closeInWOnce  sync.Once
		closeOutROnce sync.Once
	)
	inputStop := make(chan struct{})
	signalInputStop := func() {
		stopInputOnce.Do(func() {
			close(inputStop)
		})
	}
	closeInW := func() {
		if inW != nil {
			closeInWOnce.Do(func() {
				_ = inW.Close()
			})
		}
	}
	closeOutR := func() {
		if outR != nil {
			closeOutROnce.Do(func() {
				_ = outR.Close()
			})
		}
	}

	type consumeResult struct {
		earlyStop bool
		err       error
	}
	var (
		consumeDone        chan consumeResult
		consumeRes         consumeResult
		consumeResReceived bool
	)
	if wantOutput {
		consumeDone = make(chan consumeResult, 1)
		go func() {
			tr := &trackingOutputReader{r: outR, emitted: &emittedAny, hitEOF: &outputHitEOF}
			early, cerr := consumeOutput(tr)
			closeOutR()
			consumeDone <- consumeResult{earlyStop: early, err: cerr}
		}()
	} else {
		consumeResReceived = true
	}

	jobFinished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			signalInputStop()
			closeInW()
			closeOutR()
		case <-jobFinished:
		}
	}()
	defer close(jobFinished)

	var (
		inputPumpStarted  bool
		inputPumpFinished bool
		inputPumpDone     chan error
	)
	if inW != nil {
		inputPumpStarted = true
		inputPumpDone = make(chan error, 1)
		go func() {
			defer closeInW()
			var pumpErr error
			buf := make([]byte, inputChunkBytes)
			for {
				select {
				case <-inputStop:
					inputPumpDone <- nil
					return
				default:
				}
				n, rerr := input.Read(buf)
				if n > 0 {
					select {
					case <-inputStop:
						inputPumpDone <- nil
						return
					default:
					}
					inputConsumed.Store(true)
					if werr := writeAllPipe(inW, buf[:n]); werr != nil {
						pumpErr = werr
						inputPumpDone <- pumpErr
						return
					}
				}
				if rerr != nil {
					if !errors.Is(rerr, io.EOF) {
						pumpErr = rerr
					}
					break
				}
			}
			inputPumpDone <- pumpErr
		}()
	}

	var (
		ctrlDone     bool
		helperDone   helperwire.Message
		helperErrPay *helperwire.JobErrorPayload
		ipcErr       error
	)

	for !ctrlDone || !consumeResReceived {
		var (
			ctrlCh    <-chan helperReadResult
			consumeCh <-chan consumeResult
		)
		if !ctrlDone {
			ctrlCh = respCh
		}
		if !consumeResReceived {
			consumeCh = consumeDone
		}

		select {
		case <-ctx.Done():
			goto handleCancel

		case res := <-consumeCh:
			consumeRes = res
			consumeResReceived = true
			closeOutR()
			if res.earlyStop {
				goto handleCancel
			}
			if res.err != nil {
				// If the helper closed outW cleanly with EOF before emitting any
				// bytes, stay in the loop so its OpErr (including FallbackOK) or
				// crash EOF on respCh is observed instead of canceling.
				if outputHitEOF.Load() && !emittedAny.Load() && !ctrlDone {
					continue
				}
				goto handleCancel
			}

		case ctrlRes, ok := <-ctrlCh:
			closeFiles(ctrlRes.fds)
			if !ok || ctrlRes.err != nil {
				if ctrlRes.err != nil {
					ipcErr = ctrlRes.err
				} else {
					ipcErr = io.ErrUnexpectedEOF
				}
				goto handleIPCError
			}
			switch ctrlRes.msg.Op {
			case helperwire.OpDone:
				if ctrlRes.msg.ID != 0 && ctrlRes.msg.ID != seq {
					continue
				}
				helperDone = ctrlRes.msg
				ctrlDone = true
			case helperwire.OpErr:
				if ctrlRes.msg.ID != 0 && ctrlRes.msg.ID != seq {
					continue
				}
				ep := ctrlRes.msg.ErrorPayload()
				helperErrPay = &ep
				ctrlDone = true
			case helperwire.OpPong:
				// Ignore keepalive pong frames.
			default:
				ipcErr = fmt.Errorf("unexpected helper control op %q", ctrlRes.msg.Op)
				goto handleIPCError
			}
		}
	}

	// Normal helper completion (both control terminal message and output EOF seen).
	signalInputStop()
	closeInW()
	closeOutR()
	if inputPumpStarted && !inputPumpFinished {
		drainWait := min(defaultInputPumpDrainWait, p.cfg.CancelTimeout)
		if drainInputPumpBounded(inputPumpDone, drainWait) {
			inputPumpFinished = true
		}
	}

	if helperErrPay != nil {
		p.releaseSlot(slot, false, false)
		canFallback := helperErrPay.FallbackOK &&
			!emittedAny.Load() &&
			(inW == nil || !inputConsumed.Load())
		if canFallback {
			p.fallbackJobs.Add(1)
			return nil, FallbackError{Reason: fmt.Sprintf("%s: %s", helperErrPay.Code, helperErrPay.Message)}
		}
		return nil, fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
	}

	p.jobsServed.Add(1)
	p.releaseSlot(slot, true, false)

	if consumeRes.err != nil && !consumeRes.earlyStop {
		return helperDone.Result, consumeRes.err
	}
	return helperDone.Result, nil

handleCancel:
	{
		signalInputStop()
		closeInW()
		closeOutR()
		if !consumeResReceived {
			consumeRes = <-consumeDone
			consumeResReceived = true
		}

		cancelTimer := time.NewTimer(p.cfg.CancelTimeout)
		defer cancelTimer.Stop()

		if !ctrlDone && consumeRes.earlyStop && ctx.Err() == nil {
			ctrlDone = drainCtrlDoneNonBlocking(respCh, seq, &helperDone)
		}

		var cancelSent chan error
		cancelSendDone := true
		if !ctrlDone {
			cancelSendDone = false
			cancelSent = make(chan error, 1)
			go func() {
				cancelSent <- h.conn.Send(helperwire.Message{
					Op: helperwire.OpCancel,
					ID: seq,
				})
			}()
		}

		cancelOK := true
		for !cancelSendDone || !ctrlDone {
			var (
				ctrlCh <-chan helperReadResult
				pumpCh <-chan error
			)
			if !ctrlDone {
				ctrlCh = respCh
			}
			if inputPumpStarted && !inputPumpFinished {
				pumpCh = inputPumpDone
			}

			select {
			case sendErr := <-cancelSent:
				cancelSent = nil
				if sendErr != nil {
					cancelOK = false
				} else {
					cancelSendDone = true
				}
			case res, ok := <-ctrlCh:
				closeFiles(res.fds)
				if !ok || res.err != nil {
					cancelOK = false
				} else {
					switch res.msg.Op {
					case helperwire.OpPong:
					case helperwire.OpDone:
						if res.msg.ID == 0 || res.msg.ID == seq {
							helperDone = res.msg
							ctrlDone = true
						}
					case helperwire.OpErr:
						if res.msg.ID == 0 || res.msg.ID == seq {
							ctrlDone = true
						}
					default:
						cancelOK = false
					}
				}
			case <-pumpCh:
				// Closing inW intentionally interrupts the input pump with EPIPE/ErrClosed.
				inputPumpFinished = true
			case <-cancelTimer.C:
				cancelOK = false
			}
			if !cancelOK {
				break
			}
		}

		if inputPumpStarted && !inputPumpFinished {
			drainWait := min(defaultInputPumpDrainWait, p.cfg.CancelTimeout)
			if drainInputPumpBounded(inputPumpDone, drainWait) {
				inputPumpFinished = true
			}
		}

		if !cancelOK {
			h.kill()
			if cancelSent != nil {
				<-cancelSent
			}
			if inputPumpStarted && !inputPumpFinished {
				_ = drainInputPumpBounded(inputPumpDone, min(defaultInputPumpDrainWait, p.cfg.CancelTimeout))
			}
			p.retireSlotAndRespawn(slot, true)
			return nil, cancelReturnError(consumeRes.earlyStop, consumeRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
		}

		if consumeRes.earlyStop && ctx.Err() == nil {
			p.jobsServed.Add(1)
		} else {
			p.fastCancels.Add(1)
		}
		p.releaseSlot(slot, true, false)

		if consumeRes.earlyStop && ctx.Err() == nil {
			return helperDone.Result, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, consumeRes.err
	}

handleIPCError:
	signalInputStop()
	closeInW()
	closeOutR()
	if !consumeResReceived {
		consumeRes = <-consumeDone
	}
	stderrMsg := strings.TrimSpace(h.stderr.String())
	h.kill()
	if inputPumpStarted && !inputPumpFinished {
		_ = drainInputPumpBounded(inputPumpDone, min(defaultInputPumpDrainWait, p.cfg.CancelTimeout))
	}
	p.retireSlotAndRespawn(slot, true)
	if stderrMsg != "" {
		return nil, fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
	}
	return nil, fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
}

// drainInputPumpBounded waits briefly for the inputPump goroutine to exit after
// inputStop and inW have been closed without blocking forever if input.Read is
// stuck waiting for the caller's deferred Close().
func drainInputPumpBounded(done <-chan error, wait time.Duration) bool {
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	default:
	}
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func writeAllPipe(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func closeFiles(fds []*os.File) {
	for _, f := range fds {
		if f != nil {
			_ = f.Close()
		}
	}
}

func cancelReturnError(earlyStop bool, consumeErr, ctxErr, fallbackErr error) error {
	if earlyStop && ctxErr == nil {
		return nil
	}
	if ctxErr != nil {
		return ctxErr
	}
	if consumeErr != nil {
		return consumeErr
	}
	return fallbackErr
}

func drainCtrlDoneNonBlocking(msgs <-chan helperReadResult, seq uint64, doneMsg *helperwire.Message) bool {
	for {
		select {
		case res, ok := <-msgs:
			closeFiles(res.fds)
			if !ok || res.err != nil {
				return false
			}
			switch res.msg.Op {
			case helperwire.OpPong:
				continue
			case helperwire.OpDone:
				if res.msg.ID == 0 || res.msg.ID == seq {
					*doneMsg = res.msg
					return true
				}
			case helperwire.OpErr:
				if res.msg.ID == 0 || res.msg.ID == seq {
					return true
				}
			default:
				return false
			}
		default:
			return false
		}
	}
}

func extractStreamKeyFromSpec(spec any) string {
	switch v := spec.(type) {
	case helperwire.JobStartPayload:
		return strings.TrimSpace(v.StreamKey)
	case *helperwire.JobStartPayload:
		if v != nil {
			return strings.TrimSpace(v.StreamKey)
		}
	}
	return ""
}

func (p *Pool) notifyIdleLocked() {
	close(p.idleWake)
	p.idleWake = make(chan struct{})
}

// popIdleLocked selects an idle session slot under p.idleMu:
//  1. Exact streamKey affinity match (highest priority — hits warm StreamSession).
//  2. If requireExact is false: prefers a cold slot (lastStreamKey == "") first,
//     then falls back to the least-recently-used (index 0) idle slot so active
//     users' warm sessions stay pinned.
func (p *Pool) popIdleLocked(streamKey string, requireExact bool) (*helperSlot, bool) {
	if len(p.idleList) == 0 {
		return nil, false
	}
	pickIdx := -1
	exactHit := false
	if streamKey != "" {
		for i := len(p.idleList) - 1; i >= 0; i-- {
			if p.idleList[i].lastStreamKey == streamKey {
				pickIdx = i
				exactHit = true
				break
			}
		}
	}
	if pickIdx < 0 {
		if requireExact {
			return nil, false
		}
		for i, slot := range p.idleList {
			if slot.lastStreamKey == "" {
				pickIdx = i
				break
			}
		}
		if pickIdx < 0 {
			pickIdx = 0 // LRU eviction
		}
	}

	slot := p.idleList[pickIdx]
	copy(p.idleList[pickIdx:], p.idleList[pickIdx+1:])
	p.idleList[len(p.idleList)-1] = nil
	p.idleList = p.idleList[:len(p.idleList)-1]

	slot.helper.stateMu.Lock()
	if slot.helper.draining || slot.helper.retired {
		slot.helper.stateMu.Unlock()
		return nil, false
	}
	slot.helper.activeJobs++
	slot.helper.stateMu.Unlock()

	if streamKey != "" {
		if exactHit {
			p.sessionHits.Add(1)
		} else {
			p.sessionMisses.Add(1)
		}
		slot.activeStreamKey = streamKey
		p.busyByStream[streamKey] = slot
	} else {
		slot.activeStreamKey = ""
	}
	return slot, true
}

func (p *Pool) acquireSlotForStream(ctx context.Context, streamKey string) (*helperSlot, bool) {
	if p.cfg.HelperBin == "" || p.isClosed() {
		return nil, false
	}

	wait := p.cfg.AcquireWait
	if wait <= 0 {
		wait = defaultAcquireWait
	}
	deadline := time.Now().Add(wait)
	var affinityDeadline time.Time
	affinityChecked := false
	isWaiting := false
	defer func() {
		if isWaiting {
			p.waiting.Add(-1)
		}
	}()

	for {
		p.idleMu.Lock()
		// Fast path: exact stream affinity hit in idleList.
		if streamKey != "" {
			if slot, ok := p.popIdleLocked(streamKey, true); ok {
				p.idleMu.Unlock()
				p.busy.Add(1)
				return slot, true
			}
		}

		// If the exact stream is currently busy on a slot (e.g. a concurrent seek
		// just sent OpCancel and is ~0.5ms away from releasing that slot), wait
		// briefly for that exact slot rather than evicting another user's warm session.
		waitForExact := false
		if streamKey != "" && p.busyByStream[streamKey] != nil {
			now := time.Now()
			if !affinityChecked {
				affinityChecked = true
				grace := defaultAffinityGraceWait
				if rem := time.Until(deadline); rem < grace {
					grace = rem
				}
				if grace > 0 {
					affinityDeadline = now.Add(grace)
				}
			}
			if !affinityDeadline.IsZero() && now.Before(affinityDeadline) {
				waitForExact = true
			}
		}

		if !waitForExact {
			if slot, ok := p.popIdleLocked(streamKey, false); ok {
				p.idleMu.Unlock()
				p.busy.Add(1)
				return slot, true
			}
		}

		wake := p.idleWake
		p.idleMu.Unlock()

		if !isWaiting {
			isWaiting = true
			p.waiting.Add(1)
		}
		if !waitForExact {
			p.tryStartDemandSpawn()
		}

		waitUntil := deadline
		if waitForExact && affinityDeadline.Before(waitUntil) {
			waitUntil = affinityDeadline
		}
		rem := time.Until(waitUntil)
		if rem <= 0 {
			if waitForExact {
				// Grace window expired; re-loop once to take any idle LRU slot.
				continue
			}
			return nil, false
		}
		timer := time.NewTimer(rem)
		select {
		case <-wake:
			timer.Stop()
		case <-timer.C:
			if !waitForExact {
				return nil, false
			}
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-p.poolCtx.Done():
			timer.Stop()
			return nil, false
		}
	}
}

func (p *Pool) clearBusyStreamLocked(slot *helperSlot, preserveAffinity bool) {
	if slot.activeStreamKey != "" {
		if p.busyByStream[slot.activeStreamKey] == slot {
			delete(p.busyByStream, slot.activeStreamKey)
		}
		if preserveAffinity {
			slot.lastStreamKey = slot.activeStreamKey
		}
		slot.activeStreamKey = ""
	}
}

func (p *Pool) removeIdleSlotsForHelperLocked(h *warmHelper) {
	n := 0
	for _, s := range p.idleList {
		if s.helper != h {
			p.idleList[n] = s
			n++
		}
	}
	for i := n; i < len(p.idleList); i++ {
		p.idleList[i] = nil
	}
	if n != len(p.idleList) {
		p.idleList = p.idleList[:n]
		p.notifyIdleLocked()
	}
}

func (p *Pool) releaseSlot(slot *helperSlot, countJob bool, forceRecycle bool) {
	p.busy.Add(-1)
	h := slot.helper
	closed := p.isClosed()

	p.idleMu.Lock()
	p.clearBusyStreamLocked(slot, !closed && !forceRecycle)
	h.stateMu.Lock()
	if countJob {
		h.jobsServed++
	}
	if h.activeJobs > 0 {
		h.activeJobs--
	}
	if h.activeJobs == 0 {
		h.lastUsedAt = time.Now()
	}
	shouldDrain := closed || forceRecycle || h.draining || h.jobsServed >= p.cfg.MaxJobsPerHelper
	if !shouldDrain && len(p.idleList) < p.maxSlots() {
		h.stateMu.Unlock()
		p.idleList = append(p.idleList, slot)
		p.notifyIdleLocked()
		p.idleMu.Unlock()
		return
	}
	h.draining = true
	// Shadow-spawn (blue-green replacement): spawn a replacement helper on the
	// first drain transition when below MinWarmProcs or when callers are waiting,
	// eliminating pool blackouts during recycling without keeping burst helpers warm.
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	lastOut := h.activeJobs == 0 && !h.retired
	if lastOut {
		h.retired = true
	}
	h.stateMu.Unlock()
	p.removeIdleSlotsForHelperLocked(h)
	p.idleMu.Unlock()

	if needRespawn && p.shouldRespawn() {
		p.respawns.Add(1)
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			p.respawnOne()
		}()
	}

	if !lastOut {
		return
	}
	p.unregisterHelper(h)
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		h.shutdown(p.cfg.CancelTimeout)
	}()
}

func (p *Pool) retireSlotAndRespawn(slot *helperSlot, countRespawn bool) {
	p.busy.Add(-1)
	h := slot.helper
	closed := p.isClosed()

	p.idleMu.Lock()
	p.clearBusyStreamLocked(slot, false)
	h.stateMu.Lock()
	if h.activeJobs > 0 {
		h.activeJobs--
	}
	h.draining = true
	needRespawn := !closed && !h.respawned
	if needRespawn {
		h.respawned = true
	}
	firstRetire := !h.retired
	h.retired = true
	h.stateMu.Unlock()
	p.removeIdleSlotsForHelperLocked(h)
	p.idleMu.Unlock()

	p.unregisterHelper(h)
	if !firstRetire {
		h.kill()
		return
	}
	doRespawn := needRespawn && p.shouldRespawn()
	if doRespawn && countRespawn {
		p.respawns.Add(1)
	}
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		h.kill()
		if doRespawn && !p.isClosed() {
			p.respawnOne()
		}
	}()
}

func (p *Pool) countActiveHelpersLocked() int {
	activeHelpers := 0
	for existing := range p.allHelpers {
		existing.stateMu.Lock()
		isDraining := existing.draining || existing.retired
		existing.stateMu.Unlock()
		if !isDraining {
			activeHelpers++
		}
	}
	return activeHelpers
}

func (p *Pool) shouldRespawn() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	active := p.countActiveHelpersLocked()
	total := active + p.spawning
	if total >= p.cfg.PoolSize {
		return false
	}
	if total < p.minWarmProcs {
		return true
	}
	return p.waiting.Load() > 0
}

func (p *Pool) tryStartDemandSpawn() {
	p.mu.Lock()
	if p.closed || !p.started {
		p.mu.Unlock()
		return
	}
	if !p.spawnCooldownUntil.IsZero() && time.Now().Before(p.spawnCooldownUntil) {
		p.mu.Unlock()
		return
	}
	active := p.countActiveHelpersLocked()
	if active+p.spawning >= p.cfg.PoolSize {
		p.mu.Unlock()
		return
	}
	waiting := int(p.waiting.Load())
	if waiting <= 0 || p.spawning*p.cfg.SessionsPerHelper >= waiting {
		p.mu.Unlock()
		return
	}
	p.spawning++
	p.bgWG.Add(1)
	p.mu.Unlock()

	go func() {
		defer p.bgWG.Done()
		h, err := p.spawnHelper(p.poolCtx)
		if err != nil {
			p.mu.Lock()
			if p.spawning > 0 {
				p.spawning--
			}
			p.spawnCooldownUntil = time.Now().Add(defaultSpawnFailCooldown)
			p.mu.Unlock()
			p.cfg.Logger.Warn("on-demand GPU helper spawn failed",
				"lane", p.cfg.Lane,
				"err", err,
			)
			p.idleMu.Lock()
			p.notifyIdleLocked()
			p.idleMu.Unlock()
			return
		}
		if !p.addSpawnedHelper(h) {
			h.shutdown(p.cfg.CancelTimeout)
			return
		}
		p.cfg.Logger.Info("on-demand GPU helper ready",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"hw_backend", h.ready.HWBackend,
			"hw_context_warm", h.ready.HWContextWarm,
		)
	}()
}

func (p *Pool) reapIdleHelpersLoop() {
	interval := p.cfg.IdleReapTimeout / 2
	if interval < minIdleReapInterval {
		interval = minIdleReapInterval
	}
	if interval > maxIdleReapInterval {
		interval = maxIdleReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.poolCtx.Done():
			return
		case <-ticker.C:
			p.reapIdleHelpersOnce(time.Now())
		}
	}
}

func (p *Pool) reapIdleHelpersOnce(now time.Time) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	active := p.countActiveHelpersLocked()
	excess := active - p.minWarmProcs
	if excess <= 0 {
		p.mu.Unlock()
		return
	}
	candidates := make([]*warmHelper, 0, len(p.allHelpers))
	for h := range p.allHelpers {
		candidates = append(candidates, h)
	}
	p.mu.Unlock()

	for _, h := range candidates {
		if excess <= 0 || p.isClosed() {
			break
		}
		p.idleMu.Lock()
		h.stateMu.Lock()
		canReap := !h.draining && !h.retired && h.activeJobs == 0 &&
			!h.lastUsedAt.IsZero() && now.Sub(h.lastUsedAt) >= p.cfg.IdleReapTimeout
		if canReap {
			h.draining = true
			h.retired = true
			h.respawned = true
		}
		h.stateMu.Unlock()
		if canReap {
			p.removeIdleSlotsForHelperLocked(h)
		}
		p.idleMu.Unlock()

		if !canReap {
			continue
		}
		excess--
		p.unregisterHelper(h)
		p.cfg.Logger.Info("reaping idle GPU helper",
			"lane", p.cfg.Lane,
			"pid", h.pid,
			"idle_timeout", p.cfg.IdleReapTimeout.String(),
		)
		h.shutdown(p.cfg.CancelTimeout)
	}
}

func (p *Pool) respawnOne() {
	backoff := p.cfg.RespawnBaseBackoff
	maxBackoff := p.cfg.RespawnMaxBackoff
	for attempt := 1; ; attempt++ {
		if p.isClosed() || p.poolCtx.Err() != nil {
			return
		}
		h, err := p.spawnHelper(p.poolCtx)
		if err == nil {
			if !p.addIdleHelper(h) {
				h.shutdown(p.cfg.CancelTimeout)
				return
			}
			p.cfg.Logger.Info("warm GPU helper respawned",
				"lane", p.cfg.Lane,
				"attempt", attempt,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_context_warm", h.ready.HWContextWarm,
			)
			return
		}
		p.cfg.Logger.Warn("warm GPU helper respawn attempt failed; retrying with exponential backoff",
			"lane", p.cfg.Lane,
			"attempt", attempt,
			"backoff", backoff,
			"err", err,
		)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
			if backoff < maxBackoff {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
		case <-p.poolCtx.Done():
			timer.Stop()
			return
		}
	}
}

func (p *Pool) addIdleHelper(h *warmHelper) bool {
	return p.addHelper(h, false)
}

func (p *Pool) addSpawnedHelper(h *warmHelper) bool {
	return p.addHelper(h, true)
}

func (p *Pool) addHelper(h *warmHelper, decSpawning bool) bool {
	p.mu.Lock()
	if decSpawning && p.spawning > 0 {
		p.spawning--
	}
	if p.closed {
		p.mu.Unlock()
		return false
	}
	// Count only non-draining helpers against PoolSize so shadow-spawned
	// replacements can enter idleList while an old helper finishes draining.
	if p.countActiveHelpersLocked() >= p.cfg.PoolSize {
		p.mu.Unlock()
		return false
	}
	p.allHelpers[h] = struct{}{}
	p.mu.Unlock()

	sessions := h.maxSessions
	if sessions <= 0 {
		sessions = 1
	}
	if sessions > p.cfg.SessionsPerHelper {
		sessions = p.cfg.SessionsPerHelper
	}

	p.idleMu.Lock()
	added := 0
	for i := 0; i < sessions && len(p.idleList) < p.maxSlots(); i++ {
		p.idleList = append(p.idleList, &helperSlot{helper: h})
		added++
	}
	if added > 0 {
		p.notifyIdleLocked()
	}
	p.idleMu.Unlock()

	if added == 0 {
		p.unregisterHelper(h)
		return false
	}
	return true
}

func (p *Pool) unregisterHelper(h *warmHelper) {
	p.mu.Lock()
	delete(p.allHelpers, h)
	p.mu.Unlock()
}

func (p *Pool) snapshotHelpers() []*warmHelper {
	p.mu.Lock()
	defer p.mu.Unlock()
	list := make([]*warmHelper, 0, len(p.allHelpers))
	for h := range p.allHelpers {
		list = append(list, h)
	}
	return list
}

func (p *Pool) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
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
		cmd:         cmd,
		procCancel:  procCancel,
		conn:        parentConn,
		stderr:      stderrBuf,
		readyCh:     make(chan helperReadResult, 1),
		pending:     make(map[uint64]chan helperReadResult, p.cfg.SessionsPerHelper),
		stopRead:    make(chan struct{}),
		waitDone:    make(chan struct{}),
		pid:         cmd.Process.Pid,
		maxSessions: 1,
		lastUsedAt:  time.Now(),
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
		MaxConcurrentJobs:       p.cfg.SessionsPerHelper,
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
		negotiated := ready.MaxConcurrentJobs
		if negotiated <= 0 {
			negotiated = 1
		}
		if negotiated > p.cfg.SessionsPerHelper {
			negotiated = p.cfg.SessionsPerHelper
		}
		h.maxSessions = negotiated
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

// HelperSupportsJob reports whether the resident goby-gpu-helper can execute
// payload without rejecting it with FallbackOK. Running this check BEFORE
// starting input pumping ensures single-pass demux_stream bodies are never
// partially consumed before falling back to CLI FFmpeg.
func HelperSupportsJob(payload helperwire.JobStartPayload, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	switch payload.Mode {
	case "audio_cmaf":
		ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
		return ac == "aac" || ac == "opus" || ac == "libopus"

	case "window_cmaf", "progressive":
		fg := payload.FilterGraph
		if strings.Contains(fg, "overlay=") || strings.TrimSpace(payload.BurnSubtitleCodec) != "" {
			return false
		}
		if payload.AudioCodec != "" && payload.AudioStreamIndex >= 0 {
			ac := strings.ToLower(strings.TrimSpace(payload.AudioCodec))
			if ac != "copy" && ac != "aac" && ac != "opus" && ac != "libopus" {
				return false
			}
		}

		vcodec := strings.ToLower(strings.TrimSpace(payload.VideoCodec))
		if vcodec == "" {
			vcodec = "h264"
		}
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      payload.SourceCodec,
			SourceBitDepth:   payload.SourceBitDepth,
			SourceHDR:        payload.SourceHDR,
			SourceInterlaced: payload.SourceInterlaced,
			PreserveHDR:      payload.PreserveHDR,
			TargetCodec:      vcodec,
			TargetBitDepth:   payload.TargetBitDepth,
			BurnSubtitle:     payload.BurnSubtitlePath != "" || strings.TrimSpace(payload.BurnSubtitleCodec) != "",
		})
		if payload.DecodeBackend != "" {
			sel.Decode = payload.DecodeBackend
		}
		if payload.FilterBackend != "" {
			sel.Filter = payload.FilterBackend
		}
		if payload.EncodeBackend != "" {
			sel.Encode = payload.EncodeBackend
		}

		hdr := strings.ToLower(strings.TrimSpace(payload.SourceHDR))
		isHDR := hdr != "" && hdr != "none" && hdr != "sdr"
		isDV := hdr == "dolbyvision" || hdr == "dolby_vision" || hdr == "dovi" || hdr == "dv"
		preserveHDR := payload.PreserveHDR && isHDR && !isDV && vcodec != "h264" && vcodec != "avc"

		if sel.Filter == ffmpeg.BackendVulkan && payload.SourceInterlaced {
			return false
		}
		if isHDR && !preserveHDR {
			if isDV && (sel.Filter != ffmpeg.BackendVulkan || !hw.Filters.VulkanLibplacebo) {
				return false
			}
			if sel.Filter == ffmpeg.BackendVulkan && ready != nil {
				rb := normalizePoolHWBackend(ready.HWBackend)
				if !ready.HWContextWarm || (rb != ffmpeg.BackendVAAPI && rb != ffmpeg.BackendVulkan && rb != ffmpeg.BackendCUDA && rb != ffmpeg.BackendQSV) {
					return false
				}
			}
		} else if sel.Filter == ffmpeg.BackendVulkan {
			return false
		}

		if !helperSupportsVideoCodec(vcodec, sel.Encode) {
			return false
		}
		if ready != nil {
			if sel.Encode != "" && sel.Encode != ffmpeg.BackendSoftware {
				if !ready.HWContextWarm || normalizePoolHWBackend(ready.HWBackend) != normalizePoolHWBackend(sel.Encode) {
					return false
				}
			}
			if sel.Decode != "" && sel.Decode != ffmpeg.BackendSoftware {
				if !ready.HWContextWarm || normalizePoolHWBackend(ready.HWBackend) != normalizePoolHWBackend(sel.Decode) {
					return false
				}
			}
		}
		return true

	default:
		return false
	}
}

func normalizePoolHWBackend(backend string) string {
	return normalizeHWBackend(backend)
}

func helperSupportsVideoCodec(codec, encodeBackend string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	eb := normalizePoolHWBackend(encodeBackend)
	if eb == "" || eb == ffmpeg.BackendSoftware {
		switch c {
		case "h264", "avc", "hevc", "h265", "av1", "vp9", "mpeg4":
			return true
		default:
			return false
		}
	}
	if eb == ffmpeg.BackendVideoToolbox {
		switch c {
		case "h264", "avc", "hevc", "h265":
			return true
		default:
			return false
		}
	}
	switch c {
	case "h264", "avc", "hevc", "h265", "av1":
		return true
	default:
		return false
	}
}
