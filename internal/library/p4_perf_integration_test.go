package library

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/media"
)

type sqlRecordTracer struct {
	enabled atomic.Bool
	mu      sync.Mutex
	sqls    []string
}

func (tr *sqlRecordTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.enabled.Load() {
		tr.mu.Lock()
		tr.sqls = append(tr.sqls, strings.TrimSpace(data.SQL))
		tr.mu.Unlock()
	}
	return ctx
}

func (tr *sqlRecordTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *sqlRecordTracer) reset() {
	tr.mu.Lock()
	tr.sqls = nil
	tr.mu.Unlock()
}

func (tr *sqlRecordTracer) snapshot() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.sqls...)
}

func TestP4ImagesAndPreferencesSingleQueryAndCleanupSkip(t *testing.T) {
	ctx, fixturePool, store, owner, ids := playSessionFixture(t, 2)
	tracer := &sqlRecordTracer{}
	cfg := fixturePool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	libraryIntegrationPoolCleanup(t, tracedPool)
	store.pool = tracedPool
	t.Cleanup(func() { store.pool = fixturePool })

	subject := Subject{UserID: owner.UserID}

	// 1. ImagesForItemsFor uses 1 single query for unrestricted standard users on ordinary items.
	tracer.reset()
	tracer.enabled.Store(true)
	images, err := store.ImagesForItemsFor(ctx, subject, ids)
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("ImagesForItemsFor failed: %v", err)
	}
	if images == nil {
		t.Fatalf("expected non-nil image map")
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("ImagesForItemsFor expected 1 SQL query on fast path, got %d: %v", len(got), got)
	}

	// 2. GetPlaybackPreferencesFor uses 1 single query for unrestricted standard users.
	tracer.reset()
	tracer.enabled.Store(true)
	prefs, err := store.GetPlaybackPreferencesFor(ctx, subject, ids[0], media.SourceID(ids[0]))
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("GetPlaybackPreferencesFor failed: %v", err)
	}
	if prefs.ResumeTicks != 0 || prefs.AudioStreamIndex != nil || prefs.SubtitleStreamIndex != nil {
		t.Fatalf("unexpected initial preferences: %+v", prefs)
	}
	if got := tracer.snapshot(); len(got) != 1 {
		t.Fatalf("GetPlaybackPreferencesFor expected 1 SQL query on fast path, got %d: %v", len(got), got)
	}

	// 3. PreparePlayback skips cleanupPlayback write CTEs when owner has no stale rows.
	tracer.reset()
	tracer.enabled.Store(true)
	session, err := store.PreparePlayback(ctx, owner, ids[0], media.SourceID(ids[0]), "")
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("PreparePlayback failed: %v", err)
	}
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "FOR UPDATE OF play SKIP LOCKED") || strings.Contains(sql, "DELETE FROM client_playback_references") {
			t.Fatalf("PreparePlayback ran unnecessary cleanupPlayback write query: %s", sql)
		}
	}

	// 4. Expiring a play_session row causes cleanupPlaybackIfNeeded to run full cleanupPlayback.
	if _, err := fixturePool.Exec(ctx, `UPDATE play_sessions SET expires_at = clock_timestamp() - interval '1 minute' WHERE id = $1`, session.ID); err != nil {
		t.Fatalf("expire play session: %v", err)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	if _, err := store.PreparePlayback(ctx, owner, ids[1], media.SourceID(ids[1]), ""); err != nil {
		t.Fatalf("PreparePlayback after expiry failed: %v", err)
	}
	tracer.enabled.Store(false)
	ranCleanup := false
	for _, sql := range tracer.snapshot() {
		if strings.Contains(sql, "FOR UPDATE OF play SKIP LOCKED") {
			ranCleanup = true
			break
		}
	}
	if !ranCleanup {
		t.Fatalf("expected cleanupPlayback to run when an expired session existed, queries: %v", tracer.snapshot())
	}
	var state string
	if err := fixturePool.QueryRow(ctx, `SELECT state FROM play_sessions WHERE id = $1`, session.ID).Scan(&state); err != nil {
		t.Fatalf("read expired play session state: %v", err)
	}
	if state != "Expired" {
		t.Fatalf("expected expired session to be marked Expired by cleanup, got %q", state)
	}
}
