//go:build linux

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsStartupHTTPAttempt struct {
	playID, master, playlist, claim, hlsID, id string
}

func hlsStartupHTTPNegotiation(t *testing.T, h *hlsHTTPFixture, optedIn bool, start int64) hlsStartupHTTPAttempt {
	t.Helper()
	features := []string{playback.NativeHLSExternalTextFeature}
	if optedIn {
		features = append(features, nativeHLSStartupRecoveryFeature)
	}
	response := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": false, "SubtitleStreamIndex": -1, "StartTimeTicks": start,
		"DeviceProfile": map[string]any{
			"DeclaredFeatures": features, "SupportedMediaTypes": "Video",
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": 3}},
			"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "Hls"}, {"Format": "vtt", "Method": "External"}},
		},
	}, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, response, http.StatusOK)
	var negotiated struct {
		PlayID       string `json:"PlaySessionId"`
		MediaSources []struct {
			Master   string                        `json:"TranscodingUrl"`
			External *nativeHLSExternalTextViewDTO `json:"GobyNativeHLSExternalText"`
			Recovery *hlsStartupRecoveryDTO        `json:"GobyNativeHLSStartupRecovery"`
		}
	}
	if err := json.Unmarshal(response.body, &negotiated); err != nil || negotiated.PlayID == "" || len(negotiated.MediaSources) != 1 {
		t.Fatal("playback negotiation did not publish the source")
	}
	source := negotiated.MediaSources[0]
	master := hlsHTTPURL(t, source.Master, h.accounts.viewer.headers.Get("X-Emby-Token"))
	attempt := hlsStartupHTTPAttempt{playID: negotiated.PlayID, master: source.Master,
		hlsID: master.Query().Get("GobyHlsId"), id: master.Query().Get(hlsStartupAttemptQuery)}
	if source.External == nil || len(source.External.Tracks) == 0 {
		t.Fatal("the fixture did not negotiate the independent native text view")
	}
	for _, track := range source.External.Tracks {
		if strings.Contains(track.DeliveryURL, hlsStartupAttemptQuery) {
			t.Fatal("a text URL carried the media startup attempt")
		}
	}
	if optedIn {
		if source.Recovery == nil || !validHLSStartupID(attempt.id) || !validHLSStartupID(attempt.hlsID) {
			t.Fatal("eligible negotiation did not issue a bounded recovery attempt")
		}
		attempt.claim = source.Recovery.ClaimURL
		if attempt.claim != "/emby/Videos/"+h.item.ID+"/hls2/"+attempt.hlsID+"/startup-recovery/"+attempt.id {
			t.Fatal("invalid or credential-bearing claim address")
		}
	} else if source.Recovery != nil || attempt.id != "" {
		t.Fatal("negotiation without the capability changed its wire contract")
	}
	parent := h.request(t, http.MethodGet, attempt.master, nil, nil)
	expectHLSHTTPStatus(t, parent, http.StatusOK)
	children := hlsHTTPManifestChildren(parent.body)
	if len(children) != 1 || strings.Contains(string(parent.body), "#EXT-X-MEDIA:") {
		t.Fatal("the opt-in must retain a single A/V rendition")
	}
	primary := hlsHTTPURL(t, children[0], h.accounts.viewer.headers.Get("X-Emby-Token"))
	if primary.Path != "/emby/Videos/"+h.item.ID+"/hls2/"+attempt.hlsID+"/main.m3u8" ||
		primary.Query().Get(hlsStartupAttemptQuery) != attempt.id || primary.Query().Get("GobyHlsProducerId") != "" {
		t.Fatal("the master did not bind the attempt only to its unbound primary playlist")
	}
	attempt.playlist = children[0]
	return attempt
}

func assertHLSStartupJobs(t *testing.T, h *hlsHTTPFixture, playID string, expected int) {
	t.Helper()
	var found int
	if err := h.f.pool.QueryRow(h.f.ctx, "SELECT count(*) FROM encoding_jobs WHERE play_session_id=$1", playID).Scan(&found); err != nil || found != expected {
		t.Fatalf("startup had %d durable jobs, want %d: %v", found, expected, err)
	}
}

func expectHLSStartupClaim(t *testing.T, h *hlsHTTPFixture, attempt hlsStartupHTTPAttempt, status int) {
	t.Helper()
	response := h.request(t, http.MethodPost, attempt.claim, nil, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, response, status)
	if response.header.Get("Cache-Control") != "no-store" {
		t.Fatal("a claim response was cacheable")
	}
	if status == http.StatusOK {
		var grant map[string]int
		if err := json.Unmarshal(response.body, &grant); err != nil || len(grant) != 1 || grant["RetryAfterMs"] != 1000 {
			t.Fatal("the claim grant did not use the fixed response contract")
		}
	}
}

func TestHTTPHLSStartupRecoveryOneClaimAndOriginalMedia(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	runtime := h.f.app.hls
	untagged := hlsStartupHTTPNegotiation(t, h, false, 0)
	attempt := hlsStartupHTTPNegotiation(t, h, true, 3*media.TicksPerSecond)
	if attempt.hlsID != untagged.hlsID || attempt.playID != untagged.playID {
		t.Fatal("the fixture did not reuse the registered whole producer")
	}
	jobs := &hlsSegmentFailureJobs{hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout, fail: hlsAccountingTimeoutFailure()}
	runtime.mu.Lock()
	runtime.manager = jobs
	runtime.mu.Unlock()

	expectHLSHTTPStatus(t, h.request(t, http.MethodHead, attempt.playlist, nil, nil), http.StatusOK)
	expectHLSStartupClaim(t, h, attempt, http.StatusNotFound)
	assertHLSStartupJobs(t, h, attempt.playID, 0)
	if len(runtime.slots) != 0 || jobs.attempts.Load() != 0 {
		t.Fatal("HEAD or a premature claim performed work")
	}
	failure := h.request(t, http.MethodGet, attempt.playlist, nil, nil)
	expectHLSHTTPStatus(t, failure, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, failure, "1")
	if strings.HasPrefix(string(failure.body), "#EXTM3U") || !jobs.accountingOptIn.Load() {
		t.Fatal("clean accounting timeout delivered media or did not use the bounded wait")
	}
	assertHLSStartupJobs(t, h, attempt.playID, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, attempt.claim, nil, nil), http.StatusUnauthorized)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, attempt.claim, nil, h.accounts.second.headers), http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, attempt.claim+"?unexpected=1", nil, h.accounts.viewer.headers), http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, attempt.claim, map[string]any{}, h.accounts.viewer.headers), http.StatusNotFound)
	expectHLSStartupClaim(t, h, attempt, http.StatusOK)
	expectHLSStartupClaim(t, h, attempt, http.StatusNotFound)
	assertHLSStartupJobs(t, h, attempt.playID, 0)
	if jobs.attempts.Load() != 1 {
		t.Fatal("claim attempted transcoder admission")
	}
	gate := h.f.app.playbackPolicyGate()
	gate.mu.Lock()
	var untouched bool
	for _, lease := range gate.leases {
		if lease.scope.PlaySessionID == attempt.playID {
			untouched = lease.refs == 0 && !lease.delivered && !lease.complete && !lease.failed
		}
	}
	gate.mu.Unlock()
	if !untouched {
		t.Fatal("the timeout/claim changed the pre-delivery policy lease")
	}
	parent := h.request(t, http.MethodGet, attempt.master, nil, nil)
	expectHLSHTTPStatus(t, parent, http.StatusOK)
	if children := hlsHTTPManifestChildren(parent.body); len(children) != 1 || children[0] != attempt.playlist {
		t.Fatal("a successful claim rewrote the retry media URL")
	}
	list := h.request(t, http.MethodGet, attempt.playlist, nil, nil)
	expectHLSHTTPStatus(t, list, http.StatusOK)
	children := hlsHTTPManifestChildren(list.body)
	if !strings.Contains(string(list.body), "#EXT-X-START:TIME-OFFSET=3.0000000,PRECISE=YES") || len(children) == 0 ||
		strings.Contains(string(list.body), hlsStartupAttemptQuery) || !strings.Contains(children[0], "GobyHlsProducerId=") {
		t.Fatal("retry changed source positioning or forwarded the attempt to a producer artifact")
	}
	segment := h.request(t, http.MethodGet, children[0], nil, nil)
	expectHLSHTTPStatus(t, segment, http.StatusOK)
	if len(segment.body) <= 188 || segment.body[0] != 0x47 || jobs.attempts.Load() != 2 {
		t.Fatal("the normal original-address retry did not deliver genuine MPEG-TS")
	}
	assertHLSStartupJobs(t, h, attempt.playID, 1)
}

type hlsStartupFailureJobs struct {
	*hlsSegmentFailureJobs
}

func (jobs *hlsStartupFailureJobs) Ensure(_ context.Context, _ transcode.Spec, source *os.File) (transcode.Record, error) {
	jobs.attempts.Add(1)
	if err := source.Close(); err != nil {
		return transcode.Record{}, err
	}
	return transcode.Record{}, jobs.err
}

func TestHTTPHLSStartupRecoveryNegativeBoundaries(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	runtime := h.f.app.hls
	jobs := &hlsStartupFailureJobs{&hlsSegmentFailureJobs{hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout}}
	runtime.mu.Lock()
	runtime.manager = jobs
	runtime.mu.Unlock()
	initial := hlsStartupHTTPNegotiation(t, h, true, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, initial.playlist, nil, nil), http.StatusServiceUnavailable)
	replacement := hlsStartupHTTPNegotiation(t, h, true, 3*media.TicksPerSecond)
	if initial.playID != replacement.playID || initial.hlsID != replacement.hlsID || initial.id == replacement.id {
		t.Fatal("explicit renegotiation did not replace the attempt within the same registration")
	}
	expectHLSStartupClaim(t, h, initial, http.StatusNotFound)
	expectHLSStartupClaim(t, h, replacement, http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, initial.playlist, nil, nil), http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, initial.master, nil, nil), http.StatusNotFound)
	if jobs.attempts.Load() != 1 {
		t.Fatal("an obsolete attempt reached admission")
	}

	// The cache accounting result on the legacy alias must not arm a claim,
	// even when all other query parameters were copied from the exact URL.
	alias, err := url.Parse(replacement.playlist)
	if err != nil {
		t.Fatal("invalid fixture playlist")
	}
	alias.Path = "/emby/Videos/" + h.item.ID + "/main.m3u8"
	legacy := h.request(t, http.MethodGet, alias.String(), nil, nil)
	expectHLSHTTPStatus(t, legacy, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, legacy, "1")
	expectHLSStartupClaim(t, h, replacement, http.StatusNotFound)

	prepared := hlsStartupHTTPNegotiation(t, h, true, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, prepared.playlist, nil, nil), http.StatusServiceUnavailable)
	expectHLSStartupClaim(t, h, prepared, http.StatusOK)
	second := h.request(t, http.MethodGet, prepared.playlist, nil, nil)
	expectHLSHTTPStatus(t, second, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, second, "1")
	expectHLSStartupClaim(t, h, prepared, http.StatusNotFound)
	assertHLSStartupJobs(t, h, prepared.playID, 0)

	revoked := hlsStartupHTTPNegotiation(t, h, true, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, revoked.playlist, nil, nil), http.StatusServiceUnavailable)
	h.policy(t, false)
	expectHLSStartupClaim(t, h, revoked, http.StatusForbidden)
	h.policy(t, true)

	stopped := hlsStartupHTTPNegotiation(t, h, true, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, stopped.playlist, nil, nil), http.StatusServiceUnavailable)
	expectHLSStartupClaim(t, h, stopped, http.StatusOK)
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
		"PlaySessionId": stopped.playID, "ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PositionTicks": 0,
	}, h.accounts.viewer.headers), http.StatusNoContent)
	expectHLSStartupClaim(t, h, stopped, http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, stopped.master, nil, nil), http.StatusNotFound)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, stopped.playlist, nil, nil), http.StatusNotFound)
	assertHLSStartupJobs(t, h, stopped.playID, 0)
	if jobs.attempts.Load() != 6 {
		t.Fatal("a rejected claim or stopped URL performed admission")
	}

	for _, failure := range []error{transcode.ErrOutputUnavailable, errors.Join(transcode.ErrCacheAccountingWaitTimeout, media.ErrProcessRetirementUnknown)} {
		generic := hlsStartupHTTPNegotiation(t, h, true, 0)
		jobs := &hlsSegmentFailureJobs{hlsJobs: jobs, err: failure, fail: hlsAccountingTimeoutFailure()}
		runtime.mu.Lock()
		runtime.manager = jobs
		runtime.mu.Unlock()
		unavailable := h.request(t, http.MethodGet, generic.playlist, nil, nil)
		expectHLSHTTPStatus(t, unavailable, http.StatusServiceUnavailable)
		requireHLSAccountingWaitHeader(t, unavailable, "")
		expectHLSStartupClaim(t, h, generic, http.StatusNotFound)
		assertHLSStartupJobs(t, h, generic.playID, 0)
	}
}
