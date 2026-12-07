package server

import (
	"net/url"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/playback"
	"github.com/moooyo/goby/internal/transcode"
)

func hlsGeneratedMaster(session *hlsSession, resource, token string, start int64) ([]byte, error) {
	view, err := hlsSubtitleRequestView(nil, session)
	if err != nil {
		return nil, err
	}
	return hlsGeneratedMasterView(session, resource, token, start, view, "")
}

func TestGeneratedHLSMasterUsesDistinctScopedVariantURLs(t *testing.T) {
	plan := transcode.Plan{Container: "mp4", HLS: transcode.HLSPlan{SegmentType: "fmp4", RenditionCount: 2}, VideoBitrate: 2000000, AudioBitrate: 128000, FrameRate: 24}
	plan.HLS.Renditions[0] = transcode.HLSRendition{Width: 1280, Height: 720, VideoBitrate: 2000000}
	plan.HLS.Renditions[1] = transcode.HLSRendition{Width: 640, Height: 360, VideoBitrate: 500000}
	plan.HLS.Subtitles = transcode.HLSSubtitlePlan{Count: 1, Tracks: [transcode.MaxHLSSubtitleTracks]transcode.HLSSubtitleTrack{{StreamIndex: 3, Codec: "subrip"}}}
	session := &hlsSession{id: "revision", key: hlsKey{plan: plan, scope: transcode.Scope{ItemID: "movie", SourceID: "source", PlaySessionID: "play", DeviceID: "device"}}, output: playback.Source{Info: media.Info{Bitrate: 2400000}}}
	data, err := hlsGeneratedMaster(session, "Videos", "A/B+C", 1234)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "#EXT-X-STREAM-INF:") != 2 || !strings.Contains(string(data), "#EXT-X-MEDIA:TYPE=SUBTITLES") || !strings.Contains(string(data), "/subtitles-0.m3u8?") {
		t.Fatalf("missing HLS graph: %s", data)
	}
	var children []string
	for _, line := range strings.Split(string(data), "\n") {
		if line != "" && line[0] != '#' {
			children = append(children, line)
			parsed, err := url.Parse(line)
			if err != nil || parsed.Query().Get("api_key") != "A/B+C" || parsed.Query().Get("PlaySessionId") != "play" || parsed.Query().Get("GobyHlsId") != "revision" {
				t.Fatalf("lost scope: %s", line)
			}
		}
	}
	if len(children) != 2 || children[0] == children[1] || !strings.Contains(children[0], "v0.m3u8") || !strings.Contains(children[1], "v1.m3u8") {
		t.Fatalf("aliased variants: %v", children)
	}
	for _, name := range []string{"v0.m3u8", "v1-init.mp4", "v0-segment-000000.m4s"} {
		if !hlsPlanArtifact(plan, name) {
			t.Errorf("missing generated artifact %s", name)
		}
	}
	for _, name := range []string{"v2.m3u8", "main.m3u8", "init.mp4", "v0-segment-000000.ts", "../v0.m3u8", "subtitle.ass"} {
		if hlsPlanArtifact(plan, name) {
			t.Errorf("accepted unrelated artifact %s", name)
		}
	}
}

func TestGeneratedHLSStartHintOnlyPinsZeroForUnfinishedVideoEvents(t *testing.T) {
	const header = "#EXTM3U\n"
	const body = "#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n"
	const media = "#EXTINF:6.0000000,\n/emby/Videos/movie/hls2/revision/segment-000000.ts\n"
	const event = header + body + "#EXT-X-PLAYLIST-TYPE:EVENT\n" + media
	const endedEvent = event + "#EXT-X-ENDLIST\n"
	const vod = header + body + "#EXT-X-PLAYLIST-TYPE:VOD\n" + media + "#EXT-X-ENDLIST\n"
	const untyped = header + body + media
	const zero = "#EXT-X-START:TIME-OFFSET=0.0000000,PRECISE=YES\n"
	const resume = "#EXT-X-START:TIME-OFFSET=1.5000000,PRECISE=YES\n"
	video := transcode.Plan{DurationTicks: 6 * 10000000, VideoStreamIndex: 0}
	audio := video
	audio.VideoStreamIndex = -1
	stream := video
	stream.SourceMode, stream.DurationTicks = "stream", 0
	unknownDuration := video
	unknownDuration.DurationTicks = 0
	for _, tc := range []struct {
		name, manifest string
		plan           transcode.Plan
		start          int64
		hint           string
	}{
		{"unfinished finite video", event, video, 0, zero},
		{"finished event", endedEvent, video, 0, ""},
		{"finished VOD", vod, video, 0, ""},
		{"untyped playlist", untyped, video, 0, ""},
		{"audio only", event, audio, 0, ""},
		{"live source", event, stream, 0, ""},
		{"unknown duration", event, unknownDuration, 0, ""},
		{"unfinished resume", event, video, 15000000, resume},
		{"finished resume", endedEvent, video, 15000000, resume},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := header + tc.hint + strings.TrimPrefix(tc.manifest, header)
			if got := string(withGeneratedHLSStartHint([]byte(tc.manifest), tc.plan, tc.start)); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}

func TestManualHLSRequestsConstructAdaptiveFragmentedAndSubtitleOutputs(t *testing.T) {
	decision := hlsRequestTestPlan(t, map[string]string{"SegmentContainer": "fmp4", "EnableAdaptiveBitrate": "true"}, hlsRequestTestSource(), hlsRequestTestLimits())
	if decision.Plan.Container != "mp4" || decision.Plan.HLS.RenditionCount < 2 {
		t.Fatalf("manual ladder = %+v", decision.Plan)
	}
	source := hlsRequestTestSource()
	source.Info.Streams = append(source.Info.Streams, media.Stream{Index: 12, CodecType: "subtitle", Codec: "subrip", IsTextSubtitleStream: true})
	decision = hlsRequestTestPlan(t, map[string]string{"SubtitleStreamIndex": "12", "ManifestSubtitles": "vtt", "MaxManifestSubtitles": "10"}, source, hlsRequestTestLimits())
	if !transcode.HasHLSSubtitles(*decision.Plan) || decision.SubtitleView.SelectedStreamIndex != 12 {
		t.Fatalf("manual subtitle = %+v", decision.Plan)
	}
}
