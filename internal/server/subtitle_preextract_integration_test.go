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
	"time"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/subtitlecache"
)

func TestHTTPIdleSubtitlePreextractionServesFirstPlaybackFromDiskAndYields(t *testing.T) {
	h := newHLSHTTPFixture(t)
	directory := t.TempDir()

	diskDir := filepath.Join(directory, "subtitle-preextract-cache")
	disk, err := subtitlecache.OpenDiskCache(diskDir, 32<<20, 64)
	if err != nil {
		t.Fatalf("OpenDiskCache: %v", err)
	}
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatalf("close initial subtitle cache: %v", err)
	}
	h.f.app.subtitleExtractions = subtitlecache.NewExtractionCache(h.f.app.observeSubtitlePreparation, disk)

	// Build a 3-track synthetic MKV (2 ASS + 1 SRT) and scan it.
	s1 := filepath.Join(directory, "p-zh.srt")
	s2 := filepath.Join(directory, "p-ja.srt")
	s3 := filepath.Join(directory, "p-en.srt")
	if err := os.WriteFile(s1, []byte("1\n00:00:01,000 --> 00:00:03,000\nPreextracted ZH\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte("1\n00:00:01,500 --> 00:00:03,500\nPreextracted JA\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s3, []byte("1\n00:00:02,000 --> 00:00:04,000\nPreextracted EN\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(filepath.Dir(h.path), "IdlePreextract.MultiTrack.mkv")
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
		t.Fatalf("expected 2 ASS + 1 SRT, got ass=%v srt=%d", assIndices, srtIndex)
	}

	countHLSSubtitleExtractions(t, h, directory)
	fixture := hlsSubtitleExtractionHTTPFixture{h: h, directory: directory}
	store, logDirectory := nativeDiagnosticStore(t, h.f)
	var logs hlsSegmentFailureLog
	h.f.app.log = slog.New(diagnostics.NewHandler(store, slog.NewJSONHandler(&logs, nil)))

	// Phase A: Yield test — block FFmpeg, start pre-extractor, verify immediate
	// yield on foreground activity without poisoning failure backoff!
	block := filepath.Join(directory, "block")
	if err := os.WriteFile(block, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	pre := newSubtitlePreextractorWithOptions(h.f.app, subtitlePreextractorOptions{
		idleCooldown:     40 * time.Millisecond,
		sweepInterval:    10 * time.Second,
		pollInterval:     50 * time.Millisecond,
		failureBackoff:   time.Hour,
		highWaterPercent: 85,
		batchLimit:       32,
	})
	h.f.app.subtitlePreextractor = pre
	h.f.app.subtitleExtractions.SetOnForegroundQueue(h.f.app.notifySubtitlePreextractorForeground)

	// Wait for the blocked pre-extractor FFmpeg process to launch.
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if fixture.calls(t) >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if fixture.calls(t) < 1 {
		t.Fatalf("pre-extractor did not launch blocked FFmpeg in time")
	}

	// Simulate foreground playback starting: pre-extractor must yield immediately!
	pre.NotifyForegroundActivity()
	yieldDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(yieldDeadline) {
		pre.mu.Lock()
		active := pre.activeItem != ""
		pre.mu.Unlock()
		if !active {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	pre.mu.Lock()
	stillActive := pre.activeItem != ""
	failedCount := len(pre.failed)
	pre.mu.Unlock()
	if stillActive {
		t.Fatalf("pre-extractor did not yield promptly on foreground notification")
	}
	if failedCount != 0 {
		t.Fatalf("yielded item must not enter failure backoff, got failed=%d", failedCount)
	}

	// Phase B: Remove block, wait for short cooldown, let pre-extractor populate disk cache!
	if err := os.Remove(block); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	pre.TriggerSweep()

	readyDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(readyDeadline) {
		entries, _ := disk.Stats()
		if entries >= 1 {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	if entries, total := disk.Stats(); entries != 1 || total <= 0 {
		t.Fatalf("expected 1 pre-extracted bundle on disk, got entries=%d total=%d", entries, total)
	}
	callsAfterPreextract := fixture.calls(t)

	// Phase C: First-ever live Chrome MSE playback hits disk_hit immediately with 0 new FFmpeg calls!
	pbRes := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "AllowVideoStreamCopy": false,
		"SubtitleStreamIndex": assIndices[1], "StartTimeTicks": 0,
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

	firstLive := h.request(t, http.MethodGet, trackURL[assIndices[1]], nil, nil)
	expectHLSHTTPStatus(t, firstLive, http.StatusOK)
	if !strings.Contains(string(firstLive.body), "Preextracted JA") {
		t.Fatalf("expected preextracted JA cue, got: %s", string(firstLive.body))
	}
	firstLiveID := firstLive.header.Get("X-Request-Id")

	secondLive := h.request(t, http.MethodGet, trackURL[srtIndex], nil, nil)
	expectHLSHTTPStatus(t, secondLive, http.StatusOK)
	if !strings.Contains(string(secondLive.body), "Preextracted EN") {
		t.Fatalf("expected preextracted EN cue, got: %s", string(secondLive.body))
	}
	if fixture.calls(t) != callsAfterPreextract {
		t.Fatalf("expected 0 foreground FFmpeg calls on pre-extracted tracks, before=%d after=%d", callsAfterPreextract, fixture.calls(t))
	}

	// Phase D: Source retirement removes the pre-extracted bundle from disk.
	if err := h.f.app.retireReplacedMediaSource(h.f.ctx, h.item.ID, media.SourceID(h.item.ID)); err != nil {
		t.Fatalf("retireReplacedMediaSource: %v", err)
	}
	if entries, _ := disk.Stats(); entries != 0 {
		t.Fatalf("expected disk bundle purged on source retirement, got entries=%d", entries)
	}

	// Shut down cleanly and verify diagnostics recorded yielded, ready (tracks=3), and disk_hit!
	if err := pre.close(h.f.ctx); err != nil {
		t.Fatalf("pre.close: %v", err)
	}
	if err := h.f.app.subtitleExtractions.Close(h.f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	files, err := filepath.Glob(filepath.Join(logDirectory, "*.jsonl"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no diagnostic JSONL: %v", err)
	}
	var sawYielded, sawReady3, sawDiskHit bool
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			if rec["event"] == "subtitle.preparation.settled" {
				if rec["subtitle_outcome"] == "yielded" {
					sawYielded = true
				}
				if rec["subtitle_outcome"] == "ready" {
					if n, ok := rec["subtitle_tracks"].(float64); ok && int(n) == 3 {
						sawReady3 = true
					}
				}
			}
			if rec["event"] == "request.completed" && rec["request_id"] == firstLiveID {
				if rec["subtitle_lookup"] == "disk_hit" && rec["subtitle_read"] == "ready" {
					sawDiskHit = true
				}
			}
		}
	}
	if !sawYielded {
		t.Fatalf("expected subtitle_outcome=yielded diagnostic record")
	}
	if !sawReady3 {
		t.Fatalf("expected subtitle_outcome=ready with subtitle_tracks=3 diagnostic record")
	}
	if !sawDiskHit {
		t.Fatalf("expected first-ever live GET to report subtitle_lookup=disk_hit")
	}
}

func TestSubtitleDiskCacheHighWaterMarkStopsPreextraction(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hw-cache")
	// Max 2 entries -> 85% high water = 1 entry (2*85/100 = 1).
	disk, err := subtitlecache.OpenDiskCache(dir, 16<<20, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	if disk.HighWaterReached(85) {
		t.Fatalf("empty cache must not reach high water")
	}
	k1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := disk.Put(k1, "i1", "s1", []subtitlecache.Track{{Index: 1, Codec: "ass", Format: "ass", Data: []byte("hello")}}); err != nil {
		t.Fatal(err)
	}
	if !disk.HighWaterReached(85) {
		t.Fatalf("expected high water reached at 1/2 entries (85%% floor)")
	}
}
