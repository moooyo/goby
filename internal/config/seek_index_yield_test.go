package config

import (
	"strings"
	"testing"
)

func TestFastLibraryIngestConfiguration(t *testing.T) {
	startupConfigEnvironment(t)
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", true}, {"true", true}, {"false", false},
	} {
		t.Setenv("GOBY_FAST_LIBRARY_INGEST", tc.value)
		cfg, err := Load()
		if err != nil || cfg.FastLibraryIngest != tc.want || cfg.FastLibraryOnlineMetadata {
			t.Fatalf("fast ingest %q = (%t, online=%t), %v; want (%t, false)", tc.value, cfg.FastLibraryIngest, cfg.FastLibraryOnlineMetadata, err, tc.want)
		}
	}
	t.Setenv("GOBY_FAST_LIBRARY_INGEST", "not-a-boolean")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_FAST_LIBRARY_INGEST") {
		t.Fatalf("invalid fast ingest option error = %v", err)
	}
	t.Setenv("GOBY_FAST_LIBRARY_INGEST", "false")
	t.Setenv("GOBY_FAST_LIBRARY_ONLINE_METADATA", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_FAST_LIBRARY_ONLINE_METADATA") {
		t.Fatalf("online metadata without fast ingest error = %v", err)
	}
}
