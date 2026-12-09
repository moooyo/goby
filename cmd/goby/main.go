//go:build linux

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/diagnostics"
)

var version = "0.1.0-dev"

var errCLIInput = errors.New("invalid command; use goby --help")

const cliHelp = `Goby media server

Usage:
  goby [serve]          Start the Goby media server (default)
  goby --help           Show this help message
  goby --version        Show version information

Configuration is supplied through environment variables (for example
GOBY_DATABASE_URL, GOBY_LISTEN, GOBY_NODE_ROLE). Portable application-state
backups and restores are available via /admin/v1/logical-backups/*; full
PostgreSQL disaster recovery uses standard PostgreSQL tooling.
`

func main() {
	fallback := slog.NewJSONHandler(os.Stdout, nil)
	defer func() {
		if recover() != nil {
			// Never allow an unexpected process panic to print its payload or stack.
			slog.New(diagnostics.NewHandler(nil, fallback)).Error("server stopped", "error_class", "panic")
			os.Exit(1)
		}
	}()
	if err := run(fallback); err != nil {
		os.Exit(1)
	}
}

// Static help and version output are available before any service configuration
// or storage opens.
func runCLIHelp(args []string) (bool, error) {
	if len(args) == 1 {
		switch args[0] {
		case "help", "--help", "-h":
			_, err := io.WriteString(os.Stdout, cliHelp)
			return true, err
		case "version", "--version", "-v":
			_, err := fmt.Fprintf(os.Stdout, "goby %s\n", version)
			return true, err
		}
	}
	return false, nil
}

func validateServeArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	if args[0] == "serve" && len(args) == 1 {
		return nil
	}
	if flag.Lookup("test.v") != nil && strings.HasPrefix(args[0], "-test.") {
		return nil
	}
	return errCLIInput
}

func safeCLIError(err error) error {
	for _, safe := range []error{errCLIInput, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, safe) {
			return safe
		}
	}
	return errors.New("command did not complete")
}

func run(fallback slog.Handler) (runErr error) {
	bootstrapLogger := slog.New(diagnostics.NewHandler(nil, fallback))
	logger := bootstrapLogger
	slog.SetDefault(logger)
	var diagnosticStore *diagnostics.Store
	var shutdownStarted time.Time
	var cliHandled bool
	defer func() {
		if recover() != nil {
			runErr = diagnostics.WithErrorClass(errors.New("server stopped unexpectedly"), "panic")
		}
		if !cliHandled {
			if runErr != nil {
				logger.Error("server stopped", "error", runErr)
			} else if !shutdownStarted.IsZero() {
				logger.Info("server shutdown completed", "duration_ms", time.Since(shutdownStarted).Milliseconds())
			} else {
				logger.Info("server stopped")
			}
		}
		slog.SetDefault(bootstrapLogger)
		if diagnosticStore != nil {
			if err := diagnosticStore.Close(); err != nil {
				bootstrapLogger.Error("background work did not close cleanly", "error", err)
				runErr = errors.Join(runErr, err)
			}
		}
	}()
	var err error
	cliHandled, err = runCLIHelp(os.Args[1:])
	if cliHandled {
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, safeCLIError(err))
		}
		return err
	}
	if err := validateServeArgs(os.Args[1:]); err != nil {
		cliHandled = true
		_, _ = fmt.Fprintln(os.Stderr, safeCLIError(err))
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	diagnosticStore, err = diagnostics.Open(cfg.Diagnostics)
	if err != nil {
		return err
	}
	logger = slog.New(diagnostics.NewHandler(diagnosticStore, fallback))
	slog.SetDefault(logger)
	if cfg.NodeRole.Effective() == config.NodeRoleDataPlane {
		logger.Info("server starting in stateless dataplane mode", "version", version, "node_role", cfg.NodeRole.Effective())
		if err := runDataPlane(ctx, cfg, logger, diagnosticStore); err != nil {
			if ctx.Err() != nil && errors.Is(err, context.Canceled) {
				shutdownStarted = time.Now()
				return nil
			}
			return err
		}
		shutdownStarted = time.Now()
		return nil
	}
	logger.Info("server starting", "version", version, "database", "postgresql")
	owned := &generationOwner{generations: make(map[*generation]bool)}
	defer func() { runErr = errors.Join(runErr, owned.Close()) }()
	if err := runGenerationLoop(ctx, cfg, owned, logger, diagnosticStore); err != nil {
		if ctx.Err() == nil {
			return err
		}
		// A signal cancels this process, while a lost database lease cancels
		// only its active generation.
		shutdownStarted = time.Now()
		return nil
	}
	shutdownStarted = time.Now()
	return nil
}

// generationOwner tracks active and partial-startup generations so the final
// process cleanup always drains workers, pools, and leases before diagnostics
// close.
type generationOwner struct {
	generations map[*generation]bool
	prepareFn   func(ctx context.Context, cfg config.Config, logger *slog.Logger, diag *diagnostics.Store, version string) (*generation, error)
}

func (o *generationOwner) add(g *generation) {
	if g != nil {
		o.generations[g] = true
	}
}

func (o *generationOwner) close(g *generation, allowForcedHTTP bool) error {
	if g == nil {
		return nil
	}
	bounded, cancel := context.WithTimeout(context.Background(), generationShutdownTimeout)
	_ = g.Close(bounded)
	cancel()
	err := g.Close(context.Background())
	delete(o.generations, g)
	if allowForcedHTTP && g.stopResourceErr == nil &&
		(g.stopGraceErr == nil || errors.Is(g.stopGraceErr, context.DeadlineExceeded) || errors.Is(g.stopGraceErr, context.Canceled)) {
		return g.resourceCloseErr
	}
	return err
}

func (o *generationOwner) Close() error {
	for g := range o.generations {
		g.cancel()
	}
	var result error
	for g := range o.generations {
		result = errors.Join(result, o.close(g, false))
	}
	return result
}

func (o *generationOwner) prepare(ctx context.Context, cfg config.Config, logger *slog.Logger, diag *diagnostics.Store) (*generation, error) {
	fn := o.prepareFn
	if fn == nil {
		fn = prepareGeneration
	}
	g, err := fn(ctx, cfg, logger, diag, version)
	o.add(g)
	return g, err
}

func runGenerationLoop(ctx context.Context, cfg config.Config, owned *generationOwner, logger *slog.Logger, diag *diagnostics.Store) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		g, err := owned.prepare(ctx, cfg, logger, diag)
		if err != nil {
			return errors.Join(err, owned.close(g, true))
		}
		failure := g.Start()
		logger.Info("server listening", "version", version, "database", "postgresql")
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.restartRequests:
			if err := owned.close(g, true); err != nil {
				return generationError("administrator restart could not close the active generation", err)
			}
			logger.Info("administrator restart rebuilding application generation")
			continue
		case <-g.ctx.Done():
			if !g.leaseProtected() {
				return g.failureError(generationLeaseError())
			}
			return g.failureError(errors.New("active application generation stopped"))
		case err := <-failure:
			if err == nil || errors.Is(err, http.ErrServerClosed) {
				return errors.New("active HTTP generation stopped unexpectedly")
			}
			return err
		}
	}
}

func newHTTPServer(address string, handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Addr: address, Handler: handler, ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelError),
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20,
	}
}
