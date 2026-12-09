package hlsmanifest

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
)

func TestMasterPlaylistAndValidation(t *testing.T) {
	child := "main.m3u8?api_key=A%2FB%2BC%3D&PlaySessionId=s1"
	got, err := MasterPlaylist(child, 4_128_000, 1920, 1080)
	if err != nil {
		t.Fatalf("MasterPlaylist: %v", err)
	}
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-STREAM-INF:BANDWIDTH=4128000,RESOLUTION=1920x1080\n" + child + "\n"
	if string(got) != want {
		t.Fatalf("MasterPlaylist = %q, want %q", got, want)
	}

	audioOnly, err := MasterPlaylist("/emby/Videos/1/main.m3u8?api_key=tok", 128_000, 0, 0)
	if err != nil || strings.Contains(string(audioOnly), "RESOLUTION") {
		t.Fatalf("audioOnly = (%q, %v)", audioOnly, err)
	}

	for _, tc := range []struct {
		url           string
		bw            int64
		width, height int
	}{
		{"main.m3u8", 0, 0, 0},
		{"main.m3u8", -10, 0, 0},
		{"main.m3u8", 1000, 1920, 0},
		{"main.m3u8", 1000, 0, 1080},
		{"main.m3u8", 1000, -1, 1080},
		{"https://evil.example/main.m3u8", 1000, 0, 0},
		{"../escape.m3u8", 1000, 0, 0},
		{"main.m3u8\n#EXT-X-ENDLIST", 1000, 0, 0},
	} {
		if _, err := MasterPlaylist(tc.url, tc.bw, tc.width, tc.height); !errors.Is(err, ErrInvalid) {
			t.Errorf("MasterPlaylist(%+v) = %v, want ErrInvalid", tc, err)
		}
	}
}

func TestVODPlaylistTargetDurationAndBounds(t *testing.T) {
	segments := []Segment{
		{Number: 0, StartTicks: 0, DurationTicks: 30_000_001},
		{Number: 1, StartTicks: 30_000_001, DurationTicks: 23_333_333},
		{Number: 2, StartTicks: 53_333_334, DurationTicks: 46_666_666},
	}
	if td := TargetDuration(segments); td != 5 {
		t.Fatalf("TargetDuration = %d, want 5", td)
	}
	if got := FormatTicksDuration(34_567_890); got != "3.4567890" {
		t.Fatalf("FormatTicksDuration = %q", got)
	}

	tl := Timeline{TargetDuration: TargetDuration(segments), Segments: segments}
	body, err := VODPlaylist(tl, 34_567_890, func(s Segment) string {
		return fmt.Sprintf("segment-%06d.ts?api_key=tok", s.Number)
	})
	if err != nil {
		t.Fatalf("VODPlaylist: %v", err)
	}
	text := string(body)
	if !strings.Contains(text, "#EXT-X-TARGETDURATION:5\n") ||
		!strings.Contains(text, "#EXT-X-START:TIME-OFFSET=3.4567890,PRECISE=YES\n") ||
		strings.Count(text, "#EXT-X-DISCONTINUITY\n") != 2 ||
		!strings.HasSuffix(text, "#EXT-X-ENDLIST\n") {
		t.Fatalf("unexpected VODPlaylist:\n%s", text)
	}

	// Nearest-integer RFC 8216 rounding check.
	if _, err := VODPlaylist(Timeline{TargetDuration: 4, Segments: []Segment{{DurationTicks: 44_999_999}}}, 0, func(Segment) string { return "s0.ts" }); err != nil {
		t.Fatalf("expected 4.4999999s to fit target 4: %v", err)
	}
	if _, err := VODPlaylist(Timeline{TargetDuration: 4, Segments: []Segment{{DurationTicks: 45_000_000}}}, 0, func(Segment) string { return "s0.ts" }); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expected 4.5s to exceed target 4: %v", err)
	}

	// Overflow and segment count limit checks.
	overflow := Timeline{TargetDuration: math.MaxInt, Segments: []Segment{
		{Number: 0, DurationTicks: math.MaxInt64},
		{Number: 1, StartTicks: math.MaxInt64, DurationTicks: 1},
	}}
	if _, err := VODPlaylist(overflow, 0, func(Segment) string { return "s.ts" }); !errors.Is(err, ErrInvalid) {
		t.Fatalf("overflow = %v, want ErrInvalid", err)
	}
	tooMany := Timeline{TargetDuration: 1, Segments: make([]Segment, MaxSegments+1)}
	if _, err := VODPlaylist(tooMany, 0, func(Segment) string { return "s.ts" }); !errors.Is(err, ErrLimit) {
		t.Fatalf("tooMany = %v, want ErrLimit", err)
	}

	// Callback mutation cannot corrupt validated snapshot.
	snapTL := Timeline{TargetDuration: 2, Segments: []Segment{
		{Number: 0, StartTicks: 0, DurationTicks: TicksPerSecond},
		{Number: 1, StartTicks: TicksPerSecond, DurationTicks: 2 * TicksPerSecond},
	}}
	snapOut, err := VODPlaylist(snapTL, 0, func(seg Segment) string {
		if seg.Number == 0 {
			snapTL.Segments[1].DurationTicks = -1
		}
		return fmt.Sprintf("seg-%d.ts", seg.Number)
	})
	if err != nil || !strings.Contains(string(snapOut), "#EXTINF:2.0000000,\nseg-1.ts") {
		t.Fatalf("snapshot violated: %q, %v", snapOut, err)
	}
}

func TestSubtitleVODPlaylist(t *testing.T) {
	tl := Timeline{
		TargetDuration: 6,
		Segments: []Segment{
			{Number: 0, StartTicks: 0, DurationTicks: 6 * TicksPerSecond},
			{Number: 1, StartTicks: 6 * TicksPerSecond, DurationTicks: 4 * TicksPerSecond},
		},
	}
	body, err := SubtitleVODPlaylist(tl, true, func(s Segment) string {
		return fmt.Sprintf("subtitles-0-segment-%06d.vtt?api_key=tok", s.Number)
	})
	if err != nil {
		t.Fatalf("SubtitleVODPlaylist: %v", err)
	}
	text := string(body)
	if strings.Count(text, "#EXT-X-DISCONTINUITY\n") != 2 ||
		!strings.Contains(text, "#EXTINF:6.0000000,\nsubtitles-0-segment-000000.vtt?api_key=tok\n") ||
		!strings.Contains(text, "#EXTINF:4.0000000,\nsubtitles-0-segment-000001.vtt?api_key=tok\n") ||
		!strings.HasSuffix(text, "#EXT-X-ENDLIST\n") {
		t.Fatalf("unexpected subtitle playlist:\n%s", text)
	}
	if _, err := SubtitleVODPlaylist(tl, false, func(Segment) string { return "../bad.vtt" }); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unsafe subtitle URL = %v, want ErrInvalid", err)
	}
}

func TestGeneratedWindowPlaylistTSAndFMP4(t *testing.T) {
	segs := []Segment{
		{Number: 0, StartTicks: 0, DurationTicks: 6 * TicksPerSecond},
		{Number: 1, StartTicks: 6 * TicksPerSecond, DurationTicks: 4 * TicksPerSecond},
	}

	tsBody, err := GeneratedWindowPlaylist(GeneratedWindowSpec{
		SegmentType:        SegmentTypeMPEGTS,
		TargetDuration:     6,
		TotalDurationTicks: 10 * TicksPerSecond,
		StartTicks:         3 * TicksPerSecond,
		Segments:           segs,
		SegmentURL: func(n int) string {
			return AppendQueryParam(fmt.Sprintf("/emby/Videos/m/window-segment-%06d.ts?api_key=t", n), GeneratedWindowGraphQuery, "g1")
		},
	})
	if err != nil {
		t.Fatalf("GeneratedWindowPlaylist TS: %v", err)
	}
	tsText := string(tsBody)
	if !strings.Contains(tsText, "#EXT-X-VERSION:3\n") ||
		!strings.Contains(tsText, "#EXT-X-INDEPENDENT-SEGMENTS\n") ||
		!strings.Contains(tsText, "#EXT-X-START:TIME-OFFSET=3.0000000,PRECISE=YES\n") ||
		strings.Contains(tsText, "#EXT-X-MAP:") ||
		strings.Count(tsText, "#EXT-X-DISCONTINUITY\n") != 2 {
		t.Fatalf("unexpected TS generated window playlist:\n%s", tsText)
	}

	fmp4Body, err := GeneratedWindowPlaylist(GeneratedWindowSpec{
		SegmentType:        SegmentTypeFMP4,
		TargetDuration:     6,
		TotalDurationTicks: 10 * TicksPerSecond,
		StartTicks:         0,
		Segments:           segs,
		SegmentURL: func(n int) string {
			return fmt.Sprintf("/emby/Videos/m/window-segment-%06d.m4s?GobyHlsWindowGraphId=g1", n)
		},
		InitURL: func(n int) string {
			return fmt.Sprintf("/emby/Videos/m/window-init-%06d.mp4?GobyHlsWindowGraphId=g1", n)
		},
	})
	if err != nil {
		t.Fatalf("GeneratedWindowPlaylist fMP4: %v", err)
	}
	fmp4Text := string(fmp4Body)
	if !strings.Contains(fmp4Text, "#EXT-X-VERSION:7\n") ||
		strings.Count(fmp4Text, "#EXT-X-MAP:URI=") != 2 ||
		!strings.HasSuffix(fmp4Text, "#EXT-X-ENDLIST\n") {
		t.Fatalf("unexpected fMP4 generated window playlist:\n%s", fmp4Text)
	}

	// Uncertified endpoint total mismatch must fail.
	if _, err := GeneratedWindowPlaylist(GeneratedWindowSpec{
		SegmentType:        SegmentTypeMPEGTS,
		TargetDuration:     6,
		TotalDurationTicks: 10*TicksPerSecond + 1,
		Segments:           segs,
		SegmentURL:         func(n int) string { return fmt.Sprintf("seg-%d.ts", n) },
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("endpoint mismatch = %v, want ErrInvalid", err)
	}
}

func TestMultiAudioMasterPlaylistAndHelpers(t *testing.T) {
	video := VideoRendition{
		StreamIndex: 0,
		Bandwidth:   8_500_000,
		Width:       1920,
		Height:      1080,
		FrameRate:   23.976,
		Codec:       "avc1.640028",
	}
	audios := []AudioRendition{
		{Index: 0, Name: "English \"Stereo\"\r\n", Language: "ENG", Channels: 2, Codec: "mp4a.40.2", Default: true},
		{Index: 1, Name: "English \"Stereo\"", Language: "", Channels: 0, Codec: "ac-3", Default: true},
	}

	got := RenderMultiAudioMasterPlaylistWithBase(video, audios, "hls2/p1/multiaudio/", "?PlaySessionId=ps1")
	if !strings.Contains(got, "#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n") {
		t.Fatalf("missing v7 header:\n%s", got)
	}
	if strings.Count(got, "DEFAULT=YES") != 1 {
		t.Fatalf("expected single DEFAULT=YES:\n%s", got)
	}
	if !strings.Contains(got, `NAME="English 'Stereo'"`) || !strings.Contains(got, `NAME="English 'Stereo' (2)"`) {
		t.Fatalf("expected sanitized & deduplicated names:\n%s", got)
	}
	if !strings.Contains(got, `LANGUAGE="eng"`) || !strings.Contains(got, `LANGUAGE="und",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2"`) {
		t.Fatalf("expected normalized language/channels:\n%s", got)
	}
	if !strings.Contains(got, `FRAME-RATE=23.976`) || !strings.Contains(got, `CODECS="avc1.640028,mp4a.40.2,ac-3"`) || !strings.Contains(got, `AUDIO="audio"`) {
		t.Fatalf("missing stream-inf attributes:\n%s", got)
	}
	if !strings.Contains(got, "hls2/p1/multiaudio/video/main.m3u8?PlaySessionId=ps1\n") {
		t.Fatalf("missing basePath on video URI:\n%s", got)
	}
}

func TestRewritePlaylistURIsAndURLValidation(t *testing.T) {
	in := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:6.0000000,\nseg-0.m4s\n#EXT-X-ENDLIST\n"
	out, err := RewritePlaylistURIs(in, func(uri string) (string, error) {
		return AppendQuery(uri, "goby_ticket=signed123"), nil
	})
	if err != nil {
		t.Fatalf("RewritePlaylistURIs: %v", err)
	}
	want := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.mp4?goby_ticket=signed123\"\n#EXTINF:6.0000000,\nseg-0.m4s?goby_ticket=signed123\n#EXT-X-ENDLIST\n"
	if out != want {
		t.Fatalf("RewritePlaylistURIs =\n%s\nwant:\n%s", out, want)
	}

	if _, err := RewritePlaylistURIs(in, func(string) (string, error) {
		return "https://evil.example/seg.m4s", nil
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unsafe rewritten URI = %v, want ErrInvalid", err)
	}

	for _, bad := range []string{
		"", "http://a/b", "//a/b", "a/../b", "%2e%2e/b", "a%0a.m3u8", "a?x=%ff", "a#frag",
	} {
		if ValidURL(bad) {
			t.Errorf("ValidURL(%q) = true, want false", bad)
		}
	}
	for _, good := range []string{
		"main.m3u8", "/emby/Videos/1/seg.ts?api_key=a%2Bb", "%E7%89%87.ts?t=1",
	} {
		if !ValidURL(good) {
			t.Errorf("ValidURL(%q) = false, want true", good)
		}
	}

	// Race-detector concurrent playlist rendering check.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := MasterPlaylist("main.m3u8?t=1", 2_000_000, 1280, 720); err != nil {
					t.Errorf("concurrent MasterPlaylist: %v", err)
				}
				_ = RenderMultiAudioMasterPlaylist(VideoRendition{Bandwidth: 4_000_000, Codec: "avc1.640028"}, []AudioRendition{{Name: "EN", Codec: "mp4a.40.2"}}, "t=1")
			}
		}()
	}
	wg.Wait()
}
