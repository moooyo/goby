//go:build linux

package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moooyo/goby/internal/media"
)

func TestHTTPSeekIndexYieldStartupLifecycle(t *testing.T) {
	h := newHLSHTTPFixture(t)
	cfg := h.f.cfg
	cfg.FastLibraryIngest = true
	fastIngestReopen(t, h.f, cfg)
	h.server = httptest.NewServer(h.f.handler)
	t.Cleanup(h.server.Close)

	state := func(session *hlsSession) bool {
		t.Helper()
		session.mu.Lock()
		defer session.mu.Unlock()
		return session.seekIndexStartup != nil
	}
	stop := func(session *hlsSession) {
		t.Helper()
		expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Sessions/Playing/Stopped", map[string]any{
			"ItemId": h.item.ID, "PlaySessionId": session.key.scope.PlaySessionID,
		}, h.accounts.viewer.headers), http.StatusNoContent)
		if state(session) {
			t.Fatal("Stop left a startup hint")
		}
	}
	for _, tc := range []struct {
		name       string
		isPlayback bool
		copyVideo  bool
		start      int64
	}{
		{"probe", false, true, 0},
		{"reencode", true, false, 0},
		{"resume", true, true, media.TicksPerSecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := shortHLSPilotRequest(nil, tc.start, 3, tc.copyVideo, -1)
			body["IsPlayback"] = tc.isPlayback
			_, registration := negotiateShortHLSPilot(t, h, body)
			if state(registration) {
				t.Fatal("ineligible playback registered a startup hint")
			}
			stop(registration)
		})
	}
	body := shortHLSPilotRequest(nil, 0, 3, true, -1)
	offer, session := negotiateShortHLSPilot(t, h, body)
	if session.key.plan.VideoCodec != "copy" || !state(session) {
		t.Fatal("eligible cold HLS did not register a startup hint")
	}
	otherPlan := shortHLSPilotRequest(nil, 0, 6, true, -1)
	otherPlan["CurrentPlaySessionId"] = session.key.scope.PlaySessionID
	_, alternative := negotiateShortHLSPilot(t, h, otherPlan)
	if alternative == session || alternative.key.scope != session.key.scope || !state(session) || state(alternative) {
		t.Fatal("an alternate output of the same play installed a second hint")
	}
	master := h.request(t, http.MethodGet, offer.Master, nil, nil)
	expectHLSHTTPStatus(t, master, http.StatusOK)
	variants := hlsHTTPManifestChildren(master.body)
	if len(variants) != 1 || !state(session) {
		t.Fatal("the master released the hint before first media delivery")
	}
	playlist := h.request(t, http.MethodGet, variants[0], nil, nil)
	expectHLSHTTPStatus(t, playlist, http.StatusOK)
	segments := hlsHTTPManifestChildren(playlist.body)
	if len(segments) == 0 || !state(session) {
		t.Fatal("the media playlist released the hint before first media delivery")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodHead, segments[0], nil, nil), http.StatusOK)
	if !state(session) {
		t.Fatal("HEAD cleared the startup hint")
	}
	response := h.request(t, http.MethodGet, segments[0], nil, http.Header{"Range": {"bytes=0-187"}})
	expectHLSHTTPStatus(t, response, http.StatusPartialContent)
	if len(response.body) != 188 || !bytes.HasPrefix(response.body, []byte{0x47}) || state(session) {
		t.Fatal("the first authorized TS body was missing or left a startup hint")
	}
	body["CurrentPlaySessionId"] = session.key.scope.PlaySessionID
	_, repeated := negotiateShortHLSPilot(t, h, body)
	if state(repeated) {
		t.Fatal("repeated negotiation recreated the completed hint")
	}
	stop(session)

	delete(body, "CurrentPlaySessionId")
	_, session = negotiateShortHLSPilot(t, h, body)
	if !state(session) {
		t.Fatal("a distinct cold play did not register its own hint")
	}
	stop(session)

	offer, session = negotiateShortHLSPilot(t, h, body)
	if !state(session) {
		t.Fatal("no startup hint to test policy revocation")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodPost, "/emby/Users/"+h.accounts.viewer.userID+"/Policy",
		map[string]any{"EnableMediaPlayback": false}, h.accounts.admin.headers), http.StatusOK)
	if state(session) {
		t.Fatal("committed playback revocation left a startup hint")
	}
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, offer.Master, nil, nil), http.StatusForbidden)
}

func TestHTTPSeekIndexYieldDisabledWhenFastIngestOff(t *testing.T) {
	h := newHLSHTTPFixture(t)
	cfg := h.f.cfg
	cfg.FastLibraryIngest = false
	fastIngestReopen(t, h.f, cfg)
	h.server = httptest.NewServer(h.f.handler)
	t.Cleanup(h.server.Close)

	body := shortHLSPilotRequest(nil, 0, 3, true, -1)
	_, session := negotiateShortHLSPilot(t, h, body)
	session.mu.Lock()
	hasHint := session.seekIndexStartup != nil
	session.mu.Unlock()
	if hasHint {
		t.Fatal("fast ingest disabled still registered a seek-index startup hint")
	}
}
