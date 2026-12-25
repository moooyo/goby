package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestLoadConfigTranscodeGridMS(t *testing.T) {
	t.Run("default_4000ms", func(t *testing.T) {
		cfg, err := LoadConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("LoadConfig default: %v", err)
		}
		if cfg.TranscodeGridMS != 4000 {
			t.Fatalf("expected default TranscodeGridMS=4000, got %d", cfg.TranscodeGridMS)
		}
	})

	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{raw: "1000", want: 1000},
		{raw: "2000", want: 2000},
		{raw: "4000", want: 4000},
		{raw: "10000", want: 10000},
	} {
		t.Run("valid_"+tc.raw, func(t *testing.T) {
			cfg, err := LoadConfig(func(k string) string {
				if k == "GOBY_TRANSCODE_GRID_MS" {
					return tc.raw
				}
				return ""
			})
			if err != nil {
				t.Fatalf("LoadConfig(%s): %v", tc.raw, err)
			}
			if cfg.TranscodeGridMS != tc.want {
				t.Fatalf("expected TranscodeGridMS=%d, got %d", tc.want, cfg.TranscodeGridMS)
			}
		})
	}

	for _, raw := range []string{"0", "-1000", "999", "10001", "not-a-number"} {
		t.Run("invalid_"+raw, func(t *testing.T) {
			if _, err := LoadConfig(func(k string) string {
				if k == "GOBY_TRANSCODE_GRID_MS" {
					return raw
				}
				return ""
			}); err == nil {
				t.Fatalf("expected error for GOBY_TRANSCODE_GRID_MS=%q, got nil", raw)
			}
		})
	}
}

func TestLoadConfigMaxPoolSlots(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_MAX_POOL_SLOTS" {
			return "24"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig(GOBY_MAX_POOL_SLOTS=24): %v", err)
	}
	if cfg.MaxPoolSlots != 24 {
		t.Fatalf("MaxPoolSlots = %d, want 24", cfg.MaxPoolSlots)
	}
	for _, raw := range []string{"0", "-4", "4097", "abc"} {
		if _, err := LoadConfig(func(k string) string {
			if k == "GOBY_MAX_POOL_SLOTS" {
				return raw
			}
			return ""
		}); err == nil {
			t.Fatalf("expected error for GOBY_MAX_POOL_SLOTS=%q, got nil", raw)
		}
	}
}

func TestLoadConfigQueueTimeout(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_QUEUE_TIMEOUT" {
			return "12s"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig(GOBY_QUEUE_TIMEOUT=12s): %v", err)
	}
	if cfg.QueueTimeout != 12*time.Second {
		t.Fatalf("QueueTimeout = %v, want 12s", cfg.QueueTimeout)
	}
	for _, raw := range []string{"0s", "-2s", "61s", "not-a-duration"} {
		if _, err := LoadConfig(func(k string) string {
			if k == "GOBY_QUEUE_TIMEOUT" {
				return raw
			}
			return ""
		}); err == nil {
			t.Fatalf("expected error for GOBY_QUEUE_TIMEOUT=%q, got nil", raw)
		}
	}
}

func TestLoadConfigVideoToolbox(t *testing.T) {
	explicitCfg, err := LoadConfig(func(k string) string {
		if k == "GOBY_HW_BACKEND" {
			return hwspec.BackendVideoToolbox
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig videotoolbox: %v", err)
	}
	if explicitCfg.HWBackend != hwspec.BackendVideoToolbox {
		t.Fatalf("HWBackend = %q, want %q", explicitCfg.HWBackend, hwspec.BackendVideoToolbox)
	}
}

func TestConfigWithDefaultsAndValidateTranscodeGridMS(t *testing.T) {
	cfg := (Config{NodeID: "n1"}).WithDefaults()
	if cfg.TranscodeGridMS != defaultTranscodeGridMS {
		t.Fatalf("withDefaults() TranscodeGridMS=%d, want %d", cfg.TranscodeGridMS, defaultTranscodeGridMS)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() after withDefaults(): %v", err)
	}

	low := cfg
	low.TranscodeGridMS = 500
	if err := low.Validate(); err == nil {
		t.Fatal("expected Validate() error for TranscodeGridMS=500")
	}

	high := cfg
	high.TranscodeGridMS = 12000
	if err := high.Validate(); err == nil {
		t.Fatal("expected Validate() error for TranscodeGridMS=12000")
	}
}

type staticGridAssetResolver struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

func (r staticGridAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.meta.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.meta, r.backend, nil
}

func TestNewNodeWiresTranscodeGridDurationMS(t *testing.T) {
	cases := []struct {
		name          string
		gridMS        int64
		wantTargetDur string
		wantExtInf    string
		wantSegCount  int
	}{
		{
			name:          "default_4s_grid",
			gridMS:        0, // defaults to 4000ms
			wantTargetDur: "#EXT-X-TARGETDURATION:4",
			wantExtInf:    "#EXTINF:4.000,",
			wantSegCount:  3, // 4s + 4s + 2s = 3 segments
		},
		{
			name:          "override_2s_grid",
			gridMS:        2000,
			wantTargetDur: "#EXT-X-TARGETDURATION:2",
			wantExtInf:    "#EXTINF:2.000,",
			wantSegCount:  5, // 10,000ms / 2,000ms = 5 segments
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backend, err := storage.NewPOSIXBackend(t.TempDir())
			if err != nil {
				t.Fatalf("NewPOSIXBackend: %v", err)
			}
			defer func() { _ = backend.Close() }()

			resolver := staticGridAssetResolver{
				backend: backend,
				meta: mediaplane.AssetMeta{
					AssetID:       77,
					LibraryID:     1,
					RelPath:       "clip.avi", // non-CMAF-indexable -> deterministic fixed grid
					Container:     "avi",
					DurationMS:    10_000,
					MediaRevision: 1,
					Video: &mediaplane.VideoTrackMeta{
						Index:  0,
						Codec:  "h264",
						Width:  1920,
						Height: 1080,
					},
					AudioTracks: []mediaplane.TrackMeta{
						{Index: 1, Codec: "aac", Channels: 2, IsDefault: true},
					},
				},
			}

			node, err := NewNode(Config{
				NodeID:          "node-grid-" + tc.name,
				TicketSecret:    strings.Repeat("g", 32),
				TranscodeGridMS: tc.gridMS,
			}, Dependencies{
				AssetResolver: resolver,
			})
			if err != nil {
				t.Fatalf("NewNode: %v", err)
			}
			defer func() { _ = node.Close(context.Background()) }()

			tok, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
				UserID:         1,
				SessionID:      10,
				AssetID:        77,
				MediaRevision:  1,
				PolicyVersion:  1,
				AllowTranscode: true,
			}, 5*time.Minute)
			if err != nil {
				t.Fatalf("MintAssetTicket: %v", err)
			}

			srv := httptest.NewServer(node.Handler())
			defer srv.Close()

			resp, err := http.Get(srv.URL + "/media/v1/assets/77/transcode/1080p-h264/main.m3u8?ticket=" + tok)
			if err != nil {
				t.Fatalf("GET main.m3u8: %v", err)
			}
			bodyBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET main.m3u8 status=%d body=%s", resp.StatusCode, string(bodyBytes))
			}

			playlist := string(bodyBytes)
			if !strings.Contains(playlist, tc.wantTargetDur) {
				t.Fatalf("expected %q in playlist:\n%s", tc.wantTargetDur, playlist)
			}
			if !strings.Contains(playlist, tc.wantExtInf) {
				t.Fatalf("expected %q in playlist:\n%s", tc.wantExtInf, playlist)
			}
			if got := strings.Count(playlist, "#EXTINF:"); got != tc.wantSegCount {
				t.Fatalf("expected %d segments, got %d:\n%s", tc.wantSegCount, got, playlist)
			}
		})
	}
}

func TestLoadConfigPGPoolsAndSimpleProtocol(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg, err := LoadConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("LoadConfig default: %v", err)
		}
		if cfg.PGForegroundConns != pg.DefaultForegroundConns {
			t.Fatalf("PGForegroundConns = %d, want %d", cfg.PGForegroundConns, pg.DefaultForegroundConns)
		}
		if cfg.PGBackgroundConns != pg.DefaultBackgroundConns {
			t.Fatalf("PGBackgroundConns = %d, want %d", cfg.PGBackgroundConns, pg.DefaultBackgroundConns)
		}
		if cfg.PGSimpleProtocol {
			t.Fatal("expected PGSimpleProtocol default false")
		}
		pgCfg := cfg.PGConfig()
		if pgCfg.ForegroundConns != pg.DefaultForegroundConns || pgCfg.BackgroundConns != pg.DefaultBackgroundConns || pgCfg.SimpleProtocol {
			t.Fatalf("unexpected default pgConfig: %+v", pgCfg)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		env := map[string]string{
			"GOBY_DATABASE_URL":       "postgres://goby:pass@127.0.0.1:6432/goby",
			"GOBY_PG_FG_CONNS":        "48",
			"GOBY_PG_BG_CONNS":        "16",
			"GOBY_PG_SIMPLE_PROTOCOL": "true",
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig overrides: %v", err)
		}
		if cfg.PGForegroundConns != 48 || cfg.PGBackgroundConns != 16 || !cfg.PGSimpleProtocol {
			t.Fatalf("unexpected PG config: %+v", cfg)
		}
		pgCfg := cfg.PGConfig()
		if pgCfg.DatabaseURL != env["GOBY_DATABASE_URL"] ||
			pgCfg.ForegroundConns != 48 ||
			pgCfg.BackgroundConns != 16 ||
			!pgCfg.SimpleProtocol {
			t.Fatalf("unexpected pgConfig(): %+v", pgCfg)
		}
	})

	for _, tc := range []struct {
		key string
		val string
	}{
		{"GOBY_PG_FG_CONNS", "0"},
		{"GOBY_PG_FG_CONNS", "-4"},
		{"GOBY_PG_FG_CONNS", "abc"},
		{"GOBY_PG_BG_CONNS", "0"},
		{"GOBY_PG_BG_CONNS", "-1"},
		{"GOBY_PG_BG_CONNS", "xyz"},
		{"GOBY_PG_SIMPLE_PROTOCOL", "maybe"},
	} {
		t.Run("invalid_"+tc.key+"_"+tc.val, func(t *testing.T) {
			if _, err := LoadConfig(func(k string) string {
				if k == tc.key {
					return tc.val
				}
				return ""
			}); err == nil {
				t.Fatalf("expected error for %s=%q", tc.key, tc.val)
			}
		})
	}
}

func TestLoadConfigLogLevelAndMetricsToken(t *testing.T) {
	cfg, err := LoadConfig(func(string) string { return "" })
	if err != nil {
		t.Fatalf("LoadConfig default: %v", err)
	}
	if cfg.LogLevel != "info" || cfg.MetricsToken != "" {
		t.Fatalf("unexpected defaults: log_level=%q metrics_token=%q", cfg.LogLevel, cfg.MetricsToken)
	}

	for _, tc := range []struct {
		raw   string
		level slog.Level
	}{
		{"DEBUG", slog.LevelDebug},
		{"info", slog.LevelInfo},
		{"Warn", slog.LevelWarn},
		{"ERROR", slog.LevelError},
	} {
		cfg, err := LoadConfig(func(k string) string {
			switch k {
			case "GOBY_LOG_LEVEL":
				return tc.raw
			case "GOBY_METRICS_TOKEN":
				return "scrape-tok-123"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("LoadConfig(%s): %v", tc.raw, err)
		}
		if parseSlogLevel(cfg.LogLevel) != tc.level {
			t.Fatalf("parseSlogLevel(%q) = %v, want %v", cfg.LogLevel, parseSlogLevel(cfg.LogLevel), tc.level)
		}
		if cfg.MetricsToken != "scrape-tok-123" {
			t.Fatalf("MetricsToken = %q, want scrape-tok-123", cfg.MetricsToken)
		}
	}

	if _, err := LoadConfig(func(k string) string {
		if k == "GOBY_LOG_LEVEL" {
			return "trace"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for invalid GOBY_LOG_LEVEL")
	}

	badTokenCfg := cfg
	badTokenCfg.MetricsToken = "bad\ntoken"
	if err := badTokenCfg.Validate(); err == nil {
		t.Fatal("expected error for control characters in MetricsToken")
	}
}

func TestLoadConfigMediaWorkerBin(t *testing.T) {
	env := map[string]string{
		"GOBY_MEDIA_WORKER_BIN": "/usr/local/bin/goby-media-worker",
		"GOBY_VIDEO_WORKER_BIN": "/usr/local/bin/goby-video-worker",
		"GOBY_CPU_WORKER_BIN":   "/usr/local/bin/goby-cpu-worker",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig media worker bins: %v", err)
	}
	if cfg.HelperBin != env["GOBY_MEDIA_WORKER_BIN"] ||
		cfg.VideoWorkerBin != env["GOBY_VIDEO_WORKER_BIN"] ||
		cfg.CPUWorkerBin != env["GOBY_CPU_WORKER_BIN"] {
		t.Fatalf("unexpected helper bins: helper=%q video=%q cpu=%q", cfg.HelperBin, cfg.VideoWorkerBin, cfg.CPUWorkerBin)
	}

	for _, tc := range []struct {
		env string
		val string
	}{
		{"GOBY_MEDIA_WORKER_BIN", "/tmp/bad\nworker"},
		{"GOBY_VIDEO_WORKER_BIN", "/tmp/bad\rvideo"},
		{"GOBY_CPU_WORKER_BIN", "/tmp/bad\x00cpu"},
	} {
		if _, err := LoadConfig(func(k string) string {
			if k == tc.env {
				return tc.val
			}
			return ""
		}); err == nil {
			t.Fatalf("expected error for control chars in %s", tc.env)
		}
	}

	// Explicit helper path must not be clobbered by ambient worker env vars.
	t.Setenv("GOBY_MEDIA_WORKER_BIN", "")
	t.Setenv("GOBY_VIDEO_WORKER_BIN", "/env/goby-video-worker")
	t.Setenv("GOBY_CPU_WORKER_BIN", "/env/goby-cpu-worker")
	customBin := filepath.Join(t.TempDir(), "mock-helper")
	if v, c := compute.ResolveWorkerBins(customBin); v != customBin || c != customBin {
		t.Fatalf("ResolveWorkerBins(%q) = (%q, %q), want explicit (%q, %q)", customBin, v, c, customBin, customBin)
	}
	// Explicit video/cpu overrides take precedence over both configuredBin and env.
	if v, c := compute.ResolveWorkerBinsWithOverrides(customBin, "/cfg/video", "/cfg/cpu"); v != "/cfg/video" || c != "/cfg/cpu" {
		t.Fatalf("ResolveWorkerBinsWithOverrides = (%q, %q), want (/cfg/video, /cfg/cpu)", v, c)
	}
	// Empty explicit config falls back cleanly to ambient env vars.
	if v, c := compute.ResolveWorkerBins(""); v != "/env/goby-video-worker" || c != "/env/goby-cpu-worker" {
		t.Fatalf("ResolveWorkerBins(\"\") = (%q, %q), want env fallbacks", v, c)
	}
}

func TestConfigAndNodeWireMetadataProvidersEndToEnd(t *testing.T) {
	// 1. Reject invalid GOBY_METADATA_PROVIDERS in LoadConfig/Validate
	if _, err := LoadConfig(func(k string) string {
		if k == "GOBY_METADATA_PROVIDERS" {
			return "bad=file:///etc/passwd"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for invalid GOBY_METADATA_PROVIDERS scheme")
	}

	// 2. Spin up mock out-of-process HTTP provider and wire through Node
	const provToken = "ext-prov-secret-7"
	provSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+provToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []metadata.ProviderCandidate{
					{ExternalID: "db-123", Title: "Arrival", Year: 2016, Kind: "movie", Confidence: 0.95},
				},
			})
		case "/v1/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"format":       "goby.meta.v1",
				"version":      1,
				"kind":         "movie",
				"title":        "Arrival",
				"overview":     "Linguist communicates with extraterrestrials.",
				"release_year": 2016,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer provSrv.Close()

	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "GOBY_TICKET_SECRET":
			return strings.Repeat("m", 32)
		case "GOBY_METADATA_PROVIDERS":
			return "douban=" + provSrv.URL + "|" + provToken
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig valid providers: %v", err)
	}

	pool := pgtest.Open(t)
	pgtest.SeedItem(t, pool, 101, 1, "movie", "Original")
	metaRepo := metadata.NewPGRepository(pool)
	ctx := context.Background()
	node, err := NewNode(cfg, Dependencies{
		IdentityRepo: identity.NewPGRepository(pool),
		MetadataRepo: metaRepo,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	if _, err := node.Metadata().UpdateManual(ctx, 101, (metadata.StoredMetadata{}).Canonical, []string{"title"}); err != nil {
		t.Fatalf("seed item 101: %v", err)
	}

	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin", Password: "admin-password", Role: identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	adminTok, _, err := node.Identity().Authenticate(ctx, "admin", "admin-password", "Admin", "adm-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	doReq := func(method, path, body string) *httptest.ResponseRecorder {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		node.Handler().ServeHTTP(rec, req)
		return rec
	}

	// Providers list contains "douban"
	rec := doReq(http.MethodGet, "/admin/v1/metadata/providers", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"douban"`) {
		t.Fatalf("GET providers status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Search returns candidate from mock HTTP provider
	rec = doReq(http.MethodGet, "/admin/v1/metadata/search?q=Arrival&provider=douban", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"db-123"`) {
		t.Fatalf("GET search status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Scrape re-identifies item 101 with unlock_all=true
	rec = doReq(http.MethodPost, "/admin/v1/items/101/metadata/scrape", `{"provider":"douban","external_id":"db-123","unlock_all":true}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"Arrival"`) {
		t.Fatalf("POST scrape status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAutoSecretsAndUIConfig(t *testing.T) {
	t.Run("default_auto_secrets_false_rejects_missing_secrets", func(t *testing.T) {
		env := map[string]string{
			"GOBY_DATABASE_URL": "postgres://goby:pass@127.0.0.1:5432/goby?sslmode=disable",
			"GOBY_BLOB_DIR":     t.TempDir(),
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.AutoSecrets {
			t.Fatal("expected AutoSecrets default false")
		}
		if cfg.TicketSecret != "" {
			t.Fatalf("expected empty ticket secret when AutoSecrets=false, got ticket=%q", cfg.TicketSecret)
		}
		if err := cfg.ValidateForPG(); err == nil {
			t.Fatal("expected ValidateForPG to reject missing ticket secret when AutoSecrets=false")
		}
	})

	t.Run("auto_secrets_survives_cache_replacement", func(t *testing.T) {
		root := t.TempDir()
		wantSecretsPath := filepath.Join(root, "state", ".goby-secrets.json")
		env := map[string]string{
			"GOBY_DATABASE_URL": "postgres://goby:pass@127.0.0.1:5432/goby?sslmode=disable",
			"GOBY_BLOB_DIR":     filepath.Join(root, "cache"),
			"GOBY_AUTO_SECRETS": "true",
			"GOBY_SECRETS_FILE": wantSecretsPath,
		}

		cfg1, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("first boot LoadConfig: %v", err)
		}
		if !cfg1.AutoSecrets {
			t.Fatal("expected AutoSecrets=true")
		}
		if cfg1.SecretsFile != wantSecretsPath {
			t.Fatalf("SecretsFile = %q, want %q", cfg1.SecretsFile, wantSecretsPath)
		}
		if len(cfg1.TicketSecret) < minSecretBytes {
			t.Fatalf("generated secret too short: ticket=%d", len(cfg1.TicketSecret))
		}
		if err := cfg1.ValidateForPG(); err != nil {
			t.Fatalf("ValidateForPG with auto-secrets: %v", err)
		}

		info, err := os.Stat(wantSecretsPath)
		if err != nil {
			t.Fatalf("stat secrets file: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("secrets file mode = %04o, want 0600", perm)
		}

		// Start with an entirely different cache root, but keep the private state.
		env["GOBY_BLOB_DIR"] = filepath.Join(root, "empty-cache")
		cfg2, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("second boot LoadConfig: %v", err)
		}
		if cfg2.TicketSecret != cfg1.TicketSecret {
			t.Fatal("secret changed after cache replacement")
		}
	})

	t.Run("auto_secrets_explicit_file_and_explicit_secret_override", func(t *testing.T) {
		secretsPath := filepath.Join(t.TempDir(), "nested", "secrets.json")
		explicitTicket := strings.Repeat("k", 32)
		env := map[string]string{
			"GOBY_AUTO_SECRETS":  "true",
			"GOBY_SECRETS_FILE":  secretsPath,
			"GOBY_TICKET_SECRET": explicitTicket,
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig explicit secrets file: %v", err)
		}
		if cfg.TicketSecret != explicitTicket {
			t.Fatalf("explicit TicketSecret was overwritten: got %q", cfg.TicketSecret)
		}
	})

	t.Run("auto_secrets_does_not_fall_back_to_blob_dir", func(t *testing.T) {
		env := map[string]string{
			"GOBY_AUTO_SECRETS": "true",
			"GOBY_BLOB_DIR":     t.TempDir(),
		}
		if _, err := LoadConfig(func(k string) string { return env[k] }); err == nil || !strings.Contains(err.Error(), "GOBY_SECRETS_FILE") {
			t.Fatalf("expected a persistent secrets path error, got %v", err)
		}
	})

	t.Run("serve_ui_and_ui_dir_parsing", func(t *testing.T) {
		defCfg, err := LoadConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("LoadConfig default: %v", err)
		}
		if !defCfg.ServeUI || defCfg.UIDir != "" {
			t.Fatalf("unexpected UI defaults: ServeUI=%v UIDir=%q", defCfg.ServeUI, defCfg.UIDir)
		}

		customCfg, err := LoadConfig(func(k string) string {
			switch k {
			case "GOBY_SERVE_UI":
				return "false"
			case "GOBY_UI_DIR":
				return "/opt/goby/ui"
			default:
				return ""
			}
		})
		if err != nil {
			t.Fatalf("LoadConfig UI overrides: %v", err)
		}
		if customCfg.ServeUI || customCfg.UIDir != "/opt/goby/ui" {
			t.Fatalf("unexpected UI overrides: ServeUI=%v UIDir=%q", customCfg.ServeUI, customCfg.UIDir)
		}

		for _, tc := range []struct {
			key string
			val string
		}{
			{"GOBY_SERVE_UI", "not-a-bool"},
			{"GOBY_AUTO_SECRETS", "not-a-bool"},
			{"GOBY_UI_DIR", "/bad\npath"},
			{"GOBY_SECRETS_FILE", "/bad\x00file"},
		} {
			if _, err := LoadConfig(func(k string) string {
				if k == tc.key {
					return tc.val
				}
				return ""
			}); err == nil {
				t.Fatalf("expected error for %s=%q", tc.key, tc.val)
			}
		}
	})
}
