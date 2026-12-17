package playback

import "strings"

// VideoVariantSpec describes one playable video rendition in a CMAF stream
// manifest (either an original remux/hybrid copy or a transcoded ABR ladder rung).
type VideoVariantSpec struct {
	ID          string
	Label       string
	Width       int
	Height      int
	BitrateBPS  int64
	Codec       string       // RFC 6381 codec string (e.g. "avc1.640028", "hvc1.2.4.L150.B0")
	Tier        DeliveryTier // TierCMAFRemux, TierDemuxedHybrid, or TierWindowTranscode
	ProfileHash string       // Encoded video profile token for TierWindowTranscode rungs
}

// AudioTrackSpec describes one playable audio track in a CMAF stream manifest.
type AudioTrackSpec struct {
	Index       int
	Codec       string // RFC 6381 codec string (e.g. "mp4a.40.2", "opus", "fLaC")
	Channels    int
	Language    string
	Title       string
	IsDefault   bool
	Tier        DeliveryTier // TierCMAFRemux, TierDemuxedHybrid, or TierWindowTranscode
	ProfileHash string       // Encoded profile token for hybrid/transcode audio tracks
	WasmRaw     bool         // true when served as raw GBRA segments for browser WASM decode
}

// RFC6381VideoCodec formats an RFC 6381 MIME codecs parameter for a video codec,
// bit depth, and vertical resolution.
func RFC6381VideoCodec(codec string, bitDepth, height int) string {
	c := strings.ToLower(strings.TrimSpace(codec))
	isUHD := height >= 2160

	switch c {
	case "hevc", "h265", "hvc1", "hev1":
		if bitDepth >= 10 {
			if isUHD {
				return "hvc1.2.4.L150.B0"
			}
			return "hvc1.2.4.L120.B0"
		}
		if isUHD {
			return "hvc1.1.6.L150.90"
		}
		return "hvc1.1.6.L120.90"
	case "av1", "av01":
		if bitDepth >= 10 {
			if isUHD {
				return "av01.0.12M.10"
			}
			return "av01.0.08M.10"
		}
		if isUHD {
			return "av01.0.12M.08"
		}
		return "av01.0.04M.08"
	case "vp9":
		if bitDepth >= 10 {
			return "vp09.02.41.10"
		}
		return "vp09.00.41.08"
	default:
		if isUHD {
			return "avc1.640033"
		}
		return "avc1.640028"
	}
}

// TranscodeVideoRFC6381Codec describes the encoded rendition at its actual dimensions.
func TranscodeVideoRFC6381Codec(codec string, bitDepth, width, height int) string {
	pixels := int64(width) * int64(height)
	tier := 2 // 1080p
	switch {
	case pixels > 4096*2160 || width > 4096 || height > 2160:
		tier = 4
	case pixels > 1920*1080 || width > 1920 || height > 1080:
		tier = 3
	case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
		tier = 0
	case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
		tier = 1
	}
	switch normalize(codec) {
	case "av1", "av01":
		depth := "08"
		if bitDepth >= 10 {
			depth = "10"
		}
		return "av01.0." + [...]string{"04", "05", "08", "12", "13"}[tier] + "M." + depth
	case "hevc", "h265", "hvc1", "hev1":
		profile := "1.6"
		if bitDepth >= 10 {
			profile = "2.4"
		}
		return "hvc1." + profile + "." + [...]string{"L90", "L93", "L120", "L150", "L153"}[tier] + ".B0"
	case "vp9":
		return RFC6381VideoCodec(codec, bitDepth, height)
	default:
		return "avc1.6400" + [...]string{"1E", "1F", "28", "33", "34"}[tier]
	}
}

// RFC6381AudioCodec formats an RFC 6381 MIME codecs parameter for an audio codec.
func RFC6381AudioCodec(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "opus", "libopus":
		return "opus"
	case "ac3", "ac-3":
		return "ac-3"
	case "eac3", "ec-3":
		return "ec-3"
	case "flac":
		return "fLaC"
	default:
		return "mp4a.40.2"
	}
}

// IsCMAFRemuxableAudioCodec reports whether codec can be losslessly packaged
// inside ISO BMFF / CMAF fragmented MP4 segments without transcoding.
func IsCMAFRemuxableAudioCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a", "opus", "ac3", "ac-3", "eac3", "ec-3", "flac":
		return true
	default:
		return false
	}
}

// SelectedAudioRFC6381Codec resolves the RFC 6381 audio codec string for plan's
// selected audio track, inheriting the source stream codec when TargetAudioCodec
// is empty or "copy".
func SelectedAudioRFC6381Codec(desc AssetDescriptor, plan MediaPlan) string {
	c := strings.ToLower(strings.TrimSpace(plan.TargetAudioCodec))
	if c == "" || c == "copy" {
		for _, st := range desc.AudioStreams {
			if st.Index == plan.SelectedAudioIdx {
				c = strings.ToLower(strings.TrimSpace(st.Codec))
				break
			}
		}
	}
	return RFC6381AudioCodec(c)
}

// BuildVideoVariantLadder computes the ordered list of playable video variants
// (primary rendition plus lower authorized ABR ladder rungs for Tier 3 window
// transcoding) for a CMAF playback plan. Returns nil for audio-only assets or
// Direct Play.
func BuildVideoVariantLadder(desc AssetDescriptor, plan MediaPlan) []VideoVariantSpec {
	if desc.Video == nil || strings.TrimSpace(plan.TargetVideoCodec) == "" {
		return nil
	}
	if plan.Tier == TierDirectPlay {
		return nil
	}

	srcW := desc.Video.Width
	srcH := desc.Video.Height
	srcBitDepth := desc.Video.BitDepth
	srcBps := desc.BitrateBPS
	if srcBps <= 0 {
		srcBps = desc.Video.BitrateBPS
	}

	effectiveCodec := strings.ToLower(strings.TrimSpace(plan.TargetVideoCodec))
	if effectiveCodec == "" || effectiveCodec == "copy" {
		effectiveCodec = strings.ToLower(strings.TrimSpace(desc.Video.Codec))
	}

	switch plan.Tier {
	case TierCMAFRemux, TierDemuxedHybrid:
		targetBitDepth := plan.TargetBitDepth
		if targetBitDepth <= 0 {
			targetBitDepth = srcBitDepth
		}
		targetH := plan.TargetHeight
		if targetH <= 0 {
			targetH = srcH
		}
		videoCodec := RFC6381VideoCodec(effectiveCodec, targetBitDepth, targetH)
		return []VideoVariantSpec{{
			ID:         "original",
			Label:      "Original",
			Width:      srcW,
			Height:     srcH,
			BitrateBPS: srcBps,
			Codec:      videoCodec,
			Tier:       plan.Tier,
		}}

	case TierWindowTranscode:
		primaryW := plan.TargetWidth
		if primaryW <= 0 {
			primaryW = srcW
		}
		primaryH := plan.TargetHeight
		if primaryH <= 0 {
			primaryH = srcH
		}
		primaryBps := plan.TargetBitrateBPS
		if primaryBps <= 0 {
			primaryBps = srcBps
		}
		targetBitDepth := plan.TargetBitDepth
		if targetBitDepth <= 0 {
			if plan.ToneMapSDR {
				targetBitDepth = 8
			} else {
				targetBitDepth = srcBitDepth
			}
		}
		videoCodec := TranscodeVideoRFC6381Codec(effectiveCodec, targetBitDepth, primaryW, primaryH)
		primaryLabel := RungLabel("", primaryH)
		if primaryLabel == "" {
			primaryLabel = "primary"
		}
		variants := []VideoVariantSpec{{
			ID:          primaryLabel,
			Label:       primaryLabel,
			Width:       primaryW,
			Height:      primaryH,
			BitrateBPS:  primaryBps,
			Codec:       videoCodec,
			Tier:        TierWindowTranscode,
			ProfileHash: plan.ProfileHash,
		}}

		// A burned rendition cannot switch to an unburned encode.
		lowest := StandardLadder[len(StandardLadder)-1]
		aboveLowest := primaryBps > lowest.BitrateBPS && (primaryW > lowest.Width || primaryH > lowest.Height)
		if plan.SubtitleDelivery != SubtitleBurnIn && aboveLowest {
			fitSrcW, fitSrcH := primaryW, primaryH
			if srcW > 0 && srcH > 0 {
				fitSrcW, fitSrcH = srcW, srcH
			}
			for _, rung := range StandardLadder {
				if rung.BitrateBPS >= primaryBps {
					continue
				}
				if primaryW > 0 && primaryH > 0 && rung.Width > primaryW && rung.Height > primaryH {
					continue
				}
				rungW, rungH := FitDimensions(fitSrcW, fitSrcH, rung.Width, rung.Height)
				if rungW <= 0 || rungH <= 0 {
					continue
				}
				if (primaryW > 0 && rungW > primaryW) || (primaryH > 0 && rungH > primaryH) {
					continue
				}
				rungProfile := EncodeVideoProfileToken(ProfileSpec{
					Label:           rung.Name,
					VideoCodec:      effectiveCodec,
					TargetWidth:     rungW,
					TargetHeight:    rungH,
					VideoBitrateBPS: rung.BitrateBPS,
					TargetBitDepth:  targetBitDepth,
					ToneMapSDR:      plan.ToneMapSDR,
					BurnSubtitleIdx: -1,
				})
				if rungProfile == "" || rungProfile == plan.ProfileHash {
					continue
				}
				rungCodec := TranscodeVideoRFC6381Codec(effectiveCodec, targetBitDepth, rungW, rungH)
				variants = append(variants, VideoVariantSpec{
					ID:          rung.Name,
					Label:       rung.Name,
					Width:       rungW,
					Height:      rungH,
					BitrateBPS:  rung.BitrateBPS,
					Codec:       rungCodec,
					Tier:        TierWindowTranscode,
					ProfileHash: rungProfile,
				})
			}
		}
		return variants

	default:
		return nil
	}
}

// PrimaryCMAFAudioTrack is the negotiated audio route, not a second choice
// among the switchable renditions. Both the codec label and the URL are
// derived from the same track spec.
func PrimaryCMAFAudioTrack(desc AssetDescriptor, plan MediaPlan) (AudioTrackSpec, bool) {
	if plan.SelectedAudioIdx < 0 {
		return AudioTrackSpec{}, false
	}
	spec := AudioTrackSpec{
		Index: plan.SelectedAudioIdx, Codec: SelectedAudioRFC6381Codec(desc, plan),
		Channels: plan.TargetChannels, IsDefault: true, Tier: plan.Tier,
	}
	switch {
	case plan.ClientWasmAudio:
		spec.Tier, spec.WasmRaw = TierCMAFRemux, true
	case plan.Tier == TierWindowTranscode && plan.AudioAction == TrackActionCopy:
		spec.Tier = TierCMAFRemux
	case plan.Tier == TierDemuxedHybrid:
		spec.ProfileHash = plan.ProfileHash
	case plan.Tier == TierWindowTranscode:
		spec.ProfileHash = plan.AudioProfileHash
		if spec.ProfileHash == "" {
			spec.ProfileHash = plan.ProfileHash
		}
	}
	return spec, true
}

// BuildWindowAudioTracks assigns a common CMAF route to copied or encoded audio.
// A protocol supplies its copy eligibility and codec string (HLS has an actual
// container index; Native negotiates from client capabilities). An empty output
// codec means only copy is available. The per-track profile token names the same
// encode regardless of which manifest advertises it.
func BuildWindowAudioTracks(streams []AudioStream, selected int, encodeCodec string, channelLimit int, copyCodec func(AudioStream) string) []AudioTrackSpec {
	var tracks []AudioTrackSpec
	for _, st := range streams {
		st.Channels = audioChannelCount(st)
		spec := AudioTrackSpec{
			Index: st.Index, Channels: st.Channels, Language: st.Language,
			Title: st.Title, IsDefault: st.Index == selected || (selected < 0 && st.IsDefault),
		}
		if spec.Codec = copyCodec(st); spec.Codec != "" {
			spec.Tier = TierCMAFRemux
		} else {
			if encodeCodec == "" {
				continue
			}
			if channelLimit > 0 {
				spec.Channels = min(spec.Channels, channelLimit)
			}
			spec.Codec = RFC6381AudioCodec(encodeCodec)
			spec.Tier = TierWindowTranscode
			spec.ProfileHash = EncodeAudioProfileToken(encodeCodec, spec.Channels, st.Index)
		}
		tracks = append(tracks, spec)
	}
	return tracks
}

func audioChannelCount(st AudioStream) int {
	if st.Channels > 0 {
		return st.Channels
	}
	return 2
}

// FilterCMAFAudioTracks determines which audio tracks from desc are playable
// under plan and client capability constraints, assigning each track its RFC 6381
// codec string, delivery tier, channel count, and transcode profile token.
func FilterCMAFAudioTracks(desc AssetDescriptor, plan MediaPlan, client ClientCapability) []AudioTrackSpec {
	hasOutputAudioList := len(client.TranscodeAudioCodecs) > 0 ||
		len(client.AudioCodecs) > 0 ||
		len(client.DirectPlayProfiles) > 0

	targetAudioCodec := normalize(plan.TargetAudioCodec)
	if targetAudioCodec == "" || targetAudioCodec == "copy" {
		targetAudioCodec = "aac"
	}
	targetCh := plan.TargetChannels
	if targetCh <= 0 {
		targetCh = 2
	}

	canRemux := func(st AudioStream) bool {
		codec := normalize(st.Codec)
		maxCh := effectiveOutputMaxAudioChannels(client, codec)
		return IsCMAFRemuxableAudioCodec(codec) &&
			(!hasOutputAudioList || clientSupportsOutputAudioCodec(client, codec)) &&
			(maxCh <= 0 || audioChannelCount(st) <= maxCh)
	}
	if plan.Tier == TierWindowTranscode {
		encodeCodec := resolveTranscodeAudioCodec(plan, client)
		canCopy := !plan.HasSubWindow && !plan.ForceTranscode && !plan.NoAudioCopy && isCMAFIndexable(desc.Container) && allowDirectStream(client)
		channelLimit := effectiveOutputMaxAudioChannels(client, encodeCodec)
		if audio, ok := DecodeAudioProfileToken(plan.AudioProfileHash); ok {
			channelLimit = int(minPositive(int64(channelLimit), int64(audio.AudioChannels)))
		} else if plan.AudioAction != TrackActionCopy && plan.TargetChannels > 0 {
			channelLimit = int(minPositive(int64(channelLimit), int64(targetCh)))
		}
		return BuildWindowAudioTracks(desc.AudioStreams, plan.SelectedAudioIdx, encodeCodec, channelLimit, func(st AudioStream) string {
			if canCopy && canRemux(st) && (st.Index != plan.SelectedAudioIdx || plan.AudioAction != TrackActionTranscode) {
				return RFC6381AudioCodec(st.Codec)
			}
			return ""
		})
	}

	tracks := make([]AudioTrackSpec, 0, len(desc.AudioStreams))
	for _, st := range desc.AudioStreams {
		idx := st.Index
		srcCodec := normalize(st.Codec)
		srcCh := audioChannelCount(st)
		canRemuxTrack := canRemux(st)
		canWasmRawTrack := !canRemuxTrack &&
			clientSupportsWasmAudioCodec(client, srcCodec) &&
			isRawAudioWasmCodec(&st)

		spec := AudioTrackSpec{
			Index:     idx,
			Channels:  srcCh,
			Language:  st.Language,
			Title:     st.Title,
			IsDefault: idx == plan.SelectedAudioIdx,
		}

		switch plan.Tier {
		case TierCMAFRemux:
			if canRemuxTrack {
				spec.Codec = RFC6381AudioCodec(srcCodec)
				spec.Tier = TierCMAFRemux
				tracks = append(tracks, spec)
			} else if canWasmRawTrack {
				spec.Codec = "fLaC"
				spec.Channels = clampWasmAudioChannels(srcCh, client)
				spec.Tier = TierCMAFRemux
				spec.WasmRaw = true
				tracks = append(tracks, spec)
			}

		case TierDemuxedHybrid:
			if idx == plan.SelectedAudioIdx {
				spec.Codec = RFC6381AudioCodec(targetAudioCodec)
				spec.Tier = TierDemuxedHybrid
				spec.ProfileHash = plan.ProfileHash
				if plan.TargetChannels > 0 {
					spec.Channels = plan.TargetChannels
				}
				tracks = append(tracks, spec)
			} else if canRemuxTrack {
				spec.Codec = RFC6381AudioCodec(srcCodec)
				spec.Tier = TierCMAFRemux
				tracks = append(tracks, spec)
			} else if canWasmRawTrack {
				spec.Codec = "fLaC"
				spec.Channels = clampWasmAudioChannels(srcCh, client)
				spec.Tier = TierCMAFRemux
				spec.WasmRaw = true
				tracks = append(tracks, spec)
			}
		}
	}
	return tracks
}

func resolveTranscodeAudioCodec(plan MediaPlan, client ClientCapability) string {
	if audio, ok := DecodeAudioProfileToken(plan.AudioProfileHash); ok {
		if audio.AudioCodec == "copy" {
			return ""
		}
		return audio.AudioCodec
	}
	if codec, ok := pickTargetAudioCodec(client); ok {
		return codec
	}
	codec := normalize(plan.TargetAudioCodec)
	if codec == "aac" || codec == "opus" {
		return codec
	}
	return ""
}
