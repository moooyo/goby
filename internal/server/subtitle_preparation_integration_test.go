//go:build linux

package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
)

func TestHTTPSubtitlePreparationTimingsCorrelateWholeAndSegmentedASS(t *testing.T) {
	h := newHLSHTTPFixture(t)
	directory := t.TempDir()
	text := filepath.Join(directory, "private-caption.srt")
	if err := os.WriteFile(text, []byte("1\n00:00:02,500 --> 00:00:04,000\nPrivate subtitle timing witness\n"), 0600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(filepath.Dir(h.path), "Private.Subtitle.Clock.mkv")
	hlsHTTPMediaCommand(t, h.ffmpeg, "-nostdin", "-v", "error", "-i", h.path, "-i", text,
		"-map", "0:v:0", "-map", "0:a:0", "-map", "1:0", "-c:v", "copy", "-c:a", "copy", "-c:s", "ass", source)
	(&streamHTTPFixture{f: h.f}).rescan(t, h.libraryID)
	items, err := h.f.app.library.QueryItems(h.f.ctx, library.Query{UserID: h.accounts.viewer.userID, ParentID: h.libraryID, Recursive: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	index := -1
	for _, item := range items.Items {
		if item.Path != source || item.Media == nil {
			continue
		}
		h.item = item
		for _, stream := range item.Media.Streams {
			if stream.CodecType == "subtitle" && stream.Codec == "ass" && !stream.IsExternal {
				index = stream.Index
			}
		}
	}
	if index < 0 {
		t.Fatal("the isolated catalog did not index the embedded ASS")
	}
	countHLSSubtitleExtractions(t, h, directory)
	fixture := hlsSubtitleExtractionHTTPFixture{h: h, directory: directory}
	store, logDirectory := nativeDiagnosticStore(t, h.f)
	var logs hlsSegmentFailureLog
	h.f.app.log = slog.New(diagnostics.NewHandler(store, slog.NewJSONHandler(&logs, nil)))
	block := filepath.Join(directory, "block")
	if err := os.WriteFile(block, nil, 0600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(block)

	type playbackGraph struct {
		play, master, caption string
	}
	prepare := func(whole bool, login clientSessionHTTPLogin) playbackGraph {
		t.Helper()
		features := []string{}
		if whole {
			features = []string{playback.MSEHLSExternalTextFeature}
		}
		result := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", map[string]any{
			"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false,
			"SubtitleStreamIndex": index, "StartTimeTicks": 3 * media.TicksPerSecond,
			"DeviceProfile": map[string]any{
				"DeclaredFeatures": features, "SupportedMediaTypes": "Video",
				"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": 3}},
				"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "Hls"}, {"Format": "vtt", "Method": "External"}},
			},
		}, login.headers)
		expectHLSHTTPStatus(t, result, http.StatusOK)
		var response struct {
			PlayID       string `json:"PlaySessionId"`
			ErrorCode    string
			MediaSources []struct {
				Master string                  `json:"TranscodingUrl"`
				Text   *hlsExternalTextViewDTO `json:"GobyMSEHLSExternalText"`
			}
		}
		if json.Unmarshal(result.body, &response) != nil || response.ErrorCode != "" || len(response.MediaSources) != 1 || response.PlayID == "" {
			t.Fatal("isolated playback negotiation did not succeed")
		}
		source := response.MediaSources[0]
		if source.Master == "" || (source.Text != nil) != whole {
			t.Fatal("negotiated source has the wrong subtitle delivery mode")
		}
		graph := playbackGraph{play: response.PlayID, master: source.Master}
		if whole {
			if source.Text.SelectedStreamIndex != index || len(source.Text.Tracks) != 1 || source.Text.Tracks[0].StreamIndex != index {
				t.Fatal("whole-track negotiation lost the indexed ASS")
			}
			graph.caption = "/emby" + source.Text.Tracks[0].DeliveryURL
		}
		return graph
	}
	completion := func(response hlsHTTPResponse) map[string]any {
		t.Helper()
		_, record := hlsSegmentFailureRecords(t, &logs, response.header.Get("X-Request-Id"))
		return record
	}
	mustOmit := func(record map[string]any, keys ...string) {
		t.Helper()
		for _, key := range keys {
			if _, present := record[key]; present {
				t.Fatalf("unreached or unrelated diagnostic field: %s (%v)", key, record)
			}
		}
	}
	phase := func(record map[string]any, key string) int64 {
		t.Helper()
		ms, valid := record[key].(float64)
		if !valid || ms < 0 || ms != float64(int64(ms)) {
			t.Fatalf("duration %s missing or invalid: %v", key, record)
		}
		return int64(ms)
	}

	whole := prepare(true, h.accounts.viewer)
	// Use another authorized device for the second graph, retaining the same
	// source/track cache key without using the same media delivery lease.
	legacy := prepare(false, h.accounts.second)
	if legacy.play == whole.play {
		t.Fatal("playback graphs did not get separate authority")
	}
	master := h.request(t, http.MethodGet, legacy.master, nil, nil)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	tracks := hlsSubtitleRenditionURLs(t, master.body)
	if len(tracks) != 1 {
		t.Fatal("legacy fixture did not publish its subtitle rendition")
	}
	response := h.request(t, http.MethodGet, tracks[0], nil, nil)
	expectHLSHTTPStatus(t, response, http.StatusOK)
	children := hlsHTTPManifestChildren(response.body)
	if len(children) < 2 || fixture.calls(t) != 0 {
		t.Fatal("building a subtitle playlist extracted ASS or lost its media window")
	}
	head := h.request(t, http.MethodHead, whole.caption, nil, nil)
	expectSubtitlePreparing(t, head)
	mustOmit(completion(head), "subtitle_attempt_id", "subtitle_cache_ms")
	if fixture.calls(t) != 0 {
		t.Fatal("cold HEAD started an extraction")
	}
	first := h.request(t, http.MethodGet, whole.caption, nil, nil)
	expectSubtitlePreparing(t, first)
	ready := fixture.running(t)
	joined := h.request(t, http.MethodGet, children[0], nil, asyncHLSSubtitleHeaders())
	expectSubtitlePreparing(t, joined)
	cold, poll := completion(first), completion(joined)
	id := first.header.Get("X-Request-Id")
	if id == joined.header.Get("X-Request-Id") || cold["subtitle_attempt_id"] != id || cold["subtitle_lookup"] != "queued" ||
		poll["subtitle_attempt_id"] != id || poll["subtitle_lookup"] != "joined" || cold["subtitle_read"] != "preparing" || poll["subtitle_read"] != "preparing" {
		t.Fatalf("cold requests did not share the same actual extraction: %v %v", cold, poll)
	}
	phase(cold, "subtitle_precheck_ms")
	phase(poll, "subtitle_window_ms")
	phase(cold, "subtitle_cache_ms")
	phase(poll, "subtitle_cache_ms")
	mustOmit(cold, "subtitle_ready_before_ms", "subtitle_ready_after_ms", "subtitle_render_ms", "ffmpeg_wall_ms")

	parent := h.request(t, http.MethodGet, whole.master, nil, nil)
	expectHLSHTTPStatus(t, parent, http.StatusOK)
	video := hlsHTTPManifestChildren(parent.body)
	if len(video) != 1 || bytes.Contains(parent.body, []byte("SUBTITLES")) {
		t.Fatal("whole-track master did not remain A/V-only")
	}
	playlist := h.request(t, http.MethodGet, video[0], nil, nil)
	expectHLSHTTPStatus(t, playlist, http.StatusOK)
	segments := hlsHTTPManifestChildren(playlist.body)
	if len(segments) == 0 {
		t.Fatal("no video delivery while the extraction was held")
	}
	segment := h.request(t, http.MethodGet, segments[0], nil, nil)
	expectHLSHTTPStatus(t, segment, http.StatusOK)
	mustOmit(completion(segment), "subtitle_attempt_id", "subtitle_lookup", "subtitle_window_ms")
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	waitSubtitleCache(t, ready)
	full := readReadySubtitle(t, h, whole.caption, nil)
	finished := completion(full)
	if !bytes.HasPrefix(full.body, []byte("WEBVTT")) || !bytes.Contains(full.body, []byte("Private subtitle timing witness")) || bytes.Contains(full.body, []byte("X-TIMESTAMP-MAP")) ||
		finished["subtitle_attempt_id"] != id || finished["subtitle_read"] != "ready" || finished["subtitle_lookup"] != "hit" || finished["status"] != float64(http.StatusOK) {
		t.Fatalf("whole source-clock delivery or correlation changed: %v", finished)
	}
	for _, key := range []string{"subtitle_ready_before_ms", "subtitle_source_ms", "subtitle_cache_ms", "subtitle_parse_ms", "subtitle_render_ms", "subtitle_revalidate_ms"} {
		phase(finished, key)
	}
	mustOmit(finished, "subtitle_ready_after_ms", "ffmpeg_wall_ms")
	if vtt := readReadySubtitle(t, h, children[1], asyncHLSSubtitleHeaders()); completion(vtt)["subtitle_attempt_id"] != id || !bytes.Contains(vtt.body, []byte("X-TIMESTAMP-MAP")) {
		t.Fatal("segmented WebVTT did not reuse the prepared ASS or preserve its transport map")
	}
	conditional := http.Header{"If-None-Match": {full.header.Get("ETag")}}
	cached := h.request(t, http.MethodGet, whole.caption, nil, conditional)
	expectHLSHTTPStatus(t, cached, http.StatusNotModified)
	if completion(cached)["subtitle_attempt_id"] != id || len(cached.body) != 0 {
		t.Fatal("conditional request lost cache correlation or retransmitted text")
	}
	partial := h.request(t, http.MethodGet, whole.caption, nil, http.Header{"Range": {"bytes=0-5"}})
	expectHLSHTTPStatus(t, partial, http.StatusPartialContent)
	if completion(partial)["subtitle_attempt_id"] != id || string(partial.body) != "WEBVTT" || fixture.calls(t) != 1 {
		t.Fatal("range handling or shared extraction count changed")
	}
	h.policy(t, false)
	denied := h.request(t, http.MethodGet, whole.caption, nil, conditional)
	expectHLSHTTPStatus(t, denied, http.StatusForbidden)
	mustOmit(completion(denied), "subtitle_attempt_id", "subtitle_read", "subtitle_ready_before_ms")
	h.policy(t, true)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
		"ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PlaySessionId": whole.play,
	}, h.accounts.viewer.headers), http.StatusNoContent)
	stopped := h.request(t, http.MethodGet, whole.caption, nil, conditional)
	expectHLSHTTPStatus(t, stopped, http.StatusNotFound)
	mustOmit(completion(stopped), "subtitle_attempt_id", "subtitle_read", "subtitle_ready_before_ms")

	// Join the cache before inspecting the diagnostic store so every accepted
	// settlement precedes Close's writer drain, even if a waiter finished first.
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(logDirectory, "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no retained diagnostic JSONL: %v", err)
	}
	privateInputs := []string{source, directory, "api_key", "Private subtitle timing witness", h.accounts.viewer.headers.Get("X-Emby-Token"), h.accounts.second.headers.Get("X-Emby-Token")}
	omitPrivate := func(text string) {
		t.Helper()
		for _, private := range privateInputs {
			if strings.Contains(text, private) {
				t.Fatal("diagnostics contain a private input")
			}
		}
	}
	omitPrivate(logs.String())
	var settlement map[string]any
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		omitPrivate(string(data))
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatal(err)
			}
			if record["event"] == "subtitle.preparation.settled" {
				if settlement != nil {
					t.Fatal("polls, hits or retirement emitted duplicate preparation records")
				}
				settlement = record
			}
		}
	}
	if settlement["request_id"] != id || settlement["subtitle_outcome"] != "ready" {
		t.Fatalf("missing or uncorrelated settled preparation: %v", settlement)
	}
	total := phase(settlement, "duration_ms")
	for _, key := range []string{"queue_ms", "source_ms", "read_setup_ms", "read_admission_ms", "subtitle_slot_ms", "process_admission_ms",
		"descriptor_stat_ms", "ffmpeg_wall_ms", "read_cleanup_ms", "validate_ms", "revalidate_ms", "publish_ms"} {
		if phase(settlement, key) > total {
			t.Fatalf("preparation phase exceeded its whole attempt: %v", settlement)
		}
	}
	if phase(settlement, "ffmpeg_wall_ms") < phase(poll, "subtitle_cache_ms") {
		t.Fatal("the process wall timer did not include the blocked extraction")
	}
	t.Logf("ASS preparation: total=%dms queue=%dms source=%dms read_setup=%dms read_admission=%dms subtitle_slot=%dms process_admission=%dms stat=%dms ffmpeg_wall=%dms cleanup=%dms validate=%dms revalidate=%dms publish=%dms",
		total, phase(settlement, "queue_ms"), phase(settlement, "source_ms"), phase(settlement, "read_setup_ms"), phase(settlement, "read_admission_ms"),
		phase(settlement, "subtitle_slot_ms"), phase(settlement, "process_admission_ms"), phase(settlement, "descriptor_stat_ms"), phase(settlement, "ffmpeg_wall_ms"),
		phase(settlement, "read_cleanup_ms"), phase(settlement, "validate_ms"), phase(settlement, "revalidate_ms"), phase(settlement, "publish_ms"))
	t.Logf("ASS requests: cold_wait=%dms joined_wait=%dms warm_ready_before=%dms warm_source=%dms warm_cache=%dms warm_parse=%dms warm_render=%dms warm_revalidate=%dms shared_extractions=%d",
		phase(cold, "subtitle_cache_ms"), phase(poll, "subtitle_cache_ms"), phase(finished, "subtitle_ready_before_ms"), phase(finished, "subtitle_source_ms"),
		phase(finished, "subtitle_cache_ms"), phase(finished, "subtitle_parse_ms"), phase(finished, "subtitle_render_ms"), phase(finished, "subtitle_revalidate_ms"), fixture.calls(t))
}
