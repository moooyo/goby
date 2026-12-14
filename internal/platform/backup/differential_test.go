package backup

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/platform/blob"
)

func TestPG17DifferentialBackupAndMarks(t *testing.T) {
	ctx := t.Context()
	db := resetCleanRoomDB(t, ctx, requirePG17TestURL(t))
	defer db.Close()
	if _, err := LoadDatasetGeneration(ctx, db); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	src, err := blob.NewLocalCAS(filepath.Join(dir, "src"))
	if err != nil {
		t.Fatal(err)
	}
	put := func(s string) string {
		t.Helper()
		k, _, err := src.Put(ctx, strings.NewReader(s))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'demo','movie','file:///tmp/demo'); INSERT INTO catalog_items(id,library_id,kind,title,sort_title) VALUES(1,1,'movie','old','old')`)
	keep, obsolete := put("unchanged"), put("obsolete")
	exec(`INSERT INTO catalog_metadata(item_id,artwork) VALUES(1,jsonb_build_object('poster',$1::text,'backdrop',$2::text))`, keep, obsolete)
	full := filepath.Join(dir, "full.tar.gz")
	if _, err := Backup(ctx, db, src, BackupOptions{IncludeBlobs: true, OutPath: full}); err != nil {
		t.Fatal(err)
	}
	changed := put("new object")
	exec(`UPDATE catalog_items SET title='new';`)
	exec(`UPDATE catalog_metadata SET artwork=jsonb_build_object('poster',$1::text,'backdrop',$2::text)`, keep, changed)
	delta := filepath.Join(dir, "change.tar.gz")
	result, err := Backup(ctx, db, src, BackupOptions{IncludeBlobs: true, OutPath: delta, BasePath: full})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Manifest.BaseKeys) != 1 || result.Manifest.BaseKeys[0] != keep || len(result.Manifest.Blobs) != 1 || result.Manifest.Blobs[0].Key != changed || result.BlobBytes != 10 {
		t.Fatalf("incorrect differential: %+v", result.Manifest.Blobs)
	}
	if _, err := VerifyArchive(delta); err == nil {
		t.Fatal("accepted missing base")
	}
	if _, err := VerifyArchiveWithBase(delta, full); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(ctx, db, src, BackupOptions{IncludeBlobs: true, OutPath: full, BasePath: full}); err == nil {
		t.Fatal("overwrote base")
	}
	wrong := filepath.Join(dir, "wrong.tar.gz")
	exec(`UPDATE catalog_metadata SET artwork='{}'`)
	if _, err := Backup(ctx, db, src, BackupOptions{IncludeBlobs: true, OutPath: wrong}); err != nil {
		t.Fatal(err)
	}
	dst := blob.NewMemoryStore()
	if _, err := Restore(ctx, db, dst, RestoreOptions{InPath: delta, BasePath: wrong, Force: true}); err == nil {
		t.Fatal("accepted incomplete base")
	}
	if _, err := dst.Stat(ctx, changed); !errors.Is(err, blob.ErrNotFound) {
		t.Fatal("wrote CAS before base verification")
	}
	restored, err := Restore(ctx, db, dst, RestoreOptions{InPath: delta, BasePath: full, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if restored.BlobsRestored != 2 || restored.BlobBytes != 19 {
		t.Fatalf("restore: %d/%d", restored.BlobsRestored, restored.BlobBytes)
	}
	if _, err := dst.Stat(ctx, obsolete); !errors.Is(err, blob.ErrNotFound) {
		t.Fatal("restored unrelated base blob")
	}
	var title string
	if err := db.QueryRow(ctx, `SELECT title FROM catalog_items WHERE id=1`).Scan(&title); err != nil || title != "new" {
		t.Fatalf("title: %s %v", title, err)
	}
	if _, err := Backup(ctx, db, src, BackupOptions{IncludeBlobs: true, OutPath: delta, BasePath: full}); err == nil {
		t.Fatal("used previous dataset generation")
	}
	// Use an isolated CAS and artificial clock; never sweep a deployed store.
	now := time.Now().UTC().Add(10 * 24 * time.Hour)
	pinned := put("pinned")
	pin, err := src.PinKeys(ctx, []string{pinned}, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Release(ctx)
	stats, err := blob.MarkAndSweepPG(ctx, db, src, now, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Deleted != 1 || stats.LiveRetained != 2 || stats.PinnedRetained != 1 {
		t.Fatalf("GC: %+v", stats)
	}
	for _, key := range []string{keep, changed, pinned} {
		if _, err := src.Stat(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
}
