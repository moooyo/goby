package backup

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
)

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
		var err error
		if table == "goby_security_key_rings" {
			query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s WHERE kind <> $1 LIMIT 1)`, pgx.Identifier{table}.Sanitize())
			err = s.q.QueryRow(ctx, query, DatasetGenerationKeyKind).Scan(&hasData)
		} else {
			query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM %s LIMIT 1)`, pgx.Identifier{table}.Sanitize())
			err = s.q.QueryRow(ctx, query).Scan(&hasData)
		}
		if err != nil {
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

// ensureSecurityKeyRingsSchema creates the lazily provisioned
// goby_security_key_rings table when restoring an archive that contains it.
// Schema matches cmd/goby/node_keys.go:pgSecurityKeyStore.EnsureSchema.
func ensureSecurityKeyRingsSchema(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS goby_security_key_rings (
			kind           TEXT PRIMARY KEY,
			active_epoch   INTEGER NOT NULL,
			active_key     BYTEA NOT NULL,
			previous_epoch INTEGER,
			previous_key   BYTEA,
			updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
		)
	`)
	return err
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

	// Phase 1: Full read-only verification of manifest, paths, all SHA-256 checksums,
	// and archive blob reference closure.
	verified, err := verifyWithBase(inPath, opts.BasePath)
	if err != nil {
		return RestoreResult{}, err
	}

	if len(verified.Manifest.Blobs)+len(verified.Inherited) > 0 && blobStore == nil {
		return RestoreResult{}, errors.New("restore: archive contains blobs but blob store is nil")
	}

	// Fail fast for metadata-only restores before mutating schema or blobs
	// when any required referenced blob is missing from the target store.
	if verified.EffectiveMode == BackupModeMetadataOnly {
		if _, err := verifyTargetBlobCoverage(ctx, blobStore, verified.RequiredBlobRefs, nil); err != nil {
			return RestoreResult{}, err
		}
	}

	// Ensure baseline schema (and security key rings table for dataset generation).
	if err := pg.Migrate(ctx, pool); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: migrate schema: %w", err)
	}
	if err := ensureSecurityKeyRingsSchema(ctx, pool); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: ensure goby_security_key_rings schema: %w", err)
	}

	// Fail fast before writing blobs if target DB is non-empty and --force is false.
	if err := checkRestoreTargetEmpty(ctx, pgRestoreTargetState{q: pool}, opts.Force); err != nil {
		return RestoreResult{}, err
	}

	// Phase 2: Restore blobs write-before-commit so every DB reference resolves immediately.
	blobsRestored := 0
	if len(verified.Inherited) > 0 {
		blobsRestored, err = restoreBlobsFromArchive(ctx, opts.BasePath, blobStore, verified.Inherited, true)
		if err != nil {
			return RestoreResult{}, err
		}
	}
	if len(verified.Manifest.Blobs) > 0 {
		n, err := restoreBlobsFromArchive(ctx, inPath, blobStore, verified.Manifest.Blobs, false)
		if err != nil {
			return RestoreResult{}, err
		}
		blobsRestored += n
	}

	// Compute the authoritative set of missing rebuildable blobs against the
	// target store after Phase 2 blob writes (covering both degraded full
	// archives and metadata-only archives) and re-verify required blobs.
	missingRebuildable, err := verifyTargetBlobCoverage(ctx, blobStore, verified.RequiredBlobRefs, verified.RebuildableBlobRefs)
	if err != nil {
		return RestoreResult{}, err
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

	// Capture any existing dataset generation epoch before --force truncation so
	// the newly assigned generation epoch advances strictly monotonically.
	prevDatasetEpoch, _, err := loadDatasetGenerationRow(ctx, tx)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("restore: read previous dataset generation: %w", err)
	}

	if opts.Force {
		if err := truncatePersistentTablesTx(ctx, tx); err != nil {
			return RestoreResult{}, err
		}
	} else {
		// Clear any auto-seeded dataset_generation row on an otherwise empty DB
		// so restoring tables/goby_security_key_rings.jsonl never collides on PK
		// before assignFreshDatasetGenerationTx writes the new generation.
		if _, err := tx.Exec(ctx, `DELETE FROM goby_security_key_rings WHERE kind = $1`, DatasetGenerationKeyKind); err != nil {
			return RestoreResult{}, fmt.Errorf("restore: clear initial dataset generation: %w", err)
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

	// Clear ephemeral playback leases if present so stale leases never survive restore.
	if hasLeases, err := pgTableExists(ctx, tx, "playback_active_leases"); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: check playback_active_leases: %w", err)
	} else if hasLeases {
		if _, err := tx.Exec(ctx, `TRUNCATE TABLE playback_active_leases`); err != nil {
			return RestoreResult{}, fmt.Errorf("restore: clear playback_active_leases: %w", err)
		}
	}

	// Clear ephemeral background jobs so pre-restore or prior-generation jobs
	// never execute against the restored dataset, then transactionally enqueue
	// durable rebuild jobs for every missing rebuildable blob obligation.
	if _, err := tx.Exec(ctx, `TRUNCATE TABLE jobs RESTART IDENTITY`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: clear jobs: %w", err)
	}
	scheduledJobs, err := scheduleRestoreRebuildJobsTx(ctx, tx, missingRebuildable)
	if err != nil {
		return RestoreResult{}, err
	}

	// Ensure search_outbox is empty and reset the pruned floor watermark;
	// every replica detects the new dataset generation and cold-rebuilds cleanly.
	if _, err := tx.Exec(ctx, `TRUNCATE TABLE search_outbox RESTART IDENTITY`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: clear search_outbox: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO search_outbox_state (id, pruned_txid, pruned_seq, updated_at)
		VALUES (1, '0'::xid8, 0, now())
		ON CONFLICT (id) DO UPDATE SET
			pruned_txid = '0'::xid8,
			pruned_seq = 0,
			updated_at = now()`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: reset search_outbox_state: %w", err)
	}
	if _, err := tx.Exec(ctx, `TRUNCATE TABLE cluster_events RESTART IDENTITY`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: clear cluster_events: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO cluster_events_state (id, pruned_txid, pruned_seq, updated_at)
		VALUES (1, '0'::xid8, 0, now())
		ON CONFLICT (id) DO UPDATE SET
			pruned_txid = '0'::xid8,
			pruned_seq = 0,
			updated_at = now()`); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: reset cluster_events_state: %w", err)
	}

	datasetGen, err := assignFreshDatasetGenerationTx(ctx, tx, prevDatasetEpoch, verified.Manifest.DatasetGeneration)
	if err != nil {
		return RestoreResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return RestoreResult{}, fmt.Errorf("restore: commit transaction: %w", err)
	}

	cursorReset, err := resetSearchIndexCursor(opts.SearchIndexDir)
	if err != nil {
		return RestoreResult{}, err
	}

	return RestoreResult{
		Manifest:             verified.Manifest,
		TotalRows:            verified.TotalRows,
		BlobsRestored:        blobsRestored,
		BlobBytes:            verified.TotalBlobBytes,
		SearchCursorReset:    cursorReset,
		DatasetGeneration:    datasetGen,
		Degraded:             len(missingRebuildable) > 0,
		MissingRebuildable:   missingRebuildable,
		RebuildJobsScheduled: len(scheduledJobs),
		ScheduledRebuildJobs: scheduledJobs,
	}, nil
}

func restoreBlobsFromArchive(ctx context.Context, archivePath string, blobStore blob.Store, manifestBlobs []BackupBlobManifest, subset bool) (int, error) {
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
		if !ok && subset {
			continue
		}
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
		delete(expected, parsed.BlobKey)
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

	ident := pgx.Identifier{table}.Sanitize()
	insertSQL := fmt.Sprintf(`INSERT INTO %s SELECT * FROM json_populate_recordset(NULL::%s, $1::json)`, ident, ident)

	// Source cluster XIDs are meaningless on a restored cluster. Assign the
	// local transaction to all restored account states, never replay old XIDs.
	if table == "users" {
		insertSQL = `INSERT INTO users SELECT u.* FROM jsonb_array_elements($1::jsonb) AS src(row_data)
		CROSS JOIN LATERAL jsonb_populate_record(NULL::users, row_data || jsonb_build_object('auth_state_txid',pg_current_xact_id()::text)) AS u`
	}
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
	return nil
}

func verifyTargetBlobCoverage(
	ctx context.Context,
	blobStore blob.Store,
	requiredRefs []blobRefSummary,
	rebuildableRefs []blobRefSummary,
) ([]BackupMissingBlob, error) {
	if len(requiredRefs) == 0 && len(rebuildableRefs) == 0 {
		return nil, nil
	}
	if blobStore == nil {
		if len(requiredRefs) > 0 {
			return nil, fmt.Errorf("%w: blob store is nil (%d required blobs referenced)", ErrMissingRequiredBlobs, len(requiredRefs))
		}
		missing := make([]BackupMissingBlob, 0, len(rebuildableRefs))
		for _, ref := range rebuildableRefs {
			rem := ref.Remediation
			if rem == "" {
				rem = "rebuild_derived_artifact"
			}
			missing = append(missing, BackupMissingBlob{
				Key:         ref.Key,
				Sources:     ref.Sources,
				Remediation: rem,
			})
		}
		return missing, nil
	}

	var missingRequired []string
	for _, ref := range requiredRefs {
		if _, err := blobStore.Stat(ctx, ref.Key); err != nil {
			if errors.Is(err, blob.ErrNotFound) {
				missingRequired = append(missingRequired, fmt.Sprintf("%s (%s)", ref.Key, strings.Join(ref.Sources, ",")))
				continue
			}
			return nil, fmt.Errorf("restore: stat required blob %s: %w", ref.Key, err)
		}
	}
	if len(missingRequired) > 0 {
		return nil, fmt.Errorf("%w: %s", ErrMissingRequiredBlobs, strings.Join(missingRequired, "; "))
	}

	var missingRebuildable []BackupMissingBlob
	for _, ref := range rebuildableRefs {
		if _, err := blobStore.Stat(ctx, ref.Key); err != nil {
			if errors.Is(err, blob.ErrNotFound) {
				rem := ref.Remediation
				if rem == "" {
					rem = "rebuild_derived_artifact"
				}
				missingRebuildable = append(missingRebuildable, BackupMissingBlob{
					Key:         ref.Key,
					Sources:     ref.Sources,
					Remediation: rem,
				})
				continue
			}
			return nil, fmt.Errorf("restore: stat rebuildable blob %s: %w", ref.Key, err)
		}
	}
	return missingRebuildable, nil
}

func resetSearchIndexCursor(searchIndexDir string) (bool, error) {
	dir := strings.TrimSpace(searchIndexDir)
	if dir == "" {
		return false, nil
	}
	removed := false
	for _, name := range []string{"sync.seq", "sync.gen"} {
		p := filepath.Join(dir, name)
		err := os.Remove(p)
		if err == nil {
			removed = true
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		return removed, fmt.Errorf("restore: remove search sync state %q: %w", p, err)
	}
	return removed, nil
}
