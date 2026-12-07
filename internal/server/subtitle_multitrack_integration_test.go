//go:build linux

package server

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/subtitlecache"
)

func TestHTTPMultiTrackSinglePassExtractionAndRestartDiskHit(t *testing.T) {
	h := newHLSHTTPFixture(t)
	directory := t.TempDir()

	// Enable durable subtitle disk cache on the fixture server.
	diskDir := filepath.Join(directory, "subtitle-disk-cache")
	disk, err := subtitlecache.OpenDiskCache(diskDir, 32<<20, 64)
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatalf("close initial subtitle cache: %v", err)
	}
	h.f.app.subtitleExtractions = subtitlecache.NewExtractionCache(h.f.app.observeSubtitlePreparation, disk)

	// Build one synthetic MKV with 3 embedded text tracks (2 ASS + 1 SRT).
	s1 := filepath.Join(directory, "track-zh.srt")
	s2 := filepath.Join(directory, "track-ja.srt")
	s3 := filepath.Join(directory, "track-en.srt")
	if err := os.WriteFile(s1, []byte("1\n00:00:01,000 --> 00:00:03,000\nChinese cue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte("1\n00:00:01,500 --> 00:00:03,500\nJapanese cue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s3, []byte("1\n00:00:02,000 --> 00:00:04,000\nEnglish cue\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(filepath.Dir(h.path), "MultiTrack.DiskCache.mkv")
	hlsHTTPMediaCommand(t, h.ffmpeg, "-nostdin", "-v", "error",
		"-i", h.path, "-i", s1, "-i", s2, "-i", s3,
		"-map", "0:v:0", "-map", "0:a:0", "-map", "1:0", "-map", "2:0", "-map", "3:0",
		"-c:v", "copy", "-c:a", "copy",
		"-c:s:0", "ass", "-c:s:1", "ass", "-c:s:2", "srt",
		source)
	(&streamHTTPFixture{f: h.f}).rescan(t, h.libraryID)

	items, err := h.f.app.library.QueryItems(h.f.ctx, library.Query{UserID: h.accounts.viewer.userID, ParentID: h.libraryID, Recursive: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var assIndices []int
	srtIndex := -1
	for _, item := range items.Items {
		if item.Path != source || item.Media == nil {
			continue
		}
		h.item = item
		for _, stream := range item.Media.Streams {
			if stream.CodecType != "subtitle" || stream.IsExternal {
				continue
			}
			switch stream.Codec {
			case "ass":
				assIndices = append(assIndices, stream.Index)
			case "subrip", "srt":
				srtIndex = stream.Index
			}
		}
	}
	if len(assIndices) != 2 || srtIndex < 0 {
		t.Fatalf("expected 2 ASS + 1 SRT embedded tracks, got ass=%v srt=%d", assIndices, srtIndex)
	}

	countHLSSubtitleExtractions(t, h, directory)
	fixture := hlsSubtitleExtractionHTTPFixture{h: h, directory: directory}
	store, logDirectory := nativeDiagnosticStore(t, h.f)
	var logs hlsSegmentFailureLog
	h.f.app.log = slog.New(diagnostics.NewHandler(store, slog.NewJSONHandler(&logs, nil)))

	// Negotiate Chrome MSE external-text HLS with track A (first ASS).
	pbRes := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false,
		"SubtitleStreamIndex": assIndices[0], "StartTimeTicks": 0,
		"DeviceProfile": map[string]any{
			"DeclaredFeatures":    []string{playback.MSEHLSExternalTextFeature},
			"SupportedMediaTypes": "Video",
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": 3}},
			"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "External"}},
		},
	}, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, pbRes, http.StatusOK)

	var pb struct {
		MediaSources []struct {
			GobyMSEHLSExternalText struct {
				Tracks []struct {
					StreamIndex int    `json:"StreamIndex"`
					DeliveryURL string `json:"DeliveryUrl"`
				} `json:"Tracks"`
			} `json:"GobyMSEHLSExternalText"`
		} `json:"MediaSources"`
	}
	if err := json.Unmarshal(pbRes.body, &pb); err != nil {
		t.Fatalf("decode PlaybackInfo: %v", err)
	}
	trackURL := make(map[int]string)
	for _, tr := range pb.MediaSources[0].GobyMSEHLSExternalText.Tracks {
		trackURL[tr.StreamIndex] = "/emby" + tr.DeliveryURL
	}
	if trackURL[assIndices[0]] == "" || trackURL[assIndices[1]] == "" || trackURL[srtIndex] == "" {
		t.Fatalf("missing external track URLs: %+v", trackURL)
	}

	// 1. Cold GET track A (ASS #0) triggers ONE single-pass multi-track FFmpeg extraction.
	resA := h.request(t, http.MethodGet, trackURL[assIndices[0]], nil, nil)
	for i := 0; i < 30 && resA.status == http.StatusServiceUnavailable; i++ {
		resA = h.request(t, http.MethodGet, trackURL[assIndices[0]], nil, nil)
	}
	expectHLSHTTPStatus(t, resA, http.StatusOK)
	if !strings.Contains(string(resA.body), "Chinese cue") {
		t.Fatalf("expected track A cue, got: %s", string(resA.body))
	}
	if got := fixture.calls(t); got != 1 {
		t.Fatalf("expected exactly 1 FFmpeg extraction after track A, got %d", got)
	}

	// 2. Immediate switches to sibling track B (ASS #1) and track C (SRT -> VTT)
	// hit memory without any new FFmpeg call!
	resB := h.request(t, http.MethodGet, trackURL[assIndices[1]], nil, nil)
	expectHLSHTTPStatus(t, resB, http.StatusOK)
	if !strings.Contains(string(resB.body), "Japanese cue") {
		t.Fatalf("expected track B cue, got: %s", string(resB.body))
	}
	resC := h.request(t, http.MethodGet, trackURL[srtIndex], nil, nil)
	expectHLSHTTPStatus(t, resC, http.StatusOK)
	if !strings.Contains(string(resC.body), "English cue") {
		t.Fatalf("expected track C cue, got: %s", string(resC.body))
	}
	if got := fixture.calls(t); got != 1 {
		t.Fatalf("expected still 1 FFmpeg extraction after sibling switches, got %d", got)
	}

	// 3. Simulate server restart: close in-memory+disk cache and open a brand-new
	// ExtractionCache backed by the exact same disk directory!
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatalf("close cache before simulated restart: %v", err)
	}
	reopenedDisk, err := subtitlecache.OpenDiskCache(diskDir, 32<<20, 64)
	if err != nil {
		t.Fatalf("reopen disk cache: %v", err)
	}
	h.f.app.subtitleExtractions = subtitlecache.NewExtractionCache(h.f.app.observeSubtitlePreparation, reopenedDisk)

	// Request track B again after restart -> must hit durable disk cache with 0 new FFmpeg calls!
	resBAfterRestart := h.request(t, http.MethodGet, trackURL[assIndices[1]], nil, nil)
	expectHLSHTTPStatus(t, resBAfterRestart, http.StatusOK)
	if !strings.Contains(string(resBAfterRestart.body), "Japanese cue") {
		t.Fatalf("expected track B cue after restart, got: %s", string(resBAfterRestart.body))
	}
	if got := fixture.calls(t); got != 1 {
		t.Fatalf("expected 0 new FFmpeg extractions on disk_hit after restart, got total %d", got)
	}
	diskHitReqID := resBAfterRestart.header.Get("X-Request-Id")

	// 4. Unauthorized caller (no valid token) is rejected before reading cache!
	badURL := strings.Split(trackURL[assIndices[1]], "?")[0]
	unauth := h.request(t, http.MethodGet, badURL, nil, nil)
	if unauth.status != http.StatusUnauthorized && unauth.status != http.StatusForbidden {
		t.Fatalf("expected unauthorized rejection, got %d", unauth.status)
	}

	// 5. Verify on-disk bundle contains no secrets/paths.
	bundles, err := filepath.Glob(filepath.Join(diskDir, "*"+subtitlecache.BundleSuffix))
	if err != nil || len(bundles) != 1 {
		t.Fatalf("expected 1 durable bundle on disk, got %d err=%v", len(bundles), err)
	}
	bundleBytes, err := os.ReadFile(bundles[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{source, directory, "api_key", h.accounts.viewer.headers.Get("X-Emby-Token")} {
		if secret != "" && strings.Contains(string(bundleBytes), secret) {
			t.Fatalf("durable subtitle bundle contains private input")
		}
	}

	// 6. Flush diagnostics and verify settled subtitle_tracks=3 and post-restart subtitle_lookup=disk_hit.
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close diagnostics store: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(logDirectory, "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no retained diagnostic JSONL: %v", err)
	}
	foundSettled := false
	foundDiskHit := false
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{source, directory, "api_key", "Chinese cue", "Japanese cue", "English cue", h.accounts.viewer.headers.Get("X-Emby-Token")} {
			if secret != "" && strings.Contains(string(data), secret) {
				t.Fatalf("diagnostics leaked private input")
			}
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			if rec["event"] == "subtitle.preparation.settled" {
				foundSettled = true
				if got, ok := rec["subtitle_tracks"].(float64); !ok || int(got) != 3 {
					t.Fatalf("expected subtitle_tracks=3 in settlement, got %+v", rec)
				}
			}
			if rec["event"] == "request.completed" && rec["request_id"] == diskHitReqID {
				foundDiskHit = true
				if rec["subtitle_lookup"] != "disk_hit" || rec["subtitle_read"] != "ready" {
					t.Fatalf("expected disk_hit/ready for post-restart request, got %+v", rec)
				}
			}
		}
	}
	if !foundSettled {
		t.Fatalf("missing subtitle.preparation.settled record")
	}
	if !foundDiskHit {
		t.Fatalf("missing request.completed record for diskHitReqID=%s", diskHitReqID)
	}
}
