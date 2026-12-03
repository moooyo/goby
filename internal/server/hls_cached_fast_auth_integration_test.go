package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHTTPCachedHLSSegmentFastAuthSkipsSourceOpenAndEnforcesRevocationAndMutation(t *testing.T) {
	h := newHLSHTTPFixture(t)
	graph := h.graph(t, h.accounts.viewer, 0)

	// 1. Cold segment request populates the local transcode cache via the full cold path.
	cold := h.request(t, http.MethodGet, graph.children[0], nil, nil)
	expectHLSHTTPStatus(t, cold, http.StatusOK)
	if len(cold.body) == 0 {
		t.Fatal("cold HLS segment returned an empty body")
	}

	// 2. Warm cached segment GET must skip source-disk open() (warm_opens == 0,
	// handoff == 0) while performing exactly one fresh catalog authorization.
	before := hlsProfileSourceAdmissionCounters(h.f.app)
	warm := h.request(t, http.MethodGet, graph.children[0], nil, nil)
	expectHLSHTTPStatus(t, warm, http.StatusOK)
	if string(warm.body) != string(cold.body) {
		t.Fatal("cached HLS segment bytes diverged from cold segment output")
	}
	delta := hlsProfileSourceAdmissionDelta(before, hlsProfileSourceAdmissionCounters(h.f.app))
	if delta["authorizations"] != 1 || delta["warm_opens"] != 0 || delta["cold_fallbacks"] != 0 || delta["handoff_held_ns"] != 0 {
		t.Fatalf("cached HLS segment did not use single-auth Lstat fast path: %+v", delta)
	}

	// Conditional GET and HEAD on cached segment also use the fast path cleanly.
	before = hlsProfileSourceAdmissionCounters(h.f.app)
	head := h.request(t, http.MethodHead, graph.children[0], nil, nil)
	expectHLSHTTPStatus(t, head, http.StatusOK)
	delta = hlsProfileSourceAdmissionDelta(before, hlsProfileSourceAdmissionCounters(h.f.app))
	if delta["authorizations"] != 1 || delta["warm_opens"] != 0 || delta["handoff_held_ns"] != 0 {
		t.Fatalf("cached HLS HEAD did not use single-auth Lstat fast path: %+v", delta)
	}

	// 3. Policy revocation is enforced immediately on cached segments.
	h.policy(t, false)
	revoked := h.request(t, http.MethodGet, graph.children[0], nil, nil)
	expectHLSHTTPStatus(t, revoked, http.StatusForbidden)
	h.retired(t, graph)
	h.policy(t, true)

	// 4. Physical file mutation on disk (os.Chtimes) is still caught immediately
	// via warm-root Lstat on cached segments.
	graph = h.graph(t, h.accounts.viewer, 0)
	expectHLSHTTPStatus(t, h.request(t, http.MethodGet, graph.children[0], nil, nil), http.StatusOK)
	modified := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(h.path, modified, modified); err != nil {
		t.Fatalf("chtimes source: %v", err)
	}
	mutated := h.request(t, http.MethodGet, graph.children[0], nil, nil)
	expectHLSHTTPStatus(t, mutated, http.StatusServiceUnavailable)
	h.retired(t, graph)

	// 5. Replacing the file inode (os.Rename) is also caught on cached segments.
	h2 := newHLSHTTPFixture(t)
	graph2 := h2.graph(t, h2.accounts.viewer, 0)
	expectHLSHTTPStatus(t, h2.request(t, http.MethodGet, graph2.children[0], nil, nil), http.StatusOK)
	raw, err := os.ReadFile(h2.path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := filepath.Join(filepath.Dir(h2.path), "replaced-cached-source.tmp")
	if err := os.WriteFile(replacement, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, h2.path); err != nil {
		t.Fatal(err)
	}
	replaced := h2.request(t, http.MethodGet, graph2.children[0], nil, nil)
	expectHLSHTTPStatus(t, replaced, http.StatusServiceUnavailable)
	h2.retired(t, graph2)
}
