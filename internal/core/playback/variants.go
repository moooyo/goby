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
	WasmRaw     bool         // true when served as raw GBRA segments for browser WASM->FLAC decode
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
		videoCodec := RFC6381VideoCodec(effectiveCodec, targetBitDepth, primaryH)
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

		// Emit every lower authorized ABR rung matching ServeTranscodeMaster when not burning subtitles.
		if plan.SubtitleDelivery != SubtitleBurnIn && primaryBps > 0 {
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
					VideoCodec:      plan.TargetVideoCodec,
					TargetWidth:     rungW,
					TargetHeight:    rungH,
					VideoBitrateBPS: rung.BitrateBPS,
					TargetBitDepth:  plan.TargetBitDepth,
					ToneMapSDR:      plan.ToneMapSDR,
					BurnSubtitleIdx: -1,
				})
				if rungProfile == "" || rungProfile == plan.ProfileHash {
					continue
				}
				rungCodec := RFC6381VideoCodec(effectiveCodec, targetBitDepth, rungH)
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

	transcodeAudioCodec, hasTranscodeAudioCodec := resolveTranscodeAudioCodec(plan, client)
	canCopyInTranscode := !plan.HasSubWindow && !plan.DisableAudioReuse &&
		!plan.ForceTranscode &&
		isCMAFIndexable(desc.Container) &&
		allowDirectStream(client)

	tracks := make([]AudioTrackSpec, 0, len(desc.AudioStreams))
	for _, st := range desc.AudioStreams {
		idx := st.Index
		srcCodec := normalize(st.Codec)
		srcCh := st.Channels
		if srcCh <= 0 {
			srcCh = 2
		}
		clientSupportsSrc := !hasOutputAudioList || clientSupportsOutputAudioCodec(client, srcCodec)
		maxCh := effectiveOutputMaxAudioChannels(client, srcCodec)
		canRemuxTrack := IsCMAFRemuxableAudioCodec(srcCodec) &&
			clientSupportsSrc &&
			(maxCh <= 0 || srcCh <= maxCh)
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

		case TierWindowTranscode:
			if canCopyInTranscode && canRemuxTrack {
				spec.Codec = RFC6381AudioCodec(srcCodec)
				spec.Channels = srcCh
				spec.Tier = TierCMAFRemux
				tracks = append(tracks, spec)
				continue
			}
			if !hasTranscodeAudioCodec {
				continue
			}
			ch := srcCh
			if plan.AudioAction != TrackActionCopy && plan.TargetChannels > 0 && ch > targetCh {
				ch = targetCh
			}
			if outMaxCh := effectiveOutputMaxAudioChannels(client, transcodeAudioCodec); outMaxCh > 0 && ch > outMaxCh {
				ch = outMaxCh
			}
			if ch <= 0 {
				ch = 2
			}
			spec.Codec = RFC6381AudioCodec(transcodeAudioCodec)
			spec.Channels = ch
			spec.Tier = TierWindowTranscode
			spec.ProfileHash = EncodeAudioProfileToken(transcodeAudioCodec, ch, idx)
			tracks = append(tracks, spec)
		}
	}
	return tracks
}

func resolveTranscodeAudioCodec(plan MediaPlan, client ClientCapability) (string, bool) {
	if plan.AudioProfileHash != "" {
		if ap, ok := DecodeProfileToken(plan.AudioProfileHash); ok {
			if ap.AudioCodec == "aac" || ap.AudioCodec == "opus" {
				return ap.AudioCodec, true
			}
		}
	}
	if enc, ok := pickTargetAudioCodec(client); ok {
		return enc, true
	}
	tc := normalize(plan.TargetAudioCodec)
	if tc == "aac" || tc == "opus" {
		return tc, true
	}
	return "", false
}
