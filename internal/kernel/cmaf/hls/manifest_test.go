package hls

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func TestBuildMasterPlaylistDemuxedMultiAudioAndSubtitles(t *testing.T) {
	raw, err := BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{
			BandwidthBPS: 8_000_000,
			Width:        1920,
			Height:       1080,
			FrameRate:    23.976,
			Codec:        "avc1.640028",
			URI:          "video/main.m3u8",
		},
		Audio: []AudioRendition{
			{
				Name:       "English",
				Language:   "eng",
				Channels:   6,
				Codec:      "ec-3",
				Default:    false,
				AutoSelect: true,
				URI:        "audio-0/main.m3u8",
			},
			{
				Name:       "Japanese",
				Language:   "jpn",
				Channels:   2,
				Codec:      "mp4a.40.2",
				Default:    true,
				AutoSelect: true,
				URI:        "audio-1/main.m3u8",
			},
		},
		Subtitles: []SubtitleRendition{
			{
				Name:       "English",
				Language:   "eng",
				Default:    true,
				AutoSelect: true,
				URI:        "subs/en.m3u8",
			},
			{
				Name:     "English (Forced)",
				Language: "eng",
				Forced:   true,
				URI:      "subs/en-forced.m3u8",
			},
		},
		BasePath: "/media/v1/sessions/42/",
		Query:    "ticket=abc123",
	})
	if err != nil {
		t.Fatalf("BuildMasterPlaylist: %v", err)
	}
	playlist := string(raw)

	mustContain := []string{
		"#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English",LANGUAGE="eng",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="6",URI="/media/v1/sessions/42/audio-0/main.m3u8?ticket=abc123"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Japanese",LANGUAGE="jpn",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="/media/v1/sessions/42/audio-1/main.m3u8?ticket=abc123"`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI="/media/v1/sessions/42/subs/en.m3u8?ticket=abc123"`,
		`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English (Forced)",LANGUAGE="eng",DEFAULT=NO,AUTOSELECT=YES,FORCED=YES,URI="/media/v1/sessions/42/subs/en-forced.m3u8?ticket=abc123"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=8000000,RESOLUTION=1920x1080,FRAME-RATE=23.976,CODECS="avc1.640028,mp4a.40.2,ec-3",AUDIO="audio",SUBTITLES="subs"`,
		`/media/v1/sessions/42/video/main.m3u8?ticket=abc123`,
	}
	for _, want := range mustContain {
		if !strings.Contains(playlist, want) {
			t.Errorf("master playlist missing %q\nfull playlist:\n%s", want, playlist)
		}
	}
}

func TestBuildMasterPlaylistValidation(t *testing.T) {
	// Reject traversal URI.
	_, err := BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{URI: "../escape/main.m3u8"},
	})
	if !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for traversal URI, got %v", err)
	}

	// Reject mismatched width/height.
	_, err = BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{Width: 1920, Height: 0, URI: "video/main.m3u8"},
	})
	if !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for mismatched dimensions, got %v", err)
	}

	// Duplicate audio names are disambiguated and quotes are sanitized.
	raw, err := BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{URI: "video/main.m3u8"},
		Audio: []AudioRendition{
			{Name: "Track \"A\"", Language: "eng"},
			{Name: "Track \"A\"", Language: "eng"},
		},
	})
	if err != nil {
		t.Fatalf("BuildMasterPlaylist: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `NAME="Track 'A'"`) || !strings.Contains(s, `NAME="Track 'A' (2)"`) {
		t.Fatalf("expected sanitized & deduplicated audio names, got:\n%s", s)
	}
}

func TestBuildNaturalGOPPlaylist(t *testing.T) {
	segs := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 4004},
		{StartMS: 4004, EndMS: 8510}, // 4.506s -> rounds to 5s per RFC 8216
		{StartMS: 8510, EndMS: 10260},
	}

	raw, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:  "init.mp4?ticket=tok",
		StartMS:  2500,
		Segments: segs,
		SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
			return fmt.Sprintf("seg-%05d.m4s?ticket=tok", index)
		},
	})
	if err != nil {
		t.Fatalf("BuildNaturalGOPPlaylist: %v", err)
	}
	got := string(raw)

	want := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:5",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		`#EXT-X-MAP:URI="init.mp4?ticket=tok"`,
		"#EXT-X-START:TIME-OFFSET=2.500,PRECISE=YES",
		"#EXTINF:4.004,",
		"seg-00000.m4s?ticket=tok",
		"#EXTINF:4.506,",
		"seg-00001.m4s?ticket=tok",
		"#EXTINF:1.750,",
		"seg-00002.m4s?ticket=tok",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("natural-GOP playlist mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Reject zero-duration segment.
	_, err = BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:  "init.mp4",
		Segments: []cmaf.SegmentSpec{{StartMS: 1000, EndMS: 1000}},
		SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
			return fmt.Sprintf("seg-%d.m4s", index)
		},
	})
	if !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for zero-duration segment, got %v", err)
	}
}

func TestBuildFixedGridPlaylist(t *testing.T) {
	// 10,500ms on default 4,000ms grid -> 3 segments: 4.000s, 4.000s, 2.500s.
	raw, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS: 10_500,
		StartMS:    4_000,
		InitURI:    "init.mp4",
		SegmentURI: func(index int, _, _ int64) string {
			return fmt.Sprintf("seg-%05d.m4s", index)
		},
	})
	if err != nil {
		t.Fatalf("BuildFixedGridPlaylist: %v", err)
	}
	got := string(raw)

	want := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:4",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		`#EXT-X-MAP:URI="init.mp4"`,
		"#EXT-X-START:TIME-OFFSET=4.000,PRECISE=YES",
		"#EXTINF:4.000,",
		"seg-00000.m4s",
		"#EXTINF:4.000,",
		"seg-00001.m4s",
		"#EXTINF:2.500,",
		"seg-00002.m4s",
		"#EXT-X-ENDLIST",
		"",
	}, "\n")
	if got != want {
		t.Fatalf("fixed-grid playlist mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Verify per-segment init + discontinuity mode.
	rawDisc, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS:    8_000,
		GridMS:        4_000,
		Discontinuity: true,
		PerSegmentInitURI: func(index int) string {
			return fmt.Sprintf("init-%d.mp4", index)
		},
		SegmentURI: func(index int, _, _ int64) string {
			return fmt.Sprintf("seg-%d.m4s", index)
		},
	})
	if err != nil {
		t.Fatalf("BuildFixedGridPlaylist(discontinuity): %v", err)
	}
	disc := string(rawDisc)
	if !strings.Contains(disc, "#EXT-X-MAP:URI=\"init-0.mp4\"\n#EXTINF:4.000,\nseg-0.m4s\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"init-1.mp4\"\n#EXTINF:4.000,\nseg-1.m4s\n") {
		t.Fatalf("unexpected discontinuity fixed-grid playlist:\n%s", disc)
	}

	// Reject out-of-range StartMS and segment cap overflow.
	if _, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS: 4_000,
		StartMS:    4_000,
		InitURI:    "init.mp4",
		SegmentURI: func(i int, _, _ int64) string { return fmt.Sprintf("seg-%d.m4s", i) },
	}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for StartMS >= DurationMS, got %v", err)
	}
	// Reject an oversized grid before rendering any URLs.
	if _, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS: (MaxManifestSegments + 1) * DefaultGridDurationMS,
		InitURI:    "init.mp4",
		SegmentURI: func(int, int64, int64) string { t.Fatal("rendered oversized grid"); return "" },
	}); !errors.Is(err, ErrManifestLimit) {
		t.Fatalf("expected ErrManifestLimit for oversized grid, got %v", err)
	}
}

func TestBuildMasterPlaylistNonZeroDefaultAudioAndSubtitles(t *testing.T) {
	raw, err := BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{
			BandwidthBPS: 8_000_000,
			Width:        1920,
			Height:       1080,
			Codec:        "avc1.640028",
			URI:          "video/main.m3u8",
		},
		Audio: []AudioRendition{
			{Name: "English", Language: "eng", Channels: 2, Codec: "mp4a.40.2", Default: false, AutoSelect: true, URI: "audio-1/main.m3u8"},
			{Name: "Japanese", Language: "jpn", Channels: 6, Codec: "mp4a.40.2", Default: true, AutoSelect: true, URI: "audio-2/main.m3u8"},
		},
		Subtitles: []SubtitleRendition{
			{Name: "English", Language: "en", Default: true, AutoSelect: true, URI: "sub/3/main.m3u8"},
			{Name: "Chinese", Language: "zh", Default: false, AutoSelect: false, Forced: false, URI: "sub/4/main.m3u8"},
		},
		Query: "ticket=t1",
	})
	if err != nil {
		t.Fatalf("BuildMasterPlaylist: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, `NAME="English",LANGUAGE="eng",DEFAULT=NO,AUTOSELECT=YES`) {
		t.Fatalf("expected non-default track 0 to emit DEFAULT=NO:\n%s", got)
	}
	if !strings.Contains(got, `NAME="Japanese",LANGUAGE="jpn",DEFAULT=YES,AUTOSELECT=YES`) {
		t.Fatalf("expected default track 1 to emit DEFAULT=YES:\n%s", got)
	}
	if !strings.Contains(got, `#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI="sub/3/main.m3u8?ticket=t1"`) {
		t.Fatalf("missing English SUBTITLES rendition:\n%s", got)
	}
	if !strings.Contains(got, `SUBTITLES="subs"`) {
		t.Fatalf("missing SUBTITLES=\"subs\" on EXT-X-STREAM-INF:\n%s", got)
	}
}

func TestBuildMasterPlaylistSubtitleDeduplicationAndSingleDefault(t *testing.T) {
	raw, err := BuildMasterPlaylist(MasterPlaylistSpec{
		Video: VideoRendition{URI: "video/main.m3u8"},
		Subtitles: []SubtitleRendition{
			{Name: "English", Language: "en", Default: true, URI: "sub/1/main.m3u8"},
			{Name: "English", Language: "en", Default: true, URI: "sub/2/main.m3u8"},
		},
	})
	if err != nil {
		t.Fatalf("BuildMasterPlaylist: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, `NAME="English",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,FORCED=NO,URI="sub/1/main.m3u8"`) {
		t.Fatalf("expected first default subtitle to emit DEFAULT=YES:\n%s", got)
	}
	if !strings.Contains(got, `NAME="English (2)",LANGUAGE="en",DEFAULT=NO,AUTOSELECT=NO,FORCED=NO,URI="sub/2/main.m3u8"`) {
		t.Fatalf("expected second subtitle to be deduplicated and DEFAULT=NO:\n%s", got)
	}
}

func TestBuildNaturalGOPPlaylistTargetDurationAndByteLimit(t *testing.T) {
	segs := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 4500}, // rounds to 5s
	}
	if _, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:           "init.mp4",
		Segments:          segs,
		TargetDurationSec: 4,
		SegmentURI:        func(i int, _ cmaf.SegmentSpec) string { return fmt.Sprintf("seg/%d.m4s", i) },
	}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for TargetDurationSec < computed, got %v", err)
	}

	raw, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:           "init.mp4",
		Segments:          segs,
		TargetDurationSec: 6,
		SegmentURI:        func(i int, _ cmaf.SegmentSpec) string { return fmt.Sprintf("seg/%d.m4s", i) },
	})
	if err != nil {
		t.Fatalf("BuildNaturalGOPPlaylist(TargetDurationSec=6): %v", err)
	}
	if !strings.Contains(string(raw), "#EXT-X-TARGETDURATION:6\n") {
		t.Fatalf("expected explicit TargetDurationSec=6:\n%s", string(raw))
	}

	// Verify MaxManifestBytes cap is enforced by the shared VOD formatter.
	longSeg := strings.Repeat("a", 2048) + ".m4s"
	_, err = BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS: 1200 * DefaultGridDurationMS,
		InitURI:    "init.mp4",
		SegmentURI: func(i int, _, _ int64) string { return fmt.Sprintf("%d-%s", i, longSeg) },
	})
	if !errors.Is(err, ErrManifestLimit) {
		t.Fatalf("expected ErrManifestLimit for oversized playlist body, got %v", err)
	}
}

func TestBuildVODPlaylistZeroAllocTemplateMatchesCallbackAndValidatesOnce(t *testing.T) {
	segs := []cmaf.SegmentSpec{
		{StartMS: 0, EndMS: 4004},
		{StartMS: 4004, EndMS: 8510},
		{StartMS: 8510, EndMS: 10260},
	}
	tq := "ticket=v1.abc123_XYZ"

	cbNat, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:  "init.mp4?" + tq,
		StartMS:  2500,
		Segments: segs,
		SegmentURI: func(i int, _ cmaf.SegmentSpec) string {
			return fmt.Sprintf("seg/%d.m4s?%s", i, tq)
		},
	})
	if err != nil {
		t.Fatalf("callback BuildNaturalGOPPlaylist: %v", err)
	}
	tmplNat, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
		InitURI:          "init.mp4?" + tq,
		StartMS:          2500,
		Segments:         segs,
		SegmentURIPrefix: "seg/",
		SegmentURISuffix: ".m4s?" + tq,
	})
	if err != nil {
		t.Fatalf("template BuildNaturalGOPPlaylist: %v", err)
	}
	if string(tmplNat) != string(cbNat) {
		t.Fatalf("template natural playlist mismatch:\ngot:\n%s\nwant:\n%s", tmplNat, cbNat)
	}

	cbFixed, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS: 10_500,
		GridMS:     4_000,
		StartMS:    4_000,
		InitURI:    "init.mp4?" + tq,
		SegmentURI: func(i int, _, _ int64) string {
			return fmt.Sprintf("seg/%d.m4s?%s", i, tq)
		},
	})
	if err != nil {
		t.Fatalf("callback BuildFixedGridPlaylist: %v", err)
	}
	tmplFixed, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
		DurationMS:       10_500,
		GridMS:           4_000,
		StartMS:          4_000,
		InitURI:          "init.mp4?" + tq,
		SegmentURIPrefix: "seg/",
		SegmentURISuffix: ".m4s?" + tq,
	})
	if err != nil {
		t.Fatalf("template BuildFixedGridPlaylist: %v", err)
	}
	if string(tmplFixed) != string(cbFixed) {
		t.Fatalf("template fixed playlist mismatch:\ngot:\n%s\nwant:\n%s", tmplFixed, cbFixed)
	}

	// Unsafe template prefix/suffix must be rejected.
	for _, tc := range []struct{ prefix, suffix string }{
		{"../seg/", ".m4s"},
		{"seg/", ".m4s?ticket=bad\r\n#EXT-X-KEY"},
		{"seg?x=", ".m4s"},
		{"", ""},
	} {
		if _, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
			DurationMS:       8_000,
			InitURI:          "init.mp4",
			SegmentURIPrefix: tc.prefix,
			SegmentURISuffix: tc.suffix,
		}); !errors.Is(err, ErrInvalidManifest) {
			t.Fatalf("expected ErrInvalidManifest for template (%q, %q), got %v", tc.prefix, tc.suffix, err)
		}
	}

	// Verify 1800-segment VOD playlist allocates <= 16 objects total (vs ~18,000+ previously).
	longSegs := make([]cmaf.SegmentSpec, 1800)
	for i := range longSegs {
		longSegs[i] = cmaf.SegmentSpec{StartMS: int64(i) * 4000, EndMS: int64(i+1) * 4000}
	}
	allocs := testing.AllocsPerRun(20, func() {
		out, berr := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
			InitURI:          "init.mp4?" + tq,
			Segments:         longSegs,
			SegmentURIPrefix: "seg/",
			SegmentURISuffix: ".m4s?" + tq,
		})
		if berr != nil || len(out) == 0 {
			t.Fatalf("BuildNaturalGOPPlaylist(1800): err=%v len=%d", berr, len(out))
		}
	})
	if allocs > 16 {
		t.Fatalf("BuildNaturalGOPPlaylist(1800 segments) allocated %.1f allocs/op, want <= 16", allocs)
	}
}

func BenchmarkBuildVODPlaylist_1800Segments(b *testing.B) {
	const numSegs = 1800
	segs := make([]cmaf.SegmentSpec, numSegs)
	for i := range segs {
		segs[i] = cmaf.SegmentSpec{StartMS: int64(i) * 4000, EndMS: int64(i+1) * 4000}
	}
	const tq = "ticket=v1.eyJhIjoxLCJzIjoyfQ.deadbeef0123456789abcdef"

	b.Run("NaturalGOP_Template", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			out, err := BuildNaturalGOPPlaylist(NaturalGOPPlaylistSpec{
				InitURI:          "init.mp4?" + tq,
				Segments:         segs,
				SegmentURIPrefix: "seg/",
				SegmentURISuffix: ".m4s?" + tq,
			})
			if err != nil || len(out) == 0 {
				b.Fatalf("BuildNaturalGOPPlaylist: err=%v", err)
			}
		}
	})

	b.Run("FixedGrid_Template", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			out, err := BuildFixedGridPlaylist(FixedGridPlaylistSpec{
				DurationMS:       numSegs * 4000,
				GridMS:           4000,
				InitURI:          "init.mp4?" + tq,
				SegmentURIPrefix: "seg/",
				SegmentURISuffix: ".m4s?" + tq,
			})
			if err != nil || len(out) == 0 {
				b.Fatalf("BuildFixedGridPlaylist: err=%v", err)
			}
		}
	})
}
