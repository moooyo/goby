//go:build linux

package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/media"
)

func installCountingFFprobeWrapper(t *testing.T, realFFprobe string) (wrapperPath, logPath string) {
	t.Helper()
	dir := t.TempDir()
	logPath = filepath.Join(dir, "ffprobe.log")
	wrapperPath = filepath.Join(dir, "ffprobe-wrapper.sh")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", logPath, realFFprobe)
	if err := os.WriteFile(wrapperPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapperPath, logPath
}

func countLoggedFFprobeCalls(t *testing.T, logPath string) (total, sourceRangeCalls, outputSegmentCalls int) {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return 0, 0, 0
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if line == "" {
			continue
		}
		total++
		if strings.Contains(line, "-i /proc/self/fd/3") {
			sourceRangeCalls++
		} else {
			outputSegmentCalls++
		}
	}
	return total, sourceRangeCalls, outputSegmentCalls
}

func TestHLSGeneratedWindowSourceCacheEliminatesRepeatGraphAndSlotProbes(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)
	wrapper, logPath := installCountingFFprobeWrapper(t, h.ffprobe)
	h.f.app.cfg.FFprobePath = wrapper

	// Session 1 cold open at start=0 (adaptive 2-rendition TS):
	// Fetching mainURLs[0] runs graph prep (2 source-range probes: slot 0 + tail in parallel);
	// initial slot 0 closure must reuse zeroRange (0 duplicate source probes!).
	graph1 := hlsGeneratedWindowHTTPPrepare(t, h, 0)
	manifest1 := h.request(t, http.MethodGet, graph1.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest1, http.StatusOK)
	mediaURLs1 := hlsHTTPManifestChildren(manifest1.body)
	if len(mediaURLs1) != 17 {
		t.Fatalf("expected 17 segments for 100s@6s video, got %d", len(mediaURLs1))
	}
	_, srcAfterCold0, outAfterCold0 := countLoggedFFprobeCalls(t, logPath)
	if srcAfterCold0 != 2 {
		t.Fatalf("cold start=0 ran %d source probes (want 2: slot 0 + tail, no duplicate slot-0 closure probe); output=%d", srcAfterCold0, outAfterCold0)
	}
	if outAfterCold0 < 2 {
		t.Fatalf("expected output probes for >=2 ABR renditions, got %d", outAfterCold0)
	}

	// Distant seek on Session 1 to slot 15 (90s): 1 new source-range probe for slot 15.
	seekResp, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mediaURLs1[15], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectHLSHTTPStatus(t, seekResp, http.StatusTemporaryRedirect)
	_, srcAfterSeek15, _ := countLoggedFFprobeCalls(t, logPath)
	if srcAfterSeek15 != srcAfterCold0+1 {
		t.Fatalf("distant seek slot 15 ran %d extra source probes, want 1", srcAfterSeek15-srcAfterCold0)
	}

	// Distant seek on Session 1 to final tail slot 16 (96s): must reuse tailRange (0 extra source probes!).
	tailResp, err := hlsGeneratedWindowHTTPDo(h.f.ctx, h, http.MethodGet, mediaURLs1[len(mediaURLs1)-1], nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	expectHLSHTTPStatus(t, tailResp, http.StatusTemporaryRedirect)
	_, srcAfterTail, _ := countLoggedFFprobeCalls(t, logPath)
	if srcAfterTail != srcAfterSeek15 {
		t.Fatalf("tail slot ran %d extra source probes instead of reusing proved tailRange", srcAfterTail-srcAfterSeek15)
	}

	// Session 2 (fresh PlaySessionId / second user) opens the SAME movie directly
	// at distant start=90s (slot 15): must hit BOTH graph source cache AND cached
	// slot-15 source range -> ZERO source-range ffprobe calls!
	origViewer := h.accounts.viewer
	h.accounts.viewer = h.accounts.second
	defer func() { h.accounts.viewer = origViewer }()
	graph2 := hlsGeneratedWindowHTTPPrepare(t, h, 90*media.TicksPerSecond)
	manifest2 := h.request(t, http.MethodGet, graph2.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest2, http.StatusOK)
	_, srcAfterSecondSession, _ := countLoggedFFprobeCalls(t, logPath)
	if srcAfterSecondSession != srcAfterTail {
		t.Fatalf("second session distant seek ran %d source probes instead of 0 (cached graph + cached slot 15)", srcAfterSecondSession-srcAfterTail)
	}

	// Touch source mtime so the new key misses cleanly (proving source mutation fence).
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(h.path, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	// Trigger rescan so catalog ETag matches updated mtime.
	(&streamHTTPFixture{f: h.f}).rescan(t, h.libraryID)
	graph3 := hlsGeneratedWindowHTTPPrepare(t, h, 0)
	manifest3 := h.request(t, http.MethodGet, graph3.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest3, http.StatusOK)
	_, srcAfterTouch, _ := countLoggedFFprobeCalls(t, logPath)
	if srcAfterTouch != 2 {
		t.Fatalf("mutated source file did not miss source cache and re-probe: source_probes=%d want 2", srcAfterTouch)
	}
}

func TestHLSGeneratedWindowFMP4SourceCacheAndTailReuse(t *testing.T) {
	h := newHLSGeneratedWindowHTTPFixture(t)
	wrapper, logPath := installCountingFFprobeWrapper(t, h.ffprobe)
	h.f.app.cfg.FFprobePath = wrapper

	// Cold fMP4 open directly at the tail slot (96s): graph prep proves slot 0 + tail (2 source probes),
	// and closedGeneratedFMP4Window reuses tailRange (0 extra source probes instead of 2!).
	graph1 := hlsGeneratedWindowFMP4HTTPPrepare(t, h, 96*media.TicksPerSecond)
	manifest1 := h.request(t, http.MethodGet, graph1.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest1, http.StatusOK)
	_, srcAfterColdTail, outAfterColdTail := countLoggedFFprobeCalls(t, logPath)
	if srcAfterColdTail != 2 {
		t.Fatalf("cold fMP4 tail start ran %d source probes, want 2 (no duplicate tail/range probes)", srcAfterColdTail)
	}
	if outAfterColdTail != 2 {
		t.Fatalf("expected 2 output segment probes (bounds + framing) for single-rendition fMP4, got %d", outAfterColdTail)
	}

	// Second user opens fMP4 at start=0: hits graph source cache AND zeroRange -> 0 source probes!
	origViewer := h.accounts.viewer
	h.accounts.viewer = h.accounts.second
	defer func() { h.accounts.viewer = origViewer }()
	graph2 := hlsGeneratedWindowFMP4HTTPPrepare(t, h, 0)
	manifest2 := h.request(t, http.MethodGet, graph2.mainURLs[0], nil, nil)
	expectHLSHTTPStatus(t, manifest2, http.StatusOK)
	_, srcAfterSecondZero, _ := countLoggedFFprobeCalls(t, logPath)
	if srcAfterSecondZero != srcAfterColdTail {
		t.Fatalf("second user fMP4 start=0 ran %d source probes instead of 0", srcAfterSecondZero-srcAfterColdTail)
	}
}
