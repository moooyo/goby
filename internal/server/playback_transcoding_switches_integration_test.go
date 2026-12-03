package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/config"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
)

func TestHTTPAdminSettingsPlaybackTranscodingAndRemuxSwitches(t *testing.T) {
	ffmpeg, ffprobe := os.Getenv("GOBY_FFMPEG"), os.Getenv("GOBY_FFPROBE")
	if ffmpeg == "" || ffprobe == "" {
		t.Skip("GOBY_FFMPEG and GOBY_FFPROBE are required for live playback transcoding switch verification")
	}
	f, accounts := newClientSessionHTTPAccounts(t, 8*time.Minute)
	root := t.TempDir()
	path := filepath.Join(root, "Switch.Test.Movie.mp4")
	hlsHTTPMediaCommand(t, ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-filter_threads", "1",
		"-f", "lavfi", "-i", "color=c=blue:s=160x96:r=24:d=6",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-map", "0:v:0", "-map", "1:a:0",
		"-c:v", "libx264", "-threads:v", "1", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-bf", "0", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-b:v", "400k", "-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "128k",
		"-movflags", "+faststart", path)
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
		Enabled: true, CacheDirectory: t.TempDir(), Threads: 1,
		MaxJobs: 2, MaxUserJobs: 2, MaxSessionJobs: 2, MaxQueueJobs: 8, MaxRetainedJobs: 32,
		MaxCacheBytes: 64 << 20, MaxJobBytes: 16 << 20, MinFreeBytes: 1 << 20,
		MaxBitrate: 4_000_000, MaxWidth: 1920, MaxHeight: 1080, MaxAudioChannels: 2,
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
	collection, err := catalog.CreateLibrary(f.ctx, "Transcode Switch Movies", "movies", []string{root})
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
		t.Fatal("movie was not scanned")
	}
	h := &hlsHTTPFixture{f: f, accounts: accounts, ffmpeg: ffmpeg, ffprobe: ffprobe, path: path, libraryID: collection.ID, item: item}
	h.policy(t, true)
	f.handler = f.app.Handler()
	h.server = httptest.NewServer(f.handler)
	t.Cleanup(h.server.Close)

	owner := h.accounts.viewer
	cookie, csrf := f.adminLogin(t)
	csrfHeaders := http.Header{"X-CSRF-Token": {csrf}}

	readUserPolicy := func() map[string]any {
		t.Helper()
		resp := h.request(t, http.MethodGet, "/emby/Users/"+owner.userID, nil, owner.headers)
		expectHLSHTTPStatus(t, resp, http.StatusOK)
		var dto map[string]any
		if err := json.Unmarshal(resp.body, &dto); err != nil {
			t.Fatalf("decode user dto: %v", err)
		}
		return dto["Policy"].(map[string]any)
	}

	negotiate := func(body map[string]any) map[string]any {
		t.Helper()
		resp := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", body, owner.headers)
		expectHLSHTTPStatus(t, resp, http.StatusOK)
		var out map[string]any
		if err := json.Unmarshal(resp.body, &out); err != nil {
			t.Fatalf("decode PlaybackInfo: %v", err)
		}
		return out
	}

	transcodeOnlyBody := map[string]any{
		"EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": false, "AllowAudioStreamCopy": false,
		"MaxStreamingBitrate": 2_000_000, "AudioStreamIndex": 1, "SubtitleStreamIndex": -1,
		"DeviceProfile": map[string]any{"TranscodingProfiles": []map[string]any{{
			"Type": "Video", "Container": "ts", "Protocol": "hls",
			"VideoCodec": "h264", "AudioCodec": "aac", "SegmentLength": 3,
		}}},
	}
	remuxOnlyBody := map[string]any{
		"EnableDirectPlay": false, "EnableDirectStream": true, "EnableTranscoding": true,
		"AllowVideoStreamCopy": true, "AllowAudioStreamCopy": true,
		"MaxStreamingBitrate": 4_000_000, "AudioStreamIndex": 1, "SubtitleStreamIndex": -1,
		"DeviceProfile": map[string]any{
			"DirectPlayProfiles": []map[string]any{},
			"TranscodingProfiles": []map[string]any{{
				"Type": "Video", "Container": "ts", "Protocol": "hls",
				"VideoCodec": "h264", "AudioCodec": "aac", "SegmentLength": 3,
			}},
		},
	}
	directPlayBody := map[string]any{
		"EnableDirectPlay": true, "EnableDirectStream": true, "EnableTranscoding": true,
		"MaxStreamingBitrate": 4_000_000, "AudioStreamIndex": 1, "SubtitleStreamIndex": -1,
		"DeviceProfile": map[string]any{
			"DirectPlayProfiles": []map[string]any{{
				"Type": "Video", "Container": "mp4", "VideoCodec": "h264", "AudioCodec": "aac",
			}},
		},
	}

	// 1. Defaults: both EnablePlaybackTranscoding and EnablePlaybackRemuxing are true.
	initial := jsonObject(t, f.request(t, http.MethodGet, "/admin/v1/settings", nil, nil, cookie))
	rt := objectValue(t, initial, "Runtime")
	for _, test := range []struct{ field, applicability string }{
		{"EnablePlaybackTranscoding", "playback_transcoding"},
		{"EnablePlaybackRemuxing", "playback_remuxing"},
	} {
		if objectValue(t, rt, "Defaults")[test.field] != true ||
			objectValue(t, rt, "Effective")[test.field] != true ||
			objectValue(t, rt, "Sources")[test.field] != "deployment" ||
			objectValue(t, rt, "Effects")[test.field] != "next_admission" ||
			objectValue(t, rt, "Applicability")[test.field] != test.applicability {
			t.Fatalf("unexpected initial metadata for %s: %+v", test.field, rt)
		}
	}
	if policy := readUserPolicy(); policy["EnableVideoPlaybackTranscoding"] != true ||
		policy["EnableAudioPlaybackTranscoding"] != true || policy["EnablePlaybackRemuxing"] != true {
		t.Fatalf("unexpected initial user policy projection: %+v", policy)
	}

	// Start an active transcoding HLS session before turning off transcoding.
	initialTranscode := negotiate(transcodeOnlyBody)
	initialSources := initialTranscode["MediaSources"].([]any)
	activeTranscodeMaster, _ := initialSources[0].(map[string]any)["TranscodingUrl"].(string)
	if activeTranscodeMaster == "" {
		t.Fatalf("expected transcoding URL while enabled: %+v", initialTranscode)
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, activeTranscodeMaster, nil, nil), http.StatusOK)

	// 2. Disable server playback transcoding while leaving remuxing at its default (true).
	disableTranscodeResp := f.request(t, http.MethodPut, "/admin/v1/settings", map[string]any{
		"Revision":  stringValue(t, initial, "Revision"),
		"Overrides": objectValue(t, initial, "Overrides"),
		"Runtime":   map[string]any{"EnablePlaybackTranscoding": false},
	}, csrfHeaders, cookie)
	expectStatus(t, disableTranscodeResp, http.StatusOK)
	afterDisableTranscode := jsonObject(t, disableTranscodeResp)
	afterDisableRT := objectValue(t, afterDisableTranscode, "Runtime")
	if objectValue(t, afterDisableRT, "Effective")["EnablePlaybackTranscoding"] != false ||
		objectValue(t, afterDisableRT, "Overrides")["EnablePlaybackTranscoding"] != false ||
		objectValue(t, afterDisableRT, "Sources")["EnablePlaybackTranscoding"] != "database" ||
		objectValue(t, afterDisableRT, "Effective")["EnablePlaybackRemuxing"] != true ||
		objectValue(t, afterDisableRT, "Sources")["EnablePlaybackRemuxing"] != "deployment" {
		t.Fatalf("unexpected runtime after disabling transcoding: %+v", afterDisableRT)
	}
	if policy := readUserPolicy(); policy["EnableVideoPlaybackTranscoding"] != false ||
		policy["EnableAudioPlaybackTranscoding"] != false || policy["EnablePlaybackRemuxing"] != true {
		t.Fatalf("user policy did not reflect disabled transcoding with preserved remuxing: %+v", policy)
	}

	// Previously registered transcoding HLS session must now be denied on revalidation.
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, activeTranscodeMaster, nil, nil), http.StatusForbidden)

	// New transcoding-only negotiation must fail with NoCompatibleStream.
	blockedTranscode := negotiate(transcodeOnlyBody)
	if blockedTranscode["ErrorCode"] != "NoCompatibleStream" ||
		blockedTranscode["MediaSources"].([]any)[0].(map[string]any)["SupportsTranscoding"] != false {
		t.Fatalf("expected NoCompatibleStream when transcoding is disabled: %+v", blockedTranscode)
	}
	// Direct progressive video transcode bypass must also be rejected.
	directBypass := h.request(t, http.MethodGet, "/emby/Videos/"+h.item.ID+"/stream.mp4?Static=false&VideoCodec=h264&AudioCodec=aac&AllowVideoStreamCopy=false&AllowAudioStreamCopy=false&VideoBitrate=300000&AudioBitrate=96000&MaxAudioChannels=2&AudioSampleRate=48000&Width=160&Height=96", nil, owner.headers)
	if directBypass.status != http.StatusUnsupportedMediaType && directBypass.status != http.StatusForbidden {
		t.Fatalf("expected direct transcode bypass to be rejected, got status %d body=%s", directBypass.status, string(directBypass.body))
	}

	// Remuxing remains enabled by default and must still negotiate & serve.
	remuxNegotiation := negotiate(remuxOnlyBody)
	remuxSource := remuxNegotiation["MediaSources"].([]any)[0].(map[string]any)
	remuxURL, _ := remuxSource["TranscodingUrl"].(string)
	if remuxNegotiation["ErrorCode"] != nil || remuxURL == "" {
		t.Fatalf("expected remux to remain allowed when transcoding is disabled: %+v", remuxNegotiation)
	}
	remuxMaster := h.request(t, http.MethodGet, remuxURL, nil, nil)
	expectHLSHTTPStatus(t, remuxMaster, http.StatusOK)

	// Direct play must remain unaffected.
	directNegotiation := negotiate(directPlayBody)
	if directNegotiation["MediaSources"].([]any)[0].(map[string]any)["SupportsDirectPlay"] != true {
		t.Fatalf("expected direct play to remain enabled: %+v", directNegotiation)
	}

	// 3. Also disable server remuxing.
	disableRemuxResp := f.request(t, http.MethodPut, "/admin/v1/settings", map[string]any{
		"Revision":  stringValue(t, afterDisableTranscode, "Revision"),
		"Overrides": objectValue(t, afterDisableTranscode, "Overrides"),
		"Runtime":   map[string]any{"EnablePlaybackRemuxing": false},
	}, csrfHeaders, cookie)
	expectStatus(t, disableRemuxResp, http.StatusOK)
	afterDisableBoth := jsonObject(t, disableRemuxResp)
	if policy := readUserPolicy(); policy["EnableVideoPlaybackTranscoding"] != false ||
		policy["EnableAudioPlaybackTranscoding"] != false || policy["EnablePlaybackRemuxing"] != false {
		t.Fatalf("user policy did not reflect both switches disabled: %+v", policy)
	}
	// Existing remux session is denied on revalidation, and new remux negotiation returns NoCompatibleStream.
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, remuxURL, nil, nil), http.StatusForbidden)
	blockedRemux := negotiate(remuxOnlyBody)
	if blockedRemux["ErrorCode"] != "NoCompatibleStream" ||
		blockedRemux["MediaSources"].([]any)[0].(map[string]any)["SupportsTranscoding"] != false {
		t.Fatalf("expected NoCompatibleStream when remuxing is also disabled: %+v", blockedRemux)
	}
	// Direct play still works.
	directStillWorks := negotiate(directPlayBody)
	if directStillWorks["MediaSources"].([]any)[0].(map[string]any)["SupportsDirectPlay"] != true {
		t.Fatalf("expected direct play to remain enabled when both switches are off: %+v", directStillWorks)
	}

	// 4. Reset both switches to deployment defaults (true).
	resetResp := f.request(t, http.MethodPost, "/admin/v1/settings/reset", map[string]any{
		"Revision": stringValue(t, afterDisableBoth, "Revision"),
		"Fields":   []string{"Runtime.EnablePlaybackTranscoding", "Runtime.EnablePlaybackRemuxing"},
	}, csrfHeaders, cookie)
	expectStatus(t, resetResp, http.StatusOK)
	resetObj := jsonObject(t, resetResp)
	resetRT := objectValue(t, resetObj, "Runtime")
	for _, field := range []string{"EnablePlaybackTranscoding", "EnablePlaybackRemuxing"} {
		if objectValue(t, resetRT, "Effective")[field] != true ||
			objectValue(t, resetRT, "Overrides")[field] != nil ||
			objectValue(t, resetRT, "Sources")[field] != "deployment" {
			t.Fatalf("unexpected reset state for %s: %+v", field, resetRT)
		}
	}
	restoredTranscode := negotiate(transcodeOnlyBody)
	if restoredTranscode["ErrorCode"] != nil || restoredTranscode["MediaSources"].([]any)[0].(map[string]any)["SupportsTranscoding"] != true {
		t.Fatalf("expected transcoding to be restored after reset: %+v", restoredTranscode)
	}
}
