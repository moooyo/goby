package backup

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	BackupModeDifferential = "differential" // full metadata, changed CAS objects relative to one full archive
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
// cluster_events, compute_workers) are intentionally excluded.
var backupPersistentTables = []string{
	"users",
	"auth_sessions",
	"revocations",
	"libraries",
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
	"playback_terminal_receipts",
	"container_item_counts",
	"user_container_state",
	"library_item_counts",
	"playback_events",
	"audit_logs",
	"playback_buffering_policy",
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
	BaseKeys           []string              `json:"base_keys,omitempty"`
	Format             string                `json:"format"`
	Mode               string                `json:"mode,omitempty"`
	DatasetGeneration  string                `json:"dataset_generation,omitempty"`
	Degraded           bool                  `json:"degraded,omitempty"`
	CreatedAt          time.Time             `json:"created_at"`
	Tables             []BackupTableManifest `json:"tables"`
	Blobs              []BackupBlobManifest  `json:"blobs"`
	MissingRebuildable []BackupMissingBlob   `json:"missing_rebuildable,omitempty"`
}

// BackupOptions configures a consistent snapshot backup.
type BackupOptions struct {
	BasePath     string // optional verified full archive for differential CAS export
	OutPath      string
	IncludeBlobs bool
	PinTTL       time.Duration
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
	BasePath       string
	InPath         string
	Force          bool
	SearchIndexDir string
	Logger         *slog.Logger
}

// RestoreResult summarizes a completed restore.
type RestoreResult struct {
	Manifest             BackupManifest
	TotalRows            int64
	BlobsRestored        int
	BlobBytes            int64
	SearchCursorReset    bool
	DatasetGeneration    string
	Degraded             bool
	MissingRebuildable   []BackupMissingBlob
	RebuildJobsScheduled int
	ScheduledRebuildJobs []RestoreScheduledJob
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
	var base *verifiedBackupArchive
	if opts.BasePath != "" {
		if !opts.IncludeBlobs {
			return BackupResult{}, errors.New("backup: --base requires blob export")
		}
		if info, err := os.Stat(opts.BasePath); err != nil {
			return BackupResult{}, err
		} else if dst, err := os.Stat(outPath); err == nil && os.SameFile(info, dst) {
			return BackupResult{}, errors.New("backup: output must not replace its base")
		}
		var err error
		base, err = verifiedFullBase(opts.BasePath)
		if err != nil {
			return BackupResult{}, err
		}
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

	mode := BackupModeMetadataOnly
	if opts.IncludeBlobs {
		mode = BackupModeFull
	}

	manifest := BackupManifest{
		Format:    BackupFormatV1,
		Mode:      mode,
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

	if _, gen, err := loadDatasetGenerationRow(ctx, tx); err != nil {
		return BackupResult{}, fmt.Errorf("backup: read dataset generation: %w", err)
	} else if gen != "" {
		manifest.DatasetGeneration = gen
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

	var (
		blobRefs  []blobRefSummary
		pinHandle blob.GCPinHandle
	)
	if opts.IncludeBlobs {
		blobRefs, err = queryBackupBlobRefsTx(ctx, tx)
		if err != nil {
			return BackupResult{}, fmt.Errorf("backup: list referenced blobs: %w", err)
		}
		if base != nil {
			if base.Manifest.DatasetGeneration != manifest.DatasetGeneration {
				return BackupResult{}, errors.New("backup: base dataset generation mismatch")
			}
			manifest.Mode = BackupModeDifferential
			available := make(map[string]struct{}, len(base.Manifest.Blobs))
			for _, obj := range base.Manifest.Blobs {
				available[obj.Key] = struct{}{}
			}
			delta := blobRefs[:0]
			for _, ref := range blobRefs {
				if _, ok := available[ref.Key]; ok {
					manifest.BaseKeys = append(manifest.BaseKeys, ref.Key)
				} else {
					delta = append(delta, ref)
				}
			}
			blobRefs = delta
		}
		// Pin every exported blob against concurrent GC BEFORE releasing the
		// PostgreSQL snapshot transaction so a concurrent MarkAndSweep cannot
		// delete an unreferenced aged blob while export is streaming.
		pinHandle, err = pinReferencedBlobs(ctx, blobStore, blobRefs, opts.PinTTL)
		if err != nil {
			return BackupResult{}, fmt.Errorf("backup: pin referenced blobs against GC: %w", err)
		}
		if pinHandle != nil {
			defer func() {
				if rerr := pinHandle.Release(context.Background()); rerr != nil {
					logger.Warn("failed to release backup blob GC pin", "err", rerr)
				}
			}()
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
		exportedBlobs, missingRebuildable, blobBytes, err := exportReferencedBlobsToTar(ctx, blobStore, tw, blobRefs, createdAt, logger)
		if err != nil {
			return BackupResult{}, err
		}
		manifest.Blobs = exportedBlobs
		totalBlobBytes = blobBytes
		if len(missingRebuildable) > 0 {
			manifest.Degraded = true
			manifest.MissingRebuildable = missingRebuildable
		}
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return BackupResult{}, fmt.Errorf("backup: encode manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	if len(manifestBytes) > maxBackupManifestBytes {
		return BackupResult{}, fmt.Errorf("backup: manifest exceeds %d bytes", maxBackupManifestBytes)
	}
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

func pinReferencedBlobs(ctx context.Context, blobStore blob.Store, refs []blobRefSummary, ttl time.Duration) (blob.GCPinHandle, error) {
	if len(refs) == 0 || blobStore == nil {
		return nil, nil
	}
	pinner, ok := blobStore.(blob.GCPinner)
	if !ok {
		return nil, nil
	}
	keys := make([]string, 0, len(refs))
	for _, ref := range refs {
		keys = append(keys, ref.Key)
	}
	return pinner.PinKeys(ctx, keys, ttl)
}

func exportReferencedBlobsToTar(
	ctx context.Context,
	blobStore blob.Store,
	tw *tar.Writer,
	refs []blobRefSummary,
	modTime time.Time,
	logger *slog.Logger,
) ([]BackupBlobManifest, []BackupMissingBlob, int64, error) {
	exported := make([]BackupBlobManifest, 0, len(refs))
	var (
		missingRequired    []string
		missingRebuildable []BackupMissingBlob
		totalBytes         int64
	)
	for _, ref := range refs {
		bm, found, err := exportBlobToTar(ctx, blobStore, tw, ref.Key, modTime)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("backup: export blob %s: %w", ref.Key, err)
		}
		if !found {
			if ref.Required {
				missingRequired = append(missingRequired, fmt.Sprintf("%s (%s)", ref.Key, strings.Join(ref.Sources, ",")))
				continue
			}
			rem := ref.Remediation
			if rem == "" {
				rem = "rebuild_derived_artifact"
			}
			missingRebuildable = append(missingRebuildable, BackupMissingBlob{
				Key:         ref.Key,
				Sources:     ref.Sources,
				Remediation: rem,
			})
			if logger != nil {
				logger.Warn("rebuildable referenced blob missing from store; recording degraded backup obligation",
					"key", ref.Key,
					"sources", ref.Sources,
					"remediation", rem,
				)
			}
			continue
		}
		exported = append(exported, bm)
		totalBytes += bm.Size
	}
	if len(missingRequired) > 0 {
		return nil, nil, 0, fmt.Errorf("%w: %s", ErrIncompleteBackup, strings.Join(missingRequired, "; "))
	}
	return exported, missingRebuildable, totalBytes, nil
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
