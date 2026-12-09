package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/diagnostics"
)

func TestRunSanitizesBootstrapFailuresAndDefaultLogging(t *testing.T) {
	previousLogger := slog.Default()
	previousOutput, previousFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		slog.SetDefault(previousLogger)
		log.SetOutput(previousOutput)
		log.SetFlags(previousFlags)
	})
	const secret = "bootstrap-secret-postgres://user:password@private.invalid/media"
	t.Setenv("GOBY_TRUSTED_PROXIES", secret)
	var output bytes.Buffer
	if err := run(slog.NewJSONHandler(&output, nil)); err == nil {
		t.Fatal("run accepted invalid configuration")
	}
	records := readProcessLogRecords(t, output.String())
	if len(records) != 1 || records[0]["event"] != "server.stopped" || records[0]["level"] != "ERROR" {
		t.Fatalf("expected one bootstrap failure event, got %#v", records)
	}
	if records[0]["error_class"] != "unclassified" {
		t.Fatalf("expected a classified error without its text, got %#v", records[0])
	}
	slog.Error(secret, "error", errors.New(secret), "address", secret)
	log.Printf("library failure: %s", secret)
	records = readProcessLogRecords(t, output.String())
	if len(records) != 3 {
		t.Fatalf("expected bootstrap and two default logger events, got %#v", records)
	}
	for _, record := range records[1:] {
		if record["event"] != "unclassified" || record["msg"] != "unclassified event" {
			t.Fatalf("default logger retained a dynamic message: %#v", record)
		}
		if _, present := record["error"]; present {
			t.Fatalf("default logger retained a raw error: %#v", record)
		}
	}
	if strings.Contains(output.String(), secret) {
		t.Fatal("bootstrap or default logging exposed configuration data")
	}
}

func TestHTTPServerErrorLogSanitizesFormattedMessages(t *testing.T) {
	const secret = "private-client.invalid/private/media?api_key=secret"
	var output bytes.Buffer
	logger := slog.New(diagnostics.NewHandler(nil, slog.NewJSONHandler(&output, nil)))
	srv := newHTTPServer(secret, http.NotFoundHandler(), logger)
	if srv.ErrorLog == nil {
		t.Fatal("HTTP server is missing its safe error logger")
	}
	srv.ErrorLog.Printf("http: panic serving %s: %s", secret, secret)
	records := readProcessLogRecords(t, output.String())
	if len(records) != 1 || records[0]["event"] != "unclassified" || records[0]["msg"] != "unclassified event" || records[0]["level"] != "ERROR" {
		t.Fatalf("HTTP server error log was not sanitized: %#v", records)
	}
	if strings.Contains(output.String(), secret) {
		t.Fatal("HTTP server error log exposed a formatted message")
	}
}

func TestStoppedDiagnosticsRetainSafeGenerationFailureClasses(t *testing.T) {
	const secret = "postgres://private-user:private-password@private.invalid/private-path"
	listener := &net.OpError{Op: secret, Net: secret, Err: &os.SyscallError{Syscall: secret, Err: syscall.EADDRINUSE}}
	tests := []struct {
		name  string
		err   error
		class string
	}{
		{"lease lost", generationLeaseError(), "database_lease_unavailable"},
		{"lease busy", generationError("fixed ownership stage", fmt.Errorf("%s: %w", secret, database.ErrLeaseBusy)), "database_lease_busy"},
		{"panic", generationCall("fixed cleanup stage", func() error { panic(secret) }), "panic"},
		{"listener address", generationError("HTTP listener reservation failed", listener), "address_in_use"},
		{"listener startup", generationError("HTTP listener reservation failed", errors.New(secret)), "listener_start_failed"},
		{"listener serving", generationError("HTTP generation listener failed", errors.New(secret)), "listener_failed"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := slog.New(diagnostics.NewHandler(nil, slog.NewJSONHandler(&output, nil)))
			logger.Error("server stopped", "error", errors.Join(test.err, errors.New(secret)))
			records := readProcessLogRecords(t, output.String())
			if len(records) != 1 || records[0]["event"] != "server.stopped" || records[0]["level"] != "ERROR" || records[0]["error_class"] != test.class {
				t.Fatal("the final process event lost its safe exit class")
			}
			if strings.Contains(output.String(), secret) || strings.Contains(output.String(), "fixed cleanup stage") {
				t.Fatal("the final process event exposed error, panic, or stage text")
			}
		})
	}
}

func TestRunGenerationLoopAdministratorRestartAndShutdown(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var builds atomic.Int32
	var listeners []*generationTestListener
	prepared := make(chan *generation, 2)

	owned := &generationOwner{
		generations: make(map[*generation]bool),
		prepareFn: func(pctx context.Context, _ config.Config, log *slog.Logger, _ *diagnostics.Store, _ string) (*generation, error) {
			builds.Add(1)
			l := newGenerationTestListener(false)
			listeners = append(listeners, l)
			gctx, gcancel := context.WithCancel(pctx)
			g := &generation{
				ctx:             gctx,
				cancel:          gcancel,
				listener:        l,
				server:          newHTTPServer("127.0.0.1:12345", http.NotFoundHandler(), log),
				restartRequests: make(chan struct{}, 1),
				leaseCheck:      func() bool { return true },
			}
			prepared <- g
			return g, nil
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- runGenerationLoop(ctx, config.Config{}, owned, logger, nil)
	}()

	var first *generation
	select {
	case first = <-prepared:
	case <-time.After(2 * time.Second):
		t.Fatal("first generation was not prepared")
	}

	first.requestAdministratorRestart()

	select {
	case <-prepared:
	case <-time.After(2 * time.Second):
		t.Fatal("administrator restart did not rebuild the generation")
	}
	select {
	case <-listeners[0].closed:
	default:
		t.Fatal("first generation listener was not closed before rebuild")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on shutdown, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("generation loop did not stop on context cancellation")
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("owned.Close failed: %v", err)
	}
	if builds.Load() != 2 {
		t.Fatalf("expected 2 generation builds, got %d", builds.Load())
	}
	select {
	case <-listeners[1].closed:
	default:
		t.Fatal("second generation listener was not closed by owned.Close")
	}
}

func TestRunGenerationLoopStopsOnLeaseLoss(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var leased atomic.Bool
	leased.Store(true)
	prepared := make(chan *generation, 1)

	owned := &generationOwner{
		generations: make(map[*generation]bool),
		prepareFn: func(pctx context.Context, _ config.Config, log *slog.Logger, _ *diagnostics.Store, _ string) (*generation, error) {
			gctx, gcancel := context.WithCancel(pctx)
			g := &generation{
				ctx:             gctx,
				cancel:          gcancel,
				listener:        newGenerationTestListener(false),
				server:          newHTTPServer("127.0.0.1:12345", http.NotFoundHandler(), log),
				restartRequests: make(chan struct{}, 1),
				leaseCheck:      leased.Load,
			}
			prepared <- g
			return g, nil
		},
	}

	done := make(chan error, 1)
	go func() {
		done <- runGenerationLoop(context.Background(), config.Config{}, owned, logger, nil)
	}()

	g := <-prepared
	leased.Store(false)
	g.cancel()

	select {
	case err := <-done:
		if !errors.Is(err, database.ErrLeaseUnavailable) || diagnostics.ErrorClass(err) != "database_lease_unavailable" {
			t.Fatalf("expected lease unavailable error, got %v (class=%s)", err, diagnostics.ErrorClass(err))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("generation loop did not stop on lease loss")
	}
	if err := owned.Close(); err != nil {
		t.Fatalf("owned.Close failed: %v", err)
	}
}

func readProcessLogRecords(t *testing.T, output string) []map[string]any {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(output))
	var records []map[string]any
	for {
		var record map[string]any
		if err := decoder.Decode(&record); err == io.EOF {
			return records
		} else if err != nil {
			t.Fatalf("decode process log: %v", err)
		}
		records = append(records, record)
	}
}
