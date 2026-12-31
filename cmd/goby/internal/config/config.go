package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	DefaultListenAddr            = ":8096"
	DefaultLogLevel              = "info"
	DefaultSegCacheMaxMB         = 256
	DefaultTranscodeGridMS int64 = 4000
	MinTranscodeGridMS     int64 = 1000
	MaxTranscodeGridMS     int64 = 10000
	MinSecretBytes               = 32
)

// Config holds runtime settings for the single-instance goby server.
// Top-level fields stay flat-literal-compatible for callers and tests while
// grouped accessors (PGConfig, StorageRegistryConfig, MetadataRegistryConfig,
// etc.) expose cohesive sub-configurations.
type Config struct {
	// Server & Edge
	NodeID         string
	ListenAddr     string
	LogLevel       string
	EnableEmby     bool
	ServeUI        bool
	UIDir          string
	TrustedProxies []string

	// Security & Tokens
	MetricsToken         string
	WebhookToken         string
	AutoSecrets          bool
	SecretsFile          string
	TicketSecret         string
	TicketPreviousSecret string
	WebAuthnRPID         string
	WebAuthnRPOrigins    []string

	// PostgreSQL
	DatabaseURL       string
	PGForegroundConns int32
	PGBackgroundConns int32
	PGSimpleProtocol  bool

	// Storage & Media Delivery
	MediaRoot           string
	FontDir             string
	BlobDir             string
	ArtworkDir          string
	SegCacheMaxMB       int
	SegCacheSpillDir    string
	OriginInFlightMB    int32
	OriginRequests      int
	MaxDownloadsPerUser int
	MaxBandwidthMBps    int
	RetentionDays       int
	S3Endpoint          string
	S3Region            string
	S3AccessKey         string
	S3SecretKey         string
	S3SessionToken      string
	S3PathStyle         bool

	// Compute
	HWBackend        string
	HWDevice         string
	HelperBin        string // GOBY_MEDIA_WORKER_BIN (primary helper path or sibling discovery anchor)
	VideoWorkerBin   string // GOBY_VIDEO_WORKER_BIN (explicit goby-video-worker override)
	CPUWorkerBin     string // GOBY_CPU_WORKER_BIN (explicit goby-cpu-worker override)
	HelperArgs       []string
	WarmPoolSize     int
	MaxPoolSlots     int
	QueueTimeout     time.Duration
	MaxJobsPerHelper int
	GPUCacheDir      string
	TranscodeGridMS  int64

	// Metadata Providers
	TMDBAPIKey        string
	TMDBLanguage      string
	TMDBBaseURL       string
	TMDBImageBaseURL  string
	MetadataProviders string

	// First-Run Env Bootstrap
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

// LoadFromEnv reads goby configuration from process environment variables.
func LoadFromEnv() (Config, error) { return Load(os.Getenv) }

// Load reads goby configuration using the provided environment lookup function.
func Load(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	p := envParser{getenv: getenv}

	nodeID := "goby-node"
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		nodeID = "goby-" + strings.TrimSpace(host)
	}

	var trustedProxies []string
	if raw := p.str("GOBY_TRUSTED_PROXIES", ""); p.err == nil && raw != "" {
		parsed, err := identity.ParseTrustedProxies(raw)
		if err != nil {
			return Config{}, fmt.Errorf("config: invalid GOBY_TRUSTED_PROXIES %q: %w", raw, err)
		}
		trustedProxies = parsed
	}

	rawRPIDEnv := getenv("GOBY_WEBAUTHN_RP_ID")
	if err := validateWebAuthnEnvASCII("GOBY_WEBAUTHN_RP_ID", rawRPIDEnv); err != nil {
		return Config{}, err
	}

	var webAuthnRPOrigins []string
	if rawOriginsEnv := getenv("GOBY_WEBAUTHN_RP_ORIGINS"); rawOriginsEnv != "" {
		if err := validateWebAuthnEnvASCII("GOBY_WEBAUTHN_RP_ORIGINS", rawOriginsEnv); err != nil {
			return Config{}, err
		}
		if strings.TrimSpace(rawOriginsEnv) != "" {
			for _, part := range strings.Split(rawOriginsEnv, ",") {
				trimmed := strings.TrimSpace(part)
				if trimmed == "" {
					return Config{}, fmt.Errorf("config: invalid GOBY_WEBAUTHN_RP_ORIGINS %q: contains empty origin entry", rawOriginsEnv)
				}
				if canonical, _, ok := identity.CanonicalizeWebAuthnOrigin(trimmed); ok {
					webAuthnRPOrigins = append(webAuthnRPOrigins, canonical)
				} else {
					webAuthnRPOrigins = append(webAuthnRPOrigins, trimmed)
				}
			}
		}
	}

	cfg := Config{
		// Server & Edge
		NodeID:         nodeID,
		ListenAddr:     p.str("GOBY_LISTEN", DefaultListenAddr),
		LogLevel:       p.lower("GOBY_LOG_LEVEL", DefaultLogLevel),
		EnableEmby:     p.boolVal("GOBY_ENABLE_EMBY", true),
		ServeUI:        p.boolVal("GOBY_SERVE_UI", true),
		UIDir:          p.str("GOBY_UI_DIR", ""),
		TrustedProxies: trustedProxies,

		// Security & Tokens
		MetricsToken:         p.str("GOBY_METRICS_TOKEN", ""),
		WebhookToken:         p.str("GOBY_WEBHOOK_TOKEN", ""),
		AutoSecrets:          p.boolVal("GOBY_AUTO_SECRETS", false),
		SecretsFile:          p.str("GOBY_SECRETS_FILE", ""),
		TicketSecret:         getenv("GOBY_TICKET_SECRET"),
		TicketPreviousSecret: getenv("GOBY_TICKET_PREVIOUS_SECRET"),
		WebAuthnRPID:         strings.ToLower(strings.TrimSpace(rawRPIDEnv)),
		WebAuthnRPOrigins:    webAuthnRPOrigins,

		// PostgreSQL
		DatabaseURL:       p.str("GOBY_DATABASE_URL", ""),
		PGForegroundConns: p.posInt32("GOBY_PG_FG_CONNS", pg.DefaultForegroundConns),
		PGBackgroundConns: p.posInt32("GOBY_PG_BG_CONNS", pg.DefaultBackgroundConns),
		PGSimpleProtocol:  p.boolVal("GOBY_PG_SIMPLE_PROTOCOL", false),

		// Storage & Media Delivery
		MediaRoot:           p.str("GOBY_MEDIA_ROOT", ""),
		FontDir:             p.str("GOBY_FONT_DIR", ""),
		BlobDir:             p.str("GOBY_BLOB_DIR", ""),
		ArtworkDir:          p.str("GOBY_ARTWORK_DIR", ""),
		SegCacheMaxMB:       p.posInt("GOBY_SEGCACHE_MAX_MB", DefaultSegCacheMaxMB),
		SegCacheSpillDir:    p.str("GOBY_SEGCACHE_SPILL_DIR", ""),
		OriginInFlightMB:    p.posInt32("GOBY_ORIGIN_INFLIGHT_MB", 0),
		OriginRequests:      p.posInt("GOBY_ORIGIN_REQUESTS", 0),
		MaxDownloadsPerUser: p.intRange("GOBY_MAX_DOWNLOADS_PER_USER", 4, 1, 32),
		MaxBandwidthMBps:    p.intRange("GOBY_MAX_BANDWIDTH_MBPS_PER_USER", 0, 0, 10000),
		RetentionDays:       p.intRange("GOBY_RETENTION_DAYS", 90, 1, 3650),
		S3Endpoint:          p.str("GOBY_S3_ENDPOINT", ""),
		S3Region:            p.str("GOBY_S3_REGION", ""),
		S3AccessKey:         p.str("GOBY_S3_ACCESS_KEY", ""),
		S3SecretKey:         getenv("GOBY_S3_SECRET_KEY"),
		S3SessionToken:      getenv("GOBY_S3_SESSION_TOKEN"),
		S3PathStyle:         p.boolVal("GOBY_S3_PATH_STYLE", false),

		// Compute
		HWBackend:        p.lower("GOBY_HW_BACKEND", ""),
		HWDevice:         p.str("GOBY_HW_DEVICE", ""),
		HelperBin:        p.str("GOBY_MEDIA_WORKER_BIN", ""),
		VideoWorkerBin:   p.str("GOBY_VIDEO_WORKER_BIN", ""),
		CPUWorkerBin:     p.str("GOBY_CPU_WORKER_BIN", ""),
		WarmPoolSize:     p.posInt("GOBY_WARM_POOL_SIZE", 0),
		MaxPoolSlots:     p.intRange("GOBY_MAX_POOL_SLOTS", 0, 1, 4096),
		QueueTimeout:     p.durationMaxSec("GOBY_QUEUE_TIMEOUT", 60),
		MaxJobsPerHelper: p.posInt("GOBY_MAX_JOBS_PER_HELPER", 0),
		GPUCacheDir:      p.str("GOBY_GPU_CACHE_DIR", ""),
		TranscodeGridMS:  p.posInt64("GOBY_TRANSCODE_GRID_MS", DefaultTranscodeGridMS),

		// Metadata Providers
		TMDBAPIKey:        p.str("GOBY_TMDB_API_KEY", ""),
		TMDBLanguage:      p.str("GOBY_TMDB_LANGUAGE", ""),
		TMDBBaseURL:       p.str("GOBY_TMDB_BASE_URL", ""),
		TMDBImageBaseURL:  p.str("GOBY_TMDB_IMAGE_BASE_URL", ""),
		MetadataProviders: p.str("GOBY_METADATA_PROVIDERS", ""),

		// First-Run Env Bootstrap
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
		sec, secFile, err := identity.EnsureAutoTicketSecret(cfg.SecretsFile, cfg.TicketSecret)
		if err != nil {
			return Config{}, err
		}
		cfg.SecretsFile = secFile
		cfg.TicketSecret = sec
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate checks general server configuration invariants across all sub-config groups.
func (c Config) Validate() error {
	for _, fn := range []func() error{c.validateCoreLimits, c.validateCompute, c.validateSecurityAndMetadata} {
		if err := fn(); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) validateCoreLimits() error {
	if c.SegCacheMaxMB <= 0 {
		return errors.New("config: GOBY_SEGCACHE_MAX_MB must be > 0")
	}
	if c.PGForegroundConns <= 0 {
		return errors.New("config: GOBY_PG_FG_CONNS must be > 0")
	}
	if c.PGBackgroundConns <= 0 {
		return errors.New("config: GOBY_PG_BG_CONNS must be > 0")
	}
	switch strings.ToLower(strings.TrimSpace(c.LogLevel)) {
	case "", "debug", "info", "warn", "error":
	default:
		return fmt.Errorf("config: unsupported GOBY_LOG_LEVEL %q (must be debug|info|warn|error)", c.LogLevel)
	}
	return nil
}

func (c Config) validateCompute() error {
	if c.TranscodeGridMS < MinTranscodeGridMS || c.TranscodeGridMS > MaxTranscodeGridMS {
		return fmt.Errorf("config: GOBY_TRANSCODE_GRID_MS must be in [%d, %d], got %d", MinTranscodeGridMS, MaxTranscodeGridMS, c.TranscodeGridMS)
	}
	switch strings.ToLower(strings.TrimSpace(c.HWBackend)) {
	case "", hwspec.BackendSoftware, hwspec.BackendVAAPI, hwspec.BackendNVENC, hwspec.BackendCUDA, hwspec.BackendQSV, hwspec.BackendVulkan, hwspec.BackendVideoToolbox:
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
	return nil
}

func (c Config) validateSecurityAndMetadata() error {
	if c.TicketSecret != "" && len(c.TicketSecret) < MinSecretBytes {
		return fmt.Errorf("config: GOBY_TICKET_SECRET must be at least %d bytes", MinSecretBytes)
	}
	if c.TicketPreviousSecret != "" && len(c.TicketPreviousSecret) < MinSecretBytes {
		return fmt.Errorf("config: GOBY_TICKET_PREVIOUS_SECRET must be at least %d bytes", MinSecretBytes)
	}
	for _, f := range []struct{ env, val string }{
		{"GOBY_HW_DEVICE", c.HWDevice},
		{"GOBY_MEDIA_WORKER_BIN", c.HelperBin}, {"GOBY_VIDEO_WORKER_BIN", c.VideoWorkerBin}, {"GOBY_CPU_WORKER_BIN", c.CPUWorkerBin},
		{"GOBY_GPU_CACHE_DIR", c.GPUCacheDir}, {"GOBY_FONT_DIR", c.FontDir}, {"GOBY_METRICS_TOKEN", c.MetricsToken},
		{"GOBY_WEBHOOK_TOKEN", c.WebhookToken}, {"GOBY_UI_DIR", c.UIDir}, {"GOBY_SECRETS_FILE", c.SecretsFile},
		{"GOBY_METADATA_PROVIDERS", c.MetadataProviders}, {"GOBY_WEBAUTHN_RP_ID", c.WebAuthnRPID},
	} {
		if strings.ContainsAny(f.val, "\x00\r\n") {
			return fmt.Errorf("config: %s contains control characters", f.env)
		}
	}
	for _, rawOrigin := range c.WebAuthnRPOrigins {
		if strings.ContainsAny(rawOrigin, "\x00\r\n") {
			return fmt.Errorf("config: GOBY_WEBAUTHN_RP_ORIGINS contains control characters")
		}
		if _, _, ok := identity.CanonicalizeWebAuthnOrigin(rawOrigin); !ok {
			return fmt.Errorf("config: invalid GOBY_WEBAUTHN_RP_ORIGINS entry %q: must be a valid http:// or https:// origin without path, query, or malformed port", rawOrigin)
		}
	}
	if err := identity.ValidateWebAuthnConfig(c.WebAuthnRPID, c.WebAuthnRPOrigins); err != nil {
		return fmt.Errorf("config: invalid WebAuthn settings: %w", err)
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
	if _, err := identity.BuildTicketSigner(c.TicketSecret, c.TicketPreviousSecret); err != nil {
		return fmt.Errorf("config: GOBY_TICKET_SECRET (>=%d bytes) is required: %w", MinSecretBytes, err)
	}
	return nil
}

// WithDefaults fills omitted numeric and string fields with runtime defaults.
func (c Config) WithDefaults() Config {
	if strings.TrimSpace(c.NodeID) == "" {
		c.NodeID = "goby-node"
	}
	if c.SegCacheMaxMB <= 0 {
		c.SegCacheMaxMB = DefaultSegCacheMaxMB
	}
	if c.TranscodeGridMS <= 0 {
		c.TranscodeGridMS = DefaultTranscodeGridMS
	}
	if c.PGForegroundConns <= 0 {
		c.PGForegroundConns = pg.DefaultForegroundConns
	}
	if c.PGBackgroundConns <= 0 {
		c.PGBackgroundConns = pg.DefaultBackgroundConns
	}
	if strings.TrimSpace(c.LogLevel) == "" {
		c.LogLevel = DefaultLogLevel
	}
	return c
}

// ResolveHealthcheckURL resolves the local /healthz probe URL from GOBY_LISTEN.
func ResolveHealthcheckURL(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("GOBY_LISTEN"))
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

// ParseSlogLevel maps a configured log-level string to its slog.Level.
func ParseSlogLevel(raw string) slog.Level {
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

// PGConfig builds the PostgreSQL pool configuration from c.
func (c Config) PGConfig() pg.Config {
	pgCfg := pg.DefaultConfig(c.DatabaseURL)
	if c.PGForegroundConns > 0 {
		pgCfg.ForegroundConns = c.PGForegroundConns
	}
	if c.PGBackgroundConns > 0 {
		pgCfg.BackgroundConns = c.PGBackgroundConns
	}
	pgCfg.SimpleProtocol = c.PGSimpleProtocol
	return pgCfg
}

// StorageRegistryConfig builds the storage backend registry configuration from c.
func (c Config) StorageRegistryConfig() storage.RegistryConfig {
	return storage.RegistryConfig{
		MediaRoot: c.MediaRoot,
		S3Defaults: storage.S3Config{
			Endpoint:        c.S3Endpoint,
			Region:          c.S3Region,
			AccessKeyID:     c.S3AccessKey,
			SecretAccessKey: c.S3SecretKey,
			SessionToken:    c.S3SessionToken,
			UsePathStyle:    c.S3PathStyle,
		},
	}
}

// MetadataRegistryConfig builds the metadata provider registry configuration from c.
func (c Config) MetadataRegistryConfig() metadata.DefaultRegistryConfig {
	return metadata.DefaultRegistryConfig{
		TMDBAPIKey:        c.TMDBAPIKey,
		TMDBLanguage:      c.TMDBLanguage,
		TMDBBaseURL:       c.TMDBBaseURL,
		TMDBImageBaseURL:  c.TMDBImageBaseURL,
		MetadataProviders: c.MetadataProviders,
	}
}

// EnvBootstrapConfig builds the first-run environment bootstrap configuration from c.
func (c Config) EnvBootstrapConfig(
	id *identity.Service,
	runner *jobs.Runner,
	libs adminapi.LibraryAdmin,
	logger *slog.Logger,
) adminapi.EnvBootstrapConfig {
	return adminapi.EnvBootstrapConfig{
		NodeID:        c.NodeID,
		AdminUser:     c.BootstrapAdminUser,
		AdminPassword: c.BootstrapAdminPassword,
		LibraryName:   c.BootstrapLibraryName,
		LibraryKind:   c.BootstrapLibraryKind,
		LibraryPath:   c.BootstrapLibraryPath,
		MediaRoot:     c.MediaRoot,
		Identity:      id,
		Jobs:          runner,
		Libraries:     libs,
		Logger:        logger,
	}
}

func validateWebAuthnEnvASCII(name, value string) error {
	for i := 0; i < len(value); i++ {
		if value[i] < 0x20 || value[i] == 0x7f {
			return fmt.Errorf("config: %s contains ASCII control characters", name)
		}
		if value[i] > 0x7f {
			return fmt.Errorf("config: %s contains non-ASCII characters; use Punycode (ASCII A-labels)", name)
		}
	}
	return nil
}
