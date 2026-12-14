package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/platform/pg"
)

// TestPG17StateCost requires a private PG17 cluster: the schema is reset and
// WAL accounting includes all writes to that cluster. No media is decoded.
func TestPG17StateCost(t *testing.T) {
	if os.Getenv("GOBY_RUN_STATE_COST") != "1" {
		t.Skip("requires isolated PostgreSQL 17")
	}
	n, err := strconv.Atoi(os.Getenv("GOBY_STATE_VIEWERS"))
	if err != nil || n < 32 || n > 100000 || n%32 != 0 {
		t.Fatal("expected 32..100000 viewers in multiples of 32")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	url := requirePG17TestURL(t)
	db := resetCleanRoomDB(t, ctx, url)
	defer db.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO libraries(id,name,kind,storage_uri) VALUES(1,'Test','movie','file:///tmp/test')`)
	exec(`INSERT INTO catalog_items(id,library_id,kind,title,sort_title) SELECT i,1,'movie','title-'||i,'title-'||i FROM generate_series(1,$1::int)i`, max(20000, n))
	exec(`INSERT INTO users(id,username,password_hash,role) SELECT i,'viewer-'||i,'unused','user' FROM generate_series(1,$1::int)i`, n)
	exec(`ANALYZE catalog_items, users`)
	pools, err := pg.Open(ctx, pg.DefaultConfig(url))
	if err != nil {
		t.Fatal(err)
	}
	defer pools.Close()
	svc := playstate.NewService(playstate.NewPGStore(pools.Foreground), nil, playstate.Config{NodeID: "test", ActiveTTL: 90 * time.Second})
	background := catalog.NewPGRepository(pools.Background)
	now := time.Now().UTC().Truncate(time.Second)
	phase := func(label string, work func()) {
		t.Helper()
		var lsn string
		if err := db.QueryRow(ctx, `SELECT pg_current_wal_insert_lsn()::text`).Scan(&lsn); err != nil {
			t.Fatal(err)
		}
		end := benchCPUPhase(t, label)
		start := time.Now()
		work()
		elapsed := time.Since(start)
		end()
		var wal int64
		if err := db.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1::pg_lsn)::bigint`, lsn).Scan(&wal); err != nil {
			t.Fatal(err)
		}
		t.Logf("STATE phase=%s wall_us=%d wal_bytes=%d", label, elapsed.Microseconds(), wal)
		if t.Failed() {
			t.FailNow()
		}
	}
	parallel := func(label string, fn func(int64) error) {
		t.Helper()
		lats := make([]int64, n)
		var wg sync.WaitGroup
		for w := range 32 {
			wg.Go(func() {
				for i := w; i < n; i += 32 {
					start := time.Now()
					if err := fn(int64(i + 1)); err != nil {
						t.Errorf("%s viewer %d: %v", label, i+1, err)
						return
					}
					lats[i] = time.Since(start).Microseconds()
				}
			})
		}
		wg.Wait()
		slices.Sort(lats)
		t.Logf("CALL phase=%s p99_us=%d", label, lats[len(lats)*99/100])
	}
	playback := func(id int64) int64 { return playstate.MinPlaybackID + id }
	phase("admit", func() {
		parallel("admit", func(id int64) error {
			_, err := svc.AdmitPlayback(ctx, playstate.AdmitPlaybackRequest{UserID: id, AuthSessionID: id, ItemID: id, PlaybackID: playback(id), MaxActiveSessions: 1, StrictAdmission: true, LogicalDurationMS: 7200000, IntentRevision: 1, Now: now})
			return err
		})
	})
	flush := func() {
		t.Helper()
		if err := svc.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	report := func(id, seq int64) error {
		state := playstate.PlaybackStatePresenting
		if seq%3 == 0 {
			state = playstate.PlaybackStateSeeking
		}
		r := svc.ReportPlaybackProgress(ctx, playstate.PlaybackProgressReport{UserID: id, AuthSessionID: id, ItemID: id, PlaybackID: playback(id), IntentRevision: 1, PlanRevision: 1, EventSeq: seq, PositionMS: seq*1000 + id, State: state, Presented: true, Now: now.Add(time.Duration(seq) * time.Second)})
		if !r.Accepted {
			return fmt.Errorf("seq %d rejected: %s", seq, r.RejectReason)
		}
		return nil
	}
	phase("present", func() { parallel("present", func(id int64) error { return report(id, 1) }); flush() })
	exec(`ANALYZE playback_active_leases, user_item_state`)
	check := func(q string, want int) {
		t.Helper()
		var count int
		if err := db.QueryRow(ctx, q).Scan(&count); err != nil || count != want {
			t.Fatalf("check %s: %d/%d %v", q, count, want, err)
		}
	}
	check(`SELECT count(*) FROM playback_active_leases WHERE last_event_seq=1 AND state='presenting'`, n)
	phase("idle", func() {
		for range 12 {
			flush()
		}
	})
	phase("sparse", func() {
		for i := range 10 {
			for j := i; j < n; j += 10 {
				if err := report(int64(j+1), int64(i+2)); err != nil {
					t.Fatal(err)
				}
			}
			flush()
		}
	})
	check(`SELECT count(*) FROM playback_active_leases WHERE last_event_seq=2+(user_id-1)%10`, n)
	for round, name := range []string{"all", "mixed"} {
		phase(name, func() {
			var bg sync.WaitGroup
			defer bg.Wait()
			if round == 1 {
				bg.Go(func() {
					var last int64
					for range 20 {
						docs, next, e := background.FetchSearchDocsPage(ctx, 1, last, 1000)
						if e != nil || len(docs) != 1000 {
							t.Errorf("projection: %d: %v", len(docs), e)
							return
						}
						last = next
					}
				})
			}
			for i := range 6 {
				seq := int64(12 + round*6 + i)
				parallel(name, func(id int64) error { return report(id, seq) })
				flush()
			}
		})
	}
	check(`SELECT count(*) FROM user_item_state u JOIN playback_active_leases p ON p.user_id=u.user_id AND p.item_id=u.item_id WHERE p.last_event_seq=23 AND p.state='presenting' AND p.owner_version=u.resume_owner_version AND p.playback_id=u.resume_owner_playback_id AND u.position_ms=23000+u.user_id`, n)
	stop := func(id int64) playstate.StopPlaybackRequest {
		return playstate.StopPlaybackRequest{UserID: id, AuthSessionID: id, ItemID: id, PlaybackID: playback(id), TerminalOpID: fmt.Sprint("stop-", id), EventSeq: 24, IntentRevision: 1, PlanRevision: 1, Reason: playstate.StopReasonNormal, PositionMS: 24000 + id, Now: now.Add(24 * time.Second)}
	}
	for _, name := range []string{"stop", "replay"} {
		phase(name, func() {
			parallel(name, func(id int64) error {
				r, err := svc.StopPlayback(ctx, stop(id))
				if err != nil {
					return err
				}
				if r.Deduplicated != (name == "replay") {
					return fmt.Errorf("deduplicated=%t", r.Deduplicated)
				}
				return nil
			})
		})
	}
	flush()
	check(`SELECT count(*) FROM playback_active_leases`, 0)
	check(`SELECT count(*) FROM playback_terminal_receipts`, n)
	check(`SELECT count(*) FROM user_item_state WHERE position_ms=24000+user_id AND NOT watched AND play_count=0`, n)
}
