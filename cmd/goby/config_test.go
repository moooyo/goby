package main

import (
	"bytes"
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

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/kernel/workerwire"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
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
			return ffmpeg.BackendVideoToolbox
		}
		return ""
	})
	if err != nil {
		t.Fatalf("LoadConfig videotoolbox: %v", err)
	}
	if explicitCfg.HWBackend != ffmpeg.BackendVideoToolbox {
		t.Fatalf("HWBackend = %q, want %q", explicitCfg.HWBackend, ffmpeg.BackendVideoToolbox)
	}
}

func TestConfigWithDefaultsAndValidateTranscodeGridMS(t *testing.T) {
	cfg := (Config{NodeID: "n1"}).withDefaults()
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

func TestLoadConfigMultiEpochKeysHWAndS3SessionToken(t *testing.T) {
	sec1 := strings.Repeat("a", 32)
	sec2 := strings.Repeat("b", 32)
	wsec1 := strings.Repeat("w", 32)
	wsec2 := strings.Repeat("x", 32)

	env := map[string]string{
		"GOBY_DATABASE_URL":        "postgres://goby:pass@127.0.0.1:5432/goby?sslmode=disable",
		"GOBY_TICKET_KEYS":         "2:" + sec2 + ",1:" + sec1,
		"GOBY_WORKER_SHARED_KEYS":  "2:" + wsec2 + ",1:" + wsec1,
		"GOBY_HW_BACKEND":          "VAAPI",
		"GOBY_HW_DEVICE":           "/dev/dri/renderD128",
		"GOBY_S3_SESSION_TOKEN":    "sts-token-123",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.TicketKeys != env["GOBY_TICKET_KEYS"] ||
		cfg.WorkerSharedKeys != env["GOBY_WORKER_SHARED_KEYS"] ||
		cfg.HWBackend != ffmpeg.BackendVAAPI ||
		cfg.HWDevice != "/dev/dri/renderD128" ||
		cfg.S3SessionToken != "sts-token-123" {
		t.Fatalf("unexpected loaded config: %+v", cfg)
	}
	// ValidateForPG must accept TicketKeys even when legacy TicketSecret is empty.
	if err := cfg.ValidateForPG(); err != nil {
		t.Fatalf("ValidateForPG with TicketKeys: %v", err)
	}

	// Unsupported HW backend fails validation.
	if _, err := LoadConfig(func(k string) string {
		if k == "GOBY_HW_BACKEND" {
			return "metal-invalid"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for unsupported GOBY_HW_BACKEND")
	}

	// Invalid TicketKeys fails validation.
	if _, err := LoadConfig(func(k string) string {
		if k == "GOBY_TICKET_KEYS" {
			return "1:too-short"
		}
		return ""
	}); err == nil {
		t.Fatal("expected error for weak GOBY_TICKET_KEYS")
	}
}

func TestNodeZeroDowntimeKeyRotationAndLocalHardware(t *testing.T) {
	tSec1 := strings.Repeat("t", 32)
	tSec2 := strings.Repeat("u", 32)
	wSec1 := strings.Repeat("w", 32)
	wSec2 := strings.Repeat("z", 32)

	hwMatrix := ffmpeg.HardwareMatrix{
		Backend:    ffmpeg.BackendVAAPI,
		DevicePath: "/dev/dri/renderD128",
		Vendor:     ffmpeg.VendorAMD,
		Encode:     []ffmpeg.CodecCap{{Codec: "h264", MaxBitDepth: 8}},
		Decode:     []ffmpeg.CodecCap{{Codec: "av1", MaxBitDepth: 10}},
	}

	node, err := NewNode(Config{
		NodeID:           "node-rotate-1",
		TicketKeys:       "1:" + tSec1,
		WorkerSharedKeys: "1:" + wSec1,
		HWBackend:        ffmpeg.BackendVAAPI,
		HWDevice:         "/dev/dri/renderD128",
	}, Dependencies{
		LocalHardware: &hwMatrix,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	if got := node.LocalHardware(); got.Backend != ffmpeg.BackendVAAPI || !got.SupportsDecode("av1", 10, ffmpeg.Chroma420) {
		t.Fatalf("unexpected LocalHardware: %+v", got)
	}

	// Mint an epoch-1 ticket before rotating.
	tok1, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
		UserID:        1,
		SessionID:     2,
		AssetID:       3,
		MediaRevision: 1,
		PolicyVersion: 1,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket epoch 1: %v", err)
	}
	claims1, err := node.ticketSigner.VerifyPath(tok1, "/media/v1/assets/3/cmaf/seg0.m4s", time.Now().UTC())
	if err != nil || claims1.KeyEpoch != 1 {
		t.Fatalf("VerifyPath epoch 1: claims=%+v err=%v", claims1, err)
	}

	// Rotate ticket keys to overlap {1, 2} with active=2.
	tRing12, err := ticket.ParseKeyRing("2:"+tSec2+",1:"+tSec1, "")
	if err != nil {
		t.Fatalf("ticket.ParseKeyRing: %v", err)
	}
	if err := node.RotateTicketKeys(tRing12); err != nil {
		t.Fatalf("RotateTicketKeys: %v", err)
	}
	if _, err := node.ticketSigner.VerifyPath(tok1, "/media/v1/assets/3/cmaf/seg0.m4s", time.Now().UTC()); err != nil {
		t.Fatalf("epoch-1 ticket should remain valid during overlap: %v", err)
	}
	tok2, _, err := node.MediaPlane().MintAssetTicket(ticket.Claims{
		UserID:        1,
		SessionID:     2,
		AssetID:       3,
		MediaRevision: 1,
		PolicyVersion: 1,
	}, 5*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket epoch 2: %v", err)
	}
	claims2, err := node.ticketSigner.VerifyPath(tok2, "/media/v1/assets/3/cmaf/seg0.m4s", time.Now().UTC())
	if err != nil || claims2.KeyEpoch != 2 {
		t.Fatalf("VerifyPath epoch 2: claims=%+v err=%v", claims2, err)
	}

	// Rotate worker keys to overlap {1, 2} with active=2 and verify old + new worker signatures.
	wRing12, err := workerwire.ParseKeyRing("2:"+wSec2+",1:"+wSec1, "")
	if err != nil {
		t.Fatalf("workerwire.ParseKeyRing: %v", err)
	}
	if err := node.RotateWorkerKeys(wRing12); err != nil {
		t.Fatalf("RotateWorkerKeys: %v", err)
	}

	oldWorkerAuth, _ := workerwire.NewAuthenticator([]byte(wSec1))
	now := time.Now().UTC()
	reqOld, _ := http.NewRequest(http.MethodPost, "http://goby:8096/api/v1/workers/register", nil)
	if err := oldWorkerAuth.SignRequest(reqOld, "worker-1", "abc", now); err != nil {
		t.Fatalf("old worker SignRequest: %v", err)
	}
	if wid, err := node.workerAuth.VerifyRequest(reqOld, "abc", now); err != nil || wid != "worker-1" {
		t.Fatalf("VerifyRequest(old worker during overlap): wid=%q err=%v", wid, err)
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
		pgCfg := cfg.pgConfig()
		if pgCfg.ForegroundConns != pg.DefaultForegroundConns || pgCfg.BackgroundConns != pg.DefaultBackgroundConns || pgCfg.SimpleProtocol {
			t.Fatalf("unexpected default pgConfig: %+v", pgCfg)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		env := map[string]string{
			"GOBY_DATABASE_URL":        "postgres://goby:pass@127.0.0.1:6432/goby",
			"GOBY_DATABASE_DIRECT_URL": "postgres://goby:pass@127.0.0.1:5432/goby",
			"GOBY_PG_FG_CONNS":         "48",
			"GOBY_PG_BG_CONNS":         "16",
			"GOBY_PG_SIMPLE_PROTOCOL":  "true",
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig overrides: %v", err)
		}
		if cfg.PGForegroundConns != 48 || cfg.PGBackgroundConns != 16 || !cfg.PGSimpleProtocol {
			t.Fatalf("unexpected PG config: %+v", cfg)
		}
		if cfg.DirectDatabaseURL != env["GOBY_DATABASE_DIRECT_URL"] {
			t.Fatalf("DirectDatabaseURL = %q, want %q", cfg.DirectDatabaseURL, env["GOBY_DATABASE_DIRECT_URL"])
		}
		pgCfg := cfg.pgConfig()
		if pgCfg.DatabaseURL != env["GOBY_DATABASE_URL"] ||
			pgCfg.DirectDatabaseURL != env["GOBY_DATABASE_DIRECT_URL"] ||
			!pgCfg.UsesDistinctDirectPool() ||
			pgCfg.ForegroundConns != 48 ||
			pgCfg.BackgroundConns != 16 ||
			!pgCfg.SimpleProtocol {
			t.Fatalf("unexpected pgConfig(): %+v", pgCfg)
		}
	})

	t.Run("direct_url_defaults_to_database_url", func(t *testing.T) {
		env := map[string]string{
			"GOBY_DATABASE_URL": "postgres://goby:pass@127.0.0.1:5432/goby",
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if cfg.DirectDatabaseURL != env["GOBY_DATABASE_URL"] {
			t.Fatalf("DirectDatabaseURL = %q, want %q", cfg.DirectDatabaseURL, env["GOBY_DATABASE_URL"])
		}
		if cfg.pgConfig().UsesDistinctDirectPool() {
			t.Fatal("default DirectDatabaseURL matching DatabaseURL must not allocate distinct direct pool")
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

func TestLoadConfigSpecializedHelperBins(t *testing.T) {
	cfg, err := LoadConfig(func(k string) string {
		switch k {
		case "GOBY_HELPER_BIN":
			return "/usr/local/bin/goby-gpu-helper"
		case "GOBY_CPU_HELPER_BIN":
			return "/usr/local/bin/goby-cpu-helper"
		case "GOBY_FONT_HELPER_BIN":
			return "/usr/local/bin/goby-font-helper"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatalf("LoadConfig specialized helpers: %v", err)
	}
	if cfg.HelperBin != "/usr/local/bin/goby-gpu-helper" ||
		cfg.CPUHelperBin != "/usr/local/bin/goby-cpu-helper" ||
		cfg.FontHelperBin != "/usr/local/bin/goby-font-helper" {
		t.Fatalf("unexpected helper bins: gpu=%q cpu=%q font=%q", cfg.HelperBin, cfg.CPUHelperBin, cfg.FontHelperBin)
	}

	for _, tc := range []struct {
		env string
		val string
	}{
		{"GOBY_CPU_HELPER_BIN", "/tmp/bad\ncpu"},
		{"GOBY_FONT_HELPER_BIN", "/tmp/bad\rfont"},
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
}

func TestInternalListenAddrIsolatesPeerRoutesFromPublicHandler(t *testing.T) {
	ctx := context.Background()
	cfg := Config{
		NodeID:             "iso-node",
		ListenAddr:         "127.0.0.1:0",
		InternalListenAddr: "127.0.0.1:0",
		InternalURL:        "http://127.0.0.1:18096",
		PeerURLs:           []string{"http://127.0.0.1:18097"},
		TicketSecret:       strings.Repeat("t", 32),
		WorkerSharedSecret: strings.Repeat("w", 32),
		EnableEmby:         false,
	}
	node, err := NewNode(cfg, Dependencies{})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	if node.PrimaryAddr() == "" || node.InternalAddr() == "" {
		t.Fatalf("expected both primary (%q) and internal (%q) listeners bound", node.PrimaryAddr(), node.InternalAddr())
	}
	if node.PrimaryAddr() == node.InternalAddr() {
		t.Fatalf("primary and internal addresses collided: %q", node.PrimaryAddr())
	}

	// Internal peer routes MUST NOT be exposed on the public primary listener (404).
	for _, p := range []string{"/internal/v1/segments/1/1/p/v/0", "/internal/v1/compute/segment"} {
		resp, err := http.Get("http://" + node.PrimaryAddr() + p)
		if err != nil {
			t.Fatalf("public GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("public listener %s status = %d, want 404 (isolated)", p, resp.StatusCode)
		}
	}

	// Dedicated internal listener MUST mount them and enforce HMAC auth (401 without signature).
	for _, p := range []string{"/internal/v1/segments/1/1/p/v/0", "/internal/v1/compute/segment"} {
		resp, err := http.Get("http://" + node.InternalAddr() + p)
		if err != nil {
			t.Fatalf("internal GET %s: %v", p, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("internal listener %s status = %d, want 401", p, resp.StatusCode)
		}
	}
}

func TestNodeTopicEpochResetRefreshesCatalogAndRevocations(t *testing.T) {
	ctx := context.Background()
	psStore := playstate.NewMemoryStore()
	metaRepo := metadata.NewMemoryRepository()
	catRepo := newMemCatalogStore(psStore, metaRepo)
	idRepo := identity.NewMemoryRepository()
	evBus := bus.NewMemoryBus("epoch-node")
	defer func() { _ = evBus.Close() }()

	catRepo.AddLibrary(catalog.LibraryView{ID: 1, Name: "Movies", Kind: catalog.LibraryKind("movie")}, nil)
	item1, _ := catRepo.SeedMovie(1, "Dune", 2021, "Movies/Dune (2021).mp4", []byte("stub"))

	node, err := NewNode(Config{
		NodeID:       "epoch-node",
		TicketSecret: strings.Repeat("e", 32),
	}, Dependencies{
		Bus:            evBus,
		IdentityRepo:   idRepo,
		CatalogRepo:    catRepo,
		PlaystateStore: psStore,
		MetadataRepo:   metaRepo,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	user, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username:         "viewer",
		Password:         "secret-pass",
		Role:             identity.RoleUser,
		AllowedLibraries: []int64{1},
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	access := catalog.UserAccess{UserID: user.ID, AllLibraries: true}
	// Warm library cache and DetailCache before the simulated partition.
	if libs, err := node.Catalog().ListLibraries(ctx, access); err != nil || len(libs) != 1 {
		t.Fatalf("expected 1 library before partition, got len=%d err=%v", len(libs), err)
	}
	if det, err := node.Catalog().GetDetail(ctx, access, item1); err != nil || det.Title != "Dune" {
		t.Fatalf("expected cached item1 title=Dune before partition, got det=%+v err=%v", det, err)
	}

	// Simulate mutations applied while this node was partitioned (directly in repos, bypassing evBus).
	catRepo.AddLibrary(catalog.LibraryView{ID: 2, Name: "TV Shows", Kind: catalog.LibraryKind("tv")}, nil)
	catRepo.mu.Lock()
	d1 := catRepo.items[item1]
	d1.Title = "Dune (Director's Cut)"
	catRepo.items[item1] = d1
	catRepo.mu.Unlock()
	if _, err := idRepo.SetUserDisabled(ctx, user.ID, true, time.Now().UTC()); err != nil {
		t.Fatalf("SetUserDisabled direct: %v", err)
	}

	if libs, err := node.Catalog().ListLibraries(ctx, access); err != nil || len(libs) != 1 {
		t.Fatalf("expected library 2 absent from cached views before TopicEpochReset, got len=%d err=%v", len(libs), err)
	}
	if det, err := node.Catalog().GetDetail(ctx, access, item1); err != nil || det.Title != "Dune" {
		t.Fatalf("expected stale DetailCache title=Dune before TopicEpochReset, got det=%+v err=%v", det, err)
	}
	if node.Identity().RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 1}, time.Now().UTC()) {
		t.Fatal("expected user not yet revoked before TopicEpochReset")
	}

	// Fire TopicEpochReset -> Node must reload BOTH catalog RefreshAll AND identity WarmRevocations.
	if err := evBus.Publish(ctx, bus.TopicEpochReset, bus.EpochResetPayload{
		Reason:  "outbox_purged",
		FromSeq: 5,
		ToSeq:   100,
	}); err != nil {
		t.Fatalf("Publish(TopicEpochReset): %v", err)
	}

	if libs, err := node.Catalog().ListLibraries(ctx, access); err != nil || len(libs) != 2 {
		t.Fatalf("expected 2 libraries visible after TopicEpochReset catalog RefreshAll, got len=%d err=%v", len(libs), err)
	}
	if det, err := node.Catalog().GetDetail(ctx, access, item1); err != nil || det.Title != "Dune (Director's Cut)" {
		t.Fatalf("expected refreshed item1 detail after TopicEpochReset, got det=%+v err=%v", det, err)
	}
	if !node.Identity().RevocationCache().IsTicketRevoked(ticket.Claims{UserID: user.ID, AuthGen: 1}, time.Now().UTC()) {
		t.Fatal("expected disabled user revoked after TopicEpochReset identity WarmRevocations")
	}
}

func TestLoadConfigBusBackends(t *testing.T) {
	t.Run("defaults_to_pg_outbox", func(t *testing.T) {
		cfg, err := LoadConfig(func(string) string { return "" })
		if err != nil {
			t.Fatalf("LoadConfig default: %v", err)
		}
		if cfg.BusBackend != string(bus.BackendPGOutbox) {
			t.Fatalf("BusBackend = %q, want %q", cfg.BusBackend, bus.BackendPGOutbox)
		}
		if cfg.NATSStream != bus.DefaultNATSStream {
			t.Fatalf("NATSStream = %q, want %q", cfg.NATSStream, bus.DefaultNATSStream)
		}
	})

	t.Run("nats_overrides", func(t *testing.T) {
		env := map[string]string{
			"GOBY_BUS_BACKEND": "nats",
			"GOBY_NATS_URL":    "nats://127.0.0.1:4222",
			"GOBY_NATS_TOKEN":  "nats-tok-xyz",
			"GOBY_NATS_STREAM": "GOBY_PROD_STATE",
		}
		cfg, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("LoadConfig nats: %v", err)
		}
		if cfg.BusBackend != string(bus.BackendNATS) ||
			cfg.NATSURL != "nats://127.0.0.1:4222" ||
			cfg.NATSToken != "nats-tok-xyz" ||
			cfg.NATSStream != "GOBY_PROD_STATE" {
			t.Fatalf("unexpected nats config: %+v", cfg)
		}
	})

	t.Run("invalid_backend_rejected", func(t *testing.T) {
		if _, err := LoadConfig(func(k string) string {
			if k == "GOBY_BUS_BACKEND" {
				return "kafka"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error for unsupported GOBY_BUS_BACKEND=kafka")
		}
	})

	t.Run("nats_without_url_rejected", func(t *testing.T) {
		if _, err := LoadConfig(func(k string) string {
			if k == "GOBY_BUS_BACKEND" {
				return "nats"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error when GOBY_BUS_BACKEND=nats without GOBY_NATS_URL")
		}
	})

	t.Run("control_chars_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			key string
			val string
		}{
			{"GOBY_NATS_URL", "nats://127.0.0.1:4222\n"},
			{"GOBY_NATS_TOKEN", "tok\x00en"},
			{"GOBY_NATS_STREAM", "STREAM\nBAD"},
		} {
			cfg := (Config{NodeID: "n1"}).withDefaults()
			switch tc.key {
			case "GOBY_NATS_URL":
				cfg.NATSURL = tc.val
			case "GOBY_NATS_TOKEN":
				cfg.NATSToken = tc.val
			case "GOBY_NATS_STREAM":
				cfg.NATSStream = tc.val
			}
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected control-char error for %s", tc.key)
			}
		}
	})
}

type spyStateStream struct {
	*bus.MemoryBus
	watermark    bus.Watermark
	startedFrom  bus.Watermark
	startCalls   int
	watermarkHit bool
}

func (s *spyStateStream) CurrentWatermark(_ context.Context) (bus.Watermark, error) {
	s.watermarkHit = true
	return s.watermark, nil
}

func (s *spyStateStream) StartFrom(_ context.Context, watermark bus.Watermark) error {
	s.startCalls++
	s.startedFrom = watermark
	return nil
}

func TestNodeStartStagesGenericStateStreamWatermark(t *testing.T) {
	spy := &spyStateStream{
		MemoryBus: bus.NewMemoryBus("spy-node"),
		watermark: bus.Watermark{TxID: 99, Seq: 4242},
	}
	defer func() { _ = spy.Close() }()

	node, err := NewNode(Config{
		NodeID:       "spy-node",
		TicketSecret: strings.Repeat("s", 32),
	}, Dependencies{
		Bus: spy,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	if err := node.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()

	wantWM := bus.Watermark{TxID: 99, Seq: 4242}
	if !spy.watermarkHit || spy.startCalls != 1 || spy.startedFrom != wantWM {
		t.Fatalf("StateStream staging mismatch: watermarkHit=%v startCalls=%d startedFrom=%+v, want (true, 1, %+v)",
			spy.watermarkHit, spy.startCalls, spy.startedFrom, wantWM)
	}
}

func TestConfigKeyFilesLoadAndSIGHUPReloadAndAdminRotate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	tSec1 := "node-ticket-file-secret-epoch-1-aaaaaaa"
	tSec2 := "node-ticket-file-secret-epoch-2-bbbbbbb"
	tSec3 := "node-ticket-file-secret-epoch-3-ccccccc"
	wSec1 := "node-worker-file-secret-epoch-1-ddddddd"
	wSec2 := "node-worker-file-secret-epoch-2-eeeeeee"

	ticketFile := filepath.Join(dir, "ticket.keys")
	workerFile := filepath.Join(dir, "worker.keys")
	if err := os.WriteFile(ticketFile, []byte("1:"+tSec1+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile ticketFile: %v", err)
	}
	if err := os.WriteFile(workerFile, []byte("1:"+wSec1+"\n"), 0o600); err != nil {
		t.Fatalf("WriteFile workerFile: %v", err)
	}

	env := map[string]string{
		"GOBY_NODE_ID":           "node-keyfile-1",
		"GOBY_TICKET_KEYS_FILE":  ticketFile,
		"GOBY_WORKER_KEYS_FILE":  workerFile,
		"GOBY_DATABASE_URL":      "postgres://user:pass@localhost:5432/goby",
	}
	cfg, err := LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("LoadConfig with key files: %v", err)
	}
	if cfg.TicketKeysFile != ticketFile || cfg.WorkerKeysFile != workerFile {
		t.Fatalf("key file paths mismatch: %+v", cfg)
	}
	if err := cfg.ValidateForPG(); err != nil {
		t.Fatalf("ValidateForPG with key files: %v", err)
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	node, err := NewNode(cfg, Dependencies{Logger: logger})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close(ctx) }()

	now := time.Now().UTC()
	claims := ticket.Claims{
		UserID:        1,
		SessionID:     2,
		AssetID:       3,
		MediaRevision: 1,
		AllowedPrefix: "/media/v1/assets/3/",
		AllowDirect:   true,
	}
	tok1, c1, err := node.ticketSigner.Sign(claims, now, time.Hour)
	if err != nil || c1.KeyEpoch != 1 {
		t.Fatalf("Sign epoch 1: epoch=%d err=%v", c1.KeyEpoch, err)
	}

	// Update both key files on disk to epoch 2 (retaining epoch 1) and invoke ReloadKeysFromFiles (SIGHUP handler).
	if err := os.WriteFile(ticketFile, []byte("2:"+tSec2+",1:"+tSec1+"\n"), 0o600); err != nil {
		t.Fatalf("update ticketFile: %v", err)
	}
	if err := os.WriteFile(workerFile, []byte("2:"+wSec2+",1:"+wSec1+"\n"), 0o600); err != nil {
		t.Fatalf("update workerFile: %v", err)
	}
	if err := node.ReloadKeysFromFiles(); err != nil {
		t.Fatalf("ReloadKeysFromFiles: %v", err)
	}

	// Epoch-1 ticket still validates; new tickets sign with epoch 2.
	if _, err := node.ticketSigner.VerifyPath(tok1, "/media/v1/assets/3/direct", now); err != nil {
		t.Fatalf("epoch-1 ticket failed after SIGHUP reload: %v", err)
	}
	_, c2, err := node.ticketSigner.Sign(claims, now, time.Hour)
	if err != nil || c2.KeyEpoch != 2 {
		t.Fatalf("Sign after reload: epoch=%d err=%v", c2.KeyEpoch, err)
	}
	if ep, cnt := node.workerAuth.KeyRingStats(); ep != 2 || cnt != 2 {
		t.Fatalf("workerAuth stats after reload = (%d, %d), want (2, 2)", ep, cnt)
	}

	// Audit logs must record key_rotation_audit and NEVER leak secrets.
	logs := logBuf.String()
	if !strings.Contains(logs, `"event":"key_rotation_audit"`) {
		t.Fatalf("expected key_rotation_audit in logs: %s", logs)
	}
	for _, secret := range []string{tSec1, tSec2, wSec1, wSec2} {
		if strings.Contains(logs, secret) {
			t.Fatalf("key reload logs leaked secret %q: %s", secret, logs)
		}
	}

	// Corrupt file on disk must fail reload cleanly without clobbering live epoch-2 keys.
	if err := os.WriteFile(ticketFile, []byte("bad-entry-without-colon"), 0o600); err != nil {
		t.Fatalf("write corrupt ticketFile: %v", err)
	}
	if err := node.ReloadKeysFromFiles(); err == nil {
		t.Fatal("expected error when reloading corrupt ticket key file")
	}
	if ep, cnt := node.ticketSigner.KeyRingStats(); ep != 2 || cnt != 2 {
		t.Fatalf("corrupt reload mutated live ticket ring: (%d, %d)", ep, cnt)
	}

	// End-to-end POST /admin/v1/security/rotate-keys on Node rotates to epoch 3!
	if _, err := node.Identity().CreateUser(ctx, identity.CreateUserInput{
		Username: "admin", Password: "admin-password", Role: identity.RoleAdmin,
	}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	adminTok, _, err := node.Identity().Authenticate(ctx, "admin", "admin-password", "CLI", "cli-1", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/v1/security/rotate-keys",
		strings.NewReader(`{"ticket_keys":"3:`+tSec3+`,2:`+tSec2+`"}`))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	node.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /admin/v1/security/rotate-keys status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rotResp map[string]int
	if err := json.Unmarshal(rec.Body.Bytes(), &rotResp); err != nil {
		t.Fatalf("unmarshal rotate response: %v", err)
	}
	if rotResp["ticket_active_epoch"] != 3 || rotResp["ticket_key_count"] != 2 ||
		rotResp["worker_active_epoch"] != 2 || rotResp["worker_key_count"] != 2 {
		t.Fatalf("unexpected rotate response: %+v", rotResp)
	}
	if strings.Contains(rec.Body.String(), tSec3) || strings.Contains(rec.Body.String(), tSec2) {
		t.Fatalf("rotate response leaked secret: %s", rec.Body.String())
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
		case "GOBY_NODE_ID":
			return "node-meta-prov"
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

	metaRepo := metadata.NewMemoryRepository()
	ctx := context.Background()
	node, err := NewNode(cfg, Dependencies{MetadataRepo: metaRepo})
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
		if cfg.TicketSecret != "" || cfg.WorkerSharedSecret != "" {
			t.Fatalf("expected empty secrets when AutoSecrets=false, got ticket=%q worker=%q", cfg.TicketSecret, cfg.WorkerSharedSecret)
		}
		if err := cfg.ValidateForPG(); err == nil {
			t.Fatal("expected ValidateForPG to reject missing ticket secret when AutoSecrets=false")
		}
	})

	t.Run("auto_secrets_generates_persists_0600_and_reloads_across_restarts", func(t *testing.T) {
		blobDir := t.TempDir()
		env := map[string]string{
			"GOBY_DATABASE_URL": "postgres://goby:pass@127.0.0.1:5432/goby?sslmode=disable",
			"GOBY_BLOB_DIR":     blobDir,
			"GOBY_AUTO_SECRETS": "true",
		}

		cfg1, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("first boot LoadConfig: %v", err)
		}
		if !cfg1.AutoSecrets {
			t.Fatal("expected AutoSecrets=true")
		}
		wantSecretsPath := filepath.Join(blobDir, ".goby-secrets.json")
		if cfg1.SecretsFile != wantSecretsPath {
			t.Fatalf("SecretsFile = %q, want %q", cfg1.SecretsFile, wantSecretsPath)
		}
		if len(cfg1.TicketSecret) < minSecretBytes || len(cfg1.WorkerSharedSecret) < minSecretBytes {
			t.Fatalf("generated secrets too short: ticket=%d worker=%d", len(cfg1.TicketSecret), len(cfg1.WorkerSharedSecret))
		}
		if cfg1.TicketSecret == cfg1.WorkerSharedSecret {
			t.Fatal("ticket and worker secrets must be independently generated")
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

		// Simulated restart must reload identical secrets from disk.
		cfg2, err := LoadConfig(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("second boot LoadConfig: %v", err)
		}
		if cfg2.TicketSecret != cfg1.TicketSecret || cfg2.WorkerSharedSecret != cfg1.WorkerSharedSecret {
			t.Fatalf("secrets changed across restart: first=(%q,%q) second=(%q,%q)",
				cfg1.TicketSecret, cfg1.WorkerSharedSecret, cfg2.TicketSecret, cfg2.WorkerSharedSecret)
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
		if len(cfg.WorkerSharedSecret) < minSecretBytes {
			t.Fatalf("expected auto-generated WorkerSharedSecret, got len=%d", len(cfg.WorkerSharedSecret))
		}
	})

	t.Run("auto_secrets_requires_path_or_blob_dir", func(t *testing.T) {
		if _, err := LoadConfig(func(k string) string {
			if k == "GOBY_AUTO_SECRETS" {
				return "true"
			}
			return ""
		}); err == nil {
			t.Fatal("expected error when GOBY_AUTO_SECRETS=true without GOBY_SECRETS_FILE or GOBY_BLOB_DIR")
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
