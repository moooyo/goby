// Package pgtest provides a fast template-database PostgreSQL 17 test harness
// for repository and integration tests.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/pg"
)

const (
	// EnvTestURL is the environment variable supplying the base PostgreSQL 17
	// connection URL used to create per-test databases cloned from a migrated
	// process-local template database.
	EnvTestURL = "GOBY_PG17_TEST_URL"

	defaultTestMaxConns int32 = 4
)

var (
	templateOnce sync.Once
	templateMu   sync.Mutex
	templateName string
	templateBase string
	adminPool    *pgxpool.Pool
	templateErr  error
	dbSeq        atomic.Uint64
)

// Open creates a fresh isolated PostgreSQL 17 database cloned from Goby's
// migrated baseline template and returns a connection pool to it.
//
// If GOBY_PG17_TEST_URL is unset, the test is skipped cleanly.
// The pool is closed and the database is dropped automatically via t.Cleanup.
func Open(t testing.TB) *pgxpool.Pool {
	t.Helper()
	pool, _ := OpenURL(t)
	return pool
}

// OpenURL creates a fresh isolated PostgreSQL 17 database cloned from Goby's
// migrated baseline template and returns both a connection pool and the
// database URL for that isolated database.
//
// If GOBY_PG17_TEST_URL is unset, the test is skipped cleanly.
func OpenURL(t testing.TB) (*pgxpool.Pool, string) {
	t.Helper()
	dbURL, dbName := createTestDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pool, err := openTestPool(ctx, dbURL, dbName, defaultTestMaxConns)
	if err != nil {
		dropTestDB(dbName)
		t.Fatalf("pgtest: open test pool %s: %v", dbName, err)
	}
	// Register DB drop first, then pool close second (t.Cleanup runs LIFO),
	// ensuring all pool connections close before DROP DATABASE executes.
	t.Cleanup(func() { dropTestDB(dbName) })
	t.Cleanup(func() { pool.Close() })
	return pool, dbURL
}

// OpenPools creates a fresh isolated PostgreSQL 17 database and returns
// isolated foreground and background pg.Pools sized for parallel tests.
//
// If GOBY_PG17_TEST_URL is unset, the test is skipped cleanly.
func OpenPools(t testing.TB) *pg.Pools {
	t.Helper()
	dbURL, dbName := createTestDB(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	pools, err := pg.Open(ctx, pg.Config{
		DatabaseURL:      dbURL,
		ForegroundConns:  defaultTestMaxConns,
		BackgroundConns:  2,
		StatementTimeout: pg.DefaultStatementTimeout,
		IdleTxTimeout:    pg.DefaultIdleTxTimeout,
	})
	if err != nil {
		dropTestDB(dbName)
		t.Fatalf("pgtest: open pg.Pools %s: %v", dbName, err)
	}
	t.Cleanup(func() { dropTestDB(dbName) })
	t.Cleanup(func() { pools.Close() })
	return pools
}

// CleanupTemplate drops this process's template database and closes the shared
// admin pool. Callers do not need to invoke this for normal test runs, though
// packages with TestMain may call it before os.Exit.
func CleanupTemplate() {
	templateMu.Lock()
	defer templateMu.Unlock()
	if adminPool == nil {
		return
	}
	if templateName != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, _ = adminPool.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{templateName}.Sanitize()+" WITH (FORCE)")
		cancel()
		templateName = ""
	}
	adminPool.Close()
	adminPool = nil
}

func requireBaseURL(t testing.TB) string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(EnvTestURL))
	if raw == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run PostgreSQL 17 repository tests")
	}
	return raw
}

func ensureTemplate(t testing.TB, baseURL string) {
	t.Helper()
	templateOnce.Do(func() {
		templateBase = baseURL
		templateErr = initTemplateDB(baseURL)
	})
	if templateErr != nil {
		t.Fatalf("pgtest: init template database: %v", templateErr)
	}
}

func initTemplateDB(baseURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	admCfg, err := pgxpool.ParseConfig(baseURL)
	if err != nil {
		return fmt.Errorf("parse base url: %w", err)
	}
	admCfg.MaxConns = 2
	admCfg.MinConns = 0
	adm, err := pgxpool.NewWithConfig(ctx, admCfg)
	if err != nil {
		return fmt.Errorf("connect admin pool: %w", err)
	}
	if err := adm.Ping(ctx); err != nil {
		adm.Close()
		return fmt.Errorf("ping admin pool: %w", err)
	}

	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		adm.Close()
		return fmt.Errorf("rand: %w", err)
	}
	tplName := fmt.Sprintf("goby_tpl_%d_%s", os.Getpid(), hex.EncodeToString(rnd[:]))
	tplIdent := pgx.Identifier{tplName}.Sanitize()

	if _, err := adm.Exec(ctx, "CREATE DATABASE "+tplIdent); err != nil {
		adm.Close()
		return fmt.Errorf("create template db %s: %w", tplName, err)
	}

	tplURL, err := replaceDatabaseURL(baseURL, tplName)
	if err != nil {
		_, _ = adm.Exec(ctx, "DROP DATABASE IF EXISTS "+tplIdent+" WITH (FORCE)")
		adm.Close()
		return fmt.Errorf("rewrite template url: %w", err)
	}

	tplPool, err := openTestPool(ctx, tplURL, tplName, 2)
	if err != nil {
		_, _ = adm.Exec(ctx, "DROP DATABASE IF EXISTS "+tplIdent+" WITH (FORCE)")
		adm.Close()
		return fmt.Errorf("open template pool: %w", err)
	}

	if err := pg.Migrate(ctx, tplPool); err != nil {
		tplPool.Close()
		_, _ = adm.Exec(ctx, "DROP DATABASE IF EXISTS "+tplIdent+" WITH (FORCE)")
		adm.Close()
		return fmt.Errorf("migrate template db %s: %w", tplName, err)
	}
	tplPool.Close()

	// Prevent new sessions on the template DB and wait until all migration
	// backend processes have exited so CREATE DATABASE ... TEMPLATE never hits
	// SQLSTATE 55006 ("source database is being accessed by other users").
	_, _ = adm.Exec(ctx, "ALTER DATABASE "+tplIdent+" WITH ALLOW_CONNECTIONS false")
	_, _ = adm.Exec(ctx, `
		SELECT pg_terminate_backend(pid)
		FROM pg_stat_activity
		WHERE datname = $1 AND pid <> pg_backend_pid()`, tplName)

	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) {
		var active int
		if err := adm.QueryRow(ctx, `
			SELECT COUNT(*)
			FROM pg_stat_activity
			WHERE datname = $1 AND pid <> pg_backend_pid()`, tplName).Scan(&active); err == nil && active == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	adminPool = adm
	templateName = tplName
	return nil
}

func createTestDB(t testing.TB) (string, string) {
	t.Helper()
	baseURL := requireBaseURL(t)
	ensureTemplate(t, baseURL)

	seq := dbSeq.Add(1)
	dbName := fmt.Sprintf("goby_t_%d_%d", os.Getpid(), seq)
	dbIdent := pgx.Identifier{dbName}.Sanitize()
	tplIdent := pgx.Identifier{templateName}.Sanitize()

	// Serialize CREATE DATABASE ... TEMPLATE across parallel tests in this process
	// so PostgreSQL does not reject concurrent clones of the same template DB.
	templateMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	var createErr error
	for attempt := 0; attempt < 5; attempt++ {
		_, createErr = adminPool.Exec(ctx, "CREATE DATABASE "+dbIdent+" TEMPLATE "+tplIdent)
		if createErr == nil {
			break
		}
		var pgErr *pgconn.PgError
		if errors.As(createErr, &pgErr) && pgErr.Code == "55006" {
			time.Sleep(time.Duration(attempt+1) * 25 * time.Millisecond)
			continue
		}
		break
	}
	cancel()
	templateMu.Unlock()

	if createErr != nil {
		t.Fatalf("pgtest: create database %s from template %s: %v", dbName, templateName, createErr)
	}

	dbURL, err := replaceDatabaseURL(templateBase, dbName)
	if err != nil {
		dropTestDB(dbName)
		t.Fatalf("pgtest: build database url for %s: %v", dbName, err)
	}
	return dbURL, dbName
}

func dropTestDB(dbName string) {
	if dbName == "" || adminPool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = adminPool.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{dbName}.Sanitize()+" WITH (FORCE)")
}

func openTestPool(ctx context.Context, dbURL, dbName string, maxConns int32) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, err
	}
	cfg.ConnConfig.Database = dbName
	cfg.MaxConns = maxConns
	cfg.MinConns = 0
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	cfg.ConnConfig.RuntimeParams["jit"] = "off"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func replaceDatabaseURL(rawURL, dbName string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if strings.HasPrefix(trimmed, "postgres://") || strings.HasPrefix(trimmed, "postgresql://") {
		u, err := url.Parse(trimmed)
		if err != nil {
			return "", err
		}
		u.Path = "/" + dbName
		return u.String(), nil
	}
	// Keyword/value libpq DSN fallback: remove any existing dbname= token and append the new one.
	fields := strings.Fields(trimmed)
	kept := make([]string, 0, len(fields)+1)
	for _, f := range fields {
		if strings.HasPrefix(strings.ToLower(f), "dbname=") {
			continue
		}
		kept = append(kept, f)
	}
	kept = append(kept, "dbname="+dbName)
	return strings.Join(kept, " "), nil
}

// SeedUser inserts a minimal user row with an explicit ID (idempotent) so
// foreign keys on collections, shares, and user_item_state are satisfied.
func SeedUser(t testing.TB, pool *pgxpool.Pool, id int64, username, role string) {
	t.Helper()
	if username == "" {
		username = fmt.Sprintf("user-%d", id)
	}
	if role == "" {
		role = "user"
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO users (id, username, password_hash, role)
		VALUES ($1, $2, 'test-hash', $3)
		ON CONFLICT (id) DO NOTHING`,
		id, username, role,
	); err != nil {
		t.Fatalf("pgtest.SeedUser(%d): %v", id, err)
	}
	SyncTableSequence(t, pool, "users")
}

// SeedLibrary inserts a minimal library row with an explicit ID (idempotent).
func SeedLibrary(t testing.TB, pool *pgxpool.Pool, id int64, name, kind, storageURI string) {
	t.Helper()
	if name == "" {
		name = fmt.Sprintf("Library-%d", id)
	}
	if kind == "" {
		kind = "movie"
	}
	if storageURI == "" {
		storageURI = fmt.Sprintf("/media/lib-%d", id)
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `
		INSERT INTO libraries (id, name, kind, storage_uri)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO NOTHING`,
		id, name, kind, storageURI,
	); err != nil {
		t.Fatalf("pgtest.SeedLibrary(%d): %v", id, err)
	}
	SyncTableSequence(t, pool, "libraries")
}

// SeedItem inserts a minimal catalog_items row with an explicit ID (idempotent),
// ensuring its parent library exists and updating library_item_counts.
func SeedItem(t testing.TB, pool *pgxpool.Pool, id, libraryID int64, kind, title string) {
	t.Helper()
	if libraryID <= 0 {
		libraryID = 1
	}
	if kind == "" {
		kind = "movie"
	}
	if title == "" {
		title = fmt.Sprintf("Item %d", id)
	}
	SeedLibrary(t, pool, libraryID, "", "mixed", "")
	ctx := context.Background()
	tag, err := pool.Exec(ctx, `
		INSERT INTO catalog_items (id, library_id, kind, title, sort_title)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (id) DO NOTHING`,
		id, libraryID, kind, title, strings.ToLower(title),
	)
	if err != nil {
		t.Fatalf("pgtest.SeedItem(%d): %v", id, err)
	}
	if tag.RowsAffected() > 0 {
		if _, err := pool.Exec(ctx, `
			INSERT INTO library_item_counts (library_id, kind, item_count)
			VALUES ($1, $2, 1)
			ON CONFLICT (library_id, kind) DO UPDATE
			SET item_count = library_item_counts.item_count + 1`,
			libraryID, kind,
		); err != nil {
			t.Fatalf("pgtest.SeedItem count(%d): %v", id, err)
		}
	}
	SyncTableSequence(t, pool, "catalog_items")
}

// SyncTableSequence advances the identity sequence for table.id to at least
// MAX(id) so subsequent auto-generated inserts never collide with explicitly
// seeded IDs.
func SyncTableSequence(t testing.TB, pool *pgxpool.Pool, table string) {
	t.Helper()
	ctx := context.Background()
	ident := pgx.Identifier{table}.Sanitize()
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		SELECT setval(
			pg_get_serial_sequence('%s', 'id'),
			GREATEST(COALESCE((SELECT MAX(id) FROM %s), 1), 1),
			(SELECT COUNT(*) > 0 FROM %s)
		)`, table, ident, ident)); err != nil {
		t.Fatalf("pgtest.SyncTableSequence(%s): %v", table, err)
	}
}
