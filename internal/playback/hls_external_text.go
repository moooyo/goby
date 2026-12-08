package playback

import (
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/transcode"
)

// These offers opt in to player-owned text subtitles for a finite HLS
// presentation. Only the native offer can participate in native recovery.
const (
	NativeHLSExternalTextFeature = "GobyNativeHLSExternalTextV1"
	MSEHLSExternalTextFeature    = "GobyMSEHLSExternalTextV1"
)

// HLSExternalText is the bounded subtitle view of a registered A/V-only
// playback. It is deliberately separate from the encoder plan and its key.
type HLSExternalText struct {
	SelectedStreamIndex int
	MSE                 bool
	tracks              [transcode.MaxHLSSubtitleTracks]int
	count               int
}

func (view HLSExternalText) TrackIndexes() []int {
	return slices.Clone(view.tracks[:view.count])
}

// HLSExternalTextCandidate derives the opt-in conversion profile without
// changing direct playback or the request used by the normal HLS planner.
func HLSExternalTextCandidate(source Source, request Request, limits ConversionLimits) (Request, HLSExternalText, bool) {
	profile := request.DeviceProfile
	if profile == nil || request.IsPlayback == nil || !*request.IsPlayback || isFalse(request.EnableTranscoding) ||
		request.LiveStreamID != "" || isTrue(request.AutoOpenLiveStream) || source.Info.DurationTicks <= 0 ||
		source.DisableSubtitleExtraction || limits.DisableSubtitleExtraction {
		return request, HLSExternalText{}, false
	}
	native := slices.Contains(profile.DeclaredFeatures, NativeHLSExternalTextFeature)
	mse := slices.Contains(profile.DeclaredFeatures, MSEHLSExternalTextFeature)
	if native == mse { // Require an explicit, unambiguous transport offer.
		return request, HLSExternalText{}, false
	}
	selection, err := selectStreams(source, request)
	if err != nil || selection.video == nil || sourceKind(source, selection) != DlnaProfileTypeVideo {
		return request, HLSExternalText{}, false
	}
	// The web capability applies to its generated MPEG-TS offer. Do not
	// reorder or override another client's preferred conversion protocol.
	converted := *profile
	converted.TranscodingProfiles = slices.Clone(profile.TranscodingProfiles)
	var video *TranscodingProfile
	for i := range converted.TranscodingProfiles {
		candidate := &converted.TranscodingProfiles[i]
		if !strings.EqualFold(string(candidate.Type), string(DlnaProfileTypeVideo)) {
			continue
		}
		if video != nil || !strings.EqualFold(candidate.Protocol, "hls") || hlsProfileContainer(*candidate, DlnaProfileTypeVideo) != "ts" {
			return request, HLSExternalText{}, false
		}
		if mse && (strings.TrimSpace(candidate.Container) == "" || strings.Contains(candidate.Container, ",") || isTrue(candidate.EnableAdaptiveBitrate)) {
			return request, HLSExternalText{}, false
		}
		video = candidate
		video.ManifestSubtitles = ""
	}
	if video == nil {
		return request, HLSExternalText{}, false
	}
	converted.SubtitleProfiles = nil
	for _, candidate := range profile.SubtitleProfiles {
		if candidate.Method == SubtitleDeliveryMethodExternal && subtitleProfileFormatMatches(candidate.Format, "vtt") {
			candidate.Format = "vtt"
			converted.SubtitleProfiles = append(converted.SubtitleProfiles, candidate)
		} else if candidate.Method == SubtitleDeliveryMethodEncode {
			converted.SubtitleProfiles = append(converted.SubtitleProfiles, candidate)
		}
	}
	deliverySource := source
	deliverySource.Info.Container, deliverySource.Path = "mpegts", "output.ts"
	deliverySource.DisableAssToText = source.DisableAssToText || limits.DisableAssToText
	if clientPrefersExternalRichSubtitle(deliverySource, profile, selection.subtitle) {
		return request, HLSExternalText{}, false
	}
	view := HLSExternalText{SelectedStreamIndex: -1, MSE: mse}
	if selection.subtitle != nil {
		view.SelectedStreamIndex = selection.subtitle.Index
	}
	var indexes []int
	for _, stream := range source.Info.Streams {
		if _, ok := hlsSubtitleTrack(stream); !ok || stream.IsExternal {
			continue
		}
		if method, format := selectExternalSubtitle(deliverySource, &converted, &stream); method == SubtitleDeliveryMethodExternal && format == "vtt" {
			indexes = append(indexes, stream.Index)
		}
	}
	slices.Sort(indexes)
	keep := min(len(indexes), transcode.MaxHLSSubtitleTracks)
	if video.MaxManifestSubtitles != nil {
		keep = min(keep, *video.MaxManifestSubtitles)
	}
	if keep <= 0 || view.SelectedStreamIndex >= 0 && !slices.Contains(indexes[:keep], view.SelectedStreamIndex) {
		return request, HLSExternalText{}, false
	}
	view.count = copy(view.tracks[:], indexes[:keep])
	request.DeviceProfile = &converted
	request.hlsExternalText = true
	return request, view, true
}

// MatchesOutput prevents publishing the opt-in view for a different or
// unconstructible output. A selected text stream must have negotiated VTT.
func (view HLSExternalText) MatchesOutput(conversion ConversionDecision) bool {
	plan := conversion.Plan
	if view.count == 0 || plan == nil || conversion.SelectedProtocol != "hls" || plan.OutputMode != "" ||
		plan.SourceMode != "" || plan.DurationTicks <= 0 || plan.VideoStreamIndex < 0 || plan.Container != "ts" ||
		plan.HLS.SegmentType != "mpegts" || plan.Subtitle.Mode != "" || transcode.HasHLSSubtitles(*plan) {
		return false
	}
	if view.MSE && (plan.HLS.RenditionCount != 0 || plan.HLS.Window != (transcode.HLSWindow{})) {
		return false
	}
	if conversion.Output.DefaultSubtitleStreamIndex == nil || *conversion.Output.DefaultSubtitleStreamIndex != view.SelectedStreamIndex {
		return false
	}
	return view.SelectedStreamIndex == -1 || conversion.Output.SubtitleMethod == SubtitleDeliveryMethodExternal && conversion.Output.SubtitleFormat == "vtt"
}
