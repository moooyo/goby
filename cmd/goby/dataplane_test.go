package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/server"
	"github.com/moooyo/goby/internal/settings"
)

type mockDataPlaneApp struct {
	binding     server.HTTPBindingStartup
	publishErr  error
	closeErr    error
	onEvent     func(event string)
	published   atomic.Bool
	withdrawn   atomic.Bool
	closed      atomic.Bool
	publishedMu sync.Mutex
	boundAddr   net.Addr
}

func newMockDataPlaneApp(onEvent func(string)) *mockDataPlaneApp {
	return &mockDataPlaneApp{
		binding: server.HTTPBindingStartup{
			Binding:  settings.NetworkValues{BindHost: "127.0.0.1", HttpPort: 0},
			Revision: 1,
		},
		onEvent: onEvent,
	}
}

func (m *mockDataPlaneApp) record(event string) {
	if m.onEvent != nil {
		m.onEvent(event)
	}
}

func (m *mockDataPlaneApp) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{"Status": "ok"})
	})
	return mux
}

func (m *mockDataPlaneApp) StartupHTTPBinding() (server.HTTPBindingStartup, error) {
	return m.binding, nil
}

func (m *mockDataPlaneApp) PublishHTTPBinding(address net.Addr, _ server.HTTPBindingStartup) error {
	if m.publishErr != nil {
		return m.publishErr
	}
	m.publishedMu.Lock()
	m.boundAddr = address
	m.publishedMu.Unlock()
	m.published.Store(true)
	m.record("publish_binding")
	return nil
}

func (m *mockDataPlaneApp) WithdrawHTTPBinding() {
	m.withdrawn.Store(true)
	m.record("withdraw_binding")
}

func (m *mockDataPlaneApp) HTTPConnectionContext(ctx context.Context, _ net.Conn) context.Context {
	return ctx
}

func (m *mockDataPlaneApp) Close(context.Context) error {
	m.closed.Store(true)
	m.record("app_close")
	return m.closeErr
}

type trackingListener struct {
	net.Listener
	closed atomic.Bool
}

func (l *trackingListener) Close() error {
	l.closed.Store(true)
	return l.Listener.Close()
}

func testDataPlaneConfig() config.Config {
	return config.Config{
		ListenAddress:  "127.0.0.1:0",
		DatabaseURL:    "postgres://unused.invalid/goby",
		NodeRole:       config.NodeRoleDataPlane,
		StartupTimeout: 30 * time.Second,
	}
}

func TestDataPlaneBootsServesHealthzAndShutsDownCleanly(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	var mu sync.Mutex
	var events []string
	record := func(event string) {
		mu.Lock()
		events = append(events, event)
		mu.Unlock()
	}

	app := newMockDataPlaneApp(record)
	var schemaChecked atomic.Bool
	var identityChecked atomic.Bool
	var assetsReceived fs.FS
	var trackedListener *trackingListener

	deps := dataPlaneDeps{
		openPool: func(context.Context, string) (*pgxpool.Pool, error) {
			record("open_pool")
			return nil, nil
		},
		openPlaybackControlPool: func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) {
			record("open_playback_pool")
			return nil, nil
		},
		closePool: func(*pgxpool.Pool) {
			record("close_pool")
		},
		closePlaybackControlPool: func(*pgxpool.Pool) {
			record("close_playback_pool")
		},
		verifySchemaReady: func(context.Context, *pgxpool.Pool) error {
			schemaChecked.Store(true)
			record("verify_schema_ready")
			return nil
		},
		initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
			identityChecked.Store(true)
			record("init_identity")
			return nil, true, nil
		},
		loadDashboardAssets: func(string) (fs.FS, error) {
			// Dashboard assets are optional on dataplane replicas; a missing
			// web directory must not block startup.
			return nil, errors.New("dashboard assets unavailable")
		},
		newServer: func(_ context.Context, _ config.Config, _ *pgxpool.Pool, _ *pgxpool.Pool, _ *identity.Store, _ *slog.Logger, _ string, _ *diagnostics.Store, assets fs.FS) (dataPlaneApp, error) {
			assetsReceived = assets
			record("new_server")
			return app, nil
		},
		listen: func(ctx context.Context, network, address string) (net.Listener, error) {
			l, err := (&net.ListenConfig{}).Listen(ctx, network, address)
			if err != nil {
				return nil, err
			}
			trackedListener = &trackingListener{Listener: l}
			return trackedListener, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dp, err := prepareDataPlane(ctx, testDataPlaneConfig(), logger, nil, "test-version", deps)
	if err != nil {
		t.Fatalf("prepareDataPlane failed: %v", err)
	}
	if !schemaChecked.Load() || !identityChecked.Load() {
		t.Fatal("dataplane did not run read-only schema verification and identity initialization checks")
	}
	if assetsReceived != nil {
		t.Fatalf("expected nil dashboard assets when optional load fails, got %v", assetsReceived)
	}
	if !app.published.Load() || dp.Addr() == nil {
		t.Fatal("dataplane did not reserve and publish its HTTP listener")
	}

	serveResult := dp.Start()

	resp, err := http.Get("http://" + dp.Addr().String() + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode /healthz payload: %v", err)
	}
	if payload["Status"] != "ok" {
		t.Fatalf("GET /healthz payload = %#v, want Status=ok", payload)
	}

	closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer closeCancel()
	if err := dp.Close(closeCtx); err != nil {
		t.Fatalf("dp.Close failed: %v", err)
	}
	select {
	case serveErr := <-serveResult:
		if !errors.Is(serveErr, http.ErrServerClosed) {
			t.Fatalf("Serve returned %v, want http.ErrServerClosed", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after Close")
	}

	if !trackedListener.closed.Load() || !app.withdrawn.Load() || !app.closed.Load() {
		t.Fatal("dataplane Close did not release listener, HTTP binding, or application")
	}

	mu.Lock()
	gotEvents := slices.Clone(events)
	mu.Unlock()
	wantOrder := []string{
		"open_pool",
		"open_playback_pool",
		"verify_schema_ready",
		"init_identity",
		"new_server",
		"publish_binding",
		"withdraw_binding",
		"app_close",
		"close_playback_pool",
		"close_pool",
	}
	if !slices.Equal(gotEvents, wantOrder) {
		t.Fatalf("dataplane lifecycle event order = %v, want %v", gotEvents, wantOrder)
	}
}

func TestDataPlaneRunLoopServesAndShutsDownOnContextCancellation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	readyAddr := make(chan string, 1)
	var poolClosed, playbackPoolClosed atomic.Bool
	var trackedListener *trackingListener

	app := newMockDataPlaneApp(nil)
	deps := dataPlaneDeps{
		openPool:                func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
		openPlaybackControlPool: func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
		closePool:               func(*pgxpool.Pool) { poolClosed.Store(true) },
		closePlaybackControlPool: func(*pgxpool.Pool) {
			playbackPoolClosed.Store(true)
		},
		verifySchemaReady: func(context.Context, *pgxpool.Pool) error { return nil },
		initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
			return nil, true, nil
		},
		loadDashboardAssets: func(string) (fs.FS, error) { return nil, nil },
		newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
			return app, nil
		},
		listen: func(ctx context.Context, network, address string) (net.Listener, error) {
			l, err := (&net.ListenConfig{}).Listen(ctx, network, address)
			if err != nil {
				return nil, err
			}
			trackedListener = &trackingListener{Listener: l}
			readyAddr <- l.Addr().String()
			return trackedListener, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runDataPlaneWithDeps(ctx, testDataPlaneConfig(), logger, nil, "test-version", deps)
	}()

	var addr string
	select {
	case addr = <-readyAddr:
	case err := <-done:
		t.Fatalf("runDataPlaneWithDeps exited before listening: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for dataplane listener")
	}

	var resp *http.Response
	var reqErr error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr = http.Get("http://" + addr + "/healthz")
		if reqErr == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reqErr != nil {
		cancel()
		t.Fatalf("GET /healthz on running dataplane failed: %v", reqErr)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runDataPlaneWithDeps returned error on cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runDataPlaneWithDeps did not shut down cleanly after cancellation")
	}

	if !trackedListener.closed.Load() || !app.closed.Load() || !poolClosed.Load() || !playbackPoolClosed.Load() {
		t.Fatal("runDataPlaneWithDeps leaked listener, application, or database pool on shutdown")
	}
}

func TestDataPlaneConcurrentReplicasBootWithoutExclusiveLease(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	makeDeps := func() dataPlaneDeps {
		return dataPlaneDeps{
			openPool:                 func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
			openPlaybackControlPool:  func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
			closePool:                func(*pgxpool.Pool) {},
			closePlaybackControlPool: func(*pgxpool.Pool) {},
			verifySchemaReady:        func(context.Context, *pgxpool.Pool) error { return nil },
			initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
				return nil, true, nil
			},
			loadDashboardAssets: func(string) (fs.FS, error) { return nil, nil },
			newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
				return newMockDataPlaneApp(nil), nil
			},
		}
	}

	dp1, err := prepareDataPlane(ctx, testDataPlaneConfig(), logger, nil, "v1", makeDeps())
	if err != nil {
		t.Fatalf("replica 1 failed to prepare: %v", err)
	}
	defer func() { _ = dp1.Close(context.Background()) }()

	dp2, err := prepareDataPlane(ctx, testDataPlaneConfig(), logger, nil, "v1", makeDeps())
	if err != nil {
		t.Fatalf("replica 2 failed to prepare concurrently: %v", err)
	}
	defer func() { _ = dp2.Close(context.Background()) }()

	dp1.Start()
	dp2.Start()

	for i, dp := range []*dataPlaneRuntime{dp1, dp2} {
		resp, err := http.Get("http://" + dp.Addr().String() + "/healthz")
		if err != nil {
			t.Fatalf("replica %d /healthz failed: %v", i+1, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("replica %d /healthz status = %d, want 200", i+1, resp.StatusCode)
		}
	}
}

func TestDataPlaneFailsClearlyWhenSchemaNotReady(t *testing.T) {
	if err := verifyDataPlaneSchemaReady(context.Background(), nil); !errors.Is(err, errDataPlaneSchemaNotReady) {
		t.Fatalf("verifyDataPlaneSchemaReady(nil) = %v, want %v", err, errDataPlaneSchemaNotReady)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var poolClosed, playbackPoolClosed, identityCalled, serverCalled atomic.Bool

	deps := dataPlaneDeps{
		openPool:                 func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
		openPlaybackControlPool:  func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
		closePool:                func(*pgxpool.Pool) { poolClosed.Store(true) },
		closePlaybackControlPool: func(*pgxpool.Pool) { playbackPoolClosed.Store(true) },
		verifySchemaReady: func(context.Context, *pgxpool.Pool) error {
			return errDataPlaneSchemaNotReady
		},
		initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
			identityCalled.Store(true)
			return nil, true, nil
		},
		newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
			serverCalled.Store(true)
			return newMockDataPlaneApp(nil), nil
		},
	}

	dp, err := prepareDataPlane(context.Background(), testDataPlaneConfig(), logger, nil, "test-version", deps)
	if dp != nil || err == nil {
		t.Fatalf("expected error when schema is not ready, got dp=%v err=%v", dp, err)
	}
	if !errors.Is(err, errDataPlaneSchemaNotReady) {
		t.Fatalf("error = %v, want errors.Is(_, errDataPlaneSchemaNotReady)", err)
	}
	if !strings.Contains(err.Error(), "control-plane") || !strings.Contains(err.Error(), "migrations") {
		t.Fatalf("error %q should guide operator to run migrations on control-plane", err.Error())
	}
	if !poolClosed.Load() || !playbackPoolClosed.Load() {
		t.Fatal("both database pools must be closed when schema readiness check fails")
	}
	if identityCalled.Load() || serverCalled.Load() {
		t.Fatal("startup must not proceed to identity or server initialization when schema is not ready")
	}
}

func TestDataPlaneFailsClearlyWhenAdminNotInitialized(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var poolClosed, playbackPoolClosed, serverCalled atomic.Bool

	deps := dataPlaneDeps{
		openPool:                 func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
		openPlaybackControlPool:  func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
		closePool:                func(*pgxpool.Pool) { poolClosed.Store(true) },
		closePlaybackControlPool: func(*pgxpool.Pool) { playbackPoolClosed.Store(true) },
		verifySchemaReady:        func(context.Context, *pgxpool.Pool) error { return nil },
		initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
			return nil, false, nil
		},
		newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
			serverCalled.Store(true)
			return newMockDataPlaneApp(nil), nil
		},
	}

	dp, err := prepareDataPlane(context.Background(), testDataPlaneConfig(), logger, nil, "test-version", deps)
	if dp != nil || err == nil {
		t.Fatalf("expected error when administrator is not initialized, got dp=%v err=%v", dp, err)
	}
	if !errors.Is(err, errDataPlaneNotInitialized) {
		t.Fatalf("error = %v, want errors.Is(_, errDataPlaneNotInitialized)", err)
	}
	if !strings.Contains(err.Error(), "control-plane") {
		t.Fatalf("error %q should tell operator to complete setup on the control-plane node", err.Error())
	}
	if !poolClosed.Load() || !playbackPoolClosed.Load() {
		t.Fatal("both database pools must be closed when administrator is not initialized")
	}
	if serverCalled.Load() {
		t.Fatal("server must not be constructed when administrator is not initialized")
	}
}

func TestDataPlaneCleansUpResourcesOnStartupFailures(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("publish binding failure closes reserved listener app and pools", func(t *testing.T) {
		var poolClosed, playbackPoolClosed atomic.Bool
		var trackedListener *trackingListener
		app := newMockDataPlaneApp(nil)
		app.publishErr = errors.New("publish rejected")

		deps := dataPlaneDeps{
			openPool:                 func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
			openPlaybackControlPool:  func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
			closePool:                func(*pgxpool.Pool) { poolClosed.Store(true) },
			closePlaybackControlPool: func(*pgxpool.Pool) { playbackPoolClosed.Store(true) },
			verifySchemaReady:        func(context.Context, *pgxpool.Pool) error { return nil },
			initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
				return nil, true, nil
			},
			loadDashboardAssets: func(string) (fs.FS, error) { return nil, nil },
			newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
				return app, nil
			},
			listen: func(ctx context.Context, network, address string) (net.Listener, error) {
				l, err := (&net.ListenConfig{}).Listen(ctx, network, address)
				if err != nil {
					return nil, err
				}
				trackedListener = &trackingListener{Listener: l}
				return trackedListener, nil
			},
		}

		dp, err := prepareDataPlane(context.Background(), testDataPlaneConfig(), logger, nil, "test-version", deps)
		if dp != nil || err == nil {
			t.Fatalf("expected error on PublishHTTPBinding failure, got dp=%v err=%v", dp, err)
		}
		if trackedListener == nil || !trackedListener.closed.Load() {
			t.Fatal("reserved listener was leaked after PublishHTTPBinding failure")
		}
		if !app.closed.Load() || !poolClosed.Load() || !playbackPoolClosed.Load() {
			t.Fatal("app or database pools were leaked after PublishHTTPBinding failure")
		}
	})

	t.Run("listen failure closes app and pools", func(t *testing.T) {
		var poolClosed, playbackPoolClosed atomic.Bool
		app := newMockDataPlaneApp(nil)

		deps := dataPlaneDeps{
			openPool:                 func(context.Context, string) (*pgxpool.Pool, error) { return nil, nil },
			openPlaybackControlPool:  func(context.Context, *pgxpool.Pool) (*pgxpool.Pool, error) { return nil, nil },
			closePool:                func(*pgxpool.Pool) { poolClosed.Store(true) },
			closePlaybackControlPool: func(*pgxpool.Pool) { playbackPoolClosed.Store(true) },
			verifySchemaReady:        func(context.Context, *pgxpool.Pool) error { return nil },
			initIdentity: func(context.Context, config.Config, *pgxpool.Pool) (*identity.Store, bool, error) {
				return nil, true, nil
			},
			loadDashboardAssets: func(string) (fs.FS, error) { return nil, nil },
			newServer: func(context.Context, config.Config, *pgxpool.Pool, *pgxpool.Pool, *identity.Store, *slog.Logger, string, *diagnostics.Store, fs.FS) (dataPlaneApp, error) {
				return app, nil
			},
			listen: func(context.Context, string, string) (net.Listener, error) {
				return nil, errors.New("address already in use")
			},
		}

		dp, err := prepareDataPlane(context.Background(), testDataPlaneConfig(), logger, nil, "test-version", deps)
		if dp != nil || err == nil {
			t.Fatalf("expected error on listen failure, got dp=%v err=%v", dp, err)
		}
		if !app.closed.Load() || !poolClosed.Load() || !playbackPoolClosed.Load() {
			t.Fatal("app or database pools were leaked after listen failure")
		}
	})

	t.Run("context canceled during startup cleans up opened pool", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var poolClosed atomic.Bool

		deps := dataPlaneDeps{
			openPool: func(context.Context, string) (*pgxpool.Pool, error) {
				cancel()
				return nil, nil
			},
			closePool: func(*pgxpool.Pool) { poolClosed.Store(true) },
		}

		dp, err := prepareDataPlane(ctx, testDataPlaneConfig(), logger, nil, "test-version", deps)
		if dp != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got dp=%v err=%v", dp, err)
		}
		if !poolClosed.Load() {
			t.Fatal("primary pool was leaked after context cancellation during startup")
		}
	})
}
