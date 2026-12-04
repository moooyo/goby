//go:build linux

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/media"
)

func TestP9HTTPProgressTokenFastPathAndSecurityFallbacks(t *testing.T) {
	f := newStreamHTTPFixture(t)
	if _, err := f.f.pool.Exec(f.f.ctx, `UPDATE items SET media = jsonb_set(media, '{DurationTicks}', '6000000000'::jsonb) WHERE id = $1`, f.video.id); err != nil {
		t.Fatal(err)
	}
	headers := http.Header{"X-Emby-Token": {f.token}}

	infoResp := f.f.request(t, http.MethodPost, "/emby/Items/"+f.video.id+"/PlaybackInfo", map[string]any{}, headers)
	expectStatus(t, infoResp, http.StatusOK)
	var playbackInfo struct {
		PlaySessionID string `json:"PlaySessionId"`
	}
	if err := json.Unmarshal(infoResp.Body.Bytes(), &playbackInfo); err != nil || playbackInfo.PlaySessionID == "" {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	startResp := f.f.request(t, http.MethodPost, "/emby/Sessions/Playing", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"PositionTicks": 30 * media.TicksPerSecond,
	}, headers)
	expectStatus(t, startResp, http.StatusNoContent)

	// 1. Unauthenticated request with malformed JSON MUST still return 401 (never 400).
	req := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", strings.NewReader("{bad json"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", "invalid-token")
	rec := httptest.NewRecorder()
	f.f.handler.ServeHTTP(rec, req)
	expectStatus(t, rec, http.StatusUnauthorized)

	// 2. Mismatched SessionId MUST fall back and return 403 session_mismatch.
	mismatch := f.f.request(t, http.MethodPost, "/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"SessionId":     "not-my-session",
		"EventName":     "TimeUpdate",
		"PositionTicks": 32 * media.TicksPerSecond,
	}, headers)
	expectStatus(t, mismatch, http.StatusForbidden)

	// 3. Steady-state coalesced TimeUpdate succeeds via single-RTT fast path.
	okResp := f.f.request(t, http.MethodPost, "/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"EventName":     "TimeUpdate",
		"PositionTicks": 35 * media.TicksPerSecond,
	}, headers)
	expectStatus(t, okResp, http.StatusNoContent)

	// 4. >=15s flush TimeUpdate persists user_item_data via single-RTT fast path.
	flushResp := f.f.request(t, http.MethodPost, "/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"EventName":     "TimeUpdate",
		"PositionTicks": 55 * media.TicksPerSecond,
	}, headers)
	expectStatus(t, flushResp, http.StatusNoContent)
	var userPos int64
	if err := f.f.pool.QueryRow(f.f.ctx, `SELECT playback_position_ticks FROM user_item_data WHERE user_id=$1 AND item_id=$2`, f.viewerID, f.video.id).Scan(&userPos); err != nil {
		t.Fatal(err)
	}
	if userPos != 55*media.TicksPerSecond {
		t.Fatalf("user_item_data position = %d, want 55s", userPos)
	}
}
