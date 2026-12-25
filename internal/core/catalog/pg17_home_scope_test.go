package catalog_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/testutil"
)

// Measure the PG home refresh path directly, without search engine polling. Apply each delta
// synchronously after the real data and outbox transaction commits.
func TestPG17ScopedHomeRefresh(t *testing.T) {
	ctx := t.Context()
	db := testutil.ResetCleanRoomDB(t, ctx, testutil.RequirePG17TestURL(t))
	defer db.Close()
	if _, err := db.Exec(ctx, `INSERT INTO libraries(id,name,kind,storage_uri)
		SELECT i,'Shelf '||i,'movie','file:///tmp/shelf-'||i FROM generate_series(1,8) i;
		INSERT INTO users(id,username,password_hash,role)
		SELECT i,'viewer-'||i,'unused','user' FROM generate_series(1,64) i;
		INSERT INTO catalog_items(id,library_id,kind,title,sort_title)
		SELECT i,i,'movie','Original','original' FROM generate_series(1,8) i`); err != nil {
		t.Fatal(err)
	}
	svc := catalog.NewService(catalog.NewPGRepository(db))
	cfg := media.CatalogSyncConfig{Catalog: svc}
	read := func(title string) {
		t.Helper()
		for uid := int64(1); uid <= 64; uid++ {
			lib := (uid-1)%8 + 1
			u := catalog.UserAccess{UserID: uid, AllowedLibraries: map[int64]struct{}{lib: {}}}
			home, err := svc.Home(ctx, u, 12)
			want := "Original"
			if lib == 1 {
				want = title
			}
			if err != nil || len(home.Latest) != 1 || home.Latest[0].ID != lib || home.Latest[0].Title != want {
				t.Fatalf("viewer %d wants %s, got %+v: %v", uid, want, home.Latest, err)
			}
		}
	}
	read("Original")
	start := time.Now()
	finish := testutil.BenchCPUPhase(t, "home_updates")
	var acquires int64
	for i := range 8 {
		title := fmt.Sprintf("Updated %d", i)
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `UPDATE catalog_items SET title=$1 WHERE id=1`, title); err != nil {
				return err
			}
			return pg.TouchSearchUpdatedAtTx(ctx, tx, []int64{1})
		})
		if err != nil {
			t.Fatal(err)
		}
		media.ApplyCatalogProjection(ctx, cfg, catalog.CatalogProjectionBatch{Libraries: []catalog.LibraryProjectionDelta{{LibraryID: 1, UpsertedItemIDs: []int64{1}}}})
		before := db.Stat().AcquireCount()
		read(title)
		acquires += db.Stat().AcquireCount() - before
	}
	finish()
	t.Logf("HOME reads=512 acquires=%d wall_us=%d", acquires, time.Since(start).Microseconds())
	// A restored snapshot can reuse the same outbox cursor. No incremental
	// event is expected; the full reset itself must invalidate Latest.
	if _, err := db.Exec(ctx, `UPDATE catalog_items SET title='Restored' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	media.ApplyCatalogProjection(ctx, cfg, catalog.CatalogProjectionBatch{FullReset: true})
	read("Restored")
}
