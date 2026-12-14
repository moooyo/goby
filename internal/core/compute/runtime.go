package compute

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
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
	DatasetGeneration string
	// BackgroundOnly avoids hardware probing and interactive pools on ingest nodes.
	BackgroundOnly   bool
	DisableHelpers   bool
	NodeID           string
	HelperBin        string
	CPUHelperBin     string
	FontHelperBin    string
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

// HelperRuntime holds the five latency- and dependency-isolated resident Rust
// helper pools:
//   - WarmPool    (`goby-gpu-helper`): interactive GPU/video transcoding
//   - AudioPool   (`goby-cpu-helper`): interactive CPU-only audio_cmaf transcoding
//   - FastCPUPool (`goby-cpu-helper`): interactive low-latency resize_image & playback L3-miss build_index
//   - BGPool      (`goby-cpu-helper`): background batch probe, ingest build_index, extract_subs, build_bif, detect_markers
//   - FontPool    (`goby-font-helper`): interactive ASS subset_font (zero libav* footprint)
type HelperRuntime struct {
	HelperBin       string
	CPUHelperBin    string
	FontHelperBin   string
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

// ResolveSiblingHelperBin resolves a specialized helper binary (such as
// goby-cpu-helper or goby-font-helper) with deterministic fallback:
//  1. Explicit configuredBin when non-empty.
//  2. primaryHelperBin directly when helperArgs are provided (test subprocess harnesses).
//  3. Sibling file `<dir(primaryHelperBin)>/<binaryName>` if it exists as a regular file.
//  4. PATH lookup for binaryName when primaryHelperBin is empty or named goby-gpu-helper.
//  5. Fallback to primaryHelperBin so single-binary mock harnesses remain compatible.
func ResolveSiblingHelperBin(configuredBin, primaryHelperBin, binaryName string, helperArgs []string) string {
	if explicit := strings.TrimSpace(configuredBin); explicit != "" {
		return explicit
	}
	if len(helperArgs) > 0 {
		return primaryHelperBin
	}
	if primaryHelperBin != "" {
		sibling := filepath.Join(filepath.Dir(primaryHelperBin), binaryName)
		if info, err := os.Stat(sibling); err == nil && !info.IsDir() {
			return sibling
		}
		if filepath.Base(primaryHelperBin) == "goby-gpu-helper" {
			if found, err := exec.LookPath(binaryName); err == nil {
				return found
			}
		}
		return primaryHelperBin
	}
	if found, err := exec.LookPath(binaryName); err == nil {
		return found
	}
	return ""
}

// BuildHelperPoolsAndRunner probes local hardware/software encoders, constructs
// the five lane- and dependency-isolated resident Rust helper pools, and wires
// the local or hybrid remote+local transcode BackendRunner.
func BuildHelperPoolsAndRunner(cfg HelperRuntimeConfig) *HelperRuntime {
	helperBin := ResolveLocalHelperBin(cfg.HelperBin)
	cpuHelperBin := ResolveSiblingHelperBin(cfg.CPUHelperBin, helperBin, "goby-cpu-helper", cfg.HelperArgs)
	fontHelperBin := ResolveSiblingHelperBin(cfg.FontHelperBin, helperBin, "goby-font-helper", cfg.HelperArgs)

	if cfg.DisableHelpers {
		helperBin, cpuHelperBin, fontHelperBin = "", "", ""
	} else if cfg.BackgroundOnly {
		helperBin, fontHelperBin = "", ""
	}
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
	if helperBin != "" || cpuHelperBin != "" || fontHelperBin != "" {
		resolvedCacheDir, _, cacheErr := gpupool.PrepareGPUCacheEnv(cfg.GPUCacheDir)
		if cacheErr != nil && cfg.Logger != nil {
			cfg.Logger.Warn("failed to prepare local GPU shader cache directory",
				"node_id", cfg.NodeID,
				"cache_dir", cfg.GPUCacheDir,
				"err", cacheErr,
			)
		}
		argsFor := func(bin string) []string {
			if bin == helperBin {
				return cfg.HelperArgs
			}
			return nil
		}
		swHW := ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}
		if helperBin != "" {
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
		}
		if cpuHelperBin != "" {
			if !cfg.BackgroundOnly {
				// Dedicated elastic CPU pool for interactive audio_cmaf transcoding.
				audioPool = gpupool.New(gpupool.Config{
					HelperBin:        cpuHelperBin,
					HelperArgs:       argsFor(cpuHelperBin),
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
				// and playback L3-miss build_index so batch scans/BIF never head-of-line block UI or playback.
				fastCPUPool = gpupool.New(gpupool.Config{
					HelperBin:        cpuHelperBin,
					HelperArgs:       argsFor(cpuHelperBin),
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
			// Background batch pool for probe, ingest build_index, extract_subs, build_bif, detect_markers.
			bgPool = gpupool.New(gpupool.Config{
				HelperBin:        cpuHelperBin,
				HelperArgs:       argsFor(cpuHelperBin),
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
		}
		if fontHelperBin != "" {
			// Dedicated zero-libav elastic pool for interactive ASS font subsetting.
			fontPool = gpupool.New(gpupool.Config{
				HelperBin:        fontHelperBin,
				HelperArgs:       argsFor(fontHelperBin),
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
					DatasetGeneration: cfg.DatasetGeneration,
					Registry:          cfg.Workers,
					Auth:              cfg.WorkerAuth,
					CallerID:          cfg.NodeID,
					Client:            workerClient,
					Now:               cfg.Now,
				},
				Local: localExec,
			}
		} else {
			tcRunner = localExec
		}
	}

	return &HelperRuntime{
		HelperBin:       helperBin,
		CPUHelperBin:    cpuHelperBin,
		FontHelperBin:   fontHelperBin,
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
