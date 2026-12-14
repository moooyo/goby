package backup

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/s3client"
)

// RunBackupCLI executes `goby backup` and returns a POSIX exit code.
func RunBackupCLI(args []string) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	basePath := fs.String("base", "", "verified full archive for a differential backup")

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
		BasePath:     strings.TrimSpace(*basePath),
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
		"mode", res.Manifest.Mode,
		"degraded", res.Manifest.Degraded,
		"missing_rebuildable", len(res.Manifest.MissingRebuildable),
		"tables", len(res.Manifest.Tables),
		"rows", res.TotalRows,
		"blobs", len(res.Manifest.Blobs),
		"reused_blobs", len(res.Manifest.BaseKeys),
		"blob_bytes", res.BlobBytes,
	)
	return 0
}

// RunRestoreCLI executes `goby restore` and returns a POSIX exit code.
func RunRestoreCLI(args []string) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	basePath := fs.String("base", "", "verified full archive for a differential backup")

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
		BasePath:       strings.TrimSpace(*basePath),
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
		"mode", res.Manifest.Mode,
		"dataset_generation", res.DatasetGeneration,
		"degraded", res.Degraded,
		"missing_rebuildable", len(res.MissingRebuildable),
		"rebuild_jobs_scheduled", res.RebuildJobsScheduled,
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

// RunVerifyCLI validates the archive and its reference closure without opening
// any database or destination store. A degraded archive is reported distinctly.
func RunVerifyCLI(args []string) int {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	fs := flag.NewFlagSet("verify-backup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	basePath := fs.String("base", "", "verified full archive for a differential backup")
	path := fs.String("in", "", "backup archive")
	if fs.Parse(args) != nil || fs.NArg() != 0 || strings.TrimSpace(*path) == "" {
		logger.Error("usage: goby verify-backup --in <archive> [--base <full-archive>]")
		return 1
	}
	result, err := VerifyArchiveWithBase(*path, strings.TrimSpace(*basePath))
	if err != nil {
		logger.Error("archive verification failed", "err", err)
		return 1
	}
	logger.Info("archive verified", "format", result.Manifest.Format, "mode", result.Mode, "rows", result.TotalRows, "required", result.RequiredBlobCount, "rebuildable", result.RebuildableBlobCount, "degraded", result.Degraded, "missing_rebuildable", len(result.MissingRebuildable))
	return 0
}
