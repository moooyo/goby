package gpupool

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	DefaultMaxJobsPerHelper   = 256
	defaultStartupTimeout     = 10 * time.Second
	defaultCancelTimeout      = 1 * time.Second
	defaultAcquireWait        = 50 * time.Millisecond
	defaultRespawnBaseBackoff = 25 * time.Millisecond
	defaultRespawnMaxBackoff  = 30 * time.Second
	inputChunkBytes           = 64 << 10
	ctrlFrameBufferSize       = 32
	dataFrameBufferSize       = 64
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
// over dual Unix domain sockets (--ctrl-sock and --data-sock).
type Config struct {
	HelperBin          string
	HelperArgs         []string
	PoolSize           int
	MaxJobsPerHelper   int
	StartupTimeout     time.Duration
	CancelTimeout      time.Duration
	RespawnBaseBackoff time.Duration
	RespawnMaxBackoff  time.Duration
	CacheDir           string
	SocketBaseDir      string
	Hardware           ffmpeg.HardwareMatrix
	Logger             *slog.Logger
}

// Stats exposes live operational metrics for a persistent GPU helper Pool.
type Stats struct {
	Enabled       bool   `json:"enabled"`
	PoolSize      int    `json:"pool_size"`
	WarmReady     int    `json:"warm_ready"`
	Busy          int    `json:"busy"`
	JobsServed    int64  `json:"jobs_served"`
	FallbackJobs  int64  `json:"fallback_jobs"`
	FastCancels   int64  `json:"fast_cancels"`
	Respawns      int64  `json:"respawns"`
	ShadersWarmed int    `json:"shaders_warmed"`
	CacheDir      string `json:"cache_dir,omitempty"`
}

// Pool manages resident goby-gpu-helper subprocesses that keep GPU device
// contexts, Vulkan derivations, shader caches, decoder surface pools, and
// stream-scoped AVFilterGraphs warm across jobs and seeks.
type Pool struct {
	cfg      Config
	cacheDir string
	cacheEnv []string

	idle chan *warmHelper

	mu         sync.Mutex
	started    bool
	closed     bool
	allHelpers map[*warmHelper]struct{}

	poolCtx    context.Context
	poolCancel context.CancelFunc
	bgWG       sync.WaitGroup

	busy          atomic.Int64
	jobsServed    atomic.Int64
	fallbackJobs  atomic.Int64
	fastCancels   atomic.Int64
	respawns      atomic.Int64
	shadersWarmed atomic.Int32
	lastHelperPID atomic.Int64
}

type helperReadResult struct {
	frame helperwire.Frame
	err   error
}

type warmHelper struct {
	cmd        *exec.Cmd
	procCancel context.CancelFunc

	sockDir  string
	ctrlConn net.Conn
	dataConn net.Conn
	ctrlMu   sync.Mutex
	dataMu   sync.Mutex

	stderr *syncLimitedBuffer

	ctrlFrames chan helperReadResult
	dataFrames chan helperReadResult
	stopRead   chan struct{}
	waitDone   chan struct{}
	waitErr    error

	pid        int
	ready      helperwire.ReadyPayload
	jobsServed int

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
	cfg.HelperBin = strings.TrimSpace(cfg.HelperBin)
	cfg.HelperArgs = append([]string(nil), cfg.HelperArgs...)

	resolvedDir, cacheEnv, err := PrepareGPUCacheEnv(cfg.CacheDir)
	if err != nil {
		cfg.Logger.Warn("failed to prepare GPU shader cache directory", "dir", cfg.CacheDir, "err", err)
	}

	poolCtx, poolCancel := context.WithCancel(context.Background())
	return &Pool{
		cfg:        cfg,
		cacheDir:   resolvedDir,
		cacheEnv:   cacheEnv,
		idle:       make(chan *warmHelper, cfg.PoolSize),
		allHelpers: make(map[*warmHelper]struct{}, cfg.PoolSize),
		poolCtx:    poolCtx,
		poolCancel: poolCancel,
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
	p.mu.Unlock()
	return Stats{
		Enabled:       p.cfg.HelperBin != "",
		PoolSize:      p.cfg.PoolSize,
		WarmReady:     len(p.idle),
		Busy:          int(p.busy.Load()),
		JobsServed:    p.jobsServed.Load(),
		FallbackJobs:  p.fallbackJobs.Load(),
		FastCancels:   p.fastCancels.Load(),
		Respawns:      p.respawns.Load(),
		ShadersWarmed: int(p.shadersWarmed.Load()),
		CacheDir:      cacheDir,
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
// dual Unix domain sockets (--ctrl-sock and --data-sock), sends MsgHello with
// the hardware backend/device/cache directory and driver capability flags, and
// waits for each helper to reply MsgReady. When HelperBin is empty, Start is a no-op.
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

	for i := 0; i < p.cfg.PoolSize; i++ {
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
				"slot", slot,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_device", h.ready.HWDevice,
				"hw_context_warm", h.ready.HWContextWarm,
			)
		}(i)
	}
	wg.Wait()

	if len(errs) > 0 && spawned == 0 {
		return errors.Join(errs...)
	}
	if len(errs) > 0 {
		p.cfg.Logger.Warn("warm GPU helper pool started partially; scheduling background recovery for missing slots",
			"ready", spawned,
			"target", p.cfg.PoolSize,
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
	return nil
}

// Close sends MsgShutdown on the control socket to all idle helpers, kills any
// stragglers after ctx or CancelTimeout expires, cleans up per-helper socket
// directories, and waits for all background helper goroutines.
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
	for {
		select {
		case h := <-p.idle:
			if h == nil {
				continue
			}
			p.unregisterHelper(h)
			shutdownWG.Add(1)
			go func(helper *warmHelper) {
				defer shutdownWG.Done()
				helper.shutdown(p.shutdownTimeoutFor(ctx))
			}(h)
		default:
			goto drainedIdle
		}
	}

drainedIdle:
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

// RunJob executes one job on a pre-warmed dual-socket helper subprocess.
// Bulk output chunks from the data socket are fed into consumeOutput(r).
// If consumeOutput returns early (earlyStop=true, err=nil) or ctx is canceled,
// RunJob sends an instant MsgJobCancel over the dedicated control socket,
// drains the data socket to its end-of-output sentinel, and returns the helper
// warm to the pool.
//
// When no helper is available or the helper declines the job with FallbackOK
// before producing output or consuming a demux_stream input, RunJob increments
// FallbackJobs and returns an error matching ErrFallbackRequired.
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

	h, ok := p.acquireHelper(ctx)
	if !ok {
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: "no idle warm helper available"}
	}

	// Guard against helpers that exited while sitting idle in the pool.
	select {
	case <-h.waitDone:
		p.retireAndRespawn(h, true)
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: "idle helper exited unexpectedly"}
	default:
	}

	if !HelperSupportsJob(payload, p.cfg.Hardware, &h.ready) {
		p.releaseHelper(h, false)
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: "warm helper hardware context mismatch"}
	}

	if err := h.writeCtrlJSON(helperwire.MsgJobStart, payload); err != nil {
		p.retireAndRespawn(h, true)
		p.fallbackJobs.Add(1)
		return FallbackError{Reason: fmt.Sprintf("send job start failed: %v", err)}
	}

	p.lastHelperPID.Store(int64(h.pid))

	pr, pw := io.Pipe()

	var (
		emittedAny       atomic.Bool
		inputConsumed    atomic.Bool
		stopInputOnce    sync.Once
		inputPumpStarted bool
	)
	inputStop := make(chan struct{})
	signalInputStop := func() {
		stopInputOnce.Do(func() {
			close(inputStop)
		})
	}

	type consumeResult struct {
		earlyStop bool
		err       error
	}
	consumeDone := make(chan consumeResult, 1)
	go func() {
		early, cerr := consumeOutput(pr)
		_ = pr.Close()
		consumeDone <- consumeResult{earlyStop: early, err: cerr}
	}()

	jobFinished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
		case <-jobFinished:
		}
	}()
	defer close(jobFinished)

	// Pump demux_stream input exclusively over the dedicated data socket,
	// always concluding with a single MsgInputEOF delimiter so the helper's
	// data reader stays strictly synchronized across consecutive jobs.
	var inputPumpDone chan error
	if payload.InputMode == "demux_stream" {
		inputPumpStarted = true
		inputPumpDone = make(chan error, 1)
		go func() {
			var pumpErr error
			if input != nil {
				buf := make([]byte, inputChunkBytes)
				for {
					select {
					case <-inputStop:
						goto sendEOF
					default:
					}
					n, rerr := input.Read(buf)
					if n > 0 {
						select {
						case <-inputStop:
							goto sendEOF
						default:
						}
						inputConsumed.Store(true)
						if werr := h.writeDataFrame(helperwire.MsgInputChunk, buf[:n]); werr != nil {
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
			}
		sendEOF:
			if werr := h.writeDataFrame(helperwire.MsgInputEOF, nil); werr != nil && pumpErr == nil {
				pumpErr = werr
			}
			inputPumpDone <- pumpErr
		}()
	}

	var (
		ctrlDone           bool
		dataDone           bool
		inputPumpFinished  bool
		inputPumpErr       error
		helperDonePay      helperwire.JobDonePayload
		helperErrPay       *helperwire.JobErrorPayload
		ipcErr             error
		consumeRes         consumeResult
		consumeResReceived bool
	)

	for !ctrlDone || !dataDone {
		var ctrlCh <-chan helperReadResult
		var dataCh <-chan helperReadResult
		if !ctrlDone {
			ctrlCh = h.ctrlFrames
		}
		if !dataDone {
			dataCh = h.dataFrames
		}

		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
			goto handleCancel

		case res := <-consumeDone:
			consumeRes = res
			consumeResReceived = true
			_ = pw.Close()
			if res.earlyStop || res.err != nil {
				goto handleCancel
			}

		case ctrlRes, ok := <-ctrlCh:
			if !ok || ctrlRes.err != nil {
				if ctrlRes.err != nil {
					ipcErr = ctrlRes.err
				} else {
					ipcErr = io.ErrUnexpectedEOF
				}
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}
			switch ctrlRes.frame.Type {
			case helperwire.MsgJobDone:
				_ = helperwire.DecodeJSON(ctrlRes.frame, &helperDonePay)
				ctrlDone = true
			case helperwire.MsgJobError:
				var ep helperwire.JobErrorPayload
				if decErr := helperwire.DecodeJSON(ctrlRes.frame, &ep); decErr != nil {
					ipcErr = decErr
					_ = pw.CloseWithError(decErr)
					goto handleIPCError
				}
				helperErrPay = &ep
				ctrlDone = true
			case helperwire.MsgPong:
				// Ignore keepalive pong frames.
			default:
				ipcErr = fmt.Errorf("unexpected helper control frame type 0x%02x", byte(ctrlRes.frame.Type))
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}

		case dataRes, ok := <-dataCh:
			if !ok || dataRes.err != nil {
				if dataRes.err != nil {
					ipcErr = dataRes.err
				} else {
					ipcErr = io.ErrUnexpectedEOF
				}
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}
			if dataRes.frame.Type != helperwire.MsgOutputChunk {
				ipcErr = fmt.Errorf("unexpected helper data frame type 0x%02x", byte(dataRes.frame.Type))
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}
			if len(dataRes.frame.Payload) == 0 {
				dataDone = true
				continue
			}
			emittedAny.Store(true)
			if _, werr := pw.Write(dataRes.frame.Payload); werr != nil {
				goto handleCancel
			}
		}
	}

	// Normal helper completion (both control terminal frame and data output EOF seen).
	signalInputStop()
	if helperErrPay != nil {
		_ = pw.CloseWithError(fmt.Errorf("gpu helper error (%s): %s", helperErrPay.Code, helperErrPay.Message))
	} else {
		_ = pw.Close()
	}
	if !consumeResReceived {
		consumeRes = <-consumeDone
	}
	if inputPumpStarted && !inputPumpFinished {
		idleTimer := time.NewTimer(p.cfg.CancelTimeout)
		select {
		case inputPumpErr = <-inputPumpDone:
			inputPumpFinished = true
		case <-idleTimer.C:
			h.kill()
			inputPumpErr = <-inputPumpDone
			inputPumpFinished = true
			idleTimer.Stop()
			p.retireAndRespawn(h, true)
			if helperErrPay != nil {
				return fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
			}
			if consumeRes.err != nil && !consumeRes.earlyStop {
				return consumeRes.err
			}
			return nil
		}
		idleTimer.Stop()
		if inputPumpErr != nil {
			p.retireAndRespawn(h, true)
			if helperErrPay != nil {
				return fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
			}
			if consumeRes.err != nil && !consumeRes.earlyStop {
				return consumeRes.err
			}
			return nil
		}
	}

	if helperErrPay != nil {
		p.releaseHelper(h, false)
		canFallback := helperErrPay.FallbackOK &&
			!emittedAny.Load() &&
			(payload.InputMode != "demux_stream" || !inputConsumed.Load())
		if canFallback {
			p.fallbackJobs.Add(1)
			return FallbackError{Reason: fmt.Sprintf("%s: %s", helperErrPay.Code, helperErrPay.Message)}
		}
		return fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
	}

	h.jobsServed++
	p.jobsServed.Add(1)
	p.releaseHelper(h, false)

	if consumeRes.err != nil && !consumeRes.earlyStop {
		return consumeRes.err
	}
	return nil

handleCancel:
	{
		signalInputStop()
		_ = pw.Close()
		if !consumeResReceived {
			consumeRes = <-consumeDone
			consumeResReceived = true
		}

		cancelTimer := time.NewTimer(p.cfg.CancelTimeout)
		defer cancelTimer.Stop()

		if !ctrlDone && consumeRes.earlyStop && ctx.Err() == nil {
			ctrlDone = drainCtrlDoneNonBlocking(h.ctrlFrames, &helperDonePay)
		}

		var cancelSent chan error
		cancelSendDone := true
		if !ctrlDone {
			// Dedicated control socket guarantees instant non-blocking cancel
			// delivery even if the data socket is saturated with bulk media.
			cancelSendDone = false
			cancelSent = make(chan error, 1)
			go func() {
				cancelSent <- h.writeCtrlFrame(helperwire.MsgJobCancel, nil)
			}()
		}

		cancelOK := true
		for !cancelSendDone || !ctrlDone || !dataDone || (inputPumpStarted && !inputPumpFinished) {
			var (
				ctrlCh <-chan helperReadResult
				dataCh <-chan helperReadResult
				pumpCh <-chan error
			)
			if !ctrlDone {
				ctrlCh = h.ctrlFrames
			}
			if !dataDone {
				dataCh = h.dataFrames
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
				if !ok || res.err != nil {
					cancelOK = false
				} else {
					switch res.frame.Type {
					case helperwire.MsgPong:
					case helperwire.MsgJobDone:
						_ = helperwire.DecodeJSON(res.frame, &helperDonePay)
						ctrlDone = true
					case helperwire.MsgJobError:
						ctrlDone = true
					default:
						cancelOK = false
					}
				}
			case res, ok := <-dataCh:
				if !ok || res.err != nil {
					cancelOK = false
				} else if res.frame.Type != helperwire.MsgOutputChunk {
					cancelOK = false
				} else if len(res.frame.Payload) == 0 {
					dataDone = true
				}
			case perr := <-pumpCh:
				inputPumpFinished = true
				inputPumpErr = perr
				if perr != nil {
					cancelOK = false
				}
			case <-cancelTimer.C:
				cancelOK = false
			}
			if !cancelOK {
				break
			}
		}

		if !cancelOK {
			h.kill()
			if cancelSent != nil {
				<-cancelSent
			}
			if inputPumpStarted && !inputPumpFinished {
				<-inputPumpDone
			}
			p.retireAndRespawn(h, true)
			return cancelReturnError(consumeRes.earlyStop, consumeRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
		}

		h.jobsServed++
		if consumeRes.earlyStop && ctx.Err() == nil {
			p.jobsServed.Add(1)
		} else {
			p.fastCancels.Add(1)
		}
		p.releaseHelper(h, false)

		if consumeRes.earlyStop && ctx.Err() == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return consumeRes.err
	}

handleIPCError:
	signalInputStop()
	if !consumeResReceived {
		consumeRes = <-consumeDone
	}
	stderrMsg := strings.TrimSpace(h.stderr.String())
	h.kill()
	if inputPumpStarted && !inputPumpFinished {
		<-inputPumpDone
	}
	p.retireAndRespawn(h, true)
	if stderrMsg != "" {
		return fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
	}
	return fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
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

func drainCtrlDoneNonBlocking(frames <-chan helperReadResult, donePay *helperwire.JobDonePayload) bool {
	for {
		select {
		case res, ok := <-frames:
			if !ok || res.err != nil {
				return false
			}
			switch res.frame.Type {
			case helperwire.MsgPong:
				continue
			case helperwire.MsgJobDone:
				_ = helperwire.DecodeJSON(res.frame, donePay)
				return true
			case helperwire.MsgJobError:
				return true
			default:
				return false
			}
		default:
			return false
		}
	}
}

func (p *Pool) acquireHelper(ctx context.Context) (*warmHelper, bool) {
	if p.cfg.HelperBin == "" || p.isClosed() {
		return nil, false
	}

	select {
	case h := <-p.idle:
		if h != nil {
			p.busy.Add(1)
			return h, true
		}
	default:
	}

	timer := time.NewTimer(defaultAcquireWait)
	defer timer.Stop()
	select {
	case h := <-p.idle:
		if h != nil {
			p.busy.Add(1)
			return h, true
		}
	case <-timer.C:
	case <-ctx.Done():
	case <-p.poolCtx.Done():
	}
	return nil, false
}

func (p *Pool) releaseHelper(h *warmHelper, forceRecycle bool) {
	p.busy.Add(-1)
	if p.isClosed() {
		p.unregisterHelper(h)
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			h.shutdown(p.cfg.CancelTimeout)
		}()
		return
	}

	if forceRecycle || h.jobsServed >= p.cfg.MaxJobsPerHelper {
		p.unregisterHelper(h)
		p.respawns.Add(1)
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			h.shutdown(p.cfg.CancelTimeout)
			p.respawnOne()
		}()
		return
	}

	select {
	case p.idle <- h:
	default:
		p.unregisterHelper(h)
		p.bgWG.Add(1)
		go func() {
			defer p.bgWG.Done()
			h.shutdown(p.cfg.CancelTimeout)
		}()
	}
}

func (p *Pool) retireAndRespawn(h *warmHelper, countRespawn bool) {
	p.busy.Add(-1)
	p.unregisterHelper(h)
	if countRespawn {
		p.respawns.Add(1)
	}
	p.bgWG.Add(1)
	go func() {
		defer p.bgWG.Done()
		h.kill()
		if !p.isClosed() {
			p.respawnOne()
		}
	}()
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
				"attempt", attempt,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_context_warm", h.ready.HWContextWarm,
			)
			return
		}
		p.cfg.Logger.Warn("warm GPU helper respawn attempt failed; retrying with exponential backoff",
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
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return false
	}
	p.allHelpers[h] = struct{}{}
	p.mu.Unlock()

	select {
	case p.idle <- h:
		return true
	default:
		p.unregisterHelper(h)
		return false
	}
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
	listeners, err := helperwire.ListenDualSockets(p.cfg.SocketBaseDir)
	if err != nil {
		return nil, err
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	args := make([]string, 0, len(p.cfg.HelperArgs)+4)
	args = append(args, p.cfg.HelperArgs...)
	args = append(args,
		helperwire.FlagCtrlSock, listeners.CtrlPath,
		helperwire.FlagDataSock, listeners.DataPath,
	)

	cmd := exec.CommandContext(procCtx, p.cfg.HelperBin, args...)
	if len(p.cacheEnv) > 0 {
		cmd.Env = MergeEnv(os.Environ(), p.cacheEnv)
	}
	cmd.Stdout = io.Discard
	stderrBuf := &syncLimitedBuffer{limit: maxStderrCaptureBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		procCancel()
		listeners.Cleanup()
		return nil, fmt.Errorf("start helper %q: %w", p.cfg.HelperBin, err)
	}

	procDone := make(chan struct{})
	var procWaitErr error
	go func() {
		procWaitErr = cmd.Wait()
		close(procDone)
	}()

	acceptCtx, acceptCancel := context.WithTimeout(ctx, p.cfg.StartupTimeout)
	earlyExit := make(chan struct{})
	go func() {
		select {
		case <-procDone:
			acceptCancel()
		case <-earlyExit:
		}
	}()

	ctrlConn, dataConn, acceptErr := listeners.Accept(acceptCtx)
	close(earlyExit)
	acceptCancel()
	if acceptErr != nil {
		procCancel()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-procDone
		listeners.Cleanup()
		if msg := strings.TrimSpace(stderrBuf.String()); msg != "" {
			return nil, fmt.Errorf("helper failed to connect dual sockets: %w (stderr: %s)", acceptErr, msg)
		}
		return nil, fmt.Errorf("helper failed to connect dual sockets: %w", acceptErr)
	}

	h := &warmHelper{
		cmd:        cmd,
		procCancel: procCancel,
		sockDir:    listeners.Dir,
		ctrlConn:   ctrlConn,
		dataConn:   dataConn,
		stderr:     stderrBuf,
		ctrlFrames: make(chan helperReadResult, ctrlFrameBufferSize),
		dataFrames: make(chan helperReadResult, dataFrameBufferSize),
		stopRead:   make(chan struct{}),
		waitDone:   make(chan struct{}),
		pid:        cmd.Process.Pid,
	}

	var readWG sync.WaitGroup
	readWG.Add(2)
	go func() {
		defer readWG.Done()
		h.readConnLoop(ctrlConn, h.ctrlFrames)
	}()
	go func() {
		defer readWG.Done()
		h.readConnLoop(dataConn, h.dataFrames)
	}()
	go func() {
		<-procDone
		h.waitErr = procWaitErr
		h.closeConns()
		readWG.Wait()
		h.procCancel()
		if h.sockDir != "" {
			_ = os.RemoveAll(h.sockDir)
		}
		close(h.waitDone)
	}()

	xdgCacheDir := ""
	if p.cacheDir != "" {
		xdgCacheDir = filepath.Join(p.cacheDir, "xdg_cache")
	}
	hello := helperwire.HelloPayload{
		HWBackend:               p.cfg.Hardware.Backend,
		HWDevice:                p.cfg.Hardware.DevicePath,
		CacheDir:                xdgCacheDir,
		VAAPIVulkanReverseHWMap: p.cfg.Hardware.Filters.VAAPIVulkanReverseHWMap,
	}
	if err := h.writeCtrlJSON(helperwire.MsgHello, hello); err != nil {
		h.kill()
		return nil, fmt.Errorf("send helper hello: %w", err)
	}

	timer := time.NewTimer(p.cfg.StartupTimeout)
	defer timer.Stop()

	select {
	case res, ok := <-h.ctrlFrames:
		if !ok || res.err != nil {
			h.kill()
			if msg := strings.TrimSpace(h.stderr.String()); msg != "" {
				return nil, fmt.Errorf("helper exited before ready: %v (stderr: %s)", res.err, msg)
			}
			return nil, fmt.Errorf("helper exited before ready: %v", res.err)
		}
		if res.frame.Type != helperwire.MsgReady {
			h.kill()
			return nil, fmt.Errorf("expected MsgReady (0x81), got 0x%02x", byte(res.frame.Type))
		}
		var ready helperwire.ReadyPayload
		if err := helperwire.DecodeJSON(res.frame, &ready); err != nil {
			h.kill()
			return nil, fmt.Errorf("decode MsgReady: %w", err)
		}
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

func (h *warmHelper) readConnLoop(conn net.Conn, out chan<- helperReadResult) {
	defer close(out)
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		frame, err := helperwire.ReadFrame(br)
		if err != nil {
			select {
			case out <- helperReadResult{err: err}:
			case <-h.stopRead:
			}
			return
		}
		select {
		case out <- helperReadResult{frame: frame}:
		case <-h.stopRead:
			return
		}
	}
}

func (h *warmHelper) writeCtrlJSON(msgType helperwire.MsgType, v any) error {
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	return helperwire.WriteJSON(h.ctrlConn, msgType, v)
}

func (h *warmHelper) writeCtrlFrame(msgType helperwire.MsgType, payload []byte) error {
	h.ctrlMu.Lock()
	defer h.ctrlMu.Unlock()
	return helperwire.WriteFrame(h.ctrlConn, msgType, payload)
}

func (h *warmHelper) writeDataFrame(msgType helperwire.MsgType, payload []byte) error {
	h.dataMu.Lock()
	defer h.dataMu.Unlock()
	return helperwire.WriteFrame(h.dataConn, msgType, payload)
}

func (h *warmHelper) closeConns() {
	h.closeOnce.Do(func() {
		if h.ctrlConn != nil {
			_ = h.ctrlConn.Close()
		}
		if h.dataConn != nil {
			_ = h.dataConn.Close()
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
			h.ctrlMu.Lock()
			_ = helperwire.WriteFrame(h.ctrlConn, helperwire.MsgShutdown, nil)
			h.ctrlMu.Unlock()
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
		h.closeConns()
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

	case "window_cmaf":
		if payload.SourceInterlaced {
			return false
		}
		fg := payload.FilterGraph
		if strings.Contains(fg, "subtitles=") ||
			strings.Contains(fg, "overlay=") ||
			strings.Contains(fg, "zscale") ||
			strings.Contains(fg, "bwdif") ||
			strings.Contains(fg, "yadif") {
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
			BurnSubtitle:     false,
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

		if isHDR && !preserveHDR {
			if sel.Filter != ffmpeg.BackendVulkan || !hw.Filters.VulkanLibplacebo {
				return false
			}
			if ready != nil {
				rb := normalizeHWBackend(ready.HWBackend)
				if !ready.HWContextWarm || (rb != ffmpeg.BackendVAAPI && rb != ffmpeg.BackendVulkan) {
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
				if !ready.HWContextWarm || normalizeHWBackend(ready.HWBackend) != normalizeHWBackend(sel.Encode) {
					return false
				}
			}
			if sel.Decode != "" && sel.Decode != ffmpeg.BackendSoftware {
				if !ready.HWContextWarm || normalizeHWBackend(ready.HWBackend) != normalizeHWBackend(sel.Decode) {
					return false
				}
			}
		}
		return true

	default:
		return false
	}
}

func helperSupportsVideoCodec(codec, encodeBackend string) bool {
	c := strings.ToLower(strings.TrimSpace(codec))
	if encodeBackend == "" || encodeBackend == ffmpeg.BackendSoftware {
		switch c {
		case "h264", "avc", "hevc", "h265", "av1", "vp9", "mpeg4":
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
