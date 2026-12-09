package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/server"
)

var (
	errDataPlaneSchemaNotReady = errors.New("database schema is not ready; run a control-plane node to apply migrations before starting dataplane replicas")
	errDataPlaneNotInitialized = errors.New("server is not initialized; complete initial administrator setup on the control-plane node before starting dataplane replicas")
)

type dataPlaneApp interface {
	Handler() http.Handler
	StartupHTTPBinding() (server.HTTPBindingStartup, error)
	PublishHTTPBinding(address net.Addr, startup server.HTTPBindingStartup) error
	WithdrawHTTPBinding()
	HTTPConnectionContext(ctx context.Context, conn net.Conn) context.Context
	Close(ctx context.Context) error
}

type dataPlaneDeps struct {
	openPool                 func(ctx context.Context, url string) (*pgxpool.Pool, error)
	openPlaybackControlPool  func(ctx context.Context, data *pgxpool.Pool) (*pgxpool.Pool, error)
	closePool                func(pool *pgxpool.Pool)
	closePlaybackControlPool func(pool *pgxpool.Pool)
	verifySchemaReady        func(ctx context.Context, pool *pgxpool.Pool) error
	initIdentity             func(ctx context.Context, cfg config.Config, pool *pgxpool.Pool) (*identity.Store, bool, error)
	loadDashboardAssets      func(directory string) (fs.FS, error)
	newServer                func(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, playbackControlPool *pgxpool.Pool, users *identity.Store, logger *slog.Logger, version string, diag *diagnostics.Store, assets fs.FS) (dataPlaneApp, error)
	listen                   func(ctx context.Context, network, address string) (net.Listener, error)
}

func (d dataPlaneDeps) withDefaults() dataPlaneDeps {
	if d.openPool == nil {
		d.openPool = database.Open
	}
	if d.openPlaybackControlPool == nil {
		d.openPlaybackControlPool = database.OpenPlaybackControlFor
	}
	if d.closePool == nil {
		d.closePool = func(pool *pgxpool.Pool) {
			if pool != nil {
				pool.Close()
			}
		}
	}
	if d.closePlaybackControlPool == nil {
		d.closePlaybackControlPool = func(pool *pgxpool.Pool) {
			if pool != nil {
				pool.Close()
			}
		}
	}
	if d.verifySchemaReady == nil {
		d.verifySchemaReady = verifyDataPlaneSchemaReady
	}
	if d.initIdentity == nil {
		d.initIdentity = func(ctx context.Context, cfg config.Config, pool *pgxpool.Pool) (*identity.Store, bool, error) {
			vault := identity.NewApplicationKeyVault(cfg.APIKeyMasterKeyFile)
			users := identity.NewWithApplicationKeyVault(pool, vault)
			initialized, err := users.Initialized(ctx)
			if err != nil {
				return nil, false, err
			}
			return users, initialized, nil
		}
	}
	if d.loadDashboardAssets == nil {
		d.loadDashboardAssets = dashboardAssets
	}
	if d.newServer == nil {
		d.newServer = func(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, playbackControlPool *pgxpool.Pool, users *identity.Store, logger *slog.Logger, version string, diag *diagnostics.Store, assets fs.FS) (dataPlaneApp, error) {
			opts := []server.Option{
				server.WithDiagnostics(diag),
				server.WithPlaybackControlPool(playbackControlPool),
				server.WithBackgroundPreviewMetadataCache(5 * time.Minute),
			}
			if assets != nil {
				opts = append(opts, server.WithDashboardAssets(assets))
			}
			return server.New(ctx, cfg, pool, users, logger, version, opts...)
		}
	}
	if d.listen == nil {
		listen := net.ListenConfig{}
		d.listen = listen.Listen
	}
	return d
}

// verifyDataPlaneSchemaReady performs a read-only query against schema_migrations
// to confirm that a control-plane node has already initialized PostgreSQL. It
// never acquires the deployment lease or runs schema migrations.
func verifyDataPlaneSchemaReady(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return fmt.Errorf("%w: database pool is unavailable", errDataPlaneSchemaNotReady)
	}
	schemaVersion, err := database.SchemaVersion(ctx, pool)
	if err != nil {
		return fmt.Errorf("%w: %w", errDataPlaneSchemaNotReady, err)
	}
	if schemaVersion < 1 {
		return errDataPlaneSchemaNotReady
	}
	return nil
}

// dataPlaneRuntime owns the resources of a stateless dataplane replica. Unlike
// a control-plane generation, it never acquires the exclusive deployment lease,
// never runs migrations, and never initializes the recovery manager.
type dataPlaneRuntime struct {
	cfg                 config.Config
	deps                dataPlaneDeps
	pool                *pgxpool.Pool
	poolOpened          bool
	playbackControlPool *pgxpool.Pool
	playbackPoolOpened  bool
	app                 dataPlaneApp
	server              *http.Server
	listener            net.Listener
	ctx                 context.Context
	cancel              context.CancelFunc

	mu          sync.Mutex
	started     bool
	stopping    bool
	serveResult chan error
	serveDone   chan struct{}

	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
}

// prepareDataPlane initializes a stateless dataplane runtime without acquiring
// the deployment lease, running migrations, or initializing recovery management.
// Any partial startup failure cleans up all opened resources before returning.
func prepareDataPlane(ctx context.Context, cfg config.Config, logger *slog.Logger, diag *diagnostics.Store, version string, deps dataPlaneDeps) (prepared *dataPlaneRuntime, resultErr error) {
	if ctx == nil || logger == nil {
		return nil, errors.New("dataplane dependencies are invalid")
	}
	startupTimeout := cfg.StartupTimeout
	if startupTimeout == 0 {
		startupTimeout = 5 * time.Minute
	}
	if startupTimeout < time.Second || startupTimeout > 30*time.Minute {
		return nil, errors.New("dataplane startup timeout is invalid")
	}
	lifetime, cancelLifetime := context.WithCancel(ctx)
	dp := &dataPlaneRuntime{
		cfg:    cfg,
		deps:   deps.withDefaults(),
		ctx:    lifetime,
		cancel: cancelLifetime,
	}
	defer func() {
		if recover() != nil {
			prepared = nil
			resultErr = diagnostics.WithErrorClass(errors.New("dataplane startup failed unexpectedly"), "panic")
		}
		if prepared == nil {
			cleanup, cancel := context.WithTimeout(context.Background(), generationShutdownTimeout)
			defer cancel()
			resultErr = errors.Join(resultErr, dp.Close(cleanup))
		}
	}()

	startup, cancelStartup := context.WithTimeout(dp.ctx, startupTimeout)
	defer cancelStartup()
	if err := startup.Err(); err != nil {
		return nil, err
	}

	pool, err := dp.deps.openPool(startup, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("dataplane PostgreSQL connection failed: %w", err)
	}
	dp.pool = pool
	dp.poolOpened = true
	if err := startup.Err(); err != nil {
		return nil, err
	}

	playbackControlPool, err := dp.deps.openPlaybackControlPool(startup, dp.pool)
	if err != nil {
		return nil, fmt.Errorf("dataplane playback control pool unavailable: %w", err)
	}
	dp.playbackControlPool = playbackControlPool
	dp.playbackPoolOpened = true
	if err := startup.Err(); err != nil {
		return nil, err
	}

	if err := dp.deps.verifySchemaReady(startup, dp.pool); err != nil {
		return nil, err
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}

	users, initialized, err := dp.deps.initIdentity(startup, cfg, dp.pool)
	if err != nil {
		return nil, fmt.Errorf("dataplane administrator initialization state is unavailable: %w", err)
	}
	if !initialized {
		return nil, errDataPlaneNotInitialized
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}

	// Dashboard assets are optional on stateless dataplane replicas.
	var assets fs.FS
	if loaded, err := dp.deps.loadDashboardAssets(cfg.WebDirectory); err == nil {
		assets = loaded
	}

	app, err := dp.deps.newServer(startup, cfg, dp.pool, dp.playbackControlPool, users, logger, version, diag, assets)
	if err != nil {
		return nil, fmt.Errorf("dataplane server initialization failed: %w", err)
	}
	if app == nil {
		return nil, errors.New("dataplane server initialization returned nil application")
	}
	dp.app = app
	if err := startup.Err(); err != nil {
		return nil, err
	}

	binding, err := dp.app.StartupHTTPBinding()
	if err != nil {
		return nil, fmt.Errorf("dataplane HTTP startup binding is unavailable: %w", err)
	}
	dp.server = newHTTPServer(binding.Address(), dp.app.Handler(), logger)
	dp.server.BaseContext = func(net.Listener) context.Context { return dp.ctx }
	dp.server.ConnContext = dp.app.HTTPConnectionContext
	dp.listener, err = reserveGenerationHTTPBinding(startup, binding, dp.deps.listen, dp.app.PublishHTTPBinding)
	if err != nil {
		return nil, err
	}
	if err := startup.Err(); err != nil {
		return nil, err
	}
	return dp, nil
}

func (d *dataPlaneRuntime) Addr() net.Addr {
	if d == nil || d.listener == nil {
		return nil
	}
	return d.listener.Addr()
}

// Start begins serving HTTP on the reserved listener. It is safe to call more
// than once and never starts serving after Close has begun.
func (d *dataPlaneRuntime) Start() <-chan error {
	if d == nil {
		result := make(chan error, 1)
		result <- errors.New("dataplane runtime is unavailable")
		close(result)
		return result
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.serveResult != nil {
		return d.serveResult
	}
	d.serveResult, d.serveDone = make(chan error, 1), make(chan struct{})
	var err error
	switch {
	case d.stopping || d.server == nil || d.listener == nil:
		err = http.ErrServerClosed
	case d.ctx.Err() != nil:
		err = d.ctx.Err()
	}
	if err != nil {
		d.serveResult <- err
		close(d.serveResult)
		close(d.serveDone)
		return d.serveResult
	}
	d.started = true
	go func() {
		var serveErr error
		defer func() {
			if recover() != nil {
				serveErr = diagnostics.WithErrorClass(errors.New("HTTP dataplane stopped unexpectedly"), "panic")
			}
			d.serveResult <- serveErr
			close(d.serveResult)
			close(d.serveDone)
		}()
		serveErr = d.server.Serve(d.listener)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = generationError("HTTP generation listener failed", serveErr)
		}
	}()
	return d.serveResult
}

// Close performs bounded graceful shutdown in strict resource order:
// HTTP server Shutdown/Close -> listener Close -> app Close -> close both DB pools.
func (d *dataPlaneRuntime) Close(ctx context.Context) error {
	if d == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	d.closeOnce.Do(func() {
		d.closeDone = make(chan struct{})
		d.mu.Lock()
		d.stopping = true
		started, serveDone := d.started, d.serveDone
		d.mu.Unlock()
		go func() {
			defer close(d.closeDone)
			var result error
			if d.server != nil {
				shutdownCtx, cancelShutdown := context.WithTimeout(ctx, generationShutdownTimeout)
				result = errors.Join(result, generationCall("HTTP dataplane shutdown failed", func() error {
					return d.server.Shutdown(shutdownCtx)
				}))
				cancelShutdown()
				d.cancel()
				result = errors.Join(result, generationCall("HTTP dataplane connection close failed", d.server.Close))
			} else {
				d.cancel()
			}
			if d.listener != nil {
				result = errors.Join(result, generationCall("HTTP listener close failed", func() error {
					err := d.listener.Close()
					if errors.Is(err, net.ErrClosed) {
						return nil
					}
					return err
				}))
			}
			if started {
				<-serveDone
			}
			if d.app != nil {
				d.app.WithdrawHTTPBinding()
				result = errors.Join(result, generationCall("dataplane application cleanup failed", func() error {
					appCtx, cancelApp := context.WithTimeout(context.Background(), generationShutdownTimeout)
					defer cancelApp()
					return d.app.Close(appCtx)
				}))
			}
			if d.playbackPoolOpened {
				result = errors.Join(result, generationCall("playback control database pool cleanup failed", func() error {
					d.deps.closePlaybackControlPool(d.playbackControlPool)
					return nil
				}))
			}
			if d.poolOpened {
				result = errors.Join(result, generationCall("database pool cleanup failed", func() error {
					d.deps.closePool(d.pool)
					return nil
				}))
			}
			d.closeErr = result
		}()
	})
	return waitGenerationClose(ctx, d.closeDone, func() error { return d.closeErr })
}

func runDataPlane(ctx context.Context, cfg config.Config, logger *slog.Logger, diag *diagnostics.Store) error {
	return runDataPlaneWithDeps(ctx, cfg, logger, diag, version, dataPlaneDeps{})
}

func runDataPlaneWithDeps(ctx context.Context, cfg config.Config, logger *slog.Logger, diag *diagnostics.Store, ver string, deps dataPlaneDeps) error {
	dp, err := prepareDataPlane(ctx, cfg, logger, diag, ver, deps)
	if err != nil {
		return err
	}
	failure := dp.Start()
	logger.Info("server listening", "version", ver, "database", "postgresql", "node_role", cfg.NodeRole.Effective())
	select {
	case <-ctx.Done():
		closeCtx, cancel := context.WithTimeout(context.Background(), generationShutdownTimeout)
		defer cancel()
		return dp.Close(closeCtx)
	case err := <-failure:
		closeCtx, cancel := context.WithTimeout(context.Background(), generationShutdownTimeout)
		defer cancel()
		closeErr := dp.Close(closeCtx)
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			return errors.Join(errors.New("active HTTP dataplane stopped unexpectedly"), closeErr)
		}
		return errors.Join(err, closeErr)
	}
}
