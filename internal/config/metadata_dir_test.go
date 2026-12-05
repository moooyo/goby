package config

import (
	"strings"
	"testing"
)

func TestLoadMetadataDirDefaultsEmptyAndAcceptsCanonicalDirectory(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_METADATA_DIR", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load default metadata dir: %v", err)
	}
	if cfg.MetadataDir != "" {
		t.Fatalf("MetadataDir = %q, want empty", cfg.MetadataDir)
	}

	t.Setenv("GOBY_METADATA_DIR", "/var/lib/goby/metadata")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("load canonical metadata dir: %v", err)
	}
	if cfg.MetadataDir != "/var/lib/goby/metadata" {
		t.Fatalf("MetadataDir = %q, want /var/lib/goby/metadata", cfg.MetadataDir)
	}
}

func TestLoadMetadataDirRejectsInvalidAndOverlappingPaths(t *testing.T) {
	startupConfigEnvironment(t)
	for _, invalid := range []string{"/", "relative/path", "/var/lib/../metadata", "/var/lib/metadata/"} {
		t.Run("invalid:"+invalid, func(t *testing.T) {
			t.Setenv("GOBY_METADATA_DIR", invalid)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_METADATA_DIR") {
				t.Fatalf("invalid metadata dir %q error = %v, want named error", invalid, err)
			}
		})
	}

	t.Setenv("GOBY_MEDIA_ROOTS", "/mnt/nas/media")
	for _, overlap := range []string{"/mnt/nas/media", "/mnt/nas/media/meta", "/mnt/nas"} {
		t.Run("media-overlap:"+overlap, func(t *testing.T) {
			t.Setenv("GOBY_METADATA_DIR", overlap)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_MEDIA_ROOTS") {
				t.Fatalf("overlapping metadata dir %q error = %v, want media root overlap error", overlap, err)
			}
		})
	}

	t.Setenv("GOBY_MEDIA_ROOTS", "/mnt/nas/media")
	t.Setenv("GOBY_SUBTITLE_CACHE_DIR", "/var/lib/goby/subtitles")
	t.Setenv("GOBY_METADATA_DIR", "/var/lib/goby/subtitles/meta")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_SUBTITLE_CACHE_DIR") {
		t.Fatalf("overlapping subtitle cache dir error = %v, want overlap error", err)
	}
}
