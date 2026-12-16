package testutil

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/pg/pgtest"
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

// ResetCleanRoomDB creates a fresh isolated PostgreSQL 17 test database cloned
// from the migrated clean-room baseline template (parallel-safe across packages).
func ResetCleanRoomDB(t testing.TB, _ context.Context, _ string) *pgxpool.Pool {
	t.Helper()
	return pgtest.Open(t)
}

// OpenCleanRoomDBURL creates a fresh isolated PostgreSQL 17 test database cloned
// from the migrated clean-room baseline template and returns both pool and URL.
func OpenCleanRoomDBURL(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	return pgtest.OpenURL(t)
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

// RequireTantivyBin returns GOBY_SEARCH_BIN or a locally built cmd/goby-search
// binary, skipping the test when neither is available.
func RequireTantivyBin(t testing.TB) string {
	t.Helper()
	if env := strings.TrimSpace(os.Getenv("GOBY_SEARCH_BIN")); env != "" {
		return env
	}
	dir, err := os.Getwd()
	if err == nil {
		for {
			if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
				for _, rel := range []string{
					filepath.Join("cmd", "goby-search", "target", "release", "goby-search"),
					filepath.Join("cmd", "goby-search", "target", "debug", "goby-search"),
				} {
					candidate := filepath.Join(dir, rel)
					if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
						return candidate
					}
				}
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	t.Skip("set GOBY_SEARCH_BIN or build cmd/goby-search to run Tantivy integration tests")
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
