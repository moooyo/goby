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
	// Sub-250ms AAC priming tail slivers fold into the preceding final segment.
	tailSegs, err := FixedGridSegments(60_021, DefaultGridDurationMS)
	if err != nil {
		t.Fatalf("FixedGridSegments(60_021): %v", err)
	}
	if len(tailSegs) != 15 {
		t.Fatalf("expected 15 segments with 21ms tail folded, got %d", len(tailSegs))
	}
	if last := tailSegs[len(tailSegs)-1]; last.StartMS != 56_000 || last.EndMS != 60_021 {
		t.Fatalf("unexpected final folded segment: %+v", last)
	}

	if _, err := FixedGridSegments(int64(MaxManifestSegments+1)*DefaultGridDurationMS, DefaultGridDurationMS); !errors.Is(err, ErrManifestLimit) {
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

func TestBuildLLHLSPlaylist(t *testing.T) {
	raw, err := BuildLLHLSPlaylist(LLHLSPlaylistSpec{
		InitURI:           "init.mp4?ticket=tok",
		TargetDurationSec: 4,
		PartTargetMS:      500,
		MediaSequence:     0,
		Segments: []LLHLSSegmentSpec{
			{
				DurationMS: 4_000,
				URI:        "seg/0.m4s?ticket=tok",
				Complete:   true,
				Parts: []LLHLSPartSpec{
					{DurationMS: 500, URI: "seg/0.0.m4s?ticket=tok", Independent: true},
					{DurationMS: 500, URI: "seg/0.1.m4s?ticket=tok", Independent: false},
				},
			},
			{
				Complete: false,
				Parts: []LLHLSPartSpec{
					{DurationMS: 500, URI: "seg/1.0.m4s?ticket=tok", Independent: true},
				},
			},
		},
		PreloadHintURI: "seg/1.1.m4s?ticket=tok",
		EndList:        false,
	})
	if err != nil {
		t.Fatalf("BuildLLHLSPlaylist: %v", err)
	}
	got := string(raw)

	want := strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-TARGETDURATION:4",
		"#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES,PART-HOLD-BACK=1.500",
		"#EXT-X-PART-INF:PART-TARGET=0.500",
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		`#EXT-X-MAP:URI="init.mp4?ticket=tok"`,
		`#EXT-X-PART:DURATION=0.500,URI="seg/0.0.m4s?ticket=tok",INDEPENDENT=YES`,
		`#EXT-X-PART:DURATION=0.500,URI="seg/0.1.m4s?ticket=tok"`,
		"#EXTINF:4.000,",
		"seg/0.m4s?ticket=tok",
		`#EXT-X-PART:DURATION=0.500,URI="seg/1.0.m4s?ticket=tok",INDEPENDENT=YES`,
		`#EXT-X-PRELOAD-HINT:TYPE=PART,URI="seg/1.1.m4s?ticket=tok"`,
		"",
	}, "\n")
	if got != want {
		t.Fatalf("LL-HLS playlist mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}

	// Finalized EndList playlist omits PRELOAD-HINT and appends EXT-X-ENDLIST.
	finalRaw, err := BuildLLHLSPlaylist(LLHLSPlaylistSpec{
		InitURI: "init.mp4",
		Segments: []LLHLSSegmentSpec{
			{
				DurationMS: 4_000,
				URI:        "seg/0.m4s",
				Complete:   true,
				Parts: []LLHLSPartSpec{
					{DurationMS: 500, URI: "seg/0.0.m4s", Independent: true},
				},
			},
		},
		PreloadHintURI: "seg/1.0.m4s",
		EndList:        true,
	})
	if err != nil {
		t.Fatalf("BuildLLHLSPlaylist(EndList): %v", err)
	}
	finalStr := string(finalRaw)
	if strings.Contains(finalStr, "#EXT-X-PRELOAD-HINT") {
		t.Fatalf("finalized LL-HLS playlist must not contain PRELOAD-HINT:\n%s", finalStr)
	}
	if !strings.HasSuffix(finalStr, "#EXT-X-ENDLIST\n") {
		t.Fatalf("finalized LL-HLS playlist missing EXT-X-ENDLIST:\n%s", finalStr)
	}

	// Validation checks.
	if _, err := BuildLLHLSPlaylist(LLHLSPlaylistSpec{
		InitURI:        "../escape.mp4",
		PreloadHintURI: "seg/0.0.m4s",
	}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for invalid InitURI, got %v", err)
	}
	if _, err := BuildLLHLSPlaylist(LLHLSPlaylistSpec{
		InitURI:        "init.mp4",
		PartTargetMS:   500,
		PartHoldBackMS: 500, // < 2 * PartTargetMS
		PreloadHintURI: "seg/0.0.m4s",
	}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for PART-HOLD-BACK < 2*PART-TARGET, got %v", err)
	}
	if _, err := BuildLLHLSPlaylist(LLHLSPlaylistSpec{
		InitURI: "init.mp4",
		Segments: []LLHLSSegmentSpec{
			{Complete: true, DurationMS: 4000, URI: ""},
		},
	}); !errors.Is(err, ErrInvalidManifest) {
		t.Fatalf("expected ErrInvalidManifest for complete segment without URI, got %v", err)
	}
}
