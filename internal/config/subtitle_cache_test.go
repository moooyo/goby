package config

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/backupstore"
)

func TestSubtitleCacheConfigLoadAndValidate(t *testing.T) {
	t.Run("unset stays disabled", func(t *testing.T) {
		t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "")
		t.Setenv("GOBY_SUBTITLE_CACHE_MAX_BYTES", "")
		cfg, err := loadSubtitleCache()
		if err != nil {
			t.Fatalf("loadSubtitleCache: %v", err)
		}
		if cfg != (SubtitleCacheConfig{}) {
			t.Fatalf("expected zero config, got %+v", cfg)
		}
	})

	t.Run("dir defaults max bytes and enables preextract", func(t *testing.T) {
		t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "/var/lib/goby/subtitle-cache")
		t.Setenv("GOBY_SUBTITLE_CACHE_MAX_BYTES", "")
		t.Setenv("GOBY_SUBTITLE_PREEXTRACT_ENABLED", "")
		cfg, err := loadSubtitleCache()
		if err != nil {
			t.Fatalf("loadSubtitleCache: %v", err)
		}
		if cfg.Directory != "/var/lib/goby/subtitle-cache" || cfg.MaxBytes != DefaultSubtitleCacheMaxBytes || !cfg.Preextract {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("preextract can be disabled or requires dir", func(t *testing.T) {
		t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "/var/lib/goby/subtitle-cache")
		t.Setenv("GOBY_SUBTITLE_CACHE_MAX_BYTES", "")
		t.Setenv("GOBY_SUBTITLE_PREEXTRACT_ENABLED", "false")
		cfg, err := loadSubtitleCache()
		if err != nil || cfg.Preextract {
			t.Fatalf("expected preextract=false, got cfg=%+v err=%v", cfg, err)
		}
		t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "")
		t.Setenv("GOBY_SUBTITLE_PREEXTRACT_ENABLED", "true")
		if _, err := loadSubtitleCache(); err == nil {
			t.Fatalf("expected error when preextract enabled without cache dir")
		}
	})

	t.Run("invalid paths and bounds rejected", func(t *testing.T) {
		for _, bad := range []string{"relative/path", "/", "/var/lib/../goby", "/var/lib/goby/", "/var/lib/goby\nfoo"} {
			err := (SubtitleCacheConfig{Directory: bad, MaxBytes: DefaultSubtitleCacheMaxBytes}).Validate()
			if err == nil {
				t.Fatalf("expected error for invalid dir %q", bad)
			}
		}
		for _, badBytes := range []int64{-1, MinSubtitleCacheMaxBytes - 1, MaxSubtitleCacheMaxBytes + 1} {
			err := (SubtitleCacheConfig{Directory: "/var/lib/goby/subtitles", MaxBytes: badBytes}).Validate()
			if err == nil {
				t.Fatalf("expected error for invalid max bytes %d", badBytes)
			}
		}
		t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "")
		t.Setenv("GOBY_SUBTITLE_CACHE_MAX_BYTES", "not-a-number")
		if _, err := loadSubtitleCache(); err == nil {
			t.Fatalf("expected parse error for non-integer max bytes")
		}
	})

	t.Run("rejects overlap with peer directories", func(t *testing.T) {
		base := Config{
			Transcoding:   TranscodingConfig{CacheDirectory: "/var/cache/goby/transcodes"},
			Timeshift:     TimeshiftConfig{CacheDirectory: "/var/cache/goby/timeshift"},
			Recovery:      RecoveryConfig{Directory: "/var/lib/goby/recovery", OperationsDirectory: "/var/lib/goby/recovery-operations", Backups: backupstore.Config{Directory: "/var/lib/goby/backups"}},
			SubtitleCache: SubtitleCacheConfig{Directory: "/var/lib/goby/subtitle-cache", MaxBytes: DefaultSubtitleCacheMaxBytes},
		}
		if err := base.validateSubtitleCache(); err != nil {
			t.Fatalf("expected sibling directories to be allowed: %v", err)
		}
		for _, bad := range []string{
			"/var/cache/goby/transcodes",
			"/var/cache/goby/transcodes/sub",
			"/var/lib/goby/recovery",
			"/var/lib/goby",
		} {
			dup := base
			dup.SubtitleCache.Directory = bad
			err := dup.validateSubtitleCache()
			if err == nil || !strings.Contains(err.Error(), "non-overlapping") {
				t.Fatalf("expected overlap rejection for %q, got %v", bad, err)
			}
		}
	})
}
