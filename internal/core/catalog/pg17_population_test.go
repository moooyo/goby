package catalog_test

import (
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/testutil"
)

// Requires a disposable database. The large arm keeps history size independent
// of the number of changed accounts; no login or credential traffic is involved.
func TestPG17Population(t *testing.T) {
	ctx := t.Context()
	db := testutil.ResetCleanRoomDB(t, ctx, testutil.RequirePG17TestURL(t))
	defer db.Close()
	n, depth := 10000, 128
	if os.Getenv("GOBY_RUN_POPULATION") == "1" {
		n, depth = 1000000, 16384
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	dense := os.Getenv("GOBY_DENSE_POPULATION") == "1"
	exec(`INSERT INTO users(id,username,password_hash,role,disabled,auth_gen,policy_version)
 SELECT i,'viewer-'||i,'unused','user',i%1000=0,CASE WHEN i%1000=1 THEN 3 ELSE 1 END,CASE WHEN i%1000=2 OR $2::boolean THEN 4 ELSE 1 END FROM generate_series(1,$1::int) i`, n, dense)
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Local','movie','file:///tmp/local')`)
	exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title) SELECT i,1,'movie','Movie '||i,'movie' FROM generate_series(1,$1::int) i`, depth)
	exec(`INSERT INTO user_item_state(user_id,item_id,position_ms,last_played_at) SELECT u,i,u*100000::bigint+i,now()-i*interval '1 minute' FROM generate_series(3,66) u CROSS JOIN generate_series(1,$1::int) i`, depth)
	exec(`ANALYZE users; ANALYZE user_item_state; ANALYZE catalog_items`)
	svc := identity.NewService(identity.NewPGRepository(db))
	defer svc.Close()
	repo := catalog.NewPGRepository(db)
	for _, phase := range []string{"startup", "reconcile", "history"} {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		stop := testutil.BenchCPUPhase(t, phase)
		start := time.Now()
		if phase == "history" {
			for uid := int64(3); uid <= 66; uid++ {
				rows, err := repo.QueryHomeResume(ctx, catalog.UserAccess{UserID: uid, AllLibraries: true}, []int64{1}, 12)
				if err != nil || len(rows) != 12 {
					t.Fatalf("resume: %d %v", len(rows), err)
				}
				for i, row := range rows {
					if row.ID != int64(i+1) || row.UserState.PositionMS != uid*100000+row.ID {
						t.Fatalf("wrong history for user %d item %d", uid, row.ID)
					}
				}
			}
		} else if err := svc.WarmRevocations(ctx); err != nil {
			t.Fatal(err)
		}
		elapsed := time.Since(start)
		stop()
		runtime.ReadMemStats(&after)
		t.Logf("POP phase=%s users=%d states=%d history=%d alloc=%d wall_us=%d", phase, n, svc.RevocationCache().UserStateLen(), depth*64, after.TotalAlloc-before.TotalAlloc, elapsed.Microseconds())
	}
	// The list endpoint must not load unrelated accounts or their grants.
	for _, prefix := range []string{"", "ViEwEr-9"} {
		filter := identity.ListUsersFilter{Query: prefix, Limit: 50}
		seen := map[int64]bool{}
		stop := testutil.BenchCPUPhase(t, "directory")
		start := time.Now()
		for range 10 {
			page, err := svc.ListUsersPage(ctx, filter)
			if err != nil || len(page.Users) != filter.Limit || !page.HasMore || page.NextCursor == "" {
				t.Fatalf("page size=%d more=%t %v", len(page.Users), page.HasMore, err)
			}
			for _, user := range page.Users {
				if seen[user.ID] || !strings.HasPrefix(user.Username, strings.ToLower(prefix)) {
					t.Fatalf("wrong directory result %d", user.ID)
				}
				seen[user.ID] = true
			}
			filter.Cursor = page.NextCursor
		}
		stop()
		t.Logf("DIRECTORY filtered=%t pages=10 rows=%d wall_us=%d", prefix != "", len(seen), time.Since(start).Microseconds())
	}
	if dense {
		if got := svc.RevocationCache().UserStateLen(); got != n {
			t.Fatalf("dense snapshot: %d", got)
		}
		return
	}
	if got := svc.RevocationCache().UserStateLen(); got != n/1000*3 {
		t.Fatalf("missing changed users: %d", got)
	}
	cache := svc.RevocationCache()
	check := func(id int64, want bool) {
		t.Helper()
		if got := cache.IsTicketRevoked(ticket.Claims{UserID: id, AuthGen: 1, PolicyVersion: 1}, time.Now()); got != want {
			t.Fatalf("viewer %d: revoked=%v, want %v", id, got, want)
		}
	}
	check(1000, true)
	check(1, true)
	check(2, true)
	check(3, false)
	cache.Record(identity.RevocationEntry{Scope: identity.RevocationUser, TargetID: 4, ExpiresAt: time.Now().Add(time.Hour)})
	check(4, true)
	// The older transaction commits after the next reconciliation snapshot.
	// Advancing to the highest observed XID would silently skip its update.
	late, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer late.Rollback(ctx)
	if _, err := late.Exec(ctx, `UPDATE users SET auth_gen=2 WHERE id=5`); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE users SET auth_gen=2 WHERE id=3`)
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatal(err)
	}
	check(3, true)
	check(4, false)
	check(5, false)
	if err := late.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := svc.WarmRevocations(ctx); err != nil {
		t.Fatal(err)
	}
	check(5, true)
}
