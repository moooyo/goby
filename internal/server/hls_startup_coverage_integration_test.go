//go:build linux

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

// The first read retains the real producer's output and ownership. Only the
// optional refresh is controlled, to place policy changes without sleep ordering.
type hlsStartupCoverageTestJobs struct {
	*hlsSegmentFailureJobs
	refreshes atomic.Int32
	once      sync.Once
	refresh   func()
}

func (jobs *hlsStartupCoverageTestJobs) TryOpen(scope transcode.Scope, id, name string) (*transcode.ReadHandle, error) {
	if name != "main.m3u8" {
		return jobs.hlsJobs.TryOpen(scope, id, name)
	}
	jobs.refreshes.Add(1)
	jobs.once.Do(jobs.refresh)
	return nil, transcode.ErrBusy
}

func TestHTTPHLSStartupCoverageReauthorizesOnFallback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		timeout     bool
		claim       bool
		change      string
		want        int
		wantRefresh bool
	}{
		{"normal startup", false, false, "", http.StatusOK, false},
		{"timeout without claim", true, false, "", http.StatusOK, false},
		{"optional read busy", true, true, "", http.StatusOK, true},
		{"revoke during optional read", true, true, "revoke", http.StatusForbidden, true},
		{"stop during optional read", true, true, "stop", http.StatusNotFound, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHLSHTTPFixture(t)
			newHLSEmbeddedTextSource(t, h, t.TempDir())
			// Withhold ENDLIST via a paced encoder so the first genuine read is
			// shorter than the startup goal. This does not substitute a manifest.
			runtime := paceStartupCoverageEncoder(t, h)
			attempt := hlsStartupHTTPNegotiation(t, h, true, 0)
			jobs := &hlsStartupCoverageTestJobs{hlsSegmentFailureJobs: &hlsSegmentFailureJobs{
				hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout,
			}}
			if !tc.timeout {
				jobs.attempts.Store(1) // Delegate even the first real producer admission.
			}
			var changeErr error
			jobs.refresh = func() {
				switch tc.change {
				case "revoke":
					_, changeErr = h.f.pool.Exec(h.f.ctx, `UPDATE users SET policy=policy || '{"EnableVideoPlaybackTranscoding":false}'::jsonb WHERE id=$1`, h.accounts.viewer.userID)
				case "stop":
					expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
						"PlaySessionId": attempt.playID, "ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PositionTicks": 0,
					}, h.accounts.viewer.headers), http.StatusNoContent)
				}
			}
			runtime.mu.Lock()
			runtime.manager = jobs
			runtime.mu.Unlock()
			if tc.timeout {
				failure := h.request(t, http.MethodGet, attempt.playlist, nil, nil)
				expectHLSHTTPStatus(t, failure, http.StatusServiceUnavailable)
				requireHLSAccountingWaitHeader(t, failure, "1")
			}
			if tc.claim {
				expectHLSStartupClaim(t, h, attempt, http.StatusOK)
			}
			// The paced producer's initial output arrives before the existing
			// receipt expires. The claimed path must recheck after trying to grow it.
			request := httptest.NewRequestWithContext(h.f.ctx, http.MethodGet, attempt.playlist, nil)
			request.RemoteAddr = "127.0.0.1:12345"
			response := httptest.NewRecorder()
			h.f.handler.ServeHTTP(response, request)
			if changeErr != nil {
				t.Fatal("fixture could not commit revocation during the wait")
			}
			body := response.Body.String()
			if response.Code != tc.want || (jobs.refreshes.Load() != 0) != tc.wantRefresh {
				t.Fatalf("playlist status=%d refreshes=%d, want status=%d refresh=%v", response.Code, jobs.refreshes.Load(), tc.want, tc.wantRefresh)
			}
			if tc.want == http.StatusOK && (!strings.Contains(body, "#EXTINF:") || strings.Contains(body, "#EXT-X-ENDLIST")) {
				t.Fatal("response did not retain the current unfinished producer snapshot")
			}
			if tc.want != http.StatusOK && (strings.Contains(body, "#EXTM3U") || strings.Contains(body, hlsProducerQuery)) {
				t.Fatal("retired or revoked playback received a playlist")
			}
			assertHLSStartupJobs(t, h, attempt.playID, 1)
		})
	}
}

func paceStartupCoverageEncoder(t *testing.T, h *hlsHTTPFixture) *hlsRuntime {
	t.Helper()
	// Use a fully private cache and only change the spawned encoder's input
	// pace. Backend route, manager, source and auth remain the production path.
	// The fixture's output folds a 3 s GOP in roughly 1.5 s at 2x input pace.
	wrapper := filepath.Join(t.TempDir(), "ffmpeg-paced")
	encoder := audioHTTPShellQuote(h.ffmpeg)
	script := "#!/bin/sh\ncase \" $* \" in *\" -hls_segment_type \"*) exec " + encoder +
		" -readrate 2 \"$@\";; *) exec " + encoder + " \"$@\";; esac\n"
	if err := os.WriteFile(wrapper, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	old := h.f.app.hls
	if err := old.Close(h.f.ctx); err != nil {
		t.Fatal(err)
	}
	h.f.app.cfg.FFmpegPath = wrapper
	h.f.app.cfg.Transcoding.CacheDirectory = t.TempDir()
	runtime, err := newHLSRuntime(h.f.ctx, h.f.app)
	if err != nil {
		t.Fatal(err)
	}
	h.f.app.hls = runtime
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := runtime.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return runtime
}
