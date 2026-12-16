package testutil

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/pg"
)

// RequirePG17TestURL returns GOBY_PG17_TEST_URL or skips the test when unset.
func RequirePG17TestURL(t testing.TB) string {
	t.Helper()
	u := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if u == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run real PostgreSQL 17 integration and scale benchmarks")
	}
	return u
}

// ResetCleanRoomDB opens a pgxpool against dbURL, drops and recreates the public
// schema, and runs all clean-room SQL migrations.
func ResetCleanRoomDB(t testing.TB, ctx context.Context, dbURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		pool.Close()
		t.Fatalf("reset schema: %v", err)
	}
	if err := pg.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("pg.Migrate: %v", err)
	}
	return pool
}

// FindCPUWorkerBin locates a compiled Rust CPU worker binary via environment variables.
func FindCPUWorkerBin() string {
	for _, key := range []string{"GOBY_CPU_WORKER_BIN", "GOBY_TEST_CPU_WORKER_BIN", "GOBY_CPU_HELPER_BIN"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// StartRustRemuxEngine boots a resident Rust CPU worker pool and returns a
// *media.RustRemuxEngine registered for automatic t.Cleanup shutdown.
func StartRustRemuxEngine(t testing.TB, ctx context.Context) *media.RustRemuxEngine {
	t.Helper()
	workerBin := FindCPUWorkerBin()
	if workerBin == "" {
		t.Skip("GOBY_CPU_WORKER_BIN not set; skipping real Rust remux worker test")
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin:        workerBin,
		Lane:             helperwire.LaneInteractive,
		PoolSize:         1,
		MaxJobsPerHelper: 256,
		Logger:           slog.Default(),
		AcquireWait:      5 * time.Second,
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	return media.NewRustRemuxEngine(pool)
}
