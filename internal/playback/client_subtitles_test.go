package playback

import (
	"reflect"
	"strings"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func mkvClientSubtitleTestSource(subtitle media.Stream) Source {
	source := conversionTestSource()
	source.Path = "/media/movie.mkv"
	source.Info.Container = "matroska,webm"
	source.Info.Streams[3] = subtitle
	return source
}

func TestPlanConversionClientPGSNegotiatesDirectStreamExternalSup(t *testing.T) {
	for _, formatSelector := range []string{"hdmv_pgs_subtitle", "sup"} {
		t.Run(formatSelector, func(t *testing.T) {
			pgs := media.Stream{
				Index:                12,
				Codec:                "hdmv_pgs_subtitle",
				CodecType:            "subtitle",
				Language:             "eng",
				IsTextSubtitleStream: false,
			}
			source := mkvClientSubtitleTestSource(pgs)
			request := conversionTestRequest()
			request.SubtitleStreamIndex = profileTestPtr(pgs.Index)
			request.DeviceProfile.DeclaredFeatures = []string{FeatureClientPGSV1}
			request.DeviceProfile.TranscodingProfiles[0].ManifestSubtitles = "vtt"
			request.DeviceProfile.SubtitleProfiles = []SubtitleProfile{
				{Format: formatSelector, Method: SubtitleDeliveryMethodExternal},
				{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
			}

			decision := conversionTestPlan(t, source, request, conversionTestLimits())
			if decision.Method != "DirectStream" || decision.Plan.VideoCodec != "copy" || decision.Plan.AudioCodec != "copy" {
				t.Fatalf("expected DirectStream video/audio copy remux, got method=%q plan=%+v", decision.Method, decision.Plan)
			}
			if decision.Plan.Subtitle.Mode != "" || transcode.HasHLSSubtitles(*decision.Plan) {
				t.Fatalf("expected no burn-in or HLS VTT subtitle rendition, got plan=%+v", decision.Plan)
			}
			if decision.Output.SubtitleMethod != SubtitleDeliveryMethodExternal || decision.Output.SubtitleFormat != "sup" {
				t.Fatalf("expected External sup subtitle delivery, got method=%q format=%q", decision.Output.SubtitleMethod, decision.Output.SubtitleFormat)
			}
			if decision.Output.DefaultSubtitleStreamIndex == nil || *decision.Output.DefaultSubtitleStreamIndex != pgs.Index {
				t.Fatalf("expected DefaultSubtitleStreamIndex=%d, got %v", pgs.Index, decision.Output.DefaultSubtitleStreamIndex)
			}
		})
	}
}

func TestPlanConversionPGSLegacyClientWithoutFeatureFallsBackToBurnIn(t *testing.T) {
	pgs := media.Stream{
		Index:                12,
		Codec:                "hdmv_pgs_subtitle",
		CodecType:            "subtitle",
		Language:             "eng",
		IsTextSubtitleStream: false,
	}
	source := mkvClientSubtitleTestSource(pgs)
	request := conversionTestRequest()
	request.SubtitleStreamIndex = profileTestPtr(pgs.Index)
	request.DeviceProfile.SubtitleProfiles = []SubtitleProfile{
		{Format: "hdmv_pgs_subtitle,sup", Method: SubtitleDeliveryMethodExternal},
		{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
	}

	decision := conversionTestPlan(t, source, request, conversionTestLimits())
	if decision.Method != "Transcode" || decision.Plan.VideoCodec == "copy" {
		t.Fatalf("expected video transcode burn-in without %s, got method=%q plan=%+v", FeatureClientPGSV1, decision.Method, decision.Plan)
	}
	if decision.Plan.Subtitle.Mode != "burn" || decision.Plan.Subtitle.StreamIndex != pgs.Index {
		t.Fatalf("expected burn-in subtitle plan for stream %d, got %+v", pgs.Index, decision.Plan.Subtitle)
	}
	if decision.Output.SubtitleMethod != SubtitleDeliveryMethodEncode {
		t.Fatalf("expected Encode subtitle method, got %q", decision.Output.SubtitleMethod)
	}
}

func TestPlanConversionClientASSNegotiatesDirectStreamExternalASS(t *testing.T) {
	for _, tc := range []struct {
		codec      string
		wantFormat string
	}{
		{"ass", "ass"},
		{"ssa", "ssa"},
	} {
		t.Run(tc.codec, func(t *testing.T) {
			ass := media.Stream{
				Index:                12,
				Codec:                tc.codec,
				CodecType:            "subtitle",
				Language:             "jpn",
				IsTextSubtitleStream: true,
			}
			source := mkvClientSubtitleTestSource(ass)
			request := conversionTestRequest()
			request.IsPlayback = profileTestPtr(true)
			request.SubtitleStreamIndex = profileTestPtr(ass.Index)
			request.DeviceProfile.DeclaredFeatures = []string{MSEHLSExternalTextFeature, FeatureClientASSV1}
			request.DeviceProfile.TranscodingProfiles[0].ManifestSubtitles = "vtt"
			request.DeviceProfile.SubtitleProfiles = []SubtitleProfile{
				{Format: "vtt", Method: SubtitleDeliveryMethodHls, Container: "ts", Protocol: "hls"},
				{Format: "vtt", Method: SubtitleDeliveryMethodExternal},
				{Format: "ass,ssa", Method: SubtitleDeliveryMethodExternal},
				{Format: "ass,ssa", Method: SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
			}

			if _, _, ok := HLSExternalTextCandidate(source, request, conversionTestLimits()); ok {
				t.Fatalf("HLSExternalTextCandidate should defer to native external %s when %s is declared", tc.codec, FeatureClientASSV1)
			}

			decision := conversionTestPlan(t, source, request, conversionTestLimits())
			if decision.Method != "DirectStream" || decision.Plan.VideoCodec != "copy" || decision.Plan.AudioCodec != "copy" {
				t.Fatalf("expected DirectStream video/audio copy remux, got method=%q plan=%+v", decision.Method, decision.Plan)
			}
			if decision.Plan.Subtitle.Mode != "" || transcode.HasHLSSubtitles(*decision.Plan) {
				t.Fatalf("expected no VTT HLS rendition or burn-in, got plan=%+v", decision.Plan)
			}
			if decision.Output.SubtitleMethod != SubtitleDeliveryMethodExternal || decision.Output.SubtitleFormat != tc.wantFormat {
				t.Fatalf("expected External %q delivery, got method=%q format=%q", tc.wantFormat, decision.Output.SubtitleMethod, decision.Output.SubtitleFormat)
			}
		})
	}
}

func TestPlanConversionPGSDisableSubtitleExtractionPolicy(t *testing.T) {
	t.Run("embedded falls back to burn-in", func(t *testing.T) {
		pgs := media.Stream{
			Index:                12,
			Codec:                "hdmv_pgs_subtitle",
			CodecType:            "subtitle",
			Language:             "eng",
			IsTextSubtitleStream: false,
		}
		source := mkvClientSubtitleTestSource(pgs)
		source.DisableSubtitleExtraction = true
		request := conversionTestRequest()
		request.SubtitleStreamIndex = profileTestPtr(pgs.Index)
		request.DeviceProfile.DeclaredFeatures = []string{FeatureClientPGSV1}
		request.DeviceProfile.SubtitleProfiles = []SubtitleProfile{
			{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodExternal},
			{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
		}

		decision := conversionTestPlan(t, source, request, conversionTestLimits())
		if decision.Method != "Transcode" || decision.Plan.VideoCodec == "copy" || decision.Plan.Subtitle.Mode != "burn" {
			t.Fatalf("expected burn-in fallback when DisableSubtitleExtraction=true for embedded PGS, got method=%q plan=%+v", decision.Method, decision.Plan)
		}
		if decision.Output.SubtitleMethod != SubtitleDeliveryMethodEncode {
			t.Fatalf("expected Encode subtitle method, got %q", decision.Output.SubtitleMethod)
		}
	})

	t.Run("sidecar external still negotiates external sup", func(t *testing.T) {
		pgs := media.Stream{
			Index:                65536,
			Codec:                "hdmv_pgs_subtitle",
			CodecType:            "subtitle",
			Language:             "eng",
			IsExternal:           true,
			IsTextSubtitleStream: false,
			SubtitleTag:          strings.Repeat("a", 64),
		}
		source := mkvClientSubtitleTestSource(pgs)
		source.DisableSubtitleExtraction = true
		request := conversionTestRequest()
		request.SubtitleStreamIndex = profileTestPtr(pgs.Index)
		request.DeviceProfile.DeclaredFeatures = []string{FeatureClientPGSV1}
		request.DeviceProfile.SubtitleProfiles = []SubtitleProfile{
			{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodExternal},
			{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodEncode, Container: "ts", Protocol: "hls"},
		}

		decision := conversionTestPlan(t, source, request, conversionTestLimits())
		if decision.Method != "DirectStream" || decision.Plan.VideoCodec != "copy" || decision.Plan.Subtitle.Mode != "" {
			t.Fatalf("expected DirectStream external sup for sidecar PGS even with DisableSubtitleExtraction=true, got method=%q plan=%+v", decision.Method, decision.Plan)
		}
		if decision.Output.SubtitleMethod != SubtitleDeliveryMethodExternal || decision.Output.SubtitleFormat != "sup" {
			t.Fatalf("expected External sup subtitle delivery, got method=%q format=%q", decision.Output.SubtitleMethod, decision.Output.SubtitleFormat)
		}
	})
}

func TestExternalSubtitleCandidateFormatsClientPGSFeatureGate(t *testing.T) {
	source := profileTestSource()
	source.Info.Streams = append(source.Info.Streams,
		media.Stream{Index: 20, Codec: "hdmv_pgs_subtitle", CodecType: "subtitle", Language: "eng"},
		media.Stream{Index: 65536, Codec: "hdmv_pgs_subtitle", CodecType: "subtitle", Language: "zho", IsExternal: true},
		media.Stream{Index: 65537, Codec: "dvd_subtitle", CodecType: "subtitle", Language: "eng", IsExternal: true},
	)
	profile := &DeviceProfile{
		SubtitleProfiles: []SubtitleProfile{
			{Format: "srt", Method: SubtitleDeliveryMethodExternal},
			{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodExternal},
		},
	}

	if got := ExternalSubtitleCandidateFormats(source, profile); !reflect.DeepEqual(got, map[int]string{12: "srt"}) {
		t.Fatalf("legacy profile without %s advertised bitmap formats: %v", FeatureClientPGSV1, got)
	}

	profile.DeclaredFeatures = []string{FeatureClientPGSV1}
	wantAll := map[int]string{12: "srt", 20: "sup", 65536: "sup"}
	if got := ExternalSubtitleCandidateFormats(source, profile); !reflect.DeepEqual(got, wantAll) {
		t.Fatalf("PGS-capable profile formats = %v, want %v", got, wantAll)
	}

	source.DisableSubtitleExtraction = true
	wantSidecarOnly := map[int]string{65536: "sup"}
	if got := ExternalSubtitleCandidateFormats(source, profile); !reflect.DeepEqual(got, wantSidecarOnly) {
		t.Fatalf("DisableSubtitleExtraction formats = %v, want %v", got, wantSidecarOnly)
	}
}
