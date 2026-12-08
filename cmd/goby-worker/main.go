// goby-worker is the standalone stateless remote transcode and media-analysis
// worker daemon for Goby. It probes local hardware acceleration capabilities,
// registers with a Goby control-plane server using mutual HMAC-SHA256
// authentication, serves bounded job leases over HTTP, and drains gracefully
// on SIGINT/SIGTERM.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
	"github.com/moooyo/goby/internal/workerruntime"
)

const (
	defaultListenAddr        = ":8098"
	defaultFFmpegPath        = "ffmpeg"
	defaultFFprobePath       = "ffprobe"
	defaultEncodeSlots       = 2
	defaultAnalysisSlots     = 2
	defaultHeartbeatInterval = 10 * time.Second
	defaultDrainTimeout      = 30 * time.Second
	defaultLeaseTTL          = 15 * time.Minute
	httpShutdownTimeout      = 10 * time.Second
)

type config struct {
	WorkerID          string
	ControlURL        string
	ListenAddr        string
	AdvertiseURL      string
	SharedSecret      string
	FFmpegPath        string
	FFprobePath       string
	EncodeSlots       int
	AnalysisSlots     int
	WorkDir           string
	HeartbeatInterval time.Duration
	DrainTimeout      time.Duration
	LeaseTTL          time.Duration
}

func loadConfig(getenv func(string) string, hostnameFn func() (string, error)) (config, error) {
	cfg := config{
		WorkerID:          strings.TrimSpace(getenv("GOBY_WORKER_ID")),
		ControlURL:        strings.TrimSpace(getenv("GOBY_WORKER_CONTROL_URL")),
		ListenAddr:        strings.TrimSpace(getenv("GOBY_WORKER_LISTEN_ADDR")),
		AdvertiseURL:      strings.TrimSpace(getenv("GOBY_WORKER_ADVERTISE_URL")),
		SharedSecret:      getenv("GOBY_WORKER_SHARED_SECRET"),
		FFmpegPath:        strings.TrimSpace(getenv("GOBY_WORKER_FFMPEG")),
		FFprobePath:       strings.TrimSpace(getenv("GOBY_WORKER_FFPROBE")),
		WorkDir:           strings.TrimSpace(getenv("GOBY_WORKER_WORK_DIR")),
		EncodeSlots:       defaultEncodeSlots,
		AnalysisSlots:     defaultAnalysisSlots,
		HeartbeatInterval: defaultHeartbeatInterval,
		DrainTimeout:      defaultDrainTimeout,
		LeaseTTL:          defaultLeaseTTL,
	}

	if cfg.WorkerID == "" {
		host := ""
		if hostnameFn != nil {
			if h, err := hostnameFn(); err == nil {
				host = h
			}
		}
		cfg.WorkerID = sanitizeWorkerID(host)
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = defaultListenAddr
	}
	if cfg.FFmpegPath == "" {
		cfg.FFmpegPath = defaultFFmpegPath
	}
	if cfg.FFprobePath == "" {
		cfg.FFprobePath = defaultFFprobePath
	}

	if raw := strings.TrimSpace(getenv("GOBY_WORKER_ENCODE_SLOTS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > workerproto.MaxSlotCount {
			return config{}, fmt.Errorf("GOBY_WORKER_ENCODE_SLOTS must be an integer in [0, %d]", workerproto.MaxSlotCount)
		}
		cfg.EncodeSlots = n
	}
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_ANALYSIS_SLOTS")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > workerproto.MaxSlotCount {
			return config{}, fmt.Errorf("GOBY_WORKER_ANALYSIS_SLOTS must be an integer in [0, %d]", workerproto.MaxSlotCount)
		}
		cfg.AnalysisSlots = n
	}
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_HEARTBEAT_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, errors.New("GOBY_WORKER_HEARTBEAT_INTERVAL must be a positive duration")
		}
		cfg.HeartbeatInterval = d
	}
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_DRAIN_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, errors.New("GOBY_WORKER_DRAIN_TIMEOUT must be a positive duration")
		}
		cfg.DrainTimeout = d
	}
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_LEASE_TTL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return config{}, errors.New("GOBY_WORKER_LEASE_TTL must be a positive duration")
		}
		cfg.LeaseTTL = d
	}

	if cfg.ControlURL == "" {
		return config{}, errors.New("GOBY_WORKER_CONTROL_URL is required")
	}
	if cfg.AdvertiseURL == "" {
		return config{}, errors.New("GOBY_WORKER_ADVERTISE_URL is required")
	}
	if len(cfg.SharedSecret) < workerproto.MinSecretBytes {
		return config{}, fmt.Errorf("GOBY_WORKER_SHARED_SECRET must be at least %d bytes", workerproto.MinSecretBytes)
	}

	regCheck := workerproto.WorkerRegistration{
		ProtocolVersion: workerproto.ProtocolVersion,
		WorkerID:        cfg.WorkerID,
		BaseURL:         cfg.AdvertiseURL,
		Capabilities: workerproto.HardwareCapabilities{
			Backends:         []string{workerproto.BackendSoftware},
			MaxEncodeSlots:   cfg.EncodeSlots,
			MaxAnalysisSlots: cfg.AnalysisSlots,
		},
	}
	if err := regCheck.Validate(); err != nil {
		return config{}, fmt.Errorf("invalid worker configuration: %w", err)
	}
	return cfg, nil
}

// sanitizeWorkerID derives a wire-safe worker identifier from a host name.
func sanitizeWorkerID(raw string) string {
	raw = strings.TrimSpace(raw)
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':'
		if ok {
			b.WriteByte(c)
		} else {
			b.WriteByte('-')
		}
	}
	cleaned := strings.Trim(b.String(), "-._:")
	if cleaned == "" {
		return "worker-local"
	}
	if len(cleaned) > workerproto.MaxIDLength {
		cleaned = cleaned[:workerproto.MaxIDLength]
	}
	return cleaned
}

func run(ctx context.Context, cfg config, logger *slog.Logger) error {
	return runWithReady(ctx, cfg, logger, nil)
}

func runWithReady(ctx context.Context, cfg config, logger *slog.Logger, onListen func(addr string)) error {
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(os.Stdout, nil))
	}

	signer, err := workerproto.NewSigner([]byte(cfg.SharedSecret))
	if err != nil {
		return err
	}

	workDir := cfg.WorkDir
	tempWorkDir := false
	if workDir == "" {
		tmp, err := os.MkdirTemp("", "goby-worker-*")
		if err != nil {
			return fmt.Errorf("create temp work dir: %w", err)
		}
		workDir = tmp
		tempWorkDir = true
	} else {
		if err := os.MkdirAll(workDir, 0700); err != nil {
			return fmt.Errorf("create work dir: %w", err)
		}
	}
	defer func() {
		if tempWorkDir {
			_ = os.RemoveAll(workDir)
		}
	}()

	caps := workerruntime.ProbeCapabilities(ctx, cfg.FFmpegPath, cfg.EncodeSlots, cfg.AnalysisSlots)
	logger.Info("probed worker capabilities",
		"worker_id", cfg.WorkerID,
		"backends", caps.Backends,
		"encoders", len(caps.Encoders),
		"decoders", len(caps.Decoders),
		"max_encode_slots", caps.MaxEncodeSlots,
		"max_analysis_slots", caps.MaxAnalysisSlots)

	executor := workerruntime.NewFFmpegExecutor(workerruntime.FFmpegExecutorConfig{
		FFmpegPath:  cfg.FFmpegPath,
		FFprobePath: cfg.FFprobePath,
	})

	workerSrv, err := workerruntime.NewServer(workerruntime.ServerConfig{
		WorkerID:     cfg.WorkerID,
		Signer:       signer,
		Executor:     executor,
		Capabilities: caps,
		WorkDir:      workDir,
		LeaseTTL:     cfg.LeaseTTL,
		Logger:       logger,
	})
	if err != nil {
		return err
	}
	defer workerSrv.CleanupAllLeases()

	agent, err := workerruntime.NewControlPlaneAgent(workerruntime.AgentConfig{
		WorkerID:          cfg.WorkerID,
		ControlPlaneURL:   cfg.ControlURL,
		AdvertiseURL:      cfg.AdvertiseURL,
		Capabilities:      caps,
		Signer:            signer,
		HeartbeatInterval: cfg.HeartbeatInterval,
		DrainTimeout:      cfg.DrainTimeout,
		ActiveSlots:       workerSrv.ActiveSlots,
		IsHealthy:         func() bool { return !workerSrv.IsDraining() },
		OnDraining:        func() { workerSrv.SetDraining(true) },
		Drain:             workerSrv.Drain,
		Logger:            logger,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.ListenAddr, err)
	}
	logger.Info("worker HTTP server listening",
		"worker_id", cfg.WorkerID,
		"listen_addr", ln.Addr().String(),
		"advertise_url", cfg.AdvertiseURL)
	if onListen != nil {
		onListen(ln.Addr().String())
	}

	httpSrv := &http.Server{
		Handler:           workerSrv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    32 << 10,
	}

	cleanupCtx, stopCleanup := context.WithCancel(context.Background())
	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		workerSrv.StartCleanupLoop(cleanupCtx)
	}()

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- httpSrv.Serve(ln)
	}()

	agentCtx, cancelAgent := context.WithCancel(ctx)
	agentDone := make(chan error, 1)
	go func() {
		agentDone <- agent.Run(agentCtx)
	}()

	var serveErr error
	httpExited := false
	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received; draining worker", "worker_id", cfg.WorkerID)
	case err := <-serveErrCh:
		httpExited = true
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr = fmt.Errorf("worker HTTP server failed: %w", err)
		}
	}

	// Mark draining, unregister from control plane, and wait for active jobs
	// while the HTTP server remains open to serve status/artifact reads.
	workerSrv.SetDraining(true)
	cancelAgent()
	agentErr := <-agentDone

	if !httpExited {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), httpShutdownTimeout)
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
			if serveErr == nil {
				serveErr = fmt.Errorf("shutdown HTTP server: %w", err)
			}
		}
		cancelShutdown()
		if err := <-serveErrCh; err != nil && !errors.Is(err, http.ErrServerClosed) && serveErr == nil {
			serveErr = err
		}
	}

	stopCleanup()
	<-cleanupDone

	return errors.Join(serveErr, agentErr)
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig(os.Getenv, os.Hostname)
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("worker stopped with error", "error", err)
		os.Exit(1)
	}
	logger.Info("worker shutdown complete", "worker_id", cfg.WorkerID)
}
