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
			return "Example.Test"
		case "GOBY_WEBAUTHN_RP_ORIGINS":
			return "https://Emby.Example.Test:443, https://alt.example.test"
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

	if cfg.WebAuthnRPID != "example.test" || len(cfg.WebAuthnRPOrigins) != 2 || cfg.WebAuthnRPOrigins[0] != "https://emby.example.test" || cfg.WebAuthnRPOrigins[1] != "https://alt.example.test" {
		t.Fatalf("unexpected WebAuthn config: rpID=%q origins=%v", cfg.WebAuthnRPID, cfg.WebAuthnRPOrigins)
	}

	if got := ResolveHealthcheckURL(func(string) string { return ":9090" }); got != "http://127.0.0.1:9090/healthz" {
		t.Fatalf("ResolveHealthcheckURL(:9090) = %q", got)
	}

	// Invalid WebAuthn RP ID / Origins must fail fast at startup validation.
	badRP := cfg
	badRP.WebAuthnRPID = "https://emby.example.test"
	if err := badRP.Validate(); err == nil {
		t.Fatal("expected Validate() to reject scheme in GOBY_WEBAUTHN_RP_ID")
	}
	badRPIP := cfg
	badRPIP.WebAuthnRPID = "127.0.0.1"
	if err := badRPIP.Validate(); err == nil {
		t.Fatal("expected Validate() to reject IP literal in GOBY_WEBAUTHN_RP_ID")
	}
	badOrigin := cfg
	badOrigin.WebAuthnRPOrigins = []string{"emby.example.test"}
	if err := badOrigin.Validate(); err == nil {
		t.Fatal("expected Validate() to reject schemeless GOBY_WEBAUTHN_RP_ORIGINS")
	}
	badOriginPath := cfg
	badOriginPath.WebAuthnRPOrigins = []string{"https://emby.example.test/path"}
	if err := badOriginPath.Validate(); err == nil {
		t.Fatal("expected Validate() to reject path in GOBY_WEBAUTHN_RP_ORIGINS")
	}
	for _, invalid := range []string{
		"https://:443",
		"https://emby.example.test:",
		"https://emby.example.test?",
		"https://emby.example.test#",
		"https://127.0.0.1:8443",
		"https://emby.example.test:0443",
		"https://emby.example.test:0",
		"https://emby.example.test:99999",
		"https://[emby.example.test]",
		"https://emby%2eexample.test",
		"https://emby.example.test\r\n",
		"http://emby.example.test",
	} {
		bad := cfg
		bad.WebAuthnRPOrigins = []string{invalid}
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected Validate() to reject malformed GOBY_WEBAUTHN_RP_ORIGINS %q", invalid)
		}
	}
	localHTTP := cfg
	localHTTP.WebAuthnRPID = "localhost"
	localHTTP.WebAuthnRPOrigins = []string{"http://localhost:5173", "http://dev.localhost:8096"}
	if err := localHTTP.Validate(); err != nil {
		t.Fatalf("expected Validate() to accept localhost http origins, got %v", err)
	}
	if _, err := Load(func(k string) string {
		switch k {
		case "GOBY_DATABASE_URL":
			return "postgres://goby:pass@127.0.0.1:5432/goby"
		case "GOBY_TICKET_SECRET":
			return strings.Repeat("k", MinSecretBytes)
		case "GOBY_WEBAUTHN_RP_ORIGINS":
			return ",,,"
		default:
			return ""
		}
	}); err == nil {
		t.Fatal("expected Load() to reject comma-only GOBY_WEBAUTHN_RP_ORIGINS")
	}
	for _, badRPIDEnv := range []string{"example.test\r\n", "example.test\x0b", "\texample.test", "\u00a0example.test"} {
		if _, err := Load(func(k string) string {
			switch k {
			case "GOBY_DATABASE_URL":
				return "postgres://goby:pass@127.0.0.1:5432/goby"
			case "GOBY_TICKET_SECRET":
				return strings.Repeat("k", MinSecretBytes)
			case "GOBY_WEBAUTHN_RP_ID":
				return badRPIDEnv
			default:
				return ""
			}
		}); err == nil {
			t.Fatalf("expected Load() to reject control characters in GOBY_WEBAUTHN_RP_ID %q", badRPIDEnv)
		}
	}
	mismatch := cfg
	mismatch.WebAuthnRPID = "example.test"
	mismatch.WebAuthnRPOrigins = []string{"https://typo.other.net"}
	if err := mismatch.Validate(); err == nil {
		t.Fatal("expected Validate() to reject GOBY_WEBAUTHN_RP_ORIGINS outside GOBY_WEBAUTHN_RP_ID")
	}
	multiHostNoRP := cfg
	multiHostNoRP.WebAuthnRPID = ""
	multiHostNoRP.WebAuthnRPOrigins = []string{"https://a.example.test", "https://b.other.net"}
	if err := multiHostNoRP.Validate(); err == nil {
		t.Fatal("expected Validate() to reject multi-host GOBY_WEBAUTHN_RP_ORIGINS when GOBY_WEBAUTHN_RP_ID is unset")
	}
	subdomainOK := cfg
	subdomainOK.WebAuthnRPID = "example.test"
	subdomainOK.WebAuthnRPOrigins = []string{"https://emby.example.test:8443"}
	if err := subdomainOK.Validate(); err != nil {
		t.Fatalf("expected Validate() to accept subdomain origin matching RP ID, got %v", err)
	}
}
