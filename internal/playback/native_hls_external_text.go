package playback

import (
	"slices"
	"strings"

	"github.com/moooyo/goby/internal/transcode"
)

// NativeHLSExternalTextFeature requests player-owned text subtitles for a
// finite native HLS presentation. It is not a generally available output mode.
const NativeHLSExternalTextFeature = "GobyNativeHLSExternalTextV1"

// NativeHLSExternalText is the bounded subtitle view of a registered A/V-only
// playback. It is deliberately separate from the encoder plan and its key.
type NativeHLSExternalText struct {
	SelectedStreamIndex int
	tracks              [transcode.MaxHLSSubtitleTracks]int
	count               int
}

func (view NativeHLSExternalText) TrackIndexes() []int {
	return slices.Clone(view.tracks[:view.count])
}

// NativeHLSExternalTextCandidate derives the opt-in conversion profile without
// changing direct playback or the request used by the normal HLS planner.
func NativeHLSExternalTextCandidate(source Source, request Request, limits ConversionLimits) (Request, NativeHLSExternalText, bool) {
	profile := request.DeviceProfile
	if profile == nil || !slices.Contains(profile.DeclaredFeatures, NativeHLSExternalTextFeature) ||
		request.IsPlayback == nil || !*request.IsPlayback || isFalse(request.EnableTranscoding) ||
		request.LiveStreamID != "" || isTrue(request.AutoOpenLiveStream) || source.Info.DurationTicks <= 0 ||
		source.DisableSubtitleExtraction || limits.DisableSubtitleExtraction {
		return request, NativeHLSExternalText{}, false
	}
	selection, err := selectStreams(source, request)
	if err != nil || selection.video == nil || sourceKind(source, selection) != DlnaProfileTypeVideo {
		return request, NativeHLSExternalText{}, false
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
			return request, NativeHLSExternalText{}, false
		}
		video = candidate
		video.ManifestSubtitles = ""
	}
	if video == nil {
		return request, NativeHLSExternalText{}, false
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
	view := NativeHLSExternalText{SelectedStreamIndex: -1}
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
	if len(indexes) == 0 || view.SelectedStreamIndex >= 0 && !slices.Contains(indexes, view.SelectedStreamIndex) {
		return request, NativeHLSExternalText{}, false
	}
	slices.Sort(indexes)
	keep := min(len(indexes), transcode.MaxHLSSubtitleTracks)
	if video.MaxManifestSubtitles != nil {
		keep = min(keep, *video.MaxManifestSubtitles)
	}
	if keep <= 0 || view.SelectedStreamIndex >= 0 && !slices.Contains(indexes[:keep], view.SelectedStreamIndex) {
		return request, NativeHLSExternalText{}, false
	}
	view.count = copy(view.tracks[:], indexes[:keep])
	request.DeviceProfile = &converted
	request.nativeHLSExternalText = true
	return request, view, true
}

// MatchesOutput prevents publishing the opt-in view for a different or
// unconstructible output. A selected text stream must have negotiated VTT.
func (view NativeHLSExternalText) MatchesOutput(conversion ConversionDecision) bool {
	plan := conversion.Plan
	if view.count == 0 || plan == nil || conversion.SelectedProtocol != "hls" || plan.OutputMode != "" ||
		plan.SourceMode != "" || plan.DurationTicks <= 0 || plan.VideoStreamIndex < 0 || plan.Container != "ts" ||
		plan.HLS.SegmentType != "mpegts" || plan.Subtitle.Mode != "" || transcode.HasHLSSubtitles(*plan) {
		return false
	}
	if conversion.Output.DefaultSubtitleStreamIndex == nil || *conversion.Output.DefaultSubtitleStreamIndex != view.SelectedStreamIndex {
		return false
	}
	return view.SelectedStreamIndex == -1 || conversion.Output.SubtitleMethod == SubtitleDeliveryMethodExternal && conversion.Output.SubtitleFormat == "vtt"
}
