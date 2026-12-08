package config

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadWorkerSharedSecretOptionalAndValidated(t *testing.T) {
	startupConfigEnvironment(t)
	t.Setenv("GOBY_WORKER_SHARED_SECRET", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("load config without worker shared secret: %v", err)
	}
	if cfg.WorkerSharedSecret != "" {
		t.Fatalf("WorkerSharedSecret = %q, want empty when unset", cfg.WorkerSharedSecret)
	}

	for _, short := range []string{"short", strings.Repeat("a", 31)} {
		t.Run("short_"+strconv.Itoa(len(short)), func(t *testing.T) {
			t.Setenv("GOBY_WORKER_SHARED_SECRET", short)
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), "GOBY_WORKER_SHARED_SECRET") {
				t.Fatalf("short secret (%d bytes) error = %v, want GOBY_WORKER_SHARED_SECRET error", len(short), err)
			}
		})
	}

	for _, valid := range []string{strings.Repeat("k", 32), strings.Repeat("s", 64)} {
		t.Run("valid_"+strconv.Itoa(len(valid)), func(t *testing.T) {
			t.Setenv("GOBY_WORKER_SHARED_SECRET", valid)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("load config with %d-byte secret: %v", len(valid), err)
			}
			if cfg.WorkerSharedSecret != valid {
				t.Fatalf("WorkerSharedSecret mismatch: got len %d, want len %d", len(cfg.WorkerSharedSecret), len(valid))
			}
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("marshal config: %v", err)
			}
			if strings.Contains(string(raw), valid) {
				t.Fatalf("marshaled Config leaked WorkerSharedSecret")
			}
		})
	}
}

func TestValidateWorkerSharedSecretBounds(t *testing.T) {
	base := Config{
		DatabaseURL:    "postgres://goby:fixture@localhost:5432/goby",
		PublicURL:      "http://localhost:8096",
		ServerName:     "Goby",
		StartupTimeout: 5 * time.Minute,
	}

	if err := base.Validate(); err != nil {
		t.Fatalf("Validate with empty WorkerSharedSecret: %v", err)
	}

	short := base
	short.WorkerSharedSecret = strings.Repeat("w", 31)
	if err := short.Validate(); err == nil || !strings.Contains(err.Error(), "GOBY_WORKER_SHARED_SECRET") {
		t.Fatalf("Validate with 31-byte WorkerSharedSecret = %v, want GOBY_WORKER_SHARED_SECRET error", err)
	}

	valid := base
	valid.WorkerSharedSecret = strings.Repeat("w", 32)
	if err := valid.Validate(); err != nil {
		t.Fatalf("Validate with 32-byte WorkerSharedSecret: %v", err)
	}
}
