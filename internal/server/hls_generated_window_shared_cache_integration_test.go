//go:build linux

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

func TestHTTPGeneratedWindowCrossUserReuseAfterStopAndACLIsolation(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)

	// User 1 opens at start=90s (slot 15) and also materializes tail slot 16.
	graph1 := hlsGeneratedWindowHTTPPrepare(t, h, 90*media.TicksPerSecond)
	hlsGeneratedWindowHTTPLoad(t, h, &graph1)
	_, _, user1Slot15 := hlsGeneratedWindowHTTPExact(t, h, graph1, 0, 15)
	_, _, user1Slot16 := hlsGeneratedWindowHTTPExact(t, h, graph1, 0, 16)

	prodsAfterUser1 := h.f.app.hls.windowMetrics.slotProductions.Load()
	if prodsAfterUser1 != 2 {
		t.Fatalf("user 1 slot productions = %d, want 2 (slots 15 and 16)", prodsAfterUser1)
	}
	if h.f.app.hls.windowSharedCache.cachedBytes() <= 0 {
		t.Fatal("user 1 completed slots were not published into shared cache")
	}

	// User 1 stops playback, retiring all of User 1's per-scope transcode jobs.
	stop1 := "/emby/Videos/ActiveEncodings?" + url.Values{"PlaySessionId": {graph1.playID}, "DeviceId": {graph1.owner.deviceID}}.Encode()
	expectHLSHTTPStatus(t, hlsGeneratedWindowHTTPRequest(t, h, http.MethodDelete, stop1, nil, graph1.owner.headers), http.StatusNoContent)

	// User 2 opens the SAME movie at start=90s and requests slots 15 and 16.
	// Both must hit the cross-user shared cache with zero new FFmpeg productions
	// and zero per-user transcode jobs!
	origViewer := h.accounts.viewer
	h.accounts.viewer = h.accounts.second
	defer func() { h.accounts.viewer = origViewer }()

	graph2 := hlsGeneratedWindowHTTPPrepare(t, h, 90*media.TicksPerSecond)
	for variant, mainURL := range graph2.mainURLs {
		resp := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, mainURL, nil, nil)
		expectHLSHTTPStatus(t, resp, http.StatusOK)
		graph2.mediaURLs[variant] = hlsHTTPManifestChildren(resp.body)
	}
	id2Slot15, _, user2Slot15 := hlsGeneratedWindowHTTPExact(t, h, graph2, 0, 15)
	id2Slot16, _, user2Slot16 := hlsGeneratedWindowHTTPExact(t, h, graph2, 0, 16)

	if !strings.HasPrefix(id2Slot15, "shared-") || !strings.HasPrefix(id2Slot16, "shared-") {
		t.Fatalf("user 2 did not serve from shared cache: slot15=%q slot16=%q", id2Slot15, id2Slot16)
	}
	if !bytes.Equal(user2Slot15.body, user1Slot15.body) || !bytes.Equal(user2Slot16.body, user1Slot16.body) {
		t.Fatal("user 2 shared-cache bytes differed from user 1 output")
	}
	if prodsAfterUser2 := h.f.app.hls.windowMetrics.slotProductions.Load(); prodsAfterUser2 != prodsAfterUser1 {
		t.Fatalf("user 2 triggered %d duplicate FFmpeg productions (want 0)", prodsAfterUser2-prodsAfterUser1)
	}
	if jobs2 := hlsGeneratedWindowHTTPJobIDs(t, h, graph2); len(jobs2) != 0 {
		t.Fatalf("user 2 created %d per-user transcode jobs despite full shared cache hit", len(jobs2))
	}
	if sharedHits := h.f.app.hls.windowMetrics.sharedSlotHits.Load(); sharedHits < 2 {
		t.Fatalf("sharedSlotHits = %d, want >= 2", sharedHits)
	}

	// Revoking User 2's playback permission must immediately deny access even
	// though the shared slot remains cached.
	h.policy(t, false)
	denied := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph2.mediaURLs[0][15], nil, nil)
	expectHLSHTTPStatus(t, denied, http.StatusForbidden)
	h.policy(t, true)

	// Mutating the source file on disk and rescanning must invalidate shared
	// slots so stale bytes are never reused.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(h.path, future, future); err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: h.f}).rescan(t, h.libraryID)
	graph3 := hlsGeneratedWindowHTTPPrepare(t, h, 90*media.TicksPerSecond)
	hlsGeneratedWindowHTTPLoad(t, h, &graph3)
	_, _, user3Slot15 := hlsGeneratedWindowHTTPExact(t, h, graph3, 0, 15)
	if len(user3Slot15.body) == 0 {
		t.Fatal("post-rescan slot 15 returned empty bytes")
	}
	if prodsAfterRescan := h.f.app.hls.windowMetrics.slotProductions.Load(); prodsAfterRescan != prodsAfterUser1+1 {
		t.Fatalf("mutated source reused stale shared slot: productions=%d want %d", prodsAfterRescan, prodsAfterUser1+1)
	}
}

func TestHTTPGeneratedWindowCrossUserFMP4ReuseAndInflightCoalescing(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)

	// User 1 prepares fMP4 at start=90s (slot 15), fetches MAP + media, then stops.
	graph1 := hlsGeneratedWindowFMP4HTTPPrepare(t, h, 90*media.TicksPerSecond)
	hlsGeneratedWindowFMP4HTTPLoad(t, h, &graph1)
	init1 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph1.initializationURLs[15], nil, nil)
	expectHLSHTTPStatus(t, init1, http.StatusOK)
	media1 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph1.mediaURLs[0][15], nil, nil)
	expectHLSHTTPStatus(t, media1, http.StatusOK)

	// User 2 opens fMP4 at start=90s -> reuses slot 15 MAP + media with 0 new productions
	// and 0 per-user transcode jobs!
	origViewer := h.accounts.viewer
	h.accounts.viewer = h.accounts.second
	graph2 := hlsGeneratedWindowFMP4HTTPPrepare(t, h, 90*media.TicksPerSecond)
	h.accounts.viewer = origViewer

	manifest2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph2.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest2, http.StatusOK)
	if jobs2 := hlsGeneratedWindowHTTPJobIDs(t, h, graph2.hlsGeneratedWindowHTTPGraph); len(jobs2) != 0 {
		t.Fatalf("user 2 fMP4 shared hit created %d per-user transcode jobs, want 0", len(jobs2))
	}
	var mapURLs2 []string
	for _, line := range strings.Split(string(manifest2.body), "\n") {
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") {
			mapURLs2 = append(mapURLs2, strings.TrimSuffix(strings.TrimPrefix(line, "#EXT-X-MAP:URI=\""), "\""))
		}
	}
	mediaURLs2 := hlsHTTPManifestChildren(manifest2.body)
	if len(mapURLs2) != 17 || len(mediaURLs2) != 17 {
		t.Fatalf("user 2 fMP4 manifest slots = %d/%d, want 17/17", len(mapURLs2), len(mediaURLs2))
	}
	graph2.initializationURLs = mapURLs2
	graph2.mediaURLs = [][]string{mediaURLs2}

	init2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph2.initializationURLs[15], nil, nil)
	expectHLSHTTPStatus(t, init2, http.StatusOK)
	media2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph2.mediaURLs[0][15], nil, nil)
	expectHLSHTTPStatus(t, media2, http.StatusOK)
	if !bytes.Equal(init2.body, init1.body) || !bytes.Equal(media2.body, media1.body) {
		t.Fatal("user 2 fMP4 shared MAP/media bytes differed from user 1")
	}
	if prods := h.f.app.hls.windowMetrics.slotProductions.Load(); prods != 1 {
		t.Fatalf("fMP4 slot 15 productions = %d, want 1", prods)
	}

	// Concurrent cold slot 5 request from User 1 and User 2 simultaneously must
	// coalesce via singleflight so FFmpeg runs only ONCE for both users!
	startGate := make(chan struct{})
	var resp1, resp2 hlsHTTPResponse
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startGate
		resp1 = hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph1.mediaURLs[0][5], nil, nil)
	}()
	go func() {
		defer wg.Done()
		<-startGate
		resp2 = hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph2.mediaURLs[0][5], nil, nil)
	}()
	close(startGate)
	wg.Wait()

	expectHLSHTTPStatus(t, resp1, http.StatusOK)
	expectHLSHTTPStatus(t, resp2, http.StatusOK)
	if len(resp1.body) == 0 || !bytes.Equal(resp1.body, resp2.body) {
		t.Fatal("concurrent cross-user slot 5 responses did not match")
	}
	if prods := h.f.app.hls.windowMetrics.slotProductions.Load(); prods != 2 {
		t.Fatalf("concurrent cross-user slot 5 produced %d jobs, want 2 total (1 for slot 15 + 1 coalesced for slot 5)", prods)
	}
	if coalesced := h.f.app.hls.windowMetrics.sharedInflightCoalesced.Load(); coalesced < 1 {
		t.Fatalf("sharedInflightCoalesced = %d, want >= 1", coalesced)
	}
	t.Logf("cross-user V3 reuse verified: slot_productions=%d shared_slot_hits=%d shared_inflight_coalesced=%d shared_cache_bytes=%d",
		h.f.app.hls.windowMetrics.slotProductions.Load(),
		h.f.app.hls.windowMetrics.sharedSlotHits.Load(),
		h.f.app.hls.windowMetrics.sharedInflightCoalesced.Load(),
		h.f.app.hls.windowSharedCache.cachedBytes(),
	)
}

func TestHTTPGeneratedWindowCrossUserBurnInPGSReuseAndMetrics(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for burn-in cross-user V3 verification")
	}
	f, accounts := newClientSessionHTTPAccounts(t, 8*time.Minute)
	root := t.TempDir()
	supPath := filepath.Join(root, "captions.sup")
	if err := os.WriteFile(supPath, buildV3BurnPGSFixture(90*90_000, 96*90_000), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "V3.BurnPGS.Shared.mkv")
	hlsHTTPMediaCommand(t, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=c=black:s=320x192:r=24000/1001:d=100.1",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=100.1",
		"-i", supPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-bf", "0", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0", "-b:v", "450k",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k",
		"-c:s", "copy", "-metadata:s:s:0", "language=eng",
		path)
	f.app.notifier.Close()
	closeFixtureCatalogForReplacement(t, f)
	catalog, err := library.New(f.pool, media.Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second}, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	installFixtureCatalog(t, f, catalog)
	f.app.notifier = newUserDataNotifier(catalog, f.app.eventHub)
	t.Cleanup(func() { f.app.notifier.Close() })
	f.app.cfg.FFmpegPath, f.app.cfg.FFprobePath = ffmpeg, ffprobe
	f.app.cfg.MediaRoots = []string{root}
	f.app.cfg.Transcoding = config.TranscodingConfig{
		Enabled: true, GeneratedHLSWindows: true, CacheDirectory: t.TempDir(), Threads: 1,
		MaxJobs: 2, MaxUserJobs: 2, MaxSessionJobs: 2, MaxQueueJobs: 8, MaxRetainedJobs: 32,
		MaxCacheBytes: 64 << 20, MaxJobBytes: 16 << 20, MinFreeBytes: 1 << 20,
		MaxBitrate: 2_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2,
	}
	f.cfg = f.app.cfg
	initializeFixtureSettings(t, f)
	runtime, err := newHLSRuntime(f.ctx, f.app)
	if err != nil {
		t.Fatal(err)
	}
	f.app.hls = runtime
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := runtime.Close(ctx); err != nil {
			t.Errorf("close runtime: %v", err)
		}
	})
	collection, err := catalog.CreateLibrary(f.ctx, "V3 Shared BurnPGS", "movies", []string{root})
	if err != nil {
		t.Fatal(err)
	}
	(&streamHTTPFixture{f: f}).rescan(t, collection.ID)
	listed, err := catalog.QueryItems(f.ctx, library.Query{UserID: accounts.admin.userID, ParentID: collection.ID, Recursive: true, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var item library.Item
	for _, candidate := range listed.Items {
		if candidate.Path == path && !candidate.IsFolder {
			item = candidate
			break
		}
	}
	if item.ID == "" {
		t.Fatal("MKV with PGS subtitle was not scanned")
	}
	h := &hlsHTTPFixture{f: f, accounts: accounts, ffmpeg: ffmpeg, ffprobe: ffprobe, path: path, libraryID: collection.ID, item: item}
	h.policy(t, true)
	f.handler = f.app.Handler()
	h.server = httptest.NewServer(f.handler)
	t.Cleanup(h.server.Close)

	openBurnSession := func(owner clientSessionHTTPLogin, burn bool) (playID string, mapURLs, mediaURLs []string) {
		t.Helper()
		body := map[string]any{
			"EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
			"AllowVideoStreamCopy": false, "AllowAudioStreamCopy": false,
			"StartTimeTicks": 900_900_000, "MaxStreamingBitrate": 2_000_000,
			"AudioStreamIndex": 1,
			"DeviceProfile": map[string]any{
				"TranscodingProfiles": []map[string]any{{
					"Type": "Video", "Container": "mp4", "Protocol": "hls",
					"VideoCodec": "h264", "AudioCodec": "aac",
					"EnableAdaptiveBitrate": false, "MaxWidth": 320, "MaxHeight": 192, "SegmentLength": 6,
				}},
				"SubtitleProfiles": []map[string]any{{
					"Format": "hdmv_pgs_subtitle", "Method": "Encode", "Container": "mp4", "Protocol": "hls",
				}},
			},
		}
		if burn {
			body["SubtitleStreamIndex"] = 2
		}
		resp := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", body, owner.headers)
		expectHLSHTTPStatus(t, resp, http.StatusOK)
		var negotiation struct {
			PlayID       string           `json:"PlaySessionId"`
			MediaSources []map[string]any `json:"MediaSources"`
		}
		if err := json.Unmarshal(resp.body, &negotiation); err != nil || negotiation.PlayID == "" || len(negotiation.MediaSources) != 1 {
			t.Fatalf("unexpected PlaybackInfo: %s %v", string(resp.body), err)
		}
		masterURL, _ := negotiation.MediaSources[0]["TranscodingUrl"].(string)
		master := h.request(t, http.MethodGet, masterURL, nil, nil)
		expectHLSHTTPStatus(t, master, http.StatusOK)
		variants := hlsHTTPManifestChildren(master.body)
		manifest := h.request(t, http.MethodGet, variants[0], nil, nil)
		expectHLSHTTPStatus(t, manifest, http.StatusOK)
		for _, line := range strings.Split(string(manifest.body), "\n") {
			if strings.HasPrefix(line, "#EXT-X-MAP:URI=\"") {
				mapURLs = append(mapURLs, strings.TrimSuffix(strings.TrimPrefix(line, "#EXT-X-MAP:URI=\""), "\""))
			}
		}
		mediaURLs = hlsHTTPManifestChildren(manifest.body)
		return negotiation.PlayID, mapURLs, mediaURLs
	}

	// User 1 encodes burn-in PGS slot 15, then stops playback.
	play1, map1, media1 := openBurnSession(accounts.viewer, true)
	init1 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, map1[15], nil, nil)
	expectHLSHTTPStatus(t, init1, http.StatusOK)
	seg1 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, media1[15], nil, nil)
	expectHLSHTTPStatus(t, seg1, http.StatusOK)
	if prods := f.app.hls.windowMetrics.slotProductions.Load(); prods != 1 {
		t.Fatalf("user 1 burn-in productions = %d, want 1", prods)
	}
	stop1 := "/emby/Videos/ActiveEncodings?" + url.Values{"PlaySessionId": {play1}, "DeviceId": {accounts.viewer.deviceID}}.Encode()
	expectHLSHTTPStatus(t, hlsGeneratedWindowHTTPRequest(t, h, http.MethodDelete, stop1, nil, accounts.viewer.headers), http.StatusNoContent)

	// User 2 opens the SAME burn-in PGS track at slot 15 -> 0 new FFmpeg runs,
	// byte-for-byte identical MAP + media, SharedBurnInHits >= 1!
	_, map2, media2 := openBurnSession(accounts.second, true)
	init2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, map2[15], nil, nil)
	expectHLSHTTPStatus(t, init2, http.StatusOK)
	seg2 := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, media2[15], nil, nil)
	expectHLSHTTPStatus(t, seg2, http.StatusOK)
	if !strings.HasPrefix(seg2.header.Get(hlsGeneratedWindowProducerHeader), "shared-") {
		t.Fatalf("user 2 burn-in segment was not served from shared cache: header=%q", seg2.header.Get(hlsGeneratedWindowProducerHeader))
	}
	if !bytes.Equal(init2.body, init1.body) || !bytes.Equal(seg2.body, seg1.body) {
		t.Fatal("user 2 burn-in shared MAP/media bytes differed from user 1")
	}
	if prods := f.app.hls.windowMetrics.slotProductions.Load(); prods != 1 {
		t.Fatalf("user 2 burn-in triggered duplicate production: productions=%d want 1", prods)
	}

	// User 2 opening WITHOUT burn-in must NOT reuse the burned-in shared slot.
	_, _, plainMedia := openBurnSession(accounts.second, false)
	plainSeg := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, plainMedia[15], nil, nil)
	expectHLSHTTPStatus(t, plainSeg, http.StatusOK)
	if prods := f.app.hls.windowMetrics.slotProductions.Load(); prods != 2 {
		t.Fatalf("non-burn-in session collided with burned-in shared slot: productions=%d want 2", prods)
	}

	// Verify /admin/v1/runtime/hls-windows exposes Phase 2 shared metrics cleanly.
	adminCookie, _ := f.adminLogin(t)
	metricsResp := f.request(t, http.MethodGet, "/admin/v1/runtime/hls-windows", nil, nil, adminCookie)
	expectStatus(t, metricsResp, http.StatusOK)
	var dto hlsGeneratedWindowMetricsDTO
	if err := json.Unmarshal(metricsResp.Body.Bytes(), &dto); err != nil {
		t.Fatalf("decode hls-windows metrics: %v", err)
	}
	if dto.SharedSlotHits < 1 || dto.SharedBurnInHits < 1 || dto.SharedCacheBytes <= 0 {
		t.Fatalf("unexpected Phase 2 shared metrics: %+v", dto)
	}
	t.Logf("Phase 2 burn-in shared reuse verified: %+v", dto)
}
