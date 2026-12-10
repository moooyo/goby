package ffmpeg

import (
	"fmt"
	"strconv"
	"strings"
)

const (
	cmafMovFlags        = "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont"
	cmafChunkedMovFlags = "frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont"
	progressiveMovFlags = "frag_keyframe+empty_moov+delay_moov+default_base_moof"
)

// EffectiveChunkDurationMS resolves the active progressive CMAF fragment
// duration in milliseconds for a given deterministic GOP grid duration.
// Returns 0 when progressive sub-segment chunking is disabled.
func EffectiveChunkDurationMS(gridMS, chunkMS int64) int64 {
	if gridMS <= 0 {
		gridMS = defaultGridDurationMS
	}
	if chunkMS < 0 {
		return 0
	}
	if chunkMS == 0 {
		if gridMS >= 2000 {
			return defaultChunkDurationMS
		}
		return 0
	}
	if chunkMS >= gridMS {
		return 0
	}
	return chunkMS
}

// BuildAudioCMAFArgs builds FFmpeg argv for Tier 2 Demuxed Hybrid Audio-Only
// CMAF transcoding, writing fragmented MP4 audio to pipe:1.
func BuildAudioCMAFArgs(spec AudioTranscodeSpec) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	threads := resolveThreads(spec.Threads)
	threadStr := strconv.Itoa(threads)
	codec := strings.ToLower(strings.TrimSpace(spec.AudioCodec))
	channels := resolveAudioChannels(spec.Channels)
	bitrate := resolveAudioBitrate(codec, spec.BitrateBPS)
	sampleRate := resolveAudioSampleRate(spec.SampleRate)
	segMS := spec.SegmentDurationMS
	if segMS == 0 {
		segMS = defaultSegmentDurationMS
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "level+warning",
		"-threads", threadStr,
		"-protocol_whitelist", "file,pipe",
	}

	if spec.InputFormat != "" {
		args = append(args, "-f", strings.ToLower(strings.TrimSpace(spec.InputFormat)))
	}

	inputSeekMS, outputTrimMS := resolveSeekAndPreRoll(spec.Input, spec.StartMS, spec.PreRollMS)
	if inputSeekMS > 0 {
		args = append(args, "-ss", formatMS(inputSeekMS))
	}
	args = append(args, "-i", spec.Input)
	if outputTrimMS > 0 {
		args = append(args, "-ss", formatMS(outputTrimMS))
	}
	if spec.DurationMS > 0 {
		args = append(args, "-t", formatMS(spec.DurationMS))
	}

	args = append(args,
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-vn", "-sn", "-dn",
		"-map", "0:"+strconv.Itoa(spec.AudioStreamIndex),
	)
	args = appendAudioEncoderArgs(args, codec, channels, bitrate, sampleRate, threadStr)
	if spec.StartMS > 0 {
		args = append(args, "-output_ts_offset", formatMS(spec.StartMS))
	}
	args = append(args,
		"-movflags", cmafMovFlags,
		"-frag_duration", strconv.FormatInt(segMS*1000, 10),
		"-f", "mp4",
		"pipe:1",
	)
	return args, nil
}

// BuildWindowCMAFArgs builds FFmpeg argv for Tier 3 Windowed Deterministic-Grid
// CMAF transcoding, writing fragmented MP4 video (and optional audio) to pipe:1
// aligned to GridDurationMS keyframe boundaries.
func BuildWindowCMAFArgs(spec WindowTranscodeSpec) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	threads := resolveThreads(spec.Threads)
	threadStr := strconv.Itoa(threads)
	gridMS := spec.GridDurationMS
	if gridMS == 0 {
		gridMS = defaultGridDurationMS
	}

	vcodec := normalizeCodec(spec.VideoCodec)
	srcDepth := resolveBitDepth(spec.SourceBitDepth)
	hdr := normalizeHDR(spec.SourceHDR)
	preserveHDR := shouldPreserveHDR(hdr, spec.PreserveHDR, vcodec)
	dstDepth := resolveBitDepth(spec.TargetBitDepth)
	if preserveHDR {
		dstDepth = 10
	}
	burnBitmap := strings.TrimSpace(spec.BurnSubtitleCodec) != "" && spec.BurnSubtitleStreamIndex >= 0
	burnAny := spec.BurnSubtitlePath != "" || len(spec.BurnSubtitleData) > 0 || burnBitmap

	sel := spec.Hardware.SelectBackend(BackendRequest{
		SourceCodec:      spec.SourceCodec,
		SourceBitDepth:   srcDepth,
		SourceChroma:     spec.SourceChroma,
		SourceHDR:        hdr,
		SourceInterlaced: spec.SourceInterlaced,
		PreserveHDR:      preserveHDR,
		TargetCodec:      vcodec,
		TargetBitDepth:   dstDepth,
		BurnSubtitle:     burnAny,
	})
	if hdr == HDRDolbyVision && !preserveHDR && sel.Filter != BackendVulkan {
		return nil, invalidSpec("dolby vision tone-mapping requires vulkan libplacebo filter (software zscale corrupts IPTPQc2 DoVi)")
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "level+warning",
		"-filter_threads", threadStr,
		"-filter_complex_threads", threadStr,
	}
	args = appendHardwareInitArgs(args, spec.Hardware, sel)
	args = append(args,
		"-threads", threadStr,
		"-protocol_whitelist", "file,pipe",
	)
	if spec.InputFormat != "" {
		args = append(args, "-f", strings.ToLower(strings.TrimSpace(spec.InputFormat)))
	}

	inputSeekMS, outputTrimMS := resolveSeekAndPreRoll(spec.Input, spec.StartMS, spec.PreRollMS)
	if inputSeekMS > 0 {
		args = append(args, "-ss", formatMS(inputSeekMS))
	}
	args = append(args, "-i", spec.Input)
	if outputTrimMS > 0 {
		args = append(args, "-ss", formatMS(outputTrimMS))
	}
	if spec.DurationMS > 0 {
		args = append(args, "-t", formatMS(spec.DurationMS))
	}

	filterParams := videoFilterParams{
		SourceBitDepth:      srcDepth,
		TargetBitDepth:      dstDepth,
		TargetWidth:         spec.TargetWidth,
		TargetHeight:        spec.TargetHeight,
		SourceHDR:           hdr,
		SourceInterlaced:    spec.SourceInterlaced,
		PreserveHDR:         preserveHDR,
		BurnSubtitlePath:    spec.BurnSubtitlePath,
		SubtitlePTSOffsetMS: spec.StartMS,
		BurnBitmap:          burnBitmap,
	}

	var vf string
	if burnBitmap {
		fc := buildBitmapOverlayFilterComplex(sel, filterParams, spec.VideoStreamIndex, spec.BurnSubtitleStreamIndex)
		args = append(args, "-filter_complex", fc)
	} else {
		vf = buildVideoFilter(sel, filterParams)
	}

	args = append(args,
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-sn", "-dn",
	)
	if burnBitmap {
		args = append(args, "-map", "[vout]")
	} else {
		args = append(args, "-map", "0:"+strconv.Itoa(spec.VideoStreamIndex))
	}

	acodec := strings.ToLower(strings.TrimSpace(spec.AudioCodec))
	hasAudio := acodec != "" && spec.AudioStreamIndex >= 0
	if hasAudio {
		args = append(args, "-map", "0:"+strconv.Itoa(spec.AudioStreamIndex))
	} else {
		args = append(args, "-an")
	}

	args = appendVideoEncoderArgs(args, videoEncodeParams{
		Codec:            vcodec,
		EncodeBackend:    sel.Encode,
		TargetBitDepth:   dstDepth,
		BitrateBPS:       spec.VideoBitrateBPS,
		Threads:          threads,
		ForceKeyFrameMS:  gridMS,
		ClosedGOP:        true,
		SourceHDR:        hdr,
		SourceInterlaced: spec.SourceInterlaced,
		PreserveHDR:      preserveHDR,
		FilterGraph:      vf,
		Container:        "mp4",
	})

	if hasAudio {
		if acodec == "copy" {
			args = append(args, "-c:a", "copy")
		} else {
			args = appendAudioEncoderArgs(
				args,
				acodec,
				resolveAudioChannels(spec.AudioChannels),
				resolveAudioBitrate(acodec, spec.AudioBitrateBPS),
				resolveAudioSampleRate(spec.AudioSampleRate),
				threadStr,
			)
		}
	}

	if spec.StartMS > 0 {
		args = append(args, "-output_ts_offset", formatMS(spec.StartMS))
	}
	chunkMS := EffectiveChunkDurationMS(gridMS, spec.ChunkDurationMS)
	if chunkMS > 0 && chunkMS < gridMS {
		args = append(args,
			"-movflags", cmafChunkedMovFlags,
			"-frag_duration", strconv.FormatInt(chunkMS*1000, 10),
			"-flush_packets", "1",
			"-f", "mp4",
			"pipe:1",
		)
	} else {
		args = append(args,
			"-movflags", cmafMovFlags,
			"-f", "mp4",
			"pipe:1",
		)
	}
	return args, nil
}

// BuildProgressiveArgs builds FFmpeg argv for protocol-neutral single-stream
// progressive fallback starting at StartMS, writing to pipe:1.
func BuildProgressiveArgs(spec ProgressiveSpec) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	threads := resolveThreads(spec.Threads)
	threadStr := strconv.Itoa(threads)
	container := strings.ToLower(strings.TrimSpace(spec.Container))

	vcodec := strings.ToLower(strings.TrimSpace(spec.VideoCodec))
	if vcodec != "" && vcodec != "copy" {
		vcodec = normalizeCodec(vcodec)
	}
	acodec := strings.ToLower(strings.TrimSpace(spec.AudioCodec))
	hasVideo := spec.VideoStreamIndex >= 0 && vcodec != ""
	hasAudio := spec.AudioStreamIndex >= 0 && acodec != ""

	srcDepth := resolveBitDepth(spec.SourceBitDepth)
	dstDepth := resolveBitDepth(spec.TargetBitDepth)
	hdr := normalizeHDR(spec.SourceHDR)

	var sel BackendSelection
	if hasVideo && vcodec != "copy" {
		sel = spec.Hardware.SelectBackend(BackendRequest{
			SourceCodec:      spec.SourceCodec,
			SourceBitDepth:   srcDepth,
			SourceChroma:     spec.SourceChroma,
			SourceHDR:        hdr,
			SourceInterlaced: spec.SourceInterlaced,
			TargetCodec:      vcodec,
			TargetBitDepth:   dstDepth,
			BurnSubtitle:     spec.BurnSubtitlePath != "",
		})
		if hdr == HDRDolbyVision && sel.Filter != BackendVulkan {
			return nil, invalidSpec("dolby vision tone-mapping requires vulkan libplacebo filter (software zscale corrupts IPTPQc2 DoVi)")
		}
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "level+warning",
		"-filter_threads", threadStr,
		"-filter_complex_threads", threadStr,
	}
	if hasVideo && vcodec != "copy" {
		args = appendHardwareInitArgs(args, spec.Hardware, sel)
	}
	args = append(args,
		"-threads", threadStr,
		"-protocol_whitelist", "file,pipe",
	)
	if spec.InputFormat != "" {
		args = append(args, "-f", strings.ToLower(strings.TrimSpace(spec.InputFormat)))
	}
	if spec.StartMS > 0 && spec.Input != "pipe:0" {
		args = append(args, "-ss", formatMS(spec.StartMS))
	}
	args = append(args, "-i", spec.Input)
	if spec.StartMS > 0 && spec.Input == "pipe:0" {
		args = append(args, "-ss", formatMS(spec.StartMS))
	}
	if spec.DurationMS > 0 {
		args = append(args, "-t", formatMS(spec.DurationMS))
	}

	args = append(args,
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-sn", "-dn",
	)
	if hasVideo {
		args = append(args, "-map", "0:"+strconv.Itoa(spec.VideoStreamIndex))
	} else {
		args = append(args, "-vn")
	}
	if hasAudio {
		args = append(args, "-map", "0:"+strconv.Itoa(spec.AudioStreamIndex))
	} else {
		args = append(args, "-an")
	}

	if hasVideo {
		if vcodec == "copy" {
			args = append(args, "-c:v", "copy")
		} else {
			vf := buildVideoFilter(sel, videoFilterParams{
				SourceBitDepth:      srcDepth,
				TargetBitDepth:      dstDepth,
				TargetWidth:         spec.TargetWidth,
				TargetHeight:        spec.TargetHeight,
				SourceHDR:           hdr,
				SourceInterlaced:    spec.SourceInterlaced,
				BurnSubtitlePath:    spec.BurnSubtitlePath,
				SubtitlePTSOffsetMS: spec.StartMS,
			})
			args = appendVideoEncoderArgs(args, videoEncodeParams{
				Codec:            vcodec,
				EncodeBackend:    sel.Encode,
				TargetBitDepth:   dstDepth,
				BitrateBPS:       spec.VideoBitrateBPS,
				Threads:          threads,
				SourceHDR:        hdr,
				SourceInterlaced: spec.SourceInterlaced,
				FilterGraph:      vf,
				Container:        container,
			})
		}
	}

	if hasAudio {
		if acodec == "copy" {
			args = append(args, "-c:a", "copy")
		} else {
			args = appendAudioEncoderArgs(
				args,
				acodec,
				resolveAudioChannels(spec.AudioChannels),
				resolveAudioBitrate(acodec, spec.AudioBitrateBPS),
				resolveAudioSampleRate(spec.AudioSampleRate),
				threadStr,
			)
		}
	}

	switch container {
	case "mp4":
		args = append(args, "-movflags", progressiveMovFlags, "-f", "mp4", "pipe:1")
	case "mkv":
		args = append(args, "-f", "matroska", "pipe:1")
	case "webm":
		args = append(args, "-f", "webm", "pipe:1")
	}
	return args, nil
}

// BuildSubtitleExtractArgs builds single-pass FFmpeg argv extracting all
// specified embedded subtitle streams and attachment files in one sequential
// read of the source container.
func BuildSubtitleExtractArgs(spec SubtitleExtractSpec) ([]string, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}

	threads := resolveThreads(spec.Threads)
	threadStr := strconv.Itoa(threads)

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-nostats",
		"-loglevel", "level+warning",
		"-y",
		"-threads", threadStr,
		"-protocol_whitelist", "file,pipe",
	}
	if spec.InputFormat != "" {
		args = append(args, "-f", strings.ToLower(strings.TrimSpace(spec.InputFormat)))
	}
	// -dump_attachment is an input option and must precede -i.
	if strings.TrimSpace(spec.DumpAttachmentsDir) != "" {
		args = append(args, "-dump_attachment:t", "")
	}
	for _, att := range spec.Attachments {
		args = append(args, "-dump_attachment:"+strconv.Itoa(att.StreamIndex), att.OutputPath)
	}
	args = append(args, "-i", spec.Input)

	if len(spec.Tracks) == 0 {
		// Attachment-only single-pass extraction still requires a sink output.
		args = append(args, "-t", "0", "-f", "null", "-")
		return args, nil
	}

	for _, tr := range spec.Tracks {
		codec := strings.ToLower(strings.TrimSpace(tr.Codec))
		if codec == "" {
			codec = "copy"
		}
		args = append(args,
			"-map", "0:"+strconv.Itoa(tr.StreamIndex),
			"-vn", "-an", "-dn",
			"-c:s", codec,
			tr.OutputPath,
		)
	}
	return args, nil
}

type videoFilterParams struct {
	SourceBitDepth      int
	TargetBitDepth      int
	TargetWidth         int
	TargetHeight        int
	SourceHDR           string
	SourceInterlaced    bool
	PreserveHDR         bool
	BurnSubtitlePath    string
	SubtitlePTSOffsetMS int64
	BurnBitmap          bool
}

type videoEncodeParams struct {
	Codec            string
	EncodeBackend    string
	TargetBitDepth   int
	BitrateBPS       int64
	Threads          int
	ForceKeyFrameMS  int64
	ClosedGOP        bool
	SourceHDR        string
	SourceInterlaced bool
	PreserveHDR      bool
	FilterGraph      string
	Container        string
}

func appendHardwareInitArgs(args []string, hw HardwareMatrix, sel BackendSelection) []string {
	if sel.Decode == BackendSoftware && sel.Encode == BackendSoftware && sel.Filter == BackendSoftware {
		return args
	}

	if sel.Filter == BackendVulkan {
		dev := strings.TrimSpace(hw.DevicePath)
		if dev == "" && (sel.Decode == BackendVAAPI || sel.Encode == BackendVAAPI || sel.Decode == BackendQSV || sel.Encode == BackendQSV || normalizeBackend(hw.Backend) == BackendVAAPI || normalizeBackend(hw.Backend) == BackendQSV) {
			dev = defaultDRIDevice
		}
		if strings.HasPrefix(dev, "/dev/dri/") {
			args = append(args, "-init_hw_device", "drm=gobydrm:"+dev)
			if sel.Decode == BackendVAAPI || sel.Encode == BackendVAAPI {
				args = append(args, "-init_hw_device", "vaapi=goby@gobydrm")
			}
			if sel.Decode == BackendQSV || sel.Encode == BackendQSV {
				args = append(args, "-init_hw_device", "vaapi=gobyva@gobydrm", "-init_hw_device", "qsv=goby@gobyva")
			}
			args = append(args, "-init_hw_device", "vulkan=gobyvk@gobydrm", "-filter_hw_device", "gobyvk")
		} else {
			args = append(args, "-init_hw_device", "vulkan=gobyvk", "-filter_hw_device", "gobyvk")
		}
		if sel.Decode == BackendCUDA || sel.Encode == BackendNVENC {
			cudaDev := defaultCUDADevice
			if dev != "" && !strings.HasPrefix(dev, "/dev/dri/") {
				cudaDev = dev
			}
			args = append(args, "-init_hw_device", "cuda=goby:"+cudaDev)
		}
		switch sel.Decode {
		case BackendVAAPI:
			args = append(args, "-hwaccel", "vaapi", "-hwaccel_device", "goby", "-hwaccel_output_format", "vaapi")
		case BackendCUDA:
			args = append(args, "-hwaccel", "cuda", "-hwaccel_device", "goby", "-hwaccel_output_format", "cuda")
		case BackendQSV:
			args = append(args, "-hwaccel", "qsv", "-hwaccel_device", "goby", "-hwaccel_output_format", "qsv")
		}
		return args
	}

	primary := sel.Encode
	if primary == BackendNVENC {
		primary = BackendCUDA
	}
	if primary == BackendSoftware {
		primary = sel.Decode
	}

	dev := strings.TrimSpace(hw.DevicePath)
	switch primary {
	case BackendVAAPI:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args, "-init_hw_device", "vaapi=goby:"+dev, "-filter_hw_device", "goby")
	case BackendQSV:
		if dev == "" {
			dev = defaultDRIDevice
		}
		args = append(args,
			"-init_hw_device", "vaapi=gobyva:"+dev,
			"-init_hw_device", "qsv=goby@gobyva",
			"-filter_hw_device", "goby",
		)
	case BackendCUDA:
		if dev == "" {
			dev = defaultCUDADevice
		}
		args = append(args, "-init_hw_device", "cuda=goby:"+dev, "-filter_hw_device", "goby")
	}

	if sel.Decode != BackendSoftware {
		args = append(args,
			"-hwaccel", sel.Decode,
			"-hwaccel_device", "goby",
			"-hwaccel_output_format", sel.Decode,
		)
	}
	return args
}

func buildVideoFilter(sel BackendSelection, p videoFilterParams) string {
	dstHWFmt := hwPixelFormat(p.TargetBitDepth)

	// Zero-copy VA-API path: keep frames strictly in GPU memory with no
	// hwdownload/hwupload transfers.
	if sel.ZeroCopyVAAPI {
		var filters []string
		if p.SourceInterlaced {
			filters = append(filters, "deinterlace_vaapi=mode=default:rate=frame:auto=0")
		}
		if p.TargetWidth > 0 && p.TargetHeight > 0 {
			filters = append(filters, fmt.Sprintf("scale_vaapi=%d:%d:%s", p.TargetWidth, p.TargetHeight, dstHWFmt))
		} else if p.SourceBitDepth != p.TargetBitDepth {
			filters = append(filters, "scale_vaapi=format="+dstHWFmt)
		}
		return strings.Join(filters, ",")
	}

	pre, post := buildVideoFilterParts(sel, p)
	return strings.Join(append(pre, post...), ",")
}

func buildBitmapOverlayFilterComplex(sel BackendSelection, p videoFilterParams, videoStreamIdx, subStreamIdx int) string {
	pre, post := buildVideoFilterParts(sel, p)
	var stages []string

	vIn := fmt.Sprintf("[0:%d]", videoStreamIdx)
	if len(pre) > 0 {
		stages = append(stages, vIn+strings.Join(pre, ",")+"[vbase]")
		vIn = "[vbase]"
	}

	sIn := fmt.Sprintf("[0:%d]", subStreamIdx)
	if p.TargetWidth > 0 && p.TargetHeight > 0 {
		stages = append(stages, fmt.Sprintf("%sscale=w=%d:h=%d:force_original_aspect_ratio=decrease[sub]", sIn, p.TargetWidth, p.TargetHeight))
		sIn = "[sub]"
	}

	overlay := "overlay=x=(W-w)/2:y=(H-h)/2:eof_action=pass"
	if p.TargetBitDepth == 10 {
		overlay += ":format=yuv420p10"
	}
	tail := overlay
	if len(post) > 0 {
		tail += "," + strings.Join(post, ",")
	}
	stages = append(stages, vIn+sIn+tail+"[vout]")
	return strings.Join(stages, ";")
}

func buildVideoFilterParts(sel BackendSelection, p videoFilterParams) (pre []string, post []string) {
	srcHWFmt := hwPixelFormat(p.SourceBitDepth)
	dstHWFmt := hwPixelFormat(p.TargetBitDepth)
	dstSWFmt := swPixelFormat(p.TargetBitDepth)
	toneMapHDR := p.SourceHDR != HDRNone && !p.PreserveHDR
	burnAny := p.BurnSubtitlePath != "" || p.BurnBitmap

	scaledInFilter := false
	currentFmt := ""

	switch sel.Filter {
	case BackendVulkan:
		// When decoding via VA-API on the same DRM render node, zero-copy import
		// the decoded VA-API surface directly into Vulkan via DMA-BUF instead of
		// downloading 4K 10-bit frames to CPU RAM.
		vulkanHWInput := sel.Decode == BackendVAAPI
		if vulkanHWInput {
			pre = append(pre, "hwmap=derive_device=vulkan")
		} else if sel.Decode != BackendSoftware {
			pre = append(pre, "hwdownload", "format="+srcHWFmt)
		}

		// Output directly in the target hardware pixel format (nv12/p010le) when
		// feeding a hardware encoder without CPU subtitle burn-in, avoiding an
		// extra yuv420p -> nv12 CPU pixel format conversion.
		lpFmt := dstSWFmt
		if !burnAny && (sel.Encode == BackendVAAPI || sel.Encode == BackendQSV || sel.Encode == BackendNVENC) {
			lpFmt = dstHWFmt
		}

		lpParts := make([]string, 0, 8)
		if p.TargetWidth > 0 && p.TargetHeight > 0 {
			lpParts = append(lpParts, fmt.Sprintf("w=%d", p.TargetWidth), fmt.Sprintf("h=%d", p.TargetHeight))
			scaledInFilter = true
		}
		lpParts = append(lpParts, "format="+lpFmt)
		if p.SourceInterlaced {
			lpParts = append(lpParts, "deinterlace=yadif", "send_fields=0")
		}
		if toneMapHDR {
			lpParts = append(lpParts, "colorspace=bt709", "color_primaries=bt709", "color_trc=bt709", "range=tv")
			if p.SourceHDR == HDRDolbyVision {
				lpParts = append(lpParts, "apply_dolbyvision=1", "tonemapping=bt.2390", "peak_detect=0")
			} else {
				lpParts = append(lpParts, "apply_dolbyvision=0", "tonemapping=bt.2390", "peak_detect=0")
			}
		}
		pre = append(pre, "libplacebo="+strings.Join(lpParts, ":"))
		if vulkanHWInput {
			// RADV Vulkan -> VA-API reverse hwmap fails target->texture.renderable
			// validation on AMD gfx1150; download the already-downscaled frame (1/8
			// bandwidth of 4K p010le) before stripping HDR side-data and uploading.
			pre = append(pre, "hwdownload", "format="+lpFmt)
		} else {
			pre = append(pre, "format="+lpFmt)
		}
		currentFmt = lpFmt
		if toneMapHDR {
			pre = append(pre, stripHDRSideDataFilters()...)
		}

	case BackendVAAPI:
		if sel.Decode == BackendSoftware {
			pre = append(pre, "format="+srcHWFmt, "hwupload=extra_hw_frames=64")
		}
		if p.SourceInterlaced {
			pre = append(pre, "deinterlace_vaapi=mode=default:rate=frame:auto=0")
		}
		pre = append(pre, "hwdownload", "format="+srcHWFmt)
		currentFmt = srcHWFmt

	default:
		if sel.Decode != BackendSoftware {
			pre = append(pre, "hwdownload", "format="+srcHWFmt)
		}
		if p.SourceInterlaced {
			pre = append(pre, "bwdif=mode=send_frame:parity=auto:deint=all")
		}
		if toneMapHDR && p.SourceHDR != HDRDolbyVision {
			transferIn := "smpte2084"
			if p.SourceHDR == HDRHLG {
				transferIn = "arib-std-b67"
			}
			pre = append(pre,
				"zscale=transferin="+transferIn+":primariesin=2020:matrixin=2020_ncl:rangein=limited:transfer=linear:npl=100",
				"format=gbrpf32le",
				"zscale=primaries=709",
				"tonemap=tonemap=hable:desat=2.0",
				"zscale=primaries=709:transfer=709:matrix=709:range=limited:dither=error_diffusion",
				"format="+dstSWFmt,
			)
			pre = append(pre, stripHDRSideDataFilters()...)
			pre = append(pre, "setparams=range=limited:color_primaries=bt709:color_trc=bt709:colorspace=bt709")
			currentFmt = dstSWFmt
		}
	}

	if p.BurnSubtitlePath != "" {
		if p.SubtitlePTSOffsetMS > 0 {
			offsetSec := formatMS(p.SubtitlePTSOffsetMS)
			pre = append(pre,
				"setpts=PTS+"+offsetSec+"/TB",
				"subtitles=filename="+escapeFilterValue(p.BurnSubtitlePath),
				"setpts=PTS-"+offsetSec+"/TB",
			)
		} else {
			pre = append(pre, "subtitles=filename="+escapeFilterValue(p.BurnSubtitlePath))
		}
		currentFmt = ""
	}
	if !scaledInFilter && p.TargetWidth > 0 && p.TargetHeight > 0 {
		pre = append(pre, fmt.Sprintf("scale=w=%d:h=%d", p.TargetWidth, p.TargetHeight))
	}
	if p.BurnBitmap {
		// Bitmap overlay runs between pre and post in -filter_complex, so reset
		// currentFmt to ensure post emits the exact pixel format needed by encode.
		currentFmt = ""
	}

	switch sel.Encode {
	case BackendVAAPI:
		upload := "hwupload=extra_hw_frames=64"
		if sel.Filter == BackendVulkan {
			upload = "hwupload=derive_device=vaapi:extra_hw_frames=64"
		}
		if currentFmt != dstHWFmt {
			post = append(post, "format="+dstHWFmt)
		}
		post = append(post, upload)
	case BackendQSV:
		if currentFmt != dstHWFmt {
			post = append(post, "format="+dstHWFmt)
		}
		post = append(post, "hwupload=extra_hw_frames=64")
	case BackendNVENC:
		if currentFmt != dstHWFmt {
			post = append(post, "format="+dstHWFmt)
		}
	default:
		if p.BurnBitmap || len(pre) == 0 || pre[len(pre)-1] != "format="+dstSWFmt {
			post = append(post, "format="+dstSWFmt)
		}
	}

	return pre, post
}

func appendVideoEncoderArgs(args []string, p videoEncodeParams) []string {
	encoder := videoEncoderName(p.Codec, p.EncodeBackend)
	bitrate := p.BitrateBPS
	if bitrate == 0 {
		bitrate = defaultVideoBitrateBPS
	}
	threadStr := strconv.Itoa(p.Threads)

	args = append(args, "-c:v", encoder, "-threads:v", threadStr)
	if p.ForceKeyFrameMS > 0 {
		args = append(args, "-force_key_frames", "expr:gte(t,n_forced*"+formatMS(p.ForceKeyFrameMS)+")")
	}
	if p.FilterGraph != "" {
		args = append(args, "-vf", p.FilterGraph)
	}
	if p.SourceInterlaced {
		args = append(args, "-field_order", "progressive")
	}
	if p.SourceHDR != HDRNone {
		if p.PreserveHDR {
			colorTRC := "smpte2084"
			if p.SourceHDR == HDRHLG {
				colorTRC = "arib-std-b67"
			}
			args = append(args,
				"-color_primaries", "bt2020",
				"-color_trc", colorTRC,
				"-colorspace", "bt2020nc",
				"-color_range", "tv",
			)
		} else {
			args = append(args,
				"-color_primaries", "bt709",
				"-color_trc", "bt709",
				"-colorspace", "bt709",
				"-color_range", "tv",
			)
		}
	}

	if profile := videoProfile(p.Codec, p.TargetBitDepth); profile != "" {
		args = append(args, "-profile:v", profile)
	}

	if p.EncodeBackend == BackendSoftware {
		args = append(args, "-pix_fmt", swPixelFormat(p.TargetBitDepth))
		switch p.Codec {
		case "h264":
			args = append(args, "-preset", "veryfast", "-sc_threshold", "0", "-flags", "+cgop")
		case "hevc":
			x265Threads := min(p.Threads, 16)
			x265Params := fmt.Sprintf("pools=none:frame-threads=%d:wpp=0:open-gop=0:scenecut=0:repeat-headers=1", x265Threads)
			args = append(args, "-preset", "veryfast", "-forced-idr", "1", "-flags", "+cgop", "-x265-params", x265Params)
		case "av1":
			args = append(args, "-usage", "realtime", "-cpu-used", "8", "-row-mt", "1", "-lag-in-frames", "0")
		case "vp9":
			args = append(args, "-deadline", "realtime", "-cpu-used", "6", "-row-mt", "1")
		}
	} else {
		switch p.EncodeBackend {
		case BackendVAAPI:
			args = append(args, "-flags", "+cgop", "-idr_interval", "0")
		case BackendNVENC:
			args = append(args, "-preset", "p4", "-forced-idr", "1", "-no-scenecut", "1")
		case BackendQSV:
			args = append(args, "-idr_interval", "0", "-forced_idr", "1")
		}
	}

	if p.Container == "mp4" && p.Codec == "hevc" {
		args = append(args, "-tag:v", "hvc1")
	}

	if (p.EncodeBackend == BackendSoftware || p.EncodeBackend == "") && (p.Codec == "h264" || p.Codec == "hevc") {
		args = append(args,
			"-crf", "21",
			"-maxrate", strconv.FormatInt(bitrate, 10),
			"-bufsize", strconv.FormatInt(bitrate*2, 10),
		)
	} else {
		args = append(args,
			"-b:v", strconv.FormatInt(bitrate, 10),
			"-maxrate", strconv.FormatInt(bitrate, 10),
			"-bufsize", strconv.FormatInt(bitrate*2, 10),
		)
	}
	return args
}

func appendAudioEncoderArgs(args []string, codec string, channels int, bitrate int64, sampleRate int, threadStr string) []string {
	switch codec {
	case "opus":
		args = append(args, "-c:a", "libopus", "-vbr", "on")
	default:
		args = append(args, "-c:a", "aac", "-profile:a", "aac_low")
	}
	return append(args,
		"-threads:a", threadStr,
		"-b:a", strconv.FormatInt(bitrate, 10),
		"-ac", strconv.Itoa(channels),
		"-ar", strconv.Itoa(sampleRate),
	)
}

func stripHDRSideDataFilters() []string {
	return []string{
		"sidedata=mode=delete:type=MASTERING_DISPLAY_METADATA",
		"sidedata=mode=delete:type=CONTENT_LIGHT_LEVEL",
		"sidedata=mode=delete:type=DYNAMIC_HDR_PLUS",
		"sidedata=mode=delete:type=DOVI_RPU_BUFFER",
		"sidedata=mode=delete:type=DOVI_METADATA",
	}
}

// resolveSeekAndPreRoll splits StartMS and PreRollMS into a fast pre-input seek
// and an accurate post-input decode trim.
//
// For seekable file inputs, FFmpeg fast-seeks to max(0, StartMS-PreRollMS)
// before -i and trims the remaining pre-roll after -i so decoding starts from
// a preceding keyframe while output aligns cleanly to StartMS.
//
// For pipe:0 inputs (Demux-at-Edge chunks already sliced starting PreRollMS
// before StartMS), no pre-input seek is emitted and only the post-input trim
// discards the pre-roll portion.
func isPipeInput(input string) bool {
	return input == "pipe:0" || input == "pipe:" || strings.HasPrefix(input, "pipe:")
}

func resolveSeekAndPreRoll(input string, startMS, preRollMS int64) (inputSeekMS, outputTrimMS int64) {
	if isPipeInput(input) {
		if preRollMS > 0 {
			return 0, preRollMS
		}
		return 0, 0
	}
	if startMS <= 0 {
		return 0, 0
	}
	if preRollMS <= 0 {
		return startMS, 0
	}
	if preRollMS >= startMS {
		return 0, startMS
	}
	return startMS - preRollMS, preRollMS
}

func formatMS(ms int64) string {
	return fmt.Sprintf("%d.%03d", ms/1000, ms%1000)
}

func resolveThreads(threads int) int {
	if threads <= 0 {
		return defaultThreads
	}
	return threads
}

func resolveBitDepth(depth int) int {
	if depth <= 0 {
		return 8
	}
	return depth
}

func resolveAudioChannels(channels int) int {
	if channels <= 0 {
		return defaultAudioChannels
	}
	return channels
}

func resolveAudioBitrate(codec string, bitrate int64) int64 {
	if bitrate > 0 {
		return bitrate
	}
	if codec == "opus" {
		return defaultOpusBitrateBPS
	}
	return defaultAACBitrateBPS
}

func resolveAudioSampleRate(sampleRate int) int {
	if sampleRate <= 0 {
		return defaultAudioSampleRate
	}
	return sampleRate
}

func hwPixelFormat(bitDepth int) string {
	if bitDepth == 10 {
		return "p010le"
	}
	return "nv12"
}

func swPixelFormat(bitDepth int) string {
	if bitDepth == 10 {
		return "yuv420p10le"
	}
	return "yuv420p"
}

func videoEncoderName(codec, backend string) string {
	if backend == BackendSoftware || backend == "" {
		switch codec {
		case "h264":
			return "libx264"
		case "hevc":
			return "libx265"
		case "av1":
			return "libaom-av1"
		case "vp9":
			return "libvpx-vp9"
		}
	}
	return codec + "_" + backend
}

func videoProfile(codec string, bitDepth int) string {
	switch codec {
	case "h264":
		return "high"
	case "hevc":
		if bitDepth == 10 {
			return "main10"
		}
		return "main"
	case "av1":
		return "main"
	case "vp9":
		if bitDepth == 10 {
			return "2"
		}
		return "0"
	default:
		return ""
	}
}

func escapeFilterValue(value string) string {
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`:`, `\:`,
		`'`, `\'`,
		`[`, `\[`,
		`]`, `\]`,
		`,`, `\,`,
		`;`, `\;`,
	)
	return replacer.Replace(value)
}
