package main

import (
	"bufio"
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
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	defaultWarmPoolSize       = 2
	defaultWarmStartupTimeout = 10 * time.Second
	defaultWarmCancelTimeout  = 1 * time.Second
	defaultWarmAcquireWait    = 50 * time.Millisecond
	defaultRespawnBaseBackoff = 25 * time.Millisecond
	defaultRespawnMaxBackoff  = 30 * time.Second
	warmHelperInputChunkBytes = 64 << 10
	warmHelperFrameBufferSize = 64
)

var errHelperInputStopped = errors.New("warm helper input pump stopped")

// WarmPoolConfig configures a WarmPoolExecutor backed by resident goby-gpu-helper
// subprocesses that keep GPU device contexts warm across seeks and jobs.
type WarmPoolConfig struct {
	HelperBin          string
	HelperArgs         []string
	PoolSize           int
	MaxJobsPerHelper   int
	StartupTimeout     time.Duration
	CancelTimeout      time.Duration
	RespawnBaseBackoff time.Duration
	RespawnMaxBackoff  time.Duration
	CacheDir           string
	Hardware           ffmpeg.HardwareMatrix
	Fallback           StreamExecutor
	Logger             *slog.Logger
}

// WarmPoolStats exposes live operational metrics for the persistent GPU helper pool.
type WarmPoolStats struct {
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

// WarmPoolExecutor implements StreamExecutor using a pool of persistent
// pre-warmed GPU helper subprocesses speaking helperwire over stdin/stdout,
// with transparent fallback to CLI FFmpeg whenever a helper is unavailable or
// declines an unsupported pipeline.
type WarmPoolExecutor struct {
	cfg      WarmPoolConfig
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
	stdin      io.WriteCloser
	stdinMu    sync.Mutex
	stderr     *syncLimitedBuffer
	frames     chan helperReadResult
	stopRead   chan struct{}
	waitDone   chan struct{}
	waitErr    error

	pid        int
	ready      helperwire.ReadyPayload
	jobsServed int

	stopOnce       sync.Once
	killOnce       sync.Once
	closeStdinOnce sync.Once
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

// NewWarmPoolExecutor constructs a WarmPoolExecutor with safe defaults and
// prepares its persistent GPU shader cache directory.
func NewWarmPoolExecutor(cfg WarmPoolConfig) *WarmPoolExecutor {
	if cfg.PoolSize <= 0 {
		cfg.PoolSize = defaultWarmPoolSize
	}
	if cfg.MaxJobsPerHelper <= 0 {
		cfg.MaxJobsPerHelper = defaultMaxJobsPerHelper
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = defaultWarmStartupTimeout
	}
	if cfg.CancelTimeout <= 0 {
		cfg.CancelTimeout = defaultWarmCancelTimeout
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
	return &WarmPoolExecutor{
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
func (e *WarmPoolExecutor) SetWarmupResult(res WarmupResult) {
	e.shadersWarmed.Store(int32(res.ShadersWarmed))
	if res.CacheDir != "" {
		e.mu.Lock()
		e.cacheDir = res.CacheDir
		e.mu.Unlock()
	}
}

// Stats returns a point-in-time snapshot of warm pool utilization and counters.
func (e *WarmPoolExecutor) Stats() WarmPoolStats {
	e.mu.Lock()
	cacheDir := e.cacheDir
	e.mu.Unlock()
	return WarmPoolStats{
		Enabled:       e.cfg.HelperBin != "",
		PoolSize:      e.cfg.PoolSize,
		WarmReady:     len(e.idle),
		Busy:          int(e.busy.Load()),
		JobsServed:    e.jobsServed.Load(),
		FallbackJobs:  e.fallbackJobs.Load(),
		FastCancels:   e.fastCancels.Load(),
		Respawns:      e.respawns.Load(),
		ShadersWarmed: int(e.shadersWarmed.Load()),
		CacheDir:      cacheDir,
	}
}

// LastHelperPID returns the OS PID of the most recent resident helper that
// handled a job, or 0 if no helper job has run yet.
func (e *WarmPoolExecutor) LastHelperPID() int {
	return int(e.lastHelperPID.Load())
}

// ActiveHelperPIDs returns the OS PIDs of all currently registered resident helpers.
func (e *WarmPoolExecutor) ActiveHelperPIDs() []int {
	e.mu.Lock()
	defer e.mu.Unlock()
	pids := make([]int, 0, len(e.allHelpers))
	for h := range e.allHelpers {
		pids = append(pids, h.pid)
	}
	return pids
}

// Start spawns PoolSize resident helper subprocesses in parallel, sends
// MsgHello with the worker's hardware backend/device/cache directory, and waits
// for each helper to reply MsgReady. When HelperBin is empty, Start is a no-op
// and ExecuteWindow delegates cleanly to Fallback.
func (e *WarmPoolExecutor) Start(ctx context.Context) error {
	if e.cfg.HelperBin == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	e.mu.Lock()
	if e.started || e.closed {
		e.mu.Unlock()
		return nil
	}
	e.started = true
	e.mu.Unlock()

	var (
		wg      sync.WaitGroup
		errMu   sync.Mutex
		errs    []error
		spawned int
	)

	for i := 0; i < e.cfg.PoolSize; i++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			h, err := e.spawnHelper(ctx)
			if err != nil {
				errMu.Lock()
				errs = append(errs, fmt.Errorf("slot %d: %w", slot, err))
				errMu.Unlock()
				return
			}
			if !e.addIdleHelper(h) {
				h.shutdown(e.cfg.CancelTimeout)
				return
			}
			errMu.Lock()
			spawned++
			errMu.Unlock()
			e.cfg.Logger.Info("warm GPU helper ready",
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
		e.cfg.Logger.Warn("warm GPU helper pool started partially; scheduling background recovery for missing slots",
			"ready", spawned,
			"target", e.cfg.PoolSize,
			"missing", len(errs),
			"err", errors.Join(errs...),
		)
		for range errs {
			e.bgWG.Add(1)
			go func() {
				defer e.bgWG.Done()
				e.respawnOne()
			}()
		}
	}
	return nil
}

// Close sends MsgShutdown to all idle helpers, kills any stragglers after ctx
// or CancelTimeout expires, and waits for all background helper goroutines.
func (e *WarmPoolExecutor) Close(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}

	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.mu.Unlock()

	e.poolCancel()

	// Drain all currently idle helpers and shut them down in parallel.
	var shutdownWG sync.WaitGroup
	for {
		select {
		case h := <-e.idle:
			if h == nil {
				continue
			}
			e.unregisterHelper(h)
			shutdownWG.Add(1)
			go func(helper *warmHelper) {
				defer shutdownWG.Done()
				helper.shutdown(e.shutdownTimeoutFor(ctx))
			}(h)
		default:
			goto drainedIdle
		}
	}

drainedIdle:
	bgDone := make(chan struct{})
	go func() {
		shutdownWG.Wait()
		e.bgWG.Wait()
		close(bgDone)
	}()

	select {
	case <-bgDone:
	case <-ctx.Done():
		// Force-kill any remaining helpers so no subprocesses leak.
		for _, h := range e.snapshotHelpers() {
			h.kill()
			e.unregisterHelper(h)
		}
		<-bgDone
		return ctx.Err()
	}

	// Kill any busy helpers that are still registered if Close was called while
	// jobs were still unwinding.
	remaining := e.snapshotHelpers()
	if len(remaining) > 0 {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for len(remaining) > 0 {
			select {
			case <-ctx.Done():
				for _, h := range remaining {
					h.kill()
					e.unregisterHelper(h)
				}
				return ctx.Err()
			case <-ticker.C:
				remaining = e.snapshotHelpers()
			}
		}
	}
	return nil
}

func (e *WarmPoolExecutor) shutdownTimeoutFor(ctx context.Context) time.Duration {
	timeout := e.cfg.CancelTimeout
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

// ExecuteWindow executes a windowed CMAF transcode job on a pre-warmed resident
// helper when available, falling back seamlessly to CLI FFmpeg otherwise.
func (e *WarmPoolExecutor) ExecuteWindow(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit FrameEmitter,
) error {
	if err := validateWindowJob(job); err != nil {
		return err
	}

	// Pre-check helper compatibility BEFORE acquiring a helper or touching the
	// input reader so demux_stream bodies are never partially consumed before
	// routing unsupported pipelines (burn-in, interlaced, SW HDR tone-map, etc.)
	// to CLI FFmpeg fallback.
	if e.cfg.HelperBin == "" || !helperSupportsJob(job, e.cfg.Hardware, nil) {
		return e.runFallback(ctx, job, input, emit)
	}

	h, ok := e.acquireHelper(ctx)
	if !ok {
		return e.runFallback(ctx, job, input, emit)
	}

	// Guard against helpers that exited while sitting idle in the pool.
	select {
	case <-h.waitDone:
		e.retireAndRespawn(h, true)
		return e.runFallback(ctx, job, input, emit)
	default:
	}

	if !helperSupportsJob(job, e.cfg.Hardware, &h.ready) {
		e.releaseHelper(h, false)
		return e.runFallback(ctx, job, input, emit)
	}

	payload, err := buildHelperJobStartPayload(job, e.cfg.Hardware)
	if err != nil {
		e.releaseHelper(h, false)
		return err
	}

	if err := h.writeJSON(helperwire.MsgJobStart, payload); err != nil {
		e.retireAndRespawn(h, true)
		return e.runFallback(ctx, job, input, emit)
	}

	e.lastHelperPID.Store(int64(h.pid))

	pr, pw := io.Pipe()

	var (
		emittedAny       atomic.Bool
		inputConsumed    atomic.Bool
		stopInputOnce    sync.Once
		inputPumpStarted bool
	)
	inputStop := make(chan struct{})

	// signalInputStop closes inputStop immediately without acquiring h.stdinMu
	// so the input pump stops reading new chunks even if a write to h.stdin is
	// currently blocked on a full OS pipe. Because writeFrameGuarded checks
	// inputStop under h.stdinMu before writing, no MsgInputChunk can interleave
	// after any subsequent h.stdinMu acquisition (such as MsgJobCancel).
	signalInputStop := func() {
		stopInputOnce.Do(func() {
			close(inputStop)
		})
	}

	type cmafResult struct {
		windowReached bool
		err           error
	}
	cmafDone := make(chan cmafResult, 1)
	go func() {
		reached, cerr := runCMAFPipeline(pr, job, func(frame workerwire.SegmentFrame) error {
			emittedAny.Store(true)
			return emit(frame)
		})
		_ = pr.Close()
		cmafDone <- cmafResult{windowReached: reached, err: cerr}
	}()

	// Unblock any blocked pipe Read/Write immediately on context cancellation.
	jobFinished := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
		case <-jobFinished:
		}
	}()
	defer close(jobFinished)

	// Pump demux_stream request body into helper stdin in 64 KiB binary frames.
	if job.InputMode == inputModeDemuxStream && input != nil {
		inputPumpStarted = true
		go func() {
			buf := make([]byte, warmHelperInputChunkBytes)
			for {
				select {
				case <-inputStop:
					return
				default:
				}
				n, rerr := input.Read(buf)
				if n > 0 {
					inputConsumed.Store(true)
					if werr := h.writeFrameGuarded(inputStop, helperwire.MsgInputChunk, buf[:n]); werr != nil {
						return
					}
				}
				if rerr != nil {
					if errors.Is(rerr, io.EOF) {
						_ = h.writeFrameGuarded(inputStop, helperwire.MsgInputEOF, nil)
					}
					return
				}
			}
		}()
	}

	var (
		helperDone      bool
		helperDonePay   helperwire.JobDonePayload
		helperErrPay    *helperwire.JobErrorPayload
		ipcErr          error
		cmafRes         cmafResult
		cmafResReceived bool
	)

	for !helperDone {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
			goto handleCancel

		case res := <-cmafDone:
			cmafRes = res
			cmafResReceived = true
			_ = pw.Close()
			if res.windowReached || res.err != nil {
				goto handleCancel
			}

		case frameRes, ok := <-h.frames:
			if !ok || frameRes.err != nil {
				if frameRes.err != nil {
					ipcErr = frameRes.err
				} else {
					ipcErr = io.ErrUnexpectedEOF
				}
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}
			switch frameRes.frame.Type {
			case helperwire.MsgOutputChunk:
				if len(frameRes.frame.Payload) > 0 {
					if _, werr := pw.Write(frameRes.frame.Payload); werr != nil {
						// Pipe closed because ctx canceled, windowReached, or emit errored.
						goto handleCancel
					}
				}
			case helperwire.MsgJobDone:
				_ = helperwire.DecodeJSON(frameRes.frame, &helperDonePay)
				helperDone = true
				_ = pw.Close()
			case helperwire.MsgJobError:
				var ep helperwire.JobErrorPayload
				if decErr := helperwire.DecodeJSON(frameRes.frame, &ep); decErr != nil {
					ipcErr = decErr
					_ = pw.CloseWithError(decErr)
					goto handleIPCError
				}
				helperErrPay = &ep
				helperDone = true
				_ = pw.CloseWithError(fmt.Errorf("gpu helper error (%s): %s", ep.Code, ep.Message))
			case helperwire.MsgPong:
				// Ignore stray keepalive pong frames.
			default:
				ipcErr = fmt.Errorf("unexpected helper frame type 0x%02x", byte(frameRes.frame.Type))
				_ = pw.CloseWithError(ipcErr)
				goto handleIPCError
			}
		}
	}

	// Normal helper termination (MsgJobDone or MsgJobError).
	signalInputStop()
	if !cmafResReceived {
		cmafRes = <-cmafDone
	}
	if inputPumpStarted {
		idleTimer := time.NewTimer(e.cfg.CancelTimeout)
		idleOK := h.waitStdinIdle(idleTimer.C)
		idleTimer.Stop()
		if !idleOK {
			e.retireAndRespawn(h, true)
			if helperErrPay != nil {
				return fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
			}
			if cmafRes.err != nil && !cmafRes.windowReached {
				return cmafRes.err
			}
			return nil
		}
	}

	if helperErrPay != nil {
		// Helper responded cleanly via protocol and remains healthy/warm.
		e.releaseHelper(h, false)
		canFallback := helperErrPay.FallbackOK &&
			!emittedAny.Load() &&
			e.cfg.Fallback != nil &&
			(job.InputMode == inputModeRangeURL || !inputConsumed.Load())
		if canFallback {
			return e.runFallback(ctx, job, input, emit)
		}
		return fmt.Errorf("gpu helper job error (%s): %s", helperErrPay.Code, helperErrPay.Message)
	}

	h.jobsServed++
	e.jobsServed.Add(1)
	e.releaseHelper(h, false)

	if cmafRes.err != nil && !cmafRes.windowReached {
		return cmafRes.err
	}
	return nil

handleCancel:
	{
		signalInputStop()
		_ = pw.Close()
		if !cmafResReceived {
			cmafRes = <-cmafDone
			cmafResReceived = true
		}

		// Start CancelTimeout FIRST, before attempting to acquire h.stdinMu or
		// write MsgJobCancel, so a full OS stdin pipe can never wedge cancellation.
		cancelTimer := time.NewTimer(e.cfg.CancelTimeout)
		defer cancelTimer.Stop()

		// If windowReached finished just as the helper sent MsgJobDone, check
		// buffered frames before sending MsgJobCancel to avoid a redundant cancel.
		alreadyDone := false
		if cmafRes.windowReached && ctx.Err() == nil {
			alreadyDone = drainAlreadyDoneNonBlocking(h.frames, &helperDonePay)
		}

		cancelOK := false
		if alreadyDone {
			if inputPumpStarted {
				cancelOK = h.waitStdinIdle(cancelTimer.C)
			} else {
				cancelOK = true
			}
		} else {
			// Send MsgJobCancel asynchronously under h.stdinMu while continuing to
			// drain h.frames so the helper is never blocked writing to stdout while
			// waiting for stdin backpressure to clear.
			cancelSent := make(chan error, 1)
			go func() {
				h.stdinMu.Lock()
				err := helperwire.WriteFrame(h.stdin, helperwire.MsgJobCancel, nil)
				h.stdinMu.Unlock()
				cancelSent <- err
			}()

			cancelSendDone := false
			cancelAck := false
			cancelOK = true

			for !cancelSendDone || !cancelAck {
				var framesCh <-chan helperReadResult
				if !cancelAck {
					framesCh = h.frames
				}
				select {
				case sendErr := <-cancelSent:
					cancelSent = nil
					if sendErr != nil {
						cancelOK = false
					} else {
						cancelSendDone = true
					}
				case res, ok := <-framesCh:
					if !ok || res.err != nil {
						cancelOK = false
					} else {
						switch res.frame.Type {
						case helperwire.MsgOutputChunk, helperwire.MsgPong:
							// Discard output chunks while draining so helper stdout never stalls.
						case helperwire.MsgJobDone:
							_ = helperwire.DecodeJSON(res.frame, &helperDonePay)
							cancelAck = true
						case helperwire.MsgJobError:
							cancelAck = true
						default:
							cancelOK = false
						}
					}
				case <-cancelTimer.C:
					cancelOK = false
				}
				if !cancelOK {
					break
				}
			}

			if !cancelOK {
				// Immediately kill the wedged helper and close stdin to unblock any
				// stuck inputPump or cancelSent goroutine before returning.
				h.kill()
				if cancelSent != nil {
					<-cancelSent
				}
			}
		}

		if !cancelOK {
			e.retireAndRespawn(h, true)
			return cancelReturnError(cmafRes.windowReached, cmafRes.err, ctx.Err(), errors.New("gpu helper cancel timed out"))
		}

		h.jobsServed++
		if cmafRes.windowReached && ctx.Err() == nil {
			e.jobsServed.Add(1)
		} else {
			e.fastCancels.Add(1)
		}
		e.releaseHelper(h, false)

		if cmafRes.windowReached && ctx.Err() == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return cmafRes.err
	}

handleIPCError:
	signalInputStop()
	if !cmafResReceived {
		cmafRes = <-cmafDone
	}
	stderrMsg := strings.TrimSpace(h.stderr.String())
	h.kill()
	e.retireAndRespawn(h, true)
	if stderrMsg != "" {
		return fmt.Errorf("gpu helper IPC failed: %w (stderr: %s)", ipcErr, stderrMsg)
	}
	return fmt.Errorf("gpu helper IPC failed: %w", ipcErr)
}

func cancelReturnError(windowReached bool, cmafErr, ctxErr, fallbackErr error) error {
	if windowReached && ctxErr == nil {
		return nil
	}
	if ctxErr != nil {
		return ctxErr
	}
	if cmafErr != nil {
		return cmafErr
	}
	return fallbackErr
}

func drainAlreadyDoneNonBlocking(frames <-chan helperReadResult, donePay *helperwire.JobDonePayload) bool {
	for {
		select {
		case res, ok := <-frames:
			if !ok || res.err != nil {
				return false
			}
			switch res.frame.Type {
			case helperwire.MsgOutputChunk, helperwire.MsgPong:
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

func (e *WarmPoolExecutor) runFallback(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit FrameEmitter,
) error {
	e.fallbackJobs.Add(1)
	if e.cfg.Fallback == nil {
		return errors.New("warm pool fallback executor is not configured")
	}
	return e.cfg.Fallback.ExecuteWindow(ctx, job, input, emit)
}

func (e *WarmPoolExecutor) acquireHelper(ctx context.Context) (*warmHelper, bool) {
	if e.cfg.HelperBin == "" || e.isClosed() {
		return nil, false
	}

	// Fast path: grab an already-idle warm helper without allocating a timer.
	select {
	case h := <-e.idle:
		if h != nil {
			e.busy.Add(1)
			return h, true
		}
	default:
	}

	// Short bounded wait in case a helper is finishing startup/respawn.
	timer := time.NewTimer(defaultWarmAcquireWait)
	defer timer.Stop()
	select {
	case h := <-e.idle:
		if h != nil {
			e.busy.Add(1)
			return h, true
		}
	case <-timer.C:
	case <-ctx.Done():
	case <-e.poolCtx.Done():
	}
	return nil, false
}

func (e *WarmPoolExecutor) releaseHelper(h *warmHelper, forceRecycle bool) {
	e.busy.Add(-1)
	if e.isClosed() {
		e.unregisterHelper(h)
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			h.shutdown(e.cfg.CancelTimeout)
		}()
		return
	}

	if forceRecycle || h.jobsServed >= e.cfg.MaxJobsPerHelper {
		e.unregisterHelper(h)
		e.respawns.Add(1)
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			h.shutdown(e.cfg.CancelTimeout)
			e.respawnOne()
		}()
		return
	}

	select {
	case e.idle <- h:
	default:
		e.unregisterHelper(h)
		e.bgWG.Add(1)
		go func() {
			defer e.bgWG.Done()
			h.shutdown(e.cfg.CancelTimeout)
		}()
	}
}

func (e *WarmPoolExecutor) retireAndRespawn(h *warmHelper, countRespawn bool) {
	e.busy.Add(-1)
	e.unregisterHelper(h)
	if countRespawn {
		e.respawns.Add(1)
	}
	e.bgWG.Add(1)
	go func() {
		defer e.bgWG.Done()
		h.kill()
		if !e.isClosed() {
			e.respawnOne()
		}
	}()
}

func (e *WarmPoolExecutor) respawnOne() {
	backoff := e.cfg.RespawnBaseBackoff
	maxBackoff := e.cfg.RespawnMaxBackoff
	for attempt := 1; ; attempt++ {
		if e.isClosed() || e.poolCtx.Err() != nil {
			return
		}
		h, err := e.spawnHelper(e.poolCtx)
		if err == nil {
			if !e.addIdleHelper(h) {
				h.shutdown(e.cfg.CancelTimeout)
				return
			}
			e.cfg.Logger.Info("warm GPU helper respawned",
				"attempt", attempt,
				"pid", h.pid,
				"hw_backend", h.ready.HWBackend,
				"hw_context_warm", h.ready.HWContextWarm,
			)
			return
		}
		e.cfg.Logger.Warn("warm GPU helper respawn attempt failed; retrying with exponential backoff",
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
		case <-e.poolCtx.Done():
			timer.Stop()
			return
		}
	}
}

func (e *WarmPoolExecutor) addIdleHelper(h *warmHelper) bool {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return false
	}
	e.allHelpers[h] = struct{}{}
	e.mu.Unlock()

	select {
	case e.idle <- h:
		return true
	default:
		e.unregisterHelper(h)
		return false
	}
}

func (e *WarmPoolExecutor) unregisterHelper(h *warmHelper) {
	e.mu.Lock()
	delete(e.allHelpers, h)
	e.mu.Unlock()
}

func (e *WarmPoolExecutor) snapshotHelpers() []*warmHelper {
	e.mu.Lock()
	defer e.mu.Unlock()
	list := make([]*warmHelper, 0, len(e.allHelpers))
	for h := range e.allHelpers {
		list = append(list, h)
	}
	return list
}

func (e *WarmPoolExecutor) isClosed() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

func (e *WarmPoolExecutor) spawnHelper(ctx context.Context) (*warmHelper, error) {
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, e.cfg.HelperBin, e.cfg.HelperArgs...)
	if len(e.cacheEnv) > 0 {
		cmd.Env = mergeEnv(os.Environ(), e.cacheEnv)
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		return nil, fmt.Errorf("helper stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, fmt.Errorf("helper stdout pipe: %w", err)
	}
	stderrBuf := &syncLimitedBuffer{limit: maxStderrCaptureBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		procCancel()
		return nil, fmt.Errorf("start helper %q: %w", e.cfg.HelperBin, err)
	}

	h := &warmHelper{
		cmd:        cmd,
		procCancel: procCancel,
		stdin:      stdin,
		stderr:     stderrBuf,
		frames:     make(chan helperReadResult, warmHelperFrameBufferSize),
		stopRead:   make(chan struct{}),
		waitDone:   make(chan struct{}),
		pid:        cmd.Process.Pid,
	}

	go h.readLoop(stdout)

	xdgCacheDir := ""
	if e.cacheDir != "" {
		xdgCacheDir = filepath.Join(e.cacheDir, "xdg_cache")
	}
	hello := helperwire.HelloPayload{
		HWBackend: e.cfg.Hardware.Backend,
		HWDevice:  e.cfg.Hardware.DevicePath,
		CacheDir:  xdgCacheDir,
	}
	if err := h.writeJSON(helperwire.MsgHello, hello); err != nil {
		h.kill()
		return nil, fmt.Errorf("send helper hello: %w", err)
	}

	timer := time.NewTimer(e.cfg.StartupTimeout)
	defer timer.Stop()

	select {
	case res, ok := <-h.frames:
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
		return nil, fmt.Errorf("helper startup timed out after %s", e.cfg.StartupTimeout)

	case <-ctx.Done():
		h.kill()
		return nil, ctx.Err()
	}
}

func (h *warmHelper) readLoop(stdout io.Reader) {
	defer func() {
		h.procCancel()
		close(h.waitDone)
	}()
	br := bufio.NewReaderSize(stdout, 64*1024)
	for {
		frame, err := helperwire.ReadFrame(br)
		if err != nil {
			select {
			case h.frames <- helperReadResult{err: err}:
			case <-h.stopRead:
			}
			break
		}
		select {
		case h.frames <- helperReadResult{frame: frame}:
		case <-h.stopRead:
			_, _ = io.Copy(io.Discard, br)
			close(h.frames)
			h.waitErr = h.cmd.Wait()
			return
		}
	}
	close(h.frames)
	h.waitErr = h.cmd.Wait()
}

func (h *warmHelper) writeJSON(msgType helperwire.MsgType, v any) error {
	h.stdinMu.Lock()
	defer h.stdinMu.Unlock()
	return helperwire.WriteJSON(h.stdin, msgType, v)
}

func (h *warmHelper) writeFrameGuarded(stop <-chan struct{}, msgType helperwire.MsgType, payload []byte) error {
	h.stdinMu.Lock()
	defer h.stdinMu.Unlock()
	select {
	case <-stop:
		return errHelperInputStopped
	default:
	}
	return helperwire.WriteFrame(h.stdin, msgType, payload)
}

func (h *warmHelper) closeStdin() {
	h.closeStdinOnce.Do(func() {
		_ = h.stdin.Close()
	})
}

// waitStdinIdle waits until any in-flight writeFrameGuarded holding h.stdinMu
// finishes, bounded by timerC. If timerC fires first, it kills the helper to
// unblock the stuck stdin writer and waits for the probe goroutine to exit.
func (h *warmHelper) waitStdinIdle(timerC <-chan time.Time) bool {
	idle := make(chan struct{})
	go func() {
		h.stdinMu.Lock()
		h.stdinMu.Unlock()
		close(idle)
	}()
	select {
	case <-idle:
		return true
	case <-timerC:
		h.kill()
		<-idle
		return false
	}
}

func (h *warmHelper) shutdown(timeout time.Duration) {
	if timeout <= 0 {
		timeout = defaultWarmCancelTimeout
	}
	done := make(chan struct{})
	go func() {
		h.stopOnce.Do(func() {
			h.stdinMu.Lock()
			_ = helperwire.WriteFrame(h.stdin, helperwire.MsgShutdown, nil)
			h.closeStdin()
			h.stdinMu.Unlock()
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
		// Close stdin without acquiring h.stdinMu so a blocked inputPump or
		// cancel writer unblocks immediately instead of deadlocking kill().
		h.closeStdin()
	})
	<-h.waitDone
}

func buildHelperJobStartPayload(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix) (helperwire.JobStartPayload, error) {
	payload := helperwire.JobStartPayload{
		JobID:            job.JobID,
		Mode:             job.Mode,
		InputMode:        job.InputMode,
		VideoStreamIndex: -1,
		AudioStreamIndex: -1,
	}
	if job.InputMode == inputModeRangeURL {
		payload.InputURL = job.SourceRangeURL
	}

	switch job.Mode {
	case modeWindowCMAF:
		if job.WindowSpec == nil {
			return helperwire.JobStartPayload{}, errors.New("window_cmaf mode requires window_spec")
		}
		s := job.WindowSpec
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      s.SourceCodec,
			SourceBitDepth:   s.SourceBitDepth,
			SourceChroma:     s.SourceChroma,
			SourceHDR:        s.SourceHDR,
			SourceInterlaced: s.SourceInterlaced,
			PreserveHDR:      s.PreserveHDR,
			TargetCodec:      s.VideoCodec,
			TargetBitDepth:   s.TargetBitDepth,
			BurnSubtitle:     s.BurnSubtitlePath != "" || strings.TrimSpace(s.BurnSubtitleCodec) != "",
		})

		gridMS := s.GridDurationMS
		if gridMS == 0 {
			gridMS = defaultGridDurationMS
		}

		filterGraph := ""
		if args, err := buildJobFFmpegArgs(job, hw); err == nil {
			filterGraph = extractArgValue(args, "-vf")
		}

		payload.InputFormat = s.InputFormat
		if payload.InputFormat == "" && job.InputMode == inputModeDemuxStream && job.DemuxInputFormat != "" {
			payload.InputFormat = job.DemuxInputFormat
		}
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = gridMS
		payload.ChunkDurationMS = s.ChunkDurationMS
		payload.VideoStreamIndex = s.VideoStreamIndex
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.VideoCodec = s.VideoCodec
		payload.AudioCodec = s.AudioCodec
		payload.TargetWidth = s.TargetWidth
		payload.TargetHeight = s.TargetHeight
		payload.VideoBitrateBPS = s.VideoBitrateBPS
		payload.TargetBitDepth = s.TargetBitDepth
		payload.AudioChannels = s.AudioChannels
		payload.AudioBitrateBPS = s.AudioBitrateBPS
		payload.AudioSampleRate = s.AudioSampleRate
		payload.SourceCodec = s.SourceCodec
		payload.SourceBitDepth = s.SourceBitDepth
		payload.SourceHDR = s.SourceHDR
		payload.SourceInterlaced = s.SourceInterlaced
		payload.PreserveHDR = s.PreserveHDR
		payload.DecodeBackend = sel.Decode
		payload.FilterBackend = sel.Filter
		payload.EncodeBackend = sel.Encode
		payload.FilterGraph = filterGraph
		payload.Threads = s.Threads

	case modeAudioCMAF:
		if job.AudioSpec == nil {
			return helperwire.JobStartPayload{}, errors.New("audio_cmaf mode requires audio_spec")
		}
		s := job.AudioSpec
		startMS := s.StartMS
		if startMS == 0 && len(job.SegmentSchedule) > 0 && job.SegmentSchedule[0].StartMS > 0 {
			startMS = job.SegmentSchedule[0].StartMS
		}
		gridMS := s.SegmentDurationMS
		if gridMS == 0 {
			gridMS = defaultGridDurationMS
		}
		payload.InputFormat = s.InputFormat
		if payload.InputFormat == "" && job.InputMode == inputModeDemuxStream && job.DemuxInputFormat != "" {
			payload.InputFormat = job.DemuxInputFormat
		}
		payload.StartMS = startMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = gridMS
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.AudioCodec = s.AudioCodec
		payload.AudioChannels = s.Channels
		payload.AudioBitrateBPS = s.BitrateBPS
		payload.AudioSampleRate = s.SampleRate
		payload.DecodeBackend = ffmpeg.BackendSoftware
		payload.FilterBackend = ffmpeg.BackendSoftware
		payload.EncodeBackend = ffmpeg.BackendSoftware
		payload.Threads = s.Threads

	default:
		return helperwire.JobStartPayload{}, fmt.Errorf("unsupported mode %q", job.Mode)
	}

	return payload, nil
}

func extractArgValue(args []string, flag string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// helperSupportsJob reports whether the resident goby-gpu-helper can execute
// job without rejecting it with FallbackOK. Running this check BEFORE starting
// inputPump ensures demux_stream request bodies are never partially consumed
// before falling back to CLI FFmpeg.
func helperSupportsJob(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	switch job.Mode {
	case modeAudioCMAF:
		if job.AudioSpec == nil {
			return false
		}
		ac := strings.ToLower(strings.TrimSpace(job.AudioSpec.AudioCodec))
		return ac == "aac" || ac == "opus" || ac == "libopus"

	case modeWindowCMAF:
		if job.WindowSpec == nil {
			return false
		}
		s := job.WindowSpec
		if s.BurnSubtitlePath != "" || strings.TrimSpace(s.BurnSubtitleCodec) != "" {
			return false
		}
		if s.SourceInterlaced {
			return false
		}
		if s.AudioCodec != "" && s.AudioStreamIndex >= 0 {
			ac := strings.ToLower(strings.TrimSpace(s.AudioCodec))
			if ac != "copy" && ac != "aac" && ac != "opus" && ac != "libopus" {
				return false
			}
		}

		vcodec := strings.ToLower(strings.TrimSpace(s.VideoCodec))
		if vcodec == "" {
			vcodec = "h264"
		}
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      s.SourceCodec,
			SourceBitDepth:   s.SourceBitDepth,
			SourceChroma:     s.SourceChroma,
			SourceHDR:        s.SourceHDR,
			SourceInterlaced: s.SourceInterlaced,
			PreserveHDR:      s.PreserveHDR,
			TargetCodec:      vcodec,
			TargetBitDepth:   s.TargetBitDepth,
			BurnSubtitle:     false,
		})

		hdr := strings.ToLower(strings.TrimSpace(s.SourceHDR))
		isHDR := hdr != "" && hdr != "none" && hdr != "sdr"
		isDV := hdr == "dolbyvision" || hdr == "dolby_vision" || hdr == "dovi" || hdr == "dv"
		preserveHDR := s.PreserveHDR && isHDR && !isDV && vcodec != "h264" && vcodec != "avc"

		if isHDR && !preserveHDR {
			if sel.Filter != ffmpeg.BackendVulkan || !hw.Filters.VulkanLibplacebo {
				return false
			}
			if ready != nil {
				rb := normalizeHelperHWBackend(ready.HWBackend)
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
				if !ready.HWContextWarm || normalizeHelperHWBackend(ready.HWBackend) != normalizeHelperHWBackend(sel.Encode) {
					return false
				}
			}
			if sel.Decode != "" && sel.Decode != ffmpeg.BackendSoftware {
				if !ready.HWContextWarm || normalizeHelperHWBackend(ready.HWBackend) != normalizeHelperHWBackend(sel.Decode) {
					return false
				}
			}
		}
		return true

	default:
		return false
	}
}

func normalizeHelperHWBackend(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case ffmpeg.BackendNVENC, ffmpeg.BackendCUDA:
		return ffmpeg.BackendCUDA
	case ffmpeg.BackendVAAPI:
		return ffmpeg.BackendVAAPI
	case ffmpeg.BackendQSV:
		return ffmpeg.BackendQSV
	case ffmpeg.BackendVulkan:
		return ffmpeg.BackendVulkan
	default:
		return ffmpeg.BackendSoftware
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
