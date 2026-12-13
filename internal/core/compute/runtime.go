package compute

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/netguard"
)

// HelperRuntimeConfig configures local resident Rust helper pool construction,
// startup hardware probing, and hybrid remote+local transcode runner assembly.
type HelperRuntimeConfig struct {
	NodeID           string
	HelperBin        string
	HelperArgs       []string
	HWBackend        string
	HWDevice         string
	LocalHardware    *ffmpeg.HardwareMatrix
	GPUCacheDir      string
	WarmPoolSize     int
	MaxJobsPerHelper int
	TranscodeRunner  BackendRunner
	Workers          *WorkerRegistry
	WorkerAuth       *workerwire.Authenticator
	Now              func() time.Time
	Logger           *slog.Logger
}

// HelperRuntime holds the three isolated resident Rust helper pools
// (interactive video/GPU, interactive CPU audio, background scan/BIF/index),
// probed hardware capabilities, and assembled transcode BackendRunner.
type HelperRuntime struct {
	HelperBin       string
	LocalHW         ffmpeg.HardwareMatrix
	LocalSWEncoders []string
	WarmPool        *gpupool.Pool
	AudioPool       *gpupool.Pool
	BGPool          *gpupool.Pool
	Runner          BackendRunner

	nodeID string
	logger *slog.Logger
}

// BuildHelperPoolsAndRunner probes local hardware/software encoders, constructs
// the three lane-isolated resident Rust helper pools, and wires the local or
// hybrid remote+local transcode BackendRunner.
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
		warmPool  *gpupool.Pool
		audioPool *gpupool.Pool
		bgPool    *gpupool.Pool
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
		warmPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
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
		// Dedicated lightweight software pool for interactive CPU-only audio
		// transcoding (zero GPU/VRAM context, scale-to-zero when idle, isolated
		// from background scan/BIF workloads).
		audioPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
			Lane:             helperwire.LaneInteractive,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			Logger:           cfg.Logger,
		})
		bgPool = gpupool.New(gpupool.Config{
			HelperBin:        helperBin,
			HelperArgs:       cfg.HelperArgs,
			Lane:             helperwire.LaneBackground,
			PoolSize:         4,
			MinWarmProcs:     0,
			IdleReapTimeout:  60 * time.Second,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			AcquireWait:      3 * time.Second,
			CacheDir:         resolvedCacheDir,
			Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			Logger:           cfg.Logger,
		})
	}

	tcRunner := cfg.TranscodeRunner
	if tcRunner == nil {
		localExec := &HelperPoolRunner{
			Pool:      warmPool,
			AudioPool: audioPool,
			Hardware:  localHW,
		}
		if cfg.WorkerAuth != nil {
			workerClient := &http.Client{
				Transport: &http.Transport{
					Proxy: http.ProxyFromEnvironment,
					DialContext: netguard.NewSafeDialContext(&net.Dialer{
						Timeout:   5 * time.Second,
						KeepAlive: 30 * time.Second,
					}, netguard.Options{
						AllowLoopback: true,
						AllowPrivate:  true,
					}),
					ForceAttemptHTTP2:     true,
					MaxIdleConns:          128,
					MaxIdleConnsPerHost:   32,
					IdleConnTimeout:       90 * time.Second,
					TLSHandshakeTimeout:   10 * time.Second,
					ResponseHeaderTimeout: 30 * time.Second,
					ExpectContinueTimeout: 1 * time.Second,
				},
				CheckRedirect: netguard.DisableRedirects,
			}
			tcRunner = &HybridRunner{
				Remote: &RemoteWorkerRunner{
					Registry: cfg.Workers,
					Auth:     cfg.WorkerAuth,
					CallerID: cfg.NodeID,
					Client:   workerClient,
					Now:      cfg.Now,
				},
				Local: localExec,
			}
		} else {
			tcRunner = localExec
		}
	}

	return &HelperRuntime{
		HelperBin:       helperBin,
		LocalHW:         localHW,
		LocalSWEncoders: localSWEncoders,
		WarmPool:        warmPool,
		AudioPool:       audioPool,
		BGPool:          bgPool,
		Runner:          tcRunner,
		nodeID:          cfg.NodeID,
		logger:          cfg.Logger,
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

	if rt.AudioPool != nil {
		audStartCtx, audStartCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := rt.AudioPool.Start(audStartCtx); startErr != nil && rt.logger != nil {
			rt.logger.Warn("audio CPU media engine pool startup had errors",
				"node_id", rt.nodeID,
				"err", startErr,
			)
		}
		audStartCancel()
	}

	if rt.BGPool != nil {
		bgStartCtx, bgStartCancel := context.WithTimeout(ctx, 15*time.Second)
		if startErr := rt.BGPool.Start(bgStartCtx); startErr != nil && rt.logger != nil {
			rt.logger.Warn("background media engine pool startup had errors",
				"node_id", rt.nodeID,
				"err", startErr,
			)
		}
		bgStartCancel()
	}
}

// Close gracefully terminates the background, audio, and interactive warm helper pools.
func (rt *HelperRuntime) Close(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	var errs []error
	if rt.BGPool != nil {
		if err := rt.BGPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if rt.AudioPool != nil {
		if err := rt.AudioPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if rt.WarmPool != nil {
		if err := rt.WarmPool.Close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
