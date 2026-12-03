package transcode

import (
	"fmt"
	"math"
	"math/big"
)

// GeneratedWindowNativeClockV3 binds bounded generated HLS windows across
// supported software/hardware video encoders (H.264, HEVC, and fMP4-only AV1),
// optional AAC audio transcode or compatible audio stream copy, HLS sidecar
// text subtitles and burn-in text/bitmap subtitles, scaling, validated
// software/VAAPI/Vulkan video filters, and integer or standard NTSC rational
// CFR (24000/1001, 30000/1001, 60000/1001) for both MPEG-TS and fMP4 outputs.
// Versions 1 and 2 retain their stricter silent integer-CFR contracts.
const GeneratedWindowNativeClockV3 uint8 = 3

// generatedWindowAVZeroOffsetTicks is an exact 40ms positive clock offset used
// at slot 0 when audio is present. 40ms exceeds 1024-sample AAC priming at
// both 48kHz (21.33ms) and 44.1kHz (23.22ms) while dividing evenly into 90kHz,
// 24kHz, 30kHz, 60kHz, 48kHz, and 44.1kHz timebases, avoiding both 33-bit
// MPEG-TS PTS wrap and negative fMP4 tfdt without distorting frame-0 duration.
const generatedWindowAVZeroOffsetTicks int64 = 400_000

// GeneratedWindowAVOutputOffsetTicks returns the exact post-mux output clock
// origin in ticks for a NativeClockV3 window slot. Slot 0 with audio shifts by
// +40ms to accommodate AAC encoder or source priming; all other slots align
// directly to p.StartTicks.
func GeneratedWindowAVOutputOffsetTicks(p Plan) int64 {
	if p.StartTicks == 0 && p.AudioStreamIndex >= 0 {
		return generatedWindowAVZeroOffsetTicks
	}
	return p.StartTicks
}

// GeneratedWindowSegmentType resolves an omitted HLS.SegmentType on a TS plan
// to "mpegts", preserving explicit "mpegts" and "fmp4" values.
func GeneratedWindowSegmentType(p Plan) string {
	if p.HLS.SegmentType == "" && (p.Container == "ts" || p.Container == "mpegts") {
		return "mpegts"
	}
	return p.HLS.SegmentType
}

// GeneratedWindowAudioCopyCodecSupported reports whether codec is an accepted
// stream-copied audio codec for NativeClockV3 HLS segmentType output.
func GeneratedWindowAudioCopyCodecSupported(codec, segmentType string) bool {
	if segmentType == "" {
		segmentType = "mpegts"
	}
	switch codec {
	case "aac", "ac3", "eac3":
		return segmentType == "mpegts" || segmentType == "fmp4"
	case "mp3":
		return segmentType == "mpegts"
	case "opus", "flac":
		return segmentType == "fmp4"
	default:
		return false
	}
}

// GeneratedWindowFrameRate resolves an integer (1..60) or standard NTSC
// rational (24000/1001, 30000/1001, 60000/1001) frame rate into exact (num, den).
func GeneratedWindowFrameRate(fps float64) (num, den int64, ok bool) {
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps < 1 || fps > 60.5 {
		return 0, 0, false
	}
	if math.Trunc(fps) == fps && fps >= 1 && fps <= 60 {
		return int64(fps), 1, true
	}
	for _, candidate := range [][2]int64{{24000, 1001}, {30000, 1001}, {60000, 1001}} {
		exact := float64(candidate[0]) / float64(candidate[1])
		if math.Abs(fps-exact) <= 1e-3 {
			return candidate[0], candidate[1], true
		}
	}
	return 0, 0, false
}

// GeneratedWindowFrameRateString formats an eligible frame rate as an exact
// FFmpeg rational string (e.g. "24000/1001" or "24").
func GeneratedWindowFrameRateString(fps float64) (string, bool) {
	num, den, ok := GeneratedWindowFrameRate(fps)
	if !ok {
		return "", false
	}
	if den == 1 {
		return fmt.Sprintf("%d", num), true
	}
	return fmt.Sprintf("%d/%d", num, den), true
}

// GeneratedWindowSlotDurationTicks returns the exact nominal slot duration in
// 100ns ticks for segmentSeconds at fps. For /1001 NTSC rates this equals
// segmentSeconds * 10_010_000 (e.g. 6.006s = 144 frames @ 24000/1001), which
// aligns on exact frame, microsecond, 90kHz MPEG-TS, and 48kHz AAC boundaries.
func GeneratedWindowSlotDurationTicks(segmentSeconds int, fps float64) (int64, error) {
	if segmentSeconds < 1 || segmentSeconds > 10 {
		return 0, ErrInvalidPlan
	}
	_, den, ok := GeneratedWindowFrameRate(fps)
	if !ok {
		return 0, ErrUnsupportedTimeline
	}
	if den == 1 {
		return int64(segmentSeconds) * ticksPerSecond, nil
	}
	// den == 1001 with num in {24000, 30000, 60000}: 1001/1000 * ticksPerSecond = 10_010_000.
	return int64(segmentSeconds) * 10_010_000, nil
}

// GeneratedWindowSlotFrameCount computes the expected video frame count for
// [startTicks, endTicks) at fps and whether the span is an exact integral
// number of frames.
func GeneratedWindowSlotFrameCount(startTicks, endTicks int64, fps float64) (frames int64, exact bool) {
	span := endTicks - startTicks
	if span <= 0 {
		return 0, false
	}
	num, den, ok := GeneratedWindowFrameRate(fps)
	if !ok {
		return 0, false
	}
	numerator := new(big.Int).Mul(big.NewInt(span), big.NewInt(num))
	denominator := new(big.Int).Mul(big.NewInt(ticksPerSecond), big.NewInt(den))
	var quotient, remainder big.Int
	quotient.QuoRem(numerator, denominator, &remainder)
	if !quotient.IsInt64() {
		return 0, false
	}
	if remainder.Sign() == 0 {
		return quotient.Int64(), true
	}
	// Round to nearest frame for non-integral real-world tail durations.
	twice := new(big.Int).Mul(&remainder, big.NewInt(2))
	count := quotient.Int64()
	if twice.Cmp(denominator) >= 0 {
		count++
	}
	if count < 1 {
		count = 1
	}
	return count, false
}

// BuildGeneratedAVWindowTimeline constructs the immutable full-source VOD slot
// timeline for integer or standard NTSC rational CFR plans.
func BuildGeneratedAVWindowTimeline(durationTicks int64, segmentSeconds int, fps float64) (Timeline, error) {
	if durationTicks <= 0 || durationTicks > maxDurationTicks {
		return Timeline{}, ErrInvalidTimeline
	}
	slotTicks, err := GeneratedWindowSlotDurationTicks(segmentSeconds, fps)
	if err != nil {
		return Timeline{}, err
	}
	count := (durationTicks + slotTicks - 1) / slotTicks
	if count < 1 || count > MaxTimelineSegments {
		return Timeline{}, ErrTimelineLimit
	}
	segments := make([]TimelineSegment, 0, count)
	var maxDuration int64
	for number := int64(0); number < count; number++ {
		start := number * slotTicks
		duration := min(slotTicks, durationTicks-start)
		if duration <= 0 {
			return Timeline{}, ErrInvalidTimeline
		}
		if duration > maxDuration {
			maxDuration = duration
		}
		segments = append(segments, TimelineSegment{
			Number:        int(number),
			StartTicks:    start,
			DurationTicks: duration,
		})
	}
	target := int((maxDuration + ticksPerSecond - 1) / ticksPerSecond)
	return Timeline{
		TargetDuration: target,
		Segments:       segments,
	}, nil
}

// GeneratedWindowAVEligible identifies finite generated HLS plans eligible for
// NativeClockV3 bounded window production: software or hardware video encoding
// (H.264, HEVC, and fMP4-only AV1 across software/VAAPI/QSV/NVENC), optional
// AAC audio transcode or compatible audio stream copy, HLS sidecar text
// subtitles and validated burn-in text/bitmap subtitles, integer or standard
// NTSC rational CFR, scaling, and validated software/VAAPI/Vulkan video filters
// (deinterlace and HDR/DV tone mapping).
func GeneratedWindowAVEligible(p Plan) bool {
	if _, err := validateHardwarePlan(p); err != nil {
		return false
	}
	_, encode := hardwareSelection(p.Hardware)
	segType := GeneratedWindowSegmentType(p)
	if p.OutputMode != "" || p.SourceMode != "" || p.SegmentMode != "" || !GeneratedHLS(p) ||
		p.VideoStreamIndex < 0 || !VideoEncodingSupported(p.VideoCodec) ||
		VideoEncoder(p.VideoCodec, encode) == "" ||
		validateVideoEncoding(p) != nil || ValidateVideoFilters(p) != nil ||
		ValidateSubtitlePlan(p) != nil || ValidateHLSSubtitlePlan(p) != nil ||
		(segType != "mpegts" && segType != "fmp4") ||
		(p.VideoCodec == "av1" && segType != "fmp4") ||
		p.AudioSampleSeek || p.CopyTimestamps ||
		(p.HLS.RenditionCount != 0 && (p.HLS.RenditionCount < 2 || p.HLS.RenditionCount > MaxHLSRenditions)) {
		return false
	}
	if _, _, ok := GeneratedWindowFrameRate(p.FrameRate); !ok {
		return false
	}
	if p.AudioStreamIndex >= 0 {
		if p.AudioStreamIndex == p.VideoStreamIndex {
			return false
		}
		switch p.AudioCodec {
		case "aac":
			sampleRate := p.AudioSampleRate
			if sampleRate == 0 {
				sampleRate = 48000
			}
			if sampleRate != 48000 && sampleRate != 44100 {
				return false
			}
			if p.AudioChannels < 0 || p.AudioChannels > 6 {
				return false
			}
		case "copy":
			if p.AudioBitrate != 0 || p.AudioChannels != 0 || p.AudioSampleRate != 0 {
				return false
			}
		default:
			return false
		}
	} else if p.AudioCodec != "" {
		return false
	}
	return true
}

// GeneratedWindowAVNativeClockEligible checks that a concrete window Plan
// satisfies the NativeClockV3 bounded emission contract.
func GeneratedWindowAVNativeClockEligible(p Plan) bool {
	if !GeneratedWindowAVEligible(p) || p.HLS.Window.RequireInputEvidence ||
		p.DurationTicks <= 0 || p.DurationTicks > maxDurationTicks ||
		p.StartTicks < 0 || p.HLS.Window.EndTicks <= p.StartTicks || p.HLS.Window.EndTicks > p.DurationTicks ||
		p.StartTicks%1000 != 0 || p.SegmentSeconds < 1 || p.SegmentSeconds > 10 {
		return false
	}
	slotTicks, err := GeneratedWindowSlotDurationTicks(p.SegmentSeconds, p.FrameRate)
	if err != nil || p.HLS.Window.EndTicks-p.StartTicks > slotTicks {
		return false
	}
	if GeneratedWindowSegmentType(p) == "mpegts" && p.DurationTicks*generatedWindowNativeClockRate >= generatedWindowNativeClockHalfWrap*ticksPerSecond {
		return false
	}
	return true
}

func generatedWindowAVSourceAnchor(p Plan, clock HLSMuxClock) (*big.Rat, error) {
	if p.HLS.Window.NativeClockVersion != GeneratedWindowNativeClockV3 || !GeneratedWindowAVNativeClockEligible(p) ||
		clock.Rendition < 0 || clock.Rendition >= max(1, p.HLS.RenditionCount) {
		return nil, ErrInvalidTimeline
	}
	if _, err := clock.Ticks(); err != nil {
		return nil, err
	}
	return new(big.Rat).SetInt64(p.StartTicks), nil
}

// ValidateGeneratedAVWindowClosure verifies that every rendition of a completed
// NativeClockV3 window job emitted one closed, independently restartable segment
// matching the requested video frame grid, bounded AAC priming/tail envelope,
// container digests, and cross-rendition alignment.
func ValidateGeneratedAVWindowClosure(plan Plan, mux [MaxHLSRenditions]HLSMuxClock, outputs [MaxHLSRenditions]GeneratedSegmentBounds, lists [MaxHLSRenditions]MediaPlaylist) (GeneratedWindowClosure, error) {
	invalid := func() (GeneratedWindowClosure, error) { return GeneratedWindowClosure{}, ErrInvalidTimeline }
	if ValidatePlan(plan) != nil || plan.HLS.Window.NativeClockVersion != GeneratedWindowNativeClockV3 || !GeneratedWindowAVNativeClockEligible(plan) {
		return invalid()
	}
	fpsNum, fpsDen, ok := GeneratedWindowFrameRate(plan.FrameRate)
	if !ok {
		return invalid()
	}
	spanTicks := plan.HLS.Window.EndTicks - plan.StartTicks
	expectedFrames, exactFrames := GeneratedWindowSlotFrameCount(plan.StartTicks, plan.HLS.Window.EndTicks, plan.FrameRate)
	if expectedFrames < 1 {
		return invalid()
	}
	isTail := plan.HLS.Window.EndTicks == plan.DurationTicks
	framePeriod := new(big.Rat).SetFrac64(fpsDen, fpsNum)
	framePeriodTicks := (ticksPerSecond*fpsDen + fpsNum - 1) / fpsNum
	outputOriginTicks := GeneratedWindowAVOutputOffsetTicks(plan)
	startSec := generatedTicksSeconds(outputOriginTicks)
	endSec := generatedTicksSeconds(outputOriginTicks + spanTicks)
	spanSec := generatedTicksSeconds(spanTicks)

	planSampleRate := int64(plan.AudioSampleRate)
	if planSampleRate == 0 {
		planSampleRate = 48000
	}
	videoStartTol := new(big.Rat).SetFrac64(1, 1000) // <=1ms tolerance for 90kHz quantization
	videoSpanTol := new(big.Rat).Mul(framePeriod, big.NewRat(2, 1))
	renditionTol := new(big.Rat).SetFrac64(1, 1000) // 1ms cross-rendition tolerance

	count := max(1, plan.HLS.RenditionCount)
	closure := GeneratedWindowClosure{
		StartTicks:         plan.StartTicks,
		EndTicks:           plan.HLS.Window.EndTicks,
		Number:             plan.HLS.Window.StartNumber,
		RenditionCount:     count,
		NativeClockVersion: GeneratedWindowNativeClockV3,
		Output:             outputs,
	}

	var refFirst, refEnd *big.Rat
	var refFrames int64
	for index := 0; index < MaxHLSRenditions; index++ {
		if index >= count {
			if mux[index] != (HLSMuxClock{}) || outputs[index] != (GeneratedSegmentBounds{}) || len(lists[index].Segments) != 0 {
				return invalid()
			}
			continue
		}
		segType := GeneratedWindowSegmentType(plan)
		list := lists[index]
		if !list.Ended || list.Type != "EVENT" || list.Sequence != int64(closure.Number) ||
			len(list.Segments) != 1 || list.Segments[0].Number != int64(closure.Number) ||
			!list.Segments[0].Discontinuity ||
			segType == "fmp4" && list.InitName == "" ||
			segType == "mpegts" && list.InitName != "" {
			return invalid()
		}
		listDiff := list.Segments[0].DurationTicks - spanTicks
		if listDiff < 0 {
			listDiff = -listDiff
		}
		if listDiff > 2*framePeriodTicks+ticksPerSecond/20 {
			return invalid()
		}

		firstMux := mux[index]
		if _, err := generatedWindowAVSourceAnchor(plan, firstMux); err != nil {
			return invalid()
		}

		bounds := outputs[index]
		if bounds.SegmentSHA256 == ([32]byte{}) || segType == "fmp4" && bounds.InitializationSHA256 == ([32]byte{}) {
			return invalid()
		}
		video := bounds.Video
		allowMPEGTSClockDither := segType == "mpegts" && fpsDen == 1001
		videoGapsOK := video.TotalPresentationGapTicks == 0 && video.TotalDecodeGapTicks == 0
		if allowMPEGTSClockDither {
			// In 90kHz MPEG-TS, 1001/24000s = 3753.75 ticks (and 1001/30000s = 3003,
			// 1001/60000s = 1501.5), so demuxer-truncated packet durations leave at
			// most 1 clock unit (11.1us) rounding gap per frame.
			videoGapsOK = video.MaxPresentationGapTicks <= 1 && video.MaxDecodeGapTicks <= 1 &&
				video.TotalPresentationGapTicks <= video.PacketCount && video.TotalDecodeGapTicks <= video.PacketCount
		}
		if !video.Present || video.Kind != "video" || video.Codec != VideoOutputCodec(plan) ||
			!video.FirstKey || video.HasCorrupt || video.HasDiscard ||
			video.TimeBase.Num <= 0 || video.TimeBase.Den <= 0 ||
			video.FirstPTS != video.FirstDTS || video.EndPTS != video.EndDTS ||
			!video.PresentationDecodeAligned || video.MinPacketDuration <= 0 ||
			video.MaxPacketDuration-video.MinPacketDuration > 1 ||
			video.FirstPacketPTS != video.FirstPTS || video.LastPacketPTS != video.LastPTS ||
			video.LastPTS < video.FirstPTS || video.EndPTS <= video.LastPTS || video.LastDTS != video.LastPTS ||
			!videoGapsOK {
			return invalid()
		}
		if exactFrames && !isTail {
			if video.PacketCount != expectedFrames {
				return invalid()
			}
		} else {
			frameDiff := video.PacketCount - expectedFrames
			if frameDiff < 0 {
				frameDiff = -frameDiff
			}
			if video.PacketCount < 1 || frameDiff > 2 {
				return invalid()
			}
		}

		outputFirst := generatedClockSeconds(video.FirstPTS, video.TimeBase.Num, video.TimeBase.Den)
		outputEnd := generatedClockSeconds(video.EndPTS, video.TimeBase.Num, video.TimeBase.Den)
		outputSpan := new(big.Rat).Sub(outputEnd, outputFirst)
		if generatedRatAbs(new(big.Rat).Sub(outputFirst, startSec)).Cmp(videoStartTol) > 0 {
			return invalid()
		}
		if generatedRatAbs(new(big.Rat).Sub(outputSpan, spanSec)).Cmp(videoSpanTol) > 0 {
			return invalid()
		}

		if index == 0 {
			refFirst, refEnd, refFrames = outputFirst, outputEnd, video.PacketCount
		} else {
			if video.PacketCount != refFrames ||
				generatedRatAbs(new(big.Rat).Sub(outputFirst, refFirst)).Cmp(renditionTol) > 0 ||
				generatedRatAbs(new(big.Rat).Sub(outputEnd, refEnd)).Cmp(renditionTol) > 0 {
				return invalid()
			}
		}

		audio := bounds.Audio
		if plan.AudioStreamIndex < 0 {
			if audio.Present {
				return invalid()
			}
		} else {
			audioCodecOK := audio.Codec == "aac"
			sampleRate := planSampleRate
			startTolSamples, endTolSamples := int64(2048), int64(4096)
			if plan.AudioCodec == "copy" {
				audioCodecOK = GeneratedWindowAudioCopyCodecSupported(audio.Codec, segType)
				if audio.SampleRate <= 0 {
					return invalid()
				}
				sampleRate = audio.SampleRate
				// Stream-copied audio keeps source packet boundaries around the
				// seek cut (e.g. 1024-sample AAC, 1536-sample AC-3/EAC-3, 1152-sample MP3).
				startTolSamples, endTolSamples = 4096, 8192
			} else if audio.SampleRate > 0 && audio.SampleRate != sampleRate {
				return invalid()
			}
			audioGapsOK := audio.TotalPresentationGapTicks == 0
			if segType == "mpegts" {
				if plan.AudioCodec == "copy" {
					// Stream-copied audio from 1ms-resolution containers (e.g. MKV)
					// carries up to 1ms (90 ticks @ 90kHz) PTS quantization jitter
					// per packet while preserving every frame (1920+ ticks/frame).
					audioGapsOK = audio.MaxPresentationGapTicks <= 90 && audio.TotalPresentationGapTicks <= audio.PacketCount*45
				} else if sampleRate > 0 && (90000%sampleRate != 0 && sampleRate%90000 != 0) {
					// 44.1kHz packets in 90kHz MPEG-TS can dither by 1 clock tick (11.1us).
					audioGapsOK = audio.MaxPresentationGapTicks <= 1 && audio.TotalPresentationGapTicks <= audio.PacketCount
				}
			}
			if !audio.Present || audio.Kind != "audio" || !audioCodecOK ||
				audio.PacketCount < 1 || audio.HasCorrupt ||
				audio.TimeBase.Num <= 0 || audio.TimeBase.Den <= 0 ||
				!audioGapsOK {
				return invalid()
			}
			audioStartTol := new(big.Rat).SetFrac64(startTolSamples, sampleRate)
			audioEndTol := new(big.Rat).SetFrac64(endTolSamples, sampleRate)
			audioFirst := generatedClockSeconds(audio.FirstPTS, audio.TimeBase.Num, audio.TimeBase.Den)
			audioEnd := generatedClockSeconds(audio.EndPTS, audio.TimeBase.Num, audio.TimeBase.Den)
			if generatedRatAbs(new(big.Rat).Sub(audioFirst, startSec)).Cmp(audioStartTol) > 0 ||
				generatedRatAbs(new(big.Rat).Sub(audioEnd, endSec)).Cmp(audioEndTol) > 0 {
				return invalid()
			}
		}
	}
	return closure, nil
}
