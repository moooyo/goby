package config

import (
	"log/slog"
	"strings"
	"testing"
)

func TestSubConfigBuildersAndHealthcheckURL(t *testing.T) {
	cfg, err := Load(func(k string) string {
		switch k {
		case "GOBY_DATABASE_URL":
			return "postgres://goby:pass@127.0.0.1:5432/goby"
		case "GOBY_TICKET_SECRET":
			return strings.Repeat("k", MinSecretBytes)
		case "GOBY_MEDIA_ROOT":
			return "/media"
		case "GOBY_S3_ENDPOINT":
			return "https://s3.example.test"
		case "GOBY_S3_PATH_STYLE":
			return "true"
		case "GOBY_TMDB_API_KEY":
			return "tmdb-key"
		case "GOBY_BOOTSTRAP_ADMIN_USER":
			return "admin"
		case "GOBY_WEBAUTHN_RP_ID":
			return "emby.example.test"
		case "GOBY_WEBAUTHN_RP_ORIGINS":
			return "https://emby.example.test, https://alt.example.test"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if err := cfg.ValidateForPG(); err != nil {
		t.Fatalf("ValidateForPG: %v", err)
	}

	stCfg := cfg.StorageRegistryConfig()
	if stCfg.MediaRoot != "/media" || stCfg.S3Defaults.Endpoint != "https://s3.example.test" || !stCfg.S3Defaults.UsePathStyle {
		t.Fatalf("unexpected StorageRegistryConfig: %+v", stCfg)
	}

	metaCfg := cfg.MetadataRegistryConfig()
	if metaCfg.TMDBAPIKey != "tmdb-key" {
		t.Fatalf("unexpected MetadataRegistryConfig: %+v", metaCfg)
	}

	bootCfg := cfg.EnvBootstrapConfig(nil, nil, nil, slog.Default())
	if bootCfg.AdminUser != "admin" || bootCfg.MediaRoot != "/media" {
		t.Fatalf("unexpected EnvBootstrapConfig: %+v", bootCfg)
	}

	if cfg.WebAuthnRPID != "emby.example.test" || len(cfg.WebAuthnRPOrigins) != 2 || cfg.WebAuthnRPOrigins[1] != "https://alt.example.test" {
		t.Fatalf("unexpected WebAuthn config: rpID=%q origins=%v", cfg.WebAuthnRPID, cfg.WebAuthnRPOrigins)
	}

	if got := ResolveHealthcheckURL(func(string) string { return ":9090" }); got != "http://127.0.0.1:9090/healthz" {
		t.Fatalf("ResolveHealthcheckURL(:9090) = %q", got)
	}
}
