package config

import (
	"strings"
	"testing"
)

func TestLoadHostStatusDefaultsToDisabledAndSkipsMediaStorage(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_HOST_STATUS_ENABLED", "")
	t.Setenv("GOBY_HOST_STATUS_MEDIA_STORAGE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load default host status config: %v", err)
	}
	if cfg.HostStatusEnabled {
		t.Fatal("HostStatusEnabled defaulted to true, want false")
	}
	if cfg.HostStatusMediaStorage {
		t.Fatal("HostStatusMediaStorage defaulted to true, want false")
	}
}

func TestLoadHostStatusBooleansAndRejectsInvalidValues(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_HOST_STATUS_ENABLED", "true")
	t.Setenv("GOBY_HOST_STATUS_MEDIA_STORAGE", "false")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("load host status enabled without storage: %v", err)
	}
	if !cfg.HostStatusEnabled || cfg.HostStatusMediaStorage {
		t.Fatalf("HostStatusEnabled=%t HostStatusMediaStorage=%t, want true/false", cfg.HostStatusEnabled, cfg.HostStatusMediaStorage)
	}

	t.Setenv("GOBY_HOST_STATUS_MEDIA_STORAGE", "true")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("load host status enabled with storage: %v", err)
	}
	if !cfg.HostStatusEnabled || !cfg.HostStatusMediaStorage {
		t.Fatalf("HostStatusEnabled=%t HostStatusMediaStorage=%t, want true/true", cfg.HostStatusEnabled, cfg.HostStatusMediaStorage)
	}

	t.Setenv("GOBY_HOST_STATUS_ENABLED", "maybe")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_HOST_STATUS_ENABLED") {
		t.Fatalf("invalid GOBY_HOST_STATUS_ENABLED error = %v, want named error", err)
	}

	t.Setenv("GOBY_HOST_STATUS_ENABLED", "true")
	t.Setenv("GOBY_HOST_STATUS_MEDIA_STORAGE", "maybe")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_HOST_STATUS_MEDIA_STORAGE") {
		t.Fatalf("invalid GOBY_HOST_STATUS_MEDIA_STORAGE error = %v, want named error", err)
	}
}
