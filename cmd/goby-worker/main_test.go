package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
	"github.com/moooyo/goby/internal/workerruntime"
)

const testDaemonSecret = "0123456789abcdef0123456789abcdef-daemon-secret"

func mapGetenv(vals map[string]string) func(string) string {
	return func(k string) string {
		return vals[k]
	}
}

func TestLoadConfig(t *testing.T) {
	t.Run("defaults and auto-derived worker ID from hostname", func(t *testing.T) {
		cfg, err := loadConfig(mapGetenv(map[string]string{
			"GOBY_WORKER_CONTROL_URL":   "https://goby.internal:8096",
			"GOBY_WORKER_ADVERTISE_URL": "https://gpu-node-01.internal:8098",
			"GOBY_WORKER_SHARED_SECRET": testDaemonSecret,
		}), func() (string, error) { return "gpu node/01.lan", nil })
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		if cfg.WorkerID != "gpu-node-01.lan" {
			t.Fatalf("WorkerID = %q, want gpu-node-01.lan", cfg.WorkerID)
		}
		if cfg.ListenAddr != defaultListenAddr {
			t.Fatalf("ListenAddr = %q, want %q", cfg.ListenAddr, defaultListenAddr)
		}
		if cfg.FFmpegPath != defaultFFmpegPath || cfg.FFprobePath != defaultFFprobePath {
			t.Fatalf("ffmpeg/ffprobe = (%q,%q), want defaults", cfg.FFmpegPath, cfg.FFprobePath)
		}
		if cfg.EncodeSlots != defaultEncodeSlots || cfg.AnalysisSlots != defaultAnalysisSlots {
			t.Fatalf("slots = (%d,%d), want (%d,%d)", cfg.EncodeSlots, cfg.AnalysisSlots, defaultEncodeSlots, defaultAnalysisSlots)
		}
		if cfg.HeartbeatInterval != defaultHeartbeatInterval {
			t.Fatalf("HeartbeatInterval = %v, want %v", cfg.HeartbeatInterval, defaultHeartbeatInterval)
		}
	})

	t.Run("explicit overrides", func(t *testing.T) {
		cfg, err := loadConfig(mapGetenv(map[string]string{
			"GOBY_WORKER_ID":                 "worker-amd-1",
			"GOBY_WORKER_CONTROL_URL":        "http://127.0.0.1:8096",
			"GOBY_WORKER_LISTEN_ADDR":        "127.0.0.1:9098",
			"GOBY_WORKER_ADVERTISE_URL":      "http://127.0.0.1:9098",
			"GOBY_WORKER_SHARED_SECRET":      testDaemonSecret,
			"GOBY_WORKER_FFMPEG":             "/opt/ffmpeg/bin/ffmpeg",
			"GOBY_WORKER_FFPROBE":            "/opt/ffmpeg/bin/ffprobe",
			"GOBY_WORKER_ENCODE_SLOTS":       "4",
			"GOBY_WORKER_ANALYSIS_SLOTS":     "3",
			"GOBY_WORKER_WORK_DIR":           "/tmp/goby-worker-test",
			"GOBY_WORKER_HEARTBEAT_INTERVAL": "5s",
			"GOBY_WORKER_DRAIN_TIMEOUT":      "12s",
			"GOBY_WORKER_LEASE_TTL":          "3m",
		}), nil)
		if err != nil {
			t.Fatalf("loadConfig explicit: %v", err)
		}
		if cfg.WorkerID != "worker-amd-1" || cfg.ListenAddr != "127.0.0.1:9098" ||
			cfg.EncodeSlots != 4 || cfg.AnalysisSlots != 3 ||
			cfg.HeartbeatInterval != 5*time.Second || cfg.DrainTimeout != 12*time.Second ||
			cfg.LeaseTTL != 3*time.Minute {
			t.Fatalf("unexpected explicit cfg: %+v", cfg)
		}
	})

	t.Run("validation failures", func(t *testing.T) {
		base := func() map[string]string {
			return map[string]string{
				"GOBY_WORKER_ID":            "worker-1",
				"GOBY_WORKER_CONTROL_URL":   "http://127.0.0.1:8096",
				"GOBY_WORKER_ADVERTISE_URL": "http://127.0.0.1:8098",
				"GOBY_WORKER_SHARED_SECRET": testDaemonSecret,
			}
		}

		cases := []struct {
			name   string
			mutate func(map[string]string)
		}{
			{"missing control url", func(m map[string]string) { delete(m, "GOBY_WORKER_CONTROL_URL") }},
			{"missing advertise url", func(m map[string]string) { delete(m, "GOBY_WORKER_ADVERTISE_URL") }},
			{"short secret", func(m map[string]string) { m["GOBY_WORKER_SHARED_SECRET"] = "too-short" }},
			{"negative encode slots", func(m map[string]string) { m["GOBY_WORKER_ENCODE_SLOTS"] = "-1" }},
			{"invalid analysis slots", func(m map[string]string) { m["GOBY_WORKER_ANALYSIS_SLOTS"] = "abc" }},
			{"invalid heartbeat interval", func(m map[string]string) { m["GOBY_WORKER_HEARTBEAT_INTERVAL"] = "0s" }},
			{"invalid advertise url scheme", func(m map[string]string) { m["GOBY_WORKER_ADVERTISE_URL"] = "ftp://worker.internal" }},
			{"invalid worker id", func(m map[string]string) { m["GOBY_WORKER_ID"] = "bad/id" }},
		}
		for _, tc := range cases {
			m := base()
			tc.mutate(m)
			if _, err := loadConfig(mapGetenv(m), nil); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		}
	})
}

func TestSanitizeWorkerID(t *testing.T) {
	if got := sanitizeWorkerID(""); got != "worker-local" {
		t.Fatalf("empty = %q, want worker-local", got)
	}
	if got := sanitizeWorkerID("///   ..."); got != "worker-local" {
		t.Fatalf("punctuation = %q, want worker-local", got)
	}
	if got := sanitizeWorkerID(strings.Repeat("a", workerproto.MaxIDLength+20)); len(got) != workerproto.MaxIDLength {
		t.Fatalf("oversized len = %d, want %d", len(got), workerproto.MaxIDLength)
	}
}

func TestDaemonRunAndGracefulShutdown(t *testing.T) {
	signer, err := workerproto.NewSigner([]byte(testDaemonSecret))
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	const workerID = "worker-daemon-e2e"

	var (
		registeredCh   = make(chan workerproto.WorkerRegistration, 1)
		unregisteredCh = make(chan struct{}, 1)
		regCount       atomic.Int32
	)

	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		gotID, err := signer.VerifyRequest(r.Method, r.URL.EscapedPath(), r.Header, body, time.Now().UTC())
		if err != nil || gotID != workerID {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == workerruntime.ControlPlaneRegisterPath:
			var reg workerproto.WorkerRegistration
			if err := json.Unmarshal(body, &reg); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if regCount.Add(1) == 1 {
				registeredCh <- reg
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"worker_id": reg.WorkerID, "status": "registered", "heartbeat_ttl_seconds": 30})
		case r.Method == http.MethodPost && r.URL.Path == workerruntime.ControlPlaneHeartbeatPath:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"worker_id": workerID, "status": "ok", "heartbeat_ttl_seconds": 30})
		case r.Method == http.MethodDelete && r.URL.Path == workerruntime.ControlPlaneWorkersPath+"/"+workerID:
			select {
			case unregisteredCh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer controlPlane.Close()

	cfg := config{
		WorkerID:          workerID,
		ControlURL:        controlPlane.URL,
		ListenAddr:        "127.0.0.1:0",
		AdvertiseURL:      "http://127.0.0.1:8098",
		SharedSecret:      testDaemonSecret,
		FFmpegPath:        "nonexistent-ffmpeg-binary-for-test",
		FFprobePath:       "nonexistent-ffprobe-binary-for-test",
		EncodeSlots:       2,
		AnalysisSlots:     1,
		HeartbeatInterval: 50 * time.Millisecond,
		DrainTimeout:      2 * time.Second,
		LeaseTTL:          time.Minute,
	}

	ctx, cancel := context.WithCancel(context.Background())
	listenCh := make(chan string, 1)
	doneCh := make(chan error, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	go func() {
		doneCh <- runWithReady(ctx, cfg, logger, func(addr string) {
			listenCh <- addr
		})
	}()

	var listenAddr string
	select {
	case listenAddr = <-listenCh:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for worker listener")
	}

	// Verify startup registration on control plane.
	select {
	case reg := <-registeredCh:
		if reg.WorkerID != workerID || reg.ProtocolVersion != workerproto.ProtocolVersion {
			t.Fatalf("unexpected registration: %+v", reg)
		}
		if !reg.Capabilities.HasBackend(workerproto.BackendSoftware) {
			t.Fatalf("expected software fallback backend, got %v", reg.Capabilities.Backends)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("timed out waiting for worker registration")
	}

	// Verify /healthz on bound listener.
	resp, err := http.Get("http://" + listenAddr + "/healthz")
	if err != nil {
		cancel()
		t.Fatalf("GET /healthz: %v", err)
	}
	var health workerruntime.HealthResponse
	_ = json.NewDecoder(resp.Body).Decode(&health)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || health.WorkerID != workerID || health.Draining {
		cancel()
		t.Fatalf("unexpected /healthz: status=%d body=%+v", resp.StatusCode, health)
	}

	// Trigger graceful shutdown -> verify unregister and clean exit.
	cancel()
	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("daemon run returned error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down cleanly within timeout")
	}

	select {
	case <-unregisteredCh:
	default:
		t.Fatal("expected worker to unregister on shutdown")
	}
}
