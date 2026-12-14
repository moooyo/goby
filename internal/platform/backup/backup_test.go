package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/pg"
)

func requirePG17TestURL(t *testing.T) string {
	t.Helper()
	u := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if u == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run real PostgreSQL 17 integration tests")
	}
	return u
}

func resetCleanRoomDB(t *testing.T, ctx context.Context, dbURL string) *pgxpool.Pool {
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

type tarSpecEntry struct {
	Name     string
	Body     []byte
	Typeflag byte
	Linkname string
}

func writeTestTarGz(t *testing.T, entries []tarSpecEntry) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "test-backup.tar.gz")
	f, err := os.Create(p)
	if err != nil {
		t.Fatalf("create test archive: %v", err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	for _, e := range entries {
		tf := e.Typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.Name,
			Mode:     0o600,
			Size:     int64(len(e.Body)),
			ModTime:  time.Unix(1700000000, 0).UTC(),
			Typeflag: tf,
			Linkname: e.Linkname,
			Format:   tar.FormatPAX,
		}
		if tf != tar.TypeReg && tf != tar.TypeRegA {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %q: %v", e.Name, err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write(e.Body); err != nil {
				t.Fatalf("write tar body %q: %v", e.Name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
	return p
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestBackupManifestEncodingDecoding(t *testing.T) {
	created := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	orig := BackupManifest{
		Format:    BackupFormatV1,
		CreatedAt: created,
		Tables: []BackupTableManifest{
			{Name: "users", Rows: 2, SHA256: sha256Hex([]byte("users"))},
			{Name: "libraries", Rows: 0, SHA256: sha256Hex(nil)},
		},
		Blobs: []BackupBlobManifest{
			{Key: sha256Hex([]byte("poster")), Size: 6, SHA256: sha256Hex([]byte("poster"))},
		},
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	var decoded BackupManifest
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if decoded.Format != BackupFormatV1 {
		t.Fatalf("format = %q, want %q", decoded.Format, BackupFormatV1)
	}
	if !decoded.CreatedAt.Equal(created) {
		t.Fatalf("created_at = %v, want %v", decoded.CreatedAt, created)
	}
	if len(decoded.Tables) != 2 || decoded.Tables[0] != orig.Tables[0] || decoded.Tables[1] != orig.Tables[1] {
		t.Fatalf("tables mismatch: got %+v want %+v", decoded.Tables, orig.Tables)
	}
	if len(decoded.Blobs) != 1 || decoded.Blobs[0] != orig.Blobs[0] {
		t.Fatalf("blobs mismatch: got %+v want %+v", decoded.Blobs, orig.Blobs)
	}

	// Verify empty slices encode as [] rather than null.
	empty := BackupManifest{
		Format:    BackupFormatV1,
		CreatedAt: created,
		Tables:    []BackupTableManifest{},
		Blobs:     []BackupBlobManifest{},
	}
	emptyRaw, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("marshal empty manifest: %v", err)
	}
	if strings.Contains(string(emptyRaw), "null") {
		t.Fatalf("expected empty slices to serialize as [], got %s", emptyRaw)
	}
}

func TestBackupTableCoverageMatchesBaselineSchema(t *testing.T) {
	migrations, err := pg.LoadMigrations()
	if err != nil {
		t.Fatalf("LoadMigrations: %v", err)
	}
	re := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+)`)

	skipped := map[string]bool{
		"goby_schema_migrations":  true,
		"goby_security_key_rings": true,
		"search_outbox":           true,
		"search_outbox_state":     true,
		"jobs":                    true,
		"cluster_events":          true,
		"cluster_events_state":    true,
		"compute_workers":         true,
		"playback_active_leases":  true,
	}

	persistentSet := make(map[string]bool, len(backupPersistentTables))
	for _, tbl := range backupPersistentTables {
		if persistentSet[tbl] {
			t.Fatalf("duplicate table %q in backupPersistentTables", tbl)
		}
		persistentSet[tbl] = true
	}

	schemaTables := make(map[string]bool)
	for _, m := range migrations {
		for _, match := range re.FindAllStringSubmatch(m.SQL, -1) {
			tbl := match[1]
			schemaTables[tbl] = true
			if !skipped[tbl] && !persistentSet[tbl] {
				t.Errorf("baseline table %q is neither in backupPersistentTables nor in skipped ephemeral list", tbl)
			}
			if skipped[tbl] && persistentSet[tbl] {
				t.Errorf("table %q is in both skipped list and backupPersistentTables", tbl)
			}
		}
	}
	for _, tbl := range backupPersistentTables {
		if !schemaTables[tbl] {
			t.Errorf("backupPersistentTables contains unknown table %q not found in migrations", tbl)
		}
	}
}

func TestRestoreVerifyValidAndTamperDetection(t *testing.T) {
	usersRow := []byte("{\"id\":1,\"username\":\"alice\"}\n")
	blobData := []byte("synthetic-poster-jpeg-bytes")
	blobKey := sha256Hex(blobData)

	validManifest := BackupManifest{
		Format:    BackupFormatV1,
		CreatedAt: time.Now().UTC(),
		Tables: []BackupTableManifest{
			{Name: "users", Rows: 1, SHA256: sha256Hex(usersRow)},
		},
		Blobs: []BackupBlobManifest{
			{Key: blobKey, Size: int64(len(blobData)), SHA256: blobKey},
		},
	}
	manifestBytes, err := json.Marshal(validManifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}

	t.Run("valid_archive", func(t *testing.T) {
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: manifestBytes},
		})
		v, err := verifyBackupArchive(p)
		if err != nil {
			t.Fatalf("verifyBackupArchive(valid): %v", err)
		}
		if v.TotalRows != 1 || v.TotalBlobBytes != int64(len(blobData)) || !v.InCanonicalOrder {
			t.Fatalf("unexpected verified summary: %+v", v)
		}
	})

	t.Run("tampered_table_sha256", func(t *testing.T) {
		tamperedRow := []byte("{\"id\":1,\"username\":\"mallory\"}\n")
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: tamperedRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: manifestBytes},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("expected SHA-256 mismatch error, got %v", err)
		}
	})

	t.Run("tampered_blob_bytes", func(t *testing.T) {
		tamperedBlob := []byte("corrupted-poster-jpeg-bytes")
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "blobs/" + blobKey, Body: tamperedBlob},
			{Name: "manifest.json", Body: manifestBytes},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "SHA-256 mismatch") {
			t.Fatalf("expected blob SHA-256 mismatch error, got %v", err)
		}
	})

	t.Run("row_count_mismatch", func(t *testing.T) {
		badManifest := validManifest
		badManifest.Tables = []BackupTableManifest{
			{Name: "users", Rows: 99, SHA256: sha256Hex(usersRow)},
		}
		raw, _ := json.Marshal(badManifest)
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: raw},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "row count mismatch") {
			t.Fatalf("expected row count mismatch error, got %v", err)
		}
	})

	t.Run("invalid_json_row", func(t *testing.T) {
		badRow := []byte("not-json-at-all\n")
		badManifest := validManifest
		badManifest.Tables = []BackupTableManifest{
			{Name: "users", Rows: 1, SHA256: sha256Hex(badRow)},
		}
		raw, _ := json.Marshal(badManifest)
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: badRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: raw},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "not a valid JSON object") {
			t.Fatalf("expected invalid JSON row error, got %v", err)
		}
	})

	t.Run("unsupported_format", func(t *testing.T) {
		badManifest := validManifest
		badManifest.Format = "goby.backup.v99"
		raw, _ := json.Marshal(badManifest)
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: raw},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "unsupported backup format") {
			t.Fatalf("expected unsupported format error, got %v", err)
		}
	})

	t.Run("missing_manifest", func(t *testing.T) {
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "missing manifest.json") {
			t.Fatalf("expected missing manifest error, got %v", err)
		}
	})

	t.Run("unmanifested_table", func(t *testing.T) {
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "tables/libraries.jsonl", Body: nil},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: manifestBytes},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "unmanifested table") {
			t.Fatalf("expected unmanifested table error, got %v", err)
		}
	})

	t.Run("missing_manifested_blob", func(t *testing.T) {
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "manifest.json", Body: manifestBytes},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "missing blob") {
			t.Fatalf("expected missing blob error, got %v", err)
		}
	})

	t.Run("out_of_order_tables_flagged", func(t *testing.T) {
		sessRow := []byte("{\"id\":1,\"user_id\":1}\n")
		m := BackupManifest{
			Format:    BackupFormatV1,
			CreatedAt: time.Now().UTC(),
			Tables: []BackupTableManifest{
				{Name: "auth_sessions", Rows: 1, SHA256: sha256Hex(sessRow)},
				{Name: "users", Rows: 1, SHA256: sha256Hex(usersRow)},
			},
			Blobs: []BackupBlobManifest{},
		}
		raw, _ := json.Marshal(m)
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/auth_sessions.jsonl", Body: sessRow},
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "manifest.json", Body: raw},
		})
		v, err := verifyBackupArchive(p)
		if err != nil {
			t.Fatalf("verifyBackupArchive(out_of_order): %v", err)
		}
		if v.InCanonicalOrder {
			t.Fatal("expected InCanonicalOrder=false when child table precedes parent table")
		}
	})

	t.Run("duplicate_archive_entry", func(t *testing.T) {
		p := writeTestTarGz(t, []tarSpecEntry{
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "tables/users.jsonl", Body: usersRow},
			{Name: "blobs/" + blobKey, Body: blobData},
			{Name: "manifest.json", Body: manifestBytes},
		})
		_, err := verifyBackupArchive(p)
		if err == nil || !strings.Contains(err.Error(), "duplicate archive entry") {
			t.Fatalf("expected duplicate archive entry error, got %v", err)
		}
	})
}

func TestRestoreRejectsPathTraversalAndUnknownEntries(t *testing.T) {
	manifest := BackupManifest{
		Format:    BackupFormatV1,
		CreatedAt: time.Now().UTC(),
		Tables:    []BackupTableManifest{},
		Blobs:     []BackupBlobManifest{},
	}
	manifestBytes, _ := json.Marshal(manifest)

	cases := []struct {
		name  string
		entry tarSpecEntry
	}{
		{name: "dotdot_root", entry: tarSpecEntry{Name: "../evil.txt", Body: []byte("x")}},
		{name: "dotdot_tables", entry: tarSpecEntry{Name: "tables/../../etc/passwd", Body: []byte("x")}},
		{name: "absolute_path", entry: tarSpecEntry{Name: "/etc/passwd", Body: []byte("x")}},
		{name: "backslash_path", entry: tarSpecEntry{Name: `tables\users.jsonl`, Body: []byte("x")}},
		{name: "dotdot_blobs", entry: tarSpecEntry{Name: "blobs/../../secret", Body: []byte("x")}},
		{name: "symlink_entry", entry: tarSpecEntry{Name: "tables/users.jsonl", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		{name: "unknown_table", entry: tarSpecEntry{Name: "tables/evil_table.jsonl", Body: []byte("{}\n")}},
		{name: "invalid_blob_key", entry: tarSpecEntry{Name: "blobs/not-a-sha256", Body: []byte("x")}},
		{name: "unknown_top_level", entry: tarSpecEntry{Name: "extra/payload.bin", Body: []byte("x")}},
		{name: "nested_table_subdir", entry: tarSpecEntry{Name: "tables/sub/users.jsonl", Body: []byte("{}\n")}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeTestTarGz(t, []tarSpecEntry{
				tc.entry,
				{Name: "manifest.json", Body: manifestBytes},
			})
			if _, err := verifyBackupArchive(p); err == nil {
				t.Fatalf("expected archive with entry %q (type=%q) to be rejected", tc.entry.Name, tc.entry.Typeflag)
			}
		})
	}
}

type stubRestoreTargetState struct {
	hasData bool
	err     error
}

func (s stubRestoreTargetState) HasExistingData(_ context.Context) (bool, error) {
	return s.hasData, s.err
}

func TestRestoreRefusesNonEmptyWithoutForce(t *testing.T) {
	ctx := context.Background()

	if err := checkRestoreTargetEmpty(ctx, stubRestoreTargetState{hasData: true}, false); !errors.Is(err, ErrDatabaseNotEmpty) {
		t.Fatalf("non-empty without force: got %v, want ErrDatabaseNotEmpty", err)
	}
	if err := checkRestoreTargetEmpty(ctx, stubRestoreTargetState{hasData: true}, true); err != nil {
		t.Fatalf("non-empty with force: got %v, want nil", err)
	}
	if err := checkRestoreTargetEmpty(ctx, stubRestoreTargetState{hasData: false}, false); err != nil {
		t.Fatalf("empty without force: got %v, want nil", err)
	}
	sentinel := errors.New("db unreachable")
	if err := checkRestoreTargetEmpty(ctx, stubRestoreTargetState{err: sentinel}, false); !errors.Is(err, sentinel) {
		t.Fatalf("query error without force: got %v, want %v", err, sentinel)
	}
}

type fakeBoolRow struct {
	val bool
	err error
}

func (r fakeBoolRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != 1 {
		return fmt.Errorf("unexpected scan dest count: %d", len(dest))
	}
	b, ok := dest[0].(*bool)
	if !ok {
		return fmt.Errorf("unexpected scan dest type: %T", dest[0])
	}
	*b = r.val
	return nil
}

type fakeRestoreQuerier struct {
	existingOptional map[string]bool
	nonEmptyTables   map[string]bool
	queriedTables    []string
}

func (q *fakeRestoreQuerier) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "to_regclass") {
		if len(args) != 1 {
			return fakeBoolRow{err: fmt.Errorf("unexpected to_regclass args: %v", args)}
		}
		name, _ := args[0].(string)
		name = strings.TrimPrefix(name, "public.")
		return fakeBoolRow{val: q.existingOptional[name]}
	}
	for _, tbl := range backupCanonicalOrder {
		if strings.Contains(sql, pgx.Identifier{tbl}.Sanitize()) {
			q.queriedTables = append(q.queriedTables, tbl)
			return fakeBoolRow{val: q.nonEmptyTables[tbl]}
		}
	}
	return fakeBoolRow{err: fmt.Errorf("unexpected query: %s", sql)}
}

func TestRestoreChecksAllBackedUpTablesForExistingData(t *testing.T) {
	ctx := context.Background()

	t.Run("empty_db_without_optional_table", func(t *testing.T) {
		fq := &fakeRestoreQuerier{}
		target := pgRestoreTargetState{q: fq}
		hasData, err := target.HasExistingData(ctx)
		if err != nil || hasData {
			t.Fatalf("HasExistingData(empty) = (%v, %v), want (false, nil)", hasData, err)
		}
		if len(fq.queriedTables) != len(backupPersistentTables) {
			t.Fatalf("queried %d tables, want %d persistent tables (optional table absent)",
				len(fq.queriedTables), len(backupPersistentTables))
		}
		if err := checkRestoreTargetEmpty(ctx, target, false); err != nil {
			t.Fatalf("checkRestoreTargetEmpty(empty, force=false) = %v, want nil", err)
		}
	})

	t.Run("zero_users_zero_libraries_nonempty_entities", func(t *testing.T) {
		fq := &fakeRestoreQuerier{
			nonEmptyTables: map[string]bool{"entities": true},
		}
		target := pgRestoreTargetState{q: fq}
		hasData, err := target.HasExistingData(ctx)
		if err != nil || !hasData {
			t.Fatalf("HasExistingData(entities) = (%v, %v), want (true, nil)", hasData, err)
		}
		err = checkRestoreTargetEmpty(ctx, target, false)
		if !errors.Is(err, ErrDatabaseNotEmpty) || !strings.Contains(err.Error(), "entities") {
			t.Fatalf("checkRestoreTargetEmpty(entities, force=false) = %v, want ErrDatabaseNotEmpty naming entities", err)
		}
		if err := checkRestoreTargetEmpty(ctx, target, true); err != nil {
			t.Fatalf("checkRestoreTargetEmpty(entities, force=true) = %v, want nil", err)
		}
	})

	t.Run("zero_users_zero_libraries_nonempty_security_key_rings", func(t *testing.T) {
		fq := &fakeRestoreQuerier{
			existingOptional: map[string]bool{"goby_security_key_rings": true},
			nonEmptyTables:   map[string]bool{"goby_security_key_rings": true},
		}
		target := pgRestoreTargetState{q: fq}
		hasData, err := target.HasExistingData(ctx)
		if err != nil || !hasData {
			t.Fatalf("HasExistingData(goby_security_key_rings) = (%v, %v), want (true, nil)", hasData, err)
		}
		err = checkRestoreTargetEmpty(ctx, target, false)
		if !errors.Is(err, ErrDatabaseNotEmpty) || !strings.Contains(err.Error(), "goby_security_key_rings") {
			t.Fatalf("checkRestoreTargetEmpty(goby_security_key_rings, force=false) = %v, want ErrDatabaseNotEmpty naming goby_security_key_rings", err)
		}
		if err := checkRestoreTargetEmpty(ctx, target, true); err != nil {
			t.Fatalf("checkRestoreTargetEmpty(goby_security_key_rings, force=true) = %v, want nil", err)
		}
	})
}

func TestRestoreSearchIndexCursorReset(t *testing.T) {
	if reset, err := resetSearchIndexCursor(""); err != nil || reset {
		t.Fatalf("empty dir: got (%v, %v), want (false, nil)", reset, err)
	}

	dir := t.TempDir()
	seqPath := filepath.Join(dir, "sync.seq")
	genPath := filepath.Join(dir, "sync.gen")
	if err := os.WriteFile(seqPath, []byte("42:10\n"), 0o644); err != nil {
		t.Fatalf("write sync.seq: %v", err)
	}
	if err := os.WriteFile(genPath, []byte("g1-abcdef\n"), 0o644); err != nil {
		t.Fatalf("write sync.gen: %v", err)
	}

	reset, err := resetSearchIndexCursor(dir)
	if err != nil || !reset {
		t.Fatalf("first reset: got (%v, %v), want (true, nil)", reset, err)
	}
	if _, err := os.Stat(seqPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync.seq still exists after reset: err=%v", err)
	}
	if _, err := os.Stat(genPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync.gen still exists after reset: err=%v", err)
	}

	reset, err = resetSearchIndexCursor(dir)
	if err != nil || reset {
		t.Fatalf("second reset (already absent): got (%v, %v), want (false, nil)", reset, err)
	}
}

func TestBackupExportFailsOnMissingRequiredAndRecordsRebuildableDegraded(t *testing.T) {
	ctx := context.Background()
	store := blob.NewMemoryStore()

	posterBytes := []byte("custom-poster-bytes")
	posterKey, _, err := store.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("Put poster: %v", err)
	}
	missingCustomPosterKey := sha256Hex([]byte("missing-custom-poster"))
	missingIdxKey := sha256Hex([]byte("missing-index-blob"))
	missingTrickplayKey := sha256Hex([]byte("missing-trickplay-bif"))
	missingEmbeddedSubKey := sha256Hex([]byte("missing-embedded-sub"))

	t.Run("missing_required_artwork_fails_full_export", func(t *testing.T) {
		acc := newBlobRefAccumulator()
		acc.add(posterKey, "catalog_metadata.artwork:poster", true, "")
		acc.add(missingCustomPosterKey, "catalog_metadata.artwork:backdrop", true, "")
		acc.add(missingIdxKey, "media_assets.index_blob_key", false, RemediationRebuildMediaIndex)

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_, _, _, err := exportReferencedBlobsToTar(ctx, store, tw, acc.summaries(), time.Now().UTC(), nil)
		if !errors.Is(err, ErrIncompleteBackup) {
			t.Fatalf("expected ErrIncompleteBackup for missing required artwork, got %v", err)
		}
		if !strings.Contains(err.Error(), missingCustomPosterKey) {
			t.Fatalf("expected error to name missing required key %s, got %v", missingCustomPosterKey, err)
		}
	})

	t.Run("shared_key_required_wins_over_rebuildable", func(t *testing.T) {
		acc := newBlobRefAccumulator()
		acc.add(missingIdxKey, "media_assets.index_blob_key", false, RemediationRebuildMediaIndex)
		acc.add(missingIdxKey, "collections.poster_blob_key", true, "")

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		_, _, _, err := exportReferencedBlobsToTar(ctx, store, tw, acc.summaries(), time.Now().UTC(), nil)
		if !errors.Is(err, ErrIncompleteBackup) {
			t.Fatalf("expected required provenance to override rebuildable, got %v", err)
		}
	})

	t.Run("missing_rebuildable_only_succeeds_as_degraded_with_remediation", func(t *testing.T) {
		acc := newBlobRefAccumulator()
		acc.add(posterKey, "catalog_metadata.artwork:poster", true, "")
		acc.add(missingIdxKey, "media_assets.index_blob_key", false, RemediationRebuildMediaIndex)
		acc.add(missingTrickplayKey, "media_attachments.trickplay", false, RemediationRebuildTrickplay)
		acc.add(missingEmbeddedSubKey, "media_streams.embedded_subtitle", false, RemediationExtractEmbeddedSubtitle)

		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		exported, missingReb, totalBytes, err := exportReferencedBlobsToTar(ctx, store, tw, acc.summaries(), time.Now().UTC(), nil)
		if err != nil {
			t.Fatalf("expected degraded export to succeed when only rebuildable blobs are missing: %v", err)
		}
		if len(exported) != 1 || exported[0].Key != posterKey || totalBytes != int64(len(posterBytes)) {
			t.Fatalf("unexpected exported blobs: %+v (bytes=%d)", exported, totalBytes)
		}
		if len(missingReb) != 3 {
			t.Fatalf("expected 3 missing rebuildable records, got %+v", missingReb)
		}
		remByKey := make(map[string]string, len(missingReb))
		for _, m := range missingReb {
			remByKey[m.Key] = m.Remediation
		}
		if remByKey[missingIdxKey] != RemediationRebuildMediaIndex ||
			remByKey[missingTrickplayKey] != RemediationRebuildTrickplay ||
			remByKey[missingEmbeddedSubKey] != RemediationExtractEmbeddedSubtitle {
			t.Fatalf("unexpected remediations: %+v", remByKey)
		}
	})
}

func TestBackupGCPinProtectsExportAcrossConcurrentMarkAndSweep(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	root := t.TempDir()

	cas, err := blob.NewLocalCAS(root, blob.WithClock(func() time.Time { return base }), blob.WithMinGracePeriod(0))
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	posterBytes := []byte("aged-custom-poster-about-to-be-unreferenced")
	posterKey, _, err := cas.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	oldTS := base.Add(-14 * 24 * time.Hour)
	blobFile := filepath.Join(root, posterKey[0:2], posterKey[2:4], posterKey)
	if err := os.Chtimes(blobFile, oldTS, oldTS); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	acc := newBlobRefAccumulator()
	acc.add(posterKey, "catalog_metadata.artwork:poster", true, "")
	refs := acc.summaries()

	// 1. Pin referenced blobs before snapshot release.
	pin, err := pinReferencedBlobs(ctx, cas, refs, time.Hour)
	if err != nil {
		t.Fatalf("pinReferencedBlobs: %v", err)
	}

	// 2. Simulate snapshot release followed by concurrent GC after DB removed the reference.
	gcRes, err := blob.MarkAndSweep(ctx, cas, map[string]struct{}{}, base, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("MarkAndSweep during backup: %v", err)
	}
	if gcRes.Deleted != 0 || gcRes.PinnedRetained != 1 {
		t.Fatalf("expected GC pin to protect blob during export, got %+v", gcRes)
	}

	// 3. Export succeeds because the pinned blob is still intact.
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	exported, missingReb, _, err := exportReferencedBlobsToTar(ctx, cas, tw, refs, base, nil)
	if err != nil {
		t.Fatalf("exportReferencedBlobsToTar: %v", err)
	}
	if len(exported) != 1 || exported[0].Key != posterKey || len(missingReb) != 0 {
		t.Fatalf("unexpected export result: exported=%+v missing=%+v", exported, missingReb)
	}

	// 4. Release pin; subsequent GC cleanly reclaims the unreferenced old blob.
	if err := pin.Release(ctx); err != nil {
		t.Fatalf("pin.Release: %v", err)
	}
	gcAfter, err := blob.MarkAndSweep(ctx, cas, map[string]struct{}{}, base, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("MarkAndSweep after release: %v", err)
	}
	if gcAfter.Deleted != 1 {
		t.Fatalf("expected unreferenced blob reclaimed after pin release, got %+v", gcAfter)
	}
}

func TestVerifyArchiveReferenceClosureAndTargetBlobCoverage(t *testing.T) {
	ctx := context.Background()
	posterData := []byte("custom-poster-image")
	posterKey := sha256Hex(posterData)
	extSubData := []byte("1\n00:00:01,000 --> 00:00:02,000\nHi\n")
	extSubKey := sha256Hex(extSubData)
	idxKey := sha256Hex([]byte("rebuildable-index-bytes"))
	bifKey := sha256Hex([]byte("rebuildable-trickplay-bif"))

	metaRow := []byte(fmt.Sprintf("{\"item_id\":1,\"artwork\":{\"poster\":%q}}\n", posterKey))
	streamRow := []byte(fmt.Sprintf("{\"asset_id\":1,\"stream_index\":100,\"is_external\":true,\"blob_key\":%q}\n", extSubKey))
	assetRow := []byte(fmt.Sprintf("{\"id\":1,\"index_blob_key\":%q}\n", idxKey))
	attRow := []byte(fmt.Sprintf("{\"asset_id\":1,\"filename\":\"trickplay.bif\",\"mime_type\":\"application/x-bif\",\"blob_key\":%q}\n", bifKey))

	tables := []BackupTableManifest{
		{Name: "media_assets", Rows: 1, SHA256: sha256Hex(assetRow)},
		{Name: "media_streams", Rows: 1, SHA256: sha256Hex(streamRow)},
		{Name: "media_attachments", Rows: 1, SHA256: sha256Hex(attRow)},
		{Name: "catalog_metadata", Rows: 1, SHA256: sha256Hex(metaRow)},
	}
	tableEntries := []tarSpecEntry{
		{Name: "tables/media_assets.jsonl", Body: assetRow},
		{Name: "tables/media_streams.jsonl", Body: streamRow},
		{Name: "tables/media_attachments.jsonl", Body: attRow},
		{Name: "tables/catalog_metadata.jsonl", Body: metaRow},
	}

	t.Run("full_archive_missing_required_poster_rejected", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeFull,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs: []BackupBlobManifest{
				{Key: extSubKey, Size: int64(len(extSubData)), SHA256: extSubKey},
			},
			MissingRebuildable: []BackupMissingBlob{
				{Key: idxKey, Remediation: RemediationRebuildMediaIndex},
				{Key: bifKey, Remediation: RemediationRebuildTrickplay},
			},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "blobs/" + extSubKey, Body: extSubData},
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		if _, err := VerifyArchive(p); !errors.Is(err, ErrMissingRequiredBlobs) {
			t.Fatalf("expected ErrMissingRequiredBlobs for missing poster, got %v", err)
		}
	})

	t.Run("full_archive_cannot_downgrade_required_blob_to_missing_rebuildable", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeFull,
			Degraded:  true,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs: []BackupBlobManifest{
				{Key: extSubKey, Size: int64(len(extSubData)), SHA256: extSubKey},
			},
			MissingRebuildable: []BackupMissingBlob{
				{Key: posterKey, Remediation: "pretend_rebuildable"},
				{Key: idxKey, Remediation: RemediationRebuildMediaIndex},
				{Key: bifKey, Remediation: RemediationRebuildTrickplay},
			},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "blobs/" + extSubKey, Body: extSubData},
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		if _, err := VerifyArchive(p); !errors.Is(err, ErrMissingRequiredBlobs) {
			t.Fatalf("expected ErrMissingRequiredBlobs when required blob downgraded, got %v", err)
		}
	})

	t.Run("full_archive_undeclared_missing_rebuildable_rejected", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeFull,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs: []BackupBlobManifest{
				{Key: posterKey, Size: int64(len(posterData)), SHA256: posterKey},
				{Key: extSubKey, Size: int64(len(extSubData)), SHA256: extSubKey},
			},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "blobs/" + posterKey, Body: posterData},
			tarSpecEntry{Name: "blobs/" + extSubKey, Body: extSubData},
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		if _, err := VerifyArchive(p); err == nil || !strings.Contains(err.Error(), "undeclared rebuildable") {
			t.Fatalf("expected undeclared rebuildable error, got %v", err)
		}
	})

	t.Run("full_archive_degraded_with_named_remediations_accepted", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeFull,
			Degraded:  true,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs: []BackupBlobManifest{
				{Key: posterKey, Size: int64(len(posterData)), SHA256: posterKey},
				{Key: extSubKey, Size: int64(len(extSubData)), SHA256: extSubKey},
			},
			MissingRebuildable: []BackupMissingBlob{
				{Key: idxKey, Sources: []string{"media_assets.index_blob_key"}, Remediation: RemediationRebuildMediaIndex},
				{Key: bifKey, Sources: []string{"media_attachments.trickplay"}, Remediation: RemediationRebuildTrickplay},
			},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "blobs/" + posterKey, Body: posterData},
			tarSpecEntry{Name: "blobs/" + extSubKey, Body: extSubData},
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		res, err := VerifyArchive(p)
		if err != nil {
			t.Fatalf("VerifyArchive(degraded valid): %v", err)
		}
		if !res.Degraded || res.RequiredBlobCount != 2 || res.RebuildableBlobCount != 2 || len(res.MissingRebuildable) != 2 {
			t.Fatalf("unexpected VerifyResult: %+v", res)
		}
	})

	t.Run("metadata_only_archive_and_target_blob_store_coverage", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeMetadataOnly,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs:     []BackupBlobManifest{},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		v, err := verifyBackupArchive(p)
		if err != nil {
			t.Fatalf("verifyBackupArchive(metadata_only): %v", err)
		}
		if v.EffectiveMode != BackupModeMetadataOnly {
			t.Fatalf("EffectiveMode = %q, want %q", v.EffectiveMode, BackupModeMetadataOnly)
		}

		// Target store missing poster -> fail fast with ErrMissingRequiredBlobs!
		dstStore := blob.NewMemoryStore()
		if _, _, err := dstStore.Put(ctx, bytes.NewReader(extSubData)); err != nil {
			t.Fatalf("Put extSub: %v", err)
		}
		if _, err := verifyTargetBlobCoverage(ctx, dstStore, v.RequiredBlobRefs, v.RebuildableBlobRefs); !errors.Is(err, ErrMissingRequiredBlobs) {
			t.Fatalf("expected ErrMissingRequiredBlobs when target store lacks poster, got %v", err)
		}

		// Add required poster -> succeeds, reporting the 2 missing rebuildable artifacts with named remediations.
		if _, _, err := dstStore.Put(ctx, bytes.NewReader(posterData)); err != nil {
			t.Fatalf("Put poster: %v", err)
		}
		missingReb, err := verifyTargetBlobCoverage(ctx, dstStore, v.RequiredBlobRefs, v.RebuildableBlobRefs)
		if err != nil {
			t.Fatalf("verifyTargetBlobCoverage(required present): %v", err)
		}
		if len(missingReb) != 2 {
			t.Fatalf("expected 2 missing rebuildable obligations, got %+v", missingReb)
		}
	})

	t.Run("metadata_only_with_embedded_blobs_rejected", func(t *testing.T) {
		m := BackupManifest{
			Format:    BackupFormatV1,
			Mode:      BackupModeMetadataOnly,
			CreatedAt: time.Now().UTC(),
			Tables:    tables,
			Blobs: []BackupBlobManifest{
				{Key: posterKey, Size: int64(len(posterData)), SHA256: posterKey},
			},
		}
		raw, _ := json.Marshal(m)
		entries := append(append([]tarSpecEntry(nil), tableEntries...),
			tarSpecEntry{Name: "blobs/" + posterKey, Body: posterData},
			tarSpecEntry{Name: "manifest.json", Body: raw},
		)
		p := writeTestTarGz(t, entries)
		if _, err := VerifyArchive(p); err == nil || !strings.Contains(err.Error(), "metadata_only") {
			t.Fatalf("expected metadata_only inconsistency error, got %v", err)
		}
	})
}

func TestBackupRestoreCLIValidation(t *testing.T) {
	t.Setenv("GOBY_DATABASE_URL", "")
	t.Setenv("GOBY_DATABASE_DIRECT_URL", "")

	if code := RunBackupCLI(nil); code != 1 {
		t.Fatalf("RunBackupCLI(nil) = %d, want 1", code)
	}
	if code := RunBackupCLI([]string{"--out", filepath.Join(t.TempDir(), "b.tar.gz")}); code != 1 {
		t.Fatalf("RunBackupCLI(no db url) = %d, want 1", code)
	}
	if code := RunRestoreCLI(nil); code != 1 {
		t.Fatalf("RunRestoreCLI(nil) = %d, want 1", code)
	}
	if code := RunRestoreCLI([]string{"--in", filepath.Join(t.TempDir(), "b.tar.gz")}); code != 1 {
		t.Fatalf("RunRestoreCLI(no db url) = %d, want 1", code)
	}
}

// TestPG17BackupRestoreRoundTrip exercises a full consistent snapshot Backup
// and verified Restore against a real PostgreSQL 17 instance and LocalCAS blob
// store, verifying every table, BYTEA/JSONB/TEXT[] column, blob byte, sequence
// advancement, non-empty refusal without --force, --force overwrite, and
// search index sync.seq reset.
func TestPG17BackupRestoreRoundTrip(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	// Ensure optional security key rings table exists and has BYTEA rows.
	if err := ensureSecurityKeyRingsSchema(ctx, pool); err != nil {
		t.Fatalf("ensureSecurityKeyRingsSchema: %v", err)
	}

	srcBlobDir := t.TempDir()
	srcBlobs, err := blob.NewLocalCAS(srcBlobDir)
	if err != nil {
		t.Fatalf("NewLocalCAS(src): %v", err)
	}

	putBlob := func(payload string) string {
		t.Helper()
		key, _, err := srcBlobs.Put(ctx, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("srcBlobs.Put: %v", err)
		}
		return key
	}

	posterPayload := "poster-jpeg-binary-\x00\xff-payload"
	backdropPayload := "backdrop-webp-payload"
	subPayload := "1\n00:00:01,000 --> 00:00:03,000\nHello Goby\n"
	fontPayload := "synthetic-ttf-font-data"
	idxPayload := "goby.idx.v1-binary-index"
	entityImgPayload := "actor-headshot-jpg"
	collPosterPayload := "boxset-poster-jpg"
	orphanPayload := "unreferenced-orphan-blob-must-not-be-backed-up"

	posterKey := putBlob(posterPayload)
	backdropKey := putBlob(backdropPayload)
	subKey := putBlob(subPayload)
	fontKey := putBlob(fontPayload)
	idxKey := putBlob(idxPayload)
	entityImgKey := putBlob(entityImgPayload)
	collPosterKey := putBlob(collPosterPayload)
	orphanKey := putBlob(orphanPayload)

	// Seed rich relational data across persistent tables.
	var adminID, userID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role, blocked_tags, ui_prefs, allow_download)
		VALUES ('admin', '$2a$04$hashadmin', 'admin', ARRAY['spoiler'], '{"theme":"dark"}'::jsonb, TRUE)
		RETURNING id
	`).Scan(&adminID); err != nil {
		t.Fatalf("insert admin user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role, max_parental_rating, blocked_tags, ui_prefs)
		VALUES ('alice', '$2a$04$hashalice', 'user', 13, ARRAY['nsfw', 'gore'], '{"lang":"en"}'::jsonb)
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("insert alice user: %v", err)
	}

	tokenHash := []byte{0x00, 0xde, 0xad, 0xbe, 0xef, 0x11, 0x22, 0x33}
	var sessionID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO auth_sessions (user_id, client_name, device_id, token_hash, protocol, expires_at)
		VALUES ($1, 'GobyWeb', 'dev-1', $2, 'native', now() + interval '7 days')
		RETURNING id
	`, userID, tokenHash).Scan(&sessionID); err != nil {
		t.Fatalf("insert auth_session: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO revocations (scope, target_id, min_epoch, expires_at)
		VALUES ('policy', $1, 2, now() + interval '1 day')
	`, userID); err != nil {
		t.Fatalf("insert revocation: %v", err)
	}

	var libID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri, metadata_config)
		VALUES ('Movies', 'movie', '/media/movies', '{"lang":"en-US"}'::jsonb)
		RETURNING id
	`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_library_grants (user_id, library_id)
		VALUES ($1, $2), ($3, $2)
	`, adminID, libID, userID); err != nil {
		t.Fatalf("insert user_library_grants: %v", err)
	}

	var movieID, seriesID, epID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year, premiere_date, community_rating)
		VALUES ($1, 'movie', 'movie:arrival', 'Arrival', 'arrival', 2016, DATE '2016-11-11', 8.4)
		RETURNING id
	`, libID).Scan(&movieID); err != nil {
		t.Fatalf("insert movie: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		VALUES ($1, 'series', 'series:severance', 'Severance', 'severance', 2022)
		RETURNING id
	`, libID).Scan(&seriesID); err != nil {
		t.Fatalf("insert series: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title, release_year)
		VALUES ($1, 'episode', 'ep:severance:s01e01', 'Good News About Hell', 'good news about hell', 2022)
		RETURNING id
	`, libID).Scan(&epID); err != nil {
		t.Fatalf("insert episode: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', 1), ($1, 'series', 1), ($1, 'episode', 1)
	`, libID); err != nil {
		t.Fatalf("seed library_item_counts: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_item_external_ids (item_id, provider, ext_id)
		VALUES ($1, 'tmdb', '329865')
	`, movieID); err != nil {
		t.Fatalf("insert external_id: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_orderings (item_id, scheme, parent_id, series_id, group_num, item_num)
		VALUES ($1, 'aired', $2, $2, 1, 1)
	`, epID, seriesID); err != nil {
		t.Fatalf("insert catalog_ordering: %v", err)
	}

	var versionID, assetID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_versions (item_id, label, is_default)
		VALUES ($1, '4K HDR', TRUE)
		RETURNING id
	`, movieID).Scan(&versionID); err != nil {
		t.Fatalf("insert media_version: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, index_blob_key, index_version)
		VALUES ($1, $2, 'Arrival (2016)/Arrival.mkv', 4096000, 1700000000000000000, 'matroska', 6960000, $3, 1)
		RETURNING id
	`, versionID, libID, idxKey).Scan(&assetID); err != nil {
		t.Fatalf("insert media_asset: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playable_segments (version_id, part_index, asset_id, start_ms, end_ms)
		VALUES ($1, 0, $2, 0, 6960000)
	`, versionID, assetID); err != nil {
		t.Fatalf("insert playable_segment: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_streams (asset_id, stream_index, kind, codec, width, height, language, is_default, is_external, blob_key)
		VALUES
			($1, 0, 'video', 'hevc', 3840, 2160, 'und', TRUE, FALSE, ''),
			($1, 100, 'subtitle', 'srt', 0, 0, 'en', TRUE, TRUE, $2)
	`, assetID, subKey); err != nil {
		t.Fatalf("insert media_streams: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_attachments (asset_id, filename, mime_type, blob_key)
		VALUES ($1, 'sans.ttf', 'font/ttf', $2)
	`, assetID, fontKey); err != nil {
		t.Fatalf("insert media_attachment: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
		VALUES ($1, 'intro', 1000, 45000, 'Opening', 'manual')
	`, assetID); err != nil {
		t.Fatalf("insert media_marker: %v", err)
	}

	artworkJSON, _ := json.Marshal(map[string]string{
		"poster":   posterKey,
		"backdrop": backdropKey,
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_metadata (item_id, overview, tagline, studio_names, genres, tags, artwork, extra)
		VALUES ($1, 'Linguist communicates with aliens.', 'Why are they here?', ARRAY['21 Laps'], $2::text[], $3::text[], $4::jsonb, '{"budget":47000000}'::jsonb)
	`, movieID, pg.NormalizeLowerTags([]string{"Sci-Fi", "Drama"}), pg.NormalizeLowerTags([]string{"First Contact"}), string(artworkJSON)); err != nil {
		t.Fatalf("insert catalog_metadata: %v", err)
	}

	var entityID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO entities (kind, name, norm_name, image_blob_key)
		VALUES ('person', 'Amy Adams', 'amy adams', $1)
		RETURNING id
	`, entityImgKey).Scan(&entityID); err != nil {
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO item_entities (item_id, entity_id, role, character_name, sort_order)
		VALUES ($1, $2, 'actor', 'Louise Banks', 0)
	`, movieID, entityID); err != nil {
		t.Fatalf("insert item_entity: %v", err)
	}

	var collID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO collections (kind, owner_user_id, visibility, title, sort_title, poster_blob_key)
		VALUES ('playlist', $1, 'shared', 'Sci-Fi Favorites', 'sci-fi favorites', $2)
		RETURNING id
	`, adminID, collPosterKey).Scan(&collID); err != nil {
		t.Fatalf("insert collection: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO collection_entries (collection_id, item_id, position)
		VALUES ($1, $2, 1)
	`, collID, movieID); err != nil {
		t.Fatalf("insert collection_entry: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO collection_shares (collection_id, user_id, can_edit)
		VALUES ($1, $2, TRUE)
	`, collID, userID); err != nil {
		t.Fatalf("insert collection_share: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at)
		VALUES ($1, $2, FALSE, 1234567, 1, TRUE, now())
	`, userID, movieID); err != nil {
		t.Fatalf("insert user_item_state: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO container_item_counts (container_id, scheme, total_count, max_parental_rating)
		VALUES ($1, 'aired', 1, 14)
	`, seriesID); err != nil {
		t.Fatalf("insert container_item_counts: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_container_state (user_id, container_id, scheme, container_kind, watched_count, last_watched_item_id, last_watched_group_num, last_watched_item_num, last_watched_at)
		VALUES ($1, $2, 'aired', 'series', 1, $3, 1, 1, now())
	`, userID, seriesID, epID); err != nil {
		t.Fatalf("insert user_container_state: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playback_events (user_id, item_id, asset_id, session_id, event_kind, position_ms, duration_ms, delivery_tier)
		VALUES ($1, $2, $3, $4, 'start', 1234567, 6960000, 'direct')
	`, userID, movieID, assetID, sessionID); err != nil {
		t.Fatalf("insert playback_event: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO audit_logs (actor_user_id, action, target_kind, target_id, detail)
		VALUES ($1, 'library.create', 'library', $2, '{"source":"test"}'::jsonb)
	`, adminID, libID); err != nil {
		t.Fatalf("insert audit_log: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playback_buffering_policy (id, parallel_downloads_enabled, max_parallel_downloads, revision, updated_at)
		VALUES (1, FALSE, 2, 3, now())
	`); err != nil {
		t.Fatalf("insert playback_buffering_policy: %v", err)
	}

	activeKeyBytes := bytes.Repeat([]byte{0xab}, 32)
	prevKeyBytes := bytes.Repeat([]byte{0xcd}, 32)
	if _, err := pool.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, previous_epoch, previous_key, updated_at)
		VALUES ('ticket', 2, $1, 1, $2, now())
	`, activeKeyBytes, prevKeyBytes); err != nil {
		t.Fatalf("insert goby_security_key_rings: %v", err)
	}

	// 1. Run consistent snapshot Backup.
	archivePath := filepath.Join(t.TempDir(), "snapshots", "goby-snap.tar.gz")
	backupRes, err := Backup(ctx, pool, srcBlobs, BackupOptions{
		OutPath:      archivePath,
		IncludeBlobs: true,
	})
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if backupRes.Manifest.Format != BackupFormatV1 {
		t.Fatalf("manifest format = %q, want %q", backupRes.Manifest.Format, BackupFormatV1)
	}
	if len(backupRes.Manifest.Blobs) != 7 {
		t.Fatalf("backed up blobs = %d, want 7 (all live refs, excluding orphan)", len(backupRes.Manifest.Blobs))
	}
	for _, b := range backupRes.Manifest.Blobs {
		if b.Key == orphanKey {
			t.Fatalf("orphan blob %s should not have been included in backup", orphanKey)
		}
	}

	// 2. Restore without --force against non-empty DB must be refused.
	if _, err := Restore(ctx, pool, srcBlobs, RestoreOptions{
		InPath: archivePath,
		Force:  false,
	}); !errors.Is(err, ErrDatabaseNotEmpty) {
		t.Fatalf("Restore on non-empty DB without --force: got %v, want ErrDatabaseNotEmpty", err)
	}

	// 3. Wipe PostgreSQL schema + use brand-new empty BlobStore + create sync.seq.
	if _, err := pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		t.Fatalf("wipe schema: %v", err)
	}
	dstBlobDir := t.TempDir()
	dstBlobs, err := blob.NewLocalCAS(dstBlobDir)
	if err != nil {
		t.Fatalf("NewLocalCAS(dst): %v", err)
	}
	searchIndexDir := t.TempDir()
	syncSeqPath := filepath.Join(searchIndexDir, "sync.seq")
	if err := os.WriteFile(syncSeqPath, []byte("999\n"), 0o644); err != nil {
		t.Fatalf("write sync.seq: %v", err)
	}

	// 4. Restore into the clean DB.
	restoreRes, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath:         archivePath,
		Force:          false,
		SearchIndexDir: searchIndexDir,
	})
	if err != nil {
		t.Fatalf("Restore into clean DB: %v", err)
	}
	if restoreRes.TotalRows != backupRes.TotalRows {
		t.Fatalf("restored rows = %d, want %d", restoreRes.TotalRows, backupRes.TotalRows)
	}
	if restoreRes.BlobsRestored != 7 {
		t.Fatalf("restored blobs = %d, want 7", restoreRes.BlobsRestored)
	}
	if !restoreRes.SearchCursorReset {
		t.Fatal("expected SearchCursorReset=true")
	}
	if _, err := os.Stat(syncSeqPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sync.seq was not removed: err=%v", err)
	}

	// 5. Verify restored relational rows, BYTEA, TEXT[], JSONB, and counts.
	var (
		gotTokenHash []byte
		gotPosition  int64
		gotFav       bool
		gotGenres    []string
		gotMovieCnt  int
		gotOutboxCnt int
	)
	if err := pool.QueryRow(ctx, `SELECT token_hash FROM auth_sessions WHERE id = $1`, sessionID).Scan(&gotTokenHash); err != nil {
		t.Fatalf("query restored auth_sessions: %v", err)
	}
	if !bytes.Equal(gotTokenHash, tokenHash) {
		t.Fatalf("restored token_hash = %x, want %x", gotTokenHash, tokenHash)
	}
	if err := pool.QueryRow(ctx, `SELECT position_ms, favorite FROM user_item_state WHERE user_id = $1 AND item_id = $2`, userID, movieID).Scan(&gotPosition, &gotFav); err != nil {
		t.Fatalf("query restored user_item_state: %v", err)
	}
	if gotPosition != 1234567 || !gotFav {
		t.Fatalf("restored user_item_state = (%d, %v), want (1234567, true)", gotPosition, gotFav)
	}
	if err := pool.QueryRow(ctx, `SELECT genres FROM catalog_metadata WHERE item_id = $1`, movieID).Scan(&gotGenres); err != nil {
		t.Fatalf("query restored catalog_metadata: %v", err)
	}
	if len(gotGenres) != 2 || gotGenres[0] != "drama" || gotGenres[1] != "sci-fi" {
		t.Fatalf("restored genres = %v, want [drama sci-fi]", gotGenres)
	}
	if err := pool.QueryRow(ctx, `SELECT item_count FROM library_item_counts WHERE library_id = $1 AND kind = 'movie'`, libID).Scan(&gotMovieCnt); err != nil {
		t.Fatalf("query restored library_item_counts: %v", err)
	}
	if gotMovieCnt != 1 {
		t.Fatalf("restored library_item_counts(movie) = %d, want 1", gotMovieCnt)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM search_outbox`).Scan(&gotOutboxCnt); err != nil {
		t.Fatalf("query search_outbox: %v", err)
	}
	if gotOutboxCnt != 0 {
		t.Fatalf("expected clean search_outbox after restore, got %d rows", gotOutboxCnt)
	}

	var (
		gotActiveEpoch int32
		gotActiveKey   []byte
		gotPrevEpoch   *int32
		gotPrevKey     []byte
	)
	if err := pool.QueryRow(ctx, `
		SELECT active_epoch, active_key, previous_epoch, previous_key
		FROM goby_security_key_rings
		WHERE kind = 'ticket'
	`).Scan(&gotActiveEpoch, &gotActiveKey, &gotPrevEpoch, &gotPrevKey); err != nil {
		t.Fatalf("query restored goby_security_key_rings: %v", err)
	}
	if gotActiveEpoch != 2 || !bytes.Equal(gotActiveKey, activeKeyBytes) || gotPrevEpoch == nil || *gotPrevEpoch != 1 || !bytes.Equal(gotPrevKey, prevKeyBytes) {
		t.Fatalf("restored key ring mismatch: active_epoch=%d prev_epoch=%v", gotActiveEpoch, gotPrevEpoch)
	}

	var (
		gotParallelEnabled bool
		gotMaxParallel     int
		gotPolicyRev       int64
	)
	if err := pool.QueryRow(ctx, `
		SELECT parallel_downloads_enabled, max_parallel_downloads, revision
		FROM playback_buffering_policy
		WHERE id = 1
	`).Scan(&gotParallelEnabled, &gotMaxParallel, &gotPolicyRev); err != nil {
		t.Fatalf("query restored playback_buffering_policy: %v", err)
	}
	if gotParallelEnabled || gotMaxParallel != 2 || gotPolicyRev != 3 {
		t.Fatalf("restored playback_buffering_policy mismatch: enabled=%v max=%d rev=%d, want enabled=false max=2 rev=3", gotParallelEnabled, gotMaxParallel, gotPolicyRev)
	}

	// 6. Verify every live blob byte in dstBlobs matches original content.
	expectedBlobs := map[string]string{
		posterKey:     posterPayload,
		backdropKey:   backdropPayload,
		subKey:        subPayload,
		fontKey:       fontPayload,
		idxKey:        idxPayload,
		entityImgKey:  entityImgPayload,
		collPosterKey: collPosterPayload,
	}
	for k, want := range expectedBlobs {
		rc, sz, err := dstBlobs.Get(ctx, k)
		if err != nil {
			t.Fatalf("dstBlobs.Get(%s): %v", k, err)
		}
		got, rerr := io.ReadAll(rc)
		_ = rc.Close()
		if rerr != nil {
			t.Fatalf("read blob %s: %v", k, rerr)
		}
		if sz != int64(len(want)) || string(got) != want {
			t.Fatalf("blob %s content mismatch: got %q (size=%d), want %q", k, string(got), sz, want)
		}
	}
	if _, err := dstBlobs.Stat(ctx, orphanKey); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("orphan blob %s should not exist in restored store, stat err=%v", orphanKey, err)
	}

	// 7. Verify sequences were properly advanced: inserting new records must not collide on PK!
	var nextUserID, nextLibID, nextItemID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role)
		VALUES ('bob', '$2a$04$hashbob', 'user')
		RETURNING id
	`).Scan(&nextUserID); err != nil {
		t.Fatalf("insert new user after restore (sequence check): %v", err)
	}
	if nextUserID <= userID {
		t.Fatalf("new user id = %d, want > %d", nextUserID, userID)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('TV Shows', 'tv', '/media/tv')
		RETURNING id
	`).Scan(&nextLibID); err != nil {
		t.Fatalf("insert new library after restore (sequence check): %v", err)
	}
	if nextLibID <= libID {
		t.Fatalf("new library id = %d, want > %d", nextLibID, libID)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'movie', 'movie:dune', 'Dune', 'dune')
		RETURNING id
	`, libID).Scan(&nextItemID); err != nil {
		t.Fatalf("insert new catalog_item after restore (sequence check): %v", err)
	}
	if nextItemID <= epID {
		t.Fatalf("new item id = %d, want > %d", nextItemID, epID)
	}

	// 8. Verify --force cleanly overwrites the modified DB back to the original snapshot.
	if _, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath: archivePath,
		Force:  true,
	}); err != nil {
		t.Fatalf("Restore with --force: %v", err)
	}
	var userCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil {
		t.Fatalf("count users after --force restore: %v", err)
	}
	if userCount != 2 {
		t.Fatalf("users count after --force restore = %d, want 2 (bob should be gone)", userCount)
	}

	// 9. Verify a freshly booted DB with 0 users & 0 libraries but 1 row in
	//    goby_security_key_rings is cleanly refused without --force and succeeds with --force.
	if _, err := pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		t.Fatalf("wipe schema for key ring emptiness check: %v", err)
	}
	if err := pg.Migrate(ctx, pool); err != nil {
		t.Fatalf("pg.Migrate: %v", err)
	}
	if err := ensureSecurityKeyRingsSchema(ctx, pool); err != nil {
		t.Fatalf("ensureSecurityKeyRingsSchema: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO goby_security_key_rings (kind, active_epoch, active_key, updated_at)
		VALUES ('ticket', 1, $1, now())
	`, bytes.Repeat([]byte{0x11}, 32)); err != nil {
		t.Fatalf("insert goby_security_key_rings on fresh DB: %v", err)
	}
	if _, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath: archivePath,
		Force:  false,
	}); !errors.Is(err, ErrDatabaseNotEmpty) || !strings.Contains(err.Error(), "goby_security_key_rings") {
		t.Fatalf("Restore with 0 users/0 libraries + 1 key ring row (force=false) = %v, want ErrDatabaseNotEmpty naming goby_security_key_rings", err)
	}
	if _, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath: archivePath,
		Force:  true,
	}); err != nil {
		t.Fatalf("Restore with 0 users/0 libraries + 1 key ring row (force=true): %v", err)
	}
}

func TestPG17BackupIncompleteFailsDegradedRebuildableAndRestoreDatasetGeneration(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	// 1. Fresh DB gets a non-empty dataset generation via LoadDatasetGeneration
	//    and remains idempotent across calls.
	genInitial, err := LoadDatasetGeneration(ctx, pool)
	if err != nil {
		t.Fatalf("LoadDatasetGeneration(fresh): %v", err)
	}
	if genInitial == "" || !strings.HasPrefix(genInitial, "g1-") {
		t.Fatalf("initial dataset generation = %q, want non-empty g1-*", genInitial)
	}
	genInitial2, err := LoadDatasetGeneration(ctx, pool)
	if err != nil || genInitial2 != genInitial {
		t.Fatalf("LoadDatasetGeneration(second) = (%q, %v), want (%q, nil)", genInitial2, err, genInitial)
	}

	srcBlobs, err := blob.NewLocalCAS(t.TempDir(), blob.WithMinGracePeriod(0))
	if err != nil {
		t.Fatalf("NewLocalCAS(src): %v", err)
	}
	putBlob := func(payload string) string {
		t.Helper()
		k, _, err := srcBlobs.Put(ctx, strings.NewReader(payload))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		return k
	}

	posterAKey := putBlob("snapshot-A-custom-poster")
	idxAKey := putBlob("snapshot-A-index-blob")

	var userID, libID, itemAID, versionID, assetID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role)
		VALUES ('carol', '$2a$04$hashcarol', 'user')
		RETURNING id
	`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('Movies', 'movie', '/media/movies')
		RETURNING id
	`).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'movie', 'movie:alpha', 'Alpha', 'alpha')
		RETURNING id
	`, libID).Scan(&itemAID); err != nil {
		t.Fatalf("insert item A: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_versions (item_id, label, is_default)
		VALUES ($1, 'default', TRUE)
		RETURNING id
	`, itemAID).Scan(&versionID); err != nil {
		t.Fatalf("insert version: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, index_blob_key, index_version)
		VALUES ($1, $2, 'Alpha.mkv', 1024, 1000, 'matroska', 60000, $3, 1)
		RETURNING id
	`, versionID, libID, idxAKey).Scan(&assetID); err != nil {
		t.Fatalf("insert asset: %v", err)
	}
	artJSON, _ := json.Marshal(map[string]string{"poster": posterAKey})
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_metadata (item_id, overview, artwork)
		VALUES ($1, 'Alpha overview', $2::jsonb)
	`, itemAID, string(artJSON)); err != nil {
		t.Fatalf("insert catalog_metadata: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count)
		VALUES ($1, $2, FALSE, 12000, 0)
	`, userID, itemAID); err != nil {
		t.Fatalf("insert user_item_state: %v", err)
	}

	// 2. Capture Snapshot A (full) + Metadata-only Snapshot A.
	snapAPath := filepath.Join(t.TempDir(), "snap-a-full.tar.gz")
	snapARes, err := Backup(ctx, pool, srcBlobs, BackupOptions{
		OutPath:      snapAPath,
		IncludeBlobs: true,
	})
	if err != nil {
		t.Fatalf("Backup(snap A full): %v", err)
	}
	if snapARes.Manifest.Mode != BackupModeFull || snapARes.Manifest.Degraded || snapARes.Manifest.DatasetGeneration != genInitial {
		t.Fatalf("unexpected snap A manifest: %+v", snapARes.Manifest)
	}

	metaOnlyPath := filepath.Join(t.TempDir(), "snap-a-meta.tar.gz")
	metaRes, err := Backup(ctx, pool, nil, BackupOptions{
		OutPath:      metaOnlyPath,
		IncludeBlobs: false,
	})
	if err != nil {
		t.Fatalf("Backup(snap A metadata_only): %v", err)
	}
	if metaRes.Manifest.Mode != BackupModeMetadataOnly || len(metaRes.Manifest.Blobs) != 0 {
		t.Fatalf("unexpected metadata_only manifest: %+v", metaRes.Manifest)
	}

	// 3. Delete rebuildable index blob -> full backup succeeds as Degraded with named remediation.
	if err := srcBlobs.Delete(ctx, idxAKey); err != nil {
		t.Fatalf("Delete rebuildable idx: %v", err)
	}
	degradedPath := filepath.Join(t.TempDir(), "snap-a-degraded.tar.gz")
	degradedRes, err := Backup(ctx, pool, srcBlobs, BackupOptions{
		OutPath:      degradedPath,
		IncludeBlobs: true,
	})
	if err != nil {
		t.Fatalf("Backup(missing rebuildable only): %v", err)
	}
	if !degradedRes.Manifest.Degraded || len(degradedRes.Manifest.MissingRebuildable) != 1 ||
		degradedRes.Manifest.MissingRebuildable[0].Key != idxAKey ||
		degradedRes.Manifest.MissingRebuildable[0].Remediation != RemediationRebuildMediaIndex {
		t.Fatalf("unexpected degraded manifest: %+v", degradedRes.Manifest)
	}
	if _, err := VerifyArchive(degradedPath); err != nil {
		t.Fatalf("VerifyArchive(degraded): %v", err)
	}

	// 4. Delete required custom poster blob -> full backup MUST fail with ErrIncompleteBackup
	//    and must not leave an archive behind.
	if err := srcBlobs.Delete(ctx, posterAKey); err != nil {
		t.Fatalf("Delete required poster: %v", err)
	}
	incompletePath := filepath.Join(t.TempDir(), "snap-a-incomplete.tar.gz")
	if _, err := Backup(ctx, pool, srcBlobs, BackupOptions{
		OutPath:      incompletePath,
		IncludeBlobs: true,
	}); !errors.Is(err, ErrIncompleteBackup) {
		t.Fatalf("Backup(missing required poster) = %v, want ErrIncompleteBackup", err)
	}
	if _, err := os.Stat(incompletePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("incomplete archive should not exist on disk, stat err=%v", err)
	}

	// 5. Mutate DB after Snapshot A: add item B, change artwork and progress.
	posterBKey := putBlob("mutated-poster-B")
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'movie', 'movie:beta', 'Beta', 'beta')
	`, libID); err != nil {
		t.Fatalf("insert item B: %v", err)
	}
	artBJSON, _ := json.Marshal(map[string]string{"poster": posterBKey})
	if _, err := pool.Exec(ctx, `
		UPDATE catalog_metadata SET artwork = $2::jsonb WHERE item_id = $1
	`, itemAID, string(artBJSON)); err != nil {
		t.Fatalf("update artwork: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE user_item_state SET position_ms = 55000, watched = TRUE WHERE user_id = $1 AND item_id = $2
	`, userID, itemAID); err != nil {
		t.Fatalf("update progress: %v", err)
	}

	// 6. Metadata-only restore against an empty target blob store must fail fast before mutating DB.
	emptyBlobs, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(empty): %v", err)
	}
	if _, err := Restore(ctx, pool, emptyBlobs, RestoreOptions{
		InPath: metaOnlyPath,
		Force:  true,
	}); !errors.Is(err, ErrMissingRequiredBlobs) {
		t.Fatalf("metadata-only Restore with missing poster = %v, want ErrMissingRequiredBlobs", err)
	}

	// 7. Restore full Snapshot A with --force -> rotates DatasetGeneration, removes B, restores A's artwork & progress.
	dstBlobs, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(dst): %v", err)
	}
	restored1, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath: snapAPath,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Restore(snap A): %v", err)
	}
	if restored1.DatasetGeneration == "" || restored1.DatasetGeneration == genInitial {
		t.Fatalf("expected fresh DatasetGeneration != %q, got %q", genInitial, restored1.DatasetGeneration)
	}
	if gotGen, err := LoadDatasetGeneration(ctx, pool); err != nil || gotGen != restored1.DatasetGeneration {
		t.Fatalf("LoadDatasetGeneration after restore = (%q, %v), want %q", gotGen, err, restored1.DatasetGeneration)
	}

	var itemCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM catalog_items`).Scan(&itemCount); err != nil || itemCount != 1 {
		t.Fatalf("catalog_items count after restore = (%d, %v), want (1, nil) (item B must be absent)", itemCount, err)
	}
	var gotPoster string
	if err := pool.QueryRow(ctx, `SELECT artwork->>'poster' FROM catalog_metadata WHERE item_id = $1`, itemAID).Scan(&gotPoster); err != nil || gotPoster != posterAKey {
		t.Fatalf("restored poster = (%q, %v), want %q", gotPoster, err, posterAKey)
	}
	var gotPos int64
	var gotWatched bool
	if err := pool.QueryRow(ctx, `SELECT position_ms, watched FROM user_item_state WHERE user_id = $1 AND item_id = $2`, userID, itemAID).Scan(&gotPos, &gotWatched); err != nil || gotPos != 12000 || gotWatched {
		t.Fatalf("restored progress = (%d, %v, %v), want (12000, false, nil)", gotPos, gotWatched, err)
	}

	// 8. Restoring the same snapshot a second time allocates yet another distinct DatasetGeneration.
	restored2, err := Restore(ctx, pool, dstBlobs, RestoreOptions{
		InPath: snapAPath,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Restore(snap A second time): %v", err)
	}
	if restored2.DatasetGeneration == "" || restored2.DatasetGeneration == restored1.DatasetGeneration {
		t.Fatalf("expected distinct DatasetGeneration on second restore, got %q (prev %q)", restored2.DatasetGeneration, restored1.DatasetGeneration)
	}

	// 9. Fresh migrated DB with auto-seeded dataset_generation is still accepted by Restore(..., Force: false).
	pool2 := resetCleanRoomDB(t, ctx, dbURL)
	defer pool2.Close()
	if _, err := LoadDatasetGeneration(ctx, pool2); err != nil {
		t.Fatalf("LoadDatasetGeneration(fresh pool2): %v", err)
	}
	dstBlobs2, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(dst2): %v", err)
	}
	if _, err := Restore(ctx, pool2, dstBlobs2, RestoreOptions{
		InPath: snapAPath,
		Force:  false,
	}); err != nil {
		t.Fatalf("Restore into fresh DB with auto-seeded dataset_generation (Force=false): %v", err)
	}
}
