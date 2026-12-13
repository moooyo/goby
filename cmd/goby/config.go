package main

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

const (
	defaultListenAddr            = ":8096"
	defaultLogLevel              = "info"
	defaultSegCacheMaxMB         = 256
	defaultCQRSMaxMB             = 256
	defaultTranscodeGridMS int64 = 4000
	minTranscodeGridMS     int64 = 1000
	maxTranscodeGridMS     int64 = 10000
	minSecretBytes               = 32
	maxKeyRingFileBytes          = 64 << 10
)

// Config holds runtime settings for a homogeneous stateless goby-next node.
// All nodes in a cluster run identical binaries and configuration shapes,
// sharing PostgreSQL 17, event bus, segment cache, blob CAS, and signing keys.
type Config struct {
	NodeID                 string
	ListenAddr             string
	InternalListenAddr     string
	LogLevel               string
	MetricsToken           string
	WebhookToken           string
	EnableEmby             bool
	ServeUI                bool
	UIDir                  string
	AutoSecrets            bool
	SecretsFile            string
	DatabaseURL            string
	DirectDatabaseURL      string
	PGForegroundConns      int32
	PGBackgroundConns      int32
	PGSimpleProtocol       bool
	BusBackend             string
	NATSURL                string
	NATSToken              string
	NATSStream             string
	NATSReplicas           int
	AllowSharedFSBlobs     bool
	TicketSecret           string
	TicketKeys             string
	TicketKeysFile         string
	WorkerSharedSecret     string
	WorkerSharedKeys       string
	WorkerKeysFile         string
	MediaRoot              string
	BlobDir                string
	SegCacheMaxMB          int
	SegCacheSpillDir       string
	CQRSMaxMB              int
	SearchBackend          string
	SearchBin              string
	SearchIndexDir         string
	HWBackend              string
	HWDevice               string
	HelperBin              string
	HelperArgs             []string
	WarmPoolSize           int
	MaxPoolSlots           int
	QueueTimeout           time.Duration
	MaxJobsPerHelper       int
	GPUCacheDir            string
	TranscodeGridMS        int64
	InternalURL            string
	PeerURLs               []string
	S3Endpoint             string
	S3Region               string
	S3Bucket               string
	S3AccessKey            string
	S3SecretKey            string
	S3SessionToken         string
	S3Prefix               string
	S3PathStyle            bool
	TMDBAPIKey             string
	TMDBLanguage           string
	TMDBBaseURL            string
	TMDBImageBaseURL       string
	MetadataProviders      string
	TrustedProxies         []string
	BootstrapAdminUser     string
	BootstrapAdminPassword string
	BootstrapLibraryName   string
	BootstrapLibraryKind   string
	BootstrapLibraryPath   string
}

// LoadConfigFromEnv reads goby-next configuration from process environment variables.
func LoadConfigFromEnv() (Config, error) {
	return LoadConfig(os.Getenv)
}

// LoadConfig reads goby-next configuration using the provided environment lookup function.
func LoadConfig(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}

	nodeID := strings.TrimSpace(getenv("GOBY_NODE_ID"))
	if nodeID == "" {
		if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
			nodeID = "goby-" + strings.TrimSpace(host)
		} else {
			nodeID = "goby-node"
		}
	}

	listenAddr := strings.TrimSpace(getenv("GOBY_LISTEN"))
	if listenAddr == "" {
		listenAddr = defaultListenAddr
	}

	enableEmby := true
	if raw := strings.TrimSpace(getenv("GOBY_ENABLE_EMBY")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_ENABLE_EMBY %q: %w", raw, err)
		}
		enableEmby = b
	}

	serveUI := true
	if raw := strings.TrimSpace(getenv("GOBY_SERVE_UI")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_SERVE_UI %q: %w", raw, err)
		}
		serveUI = b
	}

	autoSecrets := false
	if raw := strings.TrimSpace(getenv("GOBY_AUTO_SECRETS")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_AUTO_SECRETS %q: %w", raw, err)
		}
		autoSecrets = b
	}

	segCacheMaxMB := defaultSegCacheMaxMB
	if raw := strings.TrimSpace(getenv("GOBY_SEGCACHE_MAX_MB")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_SEGCACHE_MAX_MB %q: must be positive integer", raw)
		}
		segCacheMaxMB = v
	}

	cqrsMaxMB := defaultCQRSMaxMB
	if raw := strings.TrimSpace(getenv("GOBY_CQRS_MAX_MB")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_CQRS_MAX_MB %q: must be positive integer", raw)
		}
		cqrsMaxMB = v
	}

	transcodeGridMS := defaultTranscodeGridMS
	if raw := strings.TrimSpace(getenv("GOBY_TRANSCODE_GRID_MS")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_TRANSCODE_GRID_MS %q: must be positive integer", raw)
		}
		transcodeGridMS = v
	}

	s3PathStyle := false
	if raw := strings.TrimSpace(getenv("GOBY_S3_PATH_STYLE")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_S3_PATH_STYLE %q: %w", raw, err)
		}
		s3PathStyle = b
	}

	pgFGConns := pg.DefaultForegroundConns
	if raw := strings.TrimSpace(getenv("GOBY_PG_FG_CONNS")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_PG_FG_CONNS %q: must be positive integer", raw)
		}
		pgFGConns = int32(v)
	}

	pgBGConns := pg.DefaultBackgroundConns
	if raw := strings.TrimSpace(getenv("GOBY_PG_BG_CONNS")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 32)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_PG_BG_CONNS %q: must be positive integer", raw)
		}
		pgBGConns = int32(v)
	}

	pgSimpleProtocol := false
	if raw := strings.TrimSpace(getenv("GOBY_PG_SIMPLE_PROTOCOL")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_PG_SIMPLE_PROTOCOL %q: %w", raw, err)
		}
		pgSimpleProtocol = b
	}

	warmPoolSize := 0
	if raw := strings.TrimSpace(getenv("GOBY_WARM_POOL_SIZE")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_WARM_POOL_SIZE %q: must be positive integer", raw)
		}
		warmPoolSize = v
	}

	maxPoolSlots := 0
	if raw := strings.TrimSpace(getenv("GOBY_MAX_POOL_SLOTS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 || v > 4096 {
			return Config{}, fmt.Errorf("config: invalid GOBY_MAX_POOL_SLOTS %q: must be integer in [1, 4096]", raw)
		}
		maxPoolSlots = v
	}

	var queueTimeout time.Duration
	if raw := strings.TrimSpace(getenv("GOBY_QUEUE_TIMEOUT")); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 || d > 60*time.Second {
			return Config{}, fmt.Errorf("config: invalid GOBY_QUEUE_TIMEOUT %q: must be duration in (0s, 60s]", raw)
		}
		queueTimeout = d
	}

	maxJobsPerHelper := 0
	if raw := strings.TrimSpace(getenv("GOBY_MAX_JOBS_PER_HELPER")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return Config{}, fmt.Errorf("config: invalid GOBY_MAX_JOBS_PER_HELPER %q: must be positive integer", raw)
		}
		maxJobsPerHelper = v
	}

	var peerURLs []string
	if raw := strings.TrimSpace(getenv("GOBY_PEER_URLS")); raw != "" {
		for part := range strings.SplitSeq(raw, ",") {
			u := strings.TrimRight(strings.TrimSpace(part), "/")
			if u != "" {
				peerURLs = append(peerURLs, u)
			}
		}
	}

	logLevel := strings.ToLower(strings.TrimSpace(getenv("GOBY_LOG_LEVEL")))
	if logLevel == "" {
		logLevel = defaultLogLevel
	}

	databaseURL := strings.TrimSpace(getenv("GOBY_DATABASE_URL"))
	directDatabaseURL := strings.TrimSpace(getenv("GOBY_DATABASE_DIRECT_URL"))
	if directDatabaseURL == "" {
		directDatabaseURL = databaseURL
	}

	busBackend := strings.ToLower(strings.TrimSpace(getenv("GOBY_BUS_BACKEND")))
	if busBackend == "" {
		busBackend = string(bus.BackendPGOutbox)
	}
	searchBackend := strings.ToLower(strings.TrimSpace(getenv("GOBY_SEARCH_BACKEND")))
	if searchBackend == "" {
		searchBackend = "tantivy"
	}
	natsStream := strings.TrimSpace(getenv("GOBY_NATS_STREAM"))
	if natsStream == "" {
		natsStream = bus.DefaultNATSStream
	}
	natsReplicas := 0
	if raw := strings.TrimSpace(getenv("GOBY_NATS_REPLICAS")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v < 1 || v > 5 {
			return Config{}, fmt.Errorf("config: invalid GOBY_NATS_REPLICAS %q: must be integer in [1, 5]", raw)
		}
		natsReplicas = v
	}
	allowSharedFSBlobs := false
	if raw := strings.TrimSpace(getenv("GOBY_ALLOW_SHARED_FS_BLOBS")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_ALLOW_SHARED_FS_BLOBS %q: %w", raw, err)
		}
		allowSharedFSBlobs = b
	}

	ticketKeys := getenv("GOBY_TICKET_KEYS")
	ticketKeysFile := strings.TrimSpace(getenv("GOBY_TICKET_KEYS_FILE"))
	if strings.TrimSpace(ticketKeys) == "" && ticketKeysFile != "" {
		raw, err := readKeyRingFile(ticketKeysFile)
		if err != nil {
			return Config{}, fmt.Errorf("config: read GOBY_TICKET_KEYS_FILE %q: %w", ticketKeysFile, err)
		}
		ticketKeys = raw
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

	var trustedProxies []string
	if raw := strings.TrimSpace(getenv("GOBY_TRUSTED_PROXIES")); raw != "" {
		parsed, err := identity.ParseTrustedProxies(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_TRUSTED_PROXIES %q: %w", raw, err)
		}
		trustedProxies = parsed
	}

	cfg := Config{
		NodeID:                 nodeID,
		ListenAddr:             listenAddr,
		InternalListenAddr:     strings.TrimSpace(getenv("GOBY_INTERNAL_LISTEN_ADDR")),
		LogLevel:               logLevel,
		MetricsToken:           strings.TrimSpace(getenv("GOBY_METRICS_TOKEN")),
		WebhookToken:           strings.TrimSpace(getenv("GOBY_WEBHOOK_TOKEN")),
		EnableEmby:             enableEmby,
		ServeUI:                serveUI,
		UIDir:                  strings.TrimSpace(getenv("GOBY_UI_DIR")),
		AutoSecrets:            autoSecrets,
		SecretsFile:            strings.TrimSpace(getenv("GOBY_SECRETS_FILE")),
		DatabaseURL:            databaseURL,
		DirectDatabaseURL:      directDatabaseURL,
		PGForegroundConns:      pgFGConns,
		PGBackgroundConns:      pgBGConns,
		PGSimpleProtocol:       pgSimpleProtocol,
		BusBackend:             busBackend,
		NATSURL:                strings.TrimSpace(getenv("GOBY_NATS_URL")),
		NATSToken:              strings.TrimSpace(getenv("GOBY_NATS_TOKEN")),
		NATSStream:             natsStream,
		NATSReplicas:           natsReplicas,
		AllowSharedFSBlobs:     allowSharedFSBlobs,
		TicketSecret:           getenv("GOBY_TICKET_SECRET"),
		TicketKeys:             ticketKeys,
		TicketKeysFile:         ticketKeysFile,
		WorkerSharedSecret:     getenv("GOBY_WORKER_SHARED_SECRET"),
		WorkerSharedKeys:       workerSharedKeys,
		WorkerKeysFile:         workerKeysFile,
		MediaRoot:              strings.TrimSpace(getenv("GOBY_MEDIA_ROOT")),
		BlobDir:                strings.TrimSpace(getenv("GOBY_BLOB_DIR")),
		SegCacheMaxMB:          segCacheMaxMB,
		SegCacheSpillDir:       strings.TrimSpace(getenv("GOBY_SEGCACHE_SPILL_DIR")),
		CQRSMaxMB:              cqrsMaxMB,
		SearchBackend:          searchBackend,
		SearchBin:              strings.TrimSpace(getenv("GOBY_SEARCH_BIN")),
		SearchIndexDir:         strings.TrimSpace(getenv("GOBY_SEARCH_INDEX_DIR")),
		HWBackend:              strings.ToLower(strings.TrimSpace(getenv("GOBY_HW_BACKEND"))),
		HWDevice:               strings.TrimSpace(getenv("GOBY_HW_DEVICE")),
		HelperBin:              strings.TrimSpace(getenv("GOBY_HELPER_BIN")),
		WarmPoolSize:           warmPoolSize,
		MaxPoolSlots:           maxPoolSlots,
		QueueTimeout:           queueTimeout,
		MaxJobsPerHelper:       maxJobsPerHelper,
		GPUCacheDir:            strings.TrimSpace(getenv("GOBY_GPU_CACHE_DIR")),
		TranscodeGridMS:        transcodeGridMS,
		InternalURL:            strings.TrimRight(strings.TrimSpace(getenv("GOBY_INTERNAL_URL")), "/"),
		PeerURLs:               peerURLs,
		S3Endpoint:             strings.TrimSpace(getenv("GOBY_S3_ENDPOINT")),
		S3Region:               strings.TrimSpace(getenv("GOBY_S3_REGION")),
		S3Bucket:               strings.TrimSpace(getenv("GOBY_S3_BUCKET")),
		S3AccessKey:            strings.TrimSpace(getenv("GOBY_S3_ACCESS_KEY")),
		S3SecretKey:            getenv("GOBY_S3_SECRET_KEY"),
		S3SessionToken:         getenv("GOBY_S3_SESSION_TOKEN"),
		S3Prefix:               strings.TrimSpace(getenv("GOBY_S3_PREFIX")),
		S3PathStyle:            s3PathStyle,
		TMDBAPIKey:             strings.TrimSpace(getenv("GOBY_TMDB_API_KEY")),
		TMDBLanguage:           strings.TrimSpace(getenv("GOBY_TMDB_LANGUAGE")),
		TMDBBaseURL:            strings.TrimSpace(getenv("GOBY_TMDB_BASE_URL")),
		TMDBImageBaseURL:       strings.TrimSpace(getenv("GOBY_TMDB_IMAGE_BASE_URL")),
		MetadataProviders:      strings.TrimSpace(getenv("GOBY_METADATA_PROVIDERS")),
		TrustedProxies:         trustedProxies,
		BootstrapAdminUser:     strings.TrimSpace(getenv("GOBY_BOOTSTRAP_ADMIN_USER")),
		BootstrapAdminPassword: getenv("GOBY_BOOTSTRAP_ADMIN_PASSWORD"),
		BootstrapLibraryName:   strings.TrimSpace(getenv("GOBY_BOOTSTRAP_LIBRARY_NAME")),
		BootstrapLibraryKind:   strings.TrimSpace(getenv("GOBY_BOOTSTRAP_LIBRARY_KIND")),
		BootstrapLibraryPath:   strings.TrimSpace(getenv("GOBY_BOOTSTRAP_LIBRARY_PATH")),
	}
	if cfg.AutoSecrets {
		if err := ensureAutoSecrets(&cfg); err != nil {
			return Config{}, err
		}
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks general node configuration invariants.
func (c Config) Validate() error {
	if strings.TrimSpace(c.NodeID) == "" {
		return errors.New("config: GOBY_NODE_ID must not be empty")
	}
	if strings.ContainsAny(c.NodeID, "\x00\r\n") {
		return errors.New("config: GOBY_NODE_ID contains control characters")
	}
	if c.SegCacheMaxMB <= 0 {
		return errors.New("config: GOBY_SEGCACHE_MAX_MB must be > 0")
	}
	if c.CQRSMaxMB <= 0 {
		return errors.New("config: GOBY_CQRS_MAX_MB must be > 0")
	}
	if c.PGForegroundConns <= 0 {
		return errors.New("config: GOBY_PG_FG_CONNS must be > 0")
	}
	if c.PGBackgroundConns <= 0 {
		return errors.New("config: GOBY_PG_BG_CONNS must be > 0")
	}
	if c.TranscodeGridMS < minTranscodeGridMS || c.TranscodeGridMS > maxTranscodeGridMS {
		return fmt.Errorf("config: GOBY_TRANSCODE_GRID_MS must be in [%d, %d], got %d", minTranscodeGridMS, maxTranscodeGridMS, c.TranscodeGridMS)
	}
	if c.TicketSecret != "" && len(c.TicketSecret) < minSecretBytes {
		return fmt.Errorf("config: GOBY_TICKET_SECRET must be at least %d bytes", minSecretBytes)
	}
	if strings.TrimSpace(c.TicketKeys) != "" {
		if _, err := ticket.ParseKeyRing(c.TicketKeys, ""); err != nil {
			return fmt.Errorf("config: invalid GOBY_TICKET_KEYS: %w", err)
		}
	}
	if strings.ContainsAny(c.TicketKeysFile, "\x00\r\n") {
		return errors.New("config: GOBY_TICKET_KEYS_FILE contains control characters")
	}
	if c.WorkerSharedSecret != "" && len(c.WorkerSharedSecret) < minSecretBytes {
		return fmt.Errorf("config: GOBY_WORKER_SHARED_SECRET must be at least %d bytes", minSecretBytes)
	}
	if strings.TrimSpace(c.WorkerSharedKeys) != "" {
		if _, err := workerwire.ParseKeyRing(c.WorkerSharedKeys, ""); err != nil {
			return fmt.Errorf("config: invalid GOBY_WORKER_SHARED_KEYS: %w", err)
		}
	}
	if strings.ContainsAny(c.WorkerKeysFile, "\x00\r\n") {
		return errors.New("config: GOBY_WORKER_KEYS_FILE contains control characters")
	}
	switch strings.ToLower(strings.TrimSpace(c.HWBackend)) {
	case "", ffmpeg.BackendSoftware, ffmpeg.BackendVAAPI, ffmpeg.BackendNVENC, ffmpeg.BackendCUDA, ffmpeg.BackendQSV, ffmpeg.BackendVulkan, ffmpeg.BackendVideoToolbox:
	default:
		return fmt.Errorf("config: unsupported GOBY_HW_BACKEND %q", c.HWBackend)
	}
	if strings.ContainsAny(c.HWDevice, "\x00\r\n") {
		return errors.New("config: GOBY_HW_DEVICE contains control characters")
	}
	if strings.ContainsAny(c.HelperBin, "\x00\r\n") {
		return errors.New("config: GOBY_HELPER_BIN contains control characters")
	}
	if strings.ContainsAny(c.GPUCacheDir, "\x00\r\n") {
		return errors.New("config: GOBY_GPU_CACHE_DIR contains control characters")
	}
	if c.WarmPoolSize < 0 {
		return errors.New("config: GOBY_WARM_POOL_SIZE must be >= 0")
	}
	if c.MaxPoolSlots < 0 || c.MaxPoolSlots > 4096 {
		return errors.New("config: GOBY_MAX_POOL_SLOTS must be in [0, 4096]")
	}
	if c.QueueTimeout < 0 || c.QueueTimeout > 60*time.Second {
		return errors.New("config: GOBY_QUEUE_TIMEOUT must be in [0s, 60s]")
	}
	if c.MaxJobsPerHelper < 0 {
		return errors.New("config: GOBY_MAX_JOBS_PER_HELPER must be >= 0")
	}
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "", "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: unsupported GOBY_LOG_LEVEL %q (must be debug|info|warn|error)", c.LogLevel)
	}
	switch strings.ToLower(strings.TrimSpace(c.SearchBackend)) {
	case "", "pg", "tantivy":
	default:
		return fmt.Errorf("config: unsupported GOBY_SEARCH_BACKEND %q (must be pg|tantivy)", c.SearchBackend)
	}
	if strings.ContainsAny(c.InternalListenAddr, "\x00\r\n") {
		return errors.New("config: GOBY_INTERNAL_LISTEN_ADDR contains control characters")
	}
	if strings.ContainsAny(c.MetricsToken, "\x00\r\n") {
		return errors.New("config: GOBY_METRICS_TOKEN contains control characters")
	}
	if strings.ContainsAny(c.WebhookToken, "\x00\r\n") {
		return errors.New("config: GOBY_WEBHOOK_TOKEN contains control characters")
	}
	if strings.ContainsAny(c.UIDir, "\x00\r\n") {
		return errors.New("config: GOBY_UI_DIR contains control characters")
	}
	if strings.ContainsAny(c.SecretsFile, "\x00\r\n") {
		return errors.New("config: GOBY_SECRETS_FILE contains control characters")
	}
	busKind, err := bus.ParseBackendKind(c.BusBackend)
	if err != nil {
		return fmt.Errorf("config: invalid GOBY_BUS_BACKEND: %w", err)
	}
	if strings.ContainsAny(c.NATSURL, "\x00\r\n") {
		return errors.New("config: GOBY_NATS_URL contains control characters")
	}
	if strings.ContainsAny(c.NATSToken, "\x00\r\n") {
		return errors.New("config: GOBY_NATS_TOKEN contains control characters")
	}
	if strings.ContainsAny(c.NATSStream, "\x00\r\n") {
		return errors.New("config: GOBY_NATS_STREAM contains control characters")
	}
	if busKind == bus.BackendNATS && strings.TrimSpace(c.NATSURL) == "" {
		return errors.New("config: GOBY_NATS_URL is required when GOBY_BUS_BACKEND=nats")
	}
	if strings.ContainsAny(c.MetadataProviders, "\x00\r\n") {
		return errors.New("config: GOBY_METADATA_PROVIDERS contains control characters")
	}
	if strings.TrimSpace(c.MetadataProviders) != "" {
		if _, err := metadata.ParseProviderSpecs(c.MetadataProviders); err != nil {
			return fmt.Errorf("config: invalid GOBY_METADATA_PROVIDERS: %w", err)
		}
	}
	return nil
}

// ValidateForPG enforces production PostgreSQL startup requirements.
func (c Config) ValidateForPG() error {
	if err := c.Validate(); err != nil {
		return err
	}
	if strings.TrimSpace(c.DatabaseURL) == "" {
		return errors.New("config: GOBY_DATABASE_URL is required")
	}
	ticketKeys, err := c.resolveTicketKeys()
	if err != nil {
		return fmt.Errorf("config: read GOBY_TICKET_KEYS_FILE: %w", err)
	}
	if _, err := ticket.ParseKeyRing(ticketKeys, c.TicketSecret); err != nil {
		return fmt.Errorf("config: GOBY_TICKET_KEYS, GOBY_TICKET_KEYS_FILE, or GOBY_TICKET_SECRET (>=%d bytes) is required: %w", minSecretBytes, err)
	}
	hasS3 := strings.TrimSpace(c.S3Endpoint) != "" && strings.TrimSpace(c.S3Bucket) != ""
	if len(c.PeerURLs) > 0 && !hasS3 && !c.AllowSharedFSBlobs {
		return errors.New("config: multi-node HA (GOBY_PEER_URLS) requires shared S3 storage (GOBY_S3_ENDPOINT + GOBY_S3_BUCKET) or explicit GOBY_ALLOW_SHARED_FS_BLOBS=true")
	}
	return nil
}

func (c Config) resolveTicketKeys() (string, error) {
	if strings.TrimSpace(c.TicketKeys) != "" || strings.TrimSpace(c.TicketKeysFile) == "" {
		return c.TicketKeys, nil
	}
	return readKeyRingFile(strings.TrimSpace(c.TicketKeysFile))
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

type autoSecretsFile struct {
	TicketSecret       string `json:"ticket_secret"`
	WorkerSharedSecret string `json:"worker_shared_secret"`
}

// ensureAutoSecrets loads or generates persistent first-boot secrets when
// GOBY_AUTO_SECRETS=true and either ticket or worker secrets are unset.
func ensureAutoSecrets(cfg *Config) error {
	if cfg == nil || !cfg.AutoSecrets {
		return nil
	}

	needTicket := strings.TrimSpace(cfg.TicketSecret) == "" &&
		strings.TrimSpace(cfg.TicketKeys) == "" &&
		strings.TrimSpace(cfg.TicketKeysFile) == ""
	needWorker := strings.TrimSpace(cfg.WorkerSharedSecret) == "" &&
		strings.TrimSpace(cfg.WorkerSharedKeys) == "" &&
		strings.TrimSpace(cfg.WorkerKeysFile) == ""
	if !needTicket && !needWorker {
		return nil
	}

	secretsPath := strings.TrimSpace(cfg.SecretsFile)
	if secretsPath == "" {
		if blobDir := strings.TrimSpace(cfg.BlobDir); blobDir != "" {
			secretsPath = filepath.Join(blobDir, ".goby-secrets.json")
			cfg.SecretsFile = secretsPath
		}
	}
	if secretsPath == "" {
		return errors.New("config: GOBY_AUTO_SECRETS requires GOBY_SECRETS_FILE or GOBY_BLOB_DIR")
	}
	if strings.ContainsAny(secretsPath, "\x00\r\n") {
		return errors.New("config: GOBY_SECRETS_FILE contains control characters")
	}

	var stored autoSecretsFile
	if f, err := os.Open(secretsPath); err == nil {
		raw, readErr := io.ReadAll(io.LimitReader(f, maxKeyRingFileBytes+1))
		_ = f.Close()
		if readErr != nil {
			return fmt.Errorf("config: read auto-secrets file %q: %w", secretsPath, readErr)
		}
		if len(raw) > maxKeyRingFileBytes {
			return fmt.Errorf("config: auto-secrets file %q exceeds %d bytes", secretsPath, maxKeyRingFileBytes)
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return fmt.Errorf("config: parse auto-secrets file %q: %w", secretsPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("config: open auto-secrets file %q: %w", secretsPath, err)
	}

	dirty := false
	if len(stored.TicketSecret) < minSecretBytes {
		sec, err := generateRandomSecret()
		if err != nil {
			return fmt.Errorf("config: generate ticket secret: %w", err)
		}
		stored.TicketSecret = sec
		dirty = true
	}
	if len(stored.WorkerSharedSecret) < minSecretBytes {
		sec, err := generateRandomSecret()
		if err != nil {
			return fmt.Errorf("config: generate worker shared secret: %w", err)
		}
		stored.WorkerSharedSecret = sec
		dirty = true
	}

	if dirty {
		if err := writeAutoSecretsAtomic(secretsPath, stored); err != nil {
			return err
		}
	}

	if needTicket {
		cfg.TicketSecret = stored.TicketSecret
	}
	if needWorker {
		cfg.WorkerSharedSecret = stored.WorkerSharedSecret
	}
	return nil
}

func generateRandomSecret() (string, error) {
	buf := make([]byte, minSecretBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func writeAutoSecretsAtomic(path string, payload autoSecretsFile) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("config: create auto-secrets directory %q: %w", dir, err)
	}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("config: marshal auto-secrets: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".goby-secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp auto-secrets file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp auto-secrets file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp auto-secrets file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: sync temp auto-secrets file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp auto-secrets file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("config: rename auto-secrets file: %w", err)
	}
	cleanup = false
	return nil
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.NodeID) == "" {
		c.NodeID = "goby-node"
	}
	if c.SegCacheMaxMB <= 0 {
		c.SegCacheMaxMB = defaultSegCacheMaxMB
	}
	if c.CQRSMaxMB <= 0 {
		c.CQRSMaxMB = defaultCQRSMaxMB
	}
	if c.TranscodeGridMS <= 0 {
		c.TranscodeGridMS = defaultTranscodeGridMS
	}
	if c.PGForegroundConns <= 0 {
		c.PGForegroundConns = pg.DefaultForegroundConns
	}
	if c.PGBackgroundConns <= 0 {
		c.PGBackgroundConns = pg.DefaultBackgroundConns
	}
	if strings.TrimSpace(c.DirectDatabaseURL) == "" {
		c.DirectDatabaseURL = strings.TrimSpace(c.DatabaseURL)
	}
	if strings.TrimSpace(c.LogLevel) == "" {
		c.LogLevel = defaultLogLevel
	}
	if strings.TrimSpace(c.BusBackend) == "" {
		c.BusBackend = string(bus.BackendPGOutbox)
	}
	if strings.TrimSpace(c.NATSStream) == "" {
		c.NATSStream = bus.DefaultNATSStream
	}
	return c
}

func parseSlogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func (c Config) pgConfig() pg.Config {
	pgCfg := pg.DefaultConfig(c.DatabaseURL)
	if direct := strings.TrimSpace(c.DirectDatabaseURL); direct != "" {
		pgCfg.DirectDatabaseURL = direct
	}
	if c.PGForegroundConns > 0 {
		pgCfg.ForegroundConns = c.PGForegroundConns
	}
	if c.PGBackgroundConns > 0 {
		pgCfg.BackgroundConns = c.PGBackgroundConns
	}
	pgCfg.SimpleProtocol = c.PGSimpleProtocol
	return pgCfg
}
