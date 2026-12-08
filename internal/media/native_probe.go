package media

import (
	"encoding/binary"
	"fmt"
	"math/big"
	"os"
	"strings"
)

const (
	// Cap in-memory container metadata reads so corrupted or unusually massive
	// headers transparently fall back to ffprobe without unbounded allocations.
	nativeMaxMoovBytes      = 16 << 20
	nativeMaxEBMLBlockBytes = 4 << 20
)

// tryNativeContainerProbe attempts to extract complete, ffprobe-equivalent
// technical metadata directly from self-contained MP4/MOV, Matroska/WebM,
// FLAC, or Ogg (Opus/Vorbis) container headers without spawning an ffprobe
// subprocess.
//
// Any unsupported container, HDR/Dolby Vision stream, attached picture,
// fragmented stream, or ambiguous codec configuration returns (Info{}, false)
// so ProbeFile transparently falls back to ffprobe.
func tryNativeContainerProbe(file *os.File, size int64) (Info, bool) {
	if file == nil || size < 16 {
		return Info{}, false
	}
	var head [16]byte
	if _, err := file.ReadAt(head[:], 0); err != nil {
		return Info{}, false
	}
	// EBML / Matroska / WebM signature: 0x1A 0x45 0xDF 0xA3
	if head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3 {
		return probeMKVNative(file, size)
	}
	// Native FLAC signature: "fLaC"
	if head[0] == 'f' && head[1] == 'L' && head[2] == 'a' && head[3] == 'C' {
		return probeFLACNative(file, size)
	}
	// Ogg container signature: "OggS"
	if head[0] == 'O' && head[1] == 'g' && head[2] == 'g' && head[3] == 'S' {
		return probeOggNative(file, size)
	}
	// ISO BMFF / MP4 / MOV top-level box types at bytes [4:8].
	boxType := string(head[4:8])
	switch boxType {
	case "ftyp", "moov", "mdat", "free", "skip", "wide", "pnot":
		return probeMP4Native(file, size)
	}
	return Info{}, false
}

// bitReader reads MSB-first bits from a byte slice (used for H.264/HEVC RBSP and
// AV1/AAC configuration records).
type bitReader struct {
	data []byte
	pos  int // bit offset
}

func (r *bitReader) remaining() int {
	return len(r.data)*8 - r.pos
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n < 0 || n > 32 || r.pos+n > len(r.data)*8 {
		return 0, false
	}
	var v uint32
	for i := 0; i < n; i++ {
		byteIdx := r.pos >> 3
		bitIdx := 7 - (r.pos & 7)
		v = (v << 1) | uint32((r.data[byteIdx]>>bitIdx)&1)
		r.pos++
	}
	return v, true
}

func (r *bitReader) skipBits(n int) bool {
	if n < 0 || r.pos+n > len(r.data)*8 {
		return false
	}
	r.pos += n
	return true
}

func (r *bitReader) readFlag() (bool, bool) {
	v, ok := r.readBits(1)
	return v == 1, ok
}

func (r *bitReader) readUE() (uint32, bool) {
	zeros := 0
	for {
		bit, ok := r.readBits(1)
		if !ok {
			return 0, false
		}
		if bit == 1 {
			break
		}
		zeros++
		if zeros > 31 {
			return 0, false
		}
	}
	if zeros == 0 {
		return 0, true
	}
	rest, ok := r.readBits(zeros)
	if !ok {
		return 0, false
	}
	return ((uint32(1) << zeros) - 1) + rest, true
}

func (r *bitReader) readSE() (int32, bool) {
	ue, ok := r.readUE()
	if !ok {
		return 0, false
	}
	if ue&1 == 1 {
		return int32((ue + 1) >> 1), true
	}
	return -int32(ue >> 1), true
}

// removeEmulationPrevention strips H.264/HEVC 0x00 0x00 0x03 emulation bytes.
func removeEmulationPrevention(nal []byte) []byte {
	out := make([]byte, 0, len(nal))
	zeros := 0
	for i := 0; i < len(nal); i++ {
		b := nal[i]
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		out = append(out, b)
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

type nativeVideoConfig struct {
	profile        string
	level          int
	bitDepth       int
	pixelFormat    string
	width          int
	height         int
	refFrames      int
	fieldOrder     string
	interlaceKnown bool
	colorRange     string
	colorPrimaries string
	colorTransfer  string
	colorSpace     string
	isHDR          bool
}

// parseAVCC parses an ISO/IEC 14496-15 AVCDecoderConfigurationRecord (avcC) and
// its first SPS NAL unit. Returns ok=false on malformed, interlaced, or HDR
// streams so the caller falls back to ffprobe.
func parseAVCC(data []byte) (nativeVideoConfig, bool) {
	if len(data) < 7 || data[0] != 1 {
		return nativeVideoConfig{}, false
	}
	numSPS := int(data[5] & 0x1f)
	if numSPS == 0 {
		return nativeVideoConfig{}, false
	}
	pos := 6
	if pos+2 > len(data) {
		return nativeVideoConfig{}, false
	}
	spsLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	if spsLen < 4 || pos+spsLen > len(data) {
		return nativeVideoConfig{}, false
	}
	spsNAL := data[pos : pos+spsLen]
	// NAL unit type 7 = SPS.
	if spsNAL[0]&0x1f != 7 {
		return nativeVideoConfig{}, false
	}
	return parseH264SPS(spsNAL[1:])
}

func parseH264SPS(raw []byte) (nativeVideoConfig, bool) {
	rbsp := removeEmulationPrevention(raw)
	if len(rbsp) < 3 {
		return nativeVideoConfig{}, false
	}
	br := bitReader{data: rbsp}
	profileIDC, ok := br.readBits(8)
	if !ok {
		return nativeVideoConfig{}, false
	}
	constraints, ok := br.readBits(8)
	if !ok {
		return nativeVideoConfig{}, false
	}
	levelIDC, ok := br.readBits(8)
	if !ok {
		return nativeVideoConfig{}, false
	}
	if _, ok := br.readUE(); !ok { // seq_parameter_set_id
		return nativeVideoConfig{}, false
	}

	chromaFormatIDC := uint32(1)
	separateColourPlane := false
	bitDepthLuma := 8
	if profileIDC == 100 || profileIDC == 110 || profileIDC == 122 || profileIDC == 244 ||
		profileIDC == 44 || profileIDC == 83 || profileIDC == 86 || profileIDC == 118 ||
		profileIDC == 128 || profileIDC == 138 || profileIDC == 139 || profileIDC == 134 || profileIDC == 135 {
		var ok bool
		chromaFormatIDC, ok = br.readUE()
		if !ok || chromaFormatIDC > 3 {
			return nativeVideoConfig{}, false
		}
		if chromaFormatIDC == 3 {
			separateColourPlane, ok = br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
		}
		bdLumaMinus8, ok := br.readUE()
		if !ok || bdLumaMinus8 > 6 {
			return nativeVideoConfig{}, false
		}
		bitDepthLuma = int(bdLumaMinus8) + 8
		if _, ok := br.readUE(); !ok { // bit_depth_chroma_minus8
			return nativeVideoConfig{}, false
		}
		if _, ok := br.readFlag(); !ok { // qpprime_y_zero_transform_bypass_flag
			return nativeVideoConfig{}, false
		}
		seqScalingMatrix, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if seqScalingMatrix {
			count := 8
			if chromaFormatIDC == 3 {
				count = 12
			}
			for i := 0; i < count; i++ {
				present, ok := br.readFlag()
				if !ok {
					return nativeVideoConfig{}, false
				}
				if present {
					size := 16
					if i >= 6 {
						size = 64
					}
					lastScale, nextScale := 8, 8
					for j := 0; j < size; j++ {
						if nextScale != 0 {
							delta, ok := br.readSE()
							if !ok {
								return nativeVideoConfig{}, false
							}
							nextScale = (lastScale + int(delta) + 256) % 256
						}
						if nextScale != 0 {
							lastScale = nextScale
						}
					}
				}
			}
		}
	}

	if _, ok := br.readUE(); !ok { // log2_max_frame_num_minus4
		return nativeVideoConfig{}, false
	}
	pocType, ok := br.readUE()
	if !ok {
		return nativeVideoConfig{}, false
	}
	switch pocType {
	case 0:
		if _, ok := br.readUE(); !ok { // log2_max_pic_order_cnt_lsb_minus4
			return nativeVideoConfig{}, false
		}
	case 1:
		if !br.skipBits(1) {
			return nativeVideoConfig{}, false
		}
		if _, ok := br.readSE(); !ok {
			return nativeVideoConfig{}, false
		}
		if _, ok := br.readSE(); !ok {
			return nativeVideoConfig{}, false
		}
		numRef, ok := br.readUE()
		if !ok || numRef > 256 {
			return nativeVideoConfig{}, false
		}
		for i := uint32(0); i < numRef; i++ {
			if _, ok := br.readSE(); !ok {
				return nativeVideoConfig{}, false
			}
		}
	case 2:
	default:
		return nativeVideoConfig{}, false
	}

	if _, ok := br.readUE(); !ok { // max_num_ref_frames
		return nativeVideoConfig{}, false
	}
	if _, ok := br.readFlag(); !ok { // gaps_in_frame_num_value_allowed_flag
		return nativeVideoConfig{}, false
	}
	picWidthInMbsMinus1, ok := br.readUE()
	if !ok {
		return nativeVideoConfig{}, false
	}
	picHeightInMapUnitsMinus1, ok := br.readUE()
	if !ok {
		return nativeVideoConfig{}, false
	}
	frameMbsOnly, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if !frameMbsOnly {
		// Interlaced / MBAFF streams need ffprobe field-order detection.
		return nativeVideoConfig{}, false
	}
	if _, ok := br.readFlag(); !ok { // direct_8x8_inference_flag
		return nativeVideoConfig{}, false
	}
	var cropLeft, cropRight, cropTop, cropBottom uint32
	frameCropping, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if frameCropping {
		if cropLeft, ok = br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
		if cropRight, ok = br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
		if cropTop, ok = br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
		if cropBottom, ok = br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
	}

	subWidthC, subHeightC := uint32(1), uint32(1)
	if !separateColourPlane {
		switch chromaFormatIDC {
		case 1:
			subWidthC, subHeightC = 2, 2
		case 2:
			subWidthC, subHeightC = 2, 1
		}
	}
	cropUnitX := subWidthC
	cropUnitY := subHeightC
	if chromaFormatIDC == 0 || separateColourPlane {
		cropUnitX, cropUnitY = 1, 1
	}
	width := int((picWidthInMbsMinus1+1)*16 - (cropLeft+cropRight)*cropUnitX)
	height := int((picHeightInMapUnitsMinus1+1)*16 - (cropTop+cropBottom)*cropUnitY)
	if width <= 0 || height <= 0 {
		return nativeVideoConfig{}, false
	}

	cfg := nativeVideoConfig{
		profile:        h264ProfileName(profileIDC, constraints),
		level:          int(levelIDC),
		bitDepth:       bitDepthLuma,
		pixelFormat:    yuvPixelFormat(chromaFormatIDC, bitDepthLuma, false),
		width:          width,
		height:         height,
		refFrames:      1,
		fieldOrder:     "progressive",
		interlaceKnown: true,
	}
	if cfg.profile == "" || cfg.pixelFormat == "" {
		return nativeVideoConfig{}, false
	}

	vuiPresent, ok := br.readFlag()
	if ok && vuiPresent {
		arPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if arPresent {
			arIDC, ok := br.readBits(8)
			if !ok {
				return nativeVideoConfig{}, false
			}
			if arIDC == 255 {
				if !br.skipBits(32) {
					return nativeVideoConfig{}, false
				}
			}
		}
		overscanPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if overscanPresent {
			if !br.skipBits(1) {
				return nativeVideoConfig{}, false
			}
		}
		videoSignalPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if videoSignalPresent {
			if !br.skipBits(3) { // video_format
				return nativeVideoConfig{}, false
			}
			fullRange, ok := br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
			if fullRange {
				cfg.colorRange = "pc"
				if chromaFormatIDC == 1 && bitDepthLuma == 8 {
					cfg.pixelFormat = "yuvj420p"
				}
			} else {
				cfg.colorRange = "tv"
			}
			colourDescPresent, ok := br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
			if colourDescPresent {
				primaries, ok1 := br.readBits(8)
				transfer, ok2 := br.readBits(8)
				matrix, ok3 := br.readBits(8)
				if !ok1 || !ok2 || !ok3 {
					return nativeVideoConfig{}, false
				}
				if isHDRTransfer(transfer) {
					cfg.isHDR = true
					return cfg, false
				}
				cfg.colorPrimaries = isoColorPrimaries(primaries)
				cfg.colorTransfer = isoColorTransfer(transfer)
				cfg.colorSpace = isoColorSpace(matrix)
			}
		}
	}

	return cfg, true
}

func h264ProfileName(profileIDC, constraints uint32) string {
	constraintSet1 := (constraints & 0x40) != 0
	constraintSet3 := (constraints & 0x10) != 0
	switch profileIDC {
	case 66:
		if constraintSet1 {
			return "Constrained Baseline"
		}
		return "Baseline"
	case 77:
		return "Main"
	case 88:
		return "Extended"
	case 100:
		return "High"
	case 110:
		if constraintSet3 {
			return "High 10 Intra"
		}
		return "High 10"
	case 122:
		if constraintSet3 {
			return "High 4:2:2 Intra"
		}
		return "High 4:2:2"
	case 244:
		if constraintSet3 {
			return "High 4:4:4 Intra"
		}
		return "High 4:4:4 Predictive"
	default:
		return ""
	}
}

// parseHVCC parses an ISO/IEC 14496-15 HEVCDecoderConfigurationRecord (hvcC).
// 8-bit SDR profiles are accepted when no HDR/BT.2020 color tags are present.
// 10-bit Main 10 4:2:0 is accepted ONLY when an SPS NAL inside hvcC explicitly
// carries VUI color description confirming SDR (BT.709/BT.470/SMPTE 170M).
// Any HDR transfer (PQ/HLG), BT.2020, missing/unknown VUI on 10-bit, 12-bit,
// Dolby Vision NALs, HDR SEI payloads, or unknown profile returns ok=false for
// ffprobe fallback.
func parseHVCC(data []byte) (nativeVideoConfig, bool) {
	if len(data) < 23 || data[0] != 1 {
		return nativeVideoConfig{}, false
	}
	profileIDC := data[1] & 0x1f
	levelIDC := int(data[12])
	chromaFormat := uint32(data[16] & 0x03)
	bitDepthLuma := int(data[17]&0x07) + 8
	bitDepthChroma := int(data[18]&0x07) + 8
	if bitDepthChroma != bitDepthLuma {
		return nativeVideoConfig{}, false
	}

	var profile string
	switch profileIDC {
	case 1:
		profile = "Main"
	case 2:
		profile = "Main 10"
	case 3:
		profile = "Main Still Picture"
	case 4:
		profile = "Rext"
	default:
		return nativeVideoConfig{}, false
	}
	switch bitDepthLuma {
	case 8:
		// 8-bit SDR profiles allowed.
	case 10:
		// Only 10-bit Main 10 4:2:0 is eligible, and only when SPS VUI explicitly
		// confirms SDR below.
		if profileIDC != 2 || chromaFormat != 1 {
			return nativeVideoConfig{}, false
		}
	default:
		// 12-bit or non-standard depths always fall back to ffprobe.
		return nativeVideoConfig{}, false
	}
	pixFmt := yuvPixelFormat(chromaFormat, bitDepthLuma, false)
	if pixFmt == "" {
		return nativeVideoConfig{}, false
	}
	cfg := nativeVideoConfig{
		profile:        profile,
		level:          levelIDC,
		bitDepth:       0, // ffprobe omits bits_per_raw_sample (0) for HEVC (8-bit and 10-bit); EffectiveVideoBitDepth reads pix_fmt.
		pixelFormat:    pixFmt,
		refFrames:      1,
		fieldOrder:     "progressive",
		interlaceKnown: true,
	}

	// Inspect NAL units inside hvcC for VUI color information, HDR SEI messages,
	// and Dolby Vision NALs so HDR/BT.2020/ambiguous streams fall back to ffprobe.
	numArrays := int(data[22])
	pos := 23
	sawConfirmedSDRSPS := false
	for a := 0; a < numArrays; a++ {
		if pos+3 > len(data) {
			return nativeVideoConfig{}, false
		}
		nalType := data[pos] & 0x3f
		numNalus := int(binary.BigEndian.Uint16(data[pos+1 : pos+3]))
		pos += 3
		for n := 0; n < numNalus; n++ {
			if pos+2 > len(data) {
				return nativeVideoConfig{}, false
			}
			nalLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if pos+nalLen > len(data) {
				return nativeVideoConfig{}, false
			}
			nal := data[pos : pos+nalLen]
			pos += nalLen
			switch nalType {
			case 62, 63:
				// Dolby Vision RPU (62) or Enhancement Layer (63) NAL -> ffprobe.
				return nativeVideoConfig{}, false
			case 39, 40:
				// Prefix/Suffix SEI inside hvcC: reject HDR10/HDR10+/DV SEI payloads.
				if len(nal) <= 2 || hevcSEIHasHDRPayload(nal[2:]) {
					return nativeVideoConfig{}, false
				}
			case 33:
				if len(nal) <= 2 {
					return nativeVideoConfig{}, false
				}
				v, ok := parseHEVCSPSColor(nal[2:])
				if !ok || v.isHDR || isBT2020OrHDRColor(v.colorPrimaries, v.colorTransfer, v.colorSpace) {
					return nativeVideoConfig{}, false
				}
				if v.bitDepth != 0 && v.bitDepth != bitDepthLuma {
					return nativeVideoConfig{}, false
				}
				if bitDepthLuma == 10 {
					if !isConfirmedHEVC10BitSDR(v) {
						return nativeVideoConfig{}, false
					}
					sawConfirmedSDRSPS = true
				}
				if v.colorRange != "" {
					cfg.colorRange = v.colorRange
				}
				if v.colorPrimaries != "" {
					cfg.colorPrimaries = v.colorPrimaries
				}
				if v.colorTransfer != "" {
					cfg.colorTransfer = v.colorTransfer
				}
				if v.colorSpace != "" {
					cfg.colorSpace = v.colorSpace
				}
			}
		}
	}
	if bitDepthLuma == 10 && !sawConfirmedSDRSPS {
		return nativeVideoConfig{}, false
	}
	return cfg, true
}

func isBT2020OrHDRColor(primaries, transfer, space string) bool {
	return primaries == "bt2020" ||
		space == "bt2020nc" || space == "bt2020c" ||
		transfer == "bt2020-10" || transfer == "bt2020-12"
}

func isConfirmedHEVC10BitSDR(v nativeVideoConfig) bool {
	if v.isHDR {
		return false
	}
	switch v.colorPrimaries {
	case "bt709", "bt470bg", "smpte170m":
	default:
		return false
	}
	switch v.colorTransfer {
	case "bt709", "smpte170m", "bt470m", "bt470bg":
	default:
		return false
	}
	if v.colorSpace == "" || v.colorSpace == "bt2020nc" || v.colorSpace == "bt2020c" {
		return false
	}
	return true
}

// hevcSEIHasHDRPayload returns true if an HEVC SEI NAL RBSP contains HDR10,
// HDR10+/Dolby Vision ITU-T T.35, or alternative transfer characteristics
// metadata (or is malformed).
func hevcSEIHasHDRPayload(raw []byte) bool {
	rbsp := removeEmulationPrevention(raw)
	pos := 0
	for pos < len(rbsp) {
		if rbsp[pos] == 0x80 && pos == len(rbsp)-1 {
			break
		}
		payloadType := 0
		for pos < len(rbsp) && rbsp[pos] == 0xff {
			payloadType += 255
			pos++
		}
		if pos >= len(rbsp) {
			return true
		}
		payloadType += int(rbsp[pos])
		pos++
		payloadSize := 0
		for pos < len(rbsp) && rbsp[pos] == 0xff {
			payloadSize += 255
			pos++
		}
		if pos >= len(rbsp) {
			return true
		}
		payloadSize += int(rbsp[pos])
		pos++
		// 4 = ITU-T T.35 (HDR10+ / DV), 137 = Mastering Display Colour Volume,
		// 144 = Content Light Level Info, 147 = Alternative Transfer Characteristics (HLG).
		if payloadType == 4 || payloadType == 137 || payloadType == 144 || payloadType == 147 {
			return true
		}
		if payloadSize < 0 || pos+payloadSize > len(rbsp) {
			return true
		}
		pos += payloadSize
	}
	return false
}

func parseHEVCSPSColor(raw []byte) (nativeVideoConfig, bool) {
	rbsp := removeEmulationPrevention(raw)
	br := bitReader{data: rbsp}
	if !br.skipBits(4) { // sps_video_parameter_set_id
		return nativeVideoConfig{}, false
	}
	maxSubLayersMinus1, ok := br.readBits(3)
	if !ok {
		return nativeVideoConfig{}, false
	}
	if !br.skipBits(1) { // sps_temporal_id_nesting_flag
		return nativeVideoConfig{}, false
	}
	// profile_tier_level(1, maxSubLayersMinus1)
	if !br.skipBits(8 + 32) { // general_profile_space..general_profile_compatibility_flag[31]
		return nativeVideoConfig{}, false
	}
	progressiveSource, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	interlacedSource, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if interlacedSource && !progressiveSource {
		return nativeVideoConfig{}, false
	}
	if !br.skipBits(46 + 8) { // remaining constraint/reserved bits + general_level_idc
		return nativeVideoConfig{}, false
	}
	var subLayerProfile, subLayerLevel [8]bool
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		subLayerProfile[i], ok = br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		subLayerLevel[i], ok = br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
	}
	if maxSubLayersMinus1 > 0 {
		for i := maxSubLayersMinus1; i < 8; i++ {
			if !br.skipBits(2) {
				return nativeVideoConfig{}, false
			}
		}
	}
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		if subLayerProfile[i] && !br.skipBits(88) {
			return nativeVideoConfig{}, false
		}
		if subLayerLevel[i] && !br.skipBits(8) {
			return nativeVideoConfig{}, false
		}
	}
	if _, ok := br.readUE(); !ok { // sps_seq_parameter_set_id
		return nativeVideoConfig{}, false
	}
	chromaFormat, ok := br.readUE()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if chromaFormat == 3 {
		if !br.skipBits(1) { // separate_colour_plane_flag
			return nativeVideoConfig{}, false
		}
	}
	if _, ok := br.readUE(); !ok { // pic_width_in_luma_samples
		return nativeVideoConfig{}, false
	}
	if _, ok := br.readUE(); !ok { // pic_height_in_luma_samples
		return nativeVideoConfig{}, false
	}
	conformanceWindow, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if conformanceWindow {
		for i := 0; i < 4; i++ {
			if _, ok := br.readUE(); !ok {
				return nativeVideoConfig{}, false
			}
		}
	}
	bitDepthLumaMinus8, ok := br.readUE()
	if !ok || bitDepthLumaMinus8 > 6 {
		return nativeVideoConfig{}, false
	}
	bitDepthChromaMinus8, ok := br.readUE()
	if !ok || bitDepthChromaMinus8 > 6 || bitDepthChromaMinus8 != bitDepthLumaMinus8 {
		return nativeVideoConfig{}, false
	}
	log2MaxPocMinus4, ok := br.readUE()
	if !ok || log2MaxPocMinus4 > 12 {
		return nativeVideoConfig{}, false
	}
	subLayerOrdering, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	start := maxSubLayersMinus1
	if subLayerOrdering {
		start = 0
	}
	for i := start; i <= maxSubLayersMinus1; i++ {
		for j := 0; j < 3; j++ {
			if _, ok := br.readUE(); !ok {
				return nativeVideoConfig{}, false
			}
		}
	}
	for i := 0; i < 6; i++ {
		if _, ok := br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
	}
	scalingListEnabled, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if scalingListEnabled {
		scalingListDataPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if scalingListDataPresent {
			// Rare custom scaling lists: fall back to ffprobe.
			return nativeVideoConfig{}, false
		}
	}
	if !br.skipBits(2) { // amp_enabled_flag, sample_adaptive_offset_enabled_flag
		return nativeVideoConfig{}, false
	}
	pcmEnabled, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if pcmEnabled {
		if !br.skipBits(8) {
			return nativeVideoConfig{}, false
		}
		if _, ok := br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
		if _, ok := br.readUE(); !ok {
			return nativeVideoConfig{}, false
		}
		if !br.skipBits(1) {
			return nativeVideoConfig{}, false
		}
	}
	numShortTermRPS, ok := br.readUE()
	if !ok || numShortTermRPS > 64 {
		return nativeVideoConfig{}, false
	}
	numDeltaPocs := make([]uint32, numShortTermRPS)
	for i := uint32(0); i < numShortTermRPS; i++ {
		interPredict := false
		if i != 0 {
			interPredict, ok = br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
		}
		if interPredict {
			if !br.skipBits(1) { // delta_rps_sign
				return nativeVideoConfig{}, false
			}
			if _, ok := br.readUE(); !ok { // abs_delta_rps_minus1
				return nativeVideoConfig{}, false
			}
			refCount := numDeltaPocs[i-1]
			var count uint32
			for j := uint32(0); j <= refCount; j++ {
				used, ok := br.readFlag()
				if !ok {
					return nativeVideoConfig{}, false
				}
				if !used {
					useDelta, ok := br.readFlag()
					if !ok {
						return nativeVideoConfig{}, false
					}
					if useDelta {
						count++
					}
				} else {
					count++
				}
			}
			numDeltaPocs[i] = count
		} else {
			numNeg, ok1 := br.readUE()
			numPos, ok2 := br.readUE()
			if !ok1 || !ok2 || numNeg > 32 || numPos > 32 {
				return nativeVideoConfig{}, false
			}
			for j := uint32(0); j < numNeg; j++ {
				if _, ok := br.readUE(); !ok {
					return nativeVideoConfig{}, false
				}
				if !br.skipBits(1) {
					return nativeVideoConfig{}, false
				}
			}
			for j := uint32(0); j < numPos; j++ {
				if _, ok := br.readUE(); !ok {
					return nativeVideoConfig{}, false
				}
				if !br.skipBits(1) {
					return nativeVideoConfig{}, false
				}
			}
			numDeltaPocs[i] = numNeg + numPos
		}
	}
	longTermRef, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if longTermRef {
		numLT, ok := br.readUE()
		if !ok || numLT > 32 {
			return nativeVideoConfig{}, false
		}
		for i := uint32(0); i < numLT; i++ {
			if !br.skipBits(int(log2MaxPocMinus4) + 4 + 1) {
				return nativeVideoConfig{}, false
			}
		}
	}
	if !br.skipBits(2) { // sps_temporal_mvp_enabled_flag, strong_intra_smoothing_enabled_flag
		return nativeVideoConfig{}, false
	}
	vuiPresent, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	out := nativeVideoConfig{
		bitDepth: int(bitDepthLumaMinus8) + 8,
	}
	if !vuiPresent {
		return out, true
	}
	arPresent, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if arPresent {
		arIDC, ok := br.readBits(8)
		if !ok {
			return nativeVideoConfig{}, false
		}
		if arIDC == 255 && !br.skipBits(32) {
			return nativeVideoConfig{}, false
		}
	}
	overscanPresent, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if overscanPresent && !br.skipBits(1) {
		return nativeVideoConfig{}, false
	}
	videoSignalPresent, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if videoSignalPresent {
		if !br.skipBits(3) { // video_format
			return nativeVideoConfig{}, false
		}
		fullRange, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if fullRange {
			out.colorRange = "pc"
		} else {
			out.colorRange = "tv"
		}
		colourDescPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if colourDescPresent {
			primaries, ok1 := br.readBits(8)
			transfer, ok2 := br.readBits(8)
			matrix, ok3 := br.readBits(8)
			if !ok1 || !ok2 || !ok3 {
				return nativeVideoConfig{}, false
			}
			if isHDRTransfer(transfer) {
				out.isHDR = true
				return out, true
			}
			out.colorPrimaries = isoColorPrimaries(primaries)
			out.colorTransfer = isoColorTransfer(transfer)
			out.colorSpace = isoColorSpace(matrix)
		}
	}
	return out, true
}

func yuvPixelFormat(chromaFormat uint32, bitDepth int, fullRange bool) string {
	switch chromaFormat {
	case 0:
		switch bitDepth {
		case 8:
			return "gray"
		case 10:
			return "gray10le"
		case 12:
			return "gray12le"
		}
	case 1:
		switch bitDepth {
		case 8:
			if fullRange {
				return "yuvj420p"
			}
			return "yuv420p"
		case 10:
			return "yuv420p10le"
		case 12:
			return "yuv420p12le"
		}
	case 2:
		switch bitDepth {
		case 8:
			return "yuv422p"
		case 10:
			return "yuv422p10le"
		case 12:
			return "yuv422p12le"
		}
	case 3:
		switch bitDepth {
		case 8:
			return "yuv444p"
		case 10:
			return "yuv444p10le"
		case 12:
			return "yuv444p12le"
		}
	}
	return ""
}

func isHDRTransfer(code uint32) bool {
	// 16 = SMPTE ST 2084 (PQ / HDR10), 17 = SMPTE ST 428, 18 = ARIB STD-B67 (HLG).
	return code == 16 || code == 17 || code == 18
}

func isoColorPrimaries(code uint32) string {
	switch code {
	case 1:
		return "bt709"
	case 4:
		return "bt470m"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 8:
		return "film"
	case 9:
		return "bt2020"
	case 11:
		return "smpte431"
	case 12:
		return "smpte432"
	default:
		return ""
	}
}

func isoColorTransfer(code uint32) string {
	switch code {
	case 1:
		return "bt709"
	case 4:
		return "bt470m"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 8:
		return "linear"
	case 13:
		return "iec61966-2-1"
	case 14:
		return "bt2020-10"
	case 15:
		return "bt2020-12"
	default:
		return ""
	}
}

func isoColorSpace(code uint32) string {
	switch code {
	case 0:
		return "gbr"
	case 1:
		return "bt709"
	case 4:
		return "fcc"
	case 5:
		return "bt470bg"
	case 6:
		return "smpte170m"
	case 7:
		return "smpte240m"
	case 9:
		return "bt2020nc"
	case 10:
		return "bt2020c"
	default:
		return ""
	}
}

var aacSampleRates = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

func parseAACAudioSpecificConfig(data []byte) (profile string, sampleRate int, channels int, ok bool) {
	if len(data) < 2 {
		return "", 0, 0, false
	}
	br := bitReader{data: data}
	aot, ok1 := br.readBits(5)
	if !ok1 {
		return "", 0, 0, false
	}
	if aot == 31 {
		ext, okExt := br.readBits(6)
		if !okExt {
			return "", 0, 0, false
		}
		aot = 32 + ext
	}
	srIdx, ok2 := br.readBits(4)
	if !ok2 {
		return "", 0, 0, false
	}
	if srIdx == 15 {
		sr, okSR := br.readBits(24)
		if !okSR {
			return "", 0, 0, false
		}
		sampleRate = int(sr)
	} else if int(srIdx) < len(aacSampleRates) {
		sampleRate = aacSampleRates[srIdx]
	} else {
		return "", 0, 0, false
	}
	chCfg, ok3 := br.readBits(4)
	if !ok3 {
		return "", 0, 0, false
	}
	switch chCfg {
	case 1, 2, 3, 4, 5, 6:
		channels = int(chCfg)
	case 7:
		channels = 8
	default:
		return "", 0, 0, false
	}
	switch aot {
	case 1:
		profile = "Main"
	case 2:
		profile = "LC"
	case 3:
		profile = "SSR"
	case 4:
		profile = "LTP"
	case 5:
		profile = "HE-AAC"
		// Extension sampling frequency follows for explicit SBR.
		extSRIdx, okExtSR := br.readBits(4)
		if okExtSR {
			if extSRIdx == 15 {
				if sr, okSR := br.readBits(24); okSR && sr > 0 {
					sampleRate = int(sr)
				}
			} else if int(extSRIdx) < len(aacSampleRates) {
				sampleRate = aacSampleRates[extSRIdx]
			}
		}
	case 29:
		profile = "HE-AACv2"
		channels = 2
	default:
		return "", 0, 0, false
	}
	return profile, sampleRate, channels, true
}

func defaultChannelLayout(channels int) string {
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "2.1"
	case 4:
		return "4.0"
	case 5:
		return "5.0"
	case 6:
		return "5.1"
	case 7:
		return "6.1"
	case 8:
		return "7.1"
	default:
		return ""
	}
}

func formatReducedRatio(num, den int64) string {
	if num <= 0 || den <= 0 {
		return "0/0"
	}
	g := gcdInt64(num, den)
	return fmt.Sprintf("%d/%d", num/g, den/g)
}

func gcdInt64(a, b int64) int64 {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	if a == 0 {
		return 1
	}
	return a
}

func ticksFromRatio(num, den int64) (int64, bool) {
	if num < 0 || den <= 0 {
		return 0, false
	}
	ticks, err := rationalTicks(new(big.Rat).SetFrac64(num, den))
	if err != nil || ticks < 0 {
		return 0, false
	}
	return ticks, true
}

func nativeFormatBitrate(size, durationTicks int64) int64 {
	if size <= 0 || durationTicks <= 0 {
		return 0
	}
	// Exact integer equivalent of (size * 8) / (durationTicks / TicksPerSecond).
	bits := new(big.Int).Mul(big.NewInt(size), big.NewInt(8*TicksPerSecond))
	return new(big.Int).Quo(bits, big.NewInt(durationTicks)).Int64()
}

func normalizeLanguageTag(lang string) string {
	lang = strings.TrimSpace(strings.TrimRight(lang, "\x00"))
	if lang == "" {
		return ""
	}
	return strings.ToLower(lang)
}

func fourCCToHexLE(tag string) string {
	if len(tag) != 4 {
		return "0x0000"
	}
	v := uint32(tag[0]) | uint32(tag[1])<<8 | uint32(tag[2])<<16 | uint32(tag[3])<<24
	return fmt.Sprintf("0x%08x", v)
}
