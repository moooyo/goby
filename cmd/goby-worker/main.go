package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const startupProbeTimeout = 30 * time.Second

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		logger.Error("failed to load worker config", "err", err)
		os.Exit(1)
	}

	auth, err := workerwire.NewAuthenticator([]byte(cfg.SharedSecret))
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

	executor := NewFFmpegStreamExecutor(cfg.FFmpegBin, hw)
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
		logger.Info("goby-worker-next stopped", "worker_id", cfg.WorkerID)
	}
}
