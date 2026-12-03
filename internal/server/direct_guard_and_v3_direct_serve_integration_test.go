//go:build linux

package server

import (
	"bytes"
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestHTTPOriginalEventDrivenRecheckAbortsImmediatelyWithoutPollingDelay(t *testing.T) {
	if originalGuardFallbackInterval < 30*time.Second {
		t.Fatalf("originalGuardFallbackInterval = %v, want >= 30s fallback", originalGuardFallbackInterval)
	}
	fixture := newStreamHTTPFixture(t)
	target := originalRevocationSparseSource(t, fixture)
	peerID := managedHTTPCreate(t, fixture.f, fixture.cookie, csrfToken(fixture.cookie.Value), "Event Driven Peer", false)
	originalRevocationUpdateUser(t, fixture, peerID, func(input map[string]any) {
		policy := input["Policy"].(map[string]any)
		policy["EnableAllFolders"] = false
		policy["EnabledFolders"] = []string{fixture.video.libraryID, fixture.audio.libraryID}
		policy["EnableMediaPlayback"] = true
	})
	peerToken := stringValue(t, fixture.f.embyLogin(t, "Event Driven Peer", "managed-user-password"), "AccessToken")

	affected := originalRevocationOpen(t, fixture, target, fixture.token)
	peer := originalRevocationOpen(t, fixture, target, peerToken)
	defer peer.close()

	// Narrow library ACL without disabling the user or revoking their session.
	// Event-driven recheckUser must interrupt the affected stream immediately
	// rather than waiting for the 30s fallback interval.
	start := time.Now()
	originalRevocationUpdateUser(t, fixture, fixture.viewerID, func(input map[string]any) {
		policy := input["Policy"].(map[string]any)
		policy["EnableAllFolders"] = false
		policy["EnabledFolders"] = []string{fixture.audio.libraryID}
	})
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for len(fixture.f.app.streamSlots) != 1 {
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatalf("event-driven ACL revocation did not abort within 2s (active=%d)", len(fixture.f.app.streamSlots))
		}
	}
	elapsed := time.Since(start)
	t.Logf("event-driven ACL revocation aborted active direct-play stream in %v (fallback interval=%v)", elapsed, originalGuardFallbackInterval)
	originalRevocationAssertAborted(t, affected)
	originalRevocationAssertPeerActive(t, fixture, peer)
}

func TestHTTPGeneratedWindowDirectServeCachedFastPathSkipsRedirectAndEnforcesPolicy(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)
	graph := hlsGeneratedWindowHTTPPrepare(t, h, 90*media.TicksPerSecond)
	hlsGeneratedWindowHTTPLoad(t, h, &graph)

	var fastAuthCalls atomic.Int64
	origVerify := h.f.app.hls.verifyCached
	h.f.app.hls.verifyCached = func(ctx context.Context, principal identity.Principal, scope transcode.Scope, stamp string, plan transcode.Plan, hinted library.MediaFile) (library.MediaFile, error) {
		fastAuthCalls.Add(1)
		return origVerify(ctx, principal, scope, stamp, plan, hinted)
	}

	// Slot 15 was pre-materialized during manifest preparation. Logical GET must
	// serve 200 OK directly via the cached Lstat fast path without a 307 redirect.
	resp := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][15], nil, nil)
	expectHLSHTTPStatus(t, resp, http.StatusOK)
	producerID := resp.header.Get(hlsGeneratedWindowProducerHeader)
	if producerID == "" || resp.header.Get("Location") != "" || len(resp.body) == 0 || resp.body[0] != 0x47 {
		t.Fatalf("direct cached V3 logical GET invalid: producer=%q location=%q bytes=%d", producerID, resp.header.Get("Location"), len(resp.body))
	}
	if fastAuthCalls.Load() != 1 {
		t.Fatalf("cached V3 logical GET verifyCached calls = %d, want 1", fastAuthCalls.Load())
	}

	// Range requests work directly on the logical URL without a redirect round-trip.
	ranged := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][15], nil, http.Header{"Range": {"bytes=0-187"}})
	expectHLSHTTPStatus(t, ranged, http.StatusPartialContent)
	if len(ranged.body) != 188 || !bytes.Equal(ranged.body, resp.body[:188]) {
		t.Fatalf("direct cached V3 ranged GET returned %d bytes, want exact first 188 bytes", len(ranged.body))
	}
	if fastAuthCalls.Load() != 2 {
		t.Fatalf("cached V3 ranged GET verifyCached calls = %d, want 2", fastAuthCalls.Load())
	}

	// Verify no lingering redirect handoff pins were retained.
	graph.session.mu.Lock()
	binding := graph.session.windowGraph.slots[15]
	graph.session.mu.Unlock()
	if binding.redirectPins[0] != nil || !binding.redirectedUntil.IsZero() {
		t.Fatal("direct-served V3 slot retained a redirect handoff pin")
	}

	// Revoking playback permission must immediately deny cached logical GETs.
	h.policy(t, false)
	denied := hlsGeneratedWindowHTTPRequest(t, h, http.MethodGet, graph.mediaURLs[0][15], nil, nil)
	expectHLSHTTPStatus(t, denied, http.StatusForbidden)
}
