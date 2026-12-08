package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
	"github.com/moooyo/goby/internal/hlsruntime"
	"github.com/moooyo/goby/internal/identity"
	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestNativeRemuxEligibleMatrix(t *testing.T) {
	basePlan := func() transcode.Plan {
		return transcode.Plan{
			Container:        "mp4",
			VideoCodec:       "copy",
			VideoCopyCodec:   "h264",
			AudioCodec:       "copy",
			AudioCopyCodec:   "aac",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    20 * media.TicksPerSecond,
			SegmentSeconds:   4,
			HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
		}
	}
	baseFile := func(container, vCodec, aCodec string) library.MediaFile {
		return library.MediaFile{
			Item: library.Item{
				ID:   "item-1",
				Type: "Movie",
				Media: &media.Info{
					Container:     container,
					DurationTicks: 20 * media.TicksPerSecond,
					Streams: []media.Stream{
						{Index: 0, CodecType: "video", Codec: vCodec, Width: 1920, Height: 1080},
						{Index: 1, CodecType: "audio", Codec: aCodec, Channels: 2, SampleRate: 48000},
					},
				},
			},
			SourceID:  "src-1",
			Container: container,
			ETag:      `"etag-1"`,
		}
	}

	cases := []struct {
		name string
		plan func() transcode.Plan
		file func() library.MediaFile
		want bool
	}{
		{
			name: "eligible MP4 H264+AAC",
			plan: basePlan,
			file: func() library.MediaFile { return baseFile("mov,mp4,m4a,3gp,3g2,mj2", "h264", "aac") },
			want: true,
		},
		{
			name: "eligible MOV HEVC+AC3",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCopyCodec = "hevc"
				p.AudioCopyCodec = "ac3"
				return p
			},
			file: func() library.MediaFile { return baseFile("mov", "hevc", "ac3") },
			want: true,
		},
		{
			name: "eligible MKV AV1+Opus",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCopyCodec = "av1"
				p.AudioCopyCodec = "opus"
				return p
			},
			file: func() library.MediaFile { return baseFile("matroska,webm", "av1", "opus") },
			want: true,
		},
		{
			name: "eligible MKV H264+EAC3",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioCopyCodec = "eac3"
				return p
			},
			file: func() library.MediaFile { return baseFile("mkv", "h264", "eac3") },
			want: true,
		},
		{
			name: "eligible MKV H264+FLAC",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioCopyCodec = "flac"
				return p
			},
			file: func() library.MediaFile { return baseFile("mkv", "h264", "flac") },
			want: true,
		},
		{
			name: "eligible MP4 video-only",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioStreamIndex = -1
				p.AudioCodec = ""
				p.AudioCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: true,
		},
		{
			name: "ineligible video transcode",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCodec = "h264"
				p.VideoCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible audio transcode",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioCodec = "aac"
				p.AudioCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible burn-in subtitle",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Subtitle.Mode = "burn"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible MPEG-TS segment type",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Container = "ts"
				p.HLS.SegmentType = "mpegts"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible Dolby Vision metadata",
			plan: basePlan,
			file: func() library.MediaFile {
				f := baseFile("mp4", "hevc", "aac")
				f.Item.Media.Streams[0].DolbyVision = &media.DolbyVisionMetadata{Profile: 8, Level: 6}
				return f
			},
			want: false,
		},
		{
			name: "ineligible Dolby Vision video range",
			plan: basePlan,
			file: func() library.MediaFile {
				f := baseFile("mp4", "hevc", "aac")
				f.Item.Media.Streams[0].VideoRange = "DOVI"
				return f
			},
			want: false,
		},
		{
			name: "ineligible ABR multi-rendition",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.RenditionCount = 2
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible live stream source mode",
			plan: func() transcode.Plan {
				p := basePlan()
				p.SourceMode = "stream"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible progressive output mode",
			plan: func() transcode.Plan {
				p := basePlan()
				p.OutputMode = "progressive"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible AVI container",
			plan: basePlan,
			file: func() library.MediaFile { return baseFile("avi", "h264", "aac") },
			want: false,
		},
		{
			name: "ineligible VP9 video codec",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("webm", "vp9", "opus") },
			want: false,
		},
		{
			name: "ineligible DTS audio codec",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mkv", "h264", "dts") },
			want: false,
		},
		{
			name: "ineligible manifest VTT subtitles",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.Subtitles.Count = 1
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", "h264", "aac") },
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nativeRemuxEligible(tc.plan(), tc.file())
			if got != tc.want {
				t.Fatalf("nativeRemuxEligible() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNativeRemuxMP4EndToEndZeroFFmpeg(t *testing.T) {
	dir := t.TempDir()
	mp4Path := filepath.Join(dir, "sample.mp4")
	if err := os.WriteFile(mp4Path, buildTestSyntheticMP4(false), 0o600); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}

	h := newNativeRemuxTestRuntime(t) // manager == nil: proves ZERO FFmpeg calls
	source := nativeRemuxTestMediaFile(mp4Path, "mov,mp4,m4a,3gp,3g2,mj2", "mp4", "h264", "aac", 4*media.TicksPerSecond, `"mp4-v1"`)
	session := nativeRemuxTestSession(h, source, 2)

	var opens atomic.Int64
	openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
		opens.Add(1)
		f, err := os.Open(mp4Path)
		if err != nil {
			return nil, library.MediaFile{}, nil, err
		}
		return f, source, func() { _ = f.Close() }, nil
	}

	// 1. Prepare native remux
	state, ok, err := h.tryPrepareNativeRemux(context.Background(), session, openSource)
	if err != nil || !ok || state == nil {
		t.Fatalf("tryPrepareNativeRemux = (%v, %v, %v), want (state, true, nil)", state, ok, err)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("expected 1 file open during indexing, got %d", got)
	}
	if len(state.segments) != 2 {
		t.Fatalf("expected 2 segments (2s each for 4s MP4), got %d", len(state.segments))
	}

	// 2. Render and verify HLS v7 VOD fMP4 playlist
	playlist := renderNativeRemuxPlaylist(state, "PlaySessionId=ps1&api_key=tok")
	for _, needle := range []string{
		"#EXTM3U\n",
		"#EXT-X-VERSION:7\n",
		"#EXT-X-TARGETDURATION:2\n",
		"#EXT-X-MEDIA-SEQUENCE:0\n",
		"#EXT-X-PLAYLIST-TYPE:VOD\n",
		"#EXT-X-INDEPENDENT-SEGMENTS\n",
		`#EXT-X-MAP:URI="init.mp4?PlaySessionId=ps1&api_key=tok"`,
		"#EXTINF:2.0000000,\nseg0.m4s?PlaySessionId=ps1&api_key=tok\n",
		"#EXTINF:2.0000000,\nseg1.m4s?PlaySessionId=ps1&api_key=tok\n",
		"#EXT-X-ENDLIST\n",
	} {
		if !strings.Contains(playlist, needle) {
			t.Fatalf("playlist missing %q:\n%s", needle, playlist)
		}
	}

	// 3. Fetch init.mp4 from RAM (zero extra opens)
	initRec := httptest.NewRecorder()
	initReq := httptest.NewRequest(http.MethodGet, "/init.mp4", nil)
	if err := h.serveNativeRemuxArtifact(context.Background(), initRec, initReq, session, "init.mp4", openSource); err != nil {
		t.Fatalf("serve init.mp4: %v", err)
	}
	if initRec.Code != http.StatusOK {
		t.Fatalf("init.mp4 status = %d, want 200", initRec.Code)
	}
	if got := initRec.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("init.mp4 Content-Type = %q, want video/mp4", got)
	}
	if got := initRec.Header().Get("Cache-Control"); got != "private, max-age=3600" {
		t.Fatalf("init.mp4 Cache-Control = %q", got)
	}
	initETag := initRec.Header().Get("ETag")
	if initETag == "" {
		t.Fatal("init.mp4 missing ETag")
	}
	initBoxes := topLevelMP4BoxTypes(t, initRec.Body.Bytes())
	if len(initBoxes) != 2 || initBoxes[0] != "ftyp" || initBoxes[1] != "moov" {
		t.Fatalf("init.mp4 top-level boxes = %v, want [ftyp moov]", initBoxes)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("init.mp4 should serve from RAM with 0 opens; total opens = %d", got)
	}

	// Conditional ETag check -> 304 Not Modified
	condRec := httptest.NewRecorder()
	condReq := httptest.NewRequest(http.MethodGet, "/init.mp4", nil)
	condReq.Header.Set("If-None-Match", initETag)
	if err := h.serveNativeRemuxArtifact(context.Background(), condRec, condReq, session, "init.mp4", openSource); err != nil {
		t.Fatalf("serve conditional init.mp4: %v", err)
	}
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional init.mp4 status = %d, want 304", condRec.Code)
	}

	// 4. First fetch of seg0.m4s -> builds from source (opens == 2) and populates NativeSegmentRing
	segRec1 := httptest.NewRecorder()
	segReq1 := httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil)
	if err := h.serveNativeRemuxArtifact(context.Background(), segRec1, segReq1, session, "seg0.m4s", openSource); err != nil {
		t.Fatalf("serve seg0.m4s (cold): %v", err)
	}
	if segRec1.Code != http.StatusOK {
		t.Fatalf("seg0.m4s status = %d, want 200", segRec1.Code)
	}
	segBoxes := topLevelMP4BoxTypes(t, segRec1.Body.Bytes())
	if len(segBoxes) != 3 || segBoxes[0] != "styp" || segBoxes[1] != "moof" || segBoxes[2] != "mdat" {
		t.Fatalf("seg0.m4s top-level boxes = %v, want [styp moof mdat]", segBoxes)
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("cold seg0.m4s should open file once; total opens = %d", got)
	}

	// 5. Second fetch of seg0.m4s -> hits NativeSegmentRing (Hits == 1, ZERO extra file opens!)
	segRec2 := httptest.NewRecorder()
	segReq2 := httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil)
	if err := h.serveNativeRemuxArtifact(context.Background(), segRec2, segReq2, session, "seg0.m4s", openSource); err != nil {
		t.Fatalf("serve seg0.m4s (warm): %v", err)
	}
	if segRec2.Code != http.StatusOK || !bytes.Equal(segRec1.Body.Bytes(), segRec2.Body.Bytes()) {
		t.Fatalf("warm seg0.m4s mismatch: status=%d len=%d vs %d", segRec2.Code, segRec2.Body.Len(), segRec1.Body.Len())
	}
	if got := opens.Load(); got != 2 {
		t.Fatalf("warm seg0.m4s must perform zero file opens; total opens = %d", got)
	}

	idxMetrics, segMetrics := h.nativeRemuxMetrics()
	if idxMetrics.Entries != 1 || idxMetrics.Misses != 1 {
		t.Fatalf("unexpected index metrics: %+v", idxMetrics)
	}
	if segMetrics.Entries != 1 || segMetrics.Misses != 1 || segMetrics.Hits != 1 {
		t.Fatalf("unexpected segment metrics: %+v", segMetrics)
	}

	// 6. segment-000001.m4s naming alias also works seamlessly
	segRec3 := httptest.NewRecorder()
	segReq3 := httptest.NewRequest(http.MethodGet, "/segment-000001.m4s", nil)
	if err := h.serveNativeRemuxArtifact(context.Background(), segRec3, segReq3, session, "segment-000001.m4s", openSource); err != nil {
		t.Fatalf("serve segment-000001.m4s: %v", err)
	}
	seg1Boxes := topLevelMP4BoxTypes(t, segRec3.Body.Bytes())
	if len(seg1Boxes) != 3 || seg1Boxes[0] != "styp" || seg1Boxes[1] != "moof" || seg1Boxes[2] != "mdat" {
		t.Fatalf("segment-000001.m4s top-level boxes = %v, want [styp moof mdat]", seg1Boxes)
	}
}

func TestNativeRemuxMKVEndToEndZeroFFmpeg(t *testing.T) {
	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "sample.mkv")
	if err := os.WriteFile(mkvPath, buildTestSyntheticMKV(), 0o600); err != nil {
		t.Fatalf("write synthetic mkv: %v", err)
	}

	h := newNativeRemuxTestRuntime(t) // manager == nil
	source := nativeRemuxTestMediaFile(mkvPath, "matroska,webm", "mkv", "h264", "aac", 4*media.TicksPerSecond, `"mkv-v1"`)
	session := nativeRemuxTestSession(h, source, 2)

	var opens atomic.Int64
	openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
		opens.Add(1)
		f, err := os.Open(mkvPath)
		if err != nil {
			return nil, library.MediaFile{}, nil, err
		}
		return f, source, func() { _ = f.Close() }, nil
	}

	state, ok, err := h.tryPrepareNativeRemux(context.Background(), session, openSource)
	if err != nil || !ok || state == nil {
		t.Fatalf("tryPrepareNativeRemux(mkv) = (%v, %v, %v), want (state, true, nil)", state, ok, err)
	}
	if len(state.segments) != 2 {
		t.Fatalf("expected 2 MKV segments, got %d", len(state.segments))
	}

	// init.mp4
	initRec := httptest.NewRecorder()
	if err := h.serveNativeRemuxArtifact(context.Background(), initRec, httptest.NewRequest(http.MethodGet, "/init.mp4", nil), session, "init.mp4", openSource); err != nil {
		t.Fatalf("serve mkv init.mp4: %v", err)
	}
	initBoxes := topLevelMP4BoxTypes(t, initRec.Body.Bytes())
	if len(initBoxes) != 2 || initBoxes[0] != "ftyp" || initBoxes[1] != "moov" {
		t.Fatalf("mkv init.mp4 boxes = %v, want [ftyp moov]", initBoxes)
	}

	// seg0.m4s cold + warm hit
	segRec1 := httptest.NewRecorder()
	if err := h.serveNativeRemuxArtifact(context.Background(), segRec1, httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil), session, "seg0.m4s", openSource); err != nil {
		t.Fatalf("serve mkv seg0.m4s (cold): %v", err)
	}
	segBoxes := topLevelMP4BoxTypes(t, segRec1.Body.Bytes())
	if len(segBoxes) != 3 || segBoxes[0] != "styp" || segBoxes[1] != "moof" || segBoxes[2] != "mdat" {
		t.Fatalf("mkv seg0.m4s boxes = %v, want [styp moof mdat]", segBoxes)
	}

	opensBeforeWarm := opens.Load()
	segRec2 := httptest.NewRecorder()
	if err := h.serveNativeRemuxArtifact(context.Background(), segRec2, httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil), session, "seg0.m4s", openSource); err != nil {
		t.Fatalf("serve mkv seg0.m4s (warm): %v", err)
	}
	if opens.Load() != opensBeforeWarm {
		t.Fatalf("warm mkv seg0.m4s performed extra file open: %d vs %d", opens.Load(), opensBeforeWarm)
	}
	_, segMetrics := h.nativeRemuxMetrics()
	if segMetrics.Hits != 1 {
		t.Fatalf("mkv segment ring Hits = %d, want 1", segMetrics.Hits)
	}
}

func TestNativeRemuxSourceMutationInvalidatesCaches(t *testing.T) {
	dir := t.TempDir()
	mp4Path := filepath.Join(dir, "mutated.mp4")
	origBytes := buildTestSyntheticMP4(false)
	if err := os.WriteFile(mp4Path, origBytes, 0o600); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}

	h := newNativeRemuxTestRuntime(t)
	source := nativeRemuxTestMediaFile(mp4Path, "mp4", "mp4", "h264", "aac", 4*media.TicksPerSecond, `"mut-v1"`)
	session := nativeRemuxTestSession(h, source, 2)

	openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
		f, err := os.Open(mp4Path)
		if err != nil {
			return nil, library.MediaFile{}, nil, err
		}
		return f, source, func() { _ = f.Close() }, nil
	}

	if _, ok, err := h.tryPrepareNativeRemux(context.Background(), session, openSource); err != nil || !ok {
		t.Fatalf("prepare failed: ok=%v err=%v", ok, err)
	}
	// Populate segment ring with seg0.m4s
	rec0 := httptest.NewRecorder()
	if err := h.serveNativeRemuxArtifact(context.Background(), rec0, httptest.NewRequest(http.MethodGet, "/seg0.m4s", nil), session, "seg0.m4s", openSource); err != nil {
		t.Fatalf("serve seg0.m4s: %v", err)
	}
	idxBefore, segBefore := h.nativeRemuxMetrics()
	if idxBefore.Entries != 1 || segBefore.Entries != 1 {
		t.Fatalf("expected 1 cached index and 1 cached segment, got idx=%+v seg=%+v", idxBefore, segBefore)
	}

	// Mutate the source file on disk (different size and mtime).
	mutated := append(append([]byte(nil), origBytes...), []byte("FREE_PADDING_MUTATED")...)
	if err := os.WriteFile(mp4Path, mutated, 0o600); err != nil {
		t.Fatalf("mutate file: %v", err)
	}
	future := time.Now().Add(5 * time.Second)
	if err := os.Chtimes(mp4Path, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// Fetching uncached seg1.m4s must detect mutation, invalidate both caches, and return ErrSourceChanged.
	rec1 := httptest.NewRecorder()
	err := h.serveNativeRemuxArtifact(context.Background(), rec1, httptest.NewRequest(http.MethodGet, "/seg1.m4s", nil), session, "seg1.m4s", openSource)
	if !errors.Is(err, library.ErrSourceChanged) {
		t.Fatalf("serve seg1.m4s after mutation: err = %v, want library.ErrSourceChanged", err)
	}

	idxAfter, segAfter := h.nativeRemuxMetrics()
	if idxAfter.Entries != 0 || segAfter.Entries != 0 {
		t.Fatalf("caches were not invalidated on mutation: idx=%+v seg=%+v", idxAfter, segAfter)
	}
	if session.getNativeRemux() != nil {
		t.Fatal("session.nativeRemux was not cleared after source mutation")
	}
}

func TestNativeRemuxUnsupportedMP4SetsFallbackCleanly(t *testing.T) {
	dir := t.TempDir()
	fragPath := filepath.Join(dir, "fragmented.mp4")
	if err := os.WriteFile(fragPath, buildTestSyntheticMP4(true), 0o600); err != nil {
		t.Fatalf("write fragmented mp4: %v", err)
	}

	h := newNativeRemuxTestRuntime(t)
	source := nativeRemuxTestMediaFile(fragPath, "mp4", "mp4", "h264", "aac", 4*media.TicksPerSecond, `"frag-v1"`)
	session := nativeRemuxTestSession(h, source, 2)

	var opens atomic.Int64
	openSource := func(context.Context) (*os.File, library.MediaFile, func(), error) {
		opens.Add(1)
		f, err := os.Open(fragPath)
		if err != nil {
			return nil, library.MediaFile{}, nil, err
		}
		return f, source, func() { _ = f.Close() }, nil
	}

	state, ok, err := h.tryPrepareNativeRemux(context.Background(), session, openSource)
	if err != nil || ok || state != nil {
		t.Fatalf("tryPrepareNativeRemux(fragmented) = (%v, %v, %v), want (nil, false, nil)", state, ok, err)
	}
	session.mu.Lock()
	fallback := session.nativeRemuxFallback
	remux := session.nativeRemux
	session.mu.Unlock()
	if !fallback || remux != nil {
		t.Fatalf("expected nativeRemuxFallback=true and nativeRemux=nil, got fallback=%v remux=%v", fallback, remux)
	}
	if opens.Load() != 1 {
		t.Fatalf("expected 1 file open for fragmented fallback detection, got %d", opens.Load())
	}

	// Subsequent calls short-circuit immediately with zero additional I/O.
	state2, ok2, err2 := h.tryPrepareNativeRemux(context.Background(), session, openSource)
	if err2 != nil || ok2 || state2 != nil {
		t.Fatalf("second tryPrepareNativeRemux = (%v, %v, %v), want (nil, false, nil)", state2, ok2, err2)
	}
	if opens.Load() != 1 {
		t.Fatalf("fallback session must not reopen source; opens = %d", opens.Load())
	}
}

func TestNativeRemuxHTTPDirectRoutingZeroFFmpeg(t *testing.T) {
	dir := t.TempDir()
	mp4Path := filepath.Join(dir, "http_sample.mp4")
	if err := os.WriteFile(mp4Path, buildTestSyntheticMP4(false), 0o600); err != nil {
		t.Fatalf("write synthetic mp4: %v", err)
	}

	h := newNativeRemuxTestRuntime(t) // manager == nil
	source := nativeRemuxTestMediaFile(mp4Path, "mp4", "mp4", "h264", "aac", 4*media.TicksPerSecond, `"http-v1"`)
	session := nativeRemuxTestSession(h, source, 2)

	var fdOpens atomic.Int64
	h.verify = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan) (*os.File, library.MediaFile, error) {
		fdOpens.Add(1)
		f, err := os.Open(mp4Path)
		if err != nil {
			return nil, library.MediaFile{}, err
		}
		return f, source, nil
	}
	h.verifyCached = func(context.Context, identity.Principal, transcode.Scope, string, transcode.Plan, library.MediaFile) (library.MediaFile, error) {
		return source, nil
	}

	s := &Server{hls: h}
	h.server = s
	handler := s.hlsArtifactWithNativeRemux(false)

	reqFor := func(artifact string) *http.Request {
		r := httptest.NewRequest(http.MethodGet,
			"/emby/Videos/item-1/hls2/"+session.id+"/"+artifact+"?PlaySessionId=ps-1&MediaSourceId=src-1&DeviceId=dev-1&api_key=tok-1",
			nil)
		r.SetPathValue("Id", "item-1")
		r.SetPathValue("PlaylistId", session.id)
		r.SetPathValue("Artifact", artifact)
		return r.WithContext(context.WithValue(r.Context(), principalKey, session.principal))
	}

	// 1. main.m3u8 via hls2 route -> prepares native remux without FFmpeg
	recMain := httptest.NewRecorder()
	handler(recMain, reqFor("main.m3u8"))
	if recMain.Code != http.StatusOK {
		t.Fatalf("GET hls2/main.m3u8 status = %d, want 200 (body=%s)", recMain.Code, recMain.Body.String())
	}
	if !strings.Contains(recMain.Body.String(), "/emby/Videos/item-1/hls2/"+session.id+"/init.mp4?") ||
		!strings.Contains(recMain.Body.String(), "/emby/Videos/item-1/hls2/"+session.id+"/seg0.m4s?") {
		t.Fatalf("unexpected native main.m3u8:\n%s", recMain.Body.String())
	}

	// 2. init.mp4 -> served from RAM, zero extra opens
	opensAfterMain := fdOpens.Load()
	recInit := httptest.NewRecorder()
	handler(recInit, reqFor("init.mp4"))
	if recInit.Code != http.StatusOK {
		t.Fatalf("GET hls2/init.mp4 status = %d, want 200", recInit.Code)
	}
	if fdOpens.Load() != opensAfterMain {
		t.Fatalf("init.mp4 opened source file: %d vs %d", fdOpens.Load(), opensAfterMain)
	}

	// 3. seg0.m4s cold -> opens source once
	recSegCold := httptest.NewRecorder()
	handler(recSegCold, reqFor("seg0.m4s"))
	if recSegCold.Code != http.StatusOK {
		t.Fatalf("GET hls2/seg0.m4s (cold) status = %d, want 200", recSegCold.Code)
	}
	opensAfterCold := fdOpens.Load()
	if opensAfterCold != opensAfterMain+1 {
		t.Fatalf("cold seg0.m4s opens = %d, want %d", opensAfterCold, opensAfterMain+1)
	}

	// 4. seg0.m4s warm -> served from NativeSegmentRing, zero extra opens
	recSegWarm := httptest.NewRecorder()
	handler(recSegWarm, reqFor("seg0.m4s"))
	if recSegWarm.Code != http.StatusOK || !bytes.Equal(recSegCold.Body.Bytes(), recSegWarm.Body.Bytes()) {
		t.Fatalf("GET hls2/seg0.m4s (warm) mismatch: status=%d", recSegWarm.Code)
	}
	if fdOpens.Load() != opensAfterCold {
		t.Fatalf("warm seg0.m4s opened source file: %d vs %d", fdOpens.Load(), opensAfterCold)
	}
}

// --- Test fixtures and synthetic container builders ---

func newNativeRemuxTestRuntime(t *testing.T) *hlsRuntime {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return &hlsRuntime{
		ctx:            ctx,
		cancel:         cancel,
		sessions:       make(map[string]*hlsSession),
		byKey:          make(map[hlsKey]*hlsSession),
		byScope:        make(map[transcode.Scope]map[string]*hlsSession),
		byPlay:         make(map[hlsPlayKey]map[string]*hlsSession),
		done:           make(chan struct{}),
		probes:         make(chan struct{}, 2),
		slots:          make(chan struct{}, 16),
		nativeIndex:    hlsruntime.NewNativeIndexCache(),
		nativeSegments: hlsruntime.NewNativeSegmentRing(),
	}
}

func nativeRemuxTestMediaFile(path, infoContainer, fileContainer, vCodec, aCodec string, durationTicks int64, etag string) library.MediaFile {
	return library.MediaFile{
		Item: library.Item{
			ID:   "item-1",
			Type: "Movie",
			Path: path,
			Media: &media.Info{
				Container:     infoContainer,
				DurationTicks: durationTicks,
				Streams: []media.Stream{
					{Index: 0, CodecType: "video", Codec: vCodec, Width: 1280, Height: 720},
					{Index: 1, CodecType: "audio", Codec: aCodec, Channels: 2, SampleRate: 48000},
				},
			},
		},
		SourceID:  "src-1",
		Container: fileContainer,
		ETag:      etag,
	}
}

func nativeRemuxTestSession(h *hlsRuntime, source library.MediaFile, segSeconds int) *hlsSession {
	principal := identity.Principal{
		User:      identity.User{ID: "user-1", Policy: []byte(`{}`)},
		SessionID: "auth-1",
		Kind:      "emby",
		PeerIP:    "127.0.0.1",
		Client:    identity.Client{DeviceID: "dev-1"},
	}
	plan := transcode.Plan{
		Container:        "mp4",
		VideoCodec:       "copy",
		VideoCopyCodec:   "h264",
		AudioCodec:       "copy",
		AudioCopyCodec:   "aac",
		VideoStreamIndex: 0,
		AudioStreamIndex: 1,
		DurationTicks:    source.Item.Media.DurationTicks,
		SegmentSeconds:   segSeconds,
		HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
	}
	scope := transcode.Scope{
		UserID:        principal.User.ID,
		AuthSessionID: principal.SessionID,
		DeviceID:      principal.Client.DeviceID,
		PlaySessionID: "ps-1",
		ItemID:        source.Item.ID,
		SourceID:      source.SourceID,
	}
	ctx, cancel := context.WithCancel(h.ctx)
	session := &hlsSession{
		id:         "native-sess-1",
		key:        hlsKey{scope: scope, stamp: source.ETag, plan: plan},
		principal:  principal,
		sourceFile: source,
		accessed:   time.Now(),
		lastAsked:  -1,
		ctx:        ctx,
		cancel:     cancel,
	}
	h.mu.Lock()
	h.sessions[session.id] = session
	h.byKey[session.key.registrationKey()] = session
	h.mu.Unlock()
	return session
}

func topLevelMP4BoxTypes(t *testing.T, data []byte) []string {
	t.Helper()
	var types []string
	pos := 0
	for pos+8 <= len(data) {
		sz := int(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(data) {
			t.Fatalf("invalid MP4 box at offset %d: type=%q size=%d total=%d", pos, typ, sz, len(data))
		}
		types = append(types, typ)
		pos += sz
	}
	if pos != len(data) {
		t.Fatalf("trailing %d bytes after top-level MP4 boxes", len(data)-pos)
	}
	return types
}

// buildTestSyntheticMP4 builds a minimal self-contained 4-second H.264 + AAC MP4
// (2 GOPs of 2 seconds each). When fragmented is true, includes an mvex box so
// fmp4.IndexMP4 returns ErrFallback("mp4_fragmented").
func buildTestSyntheticMP4(fragmented bool) []byte {
	avcc := testSampleAVCC()
	asc := []byte{0x11, 0x90} // AAC-LC 48kHz stereo
	esds := fmp4.BuildESDSPayload(asc, 128000, 128000)

	makeAVCC4 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(nal)))
		return append(out, nal...)
	}
	// 8 video frames @ 2fps -> 500ms each = 4000ms total; GOP0=[0..3], GOP1=[4..7]
	vSamples := [][]byte{
		makeAVCC4([]byte{0x65, 0x01, 0x02, 0x03, 0x04}), // IDR 0 (0ms)
		makeAVCC4([]byte{0x41, 0x11, 0x12, 0x13}),       // P (500ms)
		makeAVCC4([]byte{0x41, 0x21, 0x22, 0x23}),       // P (1000ms)
		makeAVCC4([]byte{0x41, 0x31, 0x32, 0x33}),       // P (1500ms)
		makeAVCC4([]byte{0x65, 0x41, 0x42, 0x43, 0x44}), // IDR 4 (2000ms)
		makeAVCC4([]byte{0x41, 0x51, 0x52, 0x53}),       // P (2500ms)
		makeAVCC4([]byte{0x41, 0x61, 0x62, 0x63}),       // P (3000ms)
		makeAVCC4([]byte{0x41, 0x71, 0x72, 0x73}),       // P (3500ms)
	}
	// 8 AAC frames, 500ms each (24000 samples @ 48kHz)
	aSamples := make([][]byte, 8)
	for i := range aSamples {
		aSamples[i] = []byte{0x21, byte(i + 1), 0xAA, 0xBB, 0xCC, 0xDD}
	}

	ftyp := mp4BoxBytes("ftyp", append([]byte("isom\x00\x00\x02\x00isomiso2mp41"), nil...))

	// mdat header sits immediately after ftyp.
	mdatStart := len(ftyp) + 8
	var mdatPayload []byte
	vOff := uint32(mdatStart)
	for _, s := range vSamples {
		mdatPayload = append(mdatPayload, s...)
	}
	aOff := uint32(mdatStart + len(mdatPayload))
	for _, s := range aSamples {
		mdatPayload = append(mdatPayload, s...)
	}
	mdat := mp4BoxBytes("mdat", mdatPayload)

	var mvhd []byte
	mvhd = append(mvhd, 0, 0, 0, 0) // v0, flags=0
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 1000) // timescale
	mvhd = binary.BigEndian.AppendUint32(mvhd, 4000) // duration = 4s
	mvhd = binary.BigEndian.AppendUint32(mvhd, 0x00010000)
	mvhd = binary.BigEndian.AppendUint16(mvhd, 0x0100)
	mvhd = append(mvhd, make([]byte, 10)...)
	mvhd = append(mvhd, testIdentityMatrix()...)
	mvhd = append(mvhd, make([]byte, 24)...)
	mvhd = binary.BigEndian.AppendUint32(mvhd, 3)

	videoTrak := buildTestMP4Trak(1, "vide", 1000, 4000, 1280, 720, 0, 0, "avc1", "avcC", avcc, vSamples, 500, []uint32{1, 5}, vOff)
	audioTrak := buildTestMP4Trak(2, "soun", 48000, 192000, 0, 0, 2, 48000, "mp4a", "esds", esds, aSamples, 24000, nil, aOff)

	var moovPayload []byte
	moovPayload = append(moovPayload, mp4BoxBytes("mvhd", mvhd)...)
	moovPayload = append(moovPayload, videoTrak...)
	moovPayload = append(moovPayload, audioTrak...)
	if fragmented {
		trex := make([]byte, 24)
		binary.BigEndian.PutUint32(trex[4:8], 1)
		moovPayload = append(moovPayload, mp4BoxBytes("mvex", mp4BoxBytes("trex", trex))...)
	}
	moov := mp4BoxBytes("moov", moovPayload)

	var out []byte
	out = append(out, ftyp...)
	out = append(out, mdat...)
	out = append(out, moov...)
	return out
}

func buildTestMP4Trak(
	trackID uint32,
	handler string,
	timescale, duration uint32,
	width, height, channels uint16,
	sampleRate uint32,
	fourCC, cfgBoxType string,
	cfgPayload []byte,
	samples [][]byte,
	sampleDelta uint32,
	syncSamples []uint32,
	chunkOffset uint32,
) []byte {
	var tkhd []byte
	tkhd = append(tkhd, 0, 0, 0, 3) // v0, enabled|in_movie
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, trackID)
	tkhd = binary.BigEndian.AppendUint32(tkhd, 0)
	tkhd = binary.BigEndian.AppendUint32(tkhd, duration)
	tkhd = append(tkhd, make([]byte, 8)...)
	tkhd = append(tkhd, make([]byte, 4)...) // layer, alt group
	if handler == "soun" {
		tkhd = binary.BigEndian.AppendUint16(tkhd, 0x0100)
	} else {
		tkhd = binary.BigEndian.AppendUint16(tkhd, 0)
	}
	tkhd = binary.BigEndian.AppendUint16(tkhd, 0)
	tkhd = append(tkhd, testIdentityMatrix()...)
	tkhd = binary.BigEndian.AppendUint32(tkhd, uint32(width)<<16)
	tkhd = binary.BigEndian.AppendUint32(tkhd, uint32(height)<<16)

	var mdhd []byte
	mdhd = append(mdhd, 0, 0, 0, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, 0)
	mdhd = binary.BigEndian.AppendUint32(mdhd, timescale)
	mdhd = binary.BigEndian.AppendUint32(mdhd, duration)
	mdhd = binary.BigEndian.AppendUint16(mdhd, 0x55C4) // und
	mdhd = binary.BigEndian.AppendUint16(mdhd, 0)

	var hdlr []byte
	hdlr = append(hdlr, 0, 0, 0, 0)
	hdlr = binary.BigEndian.AppendUint32(hdlr, 0)
	hdlr = append(hdlr, handler...)
	hdlr = append(hdlr, make([]byte, 13)...)

	var sePayload []byte
	if handler == "vide" {
		sePayload = append(sePayload, make([]byte, 6)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 16)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, width)
		sePayload = binary.BigEndian.AppendUint16(sePayload, height)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0x00480000)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0x00480000)
		sePayload = binary.BigEndian.AppendUint32(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 32)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0x0018)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0xFFFF)
	} else {
		sePayload = append(sePayload, make([]byte, 6)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 1)
		sePayload = append(sePayload, make([]byte, 8)...)
		sePayload = binary.BigEndian.AppendUint16(sePayload, channels)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 16)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint16(sePayload, 0)
		sePayload = binary.BigEndian.AppendUint32(sePayload, sampleRate<<16)
	}
	sePayload = append(sePayload, mp4BoxBytes(cfgBoxType, cfgPayload)...)

	var stsd []byte
	stsd = append(stsd, 0, 0, 0, 0)
	stsd = binary.BigEndian.AppendUint32(stsd, 1)
	stsd = append(stsd, mp4BoxBytes(fourCC, sePayload)...)

	var stts []byte
	stts = append(stts, 0, 0, 0, 0)
	stts = binary.BigEndian.AppendUint32(stts, 1)
	stts = binary.BigEndian.AppendUint32(stts, uint32(len(samples)))
	stts = binary.BigEndian.AppendUint32(stts, sampleDelta)

	var stsc []byte
	stsc = append(stsc, 0, 0, 0, 0)
	stsc = binary.BigEndian.AppendUint32(stsc, 1)
	stsc = binary.BigEndian.AppendUint32(stsc, 1)
	stsc = binary.BigEndian.AppendUint32(stsc, uint32(len(samples)))
	stsc = binary.BigEndian.AppendUint32(stsc, 1)

	var stsz []byte
	stsz = append(stsz, 0, 0, 0, 0)
	stsz = binary.BigEndian.AppendUint32(stsz, 0)
	stsz = binary.BigEndian.AppendUint32(stsz, uint32(len(samples)))
	for _, s := range samples {
		stsz = binary.BigEndian.AppendUint32(stsz, uint32(len(s)))
	}

	var stco []byte
	stco = append(stco, 0, 0, 0, 0)
	stco = binary.BigEndian.AppendUint32(stco, 1)
	stco = binary.BigEndian.AppendUint32(stco, chunkOffset)

	var stblPayload []byte
	stblPayload = append(stblPayload, mp4BoxBytes("stsd", stsd)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stts", stts)...)
	if len(syncSamples) > 0 {
		var stss []byte
		stss = append(stss, 0, 0, 0, 0)
		stss = binary.BigEndian.AppendUint32(stss, uint32(len(syncSamples)))
		for _, idx := range syncSamples {
			stss = binary.BigEndian.AppendUint32(stss, idx)
		}
		stblPayload = append(stblPayload, mp4BoxBytes("stss", stss)...)
	}
	stblPayload = append(stblPayload, mp4BoxBytes("stsc", stsc)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stsz", stsz)...)
	stblPayload = append(stblPayload, mp4BoxBytes("stco", stco)...)

	minf := mp4BoxBytes("minf", mp4BoxBytes("stbl", stblPayload))
	var mdiaPayload []byte
	mdiaPayload = append(mdiaPayload, mp4BoxBytes("mdhd", mdhd)...)
	mdiaPayload = append(mdiaPayload, mp4BoxBytes("hdlr", hdlr)...)
	mdiaPayload = append(mdiaPayload, minf...)

	var trakPayload []byte
	trakPayload = append(trakPayload, mp4BoxBytes("tkhd", tkhd)...)
	trakPayload = append(trakPayload, mp4BoxBytes("mdia", mdiaPayload)...)
	return mp4BoxBytes("trak", trakPayload)
}

func mp4BoxBytes(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func testIdentityMatrix() []byte {
	m := make([]byte, 36)
	binary.BigEndian.PutUint32(m[0:4], 0x00010000)
	binary.BigEndian.PutUint32(m[16:20], 0x00010000)
	binary.BigEndian.PutUint32(m[32:36], 0x40000000)
	return m
}

func testSampleAVCC() []byte {
	sps := []byte{0x67, 0x64, 0x00, 0x28, 0xAC, 0xD9, 0x40}
	pps := []byte{0x68, 0xEB, 0xE3, 0xCB, 0x22, 0xC0}
	b := []byte{1, 0x64, 0x00, 0x28, 0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sps)))
	b = append(b, sps...)
	b = append(b, 1)
	b = binary.BigEndian.AppendUint16(b, uint16(len(pps)))
	b = append(b, pps...)
	return b
}

// buildTestSyntheticMKV builds a minimal self-contained 4-second Matroska file
// with H.264 video, AAC audio, 2 Clusters (at 0ms and 2000ms), and Cues.
func buildTestSyntheticMKV() []byte {
	ebmlHeader := testEBMLElem(0x1A45DFA3, testEBMLElem(0x4282, []byte("matroska")))

	infoEl := testEBMLElem(0x1549A966, append(
		testEBMLUintElem(0x2AD7B1, 1_000_000), // TimestampScale = 1ms
		testEBMLFloat64Elem(0x4489, 4000.0)...,
	))

	videoEntry := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUintElem(0xD7, 1),
		testEBMLUintElem(0x83, 1),
		testEBMLUintElem(0x23E383, 500_000_000),
		testEBMLElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		testEBMLElem(0x63A2, testSampleAVCC()),
		testEBMLElem(0xE0, append(testEBMLUintElem(0xB0, 1280), testEBMLUintElem(0xBA, 720)...)),
	}, nil))

	audioEntry := testEBMLElem(0xAE, bytes.Join([][]byte{
		testEBMLUintElem(0xD7, 2),
		testEBMLUintElem(0x83, 2),
		testEBMLUintElem(0x23E383, 500_000_000),
		testEBMLElem(0x86, []byte("A_AAC")),
		testEBMLElem(0x63A2, []byte{0x11, 0x90}),
		testEBMLElem(0xE1, append(testEBMLFloat64Elem(0xB5, 48000), testEBMLUintElem(0x9F, 2)...)),
	}, nil))
	tracksEl := testEBMLElem(0x1654AE6B, append(videoEntry, audioEntry...))

	nal4 := func(nal []byte) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(nal)))
		return append(out, nal...)
	}
	simpleBlock := func(trackNum uint64, relTS int16, key bool, payload []byte) []byte {
		b := testEBMLEncodeSize(trackNum)
		b = binary.BigEndian.AppendUint16(b, uint16(relTS))
		var flags byte
		if key {
			flags = 0x80
		}
		b = append(b, flags)
		b = append(b, payload...)
		return testEBMLElem(0xA3, b)
	}

	c0 := testEBMLElem(0x1F43B675, bytes.Join([][]byte{
		testEBMLUintElem(0xE7, 0),
		simpleBlock(1, 0, true, nal4([]byte{0x65, 0x01, 0x02, 0x03})),
		simpleBlock(2, 0, true, []byte{0x21, 0x01, 0xAA, 0xBB}),
		simpleBlock(1, 500, false, nal4([]byte{0x41, 0x11, 0x12})),
		simpleBlock(2, 500, true, []byte{0x21, 0x02, 0xAA, 0xBB}),
		simpleBlock(1, 1000, false, nal4([]byte{0x41, 0x21, 0x22})),
		simpleBlock(2, 1000, true, []byte{0x21, 0x03, 0xAA, 0xBB}),
		simpleBlock(1, 1500, false, nal4([]byte{0x41, 0x31, 0x32})),
		simpleBlock(2, 1500, true, []byte{0x21, 0x04, 0xAA, 0xBB}),
	}, nil))

	c1 := testEBMLElem(0x1F43B675, bytes.Join([][]byte{
		testEBMLUintElem(0xE7, 2000),
		simpleBlock(1, 0, true, nal4([]byte{0x65, 0x41, 0x42, 0x43})),
		simpleBlock(2, 0, true, []byte{0x21, 0x05, 0xAA, 0xBB}),
		simpleBlock(1, 500, false, nal4([]byte{0x41, 0x51, 0x52})),
		simpleBlock(2, 500, true, []byte{0x21, 0x06, 0xAA, 0xBB}),
		simpleBlock(1, 1000, false, nal4([]byte{0x41, 0x61, 0x62})),
		simpleBlock(2, 1000, true, []byte{0x21, 0x07, 0xAA, 0xBB}),
		simpleBlock(1, 1500, false, nal4([]byte{0x41, 0x71, 0x72})),
		simpleBlock(2, 1500, true, []byte{0x21, 0x08, 0xAA, 0xBB}),
	}, nil))

	cuePoint := func(cueTime, trackNum, clusterPos uint64) []byte {
		tp := append(testEBMLUintElem(0xF7, trackNum), testEBMLUintElem(0xF1, clusterPos)...)
		return testEBMLElem(0xBB, append(testEBMLUintElem(0xB3, cueTime), testEBMLElem(0xB7, tp)...))
	}

	c0Pos := uint64(len(infoEl) + len(tracksEl))
	c1Pos := c0Pos + uint64(len(c0))
	cuesEl := testEBMLElem(0x1C53BB6B, append(cuePoint(0, 1, c0Pos), cuePoint(2000, 1, c1Pos)...))

	segPayload := bytes.Join([][]byte{infoEl, tracksEl, c0, c1, cuesEl}, nil)
	segment := testEBMLElem(0x18538067, segPayload)
	return append(ebmlHeader, segment...)
}

func testEBMLElem(id uint32, payload []byte) []byte {
	var out []byte
	switch {
	case id <= 0xFF:
		out = append(out, byte(id))
	case id <= 0xFFFF:
		out = binary.BigEndian.AppendUint16(out, uint16(id))
	case id <= 0xFFFFFF:
		out = append(out, byte(id>>16), byte(id>>8), byte(id))
	default:
		out = binary.BigEndian.AppendUint32(out, id)
	}
	out = append(out, testEBMLEncodeSize(uint64(len(payload)))...)
	return append(out, payload...)
}

func testEBMLEncodeSize(v uint64) []byte {
	switch {
	case v < (1<<7)-1:
		return []byte{byte(v) | 0x80}
	case v < (1<<14)-1:
		return []byte{byte(v>>8) | 0x40, byte(v)}
	case v < (1<<21)-1:
		return []byte{byte(v>>16) | 0x20, byte(v >> 8), byte(v)}
	default:
		return []byte{byte(v>>24) | 0x10, byte(v >> 16), byte(v >> 8), byte(v)}
	}
}

func testEBMLUintElem(id uint32, v uint64) []byte {
	if v == 0 {
		return testEBMLElem(id, []byte{0})
	}
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	i := 0
	for i < 7 && buf[i] == 0 {
		i++
	}
	return testEBMLElem(id, buf[i:])
}

func testEBMLFloat64Elem(id uint32, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return testEBMLElem(id, buf[:])
}
