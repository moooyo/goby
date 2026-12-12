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
type WarmPoolStats = gpupool.Stats

// WarmPoolExecutor implements StreamExecutor by delegating resident helper
// lifecycle, dual Unix domain socket IPC, and instant control-socket
// cancellation to the shared internal/kernel/gpupool.Pool, with transparent
// fallback to CLI FFmpeg whenever a helper is unavailable or declines a job.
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
		acquireWait = 0 // use gpupool default 250ms when fallback executor is configured
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin:          cfg.HelperBin,
		HelperArgs:         cfg.HelperArgs,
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

// Close gracefully shuts down all resident helpers and removes socket dirs.
func (e *WarmPoolExecutor) Close(ctx context.Context) error {
	return e.pool.Close(ctx)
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
	payload := helperwire.JobStartPayload{
		JobID:                   job.JobID,
		StreamKey:               job.StreamKey,
		Mode:                    job.Mode,
		InputMode:               job.InputMode,
		VideoStreamIndex:        -1,
		AudioStreamIndex:        -1,
		VAAPIVulkanReverseHWMap: hw.Filters.VAAPIVulkanReverseHWMap,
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
			BurnSubtitle:     s.BurnSubtitlePath != "" || len(s.BurnSubtitleData) > 0 || strings.TrimSpace(s.BurnSubtitleCodec) != "",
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
		payload.BurnSubtitlePath = s.BurnSubtitlePath
		payload.BurnSubtitleCodec = s.BurnSubtitleCodec
		if s.BurnSubtitleStreamIndex >= 0 {
			idx := s.BurnSubtitleStreamIndex
			payload.BurnSubtitleStreamIndex = &idx
		}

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

func helperSupportsJob(job workerwire.WindowJobHeader, hw ffmpeg.HardwareMatrix, ready *helperwire.ReadyPayload) bool {
	if job.Mode == modeWindowCMAF && job.WindowSpec != nil {
		s := job.WindowSpec
		// Bitmap overlay burn-in (PGS/VobSub) requires multi-input filter_complex
		// graphs that goby-gpu-helper does not implement yet; text subtitles
		// (BurnSubtitlePath / inline BurnSubtitleData) are supported directly via
		// libavfilter subtitles=filename=... inside video.rs.
		if strings.TrimSpace(s.BurnSubtitleCodec) != "" {
			return false
		}
	}
	payload, err := buildHelperJobStartPayload(job, hw)
	if err != nil {
		return false
	}
	return gpupool.HelperSupportsJob(payload, hw, ready)
}
