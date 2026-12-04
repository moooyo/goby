package playback

import (
	"slices"

	"github.com/moooyo/goby/internal/transcode"
)

func resolvedSoftwareCodecConfigurations(configurations transcode.CodecConfigurations, hardware transcode.Hardware) (transcode.CodecConfigurations, bool) {
	if hardware.Encode != "" && hardware.Encode != "software" {
		return transcode.CodecConfigurations{}, false
	}
	resolved, err := transcode.ResolveCodecConfigurations(configurations)
	if err != nil || resolved[0].Priority == resolved[1].Priority {
		return transcode.CodecConfigurations{}, false
	}
	return resolved, true
}

func softwareCodecPriority(resolved transcode.CodecConfigurations, codec, backend string) (int, bool) {
	var id string
	switch transcode.VideoEncoder(codec, backend) {
	case "libx264":
		id = transcode.H264SoftwareCodecID
	case "libx265":
		id = transcode.HEVCSoftwareCodecID
	default:
		return 0, false
	}
	for _, entry := range resolved {
		if entry.CodecId == id {
			return entry.Priority, true
		}
	}
	return 0, false
}

// orderVideoEncodingFormats applies native encoder priorities only to formats
// already offered by the client. Unmanaged formats retain their positions, and
// stable ties retain profile, bit-depth, and range ordering for each encoder.
func orderVideoEncodingFormats(formats []videoEncodingFormat, configurations transcode.CodecConfigurations, hardware transcode.Hardware) []videoEncodingFormat {
	resolved, ok := resolvedSoftwareCodecConfigurations(configurations, hardware)
	if !ok {
		return formats
	}
	type rankedFormat struct {
		format   videoEncodingFormat
		priority int
	}
	result := slices.Clone(formats)
	var positions []int
	var managed []rankedFormat
	for index, format := range result {
		if priority, found := softwareCodecPriority(resolved, format.codec, hardware.Encode); found {
			positions = append(positions, index)
			managed = append(managed, rankedFormat{format: format, priority: priority})
		}
	}
	slices.SortStableFunc(managed, func(first, second rankedFormat) int {
		return second.priority - first.priority
	})
	for index, position := range positions {
		result[position] = managed[index].format
	}
	return result
}

// orderConversionEncodingCandidates retains container and audio candidate
// preference. Video priority applies within each existing encoded output group;
// copied video has no encoder identity and therefore keeps its original order.
func orderConversionEncodingCandidates(candidates []conversionEncodingCandidate, configurations transcode.CodecConfigurations, hardware transcode.Hardware) []conversionEncodingCandidate {
	resolved, ok := resolvedSoftwareCodecConfigurations(configurations, hardware)
	if !ok {
		return candidates
	}
	type rankedCandidate struct {
		candidate conversionEncodingCandidate
		priority  int
	}
	result := slices.Clone(candidates)
	for start := 0; start < len(result); {
		end := start + 1
		for end < len(result) && result[end].profile.Container == result[start].profile.Container &&
			result[end].profile.AudioCodec == result[start].profile.AudioCodec {
			end++
		}
		var positions []int
		var managed []rankedCandidate
		for index := start; index < end; index++ {
			if priority, found := softwareCodecPriority(resolved, result[index].video.codec, hardware.Encode); found {
				positions = append(positions, index)
				managed = append(managed, rankedCandidate{candidate: result[index], priority: priority})
			}
		}
		slices.SortStableFunc(managed, func(first, second rankedCandidate) int {
			return second.priority - first.priority
		})
		for index, position := range positions {
			result[position] = managed[index].candidate
		}
		start = end
	}
	return result
}

func configuredVideoEncodingReason(plan transcode.Plan, configurations transcode.CodecConfigurations) *Reason {
	if !transcode.ConfiguredVideoEncodingAllowed(configurations, plan) {
		return conversionReason("conversion_encoder_disabled", "CodecConfigurations", "The selected software video encoder is disabled by the server codec configuration.")
	}
	return nil
}
