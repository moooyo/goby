package compute

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
)

// HelperRuntimeConfig configures local resident Rust goby-media-worker pool
// construction, startup hardware probing, and local transcode runner assembly.
type HelperRuntimeConfig struct {
	DatasetGeneration string
	NodeID            string
	HelperBin         string
	HelperArgs        []string
	HWBackend         string
	HWDevice          string
	LocalHardware     *ffmpeg.HardwareMatrix
	GPUCacheDir       string
	WarmPoolSize      int
	MaxJobsPerHelper  int
	TranscodeRunner   BackendRunner
	Now               func() time.Time
	Logger            *slog.Logger
}

// HelperRuntime holds the five latency- and profile-isolated resident Rust
// goby-media-worker pools:
//   - WarmPool    (`--profile gpu`): interactive GPU/video transcoding
//   - AudioPool   (`--profile cpu`): interactive CPU-only audio_cmaf transcoding
//   - FastCPUPool (`--profile cpu`): interactive low-latency resize_image
//   - BGPool      (`--profile cpu`): background batch probe, extract_subs, build_bif, detect_markers
//   - FontPool    (`--profile font`): interactive ASS subset_font (zero libav* footprint)
type HelperRuntime struct {
	HelperBin       string
	LocalHW         ffmpeg.HardwareMatrix
	LocalSWEncoders []string
	WarmPool        *gpupool.Pool
	AudioPool       *gpupool.Pool
	FastCPUPool     *gpupool.Pool
	BGPool          *gpupool.Pool
	FontPool        *gpupool.Pool
	Runner          BackendRunner

	nodeID string
	logger *slog.Logger
}

// BuildHelperPoolsAndRunner probes local hardware/software encoders, constructs
// the five lane- and profile-isolated resident goby-media-worker pools, and
// wires the local transcode BackendRunner.
func BuildHelperPoolsAndRunner(cfg HelperRuntimeConfig) *HelperRuntime {
	helperBin := ResolveLocalHelperBin(cfg.HelperBin)

	var (
		localHW         ffmpeg.HardwareMatrix
		localSWEncoders []string
	)
	if cfg.LocalHardware != nil {
		localHW = *cfg.LocalHardware
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, localSWEncoders = ProbeHardwareWithEncoders(probeCtx, helperBin, ffmpeg.BackendSoftware, "")
			probeCancel()
		}
	} else {
		backend := strings.ToLower(strings.TrimSpace(cfg.HWBackend))
		if backend == "" {
			backend = ffmpeg.BackendSoftware
		}
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			localHW, localSWEncoders = ProbeHardwareWithEncoders(probeCtx, helperBin, backend, cfg.HWDevice)
			probeCancel()
			if backend != ffmpeg.BackendSoftware && cfg.Logger != nil {
				cfg.Logger.Info("local hardware probe complete",
					"node_id", cfg.NodeID,
					"helper_bin", helperBin,
					"requested_backend", backend,
					"backend", localHW.Backend,
					"device", localHW.DevicePath,
					"vendor", localHW.Vendor,
					"decode_codecs", len(localHW.Decode),
					"encode_codecs", len(localHW.Encode),
				)
			}
		} else {
			localHW = ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		}
	}

	var (
		warmPool    *gpupool.Pool
		audioPool   *gpupool.Pool
		fastCPUPool *gpupool.Pool
		bgPool      *gpupool.Pool
		fontPool    *gpupool.Pool
	)
	if helperBin != "" {
		resolvedCacheDir, _, cacheErr := gpupool.PrepareGPUCacheEnv(cfg.GPUCacheDir)
		if cacheErr != nil && cfg.Logger != nil {
			cfg.Logger.Warn("failed to prepare local GPU shader cache directory",
				"node_id", cfg.NodeID,
				"cache_dir", cfg.GPUCacheDir,
				"err", cacheErr,
			)
		}
		// When HelperArgs are supplied (test mock subprocess harnesses), pass
		// them verbatim; otherwise select the goby-media-worker profile flag.
		profileArgs := func(profile string) []string {
			if len(cfg.HelperArgs) > 0 {
				return cfg.HelperArgs
			}
			return []string{"--profile", profile}
		}
		swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		warmPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("gpu"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         cfg.WarmPoolSize,
			MinWarmProcs:     1,
			IdleReapTimeout:  5 * time.Minute,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         localHW,
			Logger:           cfg.Logger,
		})
		// Dedicated elastic CPU pool for interactive audio_cmaf transcoding.
		audioPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
		// Dedicated elastic CPU pool for interactive low-latency resize_image
		// so batch scans/BIF never head-of-line block UI responses.
		fastCPUPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
		// Background batch pool for probe, extract_subs, build_bif, detect_markers.
		bgPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneBackground,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
		// Dedicated zero-libav elastic pool for interactive ASS font subsetting.
		fontPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("font"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
	}

	tcRunner := cfg.TranscodeRunner
	if tcRunner == nil {
		tcRunner = &HelperPoolRunner{
			Pool:      warmPool,
			AudioPool: audioPool,
			Hardware:  localHW,
		}
	}

	return &HelperRuntime{
		HelperBin:       helperBin,
		LocalHW:         localHW,
		LocalSWEncoders: localSWEncoders,
		WarmPool:        warmPool,
		AudioPool:       audioPool,
		FastCPUPool:     fastCPUPool,
		BGPool:          bgPool,
		FontPool:        fontPool,
		Runner:          tcRunner,
		nodeID:          cfg.NodeID,
		logger:          cfg.Logger,
	}
}

func (rt *HelperRuntime) startElasticPool(ctx context.Context, pool *gpupool.Pool, label string) {
	if pool == nil {
		return
	}
	startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
	defer startCancel()
	if err := pool.Start(startCtx); err != nil && rt.logger != nil {
		rt.logger.Warn(label+" media engine pool startup had errors",
			"node_id", rt.nodeID,
			"err", err,
		)
	}
}

// Start warms GPU shader caches when hardware acceleration is active and starts
// all configured resident Rust helper pools.
func (rt *HelperRuntime) Start(ctx context.Context) {
	if rt == nil {
		return
	}
	if rt.WarmPool != nil {
		if rt.LocalHW.Backend != "" && rt.LocalHW.Backend != ffmpeg.BackendSoftware {
			warmCtx, warmCancel := context.WithTimeout(ctx, 15*time.Second)
			warmRes := gpupool.WarmupGPUCaches(warmCtx, rt.HelperBin, rt.LocalHW, rt.WarmPool.CacheDir())
			warmCancel()
			rt.WarmPool.SetWarmupResult(warmRes)
		}
		startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := rt.WarmPool.Start(startCtx); startErr != nil {
			if rt.logger != nil {
				rt.logger.Error("resident Rust media engine interactive pool startup had errors",
					"node_id", rt.nodeID,
					"err", startErr,
				)
			}
		} else if rt.logger != nil {
			st := rt.WarmPool.Stats()
			rt.logger.Info("local warm GPU helper pool initialized",
				"node_id", rt.nodeID,
				"pool_size", st.PoolSize,
				"warm_ready", st.WarmReady,
				"shaders_warmed", st.ShadersWarmed,
				"cache_dir", st.CacheDir,
			)
		}
		startCancel()
	}

	rt.startElasticPool(ctx, rt.AudioPool, "audio CPU")
	rt.startElasticPool(ctx, rt.FastCPUPool, "fast interactive CPU")
	rt.startElasticPool(ctx, rt.BGPool, "background CPU")
	rt.startElasticPool(ctx, rt.FontPool, "font subset")
}

// Close gracefully terminates all configured resident helper pools.
func (rt *HelperRuntime) Close(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	var errs []error
	for _, pool := range []*gpupool.Pool{
		rt.BGPool,
		rt.FastCPUPool,
		rt.FontPool,
		rt.AudioPool,
		rt.WarmPool,
	} {
		if pool != nil {
			if err := pool.Close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
