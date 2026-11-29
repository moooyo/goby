//go:build linux

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsStartupClaimReadbackKey struct{}

type hlsStartupClaimReadbackTrace struct {
	playbackMediaResponseFenceTrace
}

func (trace *hlsStartupClaimReadbackTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if ctx.Value(hlsStartupClaimReadbackKey{}) != trace {
		return ctx
	}
	return trace.playbackMediaResponseFenceTrace.TraceQueryStart(ctx, conn, data)
}

func TestHTTPHLSStartupRecoveryRevocationAfterSourceOpen(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	h.server.Close()
	if err := h.f.app.Close(h.f.ctx); err != nil {
		t.Fatal(err)
	}
	trace := &hlsStartupClaimReadbackTrace{playbackMediaResponseFenceTrace: playbackMediaResponseFenceTrace{
		observer: h.f.pool, id: h.accounts.viewer.userID,
		statement: `UPDATE users SET policy=policy || '{"EnableVideoPlaybackTranscoding":false}'::jsonb WHERE id=$1`,
	}}
	cfg := h.f.pool.Config()
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(h.f.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	users := identity.New(pool)
	app, err := New(h.f.ctx, h.f.cfg, pool, users, h.f.log, "hls-startup-claim-authority")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := app.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	h.f.app, h.f.users, h.f.handler = app, users, app.Handler()
	h.server = httptest.NewServer(h.f.handler)
	t.Cleanup(h.server.Close)
	attempt := hlsStartupHTTPNegotiation(t, h, true, 0)
	jobs := &hlsStartupFailureJobs{&hlsSegmentFailureJobs{hlsJobs: app.hls.manager, err: transcode.ErrCacheAccountingWaitTimeout}}
	app.hls.mu.Lock()
	app.hls.manager = jobs
	app.hls.mu.Unlock()
	failure := h.request(t, http.MethodGet, attempt.playlist, nil, nil)
	expectHLSHTTPStatus(t, failure, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, failure, "1")

	// The first source publication readback runs after the policy snapshot
	// and the rooted open, but before handing the descriptor back to the claim.
	// Commit a real permission change there, with no mechanism to update HLS's
	// in-memory attempt. The fix must find the durable change on its own.
	trace.active.Store(true)
	ctx := context.WithValue(h.f.ctx, hlsStartupClaimReadbackKey{}, trace)
	request := httptest.NewRequestWithContext(ctx, http.MethodPost, attempt.claim, nil)
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header = h.accounts.viewer.headers.Clone()
	response := httptest.NewRecorder()
	h.f.handler.ServeHTTP(response, request)
	trace.active.Store(false)
	trace.once.Do(func() { t.Fatal("claim did not reach the post-open source readback") })
	if trace.err != nil {
		t.Fatal("playback policy did not commit during source verification; authority may have remained locked across I/O")
	}
	if response.Code != http.StatusForbidden || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("claim after committed transcode revocation = %d, want 403 without caching", response.Code)
	}
	if jobs.attempts.Load() != 1 {
		t.Fatal("a claim started transcode admission")
	}
	assertHLSStartupJobs(t, h, attempt.playID, 0)

	// A denied claim did not consume the receipt or lose the original prepared
	// play. After restoring permission it can still be consumed exactly once.
	h.policy(t, true)
	expectHLSStartupClaim(t, h, attempt, http.StatusOK)
	expectHLSStartupClaim(t, h, attempt, http.StatusNotFound)
}
