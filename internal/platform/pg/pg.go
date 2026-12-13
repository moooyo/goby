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
	// background jobs, ingest, and maintenance pool.
	DefaultBackgroundConns int32 = 12
	// DefaultDirectConns is the default max connection count for the dedicated
	// session-mode pool used by LISTEN/NOTIFY, migrations, and advisory locks
	// when DirectDatabaseURL differs from DatabaseURL (e.g. bypassing PgBouncer).
	DefaultDirectConns int32 = 6
	// DefaultStatementTimeout bounds per-statement execution on the foreground pool.
	DefaultStatementTimeout = 15 * time.Second
	// DefaultIdleTxTimeout terminates abandoned open transactions.
	DefaultIdleTxTimeout = 30 * time.Second
)

// Config configures the isolated foreground, background, and optional direct
// session-mode PostgreSQL 17 pools required by RFC v1.2.
type Config struct {
	DatabaseURL       string
	DirectDatabaseURL string
	ForegroundConns   int32
	BackgroundConns   int32
	DirectConns       int32
	SimpleProtocol    bool
	StatementTimeout  time.Duration
	IdleTxTimeout     time.Duration
}

// DefaultConfig returns sensible defaults for a homogeneous goby node.
func DefaultConfig(databaseURL string) Config {
	return Config{
		DatabaseURL:       databaseURL,
		DirectDatabaseURL: databaseURL,
		ForegroundConns:   DefaultForegroundConns,
		BackgroundConns:   DefaultBackgroundConns,
		DirectConns:       DefaultDirectConns,
		SimpleProtocol:    false,
		StatementTimeout:  DefaultStatementTimeout,
		IdleTxTimeout:     DefaultIdleTxTimeout,
	}
}

// EffectiveDirectURL returns DirectDatabaseURL when set, otherwise DatabaseURL.
func (c Config) EffectiveDirectURL() string {
	if direct := strings.TrimSpace(c.DirectDatabaseURL); direct != "" {
		return direct
	}
	return strings.TrimSpace(c.DatabaseURL)
}

// UsesDistinctDirectPool reports whether DirectDatabaseURL is explicitly set to
// a different DSN than DatabaseURL and therefore requires a dedicated session-mode pool.
func (c Config) UsesDistinctDirectPool() bool {
	direct := strings.TrimSpace(c.DirectDatabaseURL)
	return direct != "" && direct != strings.TrimSpace(c.DatabaseURL)
}

// Pools holds strictly isolated foreground (API/playback), background (jobs/ingest),
// and direct session-mode (LISTEN/NOTIFY, migrations, advisory locks) PostgreSQL
// connection pools so background scans never starve playback and transaction-mode
// poolers (PgBouncer) never break session-level features.
type Pools struct {
	Foreground *pgxpool.Pool
	Background *pgxpool.Pool
	Direct     *pgxpool.Pool
}

// DirectPool returns the dedicated Direct session-mode pool when present,
// falling back to Background (and then Foreground) for tests that construct
// Pools manually without Direct.
func (p *Pools) DirectPool() *pgxpool.Pool {
	if p == nil {
		return nil
	}
	if p.Direct != nil {
		return p.Direct
	}
	if p.Background != nil {
		return p.Background
	}
	return p.Foreground
}

// PoolStats captures point-in-time connection statistics for one named PG pool.
type PoolStats struct {
	Pool          string
	AcquiredConns int32
	IdleConns     int32
	TotalConns    int32
	MaxConns      int32
}

// Stats returns point-in-time connection statistics for each distinct pool
// ("foreground", "background", and "direct" when distinct).
func (p *Pools) Stats() []PoolStats {
	if p == nil {
		return nil
	}
	out := make([]PoolStats, 0, 2)
	if p.Foreground != nil {
		st := p.Foreground.Stat()
		out = append(out, PoolStats{
			Pool:          "foreground",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	if p.Background != nil {
		st := p.Background.Stat()
		out = append(out, PoolStats{
			Pool:          "background",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	if p.Direct != nil && p.Direct != p.Background && p.Direct != p.Foreground {
		st := p.Direct.Stat()
		out = append(out, PoolStats{
			Pool:          "direct",
			AcquiredConns: st.AcquiredConns(),
			IdleConns:     st.IdleConns(),
			TotalConns:    st.TotalConns(),
			MaxConns:      st.MaxConns(),
		})
	}
	return out
}

// WithAdvisoryLock executes fn while holding a PostgreSQL session advisory lock
// keyed by lockKey on the direct session-mode pool (falling back to Background
// or Foreground when Direct is unset). When p or its direct pool is nil, fn is
// executed directly without locking.
func (p *Pools) WithAdvisoryLock(ctx context.Context, lockKey int64, fn func(context.Context) error) error {
	pool := p.DirectPool()
	if pool == nil {
		return fn(ctx)
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("pg: advisory lock acquire: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockKey); err != nil {
		return fmt.Errorf("pg: acquire advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockKey)
	}()
	return fn(ctx)
}

// Open initializes isolated PostgreSQL 17 connection pools. When DirectDatabaseURL
// differs from DatabaseURL, a dedicated session-mode Direct pool is opened with
// SimpleProtocol disabled; otherwise Direct cleanly shares the Background pool.
func Open(ctx context.Context, cfg Config) (*Pools, error) {
	dbURL := strings.TrimSpace(cfg.DatabaseURL)
	if dbURL == "" {
		return nil, errors.New("pg: empty database URL")
	}
	if cfg.ForegroundConns <= 0 {
		cfg.ForegroundConns = DefaultForegroundConns
	}
	if cfg.BackgroundConns <= 0 {
		cfg.BackgroundConns = DefaultBackgroundConns
	}
	if cfg.DirectConns <= 0 {
		cfg.DirectConns = DefaultDirectConns
	}
	if cfg.StatementTimeout <= 0 {
		cfg.StatementTimeout = DefaultStatementTimeout
	}
	if cfg.IdleTxTimeout <= 0 {
		cfg.IdleTxTimeout = DefaultIdleTxTimeout
	}

	fg, err := openPool(ctx, dbURL, cfg.ForegroundConns, cfg.StatementTimeout, cfg.IdleTxTimeout, "goby-fg", cfg.SimpleProtocol)
	if err != nil {
		return nil, fmt.Errorf("open foreground pool: %w", err)
	}
	bg, err := openPool(ctx, dbURL, cfg.BackgroundConns, cfg.StatementTimeout*2, cfg.IdleTxTimeout, "goby-bg", cfg.SimpleProtocol)
	if err != nil {
		fg.Close()
		return nil, fmt.Errorf("open background pool: %w", err)
	}
	direct := bg
	if cfg.UsesDistinctDirectPool() {
		directCfg, err := buildDirectPoolConfig(cfg)
		if err != nil {
			bg.Close()
			fg.Close()
			return nil, fmt.Errorf("open direct pool: %w", err)
		}
		direct, err = pgxpool.NewWithConfig(ctx, directCfg)
		if err != nil {
			bg.Close()
			fg.Close()
			return nil, fmt.Errorf("open direct pool: %w", err)
		}
	}
	return &Pools{Foreground: fg, Background: bg, Direct: direct}, nil
}

// Close closes all distinct connection pools without double-closing shared handles.
func (p *Pools) Close() {
	if p == nil {
		return
	}
	if p.Direct != nil && p.Direct != p.Background && p.Direct != p.Foreground {
		p.Direct.Close()
	}
	if p.Background != nil {
		p.Background.Close()
	}
	if p.Foreground != nil && p.Foreground != p.Background {
		p.Foreground.Close()
	}
}

func buildDirectPoolConfig(cfg Config) (*pgxpool.Config, error) {
	directConns := cfg.DirectConns
	if directConns <= 0 {
		directConns = DefaultDirectConns
	}
	stmtTimeout := cfg.StatementTimeout
	if stmtTimeout <= 0 {
		stmtTimeout = DefaultStatementTimeout
	}
	idleTxTimeout := cfg.IdleTxTimeout
	if idleTxTimeout <= 0 {
		idleTxTimeout = DefaultIdleTxTimeout
	}
	// Session-mode direct pool always uses statement caching (SimpleProtocol=false).
	return buildPoolConfig(cfg.EffectiveDirectURL(), directConns, stmtTimeout*2, idleTxTimeout, "goby-direct", false)
}

func buildPoolConfig(url string, maxConns int32, stmtTimeout, idleTxTimeout time.Duration, appName string, simpleProtocol bool) (*pgxpool.Config, error) {
	pcfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	pcfg.MaxConns = maxConns
	pcfg.MinConns = 0
	pcfg.MaxConnIdleTime = 2 * time.Minute
	pcfg.HealthCheckPeriod = 30 * time.Second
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
// session-level PostgreSQL advisory lock on a dedicated connection with
// statement_timeout disabled so large backfills never fail under the 15s
// foreground timeout. Each pending migration executes in its own transaction.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("pg: nil pool")
	}
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	const migrationLockKey int64 = 0x676f6279_6d696772 // "gobymigr"

	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire migration connection: %w", err)
	}
	var (
		timeoutDisabled bool
		lockHeld        bool
	)
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		dirty := false
		if lockHeld {
			if _, unlockErr := conn.Exec(cleanCtx, "SELECT pg_advisory_unlock($1)", migrationLockKey); unlockErr != nil {
				dirty = true
			}
		}
		if timeoutDisabled && !dirty {
			if _, resetErr := conn.Exec(cleanCtx, "RESET statement_timeout"); resetErr != nil {
				dirty = true
			}
		}
		if dirty {
			_ = conn.Conn().Close(cleanCtx)
		}
		conn.Release()
	}()

	if _, err := conn.Exec(ctx, "SET statement_timeout = 0"); err != nil {
		return fmt.Errorf("disable migration statement_timeout: %w", err)
	}
	timeoutDisabled = true

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("acquire migration lock: %w", err)
	}
	lockHeld = true

	if _, err := conn.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS goby_schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("ensure migrations table: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := conn.Query(ctx, "SELECT version FROM goby_schema_migrations")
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
		if err := applyMigrationTx(ctx, conn, m); err != nil {
			return err
		}
	}
	return nil
}

func applyMigrationTx(ctx context.Context, conn *pgxpool.Conn, m Migration) error {
	tx, err := conn.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin migration %s: %w", m.Name, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, m.SQL); err != nil {
		return fmt.Errorf("apply migration %s: %w", m.Name, err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO goby_schema_migrations (version) VALUES ($1)", m.Version); err != nil {
		return fmt.Errorf("record migration %s: %w", m.Name, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit migration %s: %w", m.Name, err)
	}
	return nil
}
