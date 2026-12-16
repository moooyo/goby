package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

const (
	startupTimeout     = 30 * time.Second
	shutdownTimeout    = 15 * time.Second
	healthcheckTimeout = 3 * time.Second
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		ctx, cancel := context.WithTimeout(context.Background(), healthcheckTimeout)
		err := runHealthcheck(ctx, os.Getenv, nil)
		cancel()
		if err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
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

func resolveHealthcheckURL(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("GOBY_LISTEN_ADDR"))
	if raw == "" {
		raw = strings.TrimSpace(getenv("GOBY_LISTEN"))
	}
	if raw == "" {
		raw = "127.0.0.1:8096"
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return strings.TrimRight(raw, "/") + "/healthz"
	}
	host, port, err := net.SplitHostPort(raw)
	if err != nil {
		return "http://" + strings.TrimRight(raw, "/") + "/healthz"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

func runHealthcheck(ctx context.Context, getenv func(string) string, client *http.Client) error {
	if client == nil {
		client = &http.Client{Timeout: healthcheckTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resolveHealthcheckURL(getenv), nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}
