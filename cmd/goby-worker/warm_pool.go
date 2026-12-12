package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

// WarmPoolConfig configures a WarmPoolExecutor backed by resident goby-gpu-helper
// subprocesses that keep GPU device contexts warm across seeks and jobs.
type WarmPoolConfig struct {
	HelperBin          string
	HelperArgs         []string
	PoolSize           int
	SessionsPerHelper  int
	MaxJobsPerHelper   int
	StartupTimeout     time.Duration
	CancelTimeout      time.Duration
	RespawnBaseBackoff time.Duration
	RespawnMaxBackoff  time.Duration
	CacheDir           string
	Hardware           ffmpeg.HardwareMatrix
	Fallback           StreamExecutor // optional test-only fallback executor
	Logger             *slog.Logger
}

// WarmPoolStats exposes live operational metrics for the persistent GPU helper pool.
type WarmPoolStats = gpupool.Stats

// WarmPoolExecutor implements StreamExecutor over the shared resident Rust
// goby-gpu-helper pool (internal/kernel/gpupool.Pool) using the canonical
// compute.BuildHelperPayload + compute.ConsumeMediaFrameStream pipeline.
type WarmPoolExecutor struct {
	pool     *gpupool.Pool
	hw       ffmpeg.HardwareMatrix
	fallback StreamExecutor
}

// NewWarmPoolExecutor constructs a WarmPoolExecutor backed by gpupool.Pool.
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
		PoolSize:           cfg.PoolSize,
		SessionsPerHelper:  cfg.SessionsPerHelper,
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
	return &WarmPoolExecutor{
		pool:     pool,
		hw:       cfg.Hardware,
		fallback: cfg.Fallback,
	}
}

// SetWarmupResult records shader warmup statistics reported by WarmupGPUCaches.
func (e *WarmPoolExecutor) SetWarmupResult(res WarmupResult) {
	e.pool.SetWarmupResult(res)
}

// Stats returns a point-in-time snapshot of warm pool utilization and counters.
func (e *WarmPoolExecutor) Stats() WarmPoolStats {
	return e.pool.Stats()
}

// LastHelperPID returns the OS PID of the most recent resident helper that
// handled a job, or 0 if no helper job has run yet.
func (e *WarmPoolExecutor) LastHelperPID() int {
	return e.pool.LastHelperPID()
}

// ActiveHelperPIDs returns the OS PIDs of all currently registered resident helpers.
func (e *WarmPoolExecutor) ActiveHelperPIDs() []int {
	return e.pool.ActiveHelperPIDs()
}

// Start spawns PoolSize resident helper subprocesses in parallel.
func (e *WarmPoolExecutor) Start(ctx context.Context) error {
	return e.pool.Start(ctx)
}

// Close gracefully shuts down all resident helpers.
func (e *WarmPoolExecutor) Close(ctx context.Context) error {
	return e.pool.Close(ctx)
}

// ExecuteWindow executes a windowed CMAF transcode job on a pre-warmed resident
// goby-gpu-helper subprocess.
func (e *WarmPoolExecutor) ExecuteWindow(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit FrameEmitter,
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
		tmpPath, err := writeEphemeralBurnSubtitle(job.WindowSpec.BurnSubtitleData, job.WindowSpec.BurnSubtitleExt)
		if err != nil {
			return fmt.Errorf("materialize inline burn subtitle: %w", err)
		}
		ephemeralSubTmp = tmpPath
		specCopy := *job.WindowSpec
		specCopy.BurnSubtitlePath = tmpPath
		job.WindowSpec = &specCopy
	}

	if !e.pool.Enabled() || !helperSupportsJob(job, e.hw, nil) {
		e.pool.RecordFallback()
		return e.runFallback(ctx, job, input, emit)
	}

	payload, err := buildHelperJobStartPayload(job, e.hw)
	if err != nil {
		return err
	}

	err = e.pool.RunJob(ctx, payload, input, func(r io.Reader) (bool, error) {
		return runCMAFPipeline(r, job, emit)
	})
	if errors.Is(err, gpupool.ErrFallbackRequired) {
		return e.runFallback(ctx, job, input, emit)
	}
	return err
}

func (e *WarmPoolExecutor) runFallback(
	ctx context.Context,
	job workerwire.WindowJobHeader,
	input io.Reader,
	emit FrameEmitter,
) error {
	if e.fallback == nil {
		return errors.New("warm pool fallback executor is not configured")
	}
	return e.fallback.ExecuteWindow(ctx, job, input, emit)
}

func buildHelperJobStartPayload(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix) (helperwire.JobStartPayload, error) {
	inputURL := ""
	if job.InputMode == inputModeRangeURL {
		inputURL = job.SourceRangeURL
	}
	var startMS int64
	if job.Mode == modeAudioCMAF && job.AudioSpec != nil && job.AudioSpec.StartMS == 0 && len(job.SegmentSchedule) > 0 && job.SegmentSchedule[0].StartMS > 0 {
		startMS = job.SegmentSchedule[0].StartMS
	}
	var audioSchedule []cmaf.SegmentSpec
	if job.Mode == modeAudioCMAF && len(job.SegmentSchedule) > 0 {
		audioSchedule = make([]cmaf.SegmentSpec, len(job.SegmentSchedule))
		for i, sw := range job.SegmentSchedule {
			audioSchedule[i] = cmaf.SegmentSpec{StartMS: sw.StartMS, EndMS: sw.EndMS}
		}
	}
	payload, _, _, err := compute.BuildHelperPayload(compute.HelperPayloadInput{
		JobID:            job.JobID,
		StreamKey:        job.StreamKey,
		Mode:             job.Mode,
		InputMode:        job.InputMode,
		InputURL:         inputURL,
		DemuxInputFormat: job.DemuxInputFormat,
		StartMS:          startMS,
		StartSegment:     job.StartSegment,
		GridDurationMS:   defaultGridDurationMS,
		UseAudioSchedule: len(audioSchedule) > 0,
		AudioSchedule:    audioSchedule,
		WindowSpec:       job.WindowSpec,
		AudioSpec:        job.AudioSpec,
	}, hw)
	return payload, err
}

func helperSupportsJob(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	if job.Mode == modeWindowCMAF && job.WindowSpec != nil {
		if strings.TrimSpace(job.WindowSpec.BurnSubtitleCodec) != "" {
			return false
		}
	}
	payload, err := buildHelperJobStartPayload(job, hw)
	if err != nil {
		return false
	}
	return gpupool.HelperSupportsJob(payload, hw, ready)
}
