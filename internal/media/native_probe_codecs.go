package media

import (
	"bytes"
	"encoding/binary"
)

// parseAV1C parses an ISO/IEC 14496-12 / Matroska AV1CodecConfigurationRecord (av1C).
// 10/12-bit AV1 and HDR/BT.2020 streams return ok=false so ffprobe inspects them
// authoritatively.
func parseAV1C(data []byte) (nativeVideoConfig, bool) {
	if len(data) < 4 {
		return nativeVideoConfig{}, false
	}
	// marker (1 bit = 1), version (7 bits = 1) => 0x81.
	if data[0] != 0x81 {
		return nativeVideoConfig{}, false
	}
	seqProfile := (data[1] >> 5) & 0x07
	seqLevelIdx0 := int(data[1] & 0x1f)
	highBitdepth := (data[2] & 0x40) != 0
	monochrome := (data[2] & 0x10) != 0
	subX := (data[2] >> 3) & 0x01
	subY := (data[2] >> 2) & 0x01

	if highBitdepth {
		// 10-bit/12-bit AV1 can carry HDR10/PQ/HLG metadata; let ffprobe inspect it.
		return nativeVideoConfig{}, false
	}

	var profile string
	switch seqProfile {
	case 0:
		profile = "Main"
	case 1:
		profile = "High"
	case 2:
		profile = "Professional"
	default:
		return nativeVideoConfig{}, false
	}

	var chromaFormat uint32
	switch {
	case monochrome:
		chromaFormat = 0
	case subX == 1 && subY == 1:
		chromaFormat = 1
	case subX == 1 && subY == 0:
		chromaFormat = 2
	case subX == 0 && subY == 0:
		chromaFormat = 3
	default:
		return nativeVideoConfig{}, false
	}
	pixFmt := yuvPixelFormat(chromaFormat, 8, false)
	if pixFmt == "" {
		return nativeVideoConfig{}, false
	}

	cfg := nativeVideoConfig{
		profile:        profile,
		level:          seqLevelIdx0,
		bitDepth:       0, // ffprobe omits bits_per_raw_sample (0) for 8-bit AV1.
		pixelFormat:    pixFmt,
		refFrames:      1,
		fieldOrder:     "progressive",
		interlaceKnown: true,
	}

	// If configOBUs includes a Sequence Header OBU, inspect its color_config so
	// HDR/BT.2020 streams fall back to ffprobe and SDR color tags match ffprobe.
	if len(data) > 4 {
		if seqColor, ok := parseAV1ConfigOBUsColor(data[4:], seqProfile); ok {
			if seqColor.isHDR || seqColor.colorPrimaries == "bt2020" ||
				seqColor.colorSpace == "bt2020nc" || seqColor.colorSpace == "bt2020c" {
				return nativeVideoConfig{}, false
			}
			if seqColor.colorRange != "" {
				cfg.colorRange = seqColor.colorRange
			}
			if seqColor.colorPrimaries != "" {
				cfg.colorPrimaries = seqColor.colorPrimaries
			}
			if seqColor.colorTransfer != "" {
				cfg.colorTransfer = seqColor.colorTransfer
			}
			if seqColor.colorSpace != "" {
				cfg.colorSpace = seqColor.colorSpace
			}
		}
	}
	return cfg, true
}

func parseAV1ConfigOBUsColor(obus []byte, expectedProfile byte) (nativeVideoConfig, bool) {
	pos := 0
	for pos < len(obus) {
		hdr := obus[pos]
		pos++
		if (hdr & 0x80) != 0 { // forbidden bit must be 0
			return nativeVideoConfig{}, false
		}
		obuType := (hdr >> 3) & 0x0f
		hasExt := (hdr & 0x04) != 0
		hasSize := (hdr & 0x02) != 0
		if hasExt {
			if pos >= len(obus) {
				return nativeVideoConfig{}, false
			}
			pos++
		}
		var payload []byte
		if hasSize {
			var sz uint64
			var shift uint
			for {
				if pos >= len(obus) || shift > 56 {
					return nativeVideoConfig{}, false
				}
				b := obus[pos]
				pos++
				sz |= uint64(b&0x7f) << shift
				if (b & 0x80) == 0 {
					break
				}
				shift += 7
			}
			if sz > uint64(len(obus)-pos) {
				return nativeVideoConfig{}, false
			}
			payload = obus[pos : pos+int(sz)]
			pos += int(sz)
		} else {
			payload = obus[pos:]
			pos = len(obus)
		}
		if obuType == 1 { // OBU_SEQUENCE_HEADER
			return parseAV1SequenceHeaderColor(payload, expectedProfile)
		}
	}
	return nativeVideoConfig{}, false
}

func parseAV1SequenceHeaderColor(data []byte, _ byte) (nativeVideoConfig, bool) {
	br := bitReader{data: data}
	seqProfile, ok := br.readBits(3)
	if !ok {
		return nativeVideoConfig{}, false
	}
	if !br.skipBits(1) { // still_picture
		return nativeVideoConfig{}, false
	}
	reducedStill, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if reducedStill {
		if !br.skipBits(5) { // seq_level_idx[0]
			return nativeVideoConfig{}, false
		}
	} else {
		timingPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		var decModelPresent bool
		if timingPresent {
			if !br.skipBits(64) { // num_units_in_display_tick + time_scale
				return nativeVideoConfig{}, false
			}
			equalPicInt, ok := br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
			if equalPicInt {
				if !skipAV1UVLC(&br) {
					return nativeVideoConfig{}, false
				}
			}
			decModelPresent, ok = br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
			if decModelPresent {
				if !br.skipBits(5 + 32 + 5 + 5) {
					return nativeVideoConfig{}, false
				}
			}
		}
		initDispPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		opCntMinus1, ok := br.readBits(5)
		if !ok {
			return nativeVideoConfig{}, false
		}
		for i := uint32(0); i <= opCntMinus1; i++ {
			if !br.skipBits(12) { // operating_point_idc
				return nativeVideoConfig{}, false
			}
			lvl, ok := br.readBits(5)
			if !ok {
				return nativeVideoConfig{}, false
			}
			if lvl > 7 && !br.skipBits(1) { // seq_tier
				return nativeVideoConfig{}, false
			}
			if decModelPresent {
				present, ok := br.readFlag()
				if !ok {
					return nativeVideoConfig{}, false
				}
				if present {
					// Rare decoder model info: bail out cleanly.
					return nativeVideoConfig{}, false
				}
			}
			if initDispPresent {
				present, ok := br.readFlag()
				if !ok {
					return nativeVideoConfig{}, false
				}
				if present && !br.skipBits(4) {
					return nativeVideoConfig{}, false
				}
			}
		}
	}
	frameWidthBitsMinus1, ok := br.readBits(4)
	if !ok {
		return nativeVideoConfig{}, false
	}
	frameHeightBitsMinus1, ok := br.readBits(4)
	if !ok {
		return nativeVideoConfig{}, false
	}
	if !br.skipBits(int(frameWidthBitsMinus1+1) + int(frameHeightBitsMinus1+1)) {
		return nativeVideoConfig{}, false
	}
	if !reducedStill {
		frameIDPresent, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if frameIDPresent && !br.skipBits(7) {
			return nativeVideoConfig{}, false
		}
	}
	if !br.skipBits(3) { // use_128x128_superblock, enable_filter_intra, enable_intra_edge_filter
		return nativeVideoConfig{}, false
	}
	if !reducedStill {
		if !br.skipBits(4) { // interintra, masked_compound, warped_motion, dual_filter
			return nativeVideoConfig{}, false
		}
		enableOrderHint, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if enableOrderHint && !br.skipBits(2) { // jnt_comp, ref_frame_mvs
			return nativeVideoConfig{}, false
		}
		chooseScreen, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		var forceScreen uint32 = 2
		if !chooseScreen {
			forceScreen, ok = br.readBits(1)
			if !ok {
				return nativeVideoConfig{}, false
			}
		}
		if forceScreen > 0 {
			chooseIntMV, ok := br.readFlag()
			if !ok {
				return nativeVideoConfig{}, false
			}
			if !chooseIntMV && !br.skipBits(1) {
				return nativeVideoConfig{}, false
			}
		}
		if enableOrderHint && !br.skipBits(3) { // order_hint_bits_minus_1
			return nativeVideoConfig{}, false
		}
	}
	if !br.skipBits(3) { // enable_superres, enable_cdef, enable_restoration
		return nativeVideoConfig{}, false
	}
	// color_config()
	highBitdepth, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	if highBitdepth {
		return nativeVideoConfig{isHDR: true}, true
	}
	monoChrome := false
	if seqProfile != 1 {
		monoChrome, ok = br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
	}
	colorDescPresent, ok := br.readFlag()
	if !ok {
		return nativeVideoConfig{}, false
	}
	var prim, trc, mat uint32 = 2, 2, 2
	if colorDescPresent {
		var ok1, ok2, ok3 bool
		prim, ok1 = br.readBits(8)
		trc, ok2 = br.readBits(8)
		mat, ok3 = br.readBits(8)
		if !ok1 || !ok2 || !ok3 {
			return nativeVideoConfig{}, false
		}
	}
	var out nativeVideoConfig
	if isHDRTransfer(trc) {
		out.isHDR = true
		return out, true
	}
	if monoChrome {
		fullRange, ok := br.readFlag()
		if !ok {
			return nativeVideoConfig{}, false
		}
		if fullRange {
			out.colorRange = "pc"
		} else {
			out.colorRange = "tv"
		}
		out.colorPrimaries = isoColorPrimaries(prim)
		out.colorTransfer = isoColorTransfer(trc)
		out.colorSpace = isoColorSpace(mat)
		return out, true
	}
	if prim == 1 && trc == 13 && mat == 0 { // sRGB
		out.colorRange = "pc"
		out.colorPrimaries = "bt709"
		out.colorTransfer = "iec61966-2-1"
		out.colorSpace = "gbr"
		return out, true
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
	out.colorPrimaries = isoColorPrimaries(prim)
	out.colorTransfer = isoColorTransfer(trc)
	out.colorSpace = isoColorSpace(mat)
	return out, true
}

func skipAV1UVLC(br *bitReader) bool {
	leadingZeros := 0
	for {
		bit, ok := br.readBits(1)
		if !ok {
			return false
		}
		if bit == 1 {
			break
		}
		leadingZeros++
		if leadingZeros > 31 {
			return false
		}
	}
	return br.skipBits(leadingZeros)
}

// parseVPCC parses an ISO BMFF VPCodecConfigurationBox (vpcC) version 1 payload
// (including the 4-byte FullBox header). Rejects >8-bit and HDR/BT.2020 streams.
func parseVPCC(payload []byte) (nativeVideoConfig, bool) {
	if len(payload) < 12 || payload[0] != 1 {
		return nativeVideoConfig{}, false
	}
	profileIdx := payload[4]
	bitDepth := int(payload[6] >> 4)
	chromaSub := (payload[6] >> 1) & 0x07
	fullRange := (payload[6] & 0x01) != 0
	prim := uint32(payload[7])
	trc := uint32(payload[8])
	mat := uint32(payload[9])

	if bitDepth != 8 || isHDRTransfer(trc) {
		return nativeVideoConfig{}, false
	}
	primName := isoColorPrimaries(prim)
	spaceName := isoColorSpace(mat)
	if primName == "bt2020" || spaceName == "bt2020nc" || spaceName == "bt2020c" {
		return nativeVideoConfig{}, false
	}
	var profile string
	switch profileIdx {
	case 0:
		profile = "Profile 0"
	case 1:
		profile = "Profile 1"
	default:
		return nativeVideoConfig{}, false
	}
	var pixFmt string
	switch chromaSub {
	case 0, 1: // 4:2:0
		pixFmt = "yuv420p"
	case 2: // 4:2:2
		pixFmt = "yuv422p"
	case 3: // 4:4:4
		pixFmt = "yuv444p"
	default:
		return nativeVideoConfig{}, false
	}
	colorRange := "tv"
	if fullRange {
		colorRange = "pc"
	}
	return nativeVideoConfig{
		profile:        profile,
		level:          -99,
		bitDepth:       0,
		pixelFormat:    pixFmt,
		refFrames:      1,
		fieldOrder:     "progressive",
		interlaceKnown: true,
		colorRange:     colorRange,
		colorPrimaries: primName,
		colorTransfer:  isoColorTransfer(trc),
		colorSpace:     spaceName,
	}, true
}

var ac3SampleRates = [...]int{48000, 44100, 32000}

var ac3BitratesKbps = [...]int64{
	32, 40, 48, 56, 64, 80, 96, 112, 128, 160,
	192, 224, 256, 320, 384, 448, 512, 576, 640,
}

func ac3ChannelLayout(acmod uint32, lfeon bool) (channels int, layout string, ok bool) {
	switch acmod {
	case 0: // 1+1 dual mono
		if lfeon {
			return 3, "2.1", true
		}
		return 2, "stereo", true
	case 1: // 1/0 C
		if lfeon {
			return 0, "", false
		}
		return 1, "mono", true
	case 2: // 2/0 L,R
		if lfeon {
			return 3, "2.1", true
		}
		return 2, "stereo", true
	case 3: // 3/0 L,C,R
		if lfeon {
			return 4, "3.1", true
		}
		return 3, "3.0", true
	case 4: // 2/1 L,R,S
		if lfeon {
			return 4, "3.1(back)", true
		}
		return 3, "3.0(back)", true
	case 5: // 3/1 L,C,R,S
		if lfeon {
			return 5, "4.1", true
		}
		return 4, "4.0", true
	case 6: // 2/2 L,R,Ls,Rs
		if lfeon {
			return 5, "4.1(side)", true
		}
		return 4, "quad(side)", true
	case 7: // 3/2 L,C,R,Ls,Rs
		if lfeon {
			return 6, "5.1(side)", true
		}
		return 5, "5.0(side)", true
	default:
		return 0, "", false
	}
}

// parseAC3DAC3 parses an ETSI TS 102 366 MP4 AC3SpecificBox (dac3, 3 bytes).
func parseAC3DAC3(data []byte) (sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(data) < 3 {
		return 0, 0, "", 0, false
	}
	br := bitReader{data: data[:3]}
	fscod, ok1 := br.readBits(2)
	_, ok2 := br.readBits(5) // bsid
	_, ok3 := br.readBits(3) // bsmod
	acmod, ok4 := br.readBits(3)
	lfeon, ok5 := br.readFlag()
	rateCode, ok6 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return 0, 0, "", 0, false
	}
	if int(fscod) >= len(ac3SampleRates) || int(rateCode) >= len(ac3BitratesKbps) {
		return 0, 0, "", 0, false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", 0, false
	}
	return ac3SampleRates[fscod], ch, lay, ac3BitratesKbps[rateCode] * 1000, true
}

// parseAC3FrameHeader parses an AC-3 syncframe header (syncword 0x0B77, bsid <= 10).
func parseAC3FrameHeader(frame []byte) (sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(frame) < 8 || frame[0] != 0x0b || frame[1] != 0x77 {
		return 0, 0, "", 0, false
	}
	fscod := (frame[4] >> 6) & 0x03
	frmsizecod := frame[4] & 0x3f
	bsid := (frame[5] >> 3) & 0x1f
	if bsid > 10 || int(fscod) >= len(ac3SampleRates) || int(frmsizecod>>1) >= len(ac3BitratesKbps) {
		return 0, 0, "", 0, false
	}
	br := bitReader{data: frame[6:]}
	acmod, ok := br.readBits(3)
	if !ok {
		return 0, 0, "", 0, false
	}
	if (acmod&0x01) != 0 && acmod != 1 {
		if !br.skipBits(2) { // cmixlev
			return 0, 0, "", 0, false
		}
	}
	if (acmod & 0x04) != 0 {
		if !br.skipBits(2) { // surmixlev
			return 0, 0, "", 0, false
		}
	}
	if acmod == 2 {
		if !br.skipBits(2) { // dsurmod
			return 0, 0, "", 0, false
		}
	}
	lfeon, ok := br.readFlag()
	if !ok {
		return 0, 0, "", 0, false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", 0, false
	}
	return ac3SampleRates[fscod], ch, lay, ac3BitratesKbps[frmsizecod>>1] * 1000, true
}

// parseEAC3DEC3 parses an ETSI TS 102 366 MP4 EC3SpecificBox (dec3).
// Multi-substream / dependent substream (7.1, Atmos JOC) falls back to ffprobe.
func parseEAC3DEC3(data []byte) (sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(data) < 5 {
		return 0, 0, "", 0, false
	}
	br := bitReader{data: data}
	dataRate, ok1 := br.readBits(13)
	numIndSub, ok2 := br.readBits(3)
	if !ok1 || !ok2 || numIndSub != 0 {
		return 0, 0, "", 0, false
	}
	fscod, ok3 := br.readBits(2)
	_, ok4 := br.readBits(5) // bsid
	_, ok5 := br.readBits(1) // reserved
	_, ok6 := br.readBits(1) // asvc
	_, ok7 := br.readBits(3) // bsmod
	acmod, ok8 := br.readBits(3)
	lfeon, ok9 := br.readFlag()
	_, ok10 := br.readBits(3) // reserved
	numDepSub, ok11 := br.readBits(4)
	if !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 || !ok11 {
		return 0, 0, "", 0, false
	}
	if numDepSub != 0 || int(fscod) >= len(ac3SampleRates) {
		// Dependent substreams (e.g. 7.1 / Atmos) fall back to ffprobe.
		return 0, 0, "", 0, false
	}
	// Check if optional flag_ec3_extension_type_a (Atmos JOC) byte is present.
	if len(data) > 5 {
		return 0, 0, "", 0, false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", 0, false
	}
	return ac3SampleRates[fscod], ch, lay, int64(dataRate) * 1000, true
}

// parseEAC3FrameHeader parses a single independent E-AC-3 syncframe header
// (syncword 0x0B77, bsid 11..16). Multi-substream / Atmos frames fall back to ffprobe.
func parseEAC3FrameHeader(frame []byte) (sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(frame) < 8 || frame[0] != 0x0b || frame[1] != 0x77 {
		return 0, 0, "", 0, false
	}
	br := bitReader{data: frame[2:]}
	strmtyp, ok1 := br.readBits(2)
	_, ok2 := br.readBits(3) // substreamid
	frmsiz, ok3 := br.readBits(11)
	fscod, ok4 := br.readBits(2)
	fscod2OrBlk, ok5 := br.readBits(2)
	acmod, ok6 := br.readBits(3)
	lfeon, ok7 := br.readFlag()
	bsid, ok8 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return 0, 0, "", 0, false
	}
	if strmtyp != 0 || bsid < 11 || bsid > 16 {
		return 0, 0, "", 0, false
	}
	frameBytes := int(frmsiz+1) * 2
	// If another substream follows in this block (e.g. dependent 7.1/Atmos), fall back.
	if len(frame) > frameBytes+2 && frame[frameBytes] == 0x0b && frame[frameBytes+1] == 0x77 {
		return 0, 0, "", 0, false
	}
	var sr int
	var numBlocks int
	if fscod == 3 {
		switch fscod2OrBlk {
		case 0:
			sr = 24000
		case 1:
			sr = 22050
		case 2:
			sr = 16000
		default:
			return 0, 0, "", 0, false
		}
		numBlocks = 6
	} else {
		sr = ac3SampleRates[fscod]
		switch fscod2OrBlk {
		case 0:
			numBlocks = 1
		case 1:
			numBlocks = 2
		case 2:
			numBlocks = 3
		case 3:
			numBlocks = 6
		}
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok || numBlocks == 0 {
		return 0, 0, "", 0, false
	}
	samplesPerFrame := int64(numBlocks) * 256
	brBps := (int64(frameBytes) * 8 * int64(sr)) / samplesPerFrame
	return sr, ch, lay, brBps, true
}

var dtsSampleRates = [...]int{
	0, 8000, 16000, 32000, 0, 0, 11025, 22050,
	44100, 0, 0, 12000, 24000, 48000, 0, 0,
}

var dtsBitratesBps = [...]int64{
	32000, 56000, 64000, 96000, 112000, 128000, 192000, 224000,
	256000, 320000, 384000, 448000, 512000, 576000, 640000, 768000,
	960000, 1024000, 1152000, 1280000, 1344000, 1408000, 1411200, 1472000,
	1536000, 1920000, 2048000, 3072000, 3840000,
}

// parseDTSFrameHeader parses a standard big-endian Core DTS frame (0x7FFE8001).
// DTS-ES, DTS 96/24, DTS-HD HRA/MA, and DTS:X frames return ok=false for ffprobe.
func parseDTSFrameHeader(frame []byte) (profile string, sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(frame) < 16 {
		return "", 0, 0, "", 0, false
	}
	if frame[0] != 0x7f || frame[1] != 0xfe || frame[2] != 0x80 || frame[3] != 0x01 {
		return "", 0, 0, "", 0, false
	}
	br := bitReader{data: frame[4:]}
	_, ok1 := br.readBits(1)  // FTYPE
	_, ok2 := br.readBits(5)  // SHORT
	_, ok3 := br.readBits(1)  // CPF
	_, ok4 := br.readBits(7)  // NBLKS
	fsize, ok5 := br.readBits(14)
	amode, ok6 := br.readBits(6)
	sfreq, ok7 := br.readBits(4)
	rate, ok8 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return "", 0, 0, "", 0, false
	}
	if !br.skipBits(1 + 1 + 1 + 1 + 1) { // FIXEDBIT, DYNF, TIMEF, AUXF, HDCD
		return "", 0, 0, "", 0, false
	}
	_, ok9 := br.readBits(3) // EXT_AUDIO_ID
	extAudio, ok10 := br.readFlag()
	_, ok11 := br.readBits(1) // ASPF
	lff, ok12 := br.readBits(2)
	if !ok9 || !ok10 || !ok11 || !ok12 {
		return "", 0, 0, "", 0, false
	}
	if extAudio || lff == 3 {
		// DTS-ES / DTS 96/24 / XCh extensions -> ffprobe.
		return "", 0, 0, "", 0, false
	}
	coreSize := int(fsize) + 1
	// Reject EXSS extension substream (DTS-HD MA/HRA/DTS:X syncword 0x64582025).
	if len(frame) >= coreSize+4 &&
		frame[coreSize] == 0x64 && frame[coreSize+1] == 0x58 &&
		frame[coreSize+2] == 0x20 && frame[coreSize+3] == 0x25 {
		return "", 0, 0, "", 0, false
	}
	if int(sfreq) >= len(dtsSampleRates) || dtsSampleRates[sfreq] == 0 || int(rate) >= len(dtsBitratesBps) {
		return "", 0, 0, "", 0, false
	}
	lfe := lff == 1 || lff == 2
	switch amode {
	case 0:
		if lfe {
			return "", 0, 0, "", 0, false
		}
		channels, layout = 1, "mono"
	case 1, 2, 3, 4:
		if lfe {
			channels, layout = 3, "2.1"
		} else {
			channels, layout = 2, "stereo"
		}
	case 5:
		if lfe {
			channels, layout = 4, "3.1"
		} else {
			channels, layout = 3, "3.0"
		}
	case 6:
		if lfe {
			channels, layout = 4, "3.1(back)"
		} else {
			channels, layout = 3, "3.0(back)"
		}
	case 7:
		if lfe {
			channels, layout = 5, "4.1"
		} else {
			channels, layout = 4, "4.0"
		}
	case 8:
		if lfe {
			channels, layout = 5, "4.1(side)"
		} else {
			channels, layout = 4, "quad(side)"
		}
	case 9:
		if lfe {
			channels, layout = 6, "5.1(side)"
		} else {
			channels, layout = 5, "5.0(side)"
		}
	default:
		return "", 0, 0, "", 0, false
	}
	return "DTS", dtsSampleRates[sfreq], channels, layout, dtsBitratesBps[rate], true
}

// parseFLACStreamInfo extracts sample rate, channels, bit depth, and layout from
// either a Matroska CodecPrivate ("fLaC" + metadata block) or MP4 dfLa box
// (4-byte FullBox header + metadata block).
func parseFLACStreamInfo(data []byte, isMP4Box bool) (sampleRate, channels, bitDepth int, layout string, ok bool) {
	pos := 0
	if isMP4Box {
		if len(data) < 4+4+34 {
			return 0, 0, 0, "", false
		}
		pos = 4 // skip FullBox version + flags
	} else {
		if len(data) < 4+4+34 || string(data[0:4]) != "fLaC" {
			return 0, 0, 0, "", false
		}
		pos = 4
	}
	blockType := data[pos] & 0x7f
	blockLen := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
	if blockType != 0 || blockLen < 34 || pos+4+34 > len(data) {
		return 0, 0, 0, "", false
	}
	si := data[pos+4 : pos+4+34]
	// Bytes 10..13: sample_rate (20 bits), channels-1 (3 bits), bps-1 (5 bits).
	val := binary.BigEndian.Uint32(si[10:14])
	sampleRate = int(val >> 12)
	channels = int((val>>9)&0x07) + 1
	bitDepth = int((val>>4)&0x1f) + 1
	if sampleRate <= 0 || channels <= 0 || bitDepth <= 0 {
		return 0, 0, 0, "", false
	}
	layout = flacChannelLayout(channels)
	if layout == "" {
		return 0, 0, 0, "", false
	}
	return sampleRate, channels, bitDepth, layout, true
}

func flacChannelLayout(channels int) string {
	// FLAC 5.1 uses "5.1(side)" in FFmpeg; keep standard layouts exact.
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 6:
		return "5.1(side)"
	case 8:
		return "7.1"
	default:
		return ""
	}
}

func oggVorbisChannelLayout(channels int) string {
	// Matches FFmpeg ff_vorbis_channel_layouts (used by Vorbis and Opus family 1).
	switch channels {
	case 1:
		return "mono"
	case 2:
		return "stereo"
	case 3:
		return "3.0"
	case 4:
		return "quad"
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

func isSupportedAudioOnlyContainerCodec(codec string) bool {
	switch codec {
	case "aac", "opus", "vorbis", "flac", "alac", "mp3":
		return true
	default:
		return false
	}
}

// parseALACConfig parses an Apple Lossless ALACSpecificConfig from either an
// MP4 alac child box (4-byte FullBox header + 24-byte config) or Matroska
// A_ALAC CodecPrivate (36-byte alac atom or raw 24-byte config).
func parseALACConfig(data []byte, mp4FullBox bool) (sampleRate, channels, bitDepth int, layout string, ok bool) {
	var cfg []byte
	if mp4FullBox {
		if len(data) < 28 || data[0] != 0 {
			return 0, 0, 0, "", false
		}
		cfg = data[4:28]
	} else {
		switch {
		case len(data) == 36 && string(data[4:8]) == "alac" && data[8] == 0:
			cfg = data[12:36]
		case len(data) == 24:
			cfg = data
		default:
			return 0, 0, 0, "", false
		}
	}
	// ALACSpecificConfig (24 bytes):
	// [0:4] frameLength, [4] compatibleVersion, [5] bitDepth, [6..8] pb/mb/kb,
	// [9] numChannels, [10:12] maxRun, [12:16] maxFrameBytes, [16:20] avgBitRate,
	// [20:24] sampleRate.
	if cfg[4] != 0 {
		return 0, 0, 0, "", false
	}
	bitDepth = int(cfg[5])
	switch bitDepth {
	case 16, 20, 24, 32:
	default:
		return 0, 0, 0, "", false
	}
	channels = int(cfg[9])
	sampleRate = int(binary.BigEndian.Uint32(cfg[20:24]))
	if sampleRate <= 0 || sampleRate > 768000 {
		return 0, 0, 0, "", false
	}
	switch channels {
	case 1:
		layout = "mono"
	case 2:
		layout = "stereo"
	case 3:
		layout = "3.0"
	case 4:
		layout = "4.0"
	case 5:
		layout = "5.0"
	case 6:
		layout = "5.1"
	default:
		return 0, 0, 0, "", false
	}
	return sampleRate, channels, bitDepth, layout, true
}

// parseOpusHeadHeader parses an RFC 7845 OpusHead identification packet.
// Non-standard channel mappings (family > 1, e.g. Ambisonics) return ok=false.
func parseOpusHeadHeader(pkt []byte) (channels int, preSkip uint64, layout string, ok bool) {
	if len(pkt) < 19 || !bytes.Equal(pkt[:8], []byte("OpusHead")) || pkt[8] != 1 {
		return 0, 0, "", false
	}
	channels = int(pkt[9])
	preSkip = uint64(binary.LittleEndian.Uint16(pkt[10:12]))
	switch pkt[18] {
	case 0:
		if channels < 1 || channels > 2 || len(pkt) != 19 {
			return 0, 0, "", false
		}
	case 1:
		// Standard Vorbis channel order mappings from libopus (RFC 7845).
		layouts := [...][]byte{
			{1, 0, 0}, {1, 1, 0, 1}, {2, 1, 0, 2, 1}, {2, 2, 0, 1, 2, 3},
			{3, 2, 0, 4, 1, 2, 3}, {4, 2, 0, 4, 1, 2, 3, 5},
			{4, 3, 0, 4, 1, 2, 3, 5, 6}, {5, 3, 0, 6, 1, 2, 3, 4, 5, 7},
		}
		if channels < 1 || channels > len(layouts) || len(pkt) != 21+channels ||
			!bytes.Equal(pkt[19:21+channels], layouts[channels-1]) {
			return 0, 0, "", false
		}
	default:
		return 0, 0, "", false
	}
	layout = oggVorbisChannelLayout(channels)
	if layout == "" {
		return 0, 0, "", false
	}
	return channels, preSkip, layout, true
}

// parseVorbisIdentHeader parses a Vorbis I 30-byte identification header packet.
func parseVorbisIdentHeader(pkt []byte) (sampleRate, channels int, layout string, nominalBitrate int64, ok bool) {
	if len(pkt) != 30 || pkt[0] != 1 || !bytes.Equal(pkt[1:7], []byte("vorbis")) {
		return 0, 0, "", 0, false
	}
	if binary.LittleEndian.Uint32(pkt[7:11]) != 0 || pkt[29] != 1 {
		return 0, 0, "", 0, false
	}
	channels = int(pkt[11])
	sampleRate = int(binary.LittleEndian.Uint32(pkt[12:16]))
	if sampleRate <= 0 || sampleRate > 768000 {
		return 0, 0, "", 0, false
	}
	small, large := pkt[28]&0x0f, pkt[28]>>4
	if small < 6 || large > 13 || small > large {
		return 0, 0, "", 0, false
	}
	layout = oggVorbisChannelLayout(channels)
	if layout == "" {
		return 0, 0, "", 0, false
	}
	nom := int32(binary.LittleEndian.Uint32(pkt[20:24]))
	if nom > 0 {
		nominalBitrate = int64(nom)
	}
	return sampleRate, channels, layout, nominalBitrate, true
}

// parseMKVVorbisCodecPrivate parses Matroska Xiph-laced A_VORBIS CodecPrivate
// (3 packets: identification, comment, setup).
func parseMKVVorbisCodecPrivate(data []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(data) < 3+30 || data[0] != 2 {
		return 0, 0, "", false
	}
	pos := 1
	readXiphSize := func() (int, bool) {
		size := 0
		for {
			if pos >= len(data) {
				return 0, false
			}
			b := int(data[pos])
			pos++
			size += b
			if size > len(data) {
				return 0, false
			}
			if b < 255 {
				return size, true
			}
		}
	}
	size0, ok0 := readXiphSize()
	size1, ok1 := readXiphSize()
	if !ok0 || !ok1 || size0 != 30 || size1 < 7 || pos+size0+size1 >= len(data) {
		return 0, 0, "", false
	}
	pkt0 := data[pos : pos+size0]
	pkt1 := data[pos+size0 : pos+size0+size1]
	pkt2 := data[pos+size0+size1:]
	if len(pkt2) < 8 || pkt1[0] != 3 || !bytes.Equal(pkt1[1:7], []byte("vorbis")) ||
		pkt2[0] != 5 || !bytes.Equal(pkt2[1:7], []byte("vorbis")) {
		return 0, 0, "", false
	}
	sr, ch, lay, _, ok := parseVorbisIdentHeader(pkt0)
	if !ok {
		return 0, 0, "", false
	}
	// Reject Vorbis comments carrying embedded cover art or channel-mask overrides.
	if len(pkt1) > 7 {
		commentBody := pkt1[7:]
		if len(commentBody) > 0 && commentBody[len(commentBody)-1] == 1 {
			commentBody = commentBody[:len(commentBody)-1]
		}
		if _, _, _, ok := parseVorbisComments(commentBody, false); !ok {
			return 0, 0, "", false
		}
	}
	return sr, ch, lay, true
}

var mpeg1L3BitratesKbps = [...]int64{
	0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0,
}

var mpeg2L3BitratesKbps = [...]int64{
	0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0,
}

var mpeg1SampleRates = [...]int{44100, 48000, 32000}
var mpeg2SampleRates = [...]int{22050, 24000, 16000}

// parseMP3FrameHeader parses a CBR MPEG-1/2 Layer III frame header.
// VBR Xing/Info/VBRI frames return ok=false so ffprobe computes exact bitrate.
func parseMP3FrameHeader(frame []byte) (sampleRate, channels int, layout string, bitrate int64, ok bool) {
	if len(frame) < 4 || frame[0] != 0xff || (frame[1]&0xe0) != 0xe0 {
		return 0, 0, "", 0, false
	}
	if bytes.Contains(frame[:min(len(frame), 64)], []byte("Xing")) ||
		bytes.Contains(frame[:min(len(frame), 64)], []byte("Info")) ||
		bytes.Contains(frame[:min(len(frame), 64)], []byte("VBRI")) {
		return 0, 0, "", 0, false
	}
	version := (frame[1] >> 3) & 0x03 // 3 = MPEG-1, 2 = MPEG-2
	layer := (frame[1] >> 1) & 0x03   // 1 = Layer III
	if layer != 1 {
		return 0, 0, "", 0, false
	}
	brIdx := (frame[2] >> 4) & 0x0f
	srIdx := (frame[2] >> 2) & 0x03
	chMode := (frame[3] >> 6) & 0x03
	if srIdx >= 3 {
		return 0, 0, "", 0, false
	}
	switch version {
	case 3: // MPEG-1
		if mpeg1L3BitratesKbps[brIdx] == 0 {
			return 0, 0, "", 0, false
		}
		bitrate = mpeg1L3BitratesKbps[brIdx] * 1000
		sampleRate = mpeg1SampleRates[srIdx]
	case 2: // MPEG-2
		if mpeg2L3BitratesKbps[brIdx] == 0 {
			return 0, 0, "", 0, false
		}
		bitrate = mpeg2L3BitratesKbps[brIdx] * 1000
		sampleRate = mpeg2SampleRates[srIdx]
	default:
		return 0, 0, "", 0, false
	}
	if chMode == 3 {
		return sampleRate, 1, "mono", bitrate, true
	}
	return sampleRate, 2, "stereo", bitrate, true
}
