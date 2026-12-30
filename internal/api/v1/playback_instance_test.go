package apiv1_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/moooyo/goby/internal/api/v1"
	"github.com/moooyo/goby/internal/core/catalog"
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

func TestCreatePlaybackSessionSkipsDuplicateSubtitleExtractWhenLiveURLPlanned(t *testing.T) {
	env := setupTestEnv(t)

	// Add an MKV movie (item 401, asset 601) with unextracted embedded ASS + SRT tracks,
	// and an MP4 movie (item 402, asset 602) with an unextracted embedded mov_text track.
	mkvSummary := catalog.ItemSummary{ID: 401, LibraryID: 1, Kind: catalog.KindMovie, Title: "Anime MKV", DurationMS: 1_440_000}
	mp4Summary := catalog.ItemSummary{ID: 402, LibraryID: 1, Kind: catalog.KindMovie, Title: "MovText MP4", DurationMS: 1_440_000}
	env.catRepo.shards[1] = append(env.catRepo.shards[1], mkvSummary, mp4Summary)
	env.catRepo.details[401] = &catalog.ItemDetail{
		ItemSummary: mkvSummary,
		Versions: []catalog.MediaVersion{{
			ID: 4010, ItemID: 401, Label: "1080p", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: 601, VersionID: 4010, LibraryID: 1, RelPath: "movies/anime.mkv",
				FileSize: 100 << 20, Container: "mkv", DurationMS: 1_440_000, MediaRevision: 1, Status: "active",
				Streams: []catalog.MediaStream{
					{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
					{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "jpn", IsDefault: true},
					{StreamIndex: 2, Kind: "subtitle", Codec: "ass", Language: "eng", IsDefault: true},
					{StreamIndex: 3, Kind: "subtitle", Codec: "subrip", Language: "zho"},
				},
			}},
		}},
	}
	env.catRepo.details[402] = &catalog.ItemDetail{
		ItemSummary: mp4Summary,
		Versions: []catalog.MediaVersion{{
			ID: 4020, ItemID: 402, Label: "1080p", IsDefault: true,
			Assets: []catalog.MediaAsset{{
				ID: 602, VersionID: 4020, LibraryID: 1, RelPath: "movies/movtext.mp4",
				FileSize: 100 << 20, Container: "mp4", DurationMS: 1_440_000, MediaRevision: 1, Status: "active",
				Streams: []catalog.MediaStream{
					{StreamIndex: 0, Kind: "video", Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8},
					{StreamIndex: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", IsDefault: true},
					{StreamIndex: 2, Kind: "subtitle", Codec: "mov_text", Language: "eng", IsDefault: true},
				},
			}},
		}},
	}
	env.catRepo.syncToPG(t)
	if err := env.catSvc.RefreshAll(t.Context()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	var enqueued map[int64][]int
	h := apiv1.NewHandler(apiv1.Config{
		NodeID:      "node-sub-dedup",
		Identity:    env.idSvc,
		Catalog:     env.catSvc,
		Playstate:   env.psSvc,
		MediaPlane:  env.mpSvc,
		Diagnostics: env.diagnostics,
		OnEmbeddedSubtitlesNeeded: func(_, _, assetID int64, _ string, _ int32, streamIndices []int) {
			if enqueued == nil {
				enqueued = make(map[int64][]int)
			}
			enqueued[assetID] = append([]int(nil), streamIndices...)
		},
		Now: func() time.Time { return env.now },
	})
	t.Cleanup(func() { _ = h.Close() })
	mux := http.NewServeMux()
	mux.Handle("/api/v1/", h.Routes())

	token, _, err := env.idSvc.Authenticate(t.Context(), "alice", "secret123", "Web", "dev-sub-dedup", "native", time.Hour)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}

	// 1. MKV with live subtitle URLs for embedded ASS+SRT (non-burn-in): must NOT enqueue duplicate KindSubtitleExtract!
	rec := doJSON(t, mux, "POST", "/api/v1/playback/sessions", token, map[string]any{
		"item_id":           401,
		"preferred_sub_idx": 2,
		"client": map[string]any{
			"containers":   []string{"mkv", "mp4", "cmaf"},
			"video_codecs": []string{"h264"},
			"audio_codecs": []string{"aac"},
			"client_ass":   true,
			"client_vtt":   true,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("MKV session status=%d body=%s", rec.Code, rec.Body.String())
	}
	var mkvResp apiv1.PlaybackSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &mkvResp); err != nil {
		t.Fatalf("unmarshal MKV session: %v", err)
	}
	if len(mkvResp.SubtitleTracks) != 2 || !strings.Contains(mkvResp.SubtitleTracks[0].URL, "/sub/2/sub.ass") {
		t.Fatalf("expected live /sub/2/sub.ass URL, got %+v", mkvResp.SubtitleTracks)
	}
	if got := enqueued[601]; len(got) != 0 {
		t.Fatalf("MKV with live subtitle URLs unexpectedly enqueued KindSubtitleExtract for streams %v", got)
	}

	// 2. MP4 with embedded mov_text (no live URL): MUST still enqueue KindSubtitleExtract for stream 2.
	rec = doJSON(t, mux, "POST", "/api/v1/playback/sessions", token, map[string]any{
		"item_id": 402,
		"client": map[string]any{
			"containers":   []string{"mp4", "cmaf"},
			"video_codecs": []string{"h264"},
			"audio_codecs": []string{"aac"},
			"client_vtt":   true,
		},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("MP4 session status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := enqueued[602]; !slices.Equal(got, []int{2}) {
		t.Fatalf("MP4 mov_text enqueued streams = %v, want [2]", got)
	}
}
