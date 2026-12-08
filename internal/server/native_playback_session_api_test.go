package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func testNativeSessionPrincipal() identity.Principal {
	return identity.Principal{
		SessionID: "sess-native-1",
		User: identity.User{
			ID:     "user-native-1",
			Name:   "alice",
			Policy: json.RawMessage(`{}`),
		},
		Client: identity.Client{
			DeviceID: "device-web-1",
		},
	}
}

func testNativeSessionServer(t *testing.T, now time.Time) *Server {
	t.Helper()
	srv := newNativePlaybackTestServer(t, now)
	srv.cfg.Transcoding.Enabled = true
	srv.cfg.Transcoding.Hardware = transcode.Hardware{Decode: "software", Encode: "software"}
	return srv
}

func testNativeDirectPlaySource(itemID string) library.MediaFile {
	sourceID := media.SourceID(itemID)
	return library.MediaFile{
		Item: library.Item{
			ID:      itemID,
			Name:    "Sample Movie",
			Type:    "Movie",
			Path:    "/media/movies/sample.mp4",
			CanPlay: true,
			Media: &media.Info{
				ProbeVersion:     media.CurrentProbeVersion,
				FileChangeTimeNs: 1,
				Container:        "mov,mp4,m4a,3gp,3g2,mj2",
				DurationTicks:    3600 * media.TicksPerSecond,
				Bitrate:          6_000_000,
				Size:             2_700_000_000,
				Streams: []media.Stream{
					{
						Index:            0,
						CodecType:        "video",
						Codec:            "h264",
						Width:            1920,
						Height:           1080,
						Profile:          "High",
						Level:            41,
						BitDepth:         8,
						PixelFormat:      "yuv420p",
						Bitrate:          5_500_000,
						AverageFrameRate: "24000/1001",
						InterlaceKnown:   true,
						VideoRangeKnown:  true,
						VideoRange:       "SDR",
					},
					{
						Index:      1,
						CodecType:  "audio",
						Codec:      "aac",
						Language:   "eng",
						Title:      "English Stereo",
						Channels:   2,
						SampleRate: 48000,
						Bitrate:    192_000,
						IsDefault:  true,
					},
					{
						Index:                2,
						CodecType:            "subtitle",
						Codec:                "subrip",
						Language:             "eng",
						Title:                "English",
						IsDefault:            true,
						IsTextSubtitleStream: true,
					},
				},
			},
			Intro: &library.IntroInterval{
				StartTicks: 10 * media.TicksPerSecond,
				EndTicks:   95 * media.TicksPerSecond,
				Provenance: "Manual",
			},
			Credits: &library.CreditsPoint{
				StartTicks: 3420 * media.TicksPerSecond,
				Provenance: "Manual",
			},
		},
		SourceID:  sourceID,
		Container: "mp4",
		Size:      2_700_000_000,
		ETag:      "etag-direct-1",
		PlaybackPreferences: &library.PlaybackPreferences{
			ResumeTicks: 450 * media.TicksPerSecond,
		},
	}
}

func testNativeMultiAudioMKVSource(itemID string) library.MediaFile {
	sourceID := media.SourceID(itemID)
	return library.MediaFile{
		Item: library.Item{
			ID:      itemID,
			Name:    "Episode 1",
			Type:    "Episode",
			Path:    "/media/shows/ep1.mkv",
			CanPlay: true,
			Media: &media.Info{
				ProbeVersion:     media.CurrentProbeVersion,
				FileChangeTimeNs: 1,
				Container:        "matroska,webm",
				DurationTicks:    1440 * media.TicksPerSecond,
				Bitrate:          8_500_000,
				Size:             1_530_000_000,
				Streams: []media.Stream{
					{
						Index:            0,
						CodecType:        "video",
						Codec:            "h264",
						Width:            1920,
						Height:           1080,
						Profile:          "High",
						Level:            41,
						BitDepth:         8,
						PixelFormat:      "yuv420p",
						Bitrate:          7_800_000,
						AverageFrameRate: "24000/1001",
						InterlaceKnown:   true,
						VideoRangeKnown:  true,
						VideoRange:       "SDR",
					},
					{
						Index:      1,
						CodecType:  "audio",
						Codec:      "aac",
						Language:   "jpn",
						Title:      "Japanese 2.0",
						Channels:   2,
						SampleRate: 48000,
						Bitrate:    256_000,
						IsDefault:  true,
					},
					{
						Index:      2,
						CodecType:  "audio",
						Codec:      "aac",
						Language:   "eng",
						Title:      "English 2.0",
						Channels:   2,
						SampleRate: 48000,
						Bitrate:    256_000,
					},
					{
						Index:                3,
						CodecType:            "subtitle",
						Codec:                "ass",
						Language:             "eng",
						Title:                "English ASS",
						IsDefault:            true,
						IsTextSubtitleStream: true,
					},
					{
						Index:                4,
						CodecType:            "subtitle",
						Codec:                "hdmv_pgs_subtitle",
						Language:             "jpn",
						Title:                "Japanese PGS",
						IsForced:             true,
						IsTextSubtitleStream: false,
					},
				},
			},
			DetectedCredits: []library.CreditsInterval{
				{StartTicks: 1320 * media.TicksPerSecond, EndTicks: 1410 * media.TicksPerSecond, Source: "Audio"},
			},
		},
		SourceID:  sourceID,
		Container: "mkv",
		Size:      1_530_000_000,
		ETag:      "etag-mkv-1",
		PlaybackPreferences: &library.PlaybackPreferences{
			ResumeTicks: 120 * media.TicksPerSecond,
		},
	}
}

func testNativeSessionDeps(source library.MediaFile, openErr error) nativePlaybackSessionDeps {
	return nativePlaybackSessionDeps{
		openPlaybackMedia: func(_ context.Context, _ library.Subject, itemID, _ string) (*os.File, library.MediaFile, error) {
			if openErr != nil {
				return nil, library.MediaFile{}, openErr
			}
			if itemID != source.Item.ID {
				return nil, library.MediaFile{}, library.ErrNotFound
			}
			return nil, source, nil
		},
		getPlaybackPreferences: func(_ context.Context, _ library.Subject, _, _ string) (library.PlaybackPreferences, error) {
			if source.PlaybackPreferences != nil {
				return *source.PlaybackPreferences, nil
			}
			return library.PlaybackPreferences{}, nil
		},
		preparePlayback: func(_ context.Context, owner library.PlaybackOwner, itemID, mediaSourceID string) (library.PlaySession, error) {
			return library.PlaySession{
				ID:            "play-sess-1",
				UserID:        owner.UserID,
				AuthSessionID: owner.SessionID,
				DeviceID:      owner.DeviceID,
				ItemID:        itemID,
				MediaSourceID: mediaSourceID,
			}, nil
		},
		resolveMarkers: func(_ context.Context, _ library.Subject, _ *library.MediaFile) {},
		resolveHardwareEncoding: func(_ context.Context, _ playback.ConversionLimits, decision playback.ConversionDecision, _ bool) (playback.ConversionDecision, error) {
			return decision, nil
		},
		registerHLS: func(_ context.Context, principal identity.Principal, src library.MediaFile, playID string, decision playback.ConversionDecision, start int64) (*hlsSession, error) {
			return &hlsSession{
				id: "hls-test-1",
				key: hlsKey{
					scope: transcode.Scope{
						UserID:        principal.User.ID,
						AuthSessionID: principal.SessionID,
						DeviceID:      principal.Client.DeviceID,
						PlaySessionID: playID,
						ItemID:        src.Item.ID,
						SourceID:      src.SourceID,
					},
					plan: *decision.Plan,
				},
				output:    decision.OutputSource,
				startHint: start,
			}, nil
		},
		hlsAvailable: true,
	}
}

func TestNativePlaybackCapabilitiesIncludesSingleRTTSession(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := testNativeSessionServer(t, baseTime)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/playback/capabilities", nil)
	req = req.WithContext(context.WithValue(req.Context(), principalKey, testNativeSessionPrincipal()))
	rec := httptest.NewRecorder()
	srv.nativePlaybackCapabilities(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	var got map[string]bool
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal capabilities: %v", err)
	}
	for _, field := range []string{
		"NativePlaybackV1",
		"DemuxedMultiAudioHLS",
		"NativeFMP4Remux",
		"SignedMediaTickets",
		"ClientPGSExternal",
		"ClientASSExternal",
		"SingleRTTPlaybackSession",
	} {
		if !got[field] {
			t.Errorf("capability %q = %v, want true", field, got[field])
		}
	}
}

func TestNativePlaybackSessionUnauthorizedAndUnavailable(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := testNativeSessionServer(t, baseTime)
	handler := srv.Handler()

	// 1. Missing auth -> 401 via full HTTP mux.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(`{"ItemId":"movie-1"}`))
	req.Header.Set("Content-Type", "application/json")
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("POST /api/v1/playback/session without auth status = %d, want 401 (body=%q)", rec.Code, rec.Body.String())
	}

	// 2. mediaTickets == nil -> 503 Service Unavailable.
	srvNoTickets := testNativeSessionServer(t, baseTime)
	srvNoTickets.mediaTickets = nil
	rec503 := httptest.NewRecorder()
	req503 := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(`{"ItemId":"movie-1"}`))
	req503.Header.Set("Content-Type", "application/json")
	req503 = req503.WithContext(context.WithValue(req503.Context(), principalKey, testNativeSessionPrincipal()))
	srvNoTickets.handleNativePlaybackSession(rec503, req503, testNativeSessionDeps(testNativeDirectPlaySource("movie-1"), nil))
	if rec503.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil mediaTickets status = %d, want 503 (body=%q)", rec503.Code, rec503.Body.String())
	}
}

func TestNativePlaybackSessionValidationAndAuthorizationErrors(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := testNativeSessionServer(t, baseTime)
	principal := testNativeSessionPrincipal()
	source := testNativeDirectPlaySource("movie-1")

	call := func(payload string, deps nativePlaybackSessionDeps) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
		rec := httptest.NewRecorder()
		srv.handleNativePlaybackSession(rec, req, deps)
		return rec
	}

	badPayloads := []struct {
		name    string
		payload string
	}{
		{"empty item id", `{"ItemId":""}`},
		{"item id with slash", `{"ItemId":"movie/1"}`},
		{"item id dot-dot", `{"ItemId":".."}`},
		{"item id with query char", `{"ItemId":"movie-1?x=1"}`},
		{"ttl negative", `{"ItemId":"movie-1","TicketTtlSeconds":-1}`},
		{"ttl exceeds max", `{"ItemId":"movie-1","TicketTtlSeconds":1801}`},
		{"negative bitrate", `{"ItemId":"movie-1","MaxStreamingBitrate":-100}`},
		{"malformed json", `{"ItemId":`},
	}
	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			rec := call(tc.payload, testNativeSessionDeps(source, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400 (body=%q)", tc.name, rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("missing item returns 404", func(t *testing.T) {
		rec := call(`{"ItemId":"missing-item"}`, testNativeSessionDeps(source, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing item status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
		}
	})

	t.Run("unauthorized item returns 403", func(t *testing.T) {
		rec := call(`{"ItemId":"movie-1"}`, testNativeSessionDeps(source, library.ErrForbidden))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("forbidden item status = %d, want 403 (body=%q)", rec.Code, rec.Body.String())
		}
	})
}

func TestNativePlaybackSessionDirectPlayBootstrap(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := testNativeSessionServer(t, baseTime)
	principal := testNativeSessionPrincipal()
	source := testNativeDirectPlaySource("movie-42")

	payload := `{"ItemId":"movie-42","TicketTtlSeconds":300}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(payload))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
	rec := httptest.NewRecorder()

	srv.handleNativePlaybackSession(rec, req, testNativeSessionDeps(source, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	var resp nativePlaybackSessionResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}

	if resp.PlaySessionID != "play-sess-1" {
		t.Fatalf("PlaySessionId = %q, want play-sess-1", resp.PlaySessionID)
	}
	if resp.ItemID != "movie-42" || resp.MediaSourceID != source.SourceID {
		t.Fatalf("item/source mismatch: item=%q source=%q", resp.ItemID, resp.MediaSourceID)
	}
	if resp.Container != "mp4" {
		t.Fatalf("Container = %q, want mp4", resp.Container)
	}
	if resp.RunTimeTicks != 3600*media.TicksPerSecond {
		t.Fatalf("RunTimeTicks = %d, want %d", resp.RunTimeTicks, 3600*media.TicksPerSecond)
	}
	if resp.ResumePositionTicks != 450*media.TicksPerSecond {
		t.Fatalf("ResumePositionTicks = %d, want %d", resp.ResumePositionTicks, 450*media.TicksPerSecond)
	}
	if resp.PlaybackMode != nativePlaybackModeDirectPlay {
		t.Fatalf("PlaybackMode = %q, want %q", resp.PlaybackMode, nativePlaybackModeDirectPlay)
	}

	// Verify signed StreamUrl and Ticket claims.
	parsedStream, err := url.Parse(resp.StreamURL)
	if err != nil {
		t.Fatalf("parse StreamUrl %q: %v", resp.StreamURL, err)
	}
	if parsedStream.Path != "/emby/Videos/movie-42/original.mp4" {
		t.Fatalf("StreamUrl path = %q, want /emby/Videos/movie-42/original.mp4", parsedStream.Path)
	}
	if gotTicket := parsedStream.Query().Get(MediaTicketQueryParam); gotTicket == "" || gotTicket != resp.Ticket.Ticket {
		t.Fatalf("StreamUrl goby_ticket mismatch: url=%q resp=%q", gotTicket, resp.Ticket.Ticket)
	}
	if parsedStream.Query().Get("api_key") != "" {
		t.Fatalf("StreamUrl must not leak api_key: %q", resp.StreamURL)
	}
	if resp.Ticket.PathPrefix != "/emby/Videos/movie-42/" || resp.Ticket.TTLSeconds != 300 {
		t.Fatalf("unexpected Ticket metadata: %+v", resp.Ticket)
	}
	claims, err := srv.mediaTickets.VerifyPath(resp.Ticket.Ticket, parsedStream.Path, baseTime)
	if err != nil {
		t.Fatalf("VerifyPath(StreamUrl): %v", err)
	}
	if claims.SessionID != principal.SessionID || claims.UserID != principal.User.ID || claims.ItemID != "movie-42" {
		t.Fatalf("ticket claims mismatch: %+v", claims)
	}
	if _, err := srv.mediaTickets.VerifyPath(resp.Ticket.Ticket, "/emby/Videos/other-item/original.mp4", baseTime); err == nil {
		t.Fatal("expected ticket to reject mismatched item path")
	}

	// Verify AudioTracks projection.
	if len(resp.AudioTracks) != 1 {
		t.Fatalf("len(AudioTracks) = %d, want 1", len(resp.AudioTracks))
	}
	if tr := resp.AudioTracks[0]; tr.Index != 1 || tr.Language != "eng" || tr.Codec != "aac" || tr.Channels != 2 || !tr.IsDefault || !tr.IsSelected || tr.DisplayTitle == "" {
		t.Fatalf("unexpected AudioTracks[0]: %+v", tr)
	}

	// Verify SubtitleTracks projection with signed ExternalUrl.
	if len(resp.SubtitleTracks) != 1 {
		t.Fatalf("len(SubtitleTracks) = %d, want 1", len(resp.SubtitleTracks))
	}
	sub := resp.SubtitleTracks[0]
	if sub.Index != 2 || sub.DeliveryMethod != "External" || sub.ExternalURL == "" {
		t.Fatalf("unexpected SubtitleTracks[0]: %+v", sub)
	}
	parsedSub, err := url.Parse(sub.ExternalURL)
	if err != nil {
		t.Fatalf("parse ExternalUrl %q: %v", sub.ExternalURL, err)
	}
	if parsedSub.Query().Get(MediaTicketQueryParam) != resp.Ticket.Ticket {
		t.Fatalf("subtitle ExternalUrl missing matching goby_ticket: %q", sub.ExternalURL)
	}
	if _, err := srv.mediaTickets.VerifyPath(resp.Ticket.Ticket, parsedSub.Path, baseTime); err != nil {
		t.Fatalf("VerifyPath(ExternalUrl %q): %v", parsedSub.Path, err)
	}

	// Verify Intro and Credits markers.
	if len(resp.Markers) != 2 {
		t.Fatalf("len(Markers) = %d, want 2 (%+v)", len(resp.Markers), resp.Markers)
	}
	if resp.Markers[0].Type != "intro" || resp.Markers[0].StartTicks != 10*media.TicksPerSecond || resp.Markers[0].EndTicks != 95*media.TicksPerSecond {
		t.Fatalf("unexpected intro marker: %+v", resp.Markers[0])
	}
	if resp.Markers[1].Type != "credits" || resp.Markers[1].StartTicks != 3420*media.TicksPerSecond || resp.Markers[1].EndTicks != 3600*media.TicksPerSecond {
		t.Fatalf("unexpected credits marker: %+v", resp.Markers[1])
	}
}

func TestNativePlaybackSessionNativeFMP4MultiAudioAndTranscodeFallback(t *testing.T) {
	baseTime := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	srv := testNativeSessionServer(t, baseTime)
	principal := testNativeSessionPrincipal()
	source := testNativeMultiAudioMKVSource("ep-101")

	t.Run("native_fmp4_hls with multi-audio and client ASS/PGS", func(t *testing.T) {
		payload := `{"ItemId":"ep-101","AudioStreamIndex":2,"SubtitleStreamIndex":3,"SupportsClientASS":true,"SupportsClientPGS":true}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
		rec := httptest.NewRecorder()

		srv.handleNativePlaybackSession(rec, req, testNativeSessionDeps(source, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		var resp nativePlaybackSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.PlaybackMode != nativePlaybackModeNativeFMP4HLS {
			t.Fatalf("PlaybackMode = %q, want %q", resp.PlaybackMode, nativePlaybackModeNativeFMP4HLS)
		}
		parsedURL, err := url.Parse(resp.StreamURL)
		if err != nil {
			t.Fatalf("parse StreamUrl: %v", err)
		}
		if parsedURL.Path != "/emby/Videos/ep-101/master.m3u8" {
			t.Fatalf("StreamUrl path = %q, want /emby/Videos/ep-101/master.m3u8", parsedURL.Path)
		}
		if parsedURL.Query().Get("GobyMultiAudio") != "true" {
			t.Fatalf("expected GobyMultiAudio=true on multi-audio native fMP4 StreamUrl: %q", resp.StreamURL)
		}
		if parsedURL.Query().Get(MediaTicketQueryParam) != resp.Ticket.Ticket {
			t.Fatalf("StreamUrl missing signed goby_ticket: %q", resp.StreamURL)
		}
		if _, err := srv.mediaTickets.VerifyPath(resp.Ticket.Ticket, "/emby/Videos/ep-101/hls2/hls-test-1/multiaudio/audio-2/seg0.m4s", baseTime); err != nil {
			t.Fatalf("ticket must authorize multi-audio segments: %v", err)
		}

		// Audio stream 2 must be selected.
		if len(resp.AudioTracks) != 2 || resp.AudioTracks[0].IsSelected || !resp.AudioTracks[1].IsSelected {
			t.Fatalf("unexpected AudioTracks selection: %+v", resp.AudioTracks)
		}

		// Both ASS (.ass) and PGS (.sup) tracks must have signed ExternalUrl.
		if len(resp.SubtitleTracks) != 2 {
			t.Fatalf("len(SubtitleTracks) = %d, want 2", len(resp.SubtitleTracks))
		}
		if !strings.Contains(resp.SubtitleTracks[0].ExternalURL, "/Stream.ass?") || !strings.Contains(resp.SubtitleTracks[0].ExternalURL, MediaTicketQueryParam+"=") {
			t.Fatalf("expected signed ASS ExternalUrl, got %+v", resp.SubtitleTracks[0])
		}
		if !strings.Contains(resp.SubtitleTracks[1].ExternalURL, "/Stream.sup?") || !strings.Contains(resp.SubtitleTracks[1].ExternalURL, MediaTicketQueryParam+"=") {
			t.Fatalf("expected signed PGS ExternalUrl, got %+v", resp.SubtitleTracks[1])
		}

		// Detected credits marker projected cleanly.
		if len(resp.Markers) != 1 || resp.Markers[0].Type != "credits" {
			t.Fatalf("expected detected credits marker, got %+v", resp.Markers)
		}
	})

	t.Run("transcode_hls when SupportsNativeFMP4 is false", func(t *testing.T) {
		payload := `{"ItemId":"ep-101","SupportsNativeFMP4":false,"SubtitleStreamIndex":-1}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
		rec := httptest.NewRecorder()

		srv.handleNativePlaybackSession(rec, req, testNativeSessionDeps(source, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		var resp nativePlaybackSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.PlaybackMode != nativePlaybackModeTranscodeHLS {
			t.Fatalf("PlaybackMode = %q, want %q", resp.PlaybackMode, nativePlaybackModeTranscodeHLS)
		}
		parsedURL, err := url.Parse(resp.StreamURL)
		if err != nil {
			t.Fatalf("parse StreamUrl: %v", err)
		}
		if parsedURL.Path != "/emby/Videos/ep-101/master.m3u8" {
			t.Fatalf("StreamUrl path = %q, want /emby/Videos/ep-101/master.m3u8", parsedURL.Path)
		}
		if parsedURL.Query().Get("GobyMultiAudio") != "" {
			t.Fatalf("transcode_hls must not advertise GobyMultiAudio: %q", resp.StreamURL)
		}
		if parsedURL.Query().Get(MediaTicketQueryParam) != resp.Ticket.Ticket {
			t.Fatalf("StreamUrl missing signed goby_ticket: %q", resp.StreamURL)
		}
	})

	t.Run("transcode_hls when MaxStreamingBitrate forces transcode despite SupportsNativeFMP4", func(t *testing.T) {
		payload := `{"ItemId":"ep-101","SupportsNativeFMP4":true,"MaxStreamingBitrate":1500000,"SubtitleStreamIndex":-1}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/playback/session", bytes.NewBufferString(payload))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), principalKey, principal))
		rec := httptest.NewRecorder()

		srv.handleNativePlaybackSession(rec, req, testNativeSessionDeps(source, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
		}
		var resp nativePlaybackSessionResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if resp.PlaybackMode != nativePlaybackModeTranscodeHLS {
			t.Fatalf("PlaybackMode = %q, want %q", resp.PlaybackMode, nativePlaybackModeTranscodeHLS)
		}
	})
}
