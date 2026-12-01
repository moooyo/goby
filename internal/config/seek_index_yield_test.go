package config

import (
	"strings"
	"testing"
)

func TestSeekIndexYieldPilotConfiguration(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_FAST_LIBRARY_INGEST", "true")
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"", false}, {"false", false}, {"true", true},
	} {
		t.Setenv("GOBY_SEEK_INDEX_YIELD_PILOT", tc.value)
		cfg, err := Load()
		if err != nil || cfg.SeekIndexYieldPilot != tc.want {
			t.Fatalf("yield pilot %q = %t, %v; want %t", tc.value, cfg.SeekIndexYieldPilot, err, tc.want)
		}
	}
	t.Setenv("GOBY_SEEK_INDEX_YIELD_PILOT", "not-a-boolean")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_SEEK_INDEX_YIELD_PILOT") {
		t.Fatalf("invalid pilot option error = %v", err)
	}
}
