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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
		if RunVerifyCLI([]string{"--in", p}) != 0 {
			t.Fatal("read-only CLI rejected valid archive")
		}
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
		if RunVerifyCLI([]string{"--in", p}) == 0 {
			t.Fatal("read-only CLI accepted tampered archive")
		}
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

func TestPlanRestoreRebuildJobsCoversAllRemediationKindsAndMergesPerAsset(t *testing.T) {
	idxKey1 := sha256Hex([]byte("missing-idx-1"))
	bifKey1 := sha256Hex([]byte("missing-bif-1"))
	subKey1A := sha256Hex([]byte("missing-sub-1a"))
	subKey1B := sha256Hex([]byte("missing-sub-1b"))
	sharedFontKey := sha256Hex([]byte("missing-shared-font"))
	orphanIdxKey := sha256Hex([]byte("missing-orphan-idx"))
	uncoveredKey := sha256Hex([]byte("uncovered-missing-key"))

	t.Run("empty_missing_returns_no_jobs", func(t *testing.T) {
		specs, summaries, err := planRestoreRebuildJobs(nil, restoreRebuildObligationRows{})
		if err != nil || len(specs) != 0 || len(summaries) != 0 {
			t.Fatalf("planRestoreRebuildJobs(nil) = (%d, %d, %v), want (0, 0, nil)", len(specs), len(summaries), err)
		}
	})

	t.Run("all_four_remediations_merged_per_asset_and_shared_key_across_assets", func(t *testing.T) {
		missing := []BackupMissingBlob{
			{Key: idxKey1, Remediation: RemediationRebuildMediaIndex},
			{Key: bifKey1, Remediation: RemediationRebuildTrickplay},
			{Key: subKey1A, Remediation: RemediationExtractEmbeddedSubtitle},
			{Key: subKey1B, Remediation: RemediationExtractEmbeddedSubtitle},
			{Key: sharedFontKey, Remediation: RemediationExtractMediaAttachments},
			{Key: orphanIdxKey, Remediation: RemediationRebuildMediaIndex},
		}
		rows := restoreRebuildObligationRows{
			MediaIndexes: []restoreIndexObligation{
				{AssetID: 10, LibraryID: 1, RelPath: "Alpha.mkv", MediaRevision: 2, BlobKey: idxKey1},
				{AssetID: 30, LibraryID: 2, RelPath: "Orphan.mp4", MediaRevision: 1, BlobKey: orphanIdxKey},
			},
			Trickplays: []restoreTrickplayObligation{
				{AssetID: 10, LibraryID: 1, RelPath: "Alpha.mkv", MediaRevision: 2, BlobKey: bifKey1},
			},
			EmbeddedSubs: []restoreEmbeddedSubObligation{
				{AssetID: 10, LibraryID: 1, ItemID: 100, RelPath: "Alpha.mkv", MediaRevision: 2, StreamIndex: 4, BlobKey: subKey1B},
				{AssetID: 10, LibraryID: 1, ItemID: 100, RelPath: "Alpha.mkv", MediaRevision: 2, StreamIndex: 2, BlobKey: subKey1A},
			},
			MediaAttachments: []restoreAttachmentObligation{
				{AssetID: 10, LibraryID: 1, ItemID: 100, RelPath: "Alpha.mkv", MediaRevision: 2, Filename: "shared.ttf", BlobKey: sharedFontKey},
				// Asset 20 shares the same font key and has no embedded subtitle streams (and version_id IS NULL -> item_id=0).
				{AssetID: 20, LibraryID: 1, ItemID: 0, RelPath: "Beta.mkv", MediaRevision: 3, Filename: "shared.ttf", BlobKey: sharedFontKey},
			},
		}

		specs, summaries, err := planRestoreRebuildJobs(missing, rows)
		if err != nil {
			t.Fatalf("planRestoreRebuildJobs: %v", err)
		}
		// Expected 5 jobs:
		//   1. subtitle_extract asset:10:rev:2 (streams [2,4] + required attachment shared.ttf)
		//   2. subtitle_extract asset:20:rev:3 (required attachment shared.ttf)
		//   3. build_media_index asset:10:rev:2
		//   4. build_media_index asset:30:rev:1
		//   5. media_analysis asset:10:rev:2
		if len(specs) != 5 || len(summaries) != 5 {
			t.Fatalf("got %d specs / %d summaries, want 5: %+v", len(specs), len(summaries), summaries)
		}

		byKey := make(map[string]restoreJobSpec, len(specs))
		for _, sp := range specs {
			byKey[sp.Kind+"|"+sp.ResourceKey] = sp
		}

		sub10, ok := byKey[restoreJobKindSubtitleExtract+"|asset:10:rev:2"]
		if !ok {
			t.Fatalf("missing merged subtitle_extract job for asset 10: %+v", summaries)
		}
		if sub10.Priority != restorePrioritySubtitleExtract {
			t.Fatalf("sub10 priority = %d, want %d", sub10.Priority, restorePrioritySubtitleExtract)
		}
		var sub10Payload restoreSubtitleExtractPayload
		if err := json.Unmarshal([]byte(sub10.PayloadJSON), &sub10Payload); err != nil {
			t.Fatalf("unmarshal sub10 payload: %v", err)
		}
		if sub10Payload.LibraryID != 1 || sub10Payload.ItemID != 100 || sub10Payload.AssetID != 10 ||
			sub10Payload.RelPath != "Alpha.mkv" || sub10Payload.MediaRevision != 2 ||
			!slices.Equal(sub10Payload.EmbeddedStreamIndices, []int{2, 4}) || !slices.Equal(sub10Payload.RequiredAttachments, []string{"shared.ttf"}) {
			t.Fatalf("unexpected sub10 payload: %+v", sub10Payload)
		}
		if !slices.Equal(sub10.Summary.Remediations, []string{RemediationExtractEmbeddedSubtitle, RemediationExtractMediaAttachments}) {
			t.Fatalf("sub10 remediations = %v", sub10.Summary.Remediations)
		}

		sub20, ok := byKey[restoreJobKindSubtitleExtract+"|asset:20:rev:3"]
		if !ok {
			t.Fatalf("missing attachment-only subtitle_extract job for asset 20: %+v", summaries)
		}
		var sub20Payload restoreSubtitleExtractPayload
		if err := json.Unmarshal([]byte(sub20.PayloadJSON), &sub20Payload); err != nil {
			t.Fatalf("unmarshal sub20 payload: %v", err)
		}
		if sub20Payload.LibraryID != 1 || sub20Payload.ItemID != 0 || sub20Payload.AssetID != 20 ||
			sub20Payload.RelPath != "Beta.mkv" || sub20Payload.MediaRevision != 3 ||
			len(sub20Payload.EmbeddedStreamIndices) != 0 || !slices.Equal(sub20Payload.RequiredAttachments, []string{"shared.ttf"}) {
			t.Fatalf("unexpected sub20 payload: %+v", sub20Payload)
		}

		idx10, ok := byKey[restoreJobKindBuildMediaIndex+"|asset:10:rev:2"]
		if !ok {
			t.Fatalf("missing build_media_index job for asset 10")
		}
		var idx10Payload restoreBuildMediaIndexPayload
		if err := json.Unmarshal([]byte(idx10.PayloadJSON), &idx10Payload); err != nil {
			t.Fatalf("unmarshal idx10 payload: %v", err)
		}
		if idx10Payload.LibraryID != 1 || idx10Payload.AssetID != 10 || idx10Payload.RelPath != "Alpha.mkv" || idx10Payload.MediaRevision != 2 {
			t.Fatalf("unexpected idx10 payload: %+v", idx10Payload)
		}

		if _, ok := byKey[restoreJobKindBuildMediaIndex+"|asset:30:rev:1"]; !ok {
			t.Fatalf("missing build_media_index job for orphan asset 30")
		}

		bif10, ok := byKey[restoreJobKindMediaAnalysis+"|asset:10:rev:2"]
		if !ok {
			t.Fatalf("missing media_analysis job for asset 10")
		}
		var bif10Payload restoreMediaAnalysisPayload
		if err := json.Unmarshal([]byte(bif10.PayloadJSON), &bif10Payload); err != nil {
			t.Fatalf("unmarshal bif10 payload: %v", err)
		}
		if bif10Payload.AssetID != 10 || bif10Payload.LibraryID != 1 || bif10Payload.RelPath != "Alpha.mkv" {
			t.Fatalf("unexpected bif10 payload: %+v", bif10Payload)
		}
	})

	t.Run("uncovered_missing_blob_returns_error", func(t *testing.T) {
		missing := []BackupMissingBlob{
			{Key: idxKey1, Remediation: RemediationRebuildMediaIndex},
			{Key: uncoveredKey, Remediation: RemediationRebuildTrickplay},
		}
		rows := restoreRebuildObligationRows{
			MediaIndexes: []restoreIndexObligation{
				{AssetID: 10, LibraryID: 1, RelPath: "Alpha.mkv", MediaRevision: 2, BlobKey: idxKey1},
			},
		}
		if _, _, err := planRestoreRebuildJobs(missing, rows); err == nil || !strings.Contains(err.Error(), uncoveredKey) {
			t.Fatalf("expected uncovered key error naming %s, got %v", uncoveredKey, err)
		}
	})
}

type fakeRestoreJobExecer struct {
	calls     int
	batchLens []int
	lastSQL   string
	dropOne   bool
	err       error
}

func (f *fakeRestoreJobExecer) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.calls++
	f.lastSQL = sql
	if f.err != nil {
		return pgconn.CommandTag{}, f.err
	}
	kinds := args[0].([]string)
	f.batchLens = append(f.batchLens, len(kinds))
	n := len(kinds)
	if f.dropOne && n > 0 {
		n--
	}
	return pgconn.NewCommandTag(fmt.Sprintf("INSERT 0 %d", n)), nil
}

func TestEnqueueRestoreRebuildJobsBatchingAndCountVerification(t *testing.T) {
	ctx := context.Background()

	if n, err := enqueueRestoreRebuildJobsExec(ctx, nil, nil); err != nil || n != 0 {
		t.Fatalf("empty specs: got (%d, %v), want (0, nil)", n, err)
	}
	if _, err := enqueueRestoreRebuildJobsExec(ctx, nil, []restoreJobSpec{{
		Kind:        restoreJobKindBuildMediaIndex,
		ResourceKey: "asset:1:rev:1",
		Priority:    restorePriorityBuildMediaIndex,
		PayloadJSON: `{"asset_id":1}`,
	}}); err == nil {
		t.Fatal("expected error for nil execer")
	}

	// Chunking across maxRestoreJobBatchRows.
	total := maxRestoreJobBatchRows + 7
	specs := make([]restoreJobSpec, total)
	for i := range total {
		specs[i] = restoreJobSpec{
			Kind:        restoreJobKindBuildMediaIndex,
			ResourceKey: fmt.Sprintf("asset:%d:rev:1", i+1),
			Priority:    restorePriorityBuildMediaIndex,
			PayloadJSON: fmt.Sprintf(`{"library_id":1,"asset_id":%d,"rel_path":"f%d.mkv","media_revision":1}`, i+1, i+1),
			MaxAttempts: restoreDefaultJobMaxAttempts,
		}
	}
	fx := &fakeRestoreJobExecer{}
	got, err := enqueueRestoreRebuildJobsExec(ctx, fx, specs)
	if err != nil {
		t.Fatalf("enqueueRestoreRebuildJobsExec(chunked): %v", err)
	}
	if got != total || fx.calls != 2 || !slices.Equal(fx.batchLens, []int{maxRestoreJobBatchRows, 7}) {
		t.Fatalf("unexpected chunking result: got=%d calls=%d batchLens=%v", got, fx.calls, fx.batchLens)
	}
	if !strings.Contains(fx.lastSQL, "ON CONFLICT (kind, resource_key) WHERE state = 'queued'") {
		t.Fatalf("expected queued dedup clause in SQL, got %s", fx.lastSQL)
	}

	// Short RowsAffected must fail rather than silently dropping an obligation.
	fxDrop := &fakeRestoreJobExecer{dropOne: true}
	if _, err := enqueueRestoreRebuildJobsExec(ctx, fxDrop, specs[:3]); err == nil || !strings.Contains(err.Error(), "enqueued 2 rebuild jobs, want 3") {
		t.Fatalf("expected short enqueue count error, got %v", err)
	}

	// Exec error propagates.
	sentinel := errors.New("pg write failed")
	fxErr := &fakeRestoreJobExecer{err: sentinel}
	if _, err := enqueueRestoreRebuildJobsExec(ctx, fxErr, specs[:1]); !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel exec error, got %v", err)
	}
}

func TestDatasetGenerationEpochParsingAndMonotonicAdvancement(t *testing.T) {
	parseCases := []struct {
		in   string
		want int32
	}{
		{"g1-0123456789abcdef0123456789abcdef", 1},
		{"g42-abcdef", 42},
		{"", 0},
		{"g0-abcdef", 0},
		{"g-abcdef", 0},
		{"x1-abcdef", 0},
		{"g12-", 0},
		{"g12", 0},
	}
	for _, tc := range parseCases {
		if got := parseDatasetGenerationEpoch(tc.in); got != tc.want {
			t.Errorf("parseDatasetGenerationEpoch(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	// Restoring an older snapshot (g1) onto a higher-generation DB (g5) must
	// advance strictly to g6 rather than regressing to g2.
	if got := nextDatasetGenerationEpoch(5, 1, 1); got != 6 {
		t.Fatalf("nextDatasetGenerationEpoch(5, 1, 1) = %d, want 6", got)
	}
	// Restoring an archive whose manifest carried g7 (even when key rings table
	// was absent) onto a fresh DB (g1) must advance strictly to g8.
	if got := nextDatasetGenerationEpoch(1, 0, 7); got != 8 {
		t.Fatalf("nextDatasetGenerationEpoch(1, 0, 7) = %d, want 8", got)
	}
	// Brand-new DB + archive without generation starts at epoch 1.
	if got := nextDatasetGenerationEpoch(0, 0, 0); got != 1 {
		t.Fatalf("nextDatasetGenerationEpoch(0, 0, 0) = %d, want 1", got)
	}
}

// TestPG17RestoreSchedulesDurableRebuildJobsAndIsolatesGenerations exercises
// RFC v6 G9 end-to-end against real PostgreSQL 17:
//   - Durable transactional scheduling of existing jobs for every missing
//     rebuildable blob category (media index, trickplay BIF, embedded subtitles,
//     non-trickplay attachments/fonts, including shared keys across assets and
//     merged per-asset subtitle_extract payloads) across both degraded full and
//     metadata-only restores.
//   - Retained old dataset generation and repeated restore isolation: wiping
//     stale pre-restore jobs/leases/outbox/cluster_events, preserving strict
//     monotonic dataset generation advancement even when restoring an older
//     snapshot onto a higher-epoch database, and cleanly isolating repeated
//     restores of the same snapshot.
func TestPG17RestoreSchedulesDurableRebuildJobsAndIsolatesGenerations(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pool := resetCleanRoomDB(t, ctx, dbURL)
	defer pool.Close()

	genInitial, err := LoadDatasetGeneration(ctx, pool)
	if err != nil {
		t.Fatalf("LoadDatasetGeneration: %v", err)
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

	posterKey := putBlob("required-custom-poster")
	extSubKey := putBlob("1\n00:00:01,000 --> 00:00:02,000\nExternal\n")
	idx1Key := putBlob("asset1-index-blob")
	bif1Key := putBlob("asset1-trickplay-bif")
	embSub2Key := putBlob("asset1-embedded-sub-stream2")
	embSub3Key := putBlob("asset1-embedded-sub-stream3")
	sharedFontKey := putBlob("shared-ass-font-ttf-bytes")
	idx2Key := putBlob("asset2-present-index-blob")
	idx3Key := putBlob("asset3-complete-index-blob")

	var userID, libID int64
	if err := pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role)
		VALUES ('dana', '$2a$04$hashdana', 'user')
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

	insertAsset := func(canonKey, title, relPath, idxKey string, mediaRev int32) (int64, int64) {
		t.Helper()
		var itemID, verID, assetID int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
			VALUES ($1, 'movie', $2, $3, lower($3))
			RETURNING id
		`, libID, canonKey, title).Scan(&itemID); err != nil {
			t.Fatalf("insert item %s: %v", title, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_versions (item_id, label, is_default)
			VALUES ($1, 'default', TRUE)
			RETURNING id
		`, itemID).Scan(&verID); err != nil {
			t.Fatalf("insert version %s: %v", title, err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_assets (version_id, library_id, rel_path, file_size, mtime_ns, container, duration_ms, index_blob_key, index_version, media_revision)
			VALUES ($1, $2, $3, 4096, 1000, 'matroska', 90000, $4, 1, $5)
			RETURNING id
		`, verID, libID, relPath, idxKey, mediaRev).Scan(&assetID); err != nil {
			t.Fatalf("insert asset %s: %v", relPath, err)
		}
		return itemID, assetID
	}

	// Asset 1: has all 4 rebuildable artifact types + required poster & external sub.
	item1ID, asset1ID := insertAsset("movie:alpha", "Alpha", "Alpha.mkv", idx1Key, 2)
	// Asset 2: shares the font attachment key with Asset 1, has no embedded subtitle streams, present index.
	_, asset2ID := insertAsset("movie:beta", "Beta", "Beta.mkv", idx2Key, 1)
	// Asset 3: completely intact (all blobs present).
	_, asset3ID := insertAsset("movie:gamma", "Gamma", "Gamma.mkv", idx3Key, 3)

	artJSON, _ := json.Marshal(map[string]string{"poster": posterKey})
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_metadata (item_id, overview, artwork)
		VALUES ($1, 'Alpha overview', $2::jsonb)
	`, item1ID, string(artJSON)); err != nil {
		t.Fatalf("insert catalog_metadata: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_streams (asset_id, stream_index, kind, codec, is_external, blob_key)
		VALUES
			($1, 2, 'subtitle', 'ass', FALSE, $2),
			($1, 3, 'subtitle', 'srt', FALSE, $3),
			($1, 100, 'subtitle', 'srt', TRUE, $4)
	`, asset1ID, embSub2Key, embSub3Key, extSubKey); err != nil {
		t.Fatalf("insert media_streams: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_attachments (asset_id, filename, mime_type, blob_key)
		VALUES
			($1, 'trickplay.bif', 'application/x-bif', $2),
			($1, 'shared.ttf', 'font/ttf', $3),
			($4, 'shared.ttf', 'font/ttf', $3)
	`, asset1ID, bif1Key, sharedFontKey, asset2ID); err != nil {
		t.Fatalf("insert media_attachments: %v", err)
	}

	// Capture clean full snapshot A and metadata-only snapshot A.
	cleanFullPath := filepath.Join(t.TempDir(), "snap-a-clean.tar.gz")
	if _, err := Backup(ctx, pool, srcBlobs, BackupOptions{OutPath: cleanFullPath, IncludeBlobs: true}); err != nil {
		t.Fatalf("Backup(clean full): %v", err)
	}
	metaOnlyPath := filepath.Join(t.TempDir(), "snap-a-meta.tar.gz")
	if _, err := Backup(ctx, pool, nil, BackupOptions{OutPath: metaOnlyPath, IncludeBlobs: false}); err != nil {
		t.Fatalf("Backup(metadata_only): %v", err)
	}

	// Delete 5 rebuildable blobs (covering all 4 remediation kinds + shared font) and take degraded full snapshot A.
	for _, k := range []string{idx1Key, bif1Key, embSub2Key, embSub3Key, sharedFontKey} {
		if err := srcBlobs.Delete(ctx, k); err != nil {
			t.Fatalf("Delete rebuildable blob %s: %v", k, err)
		}
	}
	degradedFullPath := filepath.Join(t.TempDir(), "snap-a-degraded.tar.gz")
	degradedBackup, err := Backup(ctx, pool, srcBlobs, BackupOptions{OutPath: degradedFullPath, IncludeBlobs: true})
	if err != nil {
		t.Fatalf("Backup(degraded full): %v", err)
	}
	if !degradedBackup.Manifest.Degraded || len(degradedBackup.Manifest.MissingRebuildable) != 5 {
		t.Fatalf("unexpected degraded backup manifest: %+v", degradedBackup.Manifest)
	}

	// Mutate DB with newer-generation state: extra item B, stale jobs (including
	// a colliding queued build_media_index resource_key), stale search_outbox,
	// stale cluster_events, stale playback_active_leases, and a higher retained
	// dataset generation epoch (g5-...) plus retained sync.seq/sync.gen.
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, canonical_key, title, sort_title)
		VALUES ($1, 'movie', 'movie:delta', 'Delta', 'delta')
	`, libID); err != nil {
		t.Fatalf("insert item B: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO jobs (kind, resource_key, priority, state, payload)
		VALUES
			('library_scan', 'library:999', 50, 'queued', '{"stale_item_b":true}'::jsonb),
			('build_media_index', $1, 130, 'queued', '{"stale_payload":true}'::jsonb),
			('media_analysis', 'asset:stale', 140, 'running', '{}'::jsonb),
			('subtitle_extract', 'asset:failed', 120, 'failed', '{}'::jsonb)
	`, formatAssetRevisionResourceKey(asset1ID, 2)); err != nil {
		t.Fatalf("seed stale jobs: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO search_outbox (op, library_id) VALUES (4, $1)`, libID); err != nil {
		t.Fatalf("seed stale search_outbox: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO cluster_events (topic, node_id) VALUES ('jobs.wakeup', 'old-node')`); err != nil {
		t.Fatalf("seed stale cluster_events: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO playback_active_leases (playback_id, user_id, item_id, expires_at)
		VALUES (9001, $1, $2, now() + interval '1 hour')
	`, userID, item1ID); err != nil {
		t.Fatalf("seed stale playback_active_leases: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		UPDATE goby_security_key_rings
		SET active_epoch = 5, active_key = $2, updated_at = now()
		WHERE kind = $1
	`, DatasetGenerationKeyKind, bytes.Repeat([]byte{0x55}, 16)); err != nil {
		t.Fatalf("advance retained dataset generation to g5: %v", err)
	}

	searchDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(searchDir, "sync.seq"), []byte("100:5\n"), 0o644); err != nil {
		t.Fatalf("write sync.seq: %v", err)
	}
	if err := os.WriteFile(filepath.Join(searchDir, "sync.gen"), []byte("g5-55555555555555555555555555555555\n"), 0o644); err != nil {
		t.Fatalf("write sync.gen: %v", err)
	}

	assertScheduledJobsInDB := func(t *testing.T) {
		t.Helper()
		type dbJob struct {
			kind        string
			resourceKey string
			priority    int16
			state       string
			payload     string
		}
		rows, err := pool.Query(ctx, `SELECT kind, resource_key, priority, state, payload::text FROM jobs ORDER BY kind, resource_key`)
		if err != nil {
			t.Fatalf("query jobs: %v", err)
		}
		defer rows.Close()
		got := make(map[string]dbJob)
		total := 0
		for rows.Next() {
			var j dbJob
			if err := rows.Scan(&j.kind, &j.resourceKey, &j.priority, &j.state, &j.payload); err != nil {
				t.Fatalf("scan job: %v", err)
			}
			total++
			got[j.kind+"|"+j.resourceKey] = j
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("iterate jobs: %v", err)
		}
		if total != 4 {
			t.Fatalf("jobs table has %d rows, want 4 (stale jobs must be wiped and exact obligations scheduled): %+v", total, got)
		}

		// Asset 1 build_media_index (must NOT contain stale_payload).
		jIdx1, ok := got[restoreJobKindBuildMediaIndex+"|"+formatAssetRevisionResourceKey(asset1ID, 2)]
		if !ok || jIdx1.state != "queued" || jIdx1.priority != restorePriorityBuildMediaIndex {
			t.Fatalf("missing/invalid asset1 build_media_index job: %+v", jIdx1)
		}
		var idxPayload restoreBuildMediaIndexPayload
		if err := json.Unmarshal([]byte(jIdx1.payload), &idxPayload); err != nil {
			t.Fatalf("unmarshal asset1 build_media_index payload: %v", err)
		}
		if !idxPayload.RestoreRequired || strings.Contains(jIdx1.payload, "stale_payload") || idxPayload.AssetID != asset1ID || idxPayload.LibraryID != libID || idxPayload.RelPath != "Alpha.mkv" || idxPayload.MediaRevision != 2 {
			t.Fatalf("unexpected asset1 build_media_index payload: %s", jIdx1.payload)
		}

		// Asset 1 media_analysis (trickplay BIF).
		jBif1, ok := got[restoreJobKindMediaAnalysis+"|"+formatAssetRevisionResourceKey(asset1ID, 2)]
		if !ok || jBif1.state != "queued" || jBif1.priority != restorePriorityMediaAnalysis {
			t.Fatalf("missing/invalid asset1 media_analysis job: %+v", jBif1)
		}
		var bifPayload restoreMediaAnalysisPayload
		if err := json.Unmarshal([]byte(jBif1.payload), &bifPayload); err != nil {
			t.Fatalf("unmarshal asset1 media_analysis payload: %v", err)
		}
		if !bifPayload.RestoreRequired || bifPayload.MediaRevision != 2 || bifPayload.AssetID != asset1ID || bifPayload.LibraryID != libID || bifPayload.RelPath != "Alpha.mkv" {
			t.Fatalf("unexpected asset1 media_analysis payload: %s", jBif1.payload)
		}

		// Asset 1 merged subtitle_extract (embedded streams [2, 3] + required attachment shared.ttf).
		jSub1, ok := got[restoreJobKindSubtitleExtract+"|"+formatAssetRevisionResourceKey(asset1ID, 2)]
		if !ok || jSub1.state != "queued" || jSub1.priority != restorePrioritySubtitleExtract {
			t.Fatalf("missing/invalid asset1 subtitle_extract job: %+v", jSub1)
		}
		var sub1Payload restoreSubtitleExtractPayload
		if err := json.Unmarshal([]byte(jSub1.payload), &sub1Payload); err != nil {
			t.Fatalf("unmarshal asset1 subtitle_extract payload: %v", err)
		}
		if !sub1Payload.RestoreRequired || sub1Payload.AssetID != asset1ID || sub1Payload.ItemID != item1ID || sub1Payload.LibraryID != libID ||
			sub1Payload.RelPath != "Alpha.mkv" || sub1Payload.MediaRevision != 2 ||
			!slices.Equal(sub1Payload.EmbeddedStreamIndices, []int{2, 3}) || !slices.Equal(sub1Payload.RequiredAttachments, []string{"shared.ttf"}) {
			t.Fatalf("unexpected asset1 subtitle_extract payload: %s", jSub1.payload)
		}

		// Asset 2 attachment-only subtitle_extract (shared font key, zero embedded streams).
		jSub2, ok := got[restoreJobKindSubtitleExtract+"|"+formatAssetRevisionResourceKey(asset2ID, 1)]
		if !ok || jSub2.state != "queued" || jSub2.priority != restorePrioritySubtitleExtract {
			t.Fatalf("missing/invalid asset2 subtitle_extract job: %+v", jSub2)
		}
		var sub2Payload restoreSubtitleExtractPayload
		if err := json.Unmarshal([]byte(jSub2.payload), &sub2Payload); err != nil {
			t.Fatalf("unmarshal asset2 subtitle_extract payload: %v", err)
		}
		if sub2Payload.AssetID != asset2ID || sub2Payload.LibraryID != libID ||
			sub2Payload.RelPath != "Beta.mkv" || sub2Payload.MediaRevision != 1 ||
			len(sub2Payload.EmbeddedStreamIndices) != 0 || !slices.Equal(sub2Payload.RequiredAttachments, []string{"shared.ttf"}) {
			t.Fatalf("unexpected asset2 subtitle_extract payload: %s", jSub2.payload)
		}

		// Asset 3 (intact) must have zero scheduled jobs.
		for k := range got {
			if strings.Contains(k, fmt.Sprintf("asset:%d:", asset3ID)) {
				t.Fatalf("intact asset 3 unexpectedly received rebuild job %s", k)
			}
		}
	}

	// 1. Restore degraded full Snapshot A onto the higher-epoch DB -> epoch advances to g6-*,
	//    stale jobs/leases/outbox/cluster_events wiped, exact 4 rebuild jobs persisted.
	dstBlobs1, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(dst1): %v", err)
	}
	res1, err := Restore(ctx, pool, dstBlobs1, RestoreOptions{
		InPath:         degradedFullPath,
		Force:          true,
		SearchIndexDir: searchDir,
	})
	if err != nil {
		t.Fatalf("Restore(degraded full #1): %v", err)
	}
	if !res1.Degraded || len(res1.MissingRebuildable) != 5 || res1.RebuildJobsScheduled != 4 || !res1.SearchCursorReset {
		t.Fatalf("unexpected degraded restore #1 result: %+v", res1)
	}
	if !strings.HasPrefix(res1.DatasetGeneration, "g6-") || res1.DatasetGeneration == genInitial {
		t.Fatalf("expected DatasetGeneration g6-* advancing past retained g5, got %q", res1.DatasetGeneration)
	}
	assertScheduledJobsInDB(t)

	for _, tbl := range []string{"search_outbox", "cluster_events", "playback_active_leases"} {
		var cnt int
		if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT COUNT(*) FROM %s`, tbl)).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("table %s count after restore = (%d, %v), want (0, nil)", tbl, cnt, err)
		}
	}
	var restoredItems int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM catalog_items`).Scan(&restoredItems); err != nil || restoredItems != 3 {
		t.Fatalf("catalog_items count = (%d, %v), want (3, nil) (Delta must be absent)", restoredItems, err)
	}

	// 2. Mutate job state and perform a repeated restore of the SAME degraded archive ->
	//    dataset generation advances monotonically to g7-* and jobs are freshly reset to exact 4 queued rows.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET state = 'running', lease_owner = 'old-worker' WHERE kind = 'build_media_index'`); err != nil {
		t.Fatalf("mutate job state: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO jobs (kind, resource_key, state) VALUES ('blob_gc', 'global', 'queued')`); err != nil {
		t.Fatalf("insert extra job before repeated restore: %v", err)
	}
	dstBlobs2, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(dst2): %v", err)
	}
	res2, err := Restore(ctx, pool, dstBlobs2, RestoreOptions{
		InPath: degradedFullPath,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Restore(degraded full #2): %v", err)
	}
	if !strings.HasPrefix(res2.DatasetGeneration, "g7-") || res2.DatasetGeneration == res1.DatasetGeneration {
		t.Fatalf("expected distinct g7-* on repeated restore, got %q (prev %q)", res2.DatasetGeneration, res1.DatasetGeneration)
	}
	if !res2.Degraded || res2.RebuildJobsScheduled != 4 {
		t.Fatalf("unexpected repeated restore result: %+v", res2)
	}
	assertScheduledJobsInDB(t)

	// 3. Metadata-only restore against a target blob store that contains only the
	//    required blobs + intact asset 2/3 index blobs -> advances to g8-* and schedules
	//    the exact same 4 durable rebuild jobs.
	metaTargetBlobs := blob.NewMemoryStore()
	for _, payload := range []string{
		"required-custom-poster",
		"1\n00:00:01,000 --> 00:00:02,000\nExternal\n",
		"asset2-present-index-blob",
		"asset3-complete-index-blob",
	} {
		if _, _, err := metaTargetBlobs.Put(ctx, strings.NewReader(payload)); err != nil {
			t.Fatalf("seed metaTargetBlobs: %v", err)
		}
	}
	res3, err := Restore(ctx, pool, metaTargetBlobs, RestoreOptions{
		InPath: metaOnlyPath,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Restore(metadata_only): %v", err)
	}
	if !strings.HasPrefix(res3.DatasetGeneration, "g8-") || res3.DatasetGeneration == res2.DatasetGeneration {
		t.Fatalf("expected distinct g8-* on metadata_only restore, got %q", res3.DatasetGeneration)
	}
	if !res3.Degraded || len(res3.MissingRebuildable) != 5 || res3.RebuildJobsScheduled != 4 {
		t.Fatalf("unexpected metadata_only restore result: %+v", res3)
	}
	assertScheduledJobsInDB(t)

	// 4. Clean full restore into fresh store -> advances to g9-*, Degraded=false,
	//    and wipes all prior rebuild jobs (0 rows in jobs).
	dstBlobsClean, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS(dstClean): %v", err)
	}
	res4, err := Restore(ctx, pool, dstBlobsClean, RestoreOptions{
		InPath: cleanFullPath,
		Force:  true,
	})
	if err != nil {
		t.Fatalf("Restore(clean full): %v", err)
	}
	if !strings.HasPrefix(res4.DatasetGeneration, "g9-") || res4.DatasetGeneration == res3.DatasetGeneration {
		t.Fatalf("expected distinct g9-* on clean restore, got %q", res4.DatasetGeneration)
	}
	if res4.Degraded || len(res4.MissingRebuildable) != 0 || res4.RebuildJobsScheduled != 0 {
		t.Fatalf("unexpected clean restore result: %+v", res4)
	}
	var cleanJobsCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM jobs`).Scan(&cleanJobsCount); err != nil || cleanJobsCount != 0 {
		t.Fatalf("jobs count after clean restore = (%d, %v), want (0, nil)", cleanJobsCount, err)
	}
}
