package playback

import (
	"slices"
	"testing"

	"github.com/moooyo/goby/internal/media"
	"github.com/moooyo/goby/internal/transcode"
)

func TestHLSExternalTextPreservesTheAVPlanOnTextSelectionAndOff(t *testing.T) {
	for _, feature := range []string{NativeHLSExternalTextFeature, MSEHLSExternalTextFeature} {
		t.Run(feature, func(t *testing.T) { assertHLSExternalTextSelection(t, feature) })
	}
}

func assertHLSExternalTextSelection(t *testing.T, feature string) {
	t.Helper()
	source, request := hlsSubtitleFixture()
	request.IsPlayback = profileTestPtr(true)
	request.DeviceProfile.DeclaredFeatures = []string{feature}
	request.DeviceProfile.TranscodingProfiles[0].ManifestSubtitles = "vtt"
	request.DeviceProfile.SubtitleProfiles = append(request.DeviceProfile.SubtitleProfiles,
		SubtitleProfile{Format: "vtt", Method: SubtitleDeliveryMethodExternal},
		SubtitleProfile{Format: "hdmv_pgs_subtitle", Method: SubtitleDeliveryMethodEncode})
	var mediaPlan transcode.Plan
	for run, index := range []int{21, 12, -1, -1} {
		request.SubtitleStreamIndex = profileTestPtr(index)
		if run == 3 {
			request.SubtitleStreamIndex = nil
		}
		candidate, view, ok := HLSExternalTextCandidate(source, request, conversionTestLimits())
		if !ok || view.MSE != (feature == MSEHLSExternalTextFeature) || view.SelectedStreamIndex != index || !slices.Equal(view.TrackIndexes(), []int{12, 21}) {
			t.Fatalf("unexpected candidate for %d: %+v", index, view)
		}
		if len(candidate.DeviceProfile.SubtitleProfiles) != 2 || candidate.DeviceProfile.SubtitleProfiles[1].Method != SubtitleDeliveryMethodEncode ||
			candidate.DeviceProfile.TranscodingProfiles[0].ManifestSubtitles != "" {
			t.Fatal("external text did not preserve the bitmap declaration or still offered manifest subtitles")
		}
		conversion, err := PlanVideoConversion(source, candidate, conversionTestLimits())
		if err != nil || !view.MatchesOutput(conversion) {
			t.Fatalf("candidate was not negotiated as generated A/V-only HLS: %v", err)
		}
		if run == 0 {
			mediaPlan = *conversion.Plan
		} else if mediaPlan != *conversion.Plan {
			t.Fatal("caption selection changed the actual A/V plan")
		}
		old, err := PlanVideoConversion(source, request, conversionTestLimits())
		if err != nil || old.Plan == nil || !transcode.HasHLSSubtitles(*old.Plan) || request.DeviceProfile.TranscodingProfiles[0].ManifestSubtitles != "vtt" {
			t.Fatal("the finite opt-in candidate mutated normal negotiation")
		}
	}
}

func TestHLSExternalTextDoesNotAdmitUnqualifiedOutputs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Source, *Request, *ConversionLimits)
	}{
		{"no feature", func(_ *Source, r *Request, _ *ConversionLimits) { r.DeviceProfile.DeclaredFeatures = nil }},
		{"conflicting features", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.DeclaredFeatures = []string{NativeHLSExternalTextFeature, MSEHLSExternalTextFeature}
		}},
		{"selected outside bounded prefix", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.TranscodingProfiles[0].MaxManifestSubtitles = profileTestPtr(1)
		}},
		{"MSE mixed containers", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.TranscodingProfiles[0].Container = "ts,mp4"
		}},
		{"fMP4", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.TranscodingProfiles[0].Container = "mp4"
		}},
		{"MSE adaptive", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.TranscodingProfiles[0].EnableAdaptiveBitrate = profileTestPtr(true)
		}},
		{"no external VTT profile", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.SubtitleProfiles = r.DeviceProfile.SubtitleProfiles[:1]
		}},
		{"no playback", func(_ *Source, r *Request, _ *ConversionLimits) { r.IsPlayback = nil }},
		{"dynamic", func(_ *Source, r *Request, _ *ConversionLimits) { r.LiveStreamID = "live" }},
		{"unknown duration", func(s *Source, _ *Request, _ *ConversionLimits) { s.Info.DurationTicks = 0 }},
		{"no extraction", func(_ *Source, _ *Request, l *ConversionLimits) { l.DisableSubtitleExtraction = true }},
		{"no ASS conversion", func(_ *Source, _ *Request, l *ConversionLimits) { l.DisableAssToText = true }},
		{"sidecar", func(_ *Source, r *Request, _ *ConversionLimits) { r.SubtitleStreamIndex = profileTestPtr(18) }},
		{"bitmap", func(s *Source, r *Request, _ *ConversionLimits) {
			s.Info.Streams = append(s.Info.Streams, media.Stream{Index: 44, Codec: "hdmv_pgs_subtitle", CodecType: "subtitle"})
			r.SubtitleStreamIndex = profileTestPtr(44)
		}},
		{"not HLS", func(_ *Source, r *Request, _ *ConversionLimits) {
			r.DeviceProfile.TranscodingProfiles[0].Protocol = "http"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, request := hlsSubtitleFixture()
			limits := conversionTestLimits()
			request.IsPlayback = profileTestPtr(true)
			request.DeviceProfile.DeclaredFeatures = []string{MSEHLSExternalTextFeature}
			request.DeviceProfile.SubtitleProfiles = append(request.DeviceProfile.SubtitleProfiles, SubtitleProfile{Format: "vtt", Method: SubtitleDeliveryMethodExternal})
			request.SubtitleStreamIndex = profileTestPtr(21)
			tc.mutate(&source, &request, &limits)
			if _, _, ok := HLSExternalTextCandidate(source, request, limits); ok {
				t.Fatal("the finite native text view should not apply")
			}
		})
	}
}
