package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/s3client"
)

const (
	// BackupFormatV1 identifies the goby consistent snapshot archive format.
	BackupFormatV1 = "goby.backup.v1"

	maxBackupManifestBytes = 64 << 20 // 64 MiB
	restoreBatchMaxRows    = 500
	restoreBatchMaxBytes   = 4 << 20 // 4 MiB
)

// ErrDatabaseNotEmpty is returned by Restore when any persistent backed-up
// table in the target database already contains data and --force was not
// specified.
var ErrDatabaseNotEmpty = errors.New("restore: target database is not empty (pass --force to overwrite)")

// backupPersistentTables lists all persistent application tables from
// 0001_baseline.sql in strict foreign-key parent-before-child order.
// Ephemeral/runtime-only tables (goby_schema_migrations, search_outbox, jobs,
// cluster_events, cluster_nodes, compute_workers) are intentionally excluded.
var backupPersistentTables = []string{
	"users",
	"auth_sessions",
	"revocations",
	"storage_backends",
	"libraries",
	"library_roots",
	"user_library_grants",
	"catalog_items",
	"catalog_item_external_ids",
	"catalog_orderings",
	"media_versions",
	"media_assets",
	"playable_segments",
	"media_streams",
	"media_attachments",
	"media_markers",
	"catalog_metadata",
	"entities",
	"item_entities",
	"collections",
	"collection_entries",
	"collection_shares",
	"user_item_state",
	"container_item_counts",
	"user_container_state",
	"library_item_counts",
	"playback_events",
	"audit_logs",
}

// backupOptionalTables lists lazily created persistent tables that are backed
// up when present in PostgreSQL.
var backupOptionalTables = []string{
	"goby_security_key_rings",
}

// backupSerialIDTables lists every persistent table whose id column is backed
// by a PostgreSQL IDENTITY or BIGSERIAL sequence.
var backupSerialIDTables = []string{
	"users",
	"auth_sessions",
	"revocations",
	"storage_backends",
	"libraries",
	"catalog_items",
	"media_versions",
	"media_assets",
	"collections",
	"entities",
	"playback_events",
	"audit_logs",
}

var (
	backupCanonicalOrder = append(append([]string(nil), backupPersistentTables...), backupOptionalTables...)
	backupTableOrderIdx  = buildBackupTableOrderIndex(backupCanonicalOrder)
)

func buildBackupTableOrderIndex(tables []string) map[string]int {
	m := make(map[string]int, len(tables))
	for i, name := range tables {
		m[name] = i
	}
	return m
}

func isAllowedBackupTable(name string) bool {
	_, ok := backupTableOrderIdx[name]
	return ok
}

// BackupTableManifest describes one exported PostgreSQL table JSONL file inside
// a backup archive.
type BackupTableManifest struct {
	Name   string `json:"name"`
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
}

// BackupBlobManifest describes one exported content-addressed blob inside a
// backup archive.
type BackupBlobManifest struct {
	Key    string `json:"key"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// BackupManifest is stored as manifest.json inside every goby.backup.v1 archive.
type BackupManifest struct {
	Format    string                `json:"format"`
	CreatedAt time.Time             `json:"created_at"`
	Tables    []BackupTableManifest `json:"tables"`
	Blobs     []BackupBlobManifest  `json:"blobs"`
}

// BackupOptions configures a consistent snapshot backup.
type BackupOptions struct {
	OutPath      string
	IncludeBlobs bool
	Logger       *slog.Logger
	Now          func() time.Time
}

// BackupResult summarizes a completed backup snapshot.
type BackupResult struct {
	OutPath   string
	Manifest  BackupManifest
	TotalRows int64
	BlobBytes int64
}

// RestoreOptions configures a verified snapshot restore.
type RestoreOptions struct {
	InPath         string
	Force          bool
	SearchIndexDir string
	Logger         *slog.Logger
}

// RestoreResult summarizes a completed restore.
type RestoreResult struct {
	Manifest           BackupManifest
	TotalRows          int64
	BlobsRestored      int
	BlobBytes          int64
	SearchCursorReset  bool
}

// liveBlobKeysQuery matches cmd/goby/node_asset_cache.go:listPGLiveBlobKeys so
// backup snapshots capture the exact set of referenced CAS blobs under the same
// REPEATABLE READ MVCC snapshot.
const backupLiveBlobKeysQuery = `
	SELECT key FROM (
		SELECT value AS key FROM catalog_metadata, jsonb_each_text(artwork)
		UNION
		SELECT blob_key AS key FROM media_streams WHERE blob_key <> ''
		UNION
		SELECT blob_key AS key FROM media_attachments WHERE blob_key <> ''
		UNION
		SELECT index_blob_key AS key FROM media_assets WHERE index_blob_key <> ''
		UNION
		SELECT image_blob_key AS key FROM entities WHERE image_blob_key <> ''
		UNION
		SELECT poster_blob_key AS key FROM collections WHERE poster_blob_key <> ''
		UNION
		SELECT payload->>'blob_key' AS key FROM jobs
		WHERE kind = 'metadata_export' AND state = 'done' AND COALESCE(payload->>'blob_key', '') <> ''
	) refs
	WHERE key <> ''
`

// runBackupCLI executes `goby backup` and returns a POSIX exit code.
func runBackupCLI(args []string) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		outPath      string
		includeBlobs bool
		databaseURL  string
		blobDir      string
	)
	fs.StringVar(&outPath, "out", "", "output .tar.gz archive path")
	fs.BoolVar(&includeBlobs, "include-blobs", true, "include referenced CAS blobs in the archive")
	fs.StringVar(&databaseURL, "database-url", "", "PostgreSQL connection URL (overrides GOBY_DATABASE_URL)")
	fs.StringVar(&blobDir, "blob-dir", "", "local CAS blob directory (overrides GOBY_BLOB_DIR)")

	if err := fs.Parse(args); err != nil {
		logger.Error("invalid backup arguments", "err", err)
		return 1
	}
	if fs.NArg() > 0 {
		logger.Error("unexpected positional arguments for backup", "args", fs.Args())
		return 1
	}
	outPath = strings.TrimSpace(outPath)
	if outPath == "" {
		logger.Error("backup failed", "err", "missing required --out flag")
		return 1
	}

	dbURL := resolveCLIDatabaseURL(databaseURL, os.Getenv)
	if dbURL == "" {
		logger.Error("backup failed", "err", "GOBY_DATABASE_URL or --database-url is required")
		return 1
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := openBackupPGPool(sigCtx, dbURL)
	if err != nil {
		logger.Error("backup failed to connect to PostgreSQL", "err", err)
		return 1
	}
	defer pool.Close()

	var blobStore blob.Store
	if includeBlobs {
		blobStore, err = openBackupBlobStore(os.Getenv, blobDir)
		if err != nil {
			logger.Error("backup failed to initialize blob store", "err", err)
			return 1
		}
	}

	res, err := Backup(sigCtx, pool, blobStore, BackupOptions{
		OutPath:      outPath,
		IncludeBlobs: includeBlobs,
		Logger:       logger,
	})
	if err != nil {
		logger.Error("backup failed", "out", outPath, "err", err)
		return 1
	}

	logger.Info("backup completed",
		"out", res.OutPath,
		"format", res.Manifest.Format,
		"tables", len(res.Manifest.Tables),
		"rows", res.TotalRows,
		"blobs", len(res.Manifest.Blobs),
		"blob_bytes", res.BlobBytes,
	)
	return 0
}

// runRestoreCLI executes `goby restore` and returns a POSIX exit code.
func runRestoreCLI(args []string) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		inPath         string
		force          bool
		databaseURL    string
		blobDir        string
		searchIndexDir string
	)
	fs.StringVar(&inPath, "in", "", "input .tar.gz archive path")
	fs.BoolVar(&force, "force", false, "overwrite an existing non-empty database")
	fs.StringVar(&databaseURL, "database-url", "", "PostgreSQL connection URL (overrides GOBY_DATABASE_URL)")
	fs.StringVar(&blobDir, "blob-dir", "", "local CAS blob directory (overrides GOBY_BLOB_DIR)")
	fs.StringVar(&searchIndexDir, "search-index-dir", "", "Tantivy search index directory (overrides GOBY_SEARCH_INDEX_DIR)")

	if err := fs.Parse(args); err != nil {
		logger.Error("invalid restore arguments", "err", err)
		return 1
	}
	if fs.NArg() > 0 {
		logger.Error("unexpected positional arguments for restore", "args", fs.Args())
		return 1
	}
	inPath = strings.TrimSpace(inPath)
	if inPath == "" {
		logger.Error("restore failed", "err", "missing required --in flag")
		return 1
	}

	dbURL := resolveCLIDatabaseURL(databaseURL, os.Getenv)
	if dbURL == "" {
		logger.Error("restore failed", "err", "GOBY_DATABASE_URL or --database-url is required")
		return 1
	}
	if strings.TrimSpace(searchIndexDir) == "" {
		searchIndexDir = strings.TrimSpace(os.Getenv("GOBY_SEARCH_INDEX_DIR"))
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := openBackupPGPool(sigCtx, dbURL)
	if err != nil {
		logger.Error("restore failed to connect to PostgreSQL", "err", err)
		return 1
	}
	defer pool.Close()

	blobStore, err := openBackupBlobStore(os.Getenv, blobDir)
	if err != nil {
		logger.Error("restore failed to initialize blob store", "err", err)
		return 1
	}

	res, err := Restore(sigCtx, pool, blobStore, RestoreOptions{
		InPath:         inPath,
		Force:          force,
		SearchIndexDir: searchIndexDir,
		Logger:         logger,
	})
	if err != nil {
		logger.Error("restore failed", "in", inPath, "err", err)
		return 1
	}

	logger.Info("restore completed",
		"in", inPath,
		"format", res.Manifest.Format,
		"tables", len(res.Manifest.Tables),
		"rows", res.TotalRows,
		"blobs", res.BlobsRestored,
		"blob_bytes", res.BlobBytes,
		"search_cursor_reset", res.SearchCursorReset,
	)
	return 0
}

func resolveCLIDatabaseURL(flagVal string, getenv func(string) string) string {
	if u := strings.TrimSpace(flagVal); u != "" {
		return u
	}
	if getenv == nil {
		return ""
	}
	if u := strings.TrimSpace(getenv("GOBY_DATABASE_DIRECT_URL")); u != "" {
		return u
	}
	return strings.TrimSpace(getenv("GOBY_DATABASE_URL"))
}

func openBackupPGPool(ctx context.Context, dbURL string) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(dbURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	pcfg.MaxConns = 2
	pcfg.MinConns = 1
	if pcfg.ConnConfig.RuntimeParams == nil {
		pcfg.ConnConfig.RuntimeParams = make(map[string]string)
	}
	pcfg.ConnConfig.RuntimeParams["application_name"] = "goby-backup"
	pcfg.ConnConfig.RuntimeParams["jit"] = "off"

	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func openBackupBlobStore(getenv func(string) string, blobDirOverride string) (blob.Store, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	blobDirOverride = strings.TrimSpace(blobDirOverride)
	s3Endpoint := strings.TrimSpace(getenv("GOBY_S3_ENDPOINT"))
	s3Bucket := strings.TrimSpace(getenv("GOBY_S3_BUCKET"))
	if blobDirOverride == "" && s3Endpoint != "" && s3Bucket != "" {
		s3PathStyle := false
		if raw := strings.TrimSpace(getenv("GOBY_S3_PATH_STYLE")); raw != "" {
			b, err := strconv.ParseBool(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid GOBY_S3_PATH_STYLE %q: %w", raw, err)
			}
			s3PathStyle = b
		}
		s3c, err := s3client.New(s3client.Config{
			Endpoint:        s3Endpoint,
			Region:          strings.TrimSpace(getenv("GOBY_S3_REGION")),
			Bucket:          s3Bucket,
			AccessKeyID:     strings.TrimSpace(getenv("GOBY_S3_ACCESS_KEY")),
			SecretAccessKey: getenv("GOBY_S3_SECRET_KEY"),
			SessionToken:    getenv("GOBY_S3_SESSION_TOKEN"),
			UsePathStyle:    s3PathStyle,
		})
		if err != nil {
			return nil, fmt.Errorf("init S3 client: %w", err)
		}
		return blob.NewS3Store(s3c, strings.TrimSpace(getenv("GOBY_S3_PREFIX")))
	}

	dir := blobDirOverride
	if dir == "" {
		dir = strings.TrimSpace(getenv("GOBY_BLOB_DIR"))
	}
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "goby-blobs")
	}
	return blob.NewLocalCAS(dir)
}

// Backup captures a single-transaction REPEATABLE READ READ ONLY MVCC snapshot
// of all persistent PostgreSQL tables plus (when IncludeBlobs is true) all
// live referenced CAS blobs into an atomically written .tar.gz archive.
func Backup(ctx context.Context, pool *pgxpool.Pool, blobStore blob.Store, opts BackupOptions) (BackupResult, error) {
	if pool == nil {
		return BackupResult{}, errors.New("backup: nil postgres pool")
	}
	outPath := strings.TrimSpace(opts.OutPath)
	if outPath == "" {
		return BackupResult{}, errors.New("backup: empty output path")
	}
	if opts.IncludeBlobs && blobStore == nil {
		return BackupResult{}, errors.New("backup: nil blob store with IncludeBlobs=true")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	createdAt := nowFn().UTC()

	outDir := filepath.Dir(outPath)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return BackupResult{}, fmt.Errorf("backup: create output directory: %w", err)
	}

	tmpArchive, err := os.CreateTemp(outDir, ".goby-backup-*.tar.gz.tmp")
	if err != nil {
		return BackupResult{}, fmt.Errorf("backup: create temp archive: %w", err)
	}
	tmpPath := tmpArchive.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmpArchive.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	gzw := gzip.NewWriter(tmpArchive)
	tw := tar.NewWriter(gzw)

	manifest := BackupManifest{
		Format:    BackupFormatV1,
		CreatedAt: createdAt,
		Tables:    make([]BackupTableManifest, 0, len(backupCanonicalOrder)),
		Blobs:     make([]BackupBlobManifest, 0),
	}

	// Open a single REPEATABLE READ READ ONLY transaction so every table and
	// the live blob key reference set are captured from one exact MVCC snapshot.
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return BackupResult{}, fmt.Errorf("backup: begin snapshot transaction: %w", err)
	}
	txOpen := true
	defer func() {
		if txOpen {
			_ = tx.Rollback(context.Background())
		}
	}()

	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return BackupResult{}, fmt.Errorf("backup: disable statement_timeout: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL bytea_output = 'hex'"); err != nil {
		return BackupResult{}, fmt.Errorf("backup: set bytea_output=hex: %w", err)
	}

	tablesToExport := make([]string, 0, len(backupCanonicalOrder))
	tablesToExport = append(tablesToExport, backupPersistentTables...)
	for _, optTable := range backupOptionalTables {
		exists, err := pgTableExists(ctx, tx, optTable)
		if err != nil {
			return BackupResult{}, fmt.Errorf("backup: check optional table %s: %w", optTable, err)
		}
		if exists {
			tablesToExport = append(tablesToExport, optTable)
		}
	}

	var totalRows int64
	for _, table := range tablesToExport {
		tm, err := exportTableToTar(ctx, tx, tw, outDir, table, createdAt)
		if err != nil {
			return BackupResult{}, fmt.Errorf("backup: export table %s: %w", table, err)
		}
		manifest.Tables = append(manifest.Tables, tm)
		totalRows += tm.Rows
	}

	var liveKeys []string
	if opts.IncludeBlobs {
		liveKeys, err = queryLiveBlobKeysTx(ctx, tx)
		if err != nil {
			return BackupResult{}, fmt.Errorf("backup: list live blob keys: %w", err)
		}
	}

	// Release the read-only PostgreSQL snapshot before streaming immutable CAS blobs
	// so large blob transfers never hold an idle PG transaction open.
	if err := tx.Commit(ctx); err != nil {
		return BackupResult{}, fmt.Errorf("backup: close snapshot transaction: %w", err)
	}
	txOpen = false

	var totalBlobBytes int64
	if opts.IncludeBlobs {
		for _, key := range liveKeys {
			bm, found, err := exportBlobToTar(ctx, blobStore, tw, key, createdAt)
			if err != nil {
				return BackupResult{}, fmt.Errorf("backup: export blob %s: %w", key, err)
			}
			if !found {
				logger.Warn("referenced blob missing from store; skipping", "key", key)
				continue
			}
			manifest.Blobs = append(manifest.Blobs, bm)
			totalBlobBytes += bm.Size
		}
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return BackupResult{}, fmt.Errorf("backup: encode manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	if err := tw.WriteHeader(&tar.Header{
		Name:     "manifest.json",
		Mode:     0o600,
		Size:     int64(len(manifestBytes)),
		ModTime:  createdAt,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}); err != nil {
		return BackupResult{}, fmt.Errorf("backup: write manifest header: %w", err)
	}
	if _, err := tw.Write(manifestBytes); err != nil {
		return BackupResult{}, fmt.Errorf("backup: write manifest body: %w", err)
	}

	if err := tw.Close(); err != nil {
		return BackupResult{}, fmt.Errorf("backup: finalize tar stream: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return BackupResult{}, fmt.Errorf("backup: finalize gzip stream: %w", err)
	}
	if err := tmpArchive.Sync(); err != nil {
		return BackupResult{}, fmt.Errorf("backup: sync temp archive: %w", err)
	}
	if err := tmpArchive.Close(); err != nil {
		return BackupResult{}, fmt.Errorf("backup: close temp archive: %w", err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		return BackupResult{}, fmt.Errorf("backup: rename archive into place: %w", err)
	}
	committed = true

	return BackupResult{
		OutPath:   outPath,
		Manifest:  manifest,
		TotalRows: totalRows,
		BlobBytes: totalBlobBytes,
	}, nil
}

func pgTableExists(ctx context.Context, q interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, table string) (bool, error) {
	var exists bool
	if err := q.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, pgx.Identifier{table}.Sanitize()).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

func queryLiveBlobKeysTx(ctx context.Context, tx pgx.Tx) ([]string, error) {
	rows, err := tx.Query(ctx, backupLiveBlobKeysQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if blob.IsValidKey(key) {
			keys = append(keys, key)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(keys)
	return slices.Compact(keys), nil
}

// exportTableToTar streams one table row-by-row via row_to_json(t) into a
// scratch file (O(1) RAM) to compute exact byte size and SHA-256 before writing
// the tar entry.
func exportTableToTar(
	ctx context.Context,
	tx pgx.Tx,
	tw *tar.Writer,
	scratchDir string,
	table string,
	modTime time.Time,
) (BackupTableManifest, error) {
	if !isAllowedBackupTable(table) {
		return BackupTableManifest{}, fmt.Errorf("table %q not in backup allowlist", table)
	}

	scratch, err := os.CreateTemp(scratchDir, ".goby-table-*.jsonl")
	if err != nil {
		return BackupTableManifest{}, err
	}
	scratchPath := scratch.Name()
	defer func() {
		_ = scratch.Close()
		_ = os.Remove(scratchPath)
	}()

	bw := bufio.NewWriterSize(scratch, 64*1024)
	hasher := sha256.New()
	mw := io.MultiWriter(bw, hasher)

	query := fmt.Sprintf(`SELECT row_to_json(t)::text FROM %s t`, pgx.Identifier{table}.Sanitize())
	rows, err := tx.Query(ctx, query)
	if err != nil {
		return BackupTableManifest{}, err
	}

	var (
		rowCount  int64
		byteCount int64
	)
	for rows.Next() {
		var line []byte
		if err := rows.Scan(&line); err != nil {
			rows.Close()
			return BackupTableManifest{}, err
		}
		if n, err := mw.Write(line); err != nil {
			rows.Close()
			return BackupTableManifest{}, err
		} else {
			byteCount += int64(n)
		}
		if n, err := mw.Write([]byte{'\n'}); err != nil {
			rows.Close()
			return BackupTableManifest{}, err
		} else {
			byteCount += int64(n)
		}
		rowCount++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return BackupTableManifest{}, err
	}
	if err := bw.Flush(); err != nil {
		return BackupTableManifest{}, err
	}
	if _, err := scratch.Seek(0, io.SeekStart); err != nil {
		return BackupTableManifest{}, err
	}

	if err := tw.WriteHeader(&tar.Header{
		Name:     "tables/" + table + ".jsonl",
		Mode:     0o600,
		Size:     byteCount,
		ModTime:  modTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}); err != nil {
		return BackupTableManifest{}, err
	}
	if byteCount > 0 {
		copied, err := io.Copy(tw, scratch)
		if err != nil {
			return BackupTableManifest{}, err
		}
		if copied != byteCount {
			return BackupTableManifest{}, fmt.Errorf("short write for table %s: wrote %d want %d", table, copied, byteCount)
		}
	}

	return BackupTableManifest{
		Name:   table,
		Rows:   rowCount,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func exportBlobToTar(
	ctx context.Context,
	blobStore blob.Store,
	tw *tar.Writer,
	key string,
	modTime time.Time,
) (BackupBlobManifest, bool, error) {
	rc, size, err := blobStore.Get(ctx, key)
	if err != nil {
		if errors.Is(err, blob.ErrNotFound) {
			return BackupBlobManifest{}, false, nil
		}
		return BackupBlobManifest{}, false, err
	}
	defer func() { _ = rc.Close() }()

	if size < 0 {
		return BackupBlobManifest{}, false, fmt.Errorf("negative blob size %d", size)
	}

	if err := tw.WriteHeader(&tar.Header{
		Name:     "blobs/" + key,
		Mode:     0o600,
		Size:     size,
		ModTime:  modTime,
		Typeflag: tar.TypeReg,
		Format:   tar.FormatPAX,
	}); err != nil {
		return BackupBlobManifest{}, false, err
	}

	hasher := sha256.New()
	copied, err := io.Copy(tw, io.TeeReader(io.LimitReader(rc, size), hasher))
	if err != nil {
		return BackupBlobManifest{}, false, err
	}
	if copied != size {
		return BackupBlobManifest{}, false, fmt.Errorf("blob %s truncated: read %d want %d", key, copied, size)
	}
	// Verify no trailing unread bytes remain past declared size.
	var extra [1]byte
	if n, err := rc.Read(extra[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		return BackupBlobManifest{}, false, fmt.Errorf("blob %s exceeded declared size %d", key, size)
	}

	sum := hex.EncodeToString(hasher.Sum(nil))
	if sum != key {
		return BackupBlobManifest{}, false, fmt.Errorf("blob %s SHA-256 mismatch: got %s", key, sum)
	}

	return BackupBlobManifest{
		Key:    key,
		Size:   size,
		SHA256: sum,
	}, true, nil
}

// --- Archive Validation & Verified Restore ---

type archiveEntryKind int

const (
	archiveEntryManifest archiveEntryKind = iota + 1
	archiveEntryTable
	archiveEntryBlob
)

type parsedArchiveEntry struct {
	Kind      archiveEntryKind
	TableName string
	BlobKey   string
}

func validateArchiveEntry(hdr *tar.Header) (parsedArchiveEntry, error) {
	if hdr == nil {
		return parsedArchiveEntry{}, errors.New("restore: nil tar header")
	}
	name := hdr.Name
	if name == "" {
		return parsedArchiveEntry{}, errors.New("restore: empty archive entry name")
	}
	if strings.ContainsRune(name, 0) || strings.ContainsRune(name, '\\') {
		return parsedArchiveEntry{}, fmt.Errorf("restore: invalid characters in archive entry %q", name)
	}
	if strings.HasPrefix(name, "/") {
		return parsedArchiveEntry{}, fmt.Errorf("restore: absolute path rejected in archive entry %q", name)
	}
	for seg := range strings.SplitSeq(name, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return parsedArchiveEntry{}, fmt.Errorf("restore: path traversal or non-canonical path rejected in archive entry %q", name)
		}
	}
	if path.Clean(name) != name {
		return parsedArchiveEntry{}, fmt.Errorf("restore: non-canonical path rejected in archive entry %q", name)
	}
	if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
		return parsedArchiveEntry{}, fmt.Errorf("restore: unsupported non-regular archive entry %q (type %q)", name, hdr.Typeflag)
	}
	if hdr.Size < 0 {
		return parsedArchiveEntry{}, fmt.Errorf("restore: negative size for archive entry %q", name)
	}

	if name == "manifest.json" {
		return parsedArchiveEntry{Kind: archiveEntryManifest}, nil
	}
	if strings.HasPrefix(name, "tables/") && strings.HasSuffix(name, ".jsonl") {
		table := strings.TrimSuffix(strings.TrimPrefix(name, "tables/"), ".jsonl")
		if strings.ContainsRune(table, '/') || !isAllowedBackupTable(table) {
			return parsedArchiveEntry{}, fmt.Errorf("restore: unknown table entry %q", name)
		}
		return parsedArchiveEntry{Kind: archiveEntryTable, TableName: table}, nil
	}
	if strings.HasPrefix(name, "blobs/") {
		key := strings.TrimPrefix(name, "blobs/")
		if strings.ContainsRune(key, '/') || !blob.IsValidKey(key) {
			return parsedArchiveEntry{}, fmt.Errorf("restore: invalid blob entry %q", name)
		}
		return parsedArchiveEntry{Kind: archiveEntryBlob, BlobKey: key}, nil
	}
	return parsedArchiveEntry{}, fmt.Errorf("restore: unknown archive entry %q", name)
}

type verifiedTableFile struct {
	Rows   int64
	SHA256 string
	Size   int64
}

type verifiedBlobFile struct {
	Size   int64
	SHA256 string
}

type verifiedBackupArchive struct {
	Manifest          BackupManifest
	TableStreamOrder  []string
	InCanonicalOrder  bool
	TotalRows         int64
	TotalBlobBytes    int64
	HasSecurityKeys   bool
}

// verifyBackupArchive reads the entire .tar.gz archive in O(1) memory, rejecting
// path traversal, unknown or duplicate entries, invalid JSON rows, format
// mismatches, and any table/blob SHA-256 or count discrepancy before any state
// is mutated.
func verifyBackupArchive(archivePath string) (*verifiedBackupArchive, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, fmt.Errorf("restore: open archive: %w", err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("restore: open gzip stream: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)

	var (
		manifest         *BackupManifest
		seenEntries      = make(map[string]struct{})
		actualTables     = make(map[string]verifiedTableFile)
		actualBlobs      = make(map[string]verifiedBlobFile)
		tableStreamOrder []string
	)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("restore: read tar header: %w", err)
		}

		parsed, err := validateArchiveEntry(hdr)
		if err != nil {
			return nil, err
		}
		if _, dup := seenEntries[hdr.Name]; dup {
			return nil, fmt.Errorf("restore: duplicate archive entry %q", hdr.Name)
		}
		seenEntries[hdr.Name] = struct{}{}

		switch parsed.Kind {
		case archiveEntryManifest:
			raw, err := io.ReadAll(io.LimitReader(tr, maxBackupManifestBytes+1))
			if err != nil {
				return nil, fmt.Errorf("restore: read manifest.json: %w", err)
			}
			if int64(len(raw)) > maxBackupManifestBytes {
				return nil, fmt.Errorf("restore: manifest.json exceeds %d bytes", maxBackupManifestBytes)
			}
			var m BackupManifest
			if err := json.Unmarshal(raw, &m); err != nil {
				return nil, fmt.Errorf("restore: parse manifest.json: %w", err)
			}
			manifest = &m

		case archiveEntryTable:
			vt, err := hashAndValidateTableJSONL(tr, parsed.TableName)
			if err != nil {
				return nil, err
			}
			actualTables[parsed.TableName] = vt
			tableStreamOrder = append(tableStreamOrder, parsed.TableName)

		case archiveEntryBlob:
			hasher := sha256.New()
			n, err := io.Copy(hasher, tr)
			if err != nil {
				return nil, fmt.Errorf("restore: hash blob %s: %w", parsed.BlobKey, err)
			}
			sum := hex.EncodeToString(hasher.Sum(nil))
			if sum != parsed.BlobKey {
				return nil, fmt.Errorf("restore: blob %s SHA-256 mismatch: computed %s", parsed.BlobKey, sum)
			}
			actualBlobs[parsed.BlobKey] = verifiedBlobFile{
				Size:   n,
				SHA256: sum,
			}
		}
	}

	if manifest == nil {
		return nil, errors.New("restore: archive missing manifest.json")
	}
	if manifest.Format != BackupFormatV1 {
		return nil, fmt.Errorf("restore: unsupported backup format %q (want %q)", manifest.Format, BackupFormatV1)
	}

	// Verify every manifest table entry matches the archive verbatim.
	manifestTables := make(map[string]struct{}, len(manifest.Tables))
	var (
		totalRows       int64
		hasSecurityKeys bool
	)
	for _, tm := range manifest.Tables {
		if !isAllowedBackupTable(tm.Name) {
			return nil, fmt.Errorf("restore: manifest references unknown table %q", tm.Name)
		}
		if _, dup := manifestTables[tm.Name]; dup {
			return nil, fmt.Errorf("restore: duplicate table %q in manifest", tm.Name)
		}
		manifestTables[tm.Name] = struct{}{}
		actual, ok := actualTables[tm.Name]
		if !ok {
			return nil, fmt.Errorf("restore: archive missing table file for %q", tm.Name)
		}
		if actual.SHA256 != tm.SHA256 {
			return nil, fmt.Errorf("restore: table %q SHA-256 mismatch: manifest=%s actual=%s", tm.Name, tm.SHA256, actual.SHA256)
		}
		if actual.Rows != tm.Rows {
			return nil, fmt.Errorf("restore: table %q row count mismatch: manifest=%d actual=%d", tm.Name, tm.Rows, actual.Rows)
		}
		totalRows += tm.Rows
		if tm.Name == "goby_security_key_rings" {
			hasSecurityKeys = true
		}
	}
	for name := range actualTables {
		if _, ok := manifestTables[name]; !ok {
			return nil, fmt.Errorf("restore: archive contains unmanifested table %q", name)
		}
	}

	// Verify every manifest blob entry matches the archive verbatim.
	manifestBlobs := make(map[string]struct{}, len(manifest.Blobs))
	var totalBlobBytes int64
	for _, bm := range manifest.Blobs {
		if !blob.IsValidKey(bm.Key) {
			return nil, fmt.Errorf("restore: manifest contains invalid blob key %q", bm.Key)
		}
		if _, dup := manifestBlobs[bm.Key]; dup {
			return nil, fmt.Errorf("restore: duplicate blob %q in manifest", bm.Key)
		}
		if bm.SHA256 != bm.Key {
			return nil, fmt.Errorf("restore: manifest blob %q has mismatched sha256 %q", bm.Key, bm.SHA256)
		}
		manifestBlobs[bm.Key] = struct{}{}
		actual, ok := actualBlobs[bm.Key]
		if !ok {
			return nil, fmt.Errorf("restore: archive missing blob %q", bm.Key)
		}
		if actual.SHA256 != bm.SHA256 {
			return nil, fmt.Errorf("restore: blob %q SHA-256 mismatch: manifest=%s actual=%s", bm.Key, bm.SHA256, actual.SHA256)
		}
		if actual.Size != bm.Size {
			return nil, fmt.Errorf("restore: blob %q size mismatch: manifest=%d actual=%d", bm.Key, bm.Size, actual.Size)
		}
		totalBlobBytes += bm.Size
	}
	for key := range actualBlobs {
		if _, ok := manifestBlobs[key]; !ok {
			return nil, fmt.Errorf("restore: archive contains unmanifested blob %q", key)
		}
	}

	inOrder := true
	prevIdx := -1
	for _, table := range tableStreamOrder {
		idx := backupTableOrderIdx[table]
		if idx <= prevIdx {
			inOrder = false
			break
		}
		prevIdx = idx
	}

	return &verifiedBackupArchive{
		Manifest:         *manifest,
		TableStreamOrder: tableStreamOrder,
		InCanonicalOrder: inOrder,
		TotalRows:        totalRows,
		TotalBlobBytes:   totalBlobBytes,
		HasSecurityKeys:  hasSecurityKeys,
	}, nil
}

func hashAndValidateTableJSONL(r io.Reader, table string) (verifiedTableFile, error) {
	hasher := sha256.New()
	br := bufio.NewReaderSize(io.TeeReader(r, hasher), 64*1024)

	var (
		rows      int64
		totalSize int64
	)
	for {
		line, err := br.ReadBytes('\n')
		totalSize += int64(len(line))
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if !json.Valid(trimmed) || trimmed[0] != '{' {
				return verifiedTableFile{}, fmt.Errorf("restore: table %q row %d is not a valid JSON object", table, rows+1)
			}
			rows++
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return verifiedTableFile{}, fmt.Errorf("restore: read table %q: %w", table, err)
		}
	}

	return verifiedTableFile{
		Rows:   rows,
		SHA256: hex.EncodeToString(hasher.Sum(nil)),
		Size:   totalSize,
	}, nil
}

// restoreTargetState abstracts the non-empty check so unit tests can verify
// --force refusal semantics without requiring a live PostgreSQL instance.
type restoreTargetState interface {
	HasExistingData(ctx context.Context) (bool, error)
}

type restoreTargetTableFinder interface {
	FirstNonEmptyTable(ctx context.Context) (string, error)
}

type pgRestoreTargetState struct {
	q interface {
		QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	}
}

func (s pgRestoreTargetState) FirstNonEmptyTable(ctx context.Context) (string, error) {
	optionalSet := make(map[string]struct{}, len(backupOptionalTables))
	for _, tbl := range backupOptionalTables {
		optionalSet[tbl] = struct{}{}
	}
	for _, table := range backupCanonicalOrder {
		if _, isOptional := optionalSet[table]; isOptional {
			var exists bool
			if err := s.q.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, "public."+table).Scan(&exists); err != nil {
				return "", fmt.Errorf("check optional table %s existence: %w", table, err)
			}
			if !exists {
				continue
			}
		}
		var hasData bool
		query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s LIMIT 1)`, pgx.Identifier{table}.Sanitize())
		if err := s.q.QueryRow(ctx, query).Scan(&hasData); err != nil {
			return "", fmt.Errorf("check table %s: %w", table, err)
		}
		if hasData {
			return table, nil
		}
	}
	return "", nil
}

func (s pgRestoreTargetState) HasExistingData(ctx context.Context) (bool, error) {
	table, err := s.FirstNonEmptyTable(ctx)
	if err != nil {
		return false, err
	}
	return table != "", nil
}

func checkRestoreTargetEmpty(ctx context.Context, target restoreTargetState, force bool) error {
	if force {
		return nil
	}
	if finder, ok := target.(restoreTargetTableFinder); ok {
		table, err := finder.FirstNonEmptyTable(ctx)
		if err != nil {
			return fmt.Errorf("restore: check target database emptiness: %w", err)
		}
		if table != "" {
			return fmt.Errorf("%w: table %q already contains rows", ErrDatabaseNotEmpty, table)
		}
		return nil
	}
	hasData, err := target.HasExistingData(ctx)
	if err != nil {
		return fmt.Errorf("restore: check target database emptiness: %w", err)
	}
	if hasData {
		return ErrDatabaseNotEmpty
	}
	return nil
}

// Restore verifies the entire .tar.gz archive checksums before mutating any
// state, restores blobs write-before-commit, runs idempotent baseline
// migrations, restores all tables atomically inside one PostgreSQL transaction
// in strict FK parent-before-child order, resets all sequences, and removes
// <SearchIndexDir>/sync.seq so goby-search performs a clean cold rebuild.
func Restore(ctx context.Context, pool *pgxpool.Pool, blobStore blob.Store, opts RestoreOptions) (RestoreResult, error) {
	if pool == nil {
		return RestoreResult{}, errors.New("restore: nil postgres pool")
	}
	inPath := strings.TrimSpace(opts.InPath)
	if inPath == "" {
		return RestoreResult{}, errors.New("restore: empty input path")
	}

	// Phase 1: Full read-only verification of manifest, paths, and all SHA-256 checksums.
	verified, err := verifyBackupArchive(inPath)
	if err != nil {
		return RestoreResult{}, err
	}

	if len(verified.Manifest.Blobs) > 0 && blobStore == nil {
		return RestoreResult{}, errors.New("restore: archive contains blobs but blob store is nil")
	}

	// Ensure baseline schema (and optional security key rings table if backed up).
	if err := pg.Migrate(ctx, pool); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: migrate schema: %w", err)
	}
	if verified.HasSecurityKeys {
		if err := newPGSecurityKeyStore(pool).EnsureSchema(ctx); err != nil {
			return RestoreResult{}, fmt.Errorf("restore: ensure goby_security_key_rings schema: %w", err)
		}
	}

	// Fail fast before writing blobs if target DB is non-empty and --force is false.
	if err := checkRestoreTargetEmpty(ctx, pgRestoreTargetState{q: pool}, opts.Force); err != nil {
		return RestoreResult{}, err
	}

	// Phase 2: Restore blobs write-before-commit so every DB reference resolves immediately.
	blobsRestored := 0
	if len(verified.Manifest.Blobs) > 0 {
		blobsRestored, err = restoreBlobsFromArchive(ctx, inPath, blobStore, verified.Manifest.Blobs)
		if err != nil {
			return RestoreResult{}, err
		}
	}

	// Phase 3: Restore all PostgreSQL tables atomically inside a single transaction.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("restore: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = 0"); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: disable statement_timeout: %w", err)
	}

	// Re-check emptiness inside the transaction to prevent concurrent TOCTOU races.
	if err := checkRestoreTargetEmpty(ctx, pgRestoreTargetState{q: tx}, opts.Force); err != nil {
		return RestoreResult{}, err
	}

	if opts.Force {
		if err := truncatePersistentTablesTx(ctx, tx); err != nil {
			return RestoreResult{}, err
		}
	}

	if verified.InCanonicalOrder {
		if err := restoreTablesStreamingTx(ctx, tx, inPath); err != nil {
			return RestoreResult{}, err
		}
	} else {
		if err := restoreTablesStagedTx(ctx, tx, inPath); err != nil {
			return RestoreResult{}, err
		}
	}

	if err := resetAllSequencesTx(ctx, tx); err != nil {
		return RestoreResult{}, err
	}

	// Discard restore-triggered search_outbox entries; goby-search cold-rebuilds
	// cleanly after sync.seq removal.
	if _, err := tx.Exec(ctx, `TRUNCATE TABLE search_outbox RESTART IDENTITY`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: clear search_outbox: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: commit transaction: %w", err)
	}

	cursorReset, err := resetSearchIndexCursor(opts.SearchIndexDir)
	if err != nil {
		return RestoreResult{}, err
	}

	return RestoreResult{
		Manifest:          verified.Manifest,
		TotalRows:         verified.TotalRows,
		BlobsRestored:     blobsRestored,
		BlobBytes:         verified.TotalBlobBytes,
		SearchCursorReset: cursorReset,
	}, nil
}

func restoreBlobsFromArchive(ctx context.Context, archivePath string, blobStore blob.Store, manifestBlobs []BackupBlobManifest) (int, error) {
	expected := make(map[string]BackupBlobManifest, len(manifestBlobs))
	for _, bm := range manifestBlobs {
		expected[bm.Key] = bm
	}

	f, err := os.Open(archivePath)
	if err != nil {
		return 0, fmt.Errorf("restore: reopen archive for blobs: %w", err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("restore: reopen gzip for blobs: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	restored := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return restored, fmt.Errorf("restore: read tar header for blobs: %w", err)
		}
		parsed, err := validateArchiveEntry(hdr)
		if err != nil {
			return restored, err
		}
		if parsed.Kind != archiveEntryBlob {
			continue
		}
		exp, ok := expected[parsed.BlobKey]
		if !ok {
			return restored, fmt.Errorf("restore: unexpected blob %q during restore", parsed.BlobKey)
		}
		gotKey, gotSize, err := blobStore.Put(ctx, tr)
		if err != nil {
			return restored, fmt.Errorf("restore: put blob %s: %w", parsed.BlobKey, err)
		}
		if gotKey != exp.Key || gotSize != exp.Size {
			return restored, fmt.Errorf("restore: blob %s store mismatch: got key=%s size=%d want key=%s size=%d",
				parsed.BlobKey, gotKey, gotSize, exp.Key, exp.Size)
		}
		restored++
	}
	if restored != len(manifestBlobs) {
		return restored, fmt.Errorf("restore: restored %d blobs, manifest expected %d", restored, len(manifestBlobs))
	}
	return restored, nil
}

func truncatePersistentTablesTx(ctx context.Context, tx pgx.Tx) error {
	// Collect existing persistent tables in reverse FK order plus search_outbox.
	idents := make([]string, 0, len(backupCanonicalOrder)+1)
	for i := len(backupCanonicalOrder) - 1; i >= 0; i-- {
		table := backupCanonicalOrder[i]
		exists, err := pgTableExists(ctx, tx, table)
		if err != nil {
			return fmt.Errorf("restore: check table %s before truncate: %w", table, err)
		}
		if exists {
			idents = append(idents, pgx.Identifier{table}.Sanitize())
		}
	}
	idents = append(idents, pgx.Identifier{"search_outbox"}.Sanitize())

	q := fmt.Sprintf(`TRUNCATE TABLE %s RESTART IDENTITY CASCADE`, strings.Join(idents, ", "))
	if _, err := tx.Exec(ctx, q); err != nil {
		return fmt.Errorf("restore: truncate tables: %w", err)
	}
	return nil
}

func restoreTablesStreamingTx(ctx context.Context, tx pgx.Tx, archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("restore: reopen archive for tables: %w", err)
	}
	defer func() { _ = f.Close() }()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("restore: reopen gzip for tables: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("restore: read tar header for tables: %w", err)
		}
		parsed, err := validateArchiveEntry(hdr)
		if err != nil {
			return err
		}
		if parsed.Kind != archiveEntryTable {
			continue
		}
		if err := restoreOneTableFromReaderTx(ctx, tx, parsed.TableName, tr); err != nil {
			return err
		}
	}
	return nil
}

// restoreTablesStagedTx handles valid archives whose table entries were written
// outside canonical FK order by staging table JSONL files into a private temp
// directory and loading them in strict parent-before-child order.
func restoreTablesStagedTx(ctx context.Context, tx pgx.Tx, archivePath string) error {
	stageDir, err := os.MkdirTemp("", "goby-restore-stage-*")
	if err != nil {
		return fmt.Errorf("restore: create staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(stageDir) }()

	stagedFiles := make(map[string]string)

	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("restore: reopen archive for staging: %w", err)
	}
	gzr, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("restore: reopen gzip for staging: %w", err)
	}
	tr := tar.NewReader(gzr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			_ = gzr.Close()
			_ = f.Close()
			return fmt.Errorf("restore: read tar header for staging: %w", err)
		}
		parsed, err := validateArchiveEntry(hdr)
		if err != nil {
			_ = gzr.Close()
			_ = f.Close()
			return err
		}
		if parsed.Kind != archiveEntryTable {
			continue
		}
		dstPath := filepath.Join(stageDir, parsed.TableName+".jsonl")
		out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = gzr.Close()
			_ = f.Close()
			return fmt.Errorf("restore: stage table %s: %w", parsed.TableName, err)
		}
		if _, err := io.Copy(out, tr); err != nil {
			_ = out.Close()
			_ = gzr.Close()
			_ = f.Close()
			return fmt.Errorf("restore: copy staged table %s: %w", parsed.TableName, err)
		}
		if err := out.Close(); err != nil {
			_ = gzr.Close()
			_ = f.Close()
			return fmt.Errorf("restore: close staged table %s: %w", parsed.TableName, err)
		}
		stagedFiles[parsed.TableName] = dstPath
	}
	_ = gzr.Close()
	_ = f.Close()

	for _, table := range backupCanonicalOrder {
		p, ok := stagedFiles[table]
		if !ok {
			continue
		}
		sf, err := os.Open(p)
		if err != nil {
			return fmt.Errorf("restore: open staged table %s: %w", table, err)
		}
		err = restoreOneTableFromReaderTx(ctx, tx, table, sf)
		_ = sf.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func restoreOneTableFromReaderTx(ctx context.Context, tx pgx.Tx, table string, r io.Reader) error {
	if !isAllowedBackupTable(table) {
		return fmt.Errorf("restore: table %q not in allowlist", table)
	}

	// catalog_items insert triggers automatically populate library_item_counts;
	// clear before replaying the exact snapshotted library_item_counts rows.
	if table == "library_item_counts" {
		if _, err := tx.Exec(ctx, `DELETE FROM library_item_counts`); err != nil {
			return fmt.Errorf("restore: clear trigger-populated library_item_counts: %w", err)
		}
	}

	ident := pgx.Identifier{table}.Sanitize()
	insertSQL := fmt.Sprintf(`INSERT INTO %s SELECT * FROM json_populate_recordset(NULL::%s, $1::json)`, ident, ident)

	br := bufio.NewReaderSize(r, 64*1024)
	var batchBuf bytes.Buffer
	batchRows := 0

	flushBatch := func() error {
		if batchRows == 0 {
			return nil
		}
		batchBuf.WriteByte(']')
		if _, err := tx.Exec(ctx, insertSQL, batchBuf.String()); err != nil {
			return fmt.Errorf("restore: insert into %s: %w", table, err)
		}
		batchBuf.Reset()
		batchRows = 0
		return nil
	}

	for {
		line, err := br.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			if batchRows > 0 && (batchRows >= restoreBatchMaxRows || batchBuf.Len()+len(trimmed)+2 > restoreBatchMaxBytes) {
				if ferr := flushBatch(); ferr != nil {
					return ferr
				}
			}
			if batchRows == 0 {
				batchBuf.WriteByte('[')
			} else {
				batchBuf.WriteByte(',')
			}
			batchBuf.Write(trimmed)
			batchRows++
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("restore: read rows for %s: %w", table, err)
		}
	}

	if err := flushBatch(); err != nil {
		return err
	}

	// Advance catalog_items_search_seq_seq immediately after restoring
	// catalog_items so subsequent catalog_metadata insert triggers remain
	// strictly monotonic.
	if table == "catalog_items" {
		if err := resetSearchSeqTx(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func resetSearchSeqTx(ctx context.Context, tx pgx.Tx) error {
	var maxSeq *int64
	if err := tx.QueryRow(ctx, `SELECT MAX(search_seq) FROM catalog_items`).Scan(&maxSeq); err != nil {
		return fmt.Errorf("restore: query max search_seq: %w", err)
	}
	if maxSeq != nil && *maxSeq > 0 {
		if _, err := tx.Exec(ctx, `SELECT setval('catalog_items_search_seq_seq', $1, true)`, *maxSeq); err != nil {
			return fmt.Errorf("restore: setval catalog_items_search_seq_seq: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT setval('catalog_items_search_seq_seq', 1, false)`); err != nil {
		return fmt.Errorf("restore: reset catalog_items_search_seq_seq: %w", err)
	}
	return nil
}

func resetAllSequencesTx(ctx context.Context, tx pgx.Tx) error {
	for _, table := range backupSerialIDTables {
		var seqName *string
		if err := tx.QueryRow(ctx, `SELECT pg_get_serial_sequence($1, 'id')`, table).Scan(&seqName); err != nil {
			return fmt.Errorf("restore: lookup sequence for %s.id: %w", table, err)
		}
		if seqName == nil || *seqName == "" {
			continue
		}
		var maxID *int64
		q := fmt.Sprintf(`SELECT MAX(id) FROM %s`, pgx.Identifier{table}.Sanitize())
		if err := tx.QueryRow(ctx, q).Scan(&maxID); err != nil {
			return fmt.Errorf("restore: query max id for %s: %w", table, err)
		}
		if maxID != nil && *maxID > 0 {
			if _, err := tx.Exec(ctx, `SELECT setval($1, $2, true)`, *seqName, *maxID); err != nil {
				return fmt.Errorf("restore: setval %s: %w", *seqName, err)
			}
		} else {
			if _, err := tx.Exec(ctx, `SELECT setval($1, 1, false)`, *seqName); err != nil {
				return fmt.Errorf("restore: reset %s: %w", *seqName, err)
			}
		}
	}
	return resetSearchSeqTx(ctx, tx)
}

func resetSearchIndexCursor(searchIndexDir string) (bool, error) {
	dir := strings.TrimSpace(searchIndexDir)
	if dir == "" {
		return false, nil
	}
	seqPath := filepath.Join(dir, "sync.seq")
	err := os.Remove(seqPath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("restore: remove search sync cursor %q: %w", seqPath, err)
}
