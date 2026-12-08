//go:build linux

package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
)

type verifyHotQueryTracer struct {
	enabled atomic.Bool
	mu      sync.Mutex
	queries []string
}

func (tr *verifyHotQueryTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if tr.enabled.Load() {
		tr.mu.Lock()
		tr.queries = append(tr.queries, data.SQL)
		tr.mu.Unlock()
	}
	return ctx
}

func (tr *verifyHotQueryTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *verifyHotQueryTracer) reset() {
	tr.mu.Lock()
	tr.queries = tr.queries[:0]
	tr.mu.Unlock()
}

func (tr *verifyHotQueryTracer) snapshot() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.queries...)
}

func TestVerifyPlaybackMediaForCheckedEpochCacheAndInvalidation(t *testing.T) {
	fixture := mediaSourceTestCatalog(t, nil)
	tracer := &verifyHotQueryTracer{}
	cfg := fixture.pool.Config()
	cfg.ConnConfig.Tracer = tracer
	tracedPool, err := pgxpool.NewWithConfig(fixture.ctx, cfg)
	if err != nil {
		t.Fatalf("create traced pool: %v", err)
	}
	t.Cleanup(tracedPool.Close)

	principal, play := playbackMediaTestPrincipal(t, fixture, false)
	if err := fixture.store.Close(fixture.ctx); err != nil {
		t.Fatalf("close initial fixture store: %v", err)
	}
	tracedStore, err := New(tracedPool, fixture.store.prober, []string{fixture.allowedRoot})
	if err != nil {
		t.Fatalf("create traced store: %v", err)
	}
	t.Cleanup(func() { _ = tracedStore.Close(context.Background()) })
	// Warm the root anchor once via AuthorizePlaybackMediaFor.
	file, initial, err := tracedStore.AuthorizePlaybackMediaFor(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false)
	if err != nil {
		t.Fatalf("warm authorize: %v", err)
	}
	_ = file.Close()

	// First VerifyPlaybackMediaForChecked populates hlsVerifyHot.
	checkCalls := 0
	first, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, func(PlaybackMediaAuthorization) error {
		checkCalls++
		return nil
	})
	if err != nil {
		t.Fatalf("first verify: %v", err)
	}
	if first.Source.ETag != initial.Source.ETag || checkCalls != 1 {
		t.Fatalf("unexpected first verify result: etag=%q want=%q checks=%d", first.Source.ETag, initial.Source.ETag, checkCalls)
	}

	// Second VerifyPlaybackMediaForChecked must hit hlsVerifyHot using only the
	// lock-free runtime_invalidation_epochs sequence query (no BEGIN/FOR SHARE).
	tracer.reset()
	tracer.enabled.Store(true)
	second, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, func(PlaybackMediaAuthorization) error {
		checkCalls++
		return nil
	})
	tracer.enabled.Store(false)
	if err != nil {
		t.Fatalf("second verify: %v", err)
	}
	if second.Source.ETag != initial.Source.ETag || checkCalls != 2 {
		t.Fatalf("unexpected second verify result: etag=%q checks=%d", second.Source.ETag, checkCalls)
	}
	queries := tracer.snapshot()
	if len(queries) != 1 || !strings.Contains(queries[0], "runtime_invalidation_epochs_auth_epoch_seq") {
		t.Fatalf("expected 1 sequence-only epoch query on cached verify hit, got %d: %v", len(queries), queries)
	}

	// Steady TimeUpdate heartbeat must NOT invalidate hlsVerifyHot.
	owner := playbackMediaOwner(principal)
	pos := int64(5_000_000)
	if _, _, err := tracedStore.ReportPlayback(fixture.ctx, owner, PlaybackReport{
		PlaySessionID: play.ID, ItemID: fixture.item.ID, MediaSourceID: play.MediaSourceID, Event: "Started", PositionTicks: &pos,
	}); err != nil {
		t.Fatalf("report start: %v", err)
	}
	// Re-warm cache after Playing state transition (state transition bumps auth_epoch).
	if _, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, nil); err != nil {
		t.Fatalf("rewarm verify after start: %v", err)
	}
	pos2 := int64(10_000_000)
	if _, _, err := tracedStore.ReportPlayback(fixture.ctx, owner, PlaybackReport{
		PlaySessionID: play.ID, ItemID: fixture.item.ID, MediaSourceID: play.MediaSourceID, Event: "Progress", PositionTicks: &pos2, EventName: "TimeUpdate",
	}); err != nil {
		t.Fatalf("report steady timeupdate: %v", err)
	}
	tracer.reset()
	tracer.enabled.Store(true)
	if _, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, nil); err != nil {
		t.Fatalf("verify after steady timeupdate: %v", err)
	}
	tracer.enabled.Store(false)
	queries = tracer.snapshot()
	if len(queries) != 1 || !strings.Contains(queries[0], "runtime_invalidation_epochs_auth_epoch_seq") {
		t.Fatalf("steady TimeUpdate unexpectedly invalidated hlsVerifyHot: got %d queries: %v", len(queries), queries)
	}

	// Physical file replacement on disk (without DB update) must still fail via warm Lstat.
	targetPath := fixture.item.Path
	replacement := filepath.Join(filepath.Dir(targetPath), "replacement.mkv")
	if err := os.WriteFile(replacement, []byte("different-content-length-payload"), 0o600); err != nil {
		t.Fatalf("write replacement: %v", err)
	}
	if err := os.Rename(replacement, targetPath); err != nil {
		t.Fatalf("replace media file: %v", err)
	}
	if _, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, nil); !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("expected ErrSourceChanged after disk replacement, got %v", err)
	}

	// Stopping playback bumps auth_epoch and must immediately invalidate cache.
	if _, _, err := tracedStore.ReportPlayback(fixture.ctx, owner, PlaybackReport{
		PlaySessionID: play.ID, ItemID: fixture.item.ID, MediaSourceID: play.MediaSourceID, Event: "Stopped",
	}); err != nil {
		t.Fatalf("report stop: %v", err)
	}
	if _, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal, play.ID, fixture.item.ID, play.MediaSourceID, false, initial.Source, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after stop, got %v", err)
	}

	// Policy disablement on a fresh play session must immediately reject.
	tracedFixture := fixture
	tracedFixture.store = tracedStore
	principal2, play2 := playbackMediaTestPrincipal(t, tracedFixture, false)
	if _, err := fixture.pool.Exec(fixture.ctx, `UPDATE users SET is_disabled = true WHERE id = $1`, principal2.User.ID); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	if _, err := tracedStore.VerifyPlaybackMediaForChecked(fixture.ctx, principal2, play2.ID, fixture.item.ID, play2.MediaSourceID, false, initial.Source, nil); !errors.Is(err, identity.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after disabling user, got %v", err)
	}
}
