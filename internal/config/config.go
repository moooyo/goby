package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/moooyo/goby/internal/diagnostics"
)

const GoVersion = "1.27.1"
const FFmpegVersion = "9.0.1"

type Config struct {
	ListenAddress         string
	DatabaseURL           string
	PublicURL             string
	ServerName            string
	NodeRole              NodeRole
	SetupToken            string
	WorkerSharedSecret    string `json:"-"`
	MediaTicketSecret     string `json:"-"`
	CookieSecure          bool
	WebDirectory          string
	FFmpegPath            string
	FFprobePath           string
	TrustedProxies        []netip.Prefix
	MediaRoots            []string
	NFORecoveryRoots      []string `json:"-"`
	StartupTimeout        time.Duration
	APIKeyMasterKeyFile   string
	Transcoding           TranscodingConfig
	Timeshift             TimeshiftConfig
	SubtitleCache         SubtitleCacheConfig
	MediaDiagnostics      MediaDiagnosticsConfig
	MediaOperations       MediaOperationsConfig
	MediaAnalysis         MediaAnalysisConfig
	ScanEvidence          ScanEvidenceConfig
	Diagnostics           diagnostics.Config
	ActivityRetentionDays int
	Updates               UpdateConfig              `json:"-"`
	OnlineProviders       OnlineProvidersConfig     `json:"-"`
	DynamicSources        []DynamicSourceDefinition `json:"-"`

	FastLibraryIngest         bool
	FastLibraryOnlineMetadata bool
	RealtimeWatch             bool
	RealtimeWatchDebounce     time.Duration
	RealtimeWatchMaxWatches   int
	HostStatusEnabled         bool
	HostStatusMediaStorage    bool
}

func Load() (Config, error) {
	c := Config{
		ListenAddress:       env("GOBY_LISTEN", ":8096"),
		DatabaseURL:         os.Getenv("GOBY_DATABASE_URL"),
		PublicURL:           strings.TrimRight(env("GOBY_PUBLIC_URL", "http://localhost:8096"), "/"),
		ServerName:          env("GOBY_SERVER_NAME", "Goby"),
		NodeRole:            NodeRole(env("GOBY_NODE_ROLE", string(NodeRoleAll))),
		SetupToken:          os.Getenv("GOBY_SETUP_TOKEN"),
		WorkerSharedSecret:  os.Getenv("GOBY_WORKER_SHARED_SECRET"),
		MediaTicketSecret:   os.Getenv("GOBY_MEDIA_TICKET_SECRET"),
		WebDirectory:        env("GOBY_WEB_DIR", "web/admin/dist"),
		FFmpegPath:          env("GOBY_FFMPEG", "ffmpeg"),
		FFprobePath:         env("GOBY_FFPROBE", "ffprobe"),
		MediaRoots:          filepath.SplitList(os.Getenv("GOBY_MEDIA_ROOTS")),
		NFORecoveryRoots:    filepath.SplitList(os.Getenv("GOBY_NFO_RECOVERY_ROOTS")),
		APIKeyMasterKeyFile: env("GOBY_API_KEY_MASTER_KEY_FILE", "application-key-master.key"),
	}
	var err error
	for _, entry := range strings.Split(os.Getenv("GOBY_TRUSTED_PROXIES"), ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		prefix, parseErr := netip.ParsePrefix(entry)
		if parseErr != nil {
			return Config{}, fmt.Errorf("GOBY_TRUSTED_PROXIES must contain comma-separated IP CIDRs")
		}
		c.TrustedProxies = append(c.TrustedProxies, prefix.Masked())
	}
	c.FastLibraryIngest, err = strconv.ParseBool(env("GOBY_FAST_LIBRARY_INGEST", "true"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_FAST_LIBRARY_INGEST must be a boolean")
	}
	c.FastLibraryOnlineMetadata, err = strconv.ParseBool(env("GOBY_FAST_LIBRARY_ONLINE_METADATA", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_FAST_LIBRARY_ONLINE_METADATA must be a boolean")
	}
	c.RealtimeWatch, err = strconv.ParseBool(env("GOBY_REALTIME_WATCH", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_REALTIME_WATCH must be a boolean")
	}
	c.RealtimeWatchDebounce, err = time.ParseDuration(env("GOBY_REALTIME_WATCH_DEBOUNCE", "2500ms"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_REALTIME_WATCH_DEBOUNCE must be a valid Go duration")
	}
	c.RealtimeWatchMaxWatches, err = strconv.Atoi(env("GOBY_REALTIME_WATCH_MAX_WATCHES", "4096"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_REALTIME_WATCH_MAX_WATCHES must be an integer")
	}
	c.HostStatusEnabled, err = strconv.ParseBool(env("GOBY_HOST_STATUS_ENABLED", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_HOST_STATUS_ENABLED must be a boolean")
	}
	c.HostStatusMediaStorage, err = strconv.ParseBool(env("GOBY_HOST_STATUS_MEDIA_STORAGE", "false"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_HOST_STATUS_MEDIA_STORAGE must be a boolean")
	}
	c.CookieSecure, err = strconv.ParseBool(env("GOBY_COOKIE_SECURE", "true"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_COOKIE_SECURE must be a boolean")
	}
	c.StartupTimeout, err = time.ParseDuration(env("GOBY_STARTUP_TIMEOUT", "5m"))
	if err != nil {
		return Config{}, fmt.Errorf("GOBY_STARTUP_TIMEOUT must be a Go duration between 1s and 30m")
	}
	c.Transcoding, err = loadTranscoding()
	if err != nil {
		return Config{}, err
	}
	c.Timeshift, err = loadTimeshift()
	if err != nil {
		return Config{}, err
	}
	c.SubtitleCache, err = loadSubtitleCache()
	if err != nil {
		return Config{}, err
	}
	c.MediaDiagnostics, err = loadMediaDiagnostics()
	if err != nil {
		return Config{}, err
	}
	c.MediaOperations, err = loadMediaOperations()
	if err != nil {
		return Config{}, err
	}
	c.MediaAnalysis, err = loadMediaAnalysis()
	if err != nil {
		return Config{}, err
	}
	c.ScanEvidence, err = loadScanEvidence()
	if err != nil {
		return Config{}, err
	}
	c.Diagnostics, c.ActivityRetentionDays, err = loadObservability()
	if err != nil {
		return Config{}, err
	}
	c.Updates, err = loadUpdates()
	if err != nil {
		return Config{}, err
	}
	c.OnlineProviders, err = loadOnlineProviders()
	if err != nil {
		return Config{}, err
	}
	c.DynamicSources, err = loadDynamicSources()
	if err != nil {
		return Config{}, err
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	c.WebDirectory, err = filepath.Abs(c.WebDirectory)
	if err != nil {
		return Config{}, err
	}
	c.APIKeyMasterKeyFile, err = filepath.Abs(c.APIKeyMasterKeyFile)
	return c, err
}

func (c Config) Validate() error {
	if _, err := HTTPBindingDefaults(c.ListenAddress); err != nil {
		return err
	}
	u, err := url.Parse(c.DatabaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Host == "" {
		return fmt.Errorf("GOBY_DATABASE_URL must be a PostgreSQL connection URL")
	}
	u, err = url.Parse(c.PublicURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("GOBY_PUBLIC_URL must be an HTTP(S) origin without credentials, query, or path")
	}
	if err := ValidateServerName(c.ServerName); err != nil {
		return err
	}
	if c.SetupToken != "" && len(c.SetupToken) < 24 {
		return fmt.Errorf("GOBY_SETUP_TOKEN must contain at least 24 bytes")
	}
	if c.WorkerSharedSecret != "" && len(c.WorkerSharedSecret) < 32 {
		return fmt.Errorf("GOBY_WORKER_SHARED_SECRET must contain at least 32 bytes")
	}
	if err := c.validateNodeRole(); err != nil {
		return err
	}
	if c.StartupTimeout < time.Second || c.StartupTimeout > 30*time.Minute {
		return fmt.Errorf("GOBY_STARTUP_TIMEOUT must be a Go duration between 1s and 30m")
	}
	if strings.ContainsRune(c.APIKeyMasterKeyFile, '\x00') || len(c.APIKeyMasterKeyFile) > 4096 ||
		(c.APIKeyMasterKeyFile != "" && (strings.TrimSpace(c.APIKeyMasterKeyFile) == "" || filepath.Base(c.APIKeyMasterKeyFile) == "." || filepath.Base(c.APIKeyMasterKeyFile) == string(filepath.Separator))) {
		return fmt.Errorf("GOBY_API_KEY_MASTER_KEY_FILE must name a bounded persistent key file")
	}
	if err := validateObservability(c.Diagnostics.WithDefaults(), c.ActivityRetentionDays); err != nil {
		return err
	}
	if err := c.MediaDiagnostics.Validate(); err != nil {
		return err
	}
	if err := c.MediaOperations.Validate(); err != nil {
		return err
	}
	if err := c.validateMediaAnalysis(); err != nil {
		return err
	}
	if err := c.validateScanEvidence(); err != nil {
		return err
	}
	if err := ValidateNFORecoveryRootPaths(c.NFORecoveryRoots); err != nil {
		return err
	}
	if len(c.NFORecoveryRoots) != 0 && len(c.MediaRoots) == 0 {
		return fmt.Errorf("GOBY_NFO_RECOVERY_ROOTS requires an existing GOBY_MEDIA_ROOTS allowlist")
	}
	if c.FastLibraryOnlineMetadata && (!c.FastLibraryIngest || !c.OnlineProviders.Enabled) {
		return fmt.Errorf("GOBY_FAST_LIBRARY_ONLINE_METADATA requires fast library ingest and online providers")
	}
	if c.RealtimeWatch {
		if c.RealtimeWatchDebounce < 100*time.Millisecond || c.RealtimeWatchDebounce > 30*time.Second {
			return fmt.Errorf("GOBY_REALTIME_WATCH_DEBOUNCE must be between 100ms and 30s")
		}
		if c.RealtimeWatchMaxWatches < 1 || c.RealtimeWatchMaxWatches > 65536 {
			return fmt.Errorf("GOBY_REALTIME_WATCH_MAX_WATCHES must be between 1 and 65536")
		}
	}
	if err := c.OnlineProviders.Validate(); err != nil {
		return err
	}
	if err := c.Updates.Validate(); err != nil {
		return err
	}
	if err := validateDynamicSources(c.DynamicSources); err != nil {
		return err
	}
	if err := c.Transcoding.Validate(); err != nil {
		return err
	}
	if err := c.validateTimeshift(); err != nil {
		return err
	}
	return c.validateSubtitleCache()
}

func env(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func canonicalLinuxDirectory(value string) bool {
	return validPathText(value) && path.IsAbs(value) && path.Clean(value) == value && value != "/"
}

func canonicalExecutablePath(value string) bool {
	if !validPathText(value) || path.Clean(value) != value || value == "." || value == ".." || value == "/" {
		return false
	}
	return path.IsAbs(value) || path.Base(value) == value
}

func validPathText(value string) bool {
	return len(value) <= 4096 && utf8.ValidString(value) && strings.TrimSpace(value) != "" &&
		!strings.Contains(value, "\\") && strings.IndexFunc(value, unicode.IsControl) < 0
}

func directoriesOverlap(first, second string) bool {
	return first == second || strings.HasPrefix(first, strings.TrimRight(second, "/")+"/") ||
		strings.HasPrefix(second, strings.TrimRight(first, "/")+"/")
}

// encoding/json replaces unpaired escaped UTF-16 surrogates. Reject them before
// decoding so structured configuration files cannot silently mutate names.
func validJSONUnicode(data []byte) bool {
	for index := 0; index < len(data); index++ {
		if data[index] != '"' {
			continue
		}
		for index++; index < len(data) && data[index] != '"'; index++ {
			if data[index] != '\\' {
				continue
			}
			index++
			if index >= len(data) {
				return false
			}
			if data[index] != 'u' {
				continue
			}
			if index+4 >= len(data) {
				return false
			}
			unit, err := strconv.ParseUint(string(data[index+1:index+5]), 16, 16)
			if err != nil || unit >= 0xdc00 && unit <= 0xdfff {
				return false
			}
			index += 4
			if unit < 0xd800 || unit > 0xdbff {
				continue
			}
			if index+6 >= len(data) || data[index+1] != '\\' || data[index+2] != 'u' {
				return false
			}
			low, err := strconv.ParseUint(string(data[index+3:index+7]), 16, 16)
			if err != nil || low < 0xdc00 || low > 0xdfff {
				return false
			}
			index += 6
		}
	}
	return true
}
