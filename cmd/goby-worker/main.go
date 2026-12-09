package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	startupProbeTimeout  = 30 * time.Second
	startupWarmupTimeout = 15 * time.Second
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		logger.Error("failed to load worker config", "err", err)
		os.Exit(1)
	}

	keyRing, err := workerwire.ParseKeyRing(cfg.WorkerSharedKeys, cfg.SharedSecret)
	if err != nil {
		logger.Error("failed to parse worker shared key ring", "err", err)
		os.Exit(1)
	}
	auth, err := workerwire.NewAuthenticatorWithKeyRing(keyRing)
	if err != nil {
		logger.Error("failed to initialize worker authenticator", "err", err)
		os.Exit(1)
	}

	probeCtx, probeCancel := context.WithTimeout(context.Background(), startupProbeTimeout)
	hw := ProbeHardware(probeCtx, cfg.FFmpegBin, cfg.HWBackend, cfg.HWDevice)
	probeCancel()

	logger.Info("hardware probe complete",
		"worker_id", cfg.WorkerID,
		"backend", hw.Backend,
		"device", hw.DevicePath,
		"vendor", hw.Vendor,
		"encode_codecs", len(hw.Encode),
		"deinterlace_vaapi", hw.Filters.DeinterlaceVAAPI,
		"vulkan_libplacebo", hw.Filters.VulkanLibplacebo,
		"vulkan_yadif", hw.Filters.VulkanYadif,
	)

	resolvedCacheDir, cacheEnv, cacheErr := ApplyGPUCacheEnv(cfg.GPUCacheDir)
	if cacheErr != nil {
		logger.Warn("failed to apply GPU shader cache environment", "cache_dir", cfg.GPUCacheDir, "err", cacheErr)
	}

	warmupCtx, warmupCancel := context.WithTimeout(context.Background(), startupWarmupTimeout)
	warmupRes := WarmupGPUCaches(warmupCtx, cfg.FFmpegBin, hw, resolvedCacheDir)
	warmupCancel()

	logger.Info("GPU shader cache warmup complete",
		"worker_id", cfg.WorkerID,
		"cache_dir", warmupRes.CacheDir,
		"shaders_warmed", warmupRes.ShadersWarmed,
		"duration_ms", warmupRes.Duration.Milliseconds(),
	)

	ffmpegExec := NewFFmpegStreamExecutor(cfg.FFmpegBin, hw).WithEnv(cacheEnv)
	var (
		executor StreamExecutor = ffmpegExec
		warmPool *WarmPoolExecutor
	)
	if cfg.WarmPool {
		helperBin := cfg.HelperBin
		if helperBin == "" {
			if found, lookErr := exec.LookPath("goby-gpu-helper"); lookErr == nil {
				helperBin = found
			}
		}
		warmPool = NewWarmPoolExecutor(WarmPoolConfig{
			HelperBin:        helperBin,
			PoolSize:         cfg.EncodeSlots,
			MaxJobsPerHelper: cfg.MaxJobsPerHelper,
			CacheDir:         resolvedCacheDir,
			Hardware:         hw,
			Fallback:         ffmpegExec,
			Logger:           logger,
		})
		warmPool.SetWarmupResult(warmupRes)
		if helperBin != "" {
			startCtx, startCancel := context.WithTimeout(context.Background(), startupWarmupTimeout)
			if startErr := warmPool.Start(startCtx); startErr != nil {
				logger.Warn("warm GPU helper pool startup had errors; CLI FFmpeg fallback remains active", "helper_bin", helperBin, "err", startErr)
			}
			startCancel()
		}
		st := warmPool.Stats()
		logger.Info("warm GPU pool initialized",
			"worker_id", cfg.WorkerID,
			"enabled", st.Enabled,
			"helper_bin", helperBin,
			"pool_size", st.PoolSize,
			"warm_ready", st.WarmReady,
			"shaders_warmed", st.ShadersWarmed,
			"cache_dir", st.CacheDir,
		)
		executor = warmPool
	}
	closeWarmPool := func() {
		if warmPool == nil {
			return
		}
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if closeErr := warmPool.Close(closeCtx); closeErr != nil {
			logger.Warn("warm GPU helper pool close finished with error", "err", closeErr)
		}
	}

	workerSrv := NewWorkerServer(cfg, auth, hw, executor, logger)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           workerSrv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	regLoop := NewRegistrationLoop(cfg, workerSrv, auth, nil, logger)
	regDone := make(chan error, 1)
	go func() {
		regDone <- regLoop.Run(sigCtx)
	}()

	srvErr := make(chan error, 1)
	go func() {
		logger.Info("goby-worker-next listening",
			"worker_id", cfg.WorkerID,
			"listen_addr", cfg.ListenAddr,
			"encode_slots", cfg.EncodeSlots,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			srvErr <- err
		}
		close(srvErr)
	}()

	select {
	case err := <-srvErr:
		if err != nil {
			logger.Error("worker HTTP server failed", "err", err)
			stop()
			<-regDone
			closeWarmPool()
			os.Exit(1)
		}
	case <-sigCtx.Done():
		logger.Info("shutdown signal received; draining worker", "worker_id", cfg.WorkerID, "drain_timeout", cfg.DrainTimeout)
		drainErr := <-regDone
		if drainErr != nil {
			logger.Warn("worker drain finished with error", "err", drainErr)
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("HTTP server graceful shutdown failed; closing", "err", err)
			_ = httpSrv.Close()
		}
		shutdownCancel()
		closeWarmPool()
		logger.Info("goby-worker-next stopped", "worker_id", cfg.WorkerID)
	}
}
