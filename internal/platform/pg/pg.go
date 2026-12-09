package pg

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

const (
	// DefaultForegroundConns is the default max connection count for the
	// latency-sensitive foreground API/playback pool.
	DefaultForegroundConns int32 = 24
	// DefaultBackgroundConns is the default max connection count for the
	// background jobs, ingest, and PGBus LISTEN pool.
	DefaultBackgroundConns int32 = 12
	// DefaultStatementTimeout bounds per-statement execution on the foreground pool.
	DefaultStatementTimeout = 15 * time.Second
	// DefaultIdleTxTimeout terminates abandoned open transactions.
	DefaultIdleTxTimeout = 30 * time.Second
)

// Config configures the isolated foreground and background PostgreSQL 17 pools
// required by RFC v1.2 (foreground API/playback vs. background jobs).
type Config struct {
	DatabaseURL      string
	ForegroundConns  int32
	BackgroundConns  int32
	SimpleProtocol   bool
	StatementTimeout time.Duration
	IdleTxTimeout    time.Duration
}

// DefaultConfig returns sensible defaults for a homogeneous goby node.
func DefaultConfig(databaseURL string) Config {
	return Config{
		DatabaseURL:      databaseURL,
		ForegroundConns:  DefaultForegroundConns,
		BackgroundConns:  DefaultBackgroundConns,
		SimpleProtocol:   false,
		StatementTimeout: DefaultStatementTimeout,
		IdleTxTimeout:    DefaultIdleTxTimeout,
	}
}

// Pools holds strictly isolated foreground (API/playback) and background (jobs/ingest)
// PostgreSQL connection pools so background scans never starve playback.
type Pools struct {
	Foreground *pgxpool.Pool
	Background *pgxpool.Pool
}

// Open initializes both isolated PostgreSQL 17 connection pools.
func Open(ctx context.Context, cfg Config) (*Pools, error) {
	if strings.TrimSpace(cfg.DatabaseURL) == "" {
		return nil, errors.New("pg: empty database URL")
	}
	if cfg.ForegroundConns <= 0 {
		cfg.ForegroundConns = DefaultForegroundConns
	}
	if cfg.BackgroundConns <= 0 {
		cfg.BackgroundConns = DefaultBackgroundConns
	}
	if cfg.StatementTimeout <= 0 {
		cfg.StatementTimeout = DefaultStatementTimeout
	}
	if cfg.IdleTxTimeout <= 0 {
		cfg.IdleTxTimeout = DefaultIdleTxTimeout
	}

	fg, err := openPool(ctx, cfg.DatabaseURL, cfg.ForegroundConns, cfg.StatementTimeout, cfg.IdleTxTimeout, "goby-fg", cfg.SimpleProtocol)
	if err != nil {
		return nil, fmt.Errorf("open foreground pool: %w", err)
	}
	bg, err := openPool(ctx, cfg.DatabaseURL, cfg.BackgroundConns, cfg.StatementTimeout*2, cfg.IdleTxTimeout, "goby-bg", cfg.SimpleProtocol)
	if err != nil {
		fg.Close()
		return nil, fmt.Errorf("open background pool: %w", err)
	}
	return &Pools{Foreground: fg, Background: bg}, nil
}

// Close closes both connection pools.
func (p *Pools) Close() {
	if p == nil {
		return
	}
	if p.Background != nil {
		p.Background.Close()
	}
	if p.Foreground != nil {
		p.Foreground.Close()
	}
}

func buildPoolConfig(url string, maxConns int32, stmtTimeout, idleTxTimeout time.Duration, appName string, simpleProtocol bool) (*pgxpool.Config, error) {
	pcfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	pcfg.MaxConns = maxConns
	pcfg.MinConns = 1
	if simpleProtocol {
		pcfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	} else {
		pcfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
	}
	if pcfg.ConnConfig.RuntimeParams == nil {
		pcfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	pcfg.ConnConfig.RuntimeParams["application_name"] = appName
	pcfg.ConnConfig.RuntimeParams["jit"] = "off"
	pcfg.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(stmtTimeout.Milliseconds(), 10)
	pcfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = strconv.FormatInt(idleTxTimeout.Milliseconds(), 10)
	return pcfg, nil
}

func openPool(ctx context.Context, url string, maxConns int32, stmtTimeout, idleTxTimeout time.Duration, appName string, simpleProtocol bool) (*pgxpool.Pool, error) {
	pcfg, err := buildPoolConfig(url, maxConns, stmtTimeout, idleTxTimeout, appName, simpleProtocol)
	if err != nil {
		return nil, err
	}
	return pgxpool.NewWithConfig(ctx, pcfg)
}

// Migration represents one embedded SQL schema migration.
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// LoadMigrations parses and returns all embedded migrations in ascending version order.
func LoadMigrations() ([]Migration, error) {
	entries, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		parts := strings.SplitN(entry.Name(), "_", 2)
		if len(parts) < 2 {
			return nil, fmt.Errorf("pg: invalid migration filename %q", entry.Name())
		}
		ver, err := strconv.Atoi(parts[0])
		if err != nil || ver <= 0 {
			return nil, fmt.Errorf("pg: invalid migration version in %q", entry.Name())
		}
		raw, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, Migration{
			Version: ver,
			Name:    entry.Name(),
			SQL:     string(raw),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// Migrate applies all pending clean-room schema migrations idempotently under a
// PostgreSQL transaction-scoped advisory lock so homogeneous nodes racing at
// startup coordinate safely without a dedicated leader process.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("pg: nil pool")
	}
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	const migrationLockKey int64 = 0x676f6279_6d696772 // "gobymigr"

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS goby_schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := tx.Query(ctx, "SELECT version FROM goby_schema_migrations")
	if err != nil {
		return err
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return err
		}
		applied[v] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	for _, m := range migrations {
		if applied[m.Version] {
			continue
		}
		if _, err := tx.Exec(ctx, m.SQL); err != nil {
			return fmt.Errorf("apply migration %s: %w", m.Name, err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO goby_schema_migrations (version) VALUES ($1)", m.Version); err != nil {
			return fmt.Errorf("record migration %s: %w", m.Name, err)
		}
	}
	return tx.Commit(ctx)
}
