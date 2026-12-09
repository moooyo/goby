package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 15 * time.Second
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		logger.Error("failed to load goby-next config", "err", err)
		os.Exit(1)
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startupCtx, cancelStartup := context.WithTimeout(sigCtx, startupTimeout)
	node, err := NewPGNode(startupCtx, cfg)
	cancelStartup()
	if err != nil {
		logger.Error("failed to initialize goby-next node", "node_id", cfg.NodeID, "err", err)
		os.Exit(1)
	}

	if err := node.Start(sigCtx); err != nil {
		logger.Error("failed to start goby-next node", "node_id", cfg.NodeID, "err", err)
		closeCtx, cancelClose := context.WithTimeout(context.Background(), shutdownTimeout)
		_ = node.Close(closeCtx)
		cancelClose()
		os.Exit(1)
	}

	logger.Info("goby-next node running",
		"node_id", cfg.NodeID,
		"primary_addr", node.PrimaryAddr(),
		"plex_addr", node.PlexAddr(),
		"enable_emby", cfg.EnableEmby,
		"enable_plex", cfg.EnablePlex,
	)

	<-sigCtx.Done()
	logger.Info("shutdown signal received; draining goby-next node", "node_id", cfg.NodeID)

	closeCtx, cancelClose := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancelClose()
	if err := node.Close(closeCtx); err != nil {
		logger.Warn("goby-next node shutdown completed with errors", "node_id", cfg.NodeID, "err", err)
		os.Exit(1)
	}
	logger.Info("goby-next node stopped cleanly", "node_id", cfg.NodeID)
}
