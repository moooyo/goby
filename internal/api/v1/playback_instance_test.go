package apiv1_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/playstate"
)

func TestPlaybackInstanceDeliveryAndTerminalOrdering(t *testing.T) {
	env := setupTestEnv(t)
	token, _, err := env.idSvc.Authenticate(t.Context(), "alice", "secret123", "Web", "dev-instance", "native", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body any, want int) []byte {
		t.Helper()
		rec := doJSON(t, env.mux, "POST", "/api/v1/playback/"+path, token, body)
		if rec.Code != want {
			t.Fatalf("%s: status %d, want %d: %s", path, rec.Code, want, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	create := func(op string) apiv1.PlaybackSessionResponse {
		t.Helper()
		var result apiv1.PlaybackSessionResponse
		raw := post("sessions", map[string]any{"item_id": 101, "asset_id": 501, "selection": "asset", "create_op_id": op, "client": map[string]any{"containers": []string{"mp4"}, "video_codecs": []string{"h264"}, "audio_codecs": []string{"aac"}}}, 200)
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		claims, err := env.mpSvc.AuthorizeRequest(httptest.NewRequest("GET", result.StreamURL, nil))
		if err != nil || claims.PlaybackID <= 0 || claims.SessionID != result.SessionID || playstate.FormatPlaybackID(claims.PlaybackID) != result.PlaybackID {
			t.Fatalf("incorrect ticket binding: %v", err)
		}
		return result
	}
	a, retry, b := create("first"), create("first"), create("second")
	if a.PlaybackID != retry.PlaybackID || a.PlaybackID == b.PlaybackID || a.SessionID != b.SessionID || len(env.psSvc.ActiveStreams(env.now)) != 2 {
		t.Fatal("create retries must share one reservation; sibling tabs must not")
	}
	event := map[string]any{"item_id": 101, "playback_id": a.PlaybackID, "asset_id": 501, "event_seq": 1, "intent_revision": a.IntentRevision, "plan_revision": a.PlanRevision, "position_ms": 2000, "presented": true}
	post("progress", event, 204)
	event["event_seq"] = 2
	event["duration_ms"] = 2000
	event["terminal_op_id"] = "terminal-first"
	event["reason"] = "normal"
	for range 2 {
		var state apiv1.PlaystateResponse
		if err := json.Unmarshal(post("stop", event, 200), &state); err != nil {
			t.Fatal(err)
		}
		if state.Watched || state.PlayCount != 0 || state.PositionMS != 2000 {
			t.Fatalf("client duration changed server outcome: %+v", state)
		}
	}
	delete(event, "duration_ms")
	delete(event, "reason")
	delete(event, "terminal_op_id")
	event["event_seq"] = 3
	post("progress", event, 409)
	streams := env.psSvc.ActiveStreams(env.now)
	if len(streams) != 1 || playstate.FormatPlaybackID(streams[0].PlaybackID) != b.PlaybackID || len(env.releasedSessions) != 1 || playstate.FormatPlaybackID(env.releasedSessions[0]) != a.PlaybackID {
		t.Fatal("stopping one instance must not affect a sibling or release twice")
	}
}
