package compute

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
)

// HelperRuntimeConfig configures local resident Rust goby-media-worker pool
// construction, startup hardware probing, and local transcode runner assembly.
type HelperRuntimeConfig struct {
	NodeID           string
	HelperBin        string
	HelperArgs        []string
	HWBackend         string
	HWDevice          string
	LocalHardware     *hwspec.HardwareMatrix
	GPUCacheDir       string
	WarmPoolSize      int
	MaxJobsPerHelper  int
	TranscodeRunner   BackendRunner
	Now               func() time.Time
	Logger            *slog.Logger
}

// HelperRuntime holds the latency- and profile-isolated resident Rust
// goby-media-worker pools:
//   - VideoPool          (`--profile gpu`, interactive): video/muxed window_cmaf transcoding
//   - AudioCPUPool       (`--profile cpu`, interactive): dedicated audio_cmaf transcoding (never starved by image/font bursts)
//   - InteractiveCPUPool (`--profile cpu`, interactive): resize_image, subset_font
//   - BackgroundCPUPool  (`--profile cpu`, background):  probe, extract_subs, build_bif, detect_markers
type HelperRuntime struct {
	HelperBin          string
	LocalHW            hwspec.HardwareMatrix
	LocalSWEncoders    []string
	VideoPool          *gpupool.Pool
	AudioCPUPool       *gpupool.Pool
	InteractiveCPUPool *gpupool.Pool
	BackgroundCPUPool  *gpupool.Pool
	Runner             BackendRunner

	nodeID string
	logger *slog.Logger
}

func defaultCPUPoolSize() int {
	return max(4, min(runtime.GOMAXPROCS(0), 8))
}

// BuildHelperPoolsAndRunner probes local hardware/software encoders, constructs
// the three lane- and profile-isolated resident goby-media-worker pools, and
// wires the local transcode BackendRunner.
func BuildHelperPoolsAndRunner(cfg HelperRuntimeConfig) *HelperRuntime {
	helperBin := ResolveLocalHelperBin(cfg.HelperBin)

	var (
		localHW         hwspec.HardwareMatrix
		localSWEncoders []string
	)
	if cfg.LocalHardware != nil {
		localHW = *cfg.LocalHardware
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, localSWEncoders = gpupool.ProbeHardwareWithHelper(probeCtx, helperBin, hwspec.BackendSoftware, "")
			probeCancel()
		}
	} else {
		backend := strings.ToLower(strings.TrimSpace(cfg.HWBackend))
		if backend == "" {
			backend = hwspec.BackendSoftware
		}
		if helperBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			localHW, localSWEncoders = gpupool.ProbeHardwareWithHelper(probeCtx, helperBin, backend, cfg.HWDevice)
			probeCancel()
			if backend != hwspec.BackendSoftware && cfg.Logger != nil {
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
			localHW = hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
		}
	}

	var (
		videoPool          *gpupool.Pool
		audioCPUPool       *gpupool.Pool
		interactiveCPUPool *gpupool.Pool
		backgroundCPUPool  *gpupool.Pool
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
		swHW := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
		cpuPoolSize := defaultCPUPoolSize()
		videoPool = gpupool.New(gpupool.Config{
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
		// Dedicated elastic CPU pool for audio_cmaf so poster resize_image /
		// subset_font bursts on InteractiveCPUPool can never starve playback audio.
		audioCPUPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         cpuPoolSize,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
		// Elastic interactive CPU pool for resize_image and subset_font so GPU
		// video slots and audio_cmaf workers stay isolated from UI bursts.
		interactiveCPUPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneInteractive,
			PoolSize:         cpuPoolSize,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         swHW,
			Logger:           cfg.Logger,
		})
		// Background batch pool for probe, extract_subs, build_bif, detect_markers.
		backgroundCPUPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       profileArgs("cpu"),
			Lane:             helperwire.LaneBackground,
			PoolSize:         cpuPoolSize,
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
			Pool:      videoPool,
			AudioPool: audioCPUPool,
			Hardware:  localHW,
			Now:       cfg.Now,
		}
	}

	return &HelperRuntime{
		HelperBin:          helperBin,
		LocalHW:            localHW,
		LocalSWEncoders:    localSWEncoders,
		VideoPool:          videoPool,
		AudioCPUPool:       audioCPUPool,
		InteractiveCPUPool: interactiveCPUPool,
		BackgroundCPUPool:  backgroundCPUPool,
		Runner:             tcRunner,
		nodeID:             cfg.NodeID,
		logger:             cfg.Logger,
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
	if rt.VideoPool != nil {
		if rt.LocalHW.Backend != "" && rt.LocalHW.Backend != hwspec.BackendSoftware {
			warmCtx, warmCancel := context.WithTimeout(ctx, 15*time.Second)
			warmRes := gpupool.WarmupGPUCaches(warmCtx, rt.HelperBin, rt.LocalHW, rt.VideoPool.CacheDir())
			warmCancel()
			rt.VideoPool.SetWarmupResult(warmRes)
		}
		startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := rt.VideoPool.Start(startCtx); startErr != nil {
			if rt.logger != nil {
				rt.logger.Error("resident Rust media engine video pool startup had errors",
					"node_id", rt.nodeID,
					"err", startErr,
				)
			}
		} else if rt.logger != nil {
			st := rt.VideoPool.Stats()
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

	rt.startElasticPool(ctx, rt.AudioCPUPool, "audio CPU")
	rt.startElasticPool(ctx, rt.InteractiveCPUPool, "interactive CPU")
	rt.startElasticPool(ctx, rt.BackgroundCPUPool, "background CPU")
}

// Close gracefully terminates all configured resident helper pools.
func (rt *HelperRuntime) Close(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	var errs []error
	for _, pool := range []*gpupool.Pool{
		rt.BackgroundCPUPool,
		rt.InteractiveCPUPool,
		rt.AudioCPUPool,
		rt.VideoPool,
	} {
		if pool != nil {
			if err := pool.Close(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
