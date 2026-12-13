package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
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
	defaultTranscodeGridMS int64 = 4000
	minTranscodeGridMS     int64 = 1000
	maxTranscodeGridMS     int64 = 10000
	minSecretBytes               = 32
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
	SearchBackend          string
	SearchBin              string
	SearchIndexDir         string
	HWBackend              string
	HWDevice               string
	HelperBin              string
	CPUHelperBin           string
	FontHelperBin          string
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

type envParser struct {
	getenv func(string) string
	err    error
}

func (p *envParser) str(key, def string) string {
	if v := strings.TrimSpace(p.getenv(key)); v != "" {
		return v
	}
	return def
}

func (p *envParser) lower(key, def string) string {
	return strings.ToLower(p.str(key, def))
}

func (p *envParser) boolVal(key string, def bool) bool {
	raw := strings.TrimSpace(p.getenv(key))
	if p.err != nil || raw == "" {
		return def
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		p.err = fmt.Errorf("config: invalid %s %q: %w", key, raw, err)
		return def
	}
	return b
}

func (p *envParser) parsePosInt(key string, bitSize int) (int64, bool) {
	raw := strings.TrimSpace(p.getenv(key))
	if p.err != nil || raw == "" {
		return 0, false
	}
	v, err := strconv.ParseInt(raw, 10, bitSize)
	if err != nil || v <= 0 {
		p.err = fmt.Errorf("config: invalid %s %q: must be positive integer", key, raw)
		return 0, false
	}
	return v, true
}

func (p *envParser) posInt(key string, def int) int {
	if v, ok := p.parsePosInt(key, strconv.IntSize); ok {
		return int(v)
	}
	return def
}

func (p *envParser) posInt32(key string, def int32) int32 {
	if v, ok := p.parsePosInt(key, 32); ok {
		return int32(v)
	}
	return def
}

func (p *envParser) posInt64(key string, def int64) int64 {
	if v, ok := p.parsePosInt(key, 64); ok {
		return v
	}
	return def
}

func (p *envParser) intRange(key string, def, minVal, maxVal int) int {
	raw := strings.TrimSpace(p.getenv(key))
	if p.err != nil || raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minVal || v > maxVal {
		p.err = fmt.Errorf("config: invalid %s %q: must be integer in [%d, %d]", key, raw, minVal, maxVal)
		return def
	}
	return v
}

func (p *envParser) durationMaxSec(key string, maxSec int) time.Duration {
	raw := strings.TrimSpace(p.getenv(key))
	if p.err != nil || raw == "" {
		return 0
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d > time.Duration(maxSec)*time.Second {
		p.err = fmt.Errorf("config: invalid %s %q: must be duration in (0s, %ds]", key, raw, maxSec)
		return 0
	}
	return d
}

func (p *envParser) keyRing(keysEnv, fileEnv string) (string, string) {
	keys := p.getenv(keysEnv)
	file := strings.TrimSpace(p.getenv(fileEnv))
	if p.err == nil && strings.TrimSpace(keys) == "" && file != "" {
		raw, err := identity.ReadKeyRingFile(file)
		if err != nil {
			p.err = fmt.Errorf("config: read %s %q: %w", fileEnv, file, err)
			return "", file
		}
		keys = raw
	}
	return keys, file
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
	p := envParser{getenv: getenv}

	nodeID := p.str("GOBY_NODE_ID", "")
	if nodeID == "" {
		if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
			nodeID = "goby-" + strings.TrimSpace(host)
		} else {
			nodeID = "goby-node"
		}
	}

	var peerURLs []string
	if raw := p.str("GOBY_PEER_URLS", ""); raw != "" {
		for part := range strings.SplitSeq(raw, ",") {
			if u := strings.TrimRight(strings.TrimSpace(part), "/"); u != "" {
				peerURLs = append(peerURLs, u)
			}
		}
	}

	databaseURL := p.str("GOBY_DATABASE_URL", "")
	ticketKeys, ticketKeysFile := p.keyRing("GOBY_TICKET_KEYS", "GOBY_TICKET_KEYS_FILE")
	workerSharedKeys, workerKeysFile := p.keyRing("GOBY_WORKER_SHARED_KEYS", "GOBY_WORKER_KEYS_FILE")

	var trustedProxies []string
	if raw := p.str("GOBY_TRUSTED_PROXIES", ""); p.err == nil && raw != "" {
		parsed, err := identity.ParseTrustedProxies(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_TRUSTED_PROXIES %q: %w", raw, err)
		}
		trustedProxies = parsed
	}

	cfg := Config{
		NodeID:                 nodeID,
		ListenAddr:             p.str("GOBY_LISTEN", defaultListenAddr),
		InternalListenAddr:     p.str("GOBY_INTERNAL_LISTEN_ADDR", ""),
		LogLevel:               p.lower("GOBY_LOG_LEVEL", defaultLogLevel),
		MetricsToken:           p.str("GOBY_METRICS_TOKEN", ""),
		WebhookToken:           p.str("GOBY_WEBHOOK_TOKEN", ""),
		EnableEmby:             p.boolVal("GOBY_ENABLE_EMBY", true),
		ServeUI:                p.boolVal("GOBY_SERVE_UI", true),
		UIDir:                  p.str("GOBY_UI_DIR", ""),
		AutoSecrets:            p.boolVal("GOBY_AUTO_SECRETS", false),
		SecretsFile:            p.str("GOBY_SECRETS_FILE", ""),
		DatabaseURL:            databaseURL,
		DirectDatabaseURL:      p.str("GOBY_DATABASE_DIRECT_URL", databaseURL),
		PGForegroundConns:      p.posInt32("GOBY_PG_FG_CONNS", pg.DefaultForegroundConns),
		PGBackgroundConns:      p.posInt32("GOBY_PG_BG_CONNS", pg.DefaultBackgroundConns),
		PGSimpleProtocol:       p.boolVal("GOBY_PG_SIMPLE_PROTOCOL", false),
		BusBackend:             p.lower("GOBY_BUS_BACKEND", string(bus.BackendPGOutbox)),
		NATSURL:                p.str("GOBY_NATS_URL", ""),
		NATSToken:              p.str("GOBY_NATS_TOKEN", ""),
		NATSStream:             p.str("GOBY_NATS_STREAM", bus.DefaultNATSStream),
		NATSReplicas:           p.intRange("GOBY_NATS_REPLICAS", 0, 1, 5),
		AllowSharedFSBlobs:     p.boolVal("GOBY_ALLOW_SHARED_FS_BLOBS", false),
		TicketSecret:           getenv("GOBY_TICKET_SECRET"),
		TicketKeys:             ticketKeys,
		TicketKeysFile:         ticketKeysFile,
		WorkerSharedSecret:     getenv("GOBY_WORKER_SHARED_SECRET"),
		WorkerSharedKeys:       workerSharedKeys,
		WorkerKeysFile:         workerKeysFile,
		MediaRoot:              p.str("GOBY_MEDIA_ROOT", ""),
		BlobDir:                p.str("GOBY_BLOB_DIR", ""),
		SegCacheMaxMB:          p.posInt("GOBY_SEGCACHE_MAX_MB", defaultSegCacheMaxMB),
		SegCacheSpillDir:       p.str("GOBY_SEGCACHE_SPILL_DIR", ""),
		SearchBackend:          p.lower("GOBY_SEARCH_BACKEND", "tantivy"),
		SearchBin:              p.str("GOBY_SEARCH_BIN", ""),
		SearchIndexDir:         p.str("GOBY_SEARCH_INDEX_DIR", ""),
		HWBackend:              p.lower("GOBY_HW_BACKEND", ""),
		HWDevice:               p.str("GOBY_HW_DEVICE", ""),
		HelperBin:              p.str("GOBY_HELPER_BIN", ""),
		CPUHelperBin:           p.str("GOBY_CPU_HELPER_BIN", ""),
		FontHelperBin:          p.str("GOBY_FONT_HELPER_BIN", ""),
		WarmPoolSize:           p.posInt("GOBY_WARM_POOL_SIZE", 0),
		MaxPoolSlots:           p.intRange("GOBY_MAX_POOL_SLOTS", 0, 1, 4096),
		QueueTimeout:           p.durationMaxSec("GOBY_QUEUE_TIMEOUT", 60),
		MaxJobsPerHelper:       p.posInt("GOBY_MAX_JOBS_PER_HELPER", 0),
		GPUCacheDir:            p.str("GOBY_GPU_CACHE_DIR", ""),
		TranscodeGridMS:        p.posInt64("GOBY_TRANSCODE_GRID_MS", defaultTranscodeGridMS),
		InternalURL:            strings.TrimRight(p.str("GOBY_INTERNAL_URL", ""), "/"),
		PeerURLs:               peerURLs,
		S3Endpoint:             p.str("GOBY_S3_ENDPOINT", ""),
		S3Region:               p.str("GOBY_S3_REGION", ""),
		S3Bucket:               p.str("GOBY_S3_BUCKET", ""),
		S3AccessKey:            p.str("GOBY_S3_ACCESS_KEY", ""),
		S3SecretKey:            getenv("GOBY_S3_SECRET_KEY"),
		S3SessionToken:         getenv("GOBY_S3_SESSION_TOKEN"),
		S3Prefix:               p.str("GOBY_S3_PREFIX", ""),
		S3PathStyle:            p.boolVal("GOBY_S3_PATH_STYLE", false),
		TMDBAPIKey:             p.str("GOBY_TMDB_API_KEY", ""),
		TMDBLanguage:           p.str("GOBY_TMDB_LANGUAGE", ""),
		TMDBBaseURL:            p.str("GOBY_TMDB_BASE_URL", ""),
		TMDBImageBaseURL:       p.str("GOBY_TMDB_IMAGE_BASE_URL", ""),
		MetadataProviders:      p.str("GOBY_METADATA_PROVIDERS", ""),
		TrustedProxies:         trustedProxies,
		BootstrapAdminUser:     p.str("GOBY_BOOTSTRAP_ADMIN_USER", ""),
		BootstrapAdminPassword: getenv("GOBY_BOOTSTRAP_ADMIN_PASSWORD"),
		BootstrapLibraryName:   p.str("GOBY_BOOTSTRAP_LIBRARY_NAME", ""),
		BootstrapLibraryKind:   p.str("GOBY_BOOTSTRAP_LIBRARY_KIND", ""),
		BootstrapLibraryPath:   p.str("GOBY_BOOTSTRAP_LIBRARY_PATH", ""),
	}
	if p.err != nil {
		return Config{}, p.err
	}
	if cfg.AutoSecrets {
		res, err := identity.EnsureAutoSecrets(identity.AutoSecretsInput{
			SecretsFile:        cfg.SecretsFile,
			BlobDir:            cfg.BlobDir,
			TicketSecret:       cfg.TicketSecret,
			TicketKeys:         cfg.TicketKeys,
			TicketKeysFile:     cfg.TicketKeysFile,
			WorkerSharedSecret: cfg.WorkerSharedSecret,
			WorkerSharedKeys:   cfg.WorkerSharedKeys,
			WorkerKeysFile:     cfg.WorkerKeysFile,
		})
		if err != nil {
			return Config{}, err
		}
		cfg.SecretsFile = res.SecretsFile
		cfg.TicketSecret = res.TicketSecret
		cfg.WorkerSharedSecret = res.WorkerSharedSecret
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
	if c.SegCacheMaxMB <= 0 {
		return errors.New("config: GOBY_SEGCACHE_MAX_MB must be > 0")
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
	if c.WorkerSharedSecret != "" && len(c.WorkerSharedSecret) < minSecretBytes {
		return fmt.Errorf("config: GOBY_WORKER_SHARED_SECRET must be at least %d bytes", minSecretBytes)
	}
	if strings.TrimSpace(c.WorkerSharedKeys) != "" {
		if _, err := workerwire.ParseKeyRing(c.WorkerSharedKeys, ""); err != nil {
			return fmt.Errorf("config: invalid GOBY_WORKER_SHARED_KEYS: %w", err)
		}
	}
	switch strings.ToLower(strings.TrimSpace(c.HWBackend)) {
	case "", ffmpeg.BackendSoftware, ffmpeg.BackendVAAPI, ffmpeg.BackendNVENC, ffmpeg.BackendCUDA, ffmpeg.BackendQSV, ffmpeg.BackendVulkan, ffmpeg.BackendVideoToolbox:
	default:
		return fmt.Errorf("config: unsupported GOBY_HW_BACKEND %q", c.HWBackend)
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
	for _, f := range []struct{ env, val string }{
		{"GOBY_NODE_ID", c.NodeID},
		{"GOBY_TICKET_KEYS_FILE", c.TicketKeysFile},
		{"GOBY_WORKER_KEYS_FILE", c.WorkerKeysFile},
		{"GOBY_HW_DEVICE", c.HWDevice},
		{"GOBY_HELPER_BIN", c.HelperBin},
		{"GOBY_CPU_HELPER_BIN", c.CPUHelperBin},
		{"GOBY_FONT_HELPER_BIN", c.FontHelperBin},
		{"GOBY_GPU_CACHE_DIR", c.GPUCacheDir},
		{"GOBY_INTERNAL_LISTEN_ADDR", c.InternalListenAddr},
		{"GOBY_METRICS_TOKEN", c.MetricsToken},
		{"GOBY_WEBHOOK_TOKEN", c.WebhookToken},
		{"GOBY_UI_DIR", c.UIDir},
		{"GOBY_SECRETS_FILE", c.SecretsFile},
		{"GOBY_NATS_URL", c.NATSURL},
		{"GOBY_NATS_TOKEN", c.NATSToken},
		{"GOBY_NATS_STREAM", c.NATSStream},
		{"GOBY_METADATA_PROVIDERS", c.MetadataProviders},
	} {
		if strings.ContainsAny(f.val, "\x00\r\n") {
			return fmt.Errorf("config: %s contains control characters", f.env)
		}
	}
	busKind, err := bus.ParseBackendKind(c.BusBackend)
	if err != nil {
		return fmt.Errorf("config: invalid GOBY_BUS_BACKEND: %w", err)
	}
	if busKind == bus.BackendNATS && strings.TrimSpace(c.NATSURL) == "" {
		return errors.New("config: GOBY_NATS_URL is required when GOBY_BUS_BACKEND=nats")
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
	ticketKeys, err := identity.ResolveKeyRingSource(c.TicketKeys, c.TicketKeysFile)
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

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.NodeID) == "" {
		c.NodeID = "goby-node"
	}
	if c.SegCacheMaxMB <= 0 {
		c.SegCacheMaxMB = defaultSegCacheMaxMB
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
