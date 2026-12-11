package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/workerwire"
)

const (
	defaultListenAddr        = ":8098"
	defaultFFmpegBin         = "ffmpeg"
	defaultEncodeSlots       = 2
	defaultHeartbeatInterval = 10 * time.Second
	defaultDrainTimeout      = 30 * time.Second
	defaultWarmPool          = true
	defaultMaxJobsPerHelper  = 256
	minSharedSecretBytes     = 32
	maxKeyRingFileBytes      = 64 << 10
)

// Config holds all runtime settings for the stateless goby-worker-next process.
// It intentionally excludes database DSNs and media root filesystem paths.
type Config struct {
	WorkerID          string
	ControlURL        string
	ListenAddr        string
	AdvertiseURL      string
	SharedSecret      string
	WorkerSharedKeys  string
	WorkerKeysFile    string
	FFmpegBin         string
	EncodeSlots       int
	HeartbeatInterval time.Duration
	DrainTimeout      time.Duration
	HWBackend         string
	HWDevice          string
	HelperBin         string
	WarmPool          bool
	GPUCacheDir       string
	MaxJobsPerHelper  int
}

// LoadConfigFromEnv loads worker configuration from process environment variables.
func LoadConfigFromEnv() (Config, error) {
	return LoadConfig(os.Getenv)
}

// LoadConfig loads worker configuration using the provided lookup function.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	workerID := strings.TrimSpace(getenv("GOBY_WORKER_ID"))
	if workerID == "" {
		if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
			workerID = "worker-" + strings.TrimSpace(host)
		} else {
			workerID = "goby-worker"
		}
	}

	listenAddr := strings.TrimSpace(getenv("GOBY_WORKER_LISTEN_ADDR"))
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}

	controlURL := strings.TrimRight(strings.TrimSpace(getenv("GOBY_WORKER_CONTROL_URL")), "/")
	advertiseURL := strings.TrimRight(strings.TrimSpace(getenv("GOBY_WORKER_ADVERTISE_URL")), "/")
	if advertiseURL == "" && controlURL != "" {
		advertiseURL = deriveAdvertiseURL(listenAddr)
	}

	ffmpegBin := strings.TrimSpace(getenv("GOBY_WORKER_FFMPEG"))
	if ffmpegBin == "" {
		ffmpegBin = defaultFFmpegBin
	}

	encodeSlots := defaultEncodeSlots
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_ENCODE_SLOTS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid GOBY_WORKER_ENCODE_SLOTS %q: %w", raw, err)
		}
		encodeSlots = v
	}

	heartbeatInterval := defaultHeartbeatInterval
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_HEARTBEAT_INTERVAL")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid GOBY_WORKER_HEARTBEAT_INTERVAL %q: %w", raw, err)
		}
		heartbeatInterval = d
	}

	drainTimeout := defaultDrainTimeout
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_DRAIN_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid GOBY_WORKER_DRAIN_TIMEOUT %q: %w", raw, err)
		}
		drainTimeout = d
	}

	hwBackend := strings.ToLower(strings.TrimSpace(getenv("GOBY_WORKER_HW_BACKEND")))
	if hwBackend == "" {
		hwBackend = ffmpeg.BackendSoftware
	}

	warmPool := defaultWarmPool
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_WARM_POOL")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid GOBY_WORKER_WARM_POOL %q: %w", raw, err)
		}
		warmPool = v
	}

	gpuCacheDir := strings.TrimSpace(getenv("GOBY_WORKER_GPU_CACHE_DIR"))
	if gpuCacheDir == "" {
		gpuCacheDir = DefaultGPUCacheDir()
	}

	maxJobsPerHelper := defaultMaxJobsPerHelper
	if raw := strings.TrimSpace(getenv("GOBY_WORKER_MAX_JOBS_PER_HELPER")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, fmt.Errorf("invalid GOBY_WORKER_MAX_JOBS_PER_HELPER %q: %w", raw, err)
		}
		if v <= 0 {
			return Config{}, errors.New("config: GOBY_WORKER_MAX_JOBS_PER_HELPER must be > 0")
		}
		maxJobsPerHelper = v
	}

	workerSharedKeys := getenv("GOBY_WORKER_SHARED_KEYS")
	workerKeysFile := strings.TrimSpace(getenv("GOBY_WORKER_KEYS_FILE"))
	if strings.TrimSpace(workerSharedKeys) == "" && workerKeysFile != "" {
		raw, err := readKeyRingFile(workerKeysFile)
		if err != nil {
			return Config{}, fmt.Errorf("config: read GOBY_WORKER_KEYS_FILE %q: %w", workerKeysFile, err)
		}
		workerSharedKeys = raw
	}

	cfg := Config{
		WorkerID:          workerID,
		ControlURL:        controlURL,
		ListenAddr:        listenAddr,
		AdvertiseURL:      advertiseURL,
		SharedSecret:      getenv("GOBY_WORKER_SHARED_SECRET"),
		WorkerSharedKeys:  workerSharedKeys,
		WorkerKeysFile:    workerKeysFile,
		FFmpegBin:         ffmpegBin,
		EncodeSlots:       encodeSlots,
		HeartbeatInterval: heartbeatInterval,
		DrainTimeout:      drainTimeout,
		HWBackend:         hwBackend,
		HWDevice:          strings.TrimSpace(getenv("GOBY_WORKER_HW_DEVICE")),
		HelperBin:         strings.TrimSpace(getenv("GOBY_WORKER_HELPER_BIN")),
		WarmPool:          warmPool,
		GPUCacheDir:       gpuCacheDir,
		MaxJobsPerHelper:  maxJobsPerHelper,
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks that all worker configuration values are well-formed.
func (c Config) Validate() error {
	if strings.TrimSpace(c.WorkerID) == "" {
		return errors.New("config: GOBY_WORKER_ID must not be empty")
	}
	if strings.ContainsAny(c.WorkerID, "\x00\r\n/") {
		return errors.New("config: GOBY_WORKER_ID contains invalid characters")
	}
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("config: GOBY_WORKER_LISTEN_ADDR must not be empty")
	}
	if c.SharedSecret != "" && len(c.SharedSecret) < minSharedSecretBytes {
		return fmt.Errorf("config: GOBY_WORKER_SHARED_SECRET must be at least %d bytes", minSharedSecretBytes)
	}
	if strings.ContainsAny(c.WorkerKeysFile, "\x00\r\n") {
		return errors.New("config: GOBY_WORKER_KEYS_FILE contains control characters")
	}
	effectiveKeys, err := c.resolveWorkerKeys()
	if err != nil {
		return fmt.Errorf("config: read GOBY_WORKER_KEYS_FILE: %w", err)
	}
	if _, err := workerwire.ParseKeyRing(effectiveKeys, c.SharedSecret); err != nil {
		return fmt.Errorf("config: GOBY_WORKER_SHARED_KEYS, GOBY_WORKER_KEYS_FILE, or GOBY_WORKER_SHARED_SECRET (>=%d bytes) is required: %w", minSharedSecretBytes, err)
	}
	if strings.TrimSpace(c.FFmpegBin) == "" {
		return errors.New("config: GOBY_WORKER_FFMPEG must not be empty")
	}
	if c.EncodeSlots <= 0 {
		return errors.New("config: GOBY_WORKER_ENCODE_SLOTS must be > 0")
	}
	if c.HeartbeatInterval <= 0 {
		return errors.New("config: GOBY_WORKER_HEARTBEAT_INTERVAL must be > 0")
	}
	if c.DrainTimeout <= 0 {
		return errors.New("config: GOBY_WORKER_DRAIN_TIMEOUT must be > 0")
	}
	if c.ControlURL != "" {
		if err := validateHTTPURL(c.ControlURL); err != nil {
			return fmt.Errorf("config: invalid GOBY_WORKER_CONTROL_URL: %w", err)
		}
		if err := validateHTTPURL(c.AdvertiseURL); err != nil {
			return fmt.Errorf("config: invalid GOBY_WORKER_ADVERTISE_URL: %w", err)
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.HWBackend)) {
	case "", ffmpeg.BackendSoftware, ffmpeg.BackendVAAPI, ffmpeg.BackendNVENC, ffmpeg.BackendCUDA, ffmpeg.BackendQSV, ffmpeg.BackendVulkan:
	default:
		return fmt.Errorf("config: unsupported GOBY_WORKER_HW_BACKEND %q", c.HWBackend)
	}
	if strings.ContainsAny(c.HWDevice, "\x00\r\n") {
		return errors.New("config: GOBY_WORKER_HW_DEVICE contains control characters")
	}
	if strings.ContainsAny(c.HelperBin, "\x00\r\n") {
		return errors.New("config: GOBY_WORKER_HELPER_BIN contains control characters")
	}
	if strings.ContainsAny(c.GPUCacheDir, "\x00\r\n") {
		return errors.New("config: GOBY_WORKER_GPU_CACHE_DIR contains control characters")
	}
	if c.MaxJobsPerHelper < 0 {
		return errors.New("config: GOBY_WORKER_MAX_JOBS_PER_HELPER must be >= 0")
	}
	return nil
}

func (c Config) resolveWorkerKeys() (string, error) {
	if strings.TrimSpace(c.WorkerSharedKeys) != "" || strings.TrimSpace(c.WorkerKeysFile) == "" {
		return c.WorkerSharedKeys, nil
	}
	return readKeyRingFile(strings.TrimSpace(c.WorkerKeysFile))
}

func readKeyRingFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxKeyRingFileBytes+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxKeyRingFileBytes {
		return "", fmt.Errorf("key ring file exceeds %d bytes", maxKeyRingFileBytes)
	}
	return strings.TrimSpace(string(raw)), nil
}

func validateHTTPURL(raw string) error {
	if raw == "" {
		return errors.New("empty URL")
	}
	if strings.ContainsAny(raw, "\x00\r\n") {
		return errors.New("contains control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("must be an http or https URL with host: %q", raw)
	}
	return nil
}

func deriveAdvertiseURL(listenAddr string) string {
	if strings.HasPrefix(listenAddr, ":") {
		return "http://127.0.0.1" + listenAddr
	}
	if strings.HasPrefix(listenAddr, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(listenAddr, "0.0.0.0:")
	}
	if strings.HasPrefix(listenAddr, "[::]:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(listenAddr, "[::]:")
	}
	return "http://" + listenAddr
}
