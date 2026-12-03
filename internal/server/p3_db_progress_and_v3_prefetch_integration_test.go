//go:build linux

package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/database"
	"github.com/moooyo/goby/internal/media"
)

func TestHTTPProgressTimeUpdateCoalescesUserDataAndFlushesOnThresholdOrStateChange(t *testing.T) {
	if database.DataMaxConns != 24 || database.PlaybackControlMaxConns != 8 || database.ApplicationMaxConns != 32 {
		t.Fatalf("unexpected database pool capacities: data=%d control=%d total=%d",
			database.DataMaxConns, database.PlaybackControlMaxConns, database.ApplicationMaxConns)
	}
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
		t.Fatalf("decode PlaybackInfo: %v %s", err, infoResp.Body.String())
	}

	postReport := func(path string, body map[string]any) {
		t.Helper()
		resp := f.f.request(t, http.MethodPost, path, body, headers)
		expectStatus(t, resp, http.StatusNoContent)
	}
	readPositions := func() (playPos, userDataPos int64, userDataUpdated time.Time) {
		t.Helper()
		if err := f.f.pool.QueryRow(f.f.ctx, "SELECT position_ticks FROM play_sessions WHERE id=$1", playbackInfo.PlaySessionID).Scan(&playPos); err != nil {
			t.Fatal(err)
		}
		if err := f.f.pool.QueryRow(f.f.ctx, "SELECT playback_position_ticks, updated_at FROM user_item_data WHERE user_id=$1 AND item_id=$2", f.viewerID, f.video.id).Scan(&userDataPos, &userDataUpdated); err != nil {
			t.Fatal(err)
		}
		return playPos, userDataPos, userDataUpdated
	}

	// Started writes initial user_item_data (play_count=1, position=0) and
	// records initial track selection hints (matching the bundled web player).
	postReport("/emby/Sessions/Playing", map[string]any{
		"PlaySessionId":       playbackInfo.PlaySessionID,
		"ItemId":              f.video.id,
		"PositionTicks":       0,
		"AudioStreamIndex":    1,
		"SubtitleStreamIndex": -1,
	})
	_, userPosAfterStart, updatedAfterStart := readPositions()
	if userPosAfterStart != 0 {
		t.Fatalf("user_item_data position after Started = %d, want 0", userPosAfterStart)
	}

	// Incremental TimeUpdate heartbeats under the 15s coalesce threshold with
	// unchanged AudioStreamIndex / SubtitleStreamIndex must update play_sessions
	// in real time while skipping user_item_data writes.
	for _, sec := range []int64{3, 6, 9} {
		postReport("/emby/Sessions/Playing/Progress", map[string]any{
			"PlaySessionId":       playbackInfo.PlaySessionID,
			"ItemId":              f.video.id,
			"EventName":           "TimeUpdate",
			"IsPaused":            false,
			"PositionTicks":       sec * media.TicksPerSecond,
			"AudioStreamIndex":    1,
			"SubtitleStreamIndex": -1,
		})
	}
	playPos, userPos, updatedAfterCoalesce := readPositions()
	if playPos != 9*media.TicksPerSecond {
		t.Fatalf("play_sessions position = %d, want 9s", playPos)
	}
	if userPos != 0 || !updatedAfterCoalesce.Equal(updatedAfterStart) {
		t.Fatalf("TimeUpdate under 15s with unchanged tracks was not coalesced: user_pos=%d updated=%v (after_start=%v)", userPos, updatedAfterCoalesce, updatedAfterStart)
	}

	// Changing a track index in TimeUpdate must immediately bypass coalescing.
	postReport("/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId":       playbackInfo.PlaySessionID,
		"ItemId":              f.video.id,
		"EventName":           "TimeUpdate",
		"IsPaused":            false,
		"PositionTicks":       10 * media.TicksPerSecond,
		"AudioStreamIndex":    1,
		"SubtitleStreamIndex": 2,
	})
	playPos, userPos, updatedAfterTrackChange := readPositions()
	if playPos != 10*media.TicksPerSecond || userPos != 10*media.TicksPerSecond || !updatedAfterTrackChange.After(updatedAfterStart) {
		t.Fatalf("TimeUpdate with changed subtitle track did not flush user_item_data: play=%d user=%d updated=%v", playPos, userPos, updatedAfterTrackChange)
	}

	// Crossing the 2% Resume threshold (12s on a 600s video) must immediately
	// flush user_item_data even though delta (3s from 10s) is below 15s.
	postReport("/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId":       playbackInfo.PlaySessionID,
		"ItemId":              f.video.id,
		"EventName":           "TimeUpdate",
		"IsPaused":            false,
		"PositionTicks":       13 * media.TicksPerSecond,
		"AudioStreamIndex":    1,
		"SubtitleStreamIndex": 2,
	})
	playPos, userPos, updatedAfterResume := readPositions()
	if playPos != 13*media.TicksPerSecond || userPos != 13*media.TicksPerSecond || !updatedAfterResume.After(updatedAfterTrackChange) {
		t.Fatalf("13s Resume-boundary TimeUpdate did not flush user_item_data: play=%d user=%d updated=%v", playPos, userPos, updatedAfterResume)
	}

	// Crossing the 15s delta threshold after 13s (at 29s) must flush again.
	postReport("/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"EventName":     "TimeUpdate",
		"IsPaused":      false,
		"PositionTicks": 29 * media.TicksPerSecond,
	})
	playPos, userPos, updatedAfterFlush := readPositions()
	if playPos != 29*media.TicksPerSecond || userPos != 29*media.TicksPerSecond || !updatedAfterFlush.After(updatedAfterResume) {
		t.Fatalf("29s TimeUpdate did not flush user_item_data: play=%d user=%d updated=%v", playPos, userPos, updatedAfterFlush)
	}

	// Pause must immediately flush even when position delta is only 2s.
	postReport("/emby/Sessions/Playing/Progress", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"EventName":     "Pause",
		"IsPaused":      true,
		"PositionTicks": 18 * media.TicksPerSecond,
	})
	_, userPos, _ = readPositions()
	if userPos != 18*media.TicksPerSecond {
		t.Fatalf("Pause did not flush user_item_data: user=%d want 18s", userPos)
	}

	// Stopped must immediately flush the final playback position.
	postReport("/emby/Sessions/Playing/Stopped", map[string]any{
		"PlaySessionId": playbackInfo.PlaySessionID,
		"ItemId":        f.video.id,
		"PositionTicks": 120 * media.TicksPerSecond,
	})
	_, userPos, _ = readPositions()
	if userPos != 120*media.TicksPerSecond {
		t.Fatalf("Stopped did not flush final user_item_data: user=%d want 120s", userPos)
	}
}

func TestHTTPGeneratedWindowSingleSlotLookaheadPrefetchHitsCacheOnNextSlot(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)

	// Open at start=0 (slot 0 pre-materialized) and transition to Playing.
	graph := hlsGeneratedWindowHTTPPrepare(t, h, 0)
	for variant, mainURL := range graph.mainURLs {
		resp := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, mainURL, nil, nil)
		expectHLSHTTPStatus(t, resp, http.StatusOK)
		graph.mediaURLs[variant] = hlsHTTPManifestChildren(resp.body)
	}
	started := map[string]any{"PlaySessionId": graph.playID, "ItemId": h.item.ID, "PositionTicks": 0}
	expectHLSHTTPStatus(t, hlsGeneratedWindowHTTPRequest(t, h, http.MethodPost, "/emby/Sessions/Playing", started, graph.owner.headers), http.StatusNoContent)

	// Fetch slot 0: first segment alone must NOT trigger speculative prefetch.
	slot0 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][0], nil, nil)
	expectHLSHTTPStatus(t, slot0, http.StatusOK)
	if triggered := h.f.app.hls.windowMetrics.prefetchTriggered.Load(); triggered != 0 {
		t.Fatalf("first non-sequential slot fetch triggered prefetch=%d, want 0", triggered)
	}

	// Fetch slot 1: confirms sequential progression (1 == 0+1) while Playing
	// and triggers a single background lookahead prefetch for slot 2.
	slot1 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][1], nil, nil)
	expectHLSHTTPStatus(t, slot1, http.StatusOK)

	hlsGeneratedWindowHTTPWait(t, h, 15*time.Second, func() bool {
		return h.f.app.hls.windowMetrics.prefetchCompleted.Load() >= 1
	}, "background lookahead prefetch for slot 2 did not complete")

	// Slot 2 must now serve directly from the shared cache with zero extra
	// foreground production!
	prodsBeforeSlot2 := h.f.app.hls.windowMetrics.slotProductions.Load()
	slot2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][2], nil, nil)
	expectHLSHTTPStatus(t, slot2, http.StatusOK)
	if !strings.HasPrefix(slot2.header.Get(hlsGeneratedWindowProducerHeader), "shared-") || len(slot2.body) == 0 {
		t.Fatalf("prefetched slot 2 did not hit shared cache: header=%q bytes=%d",
			slot2.header.Get(hlsGeneratedWindowProducerHeader), len(slot2.body))
	}
	if prodsAfterSlot2 := h.f.app.hls.windowMetrics.slotProductions.Load(); prodsAfterSlot2 != prodsBeforeSlot2 {
		t.Fatalf("prefetched slot 2 ran foreground production (%d -> %d)", prodsBeforeSlot2, prodsAfterSlot2)
	}
	t.Logf("P3 lookahead prefetch verified: triggered=%d completed=%d shared_hits=%d",
		h.f.app.hls.windowMetrics.prefetchTriggered.Load(),
		h.f.app.hls.windowMetrics.prefetchCompleted.Load(),
		h.f.app.hls.windowMetrics.sharedSlotHits.Load(),
	)
}
