package server

import (
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/library"
	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestRenderNativeMultiAudioMasterPlaylist(t *testing.T) {
	video := NativeVideoRendition{
		StreamIndex: 0,
		Bandwidth:   8_500_000,
		Width:       1920,
		Height:      1080,
		Codec:       "avc1.640028",
	}
	audios := []NativeAudioRendition{
		{
			Index:       0,
			StreamIndex: 1,
			Name:        "English Stereo",
			Language:    "eng",
			Channels:    2,
			Codec:       "mp4a.40.2",
			Default:     true,
		},
		{
			Index:       1,
			StreamIndex: 2,
			Name:        "Japanese 5.1",
			Language:    "jpn",
			Channels:    6,
			Codec:       "ac-3",
			Default:     false,
		},
	}

	got := renderNativeMultiAudioMasterPlaylist(video, audios, "PlaySessionId=ps-1&ticket=abc")

	wantLines := []string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		"#EXT-X-INDEPENDENT-SEGMENTS",
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="English Stereo",LANGUAGE="eng",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="audio-0/main.m3u8?PlaySessionId=ps-1&ticket=abc"`,
		`#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="Japanese 5.1",LANGUAGE="jpn",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="6",URI="audio-1/main.m3u8?PlaySessionId=ps-1&ticket=abc"`,
		`#EXT-X-STREAM-INF:BANDWIDTH=8500000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2,ac-3",AUDIO="audio"`,
		"video/main.m3u8?PlaySessionId=ps-1&ticket=abc",
	}

	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != len(wantLines) {
		t.Fatalf("line count = %d, want %d\ngot:\n%s", len(lines), len(wantLines), got)
	}
	for i, want := range wantLines {
		if lines[i] != want {
			t.Errorf("line %d:\n got: %s\nwant: %s", i, lines[i], want)
		}
	}
}

func TestRenderNativeMultiAudioMasterPlaylistEdgeCases(t *testing.T) {
	// Duplicate names, control chars/quotes in names, multiple Default=true flags,
	// identical audio codecs deduplicated in CODECS, and leading '?' in query.
	video := NativeVideoRendition{
		Bandwidth: 0, // should floor to positive default
		Width:     3840,
		Height:    2160,
		Codec:     "hvc1.2.4.H153.90",
	}
	audios := []NativeAudioRendition{
		{Name: "English \"Main\"\r\n", Language: "", Channels: 0, Codec: "mp4a.40.2", Default: true},
		{Name: "English \"Main\"", Language: "eng", Channels: 6, Codec: "mp4a.40.2", Default: true},
	}

	got := renderNativeMultiAudioMasterPlaylist(video, audios, "?api_key=tok")

	if strings.Count(got, "DEFAULT=YES") != 1 {
		t.Fatalf("expected exactly one DEFAULT=YES, got:\n%s", got)
	}
	if !strings.Contains(got, `NAME="English 'Main'"`) {
		t.Fatalf("expected sanitized quotes/newlines in first NAME, got:\n%s", got)
	}
	if !strings.Contains(got, `NAME="English 'Main' (2)"`) {
		t.Fatalf("expected deduplicated second NAME, got:\n%s", got)
	}
	if !strings.Contains(got, `LANGUAGE="und"`) || !strings.Contains(got, `CHANNELS="2"`) {
		t.Fatalf("expected und/2 fallbacks, got:\n%s", got)
	}
	if !strings.Contains(got, `URI="audio-0/main.m3u8?api_key=tok"`) || !strings.Contains(got, `URI="audio-1/main.m3u8?api_key=tok"`) {
		t.Fatalf("expected distinct positional audio URIs, got:\n%s", got)
	}
	if !strings.Contains(got, `CODECS="hvc1.2.4.H153.90,mp4a.40.2"`) {
		t.Fatalf("expected deduplicated CODECS, got:\n%s", got)
	}
	if !strings.Contains(got, "BANDWIDTH=1000000") {
		t.Fatalf("expected positive default BANDWIDTH floor, got:\n%s", got)
	}
}

func TestNativeMultiAudioEligibleMatrix(t *testing.T) {
	basePlan := func() transcode.Plan {
		return transcode.Plan{
			Container:        "mp4",
			VideoCodec:       "copy",
			VideoCopyCodec:   "h264",
			AudioCodec:       "copy",
			AudioCopyCodec:   "aac",
			VideoStreamIndex: 0,
			AudioStreamIndex: 1,
			DurationTicks:    60 * media.TicksPerSecond,
			SegmentSeconds:   4,
			HLS:              transcode.HLSPlan{SegmentType: "fmp4"},
		}
	}
	baseFile := func(container string, streams []media.Stream) library.MediaFile {
		return library.MediaFile{
			Item: library.Item{
				ID:   "item-multi",
				Type: "Movie",
				Media: &media.Info{
					Container:     container,
					DurationTicks: 60 * media.TicksPerSecond,
					Streams:       streams,
				},
			},
			SourceID:  "src-1",
			Container: container,
			ETag:      `"etag-multi"`,
		}
	}

	twoAudioStreams := []media.Stream{
		{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Index: 1, CodecType: "audio", Codec: "aac", Language: "eng", Channels: 2},
		{Index: 2, CodecType: "audio", Codec: "ac3", Language: "jpn", Channels: 6},
	}

	cases := []struct {
		name string
		plan func() transcode.Plan
		file func() library.MediaFile
		want bool
	}{
		{
			name: "eligible MKV H264 + AAC + AC3",
			plan: basePlan,
			file: func() library.MediaFile { return baseFile("matroska,webm", twoAudioStreams) },
			want: true,
		},
		{
			name: "eligible MP4 HEVC + Opus + FLAC + extra unsupported TrueHD not selected",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCopyCodec = "hevc"
				p.AudioCopyCodec = "opus"
				return p
			},
			file: func() library.MediaFile {
				return baseFile("mp4", []media.Stream{
					{Index: 0, CodecType: "video", Codec: "hevc", Width: 3840, Height: 2160},
					{Index: 1, CodecType: "audio", Codec: "opus", Language: "eng", Channels: 2},
					{Index: 2, CodecType: "audio", Codec: "flac", Language: "jpn", Channels: 2},
					{Index: 3, CodecType: "audio", Codec: "truehd", Language: "eng", Channels: 8},
				})
			},
			want: true,
		},
		{
			name: "ineligible single audio track",
			plan: basePlan,
			file: func() library.MediaFile {
				return baseFile("mp4", twoAudioStreams[:2])
			},
			want: false,
		},
		{
			name: "ineligible second audio track is unsupported DTS",
			plan: basePlan,
			file: func() library.MediaFile {
				return baseFile("mkv", []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, CodecType: "audio", Codec: "aac", Language: "eng", Channels: 2},
					{Index: 2, CodecType: "audio", Codec: "dts", Language: "jpn", Channels: 6},
				})
			},
			want: false,
		},
		{
			name: "ineligible selected audio track is TrueHD even with two other eligible tracks",
			plan: func() transcode.Plan {
				p := basePlan()
				p.AudioStreamIndex = 3
				p.AudioCopyCodec = "truehd"
				return p
			},
			file: func() library.MediaFile {
				return baseFile("mkv", []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, CodecType: "audio", Codec: "aac", Language: "eng", Channels: 2},
					{Index: 2, CodecType: "audio", Codec: "ac3", Language: "jpn", Channels: 6},
					{Index: 3, CodecType: "audio", Codec: "truehd", Language: "eng", Channels: 8},
				})
			},
			want: false,
		},
		{
			name: "ineligible MPEG-TS segment type",
			plan: func() transcode.Plan {
				p := basePlan()
				p.HLS.SegmentType = "mpegts"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", twoAudioStreams) },
			want: false,
		},
		{
			name: "ineligible audio-only plan (no video)",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoStreamIndex = -1
				p.VideoCodec = ""
				p.VideoCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", twoAudioStreams) },
			want: false,
		},
		{
			name: "ineligible Dolby Vision video",
			plan: basePlan,
			file: func() library.MediaFile {
				streams := append([]media.Stream(nil), twoAudioStreams...)
				streams[0].VideoRange = "DOVI"
				return baseFile("mkv", streams)
			},
			want: false,
		},
		{
			name: "ineligible video transcode",
			plan: func() transcode.Plan {
				p := basePlan()
				p.VideoCodec = "h264"
				p.VideoCopyCodec = ""
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", twoAudioStreams) },
			want: false,
		},
		{
			name: "ineligible subtitle burn-in",
			plan: func() transcode.Plan {
				p := basePlan()
				p.Subtitle.Mode = "burn"
				return p
			},
			file: func() library.MediaFile { return baseFile("mp4", twoAudioStreams) },
			want: false,
		},
		{
			name: "ineligible external audio stream does not count",
			plan: basePlan,
			file: func() library.MediaFile {
				return baseFile("mkv", []media.Stream{
					{Index: 0, CodecType: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, CodecType: "audio", Codec: "aac", Language: "eng", Channels: 2},
					{Index: 2, CodecType: "audio", Codec: "aac", Language: "jpn", Channels: 2, IsExternal: true},
				})
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nativeMultiAudioEligible(tc.plan(), tc.file()); got != tc.want {
				t.Fatalf("nativeMultiAudioEligible = %v, want %v", got, tc.want)
			}
		})
	}
}
