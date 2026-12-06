// Package database configures PostgreSQL connections and applies schema migrations.
package database

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const migrationLockID int64 = 4919415424202458190

const maxMigrationDuration = 30 * time.Minute

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Open creates a bounded pool and verifies that PostgreSQL is reachable.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	return openPool(ctx, url, DataMaxConns, "goby")
}

func openPool(ctx context.Context, url string, maxConns int32, application string) (*pgxpool.Pool, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("database URL is required")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		// Do not include the URL or parser error, which may contain credentials.
		return nil, errors.New("invalid database connection configuration")
	}
	config.MaxConns = maxConns
	config.MinConns = 1
	config.MaxConnLifetime = 15 * time.Minute
	config.MaxConnLifetimeJitter = 2 * time.Minute
	config.MaxConnIdleTime = 15 * time.Second
	config.HealthCheckPeriod = 10 * time.Second
	config.ConnConfig.ConnectTimeout = 5 * time.Second
	config.ConnConfig.RuntimeParams["application_name"] = application
	config.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	config.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	// Reuse type descriptions without retaining unbounded server-side query plans.
	// Parameter type inference is required by callers that pass []byte as JSON.
	// Preserve an explicit opt-out from the driver's description cache, and bound
	// per-connection prepared statement retention so PG backend memory stays low.
	config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheDescribe
	if config.ConnConfig.DescriptionCacheCapacity <= 0 {
		config.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
	}
	if config.ConnConfig.StatementCacheCapacity > 32 {
		config.ConnConfig.StatementCacheCapacity = 32
	}
	// Repeated JIT compilation of wide catalog projections adds latency and
	// private backend memory. Apply this policy to every Goby session at startup.
	config.ConnConfig.RuntimeParams["jit"] = "off"

	return openConfiguredPool(ctx, config)
}

func openConfiguredPool(ctx context.Context, config *pgxpool.Config) (*pgxpool.Pool, error) {
	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(connectCtx, config)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	return pool, nil
}

type migration struct {
	version int64
	name    string
	sql     string
	sha256  string
}

var (
	embeddedMigrationsOnce sync.Once
	embeddedMigrations     []migration
	embeddedMigrationsErr  error
)

func migrations() ([]migration, error) {
	embeddedMigrationsOnce.Do(func() {
		embeddedMigrations, embeddedMigrationsErr = readMigrations(migrationFiles)
	})
	return embeddedMigrations, embeddedMigrationsErr
}

func readMigrations(source fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(source, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	result := make([]migration, 0, len(entries))
	seen := make(map[int64]bool, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		version, err := strconv.ParseInt(prefix, 10, 64)
		if !ok || err != nil || version < 1 || seen[version] {
			return nil, fmt.Errorf("invalid migration filename: %s", entry.Name())
		}
		seen[version] = true
		content, err := fs.ReadFile(source, "migrations/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %s: %w", entry.Name(), err)
		}
		result = append(result, migration{version: version, name: entry.Name(), sql: string(content)})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].version < result[j].version })
	if err := validatePublishedMigrations(result); err != nil {
		return nil, err
	}
	return result, nil
}

// Migrate atomically applies embedded migrations under a PostgreSQL advisory lock.
// Concurrent server startups serialize before inspecting or modifying the schema.
// The caller's deadline is capped at 30 minutes, including lock acquisition.
// Embedded SQL must match the published manifest, and existing history must be
// its contiguous prefix. Historical rows do not attest to executed SQL bytes.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("database pool is required")
	}
	ctx, cancel := context.WithTimeout(ctx, maxMigrationDuration)
	defer cancel()
	available, err := migrations()
	if err != nil {
		return err
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return fmt.Errorf("begin schema migration: %w", err)
	}
	defer Rollback(tx)
	// Data backfills may exceed the ordinary pool statement timeout. SET LOCAL
	// limits this exception to the transaction; the context still bounds every
	// query and lock wait, and COMMIT or ROLLBACK restores connection settings.
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return fmt.Errorf("configure migration transaction timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockID); err != nil {
		return fmt.Errorf("lock schema migrations: %w", err)
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version bigint PRIMARY KEY,
		name text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("create migration history: %w", err)
	}
	rows, err := tx.Query(ctx, "SELECT version, name FROM schema_migrations ORDER BY version")
	if err != nil {
		return fmt.Errorf("read migration history: %w", err)
	}
	applied := 0
	for rows.Next() {
		var version int64
		var name string
		if err := rows.Scan(&version, &name); err != nil {
			rows.Close()
			return fmt.Errorf("scan migration history: %w", err)
		}
		if version < 1 || version > available[len(available)-1].version || applied >= len(available) {
			rows.Close()
			return fmt.Errorf("database migration %d is unsupported by this server", version)
		}
		if version != available[applied].version {
			rows.Close()
			return fmt.Errorf("database migration history is not a contiguous published prefix: expected version %d, found %d", available[applied].version, version)
		}
		if name != available[applied].name {
			rows.Close()
			return fmt.Errorf("migration %d has an unexpected filename", version)
		}
		applied++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read migration history: %w", err)
	}
	for _, item := range available[applied:] {
		if err := beforeMigration(ctx, tx, item.version); err != nil {
			return fmt.Errorf("prepare migration %s: %w", item.name, err)
		}
		if _, err := tx.Exec(ctx, item.sql); err != nil {
			return fmt.Errorf("apply migration %s: %w", item.name, err)
		}
		if err := afterMigration(ctx, tx, item.version); err != nil {
			return fmt.Errorf("validate migration %s: %w", item.name, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version, name) VALUES ($1, $2)", item.version, item.name); err != nil {
			return fmt.Errorf("record migration %s: %w", item.name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit schema migrations: %w", err)
	}
	return nil
}

// SchemaVersion returns the highest applied migration for readiness checks.
func SchemaVersion(ctx context.Context, pool *pgxpool.Pool) (int64, error) {
	var version int64
	if err := pool.QueryRow(ctx, "SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&version); err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	return version, nil
}

// Rollback aborts a transaction with a bounded timeout, ignoring any error
// (such as pgx.ErrTxClosed after a preceding Commit).
func Rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
