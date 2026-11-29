//go:build linux

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

type hlsStartupRaceRequestKey struct{}

func hlsStartupRaceBody(start int64) map[string]any {
	return map[string]any{
		"IsPlayback": true, "EnableDirectPlay": false, "EnableDirectStream": false, "EnableTranscoding": true,
		"AllowVideoStreamCopy": false, "SubtitleStreamIndex": -1, "StartTimeTicks": start,
		"DeviceProfile": map[string]any{
			"DeclaredFeatures":    []string{playback.NativeHLSExternalTextFeature, nativeHLSStartupRecoveryFeature},
			"SupportedMediaTypes": "Video",
			"TranscodingProfiles": []map[string]any{{"Type": "Video", "Container": "ts", "Protocol": "hls", "VideoCodec": "h264", "AudioCodec": "aac", "ManifestSubtitles": "vtt", "SegmentLength": 3}},
			"SubtitleProfiles":    []map[string]any{{"Format": "vtt", "Method": "Hls"}, {"Format": "vtt", "Method": "External"}},
		},
	}
}

func awaitHLSStartupRace[T any](t *testing.T, ch <-chan T, step string) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", step)
		var zero T
		return zero
	}
}

func startHLSStartupRaceRequest(t *testing.T, h *hlsHTTPFixture, ctx context.Context, method, target string, body map[string]any) <-chan hlsHTTPResponse {
	t.Helper()
	var input *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		input = bytes.NewReader(encoded)
	} else {
		input = bytes.NewReader(nil)
	}
	ctx, cancel := context.WithCancel(ctx)
	request := httptest.NewRequestWithContext(ctx, method, target, input)
	request.RemoteAddr = "127.0.0.1:12345"
	if body != nil {
		request.Header = h.accounts.viewer.headers.Clone()
		request.Header.Set("Content-Type", "application/json")
	}
	result := make(chan hlsHTTPResponse, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer cancel()
		response := httptest.NewRecorder()
		h.f.handler.ServeHTTP(response, request)
		result <- hlsHTTPResponse{status: response.Code, header: response.Header(), body: response.Body.Bytes()}
	}()
	t.Cleanup(func() {
		cancel()
		awaitHLSStartupRace(t, done, "HTTP request cleanup")
	})
	return result
}

func expectSupersededHLSStartupNegotiation(t *testing.T, response hlsHTTPResponse) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(response.body, &envelope); err != nil {
		t.Fatal("superseded PlaybackInfo did not return JSON")
	}
	_, hasSources := envelope["MediaSources"]
	if response.status != http.StatusConflict || hasSources {
		t.Fatalf("superseded PlaybackInfo status = %d, has MediaSources = %t; want 409 with no source", response.status, hasSources)
	}
	if response.header.Get("Cache-Control") != "no-store" {
		t.Fatal("the superseded playback response was cacheable")
	}
	var status struct{ ErrorCode string }
	if err := json.Unmarshal(envelope["ResponseStatus"], &status); err != nil || status.ErrorCode != "playback_negotiation_superseded" {
		t.Fatal("superseded PlaybackInfo did not report the negotiation conflict")
	}
	if strings.Contains(string(response.body), "master.m3u8") || strings.Contains(string(response.body), "api_key") {
		t.Fatal("superseded PlaybackInfo disclosed a media URL")
	}
}

func TestHTTPHLSSupersededStartupNegotiationHasNoMediaURL(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	runtime := h.f.app.hls
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	verify := runtime.verify
	runtime.verify = func(ctx context.Context, principal identity.Principal, scope transcode.Scope, stamp string, plan transcode.Plan) (*os.File, library.MediaFile, error) {
		if ctx.Value(hlsStartupRaceRequestKey{}) != nil {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, library.MediaFile{}, ctx.Err()
			}
		}
		return verify(ctx, principal, scope, stamp, plan)
	}
	ctx := context.WithValue(h.f.ctx, hlsStartupRaceRequestKey{}, true)
	target := "/emby/Items/" + h.item.ID + "/PlaybackInfo"
	old := startHLSStartupRaceRequest(t, h, ctx, http.MethodPost, target, hlsStartupRaceBody(0))
	awaitHLSStartupRace(t, entered, "older negotiation's source verification")
	current := hlsStartupHTTPNegotiation(t, h, true, 3*media.TicksPerSecond)
	unblock()
	expectSupersededHLSStartupNegotiation(t, awaitHLSStartupRace(t, old, "superseded negotiation response"))
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, current.master, nil, nil), http.StatusOK)
	assertHLSStartupJobs(t, h, current.playID, 0)

	// The same opt-in still gets its ordinary HLS URL once playback is no
	// longer Prepared, but must not be offered a recovery receipt.
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing", map[string]any{
		"PlaySessionId": current.playID, "ItemId": h.item.ID, "MediaSourceId": media.SourceID(h.item.ID), "PositionTicks": 0,
	}, h.accounts.viewer.headers), http.StatusNoContent)
	ineligible := h.request(t, http.MethodPost, target, hlsStartupRaceBody(0), h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, ineligible, http.StatusOK)
	var response struct {
		PlayID       string `json:"PlaySessionId"`
		MediaSources []struct {
			SupportsTranscoding bool
			Master              string                 `json:"TranscodingUrl"`
			Recovery            *hlsStartupRecoveryDTO `json:"GobyNativeHLSStartupRecovery"`
		}
	}
	if err := json.Unmarshal(ineligible.body, &response); err != nil || len(response.MediaSources) != 1 || response.PlayID != current.playID {
		t.Fatal("the ineligible negotiation did not keep its playback scope and media source")
	}
	source := response.MediaSources[0]
	if !source.SupportsTranscoding || source.Master == "" || source.Recovery != nil || strings.Contains(source.Master, hlsStartupAttemptQuery) {
		t.Fatal("the current ineligible negotiation did not return its ordinary untagged media URL")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, source.Master, nil, nil), http.StatusOK)
}

func TestHTTPHLSNoRegistrationNegotiationSupersedesPendingStartup(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	app, runtime := h.f.app, h.f.app.hls
	cfg := app.cfg.Transcoding
	cfg.Hardware = transcode.Hardware{Decode: "software", Encode: "vaapi", Device: "/dev/dri/renderD128"}
	app.managedHardware = newManagedHardwareInventoryWithInspector(cfg, func(string) (managedHardwareIdentity, string) {
		return managedHardwareTestIdentity(20), ""
	})
	installHardwareEncodingRouteProbe(t, app)

	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	probe := app.hardwareEncoding.probe
	app.hardwareEncoding.probe = func(ctx context.Context, ffmpeg, ffprobe string, request media.HardwareEncodingRequest) (media.HardwareEncodingResult, error) {
		close(entered)
		select {
		case <-release:
		case <-ctx.Done():
			return media.HardwareEncodingResult{}, ctx.Err()
		}
		// Use the controlled rejection and normal software fallback, so no
		// physical device is required to publish an otherwise eligible offer.
		return probe(ctx, ffmpeg, ffprobe, request)
	}
	snapshot := app.currentSettingsSnapshot()
	snapshot.HardwareSelection = app.managedHardware.defaultSelection()
	ctx := context.WithValue(h.f.ctx, settingsSnapshotContextKey{}, snapshot)
	target := "/emby/Items/" + h.item.ID + "/PlaybackInfo"
	old := startHLSStartupRaceRequest(t, h, ctx, http.MethodPost, target, hlsStartupRaceBody(0))
	awaitHLSStartupRace(t, entered, "older negotiation's pre-registration hardware check")
	current := h.request(t, http.MethodPost, target, map[string]any{"IsPlayback": true, "EnableTranscoding": false, "SubtitleStreamIndex": -1}, h.accounts.viewer.headers)
	expectHLSHTTPStatus(t, current, http.StatusOK)
	var response struct {
		PlayID       string `json:"PlaySessionId"`
		MediaSources []struct {
			SupportsDirectPlay bool
			Master             string `json:"TranscodingUrl"`
		}
	}
	if err := json.Unmarshal(current.body, &response); err != nil || len(response.MediaSources) != 1 || response.PlayID == "" ||
		!response.MediaSources[0].SupportsDirectPlay || response.MediaSources[0].Master != "" {
		t.Fatal("the newer negotiation did not publish its ordinary non-HLS answer")
	}
	runtime.mu.Lock()
	registrations := len(runtime.sessions)
	runtime.mu.Unlock()
	if registrations != 0 {
		t.Fatal("the newer answer unexpectedly left an HLS registration")
	}
	unblock()
	expectSupersededHLSStartupNegotiation(t, awaitHLSStartupRace(t, old, "negotiation superseded by direct playback"))
	fresh := hlsStartupHTTPNegotiation(t, h, true, 0)
	if fresh.playID != response.PlayID {
		t.Fatal("the fresh negotiation did not reuse the prepared playback scope")
	}
	assertHLSStartupJobs(t, h, fresh.playID, 0)
}

type hlsStartupRaceJobs struct {
	hlsJobs
	entered, release chan struct{}
	cancelled        chan hlsRuntimeOpenCall
	attempts         atomic.Int32
}

const obsoleteHLSStartupRaceJob = "0123456789abcdef0123456789abcdef"

func (jobs *hlsStartupRaceJobs) Ensure(_ context.Context, _ transcode.Spec, source *os.File) (transcode.Record, error) {
	if err := source.Close(); err != nil {
		return transcode.Record{}, err
	}
	if jobs.attempts.Add(1) == 1 {
		close(jobs.entered)
		// Simulate an Ensure completion that still reports a record despite
		// cancellation. Do not let the old worker finish before replacement.
		<-jobs.release
		return transcode.Record{ID: obsoleteHLSStartupRaceJob}, transcode.ErrPersistence
	}
	return transcode.Record{}, transcode.ErrCacheAccountingWaitTimeout
}

func (jobs *hlsStartupRaceJobs) CancelJob(id string, scope transcode.Scope) error {
	if id == obsoleteHLSStartupRaceJob {
		jobs.cancelled <- hlsRuntimeOpenCall{id: id, scope: scope}
		return nil
	}
	return jobs.hlsJobs.CancelJob(id, scope)
}

func TestHTTPHLSObsoleteStartupRecordDoesNotPoisonReplacementReceipt(t *testing.T) {
	h := newHLSHTTPFixture(t)
	newHLSEmbeddedTextSource(t, h, t.TempDir())
	runtime := h.f.app.hls
	runtime.mu.Lock()
	jobs := &hlsStartupRaceJobs{hlsJobs: runtime.manager, entered: make(chan struct{}), release: make(chan struct{}), cancelled: make(chan hlsRuntimeOpenCall, 1)}
	runtime.manager = jobs
	runtime.mu.Unlock()
	unblock := sync.OnceFunc(func() { close(jobs.release) })
	defer unblock()

	old := hlsStartupHTTPNegotiation(t, h, true, 0)
	request := startHLSStartupRaceRequest(t, h, h.f.ctx, http.MethodGet, old.playlist, nil)
	awaitHLSStartupRace(t, jobs.entered, "obsolete worker's Ensure")
	runtime.mu.Lock()
	session := runtime.sessions[old.hlsID]
	runtime.mu.Unlock()
	if session == nil {
		t.Fatal("the old worker did not have an HLS registration")
	}
	session.mu.Lock()
	pending := session.admission
	session.mu.Unlock()
	if pending == nil {
		t.Fatal("Ensure was not owned by a pending admission")
	}

	current := hlsStartupHTTPNegotiation(t, h, true, 3*media.TicksPerSecond)
	if current.playID != old.playID || current.hlsID != old.hlsID || current.id == old.id || pending.ctx.Err() == nil {
		t.Fatal("the replacement did not supersede the old worker on the same registration")
	}
	unblock()
	awaitHLSStartupRace(t, pending.done, "obsolete worker completion")
	cancelled := awaitHLSStartupRace(t, jobs.cancelled, "cancellation of the obsolete record")
	if cancelled.id != obsoleteHLSStartupRaceJob || cancelled.scope != session.key.scope {
		t.Fatal("late worker result did not fence its exact record")
	}
	expectHLSHTTPStatus(t, awaitHLSStartupRace(t, request, "obsolete playlist response"), http.StatusNotFound)
	expectHLSStartupClaim(t, h, old, http.StatusNotFound)
	expectHLSStartupClaim(t, h, current, http.StatusNotFound)

	response := h.request(t, http.MethodGet, current.playlist, nil, nil)
	expectHLSHTTPStatus(t, response, http.StatusServiceUnavailable)
	requireHLSAccountingWaitHeader(t, response, "1")
	expectHLSStartupClaim(t, h, current, http.StatusOK)
	expectHLSStartupClaim(t, h, current, http.StatusNotFound)
	if jobs.attempts.Load() != 2 {
		t.Fatal("a claim or obsolete playlist triggered another admission")
	}
	assertHLSStartupJobs(t, h, current.playID, 0)
}
