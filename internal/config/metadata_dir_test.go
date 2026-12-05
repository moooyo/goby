package config

import (
	"testing"

	"github.com/moooyo/goby/internal/backupstore"
)

func TestLoadIgnoresMetadataDirEnvironmentVariable(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_METADATA_DIR", "not-a-valid-path")
	if _, err := Load(); err != nil {
		t.Fatalf("Load() should ignore GOBY_METADATA_DIR (settings-only), got error: %v", err)
	}
}

func TestValidateMetadataDirAndExclusions(t *testing.T) {
	cfg := Config{
		MediaRoots:       []string{"/mnt/nas/movies"},
		Transcoding:      TranscodingConfig{CacheDirectory: "/var/cache/goby/transcode"},
		Timeshift:        TimeshiftConfig{CacheDirectory: "/var/cache/goby/timeshift"},
		SubtitleCache:    SubtitleCacheConfig{Directory: "/var/cache/goby/subtitles"},
		MediaAnalysis:    MediaAnalysisConfig{CacheDirectory: "/var/lib/goby/analysis"},
		MediaOperations:  MediaOperationsConfig{ScratchDirectory: "/var/lib/goby/operations"},
		MediaDiagnostics: MediaDiagnosticsConfig{ScratchDirectory: "/var/lib/goby/diagnostics"},
		ScanEvidence:     ScanEvidenceConfig{Directory: "/var/lib/goby/scan-evidence"},
		WebDirectory:     "/srv/goby/web",
		Recovery: RecoveryConfig{
			Directory:           "/var/lib/goby/recovery",
			OperationsDirectory: "/var/lib/goby/recovery-ops",
			Backups:             backupstore.Config{Directory: "/var/lib/goby/backups"},
		},
	}
	exclusions := cfg.MetadataDirExclusions()
	for _, invalid := range []string{
		"/", "relative/path", "/var/lib/../metadata", "/var/lib/metadata/", "/var/lib/metadata ",
		"/var/lib\\metadata", "/var/lib\nmetadata",
		"/mnt/nas/movies", "/mnt/nas/movies/sub", "/mnt/nas",
		"/var/cache/goby/transcode", "/var/cache/goby/transcode/sub",
		"/var/cache/goby/timeshift", "/var/cache/goby/subtitles",
		"/var/lib/goby/analysis", "/var/lib/goby/operations",
		"/var/lib/goby/diagnostics", "/var/lib/goby/scan-evidence",
		"/var/lib/goby/recovery", "/var/lib/goby/recovery-ops", "/var/lib/goby/backups",
		"/srv/goby/web",
	} {
		if err := ValidateMetadataDir(invalid, exclusions); err == nil {
			t.Fatalf("ValidateMetadataDir(%q) = nil, want rejection", invalid)
		}
	}
	for _, valid := range []string{"", "/var/lib/goby/metadata", "/mnt/ssd/goby-meta"} {
		if err := ValidateMetadataDir(valid, exclusions); err != nil {
			t.Fatalf("ValidateMetadataDir(%q) = %v, want nil", valid, err)
		}
	}
}
