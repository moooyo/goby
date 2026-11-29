//go:build linux

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/diagnostics"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func requireHLSAccountingWaitHeader(t *testing.T, response hlsHTTPResponse, want string) {
	t.Helper()
	if response.header.Get("Retry-After") != want {
		t.Fatalf("Retry-After = %q, want %q", response.header.Get("Retry-After"), want)
	}
}

func TestHTTPHLSAccountingWaitSegmentRetentionAndStop(t *testing.T) {
	h := newHLSHTTPFixture(t)
	app, runtime := h.f.app, h.f.app.hls
	var output hlsSegmentFailureLog
	app.log = slog.New(diagnostics.NewHandler(nil, slog.NewJSONHandler(&output, nil)))
	if _, err := h.f.pool.Exec(h.f.ctx, `UPDATE users SET policy = jsonb_set(policy,'{SimultaneousStreamLimit}','1'::jsonb) WHERE id = $1`, h.accounts.viewer.userID); err != nil {
		t.Fatal(err)
	}
	manager := runtime.manager
	newFailure := func(err error) *hlsSegmentFailureJobs {
		jobs := &hlsSegmentFailureJobs{hlsJobs: manager, err: err, fail: hlsAccountingTimeoutFailure()}
		runtime.mu.Lock()
		runtime.manager = jobs
		runtime.mu.Unlock()
		return jobs
	}
	const route = "GET /emby/Videos/{Id}/hls1/{PlaylistId}/{SegmentFile}"
	jobs := newFailure(transcode.ErrCacheAccountingWaitTimeout)
	first := h.graph(t, h.accounts.viewer, 0)
	second := h.graph(t, h.accounts.second, 0) // Same account, different device.
	response := h.request(t, http.MethodGet, first.children[0], nil, nil)
	assertHLSSegmentFailure(t, &output, response, route, "hls_cache_accounting", "accounting_pending", "hls_unavailable", "")
	requireHLSAccountingWaitHeader(t, response, "1")
	if !jobs.accountingOptIn.Load() {
		t.Fatal("hls1 producer did not opt in to accounting wait")
	}
	gate := app.playbackPolicyGate()
	gate.mu.Lock()
	idle := false
	for _, lease := range gate.leases {
		if lease.scope.PlaySessionID == first.playID && lease.refs == 0 && !lease.delivered && !lease.complete && !lease.failed && lease.timer != nil {
			idle = true
		}
	}
	gate.mu.Unlock()
	if !idle {
		t.Fatal("retryable admission kept a request reference, waived quota, or claimed delivery")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, second.children[0], nil, nil), http.StatusTooManyRequests)
	if jobs.attempts.Load() != 1 {
		t.Fatal("quota-rejected playback reached the producer")
	}
	response = h.request(t, http.MethodGet, first.children[0], nil, nil)
	expectHLSHTTPStatus(t, response, http.StatusOK)
	assertNoHLSSegmentFailure(t, &output, response.header.Get("X-Request-Id"))
	if jobs.attempts.Load() != 2 || len(response.body) <= 188 || response.body[0] != 0x47 {
		t.Fatal("same URL did not return real MPEG-TS through one new producer")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
		"PlaySessionId": first.playID, "ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PositionTicks": 0,
	}, h.accounts.viewer.headers), http.StatusNoContent)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, first.children[0], nil, nil), http.StatusNotFound)

	// A mixed result must take the hard cleanup path even when its diagnostic
	// still points to cache accounting.
	jobs = newFailure(errors.Join(transcode.ErrCacheAccountingWaitTimeout, media.ErrProcessRetirementUnknown))
	mixed := h.request(t, http.MethodGet, second.children[0], nil, nil)
	assertHLSSegmentFailure(t, &output, mixed, route, "hls_cache_accounting", "accounting_pending", "hls_unavailable", "")
	requireHLSAccountingWaitHeader(t, mixed, "")
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, second.children[0], nil, nil), http.StatusNotFound)
	if jobs.attempts.Load() != 1 {
		t.Fatal("mixed retirement failure retained the old HLS address")
	}

	jobs = newFailure(transcode.ErrCacheAccountingWaitTimeout)
	prepared := h.graph(t, h.accounts.viewer, 0)
	response = h.request(t, http.MethodGet, prepared.children[0], nil, nil)
	expectHLSHTTPStatus(t, response, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, response, "1")
	stopped := h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
		"PlaySessionId": prepared.playID, "ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PositionTicks": 0,
	}, h.accounts.viewer.headers)
	if stopped.status != http.StatusNoContent {
		var envelope struct{ ResponseStatus struct{ ErrorCode string } }
		_ = json.Unmarshal(stopped.body, &envelope)
		t.Fatalf("prepared Stop returned %d (%s)", stopped.status, envelope.ResponseStatus.ErrorCode)
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, prepared.children[0], nil, nil), http.StatusNotFound)
	if jobs.attempts.Load() != 1 {
		t.Fatal("a prepared playback was admitted after Stop")
	}

	jobs = newFailure(transcode.ErrCacheAccountingWaitTimeout)
	expired := h.graph(t, h.accounts.viewer, 0)
	var expireErr error
	jobs.beforeFailure = func() {
		_, expireErr = h.f.pool.Exec(h.f.ctx, "UPDATE play_sessions SET expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", expired.playID)
	}
	response = h.request(t, http.MethodGet, expired.children[0], nil, nil)
	if expireErr != nil {
		t.Fatal(expireErr)
	}
	expectHLSHTTPStatus(t, response, http.StatusNotFound)
	requireHLSAccountingWaitHeader(t, response, "")
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, expired.children[0], nil, nil), http.StatusNotFound)
	gate.mu.Lock()
	for _, lease := range gate.leases {
		if lease.scope.PlaySessionID == expired.playID {
			gate.mu.Unlock()
			t.Fatal("an expired playback kept its media policy lease")
		}
	}
	gate.mu.Unlock()
}

func TestHTTPHLSAccountingWaitGeneratedPlaylistRetainsOnlyUnboundRequest(t *testing.T) {
	fixture := newHLSSubtitleExtractionHTTPFixture(t)
	h := fixture.h
	app, runtime := h.f.app, h.f.app.hls
	var output hlsSegmentFailureLog
	app.log = slog.New(diagnostics.NewHandler(nil, slog.NewJSONHandler(&output, nil)))
	prepared := h.request(t, http.MethodPost, "/emby/Items/"+h.item.ID+"/PlaybackInfo", map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": false, "SubtitleStreamIndex": -1,
		"DeviceProfile": map[string]any{
			"DeclaredFeatures":    []string{playback.NativeHLSExternalTextFeature},
			"SupportedMediaTypes": "Video",
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": 3}},
			"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "Hls"}, {"Format": "vtt", "Method": "External"}},
		},
	}, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, prepared, http.StatusOK)
	var negotiation struct {
		PlayID       string `json:"PlaySessionId"`
		MediaSources []struct {
			Master   string                        `json:"TranscodingUrl"`
			External *nativeHLSExternalTextViewDTO `json:"GobyNativeHLSExternalText"`
		}
	}
	if json.Unmarshal(prepared.body, &negotiation) != nil || negotiation.PlayID == "" || len(negotiation.MediaSources) != 1 ||
		negotiation.MediaSources[0].Master == "" || negotiation.MediaSources[0].External == nil {
		t.Fatal("native generated TS negotiation did not succeed")
	}
	master := h.request(t, http.MethodGet, negotiation.MediaSources[0].Master, nil, nil)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	children := hlsHTTPManifestChildren(master.body)
	if len(children) != 1 || !strings.Contains(children[0], "/hls2/") {
		t.Fatal("expected a genuine generated media playlist")
	}
	jobs := &hlsSegmentFailureJobs{hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout, fail: hlsAccountingTimeoutFailure()}
	runtime.mu.Lock()
	runtime.manager = jobs
	runtime.mu.Unlock()
	playlist := children[0]
	expectHLSHTTPStatus(t, h.request(t, http.MethodHead, playlist, nil, nil), http.StatusOK)
	if jobs.attempts.Load() != 0 {
		t.Fatal("generated HEAD unexpectedly admitted a producer")
	}
	unbound, err := url.Parse(playlist)
	if err != nil {
		t.Fatal(err)
	}
	unbound.Path = strings.TrimSuffix(unbound.Path, "main.m3u8") + "segment-000000.ts"
	assertUnboundInert := func() {
		t.Helper()
		response := h.request(t, http.MethodGet, unbound.String(), nil, nil)
		expectHLSHTTPStatus(t, response, http.StatusNotFound)
		requireHLSAccountingWaitHeader(t, response, "")
	}
	assertUnboundInert()
	if jobs.attempts.Load() != 0 {
		t.Fatal("an unbound segment started playlist admission")
	}
	failure := h.request(t, http.MethodGet, playlist, nil, nil)
	assertHLSSegmentFailure(t, &output, failure, "GET /emby/Videos/{Id}/hls2/{PlaylistId}/{Artifact}", "hls_cache_accounting", "accounting_pending", "hls_unavailable", "")
	requireHLSAccountingWaitHeader(t, failure, "1")
	assertUnboundInert()
	if jobs.attempts.Load() != 1 || !jobs.accountingOptIn.Load() {
		t.Fatal("only the unbound playlist should opt in to accounting wait")
	}
	list := h.request(t, http.MethodGet, playlist, nil, nil)
	expectHLSHTTPStatus(t, list, http.StatusOK)
	segments := hlsHTTPManifestChildren(list.body)
	if len(segments) == 0 || !strings.Contains(segments[0], "GobyHlsProducerId=") || jobs.attempts.Load() != 2 {
		t.Fatal("same-URL playlist retry did not publish an actual bound producer")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, segments[0], nil, nil), http.StatusOK)
	stop := "/emby/Videos/ActiveEncodings?" + url.Values{"DeviceId": {h.accounts.viewer.deviceID}, "PlaySessionId": {negotiation.PlayID}}.Encode()
	expectHLSHTTPStatus(t, h.request(t, http.MethodDelete, stop, nil, h.accounts.viewer.headers), http.StatusNoContent)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, segments[0], nil, nil), http.StatusNotFound)
	if jobs.attempts.Load() != 2 {
		t.Fatal("an immutable generated artifact admitted a replacement producer")
	}
}

func TestHTTPHLSAccountingWaitSubtitleProofKeepsMediaPlaylist(t *testing.T) {
	fixture := newHLSSubtitleExtractionHTTPFixture(t)
	h := fixture.h
	query := url.Values{"api_key": {h.accounts.viewer.headers.Get("X-Emby-Token")}, "DeviceId": {h.accounts.viewer.deviceID},
		"PlaySessionId": {fixture.playID}, "MediaSourceId": {media.SourceID(h.item.ID)},
		"SegmentContainer": {"ts"}, "VideoCodec": {"h264"}, "AudioCodec": {"aac"}, "SegmentLength": {"3"},
		"AllowVideoStreamCopy": {"false"}, "SubtitleStreamIndex": {strconv.Itoa(fixture.indexes[0])}, "ManifestSubtitles": {"vtt"}}
	master := h.request(t, http.MethodGet, "/emby/Videos/"+h.item.ID+"/master.m3u8?"+query.Encode(), nil, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	tracks, variants := hlsSubtitleRenditionURLs(t, master.body), hlsHTTPManifestChildren(master.body)
	if len(tracks) == 0 || len(variants) != 1 || !strings.Contains(variants[0], "/hls2/") {
		t.Fatal("the fixture did not publish an unbound TS media and subtitle playlist")
	}
	runtime := h.f.app.hls
	jobs := &hlsSegmentFailureJobs{hlsJobs: runtime.manager, err: transcode.ErrCacheAccountingWaitTimeout, fail: hlsAccountingTimeoutFailure()}
	runtime.mu.Lock()
	runtime.manager = jobs
	runtime.mu.Unlock()
	response := h.request(t, http.MethodGet, tracks[0], nil, nil)
	expectHLSHTTPStatus(t, response, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, response, "1")
	if !jobs.accountingOptIn.Load() || jobs.attempts.Load() != 1 {
		t.Fatal("subtitle clock proof did not use the bounded media producer admission")
	}
	list := h.request(t, http.MethodGet, variants[0], nil, nil)
	expectHLSHTTPStatus(t, list, http.StatusOK)
	segments := hlsHTTPManifestChildren(list.body)
	if len(segments) == 0 || !strings.Contains(segments[0], "GobyHlsProducerId=") || jobs.attempts.Load() != 2 {
		t.Fatal("the initial subtitle timeout prevented publication by the shared media producer")
	}
}

func TestHLSAccountingWaitResultFencedAfterSupersession(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &hlsSession{ctx: ctx, admissionRevision: 2}
	pending := &hlsAdmission{revision: 1, err: transcode.ErrCacheAccountingWaitTimeout}
	if _, err := pending.admissionResult(context.Background(), session, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("obsolete accounting wait result remained retryable: %v", err)
	}
	cancel()
	if _, err := pending.admissionResult(context.Background(), session, nil); !errors.Is(err, transcode.ErrJobNotFound) {
		t.Fatalf("stopped accounting wait result remained retryable: %v", err)
	}
}

func TestHLSAccountingWaitRechecksRevisionAfterLoanClose(t *testing.T) {
	session := &hlsSession{ctx: context.Background(), admissionRevision: 1}
	lease := &mediaPolicyLease{ctx: context.Background()}
	request := context.Background()
	work, cancel := context.WithCancel(context.WithValue(request, mediaPolicyLeaseContextKey{}, lease))
	defer cancel()
	file := hlsRuntimeInput(t)
	s := &Server{}
	// Force a committed-demand revision change at the actual loan close
	// boundary. The loan also cancels its own context, but not the request.
	loan := &hlsPlaybackSource{file: file, cancel: func() {
		session.admissionRevision++
		cancel()
	}}
	err, keep := s.closeHLSAccountingWaitLoan(work, request, session, loan, hlsAccountingTimeout{revision: 1}, nil)
	if err != errHLSAccountingSuperseded || !keep {
		t.Fatalf("superseded request advertised retry or retired current demand: %v, keep=%t", err, keep)
	}
	if _, err := file.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("the obsolete request did not close its loan: %v", err)
	}
}
