package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/platform/backup"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 15 * time.Second
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "backup":
			os.Exit(backup.RunBackupCLI(os.Args[2:]))
		case "verify-backup":
			os.Exit(backup.RunVerifyCLI(os.Args[2:]))
		case "restore":
			os.Exit(backup.RunRestoreCLI(os.Args[2:]))
		}
	}

	bootLogger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		bootLogger.Error("failed to load goby config", "err", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: parseSlogLevel(cfg.LogLevel)}))
	slog.SetDefault(logger)

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startupCtx, cancelStartup := context.WithTimeout(sigCtx, startupTimeout)
	node, err := NewPGNode(startupCtx, cfg)
	cancelStartup()
	if err != nil {
		logger.Error("failed to initialize goby node", "node_id", cfg.NodeID, "err", err)
		os.Exit(1)
	}

	if err := node.Start(sigCtx); err != nil {
		logger.Error("failed to start goby node", "node_id", cfg.NodeID, "err", err)
		closeCtx, cancelClose := context.WithTimeout(context.Background(), shutdownTimeout)
		_ = node.Close(closeCtx)
		cancelClose()
		os.Exit(1)
	}

	logger.Info("goby node running",
		"node_id", cfg.NodeID,
		"primary_addr", node.PrimaryAddr(),
		"enable_emby", cfg.EnableEmby,
	)

	sighupCh := make(chan os.Signal, 1)
	signal.Notify(sighupCh, syscall.SIGHUP)
	defer signal.Stop(sighupCh)
	go func() {
		for {
			select {
			case <-sigCtx.Done():
				return
			case <-sighupCh:
				if err := node.ReloadKeysFromFiles(); err != nil {
					logger.Error("key reload on SIGHUP failed", "node_id", cfg.NodeID, "err", err)
				}
			}
		}
	}()

	<-sigCtx.Done()
	logger.Info("shutdown signal received; draining goby node", "node_id", cfg.NodeID)

	closeCtx, cancelClose := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelClose()
	if err := node.Close(closeCtx); err != nil {
		logger.Warn("goby node shutdown completed with errors", "node_id", cfg.NodeID, "err", err)
		os.Exit(1)
	}
	logger.Info("goby node stopped cleanly", "node_id", cfg.NodeID)
}
