package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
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

	helperBin := strings.TrimSpace(cfg.HelperBin)
	if helperBin == "" {
		if found, lookErr := exec.LookPath("goby-gpu-helper"); lookErr == nil {
			helperBin = found
		}
	}
	cpuHelperBin := compute.ResolveSiblingHelperBin(cfg.CPUHelperBin, helperBin, "goby-cpu-helper", nil)

	probeCtx, probeCancel := context.WithTimeout(context.Background(), startupProbeTimeout)
	hw := ProbeHardware(probeCtx, helperBin, cfg.HWBackend, cfg.HWDevice)
	probeCancel()

	logger.Info("hardware probe complete",
		"worker_id", cfg.WorkerID,
		"helper_bin", helperBin,
		"backend", hw.Backend,
		"device", hw.DevicePath,
		"vendor", hw.Vendor,
		"encode_codecs", len(hw.Encode),
		"deinterlace_vaapi", hw.Filters.DeinterlaceVAAPI,
		"vulkan_libplacebo", hw.Filters.VulkanLibplacebo,
		"vulkan_yadif", hw.Filters.VulkanYadif,
	)

	resolvedCacheDir, _, cacheErr := ApplyGPUCacheEnv(cfg.GPUCacheDir)
	if cacheErr != nil {
		logger.Warn("failed to apply GPU shader cache environment", "cache_dir", cfg.GPUCacheDir, "err", cacheErr)
	}

	warmupCtx, warmupCancel := context.WithTimeout(context.Background(), startupWarmupTimeout)
	warmupRes := WarmupGPUCaches(warmupCtx, helperBin, hw, resolvedCacheDir)
	warmupCancel()

	logger.Info("GPU shader cache warmup complete",
		"worker_id", cfg.WorkerID,
		"cache_dir", warmupRes.CacheDir,
		"shaders_warmed", warmupRes.ShadersWarmed,
		"duration_ms", warmupRes.Duration.Milliseconds(),
	)

	warmPool := NewWarmPoolExecutor(WarmPoolConfig{
		HelperBin:        helperBin,
		CPUHelperBin:     cpuHelperBin,
		PoolSize:         cfg.EncodeSlots,
		MaxJobsPerHelper: cfg.MaxJobsPerHelper,
		CacheDir:         resolvedCacheDir,
		Hardware:         hw,
		Logger:           logger,
	})
	warmPool.SetWarmupResult(warmupRes)
	if helperBin != "" || cpuHelperBin != "" {
		startCtx, startCancel := context.WithTimeout(context.Background(), startupWarmupTimeout)
		if startErr := warmPool.Start(startCtx); startErr != nil {
			logger.Error("resident Rust media engine pool failed to start", "helper_bin", helperBin, "cpu_helper_bin", cpuHelperBin, "err", startErr)
		}
		startCancel()
	} else {
		logger.Error("goby-gpu-helper binary not found; transcode jobs cannot execute")
	}
	st := warmPool.Stats()
	logger.Info("resident media engine pool initialized",
		"worker_id", cfg.WorkerID,
		"enabled", st.Enabled,
		"helper_bin", helperBin,
		"cpu_helper_bin", cpuHelperBin,
		"dedicated_audio_pool", warmPool.HasDedicatedAudioPool(),
		"pool_size", st.PoolSize,
		"warm_ready", st.WarmReady,
		"shaders_warmed", st.ShadersWarmed,
		"cache_dir", st.CacheDir,
	)
	var executor StreamExecutor = warmPool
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
	httpSrv := newWorkerHTTPServer(cfg.ListenAddr, workerSrv.Handler())

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	sighupCh := make(chan os.Signal, 1)
	signal.Notify(sighupCh, syscall.SIGHUP)
	defer signal.Stop(sighupCh)
	go func() {
		for {
			select {
			case <-sigCtx.Done():
				return
			case <-sighupCh:
				if err := reloadWorkerKeysFromFile(cfg.WorkerKeysFile, auth, cfg.WorkerID, logger); err != nil {
					logger.Error("worker key reload on SIGHUP failed", "worker_id", cfg.WorkerID, "err", err)
				}
			}
		}
	}()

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

// newWorkerHTTPServer constructs the worker HTTP server configured for both
// HTTP/1.1 and unencrypted HTTP/2 (h2c) so demux_stream runs full-duplex
// without HTTP/1.1 proxy buffering deadlocks.
func newWorkerHTTPServer(addr string, handler http.Handler) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		Protocols:         protocols,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

// reloadWorkerKeysFromFile re-reads path and atomically swaps auth's key ring
// via auth.SetKeyRing without dropping in-flight transcodes or logging secrets.
func reloadWorkerKeysFromFile(path string, auth *workerwire.Authenticator, workerID string, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	cleanPath := strings.TrimSpace(path)
	if cleanPath == "" {
		logger.Info("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("kind", "worker"),
			slog.String("worker_id", workerID),
			slog.String("status", "skipped_no_file"),
		)
		return nil
	}
	if auth == nil {
		return errors.New("worker authenticator is nil")
	}
	raw, err := readKeyRingFile(cleanPath)
	if err != nil {
		logger.Error("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("kind", "worker"),
			slog.String("worker_id", workerID),
			slog.String("status", "read_error"),
			slog.Any("err", err),
		)
		return fmt.Errorf("read worker keys file: %w", err)
	}
	ring, err := workerwire.ParseKeyRing(raw, "")
	if err != nil {
		logger.Error("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("kind", "worker"),
			slog.String("worker_id", workerID),
			slog.String("status", "parse_error"),
		)
		return errors.New("invalid worker keys file ring")
	}
	if err := auth.SetKeyRing(ring); err != nil {
		logger.Error("key_rotation_audit",
			slog.String("event", "key_rotation_audit"),
			slog.String("trigger", "sighup"),
			slog.String("kind", "worker"),
			slog.String("worker_id", workerID),
			slog.String("status", "rotate_error"),
			slog.Any("err", err),
		)
		return err
	}
	logger.Info("key_rotation_audit",
		slog.String("event", "key_rotation_audit"),
		slog.String("trigger", "sighup"),
		slog.String("kind", "worker"),
		slog.String("worker_id", workerID),
		slog.String("status", "ok"),
		slog.Uint64("active_epoch", uint64(ring.ActiveEpoch)),
		slog.Int("key_count", len(ring.Keys)),
	)
	return nil
}
