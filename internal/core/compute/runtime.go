package compute

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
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
	VideoWorkerBin   string
	CPUWorkerBin     string
	HelperArgs       []string
	HWBackend        string
	HWDevice         string
	LocalHardware    *hwspec.HardwareMatrix
	GPUCacheDir      string
	WarmPoolSize     int
	MaxJobsPerHelper int
	TranscodeRunner  BackendRunner
	Now              func() time.Time
	Logger           *slog.Logger
}

// HelperRuntime holds the binary- and fault-domain-isolated resident Rust worker pools:
//   - VideoPool (`goby-video-worker`, 1 Process = 1 Fault Domain): GPU/SW video-only window_cmaf
//   - CPUPool   (`goby-cpu-worker`, foreground interactive lane + resident memfd slab IPC):
//     stateful audio_cmaf + interactive remux/resize_image/subset_font/scan_font_names
//   - BGCPUPool (`goby-cpu-worker`, dedicated background lane, scale-to-zero):
//     probe, extract_subs, build_bif, analyze_video, detect_markers
type HelperRuntime struct {
	HelperBin       string
	VideoWorkerBin  string
	CPUWorkerBin    string
	LocalHW         hwspec.HardwareMatrix
	LocalSWEncoders []string
	VideoPool       *gpupool.Pool
	CPUPool         *gpupool.Pool
	BGCPUPool       *gpupool.Pool
	Runner          BackendRunner

	nodeID string
	logger *slog.Logger
}

func defaultCPUPoolSize() int {
	return max(4, min(runtime.GOMAXPROCS(0), 8))
}

func defaultBGCPUPoolSize() int {
	return max(2, min(runtime.GOMAXPROCS(0)/2, 4))
}

// BuildHelperPoolsAndRunner probes local hardware/software encoders, constructs
// the lane- and binary-isolated resident Rust worker pools, and wires the local
// transcode BackendRunner.
func BuildHelperPoolsAndRunner(cfg HelperRuntimeConfig) *HelperRuntime {
	videoBin, cpuBin := ResolveWorkerBinsWithOverrides(cfg.HelperBin, cfg.VideoWorkerBin, cfg.CPUWorkerBin)
	helperBin := videoBin

	var (
		localHW         hwspec.HardwareMatrix
		localSWEncoders []string
	)
	if cfg.LocalHardware != nil {
		localHW = *cfg.LocalHardware
		if videoBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, localSWEncoders = gpupool.ProbeHardwareWithHelperLogged(probeCtx, videoBin, hwspec.BackendSoftware, "", cfg.Logger)
			probeCancel()
		}
	} else {
		backend := strings.ToLower(strings.TrimSpace(cfg.HWBackend))
		if backend == "" {
			backend = hwspec.BackendSoftware
		}
		if videoBin != "" {
			probeCtx, probeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			localHW, localSWEncoders = gpupool.ProbeHardwareWithHelperLogged(probeCtx, videoBin, backend, cfg.HWDevice, cfg.Logger)
			probeCancel()
			if backend != hwspec.BackendSoftware && cfg.Logger != nil {
				cfg.Logger.Info("local hardware probe complete",
					"node_id", cfg.NodeID,
					"helper_bin", videoBin,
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
		videoPool *gpupool.Pool
		cpuPool   *gpupool.Pool
		bgCPUPool *gpupool.Pool
	)
	if videoBin != "" || cpuBin != "" {
		resolvedCacheDir, _, cacheErr := gpupool.PrepareGPUCacheEnv(cfg.GPUCacheDir)
		if cacheErr != nil && cfg.Logger != nil {
			cfg.Logger.Warn("failed to prepare local GPU shader cache directory",
				"node_id", cfg.NodeID,
				"cache_dir", cfg.GPUCacheDir,
				"err", cacheErr,
			)
		}
		// Dedicated split binaries (`goby-video-worker` / `goby-cpu-worker`) need
		// zero CLI profile flags. When running with custom HelperArgs (test mock
		// harnesses) pass them verbatim; when pointing at a legacy single
		// `goby-media-worker` binary pass `--profile gpu|cpu`.
		workerArgs := func(binPath, legacyProfile string) []string {
			if len(cfg.HelperArgs) > 0 {
				return cfg.HelperArgs
			}
			base := filepath.Base(binPath)
			if base == "goby-video-worker" || base == "goby-cpu-worker" {
				return nil
			}
			return []string{"--profile", legacyProfile}
		}
		isSplitCPU := filepath.Base(cpuBin) == "goby-cpu-worker"
		statelessConcurrency := 1
		if isSplitCPU {
			statelessConcurrency = min(4, defaultCPUPoolSize())
		}
		swHW := hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}
		cpuPoolSize := defaultCPUPoolSize()
		bgPoolSize := defaultBGCPUPoolSize()
		bgConcurrency := 1
		if isSplitCPU {
			bgConcurrency = min(2, bgPoolSize)
		}
		bgMaxConcurrent := max(1, (cpuPoolSize*statelessConcurrency)/2)

		videoPool = gpupool.New(gpupool.Config{
			HelperBin:        videoBin,
			HelperArgs:       workerArgs(videoBin, "gpu"),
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
		// Foreground interactive CPU pool (`goby-cpu-worker`): dedicated to live
		// audio_cmaf, Tier-1 remux, interactive resize_image/subset_font/scan_font_names.
		cpuPool = gpupool.New(gpupool.Config{
			HelperBin:                  cpuBin,
			HelperArgs:                 workerArgs(cpuBin, "cpu"),
			Lane:                       helperwire.LaneInteractive,
			PoolSize:                   cpuPoolSize,
			MinWarmProcs:               0,
			IdleReapTimeout:            60 * time.Second,
			MaxJobsPerHelper:           cfg.MaxJobsPerHelper,
			MaxConcurrentJobsPerHelper: statelessConcurrency,
			BackgroundMaxConcurrent:    bgMaxConcurrent,
			EnableSlabIPC:              isSplitCPU,
			AcquireWait:                3 * time.Second,
			CacheDir:                   resolvedCacheDir,
			Hardware:                   swHW,
			Logger:                     cfg.Logger,
		})
		// Dedicated background CPU pool (`goby-cpu-worker`): isolates heavy batch
		// ingest/probe/analyze_video/extract_subs/build_bif/detect_markers jobs in
		// separate OS processes so background faults or CPU bursts never affect live
		// playback or interactive audio/remux workers.
		bgCPUPool = gpupool.New(gpupool.Config{
			HelperBin:                  cpuBin,
			HelperArgs:                 workerArgs(cpuBin, "cpu"),
			Lane:                       helperwire.LaneBackground,
			PoolSize:                   bgPoolSize,
			MinWarmProcs:               0,
			IdleReapTimeout:            60 * time.Second,
			MaxJobsPerHelper:           cfg.MaxJobsPerHelper,
			MaxConcurrentJobsPerHelper: bgConcurrency,
			EnableSlabIPC:              isSplitCPU,
			AcquireWait:                3 * time.Second,
			CacheDir:                   resolvedCacheDir,
			Hardware:                   swHW,
			Logger:                     cfg.Logger,
		})
	}

	tcRunner := cfg.TranscodeRunner
	if tcRunner == nil {
		tcRunner = &HelperPoolRunner{
			Pool:      videoPool,
			AudioPool: cpuPool,
			Hardware:  localHW,
			Now:       cfg.Now,
		}
	}

	return &HelperRuntime{
		HelperBin:       helperBin,
		VideoWorkerBin:  videoBin,
		CPUWorkerBin:    cpuBin,
		LocalHW:         localHW,
		LocalSWEncoders: localSWEncoders,
		VideoPool:       videoPool,
		CPUPool:         cpuPool,
		BGCPUPool:       bgCPUPool,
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

	rt.startElasticPool(ctx, rt.CPUPool, "interactive CPU")
	rt.startElasticPool(ctx, rt.BGCPUPool, "background CPU")
}

// Close gracefully terminates all configured resident helper pools.
func (rt *HelperRuntime) Close(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	var errs []error
	for _, pool := range []*gpupool.Pool{
		rt.BGCPUPool,
		rt.CPUPool,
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
