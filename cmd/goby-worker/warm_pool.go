package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const defaultWorkerAudioPoolSize = 4

// WarmPoolConfig configures a WarmPoolExecutor backed by resident goby-gpu-helper
// (GPU video) and optional elastic goby-cpu-helper (CPU audio) subprocesses.
type WarmPoolConfig struct {
	HelperBin          string
	HelperArgs         []string
	CPUHelperBin       string
	CPUHelperArgs      []string
	PoolSize           int
	AudioPoolSize      int
	MaxJobsPerHelper   int
	StartupTimeout     time.Duration
	CancelTimeout      time.Duration
	RespawnBaseBackoff time.Duration
	RespawnMaxBackoff  time.Duration
	CacheDir           string
	Hardware           ffmpeg.HardwareMatrix
	PoisonTTL          time.Duration
	Now                func() time.Time
	Fallback           StreamExecutor // optional test-only fallback executor
	Logger             *slog.Logger
}

// WarmPoolStats exposes live operational metrics for the persistent GPU helper pool.
type WarmPoolStats = gpupool.Stats

// WarmPoolExecutor implements StreamExecutor over the shared compute.HelperExecutor
// core (internal/core/compute) so remote goby-worker nodes execute with identical
// pool routing, capability pre-checks, crash retries, and poison-asset circuit
// breaking as local goby nodes.
type WarmPoolExecutor struct {
	pool          *gpupool.Pool
	audioPool     *gpupool.Pool
	audioPoolSize int
	hw            ffmpeg.HardwareMatrix
	exec          compute.HelperExecutor
	fallback      StreamExecutor
	retrySeq      atomic.Uint64
}

// NewWarmPoolExecutor constructs a WarmPoolExecutor backed by gpupool.Pool and
// optional elastic CPU AudioPool via the canonical compute.HelperExecutor.
func NewWarmPoolExecutor(cfg WarmPoolConfig) *WarmPoolExecutor {
	maxJobs := cfg.MaxJobsPerHelper
	if maxJobs <= 0 {
		maxJobs = defaultMaxJobsPerHelper
	}
	acquireWait := 3 * time.Second
	if cfg.Fallback != nil {
		acquireWait = 0 // use gpupool default 250ms when test fallback executor is configured
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin:          cfg.HelperBin,
		HelperArgs:         cfg.HelperArgs,
		Lane:               helperwire.LaneInteractive,
		PoolSize:           cfg.PoolSize,
		MaxJobsPerHelper:   maxJobs,
		StartupTimeout:     cfg.StartupTimeout,
		CancelTimeout:      cfg.CancelTimeout,
		AcquireWait:        acquireWait,
		RespawnBaseBackoff: cfg.RespawnBaseBackoff,
		RespawnMaxBackoff:  cfg.RespawnMaxBackoff,
		CacheDir:           cfg.CacheDir,
		Hardware:           cfg.Hardware,
		Logger:             cfg.Logger,
	})

	var (
		audioPool     *gpupool.Pool
		audioPoolSize int
	)
	if cpuBin := strings.TrimSpace(cfg.CPUHelperBin); cpuBin != "" {
		audioPoolSize = cfg.AudioPoolSize
		if audioPoolSize <= 0 {
			audioPoolSize = defaultWorkerAudioPoolSize
		}
		audioArgs := cfg.CPUHelperArgs
		if len(audioArgs) == 0 && cpuBin == cfg.HelperBin {
			audioArgs = cfg.HelperArgs
		}
		audioPool = gpupool.New(gpupool.Config{
			HelperBin:          cpuBin,
			HelperArgs:         audioArgs,
			Lane:               helperwire.LaneInteractive,
			PoolSize:           audioPoolSize,
			MinWarmProcs:       0,
			IdleReapTimeout:    60 * time.Second,
			MaxJobsPerHelper:   maxJobs,
			StartupTimeout:     cfg.StartupTimeout,
			CancelTimeout:      cfg.CancelTimeout,
			AcquireWait:        acquireWait,
			RespawnBaseBackoff: cfg.RespawnBaseBackoff,
			RespawnMaxBackoff:  cfg.RespawnMaxBackoff,
			CacheDir:           cfg.CacheDir,
			Hardware:           ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			Logger:             cfg.Logger,
		})
	}

	return &WarmPoolExecutor{
		pool:          pool,
		audioPool:     audioPool,
		audioPoolSize: audioPoolSize,
		hw:            cfg.Hardware,
		exec: compute.HelperExecutor{
			Pool:      pool,
			AudioPool: audioPool,
			Hardware:  cfg.Hardware,
			PoisonTTL: cfg.PoisonTTL,
			Now:       cfg.Now,
		},
		fallback: cfg.Fallback,
	}
}

// SetWarmupResult records shader warmup statistics reported by WarmupGPUCaches.
func (e *WarmPoolExecutor) SetWarmupResult(res WarmupResult) {
	e.pool.SetWarmupResult(res)
}

// Stats returns a point-in-time snapshot of GPU warm pool utilization and counters.
func (e *WarmPoolExecutor) Stats() WarmPoolStats {
	return e.pool.Stats()
}

// AudioStats returns a point-in-time snapshot of the dedicated CPU audio pool
// when configured, or nil when running in single-pool mode.
func (e *WarmPoolExecutor) AudioStats() *WarmPoolStats {
	if e == nil || e.audioPool == nil {
		return nil
	}
	st := e.audioPool.Stats()
	return &st
}

// HasDedicatedAudioPool reports whether audio_cmaf jobs run on an isolated
// software CPU pool without consuming GPU video encode slots.
func (e *WarmPoolExecutor) HasDedicatedAudioPool() bool {
	return e != nil && e.exec.HasDedicatedAudioPool()
}

// AudioPoolSize returns the configured concurrency cap of the dedicated CPU
// audio pool, or 0 when no dedicated audio pool is configured.
func (e *WarmPoolExecutor) AudioPoolSize() int {
	if !e.HasDedicatedAudioPool() {
		return 0
	}
	return e.audioPoolSize
}

// LastHelperPID returns the OS PID of the most recent resident GPU helper that
// handled a job, or 0 if no helper job has run yet.
func (e *WarmPoolExecutor) LastHelperPID() int {
	return e.pool.LastHelperPID()
}

// LastAudioHelperPID returns the OS PID of the most recent CPU audio helper
// that handled a job, or 0 if no dedicated audio pool job has run yet.
func (e *WarmPoolExecutor) LastAudioHelperPID() int {
	if e == nil || e.audioPool == nil {
		return 0
	}
	return e.audioPool.LastHelperPID()
}

// ActiveHelperPIDs returns the OS PIDs of all currently registered resident GPU helpers.
func (e *WarmPoolExecutor) ActiveHelperPIDs() []int {
	return e.pool.ActiveHelperPIDs()
}

// Start spawns resident GPU helper subprocesses and activates the elastic CPU audio pool.
func (e *WarmPoolExecutor) Start(ctx context.Context) error {
	var errs []error
	if e.pool != nil {
		if err := e.pool.Start(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if e.audioPool != nil {
		if err := e.audioPool.Start(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close gracefully shuts down all resident GPU and CPU audio helpers.
func (e *WarmPoolExecutor) Close(ctx context.Context) error {
	var errs []error
	if e.pool != nil {
		if err := e.pool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if e.audioPool != nil {
		if err := e.audioPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ExecuteWindowMediaFrames runs a windowed transcode on the canonical
// compute.HelperExecutor (routing audio_cmaf to the CPU AudioPool when enabled
// and window_cmaf to the GPU pool) and streams verbatim 32-byte mediaframe.v1
// frames directly to emit.
func (e *WarmPoolExecutor) ExecuteWindowMediaFrames(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit MediaFrameEmitter,
) error {
	if err := validateWindowJob(job); err != nil {
		return err
	}

	var ephemeralSubTmp string
	defer func() {
		if ephemeralSubTmp != "" {
			_ = os.Remove(ephemeralSubTmp)
		}
	}()
	if job.Mode == modeWindowCMAF && job.WindowSpec != nil &&
		job.WindowSpec.BurnSubtitlePath == "" && len(job.WindowSpec.BurnSubtitleData) > 0 {
		tmpPath, err := compute.WriteEphemeralBurnSubtitle(job.WindowSpec.BurnSubtitleData, job.WindowSpec.BurnSubtitleExt)
		if err != nil {
			return fmt.Errorf("materialize inline burn subtitle: %w", err)
		}
		ephemeralSubTmp = tmpPath
		specCopy := *job.WindowSpec
		specCopy.BurnSubtitlePath = tmpPath
		job.WindowSpec = &specCopy
	}

	runFallback := func() error {
		if e.fallback == nil {
			return errors.New("warm pool fallback executor is not configured")
		}
		return e.fallback.ExecuteWindowMediaFrames(ctx, job, input, emit)
	}

	targetPool := e.exec.PoolForMode(job.Mode)
	if targetPool == nil || !targetPool.Enabled() {
		if e.pool != nil {
			e.pool.RecordFallback()
		}
		return runFallback()
	}

	payload, _, err := compute.BuildWindowJobHelperPayload(job, e.hw)
	if err != nil {
		return err
	}

	// Only range_url jobs can be transparently retried on pre-emission helper
	// crash because demux_stream reads from a single-pass HTTP request body.
	canRetry := job.InputMode == inputModeRangeURL
	baseJobID := payload.JobID

	execErr := e.exec.Execute(ctx, compute.HelperExecRequest{
		Payload:       payload,
		EffectiveHW:   e.hw,
		AssetID:       job.AssetID,
		MediaRevision: job.MediaRevision,
		ConsumeOpts:   cmafConsumeOptions(job),
		CanRetryInput: canRetry,
		HasFallback:   e.fallback != nil,
		NextJobID: func() string {
			return fmt.Sprintf("%s-r%d", baseJobID, e.retrySeq.Add(1))
		},
		OpenInput: func(_ context.Context, _ int, _ *helperwire.JobStartPayload) (io.Reader, func(), error) {
			return input, nil, nil
		},
		Emit: func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error {
			return forwardMediaFramePart(segIndex, hdr, data, isFinal, emit)
		},
	})
	if errors.Is(execErr, compute.ErrHelperDeclined) {
		return runFallback()
	}
	return execErr
}

func buildHelperJobStartPayload(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix) (helperwire.JobStartPayload, error) {
	payload, _, err := compute.BuildWindowJobHelperPayload(job, hw)
	return payload, err
}

func helperSupportsJob(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	return compute.HelperSupportsWindowJob(job, hw, ready)
}
