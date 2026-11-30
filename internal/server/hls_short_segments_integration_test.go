//go:build linux

package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/subtitle"
	"github.com/moooyo/goby/internal/transcode"
)

type shortHLSPilotOffer struct {
	Master   string                  `json:"TranscodingUrl"`
	Native   *hlsExternalTextViewDTO `json:"GobyNativeHLSExternalText"`
	MSE      *hlsExternalTextViewDTO `json:"GobyMSEHLSExternalText"`
	Recovery *hlsStartupRecoveryDTO  `json:"GobyNativeHLSStartupRecovery"`
}

func shortHLSPilotRequest(features []string, start int64, length int, copyVideo bool, subtitleIndex int) map[string]any {
	return map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": copyVideo, "SubtitleStreamIndex": subtitleIndex, "StartTimeTicks": start,
		"DeviceProfile": map[string]any{
			"DeclaredFeatures": features, "SupportedMediaTypes": "Video",
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": length}},
			"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "Hls"}, {"Format": "vtt", "Method": "External"}},
		},
	}
}

func negotiateShortHLSPilot(t *testing.T, h *hlsHTTPFixture, request map[string]any) (shortHLSPilotOffer, *hlsSession) {
	t.Helper()
	response := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", request, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, response, http.StatusOK)
	var body struct {
		PlayID       string `json:"PlaySessionId"`
		ErrorCode    string
		MediaSources []shortHLSPilotOffer
	}
	if err := json.Unmarshal(response.body, &body); err != nil || body.ErrorCode != "" || len(body.MediaSources) != 1 || body.PlayID == "" {
		t.Fatal("playback info did not negotiate the fixture")
	}
	offer := body.MediaSources[0]
	master := hlsHTTPURL(t, offer.Master, h.accounts.viewer.headers.Get("X-Emby-Token"))
	for _, session := range videoHTTPSessions(h, body.PlayID) {
		if session.id == master.Query().Get("GobyHlsId") {
			return offer, session
		}
	}
	t.Fatal("playback info did not register the published HLS plan")
	return shortHLSPilotOffer{}, nil
}

func TestHTTPNativeHLS3SPilotNegotiatesOnlyTheEligibleOutput(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	native := []string{playback.NativeHLSExternalTextFeature, nativeHLSStartupRecoveryFeature}
	mse := []string{playback.MSEHLSExternalTextFeature, nativeHLSStartupRecoveryFeature}
	for _, tc := range []struct {
		name      string
		features  []string
		pilot     bool
		copyVideo bool
		start     int64
		length    int
		want      int
		wantClaim bool
	}{
		{"default off", native, false, false, 0, 6, 6, true},
		{"eligible", native, true, false, 0, 6, 3, true},
		{"video copy", native, true, true, 0, 6, 6, true},
		{"resume", native, true, false, 3 * media.TicksPerSecond, 6, 6, true},
		{"explicit four seconds", native, true, false, 0, 4, 4, true},
		{"no recovery capability", native[:1], true, false, 0, 6, 6, false},
		{"MSE even with native recovery capability", mse, true, false, 0, 6, 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h.f.app.cfg.Transcoding.NativeHLS3SPilot = tc.pilot
			offer, session := negotiateShortHLSPilot(t, h, shortHLSPilotRequest(tc.features, tc.start, tc.length, tc.copyVideo, -1))
			plan := session.key.plan
			if plan.SegmentSeconds != tc.want || (plan.VideoCodec == "copy") != tc.copyVideo || (offer.Recovery != nil) != tc.wantClaim ||
				plan.StartTicks != 0 || !hlsStartupRecoveryPlan(plan) {
				t.Fatalf("length=%d codec=%s whole output start=%d, recovery=%t", plan.SegmentSeconds, plan.VideoCodec, plan.StartTicks, offer.Recovery != nil)
			}
			assertHLSStartupJobs(t, h, session.key.scope.PlaySessionID, 0)
		})
	}
}

func TestHTTPNativeHLS3SPilotRecoveryKeepsProducerAndSourceTime(t *testing.T) {
	h := newHLSHTTPFixture(t)
	indexes := newHLSEmbeddedTextSource(t, h, t.TempDir())
	h.f.app.cfg.Transcoding.NativeHLS3SPilot = true
	features := []string{playback.NativeHLSExternalTextFeature, nativeHLSStartupRecoveryFeature}
	offer, session := negotiateShortHLSPilot(t, h, shortHLSPilotRequest(features, 0, 6, false, -1))
	play := session.key.scope.PlaySessionID
	if session.key.plan.SegmentSeconds != 3 || offer.Recovery == nil || offer.Native == nil ||
		offer.Native.SelectedStreamIndex != -1 || len(offer.Native.Tracks) != len(indexes) {
		t.Fatal("pilot did not freeze the encoded plan and independent text view")
	}
	master := h.request(t, http.MethodGet, offer.Master, nil, nil)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	variants := hlsHTTPManifestChildren(master.body)
	if len(variants) != 1 || strings.Contains(string(master.body), "#EXT-X-MEDIA:") {
		t.Fatal("pilot switched the native A/V presentation")
	}
	assertHLSStartupJobs(t, h, play, 0)
	parsed := hlsHTTPURL(t, variants[0], h.accounts.viewer.headers.Get("X-Emby-Token"))
	tampered := *parsed
	query := tampered.Query()
	query.Set("SegmentLength", "6")
	tampered.RawQuery = query.Encode()
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, tampered.String(), nil, nil), http.StatusBadRequest)

	runtime := h.f.app.hls
	jobs := &hlsSegmentFailureJobs{hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout, fail: hlsAccountingTimeoutFailure()}
	runtime.mu.Lock()
	runtime.manager = jobs
	runtime.mu.Unlock()
	failure := h.request(t, http.MethodGet, variants[0], nil, nil)
	expectHLSHTTPStatus(t, failure, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, failure, "1")
	attempt := hlsStartupHTTPAttempt{claim: offer.Recovery.ClaimURL}
	expectHLSStartupClaim(t, h, attempt, http.StatusOK)
	expectHLSStartupClaim(t, h, attempt, http.StatusNotFound)
	assertHLSStartupJobs(t, h, play, 0)
	reselected := h.request(t, http.MethodGet, offer.Master, nil, nil)
	expectHLSHTTPStatus(t, reselected, http.StatusOK)
	if string(reselected.body) != string(master.body) {
		t.Fatal("claim changed the issued primary URL")
	}

	var producer string
	for _, track := range offer.Native.Tracks {
		if strings.Contains(track.DeliveryURL, hlsStartupAttemptQuery) {
			t.Fatal("attempt leaked to the independent caption URL")
		}
		caption := readReadySubtitle(t, h, "/emby"+track.DeliveryURL, nil)
		document, err := subtitle.Parse(caption.body, subtitle.FormatWebVTT)
		if err != nil || len(document.Cues) != 2 || document.Cues[0].StartTicks != 25_000_000 || document.Cues[0].EndTicks != 35_000_000 {
			t.Fatal("a text track no longer uses its original source clock")
		}
	}
	assertHLSStartupJobs(t, h, play, 0) // Caption GETs cannot start A/V.
	for reload := range 2 {
		list := h.request(t, http.MethodGet, variants[0], nil, nil)
		expectHLSHTTPStatus(t, list, http.StatusOK)
		if !strings.Contains(string(list.body), "#EXT-X-TARGETDURATION:3\n") || strings.Contains(string(list.body), hlsStartupAttemptQuery) {
			t.Fatal("reloaded playlist changed segmentation or propagated the claim marker")
		}
		children := hlsHTTPManifestChildren(list.body)
		if len(children) == 0 {
			t.Fatal("no published TS segments")
		}
		for i, child := range children {
			uri := hlsHTTPURL(t, child, h.accounts.viewer.headers.Get("X-Emby-Token"))
			binding := uri.Query().Get(hlsProducerQuery)
			if !validHLSStartupID(binding) || producer != "" && binding != producer || uri.Query().Get("StartTimeTicks") != "0" {
				t.Fatal("playlist lost its exact producer or original source start")
			}
			producer = binding
			if reload == 0 || i == len(children)-1 {
				seg := h.request(t, http.MethodGet, child, nil, nil)
				expectHLSHTTPStatus(t, seg, http.StatusOK)
				if len(seg.body) <= 188 || seg.body[0] != 0x47 {
					t.Fatal("a successful segment was not real MPEG-TS")
				}
				file := filepath.Join(t.TempDir(), "owned.ts")
				if err := os.WriteFile(file, seg.body, 0600); err != nil {
					t.Fatal(err)
				}
				hlsHTTPMediaCommand(t, h.ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-xerror", "-i", file, "-map", "0:v:0", "-map", "0:a:0", "-f", "null", "-")
			}
		}
	}
	if jobs.attempts.Load() != 2 {
		t.Fatal("claim or reload started another admission")
	}
	assertHLSStartupJobs(t, h, play, 1)

	// A later startup using the original plan must not alter an already
	// published three-second registration or remap its media artifacts.
	h.f.app.cfg.Transcoding.NativeHLS3SPilot = false
	plain, next := negotiateShortHLSPilot(t, h, shortHLSPilotRequest(features, 0, 6, false, -1))
	if next.id == session.id || next.key.plan.SegmentSeconds != 6 || plain.Master == offer.Master || session.key.plan.SegmentSeconds != 3 {
		t.Fatal("the instance option reinterpreted an issued playlist")
	}
	prior := h.request(t, http.MethodGet, variants[0], nil, nil)
	expectHLSHTTPStatus(t, prior, http.StatusOK)
	if !strings.Contains(string(prior.body), "#EXT-X-TARGETDURATION:3\n") || !strings.Contains(string(prior.body), "GobyHlsProducerId="+producer) {
		t.Fatal("a new registration lost the old segment plan or producer")
	}
	videoHTTPPolicy(t, h, false)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, variants[0], nil, nil), http.StatusForbidden)
	videoHTTPPolicy(t, h, true)
	stop := "/emby/Videos/ActiveEncodings?" + url.Values{"PlaySessionId": {next.key.scope.PlaySessionID}, "DeviceId": {h.accounts.viewer.deviceID}}.Encode()
	expectHLSHTTPStatus(t, h.request(t, http.MethodDelete, stop, nil, h.accounts.viewer.headers), http.StatusNoContent)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, plain.Master, nil, nil), http.StatusNotFound)
}
