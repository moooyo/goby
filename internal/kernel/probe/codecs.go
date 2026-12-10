package probe

import (
	"bytes"
	"encoding/binary"
)

type parsedVideoConfig struct {
	profile        string
	bitDepth       int
	chroma         string
	width          int
	height         int
	colorPrimaries string
	colorTransfer  string
	colorSpace     string
	interlaced     bool
}

// parseDolbyVisionConfig extracts dv_profile from an ISO BMFF / Matroska
// DOVIDecoderConfigurationRecord (dvcC / dvvC / dvwC) payload.
func parseDolbyVisionConfig(data []byte) (int, bool) {
	if len(data) < 4 {
		return 0, false
	}
	profile := int((data[2] >> 1) & 0x7f)
	if profile <= 0 {
		return 0, false
	}
	return profile, true
}

// parseAVCC parses an ISO/IEC 14496-15 AVCDecoderConfigurationRecord (avcC) and
// its first SPS NAL unit.
func parseAVCC(data []byte) (parsedVideoConfig, bool) {
	if len(data) < 7 || data[0] != 1 {
		return parsedVideoConfig{}, false
	}
	numSPS := int(data[5] & 0x1f)
	if numSPS == 0 {
		return parsedVideoConfig{}, false
	}
	pos := 6
	if pos+2 > len(data) {
		return parsedVideoConfig{}, false
	}
	spsLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
	pos += 2
	if spsLen < 4 || pos+spsLen > len(data) {
		return parsedVideoConfig{}, false
	}
	spsNAL := data[pos : pos+spsLen]
	if spsNAL[0]&0x1f != 7 {
		return parsedVideoConfig{}, false
	}
	return parseH264SPS(spsNAL[1:])
}

func parseH264SPS(raw []byte) (parsedVideoConfig, bool) {
	rbsp := removeEmulationPrevention(raw)
	if len(rbsp) < 3 {
		return parsedVideoConfig{}, false
	}
	br := bitReader{data: rbsp}
	profileIDC, ok := br.readBits(8)
	if !ok {
		return parsedVideoConfig{}, false
	}
	constraints, ok := br.readBits(8)
	if !ok {
		return parsedVideoConfig{}, false
	}
	if _, ok := br.readBits(8); !ok { // level_idc
		return parsedVideoConfig{}, false
	}
	if _, ok := br.readUE(); !ok { // seq_parameter_set_id
		return parsedVideoConfig{}, false
	}

	chromaFormatIDC := uint32(1)
	separateColourPlane := false
	bitDepthLuma := 8
	if profileIDC == 100 || profileIDC == 110 || profileIDC == 122 || profileIDC == 244 ||
		profileIDC == 44 || profileIDC == 83 || profileIDC == 86 || profileIDC == 118 ||
		profileIDC == 128 || profileIDC == 138 || profileIDC == 139 || profileIDC == 134 || profileIDC == 135 {
		chromaFormatIDC, ok = br.readUE()
		if !ok || chromaFormatIDC > 3 {
			return parsedVideoConfig{}, false
		}
		if chromaFormatIDC == 3 {
			separateColourPlane, ok = br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
		}
		bdLumaMinus8, ok := br.readUE()
		if !ok || bdLumaMinus8 > 6 {
			return parsedVideoConfig{}, false
		}
		bitDepthLuma = int(bdLumaMinus8) + 8
		if _, ok := br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if _, ok := br.readFlag(); !ok {
			return parsedVideoConfig{}, false
		}
		seqScalingMatrix, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if seqScalingMatrix {
			count := 8
			if chromaFormatIDC == 3 {
				count = 12
			}
			for i := 0; i < count; i++ {
				present, ok := br.readFlag()
				if !ok {
					return parsedVideoConfig{}, false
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
								return parsedVideoConfig{}, false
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

	if _, ok := br.readUE(); !ok {
		return parsedVideoConfig{}, false
	}
	pocType, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	switch pocType {
	case 0:
		if _, ok := br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
	case 1:
		if !br.skipBits(1) {
			return parsedVideoConfig{}, false
		}
		if _, ok := br.readSE(); !ok {
			return parsedVideoConfig{}, false
		}
		if _, ok := br.readSE(); !ok {
			return parsedVideoConfig{}, false
		}
		numRef, ok := br.readUE()
		if !ok || numRef > 256 {
			return parsedVideoConfig{}, false
		}
		for i := uint32(0); i < numRef; i++ {
			if _, ok := br.readSE(); !ok {
				return parsedVideoConfig{}, false
			}
		}
	case 2:
	default:
		return parsedVideoConfig{}, false
	}

	if _, ok := br.readUE(); !ok {
		return parsedVideoConfig{}, false
	}
	if _, ok := br.readFlag(); !ok {
		return parsedVideoConfig{}, false
	}
	picWidthInMbsMinus1, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	picHeightInMapUnitsMinus1, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	frameMbsOnly, ok := br.readFlag()
	if !ok || !frameMbsOnly {
		return parsedVideoConfig{}, false
	}
	if _, ok := br.readFlag(); !ok {
		return parsedVideoConfig{}, false
	}
	var cropLeft, cropRight, cropTop, cropBottom uint32
	frameCropping, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if frameCropping {
		if cropLeft, ok = br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if cropRight, ok = br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if cropTop, ok = br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if cropBottom, ok = br.readUE(); !ok {
			return parsedVideoConfig{}, false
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
	cropUnitX, cropUnitY := subWidthC, subHeightC
	if chromaFormatIDC == 0 || separateColourPlane {
		cropUnitX, cropUnitY = 1, 1
	}
	width := int((picWidthInMbsMinus1+1)*16 - (cropLeft+cropRight)*cropUnitX)
	height := int((picHeightInMapUnitsMinus1+1)*16 - (cropTop+cropBottom)*cropUnitY)
	if width <= 0 || height <= 0 {
		return parsedVideoConfig{}, false
	}

	cfg := parsedVideoConfig{
		profile:  h264ProfileName(profileIDC, constraints),
		bitDepth: bitDepthLuma,
		chroma:   chromaName(chromaFormatIDC),
		width:    width,
		height:   height,
	}
	if cfg.profile == "" || cfg.chroma == "" {
		return parsedVideoConfig{}, false
	}

	vuiPresent, ok := br.readFlag()
	if ok && vuiPresent {
		arPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if arPresent {
			arIDC, ok := br.readBits(8)
			if !ok {
				return parsedVideoConfig{}, false
			}
			if arIDC == 255 && !br.skipBits(32) {
				return parsedVideoConfig{}, false
			}
		}
		overscanPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if overscanPresent && !br.skipBits(1) {
			return parsedVideoConfig{}, false
		}
		videoSignalPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if videoSignalPresent {
			if !br.skipBits(4) { // video_format(3) + full_range(1)
				return parsedVideoConfig{}, false
			}
			colourDescPresent, ok := br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
			if colourDescPresent {
				primaries, ok1 := br.readBits(8)
				transfer, ok2 := br.readBits(8)
				matrix, ok3 := br.readBits(8)
				if !ok1 || !ok2 || !ok3 {
					return parsedVideoConfig{}, false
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

// parseHVCC parses an ISO/IEC 14496-15 HEVCDecoderConfigurationRecord (hvcC),
// supporting 8/10/12-bit, 4:2:0/4:2:2/4:4:4/4:0:0, SDR, HDR10 (PQ), HLG, BT.2020,
// and Dolby Vision streams natively without ffprobe fallback.
func parseHVCC(data []byte) (parsedVideoConfig, bool) {
	if len(data) < 23 || data[0] != 1 {
		return parsedVideoConfig{}, false
	}
	profileIDC := data[1] & 0x1f
	chromaFormat := uint32(data[16] & 0x03)
	bitDepthLuma := int(data[17]&0x07) + 8
	bitDepthChroma := int(data[18]&0x07) + 8
	if bitDepthChroma != bitDepthLuma {
		return parsedVideoConfig{}, false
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
		return parsedVideoConfig{}, false
	}
	switch bitDepthLuma {
	case 8, 10, 12:
	default:
		return parsedVideoConfig{}, false
	}
	chroma := chromaName(chromaFormat)
	if chroma == "" {
		return parsedVideoConfig{}, false
	}
	cfg := parsedVideoConfig{
		profile:  profile,
		bitDepth: bitDepthLuma,
		chroma:   chroma,
	}

	numArrays := int(data[22])
	pos := 23
	for a := 0; a < numArrays; a++ {
		if pos+3 > len(data) {
			return parsedVideoConfig{}, false
		}
		nalType := data[pos] & 0x3f
		numNalus := int(binary.BigEndian.Uint16(data[pos+1 : pos+3]))
		pos += 3
		for n := 0; n < numNalus; n++ {
			if pos+2 > len(data) {
				return parsedVideoConfig{}, false
			}
			nalLen := int(binary.BigEndian.Uint16(data[pos : pos+2]))
			pos += 2
			if pos+nalLen > len(data) {
				return parsedVideoConfig{}, false
			}
			nal := data[pos : pos+nalLen]
			pos += nalLen
			if nalType == 33 && len(nal) > 2 {
				if v, ok := parseHEVCSPSColor(nal[2:]); ok {
					if v.bitDepth != 0 && v.bitDepth != bitDepthLuma {
						return parsedVideoConfig{}, false
					}
					if v.width > 0 && v.height > 0 {
						cfg.width = v.width
						cfg.height = v.height
					}
					if v.interlaced {
						cfg.interlaced = true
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
	}
	return cfg, true
}

func skipHEVCScalingListData(br *bitReader) bool {
	for sizeID := 0; sizeID < 4; sizeID++ {
		step := 1
		if sizeID == 3 {
			step = 3
		}
		for matrixID := 0; matrixID < 6; matrixID += step {
			predModeFlag, ok := br.readFlag()
			if !ok {
				return false
			}
			if !predModeFlag {
				if _, ok := br.readUE(); !ok {
					return false
				}
			} else {
				coefNum := min(64, 1<<(4+(sizeID<<1)))
				if sizeID > 1 {
					if _, ok := br.readSE(); !ok {
						return false
					}
				}
				for i := 0; i < coefNum; i++ {
					if _, ok := br.readSE(); !ok {
						return false
					}
				}
			}
		}
	}
	return true
}

func parseHEVCSPSColor(raw []byte) (parsedVideoConfig, bool) {
	rbsp := removeEmulationPrevention(raw)
	br := bitReader{data: rbsp}
	if !br.skipBits(4) {
		return parsedVideoConfig{}, false
	}
	maxSubLayersMinus1, ok := br.readBits(3)
	if !ok {
		return parsedVideoConfig{}, false
	}
	if !br.skipBits(1) {
		return parsedVideoConfig{}, false
	}
	if !br.skipBits(8 + 32) {
		return parsedVideoConfig{}, false
	}
	progressiveSource, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	interlacedSource, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	interlaced := interlacedSource && !progressiveSource
	if !br.skipBits(46 + 8) {
		return parsedVideoConfig{}, false
	}
	var subLayerProfile, subLayerLevel [8]bool
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		subLayerProfile[i], ok = br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		subLayerLevel[i], ok = br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
	}
	if maxSubLayersMinus1 > 0 {
		for i := maxSubLayersMinus1; i < 8; i++ {
			if !br.skipBits(2) {
				return parsedVideoConfig{}, false
			}
		}
	}
	for i := uint32(0); i < maxSubLayersMinus1; i++ {
		if subLayerProfile[i] && !br.skipBits(88) {
			return parsedVideoConfig{}, false
		}
		if subLayerLevel[i] && !br.skipBits(8) {
			return parsedVideoConfig{}, false
		}
	}
	if _, ok := br.readUE(); !ok {
		return parsedVideoConfig{}, false
	}
	chromaFormat, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	separateColourPlane := false
	if chromaFormat == 3 {
		separateColourPlane, ok = br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
	}
	picW, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	picH, ok := br.readUE()
	if !ok {
		return parsedVideoConfig{}, false
	}
	var cropL, cropR, cropT, cropB uint32
	conformanceWindow, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if conformanceWindow {
		var ok1, ok2, ok3, ok4 bool
		cropL, ok1 = br.readUE()
		cropR, ok2 = br.readUE()
		cropT, ok3 = br.readUE()
		cropB, ok4 = br.readUE()
		if !ok1 || !ok2 || !ok3 || !ok4 {
			return parsedVideoConfig{}, false
		}
	}
	subW, subH := uint32(1), uint32(1)
	if !separateColourPlane {
		switch chromaFormat {
		case 1:
			subW, subH = 2, 2
		case 2:
			subW, subH = 2, 1
		}
	}
	width := int(picW - (cropL+cropR)*subW)
	height := int(picH - (cropT+cropB)*subH)
	if width < 0 || height < 0 {
		width, height = 0, 0
	}

	bitDepthLumaMinus8, ok := br.readUE()
	if !ok || bitDepthLumaMinus8 > 6 {
		return parsedVideoConfig{}, false
	}
	bitDepthChromaMinus8, ok := br.readUE()
	if !ok || bitDepthChromaMinus8 > 6 || bitDepthChromaMinus8 != bitDepthLumaMinus8 {
		return parsedVideoConfig{}, false
	}
	log2MaxPocMinus4, ok := br.readUE()
	if !ok || log2MaxPocMinus4 > 12 {
		return parsedVideoConfig{}, false
	}
	subLayerOrdering, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	start := maxSubLayersMinus1
	if subLayerOrdering {
		start = 0
	}
	for i := start; i <= maxSubLayersMinus1; i++ {
		for j := 0; j < 3; j++ {
			if _, ok := br.readUE(); !ok {
				return parsedVideoConfig{}, false
			}
		}
	}
	for i := 0; i < 6; i++ {
		if _, ok := br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
	}
	scalingListEnabled, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if scalingListEnabled {
		scalingListDataPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if scalingListDataPresent && !skipHEVCScalingListData(&br) {
			return parsedVideoConfig{}, false
		}
	}
	if !br.skipBits(2) {
		return parsedVideoConfig{}, false
	}
	pcmEnabled, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if pcmEnabled {
		if !br.skipBits(8) {
			return parsedVideoConfig{}, false
		}
		if _, ok := br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if _, ok := br.readUE(); !ok {
			return parsedVideoConfig{}, false
		}
		if !br.skipBits(1) {
			return parsedVideoConfig{}, false
		}
	}
	numShortTermRPS, ok := br.readUE()
	if !ok || numShortTermRPS > 64 {
		return parsedVideoConfig{}, false
	}
	numDeltaPocs := make([]uint32, numShortTermRPS)
	for i := uint32(0); i < numShortTermRPS; i++ {
		interPredict := false
		if i != 0 {
			interPredict, ok = br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
		}
		if interPredict {
			if !br.skipBits(1) {
				return parsedVideoConfig{}, false
			}
			if _, ok := br.readUE(); !ok {
				return parsedVideoConfig{}, false
			}
			refCount := numDeltaPocs[i-1]
			var count uint32
			for j := uint32(0); j <= refCount; j++ {
				used, ok := br.readFlag()
				if !ok {
					return parsedVideoConfig{}, false
				}
				if !used {
					useDelta, ok := br.readFlag()
					if !ok {
						return parsedVideoConfig{}, false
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
				return parsedVideoConfig{}, false
			}
			for j := uint32(0); j < numNeg; j++ {
				if _, ok := br.readUE(); !ok || !br.skipBits(1) {
					return parsedVideoConfig{}, false
				}
			}
			for j := uint32(0); j < numPos; j++ {
				if _, ok := br.readUE(); !ok || !br.skipBits(1) {
					return parsedVideoConfig{}, false
				}
			}
			numDeltaPocs[i] = numNeg + numPos
		}
	}
	longTermRef, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if longTermRef {
		numLT, ok := br.readUE()
		if !ok || numLT > 32 {
			return parsedVideoConfig{}, false
		}
		for i := uint32(0); i < numLT; i++ {
			if !br.skipBits(int(log2MaxPocMinus4) + 4 + 1) {
				return parsedVideoConfig{}, false
			}
		}
	}
	if !br.skipBits(2) {
		return parsedVideoConfig{}, false
	}
	vuiPresent, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	out := parsedVideoConfig{
		bitDepth:   int(bitDepthLumaMinus8) + 8,
		width:      width,
		height:     height,
		interlaced: interlaced,
	}
	if !vuiPresent {
		return out, true
	}
	arPresent, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if arPresent {
		arIDC, ok := br.readBits(8)
		if !ok {
			return parsedVideoConfig{}, false
		}
		if arIDC == 255 && !br.skipBits(32) {
			return parsedVideoConfig{}, false
		}
	}
	overscanPresent, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if overscanPresent && !br.skipBits(1) {
		return parsedVideoConfig{}, false
	}
	videoSignalPresent, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if videoSignalPresent {
		if !br.skipBits(4) {
			return parsedVideoConfig{}, false
		}
		colourDescPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if colourDescPresent {
			primaries, ok1 := br.readBits(8)
			transfer, ok2 := br.readBits(8)
			matrix, ok3 := br.readBits(8)
			if !ok1 || !ok2 || !ok3 {
				return parsedVideoConfig{}, false
			}
			out.colorPrimaries = isoColorPrimaries(primaries)
			out.colorTransfer = isoColorTransfer(transfer)
			out.colorSpace = isoColorSpace(matrix)
		}
	}
	return out, true
}

func parseAV1C(data []byte) (parsedVideoConfig, bool) {
	if len(data) < 4 || data[0] != 0x81 {
		return parsedVideoConfig{}, false
	}
	seqProfile := (data[1] >> 5) & 0x07
	highBitdepth := (data[2] & 0x40) != 0
	twelveBit := (data[2] & 0x20) != 0
	monochrome := (data[2] & 0x10) != 0
	subX := (data[2] >> 3) & 0x01
	subY := (data[2] >> 2) & 0x01

	var profile string
	switch seqProfile {
	case 0:
		profile = "Main"
	case 1:
		profile = "High"
	case 2:
		profile = "Professional"
	default:
		return parsedVideoConfig{}, false
	}

	bitDepth := 8
	if highBitdepth {
		if seqProfile == 2 && twelveBit {
			bitDepth = 12
		} else {
			bitDepth = 10
		}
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
		return parsedVideoConfig{}, false
	}

	cfg := parsedVideoConfig{
		profile:  profile,
		bitDepth: bitDepth,
		chroma:   chromaName(chromaFormat),
	}

	if len(data) > 4 {
		if seqColor, ok := parseAV1ConfigOBUsColor(data[4:]); ok {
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

func parseAV1ConfigOBUsColor(obus []byte) (parsedVideoConfig, bool) {
	pos := 0
	for pos < len(obus) {
		hdr := obus[pos]
		pos++
		if (hdr & 0x80) != 0 {
			return parsedVideoConfig{}, false
		}
		obuType := (hdr >> 3) & 0x0f
		hasExt := (hdr & 0x04) != 0
		hasSize := (hdr & 0x02) != 0
		if hasExt {
			if pos >= len(obus) {
				return parsedVideoConfig{}, false
			}
			pos++
		}
		var payload []byte
		if hasSize {
			var sz uint64
			var shift uint
			for {
				if pos >= len(obus) || shift > 56 {
					return parsedVideoConfig{}, false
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
				return parsedVideoConfig{}, false
			}
			payload = obus[pos : pos+int(sz)]
			pos += int(sz)
		} else {
			payload = obus[pos:]
			pos = len(obus)
		}
		if obuType == 1 {
			return parseAV1SequenceHeaderColor(payload)
		}
	}
	return parsedVideoConfig{}, false
}

func parseAV1SequenceHeaderColor(data []byte) (parsedVideoConfig, bool) {
	br := bitReader{data: data}
	seqProfile, ok := br.readBits(3)
	if !ok || !br.skipBits(1) {
		return parsedVideoConfig{}, false
	}
	reducedStill, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	if reducedStill {
		if !br.skipBits(5) {
			return parsedVideoConfig{}, false
		}
	} else {
		timingPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		var decModelPresent bool
		if timingPresent {
			if !br.skipBits(64) {
				return parsedVideoConfig{}, false
			}
			equalPicInt, ok := br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
			if equalPicInt && !skipAV1UVLC(&br) {
				return parsedVideoConfig{}, false
			}
			decModelPresent, ok = br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
			if decModelPresent && !br.skipBits(5+32+5+5) {
				return parsedVideoConfig{}, false
			}
		}
		initDispPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		opCntMinus1, ok := br.readBits(5)
		if !ok {
			return parsedVideoConfig{}, false
		}
		for i := uint32(0); i <= opCntMinus1; i++ {
			if !br.skipBits(12) {
				return parsedVideoConfig{}, false
			}
			lvl, ok := br.readBits(5)
			if !ok {
				return parsedVideoConfig{}, false
			}
			if lvl > 7 && !br.skipBits(1) {
				return parsedVideoConfig{}, false
			}
			if decModelPresent {
				present, ok := br.readFlag()
				if !ok || present {
					return parsedVideoConfig{}, false
				}
			}
			if initDispPresent {
				present, ok := br.readFlag()
				if !ok {
					return parsedVideoConfig{}, false
				}
				if present && !br.skipBits(4) {
					return parsedVideoConfig{}, false
				}
			}
		}
	}
	frameWidthBitsMinus1, ok := br.readBits(4)
	if !ok {
		return parsedVideoConfig{}, false
	}
	frameHeightBitsMinus1, ok := br.readBits(4)
	if !ok {
		return parsedVideoConfig{}, false
	}
	if !br.skipBits(int(frameWidthBitsMinus1+1) + int(frameHeightBitsMinus1+1)) {
		return parsedVideoConfig{}, false
	}
	if !reducedStill {
		frameIDPresent, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if frameIDPresent && !br.skipBits(7) {
			return parsedVideoConfig{}, false
		}
	}
	if !br.skipBits(3) {
		return parsedVideoConfig{}, false
	}
	if !reducedStill {
		if !br.skipBits(4) {
			return parsedVideoConfig{}, false
		}
		enableOrderHint, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if enableOrderHint && !br.skipBits(2) {
			return parsedVideoConfig{}, false
		}
		chooseScreen, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		var forceScreen uint32 = 2
		if !chooseScreen {
			forceScreen, ok = br.readBits(1)
			if !ok {
				return parsedVideoConfig{}, false
			}
		}
		if forceScreen > 0 {
			chooseIntMV, ok := br.readFlag()
			if !ok {
				return parsedVideoConfig{}, false
			}
			if !chooseIntMV && !br.skipBits(1) {
				return parsedVideoConfig{}, false
			}
		}
		if enableOrderHint && !br.skipBits(3) {
			return parsedVideoConfig{}, false
		}
	}
	if !br.skipBits(3) {
		return parsedVideoConfig{}, false
	}
	highBitdepth, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	bitDepth := 8
	if seqProfile == 2 && highBitdepth {
		twelveBit, ok := br.readFlag()
		if !ok {
			return parsedVideoConfig{}, false
		}
		if twelveBit {
			bitDepth = 12
		} else {
			bitDepth = 10
		}
	} else if highBitdepth {
		bitDepth = 10
	}
	if seqProfile != 1 {
		if _, ok := br.readFlag(); !ok { // mono_chrome
			return parsedVideoConfig{}, false
		}
	}
	colorDescPresent, ok := br.readFlag()
	if !ok {
		return parsedVideoConfig{}, false
	}
	var prim, trc, mat uint32 = 2, 2, 2
	if colorDescPresent {
		var ok1, ok2, ok3 bool
		prim, ok1 = br.readBits(8)
		trc, ok2 = br.readBits(8)
		mat, ok3 = br.readBits(8)
		if !ok1 || !ok2 || !ok3 {
			return parsedVideoConfig{}, false
		}
	}
	return parsedVideoConfig{
		bitDepth:       bitDepth,
		colorPrimaries: isoColorPrimaries(prim),
		colorTransfer:  isoColorTransfer(trc),
		colorSpace:     isoColorSpace(mat),
	}, true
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

func parseVPCC(payload []byte) (parsedVideoConfig, bool) {
	if len(payload) < 12 || payload[0] != 1 {
		return parsedVideoConfig{}, false
	}
	profileIdx := payload[4]
	bitDepth := int(payload[6] >> 4)
	chromaSub := (payload[6] >> 1) & 0x07
	prim := uint32(payload[7])
	trc := uint32(payload[8])
	mat := uint32(payload[9])

	switch bitDepth {
	case 8, 10, 12:
	default:
		return parsedVideoConfig{}, false
	}
	var profile string
	switch profileIdx {
	case 0:
		profile = "Profile 0"
	case 1:
		profile = "Profile 1"
	case 2:
		profile = "Profile 2"
	case 3:
		profile = "Profile 3"
	default:
		return parsedVideoConfig{}, false
	}
	var chroma string
	switch chromaSub {
	case 0, 1:
		chroma = "4:2:0"
	case 2:
		chroma = "4:2:2"
	case 3:
		chroma = "4:4:4"
	default:
		return parsedVideoConfig{}, false
	}
	return parsedVideoConfig{
		profile:        profile,
		bitDepth:       bitDepth,
		chroma:         chroma,
		colorPrimaries: isoColorPrimaries(prim),
		colorTransfer:  isoColorTransfer(trc),
		colorSpace:     isoColorSpace(mat),
	}, true
}

// parseMKVVP9CodecPrivate parses Matroska/WebM VP9 CodecPrivate feature TLVs
// (ID 1=Profile, 2=Level, 3=BitDepth, 4=ChromaSubsampling) with container
// Colour.BitsPerChannel fallback when CodecPrivate is omitted.
func parseMKVVP9CodecPrivate(data []byte, fallbackBitDepth int) (parsedVideoConfig, bool) {
	profileIdx := -1
	bitDepth := fallbackBitDepth
	chroma := "4:2:0"

	pos := 0
	for pos < len(data) {
		if pos+2 > len(data) {
			return parsedVideoConfig{}, false
		}
		featID := data[pos]
		featLen := int(data[pos+1])
		pos += 2
		if pos+featLen > len(data) {
			return parsedVideoConfig{}, false
		}
		if featLen == 1 {
			v := data[pos]
			switch featID {
			case 1: // Profile
				if v > 3 {
					return parsedVideoConfig{}, false
				}
				profileIdx = int(v)
			case 3: // BitDepth
				switch v {
				case 8, 10, 12:
					bitDepth = int(v)
				default:
					return parsedVideoConfig{}, false
				}
			case 4: // ChromaSubsampling
				switch v {
				case 0, 1:
					chroma = "4:2:0"
				case 2:
					chroma = "4:2:2"
				case 3:
					chroma = "4:4:4"
				default:
					return parsedVideoConfig{}, false
				}
			}
		}
		pos += featLen
	}

	if bitDepth == 0 {
		switch profileIdx {
		case 2, 3:
			bitDepth = 10
		default:
			bitDepth = 8
		}
	}
	if profileIdx < 0 {
		if bitDepth >= 10 {
			if chroma == "4:2:0" {
				profileIdx = 2
			} else {
				profileIdx = 3
			}
		} else {
			if chroma == "4:2:0" {
				profileIdx = 0
			} else {
				profileIdx = 1
			}
		}
	}
	var profile string
	switch profileIdx {
	case 0:
		profile = "Profile 0"
	case 1:
		profile = "Profile 1"
	case 2:
		profile = "Profile 2"
	case 3:
		profile = "Profile 3"
	default:
		return parsedVideoConfig{}, false
	}
	return parsedVideoConfig{
		profile:  profile,
		bitDepth: bitDepth,
		chroma:   chroma,
	}, true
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

var ac3SampleRates = [...]int{48000, 44100, 32000}

var ac3BitratesKbps = [...]int64{
	32, 40, 48, 56, 64, 80, 96, 112, 128, 160,
	192, 224, 256, 320, 384, 448, 512, 576, 640,
}

func ac3ChannelLayout(acmod uint32, lfeon bool) (channels int, layout string, ok bool) {
	switch acmod {
	case 0:
		if lfeon {
			return 3, "2.1", true
		}
		return 2, "stereo", true
	case 1:
		if lfeon {
			return 0, "", false
		}
		return 1, "mono", true
	case 2:
		if lfeon {
			return 3, "2.1", true
		}
		return 2, "stereo", true
	case 3:
		if lfeon {
			return 4, "3.1", true
		}
		return 3, "3.0", true
	case 4:
		if lfeon {
			return 4, "3.1(back)", true
		}
		return 3, "3.0(back)", true
	case 5:
		if lfeon {
			return 5, "4.1", true
		}
		return 4, "4.0", true
	case 6:
		if lfeon {
			return 5, "4.1(side)", true
		}
		return 4, "quad(side)", true
	case 7:
		if lfeon {
			return 6, "5.1(side)", true
		}
		return 5, "5.0(side)", true
	default:
		return 0, "", false
	}
}

func parseAC3DAC3(data []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(data) < 3 {
		return 0, 0, "", false
	}
	br := bitReader{data: data[:3]}
	fscod, ok1 := br.readBits(2)
	_, ok2 := br.readBits(5)
	_, ok3 := br.readBits(3)
	acmod, ok4 := br.readBits(3)
	lfeon, ok5 := br.readFlag()
	rateCode, ok6 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 {
		return 0, 0, "", false
	}
	if int(fscod) >= len(ac3SampleRates) || int(rateCode) >= len(ac3BitratesKbps) {
		return 0, 0, "", false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", false
	}
	return ac3SampleRates[fscod], ch, lay, true
}

func parseAC3FrameHeader(frame []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(frame) < 8 || frame[0] != 0x0b || frame[1] != 0x77 {
		return 0, 0, "", false
	}
	fscod := (frame[4] >> 6) & 0x03
	frmsizecod := frame[4] & 0x3f
	bsid := (frame[5] >> 3) & 0x1f
	if bsid > 10 || int(fscod) >= len(ac3SampleRates) || int(frmsizecod>>1) >= len(ac3BitratesKbps) {
		return 0, 0, "", false
	}
	br := bitReader{data: frame[6:]}
	acmod, ok := br.readBits(3)
	if !ok {
		return 0, 0, "", false
	}
	if (acmod&0x01) != 0 && acmod != 1 && !br.skipBits(2) {
		return 0, 0, "", false
	}
	if (acmod&0x04) != 0 && !br.skipBits(2) {
		return 0, 0, "", false
	}
	if acmod == 2 && !br.skipBits(2) {
		return 0, 0, "", false
	}
	lfeon, ok := br.readFlag()
	if !ok {
		return 0, 0, "", false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", false
	}
	return ac3SampleRates[fscod], ch, lay, true
}

func parseEAC3DEC3(data []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(data) < 5 || len(data) > 5 {
		return 0, 0, "", false
	}
	br := bitReader{data: data}
	_, ok1 := br.readBits(13)
	numIndSub, ok2 := br.readBits(3)
	if !ok1 || !ok2 || numIndSub != 0 {
		return 0, 0, "", false
	}
	fscod, ok3 := br.readBits(2)
	_, ok4 := br.readBits(5)
	_, ok5 := br.readBits(1)
	_, ok6 := br.readBits(1)
	_, ok7 := br.readBits(3)
	acmod, ok8 := br.readBits(3)
	lfeon, ok9 := br.readFlag()
	_, ok10 := br.readBits(3)
	numDepSub, ok11 := br.readBits(4)
	if !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 || !ok10 || !ok11 {
		return 0, 0, "", false
	}
	if numDepSub != 0 || int(fscod) >= len(ac3SampleRates) {
		return 0, 0, "", false
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", false
	}
	return ac3SampleRates[fscod], ch, lay, true
}

func parseEAC3FrameHeader(frame []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(frame) < 8 || frame[0] != 0x0b || frame[1] != 0x77 {
		return 0, 0, "", false
	}
	br := bitReader{data: frame[2:]}
	strmtyp, ok1 := br.readBits(2)
	_, ok2 := br.readBits(3)
	frmsiz, ok3 := br.readBits(11)
	fscod, ok4 := br.readBits(2)
	fscod2OrBlk, ok5 := br.readBits(2)
	acmod, ok6 := br.readBits(3)
	lfeon, ok7 := br.readFlag()
	bsid, ok8 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return 0, 0, "", false
	}
	if strmtyp != 0 || bsid < 11 || bsid > 16 {
		return 0, 0, "", false
	}
	frameBytes := int(frmsiz+1) * 2
	if len(frame) > frameBytes+2 && frame[frameBytes] == 0x0b && frame[frameBytes+1] == 0x77 {
		return 0, 0, "", false
	}
	var sr int
	if fscod == 3 {
		switch fscod2OrBlk {
		case 0:
			sr = 24000
		case 1:
			sr = 22050
		case 2:
			sr = 16000
		default:
			return 0, 0, "", false
		}
	} else {
		sr = ac3SampleRates[fscod]
	}
	ch, lay, ok := ac3ChannelLayout(acmod, lfeon)
	if !ok {
		return 0, 0, "", false
	}
	return sr, ch, lay, true
}

var dtsSampleRates = [...]int{
	0, 8000, 16000, 32000, 0, 0, 11025, 22050,
	44100, 0, 0, 12000, 24000, 48000, 0, 0,
}

func parseDTSFrameHeader(frame []byte) (profile string, sampleRate, channels int, layout string, ok bool) {
	if len(frame) < 16 || frame[0] != 0x7f || frame[1] != 0xfe || frame[2] != 0x80 || frame[3] != 0x01 {
		return "", 0, 0, "", false
	}
	br := bitReader{data: frame[4:]}
	_, ok1 := br.readBits(1)
	_, ok2 := br.readBits(5)
	_, ok3 := br.readBits(1)
	_, ok4 := br.readBits(7)
	fsize, ok5 := br.readBits(14)
	amode, ok6 := br.readBits(6)
	sfreq, ok7 := br.readBits(4)
	_, ok8 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return "", 0, 0, "", false
	}
	if !br.skipBits(5) {
		return "", 0, 0, "", false
	}
	_, ok9 := br.readBits(3)
	extAudio, ok10 := br.readFlag()
	_, ok11 := br.readBits(1)
	lff, ok12 := br.readBits(2)
	if !ok9 || !ok10 || !ok11 || !ok12 || extAudio || lff == 3 {
		return "", 0, 0, "", false
	}
	coreSize := int(fsize) + 1
	if len(frame) >= coreSize+4 &&
		frame[coreSize] == 0x64 && frame[coreSize+1] == 0x58 &&
		frame[coreSize+2] == 0x20 && frame[coreSize+3] == 0x25 {
		return "", 0, 0, "", false
	}
	if int(sfreq) >= len(dtsSampleRates) || dtsSampleRates[sfreq] == 0 {
		return "", 0, 0, "", false
	}
	lfe := lff == 1 || lff == 2
	switch amode {
	case 0:
		if lfe {
			return "", 0, 0, "", false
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
		return "", 0, 0, "", false
	}
	return "DTS", dtsSampleRates[sfreq], channels, layout, true
}

func parseFLACStreamInfo(data []byte, isMP4Box bool) (sampleRate, channels, bitDepth int, layout string, ok bool) {
	pos := 0
	if isMP4Box {
		if len(data) < 4+4+34 {
			return 0, 0, 0, "", false
		}
		pos = 4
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

func parseVorbisIdentHeader(pkt []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(pkt) != 30 || pkt[0] != 1 || !bytes.Equal(pkt[1:7], []byte("vorbis")) {
		return 0, 0, "", false
	}
	if binary.LittleEndian.Uint32(pkt[7:11]) != 0 || pkt[29] != 1 {
		return 0, 0, "", false
	}
	channels = int(pkt[11])
	sampleRate = int(binary.LittleEndian.Uint32(pkt[12:16]))
	if sampleRate <= 0 || sampleRate > 768000 {
		return 0, 0, "", false
	}
	small, large := pkt[28]&0x0f, pkt[28]>>4
	if small < 6 || large > 13 || small > large {
		return 0, 0, "", false
	}
	layout = oggVorbisChannelLayout(channels)
	if layout == "" {
		return 0, 0, "", false
	}
	return sampleRate, channels, layout, true
}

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
	sr, ch, lay, ok := parseVorbisIdentHeader(pkt0)
	if !ok {
		return 0, 0, "", false
	}
	if len(pkt1) > 7 {
		commentBody := pkt1[7:]
		if len(commentBody) > 0 && commentBody[len(commentBody)-1] == 1 {
			commentBody = commentBody[:len(commentBody)-1]
		}
		if _, _, ok := parseVorbisComments(commentBody); !ok {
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

func parseMP3FrameHeader(frame []byte) (sampleRate, channels int, layout string, ok bool) {
	if len(frame) < 4 || frame[0] != 0xff || (frame[1]&0xe0) != 0xe0 {
		return 0, 0, "", false
	}
	if bytes.Contains(frame[:min(len(frame), 64)], []byte("Xing")) ||
		bytes.Contains(frame[:min(len(frame), 64)], []byte("Info")) ||
		bytes.Contains(frame[:min(len(frame), 64)], []byte("VBRI")) {
		return 0, 0, "", false
	}
	version := (frame[1] >> 3) & 0x03
	layer := (frame[1] >> 1) & 0x03
	if layer != 1 {
		return 0, 0, "", false
	}
	brIdx := (frame[2] >> 4) & 0x0f
	srIdx := (frame[2] >> 2) & 0x03
	chMode := (frame[3] >> 6) & 0x03
	if srIdx >= 3 {
		return 0, 0, "", false
	}
	switch version {
	case 3:
		if mpeg1L3BitratesKbps[brIdx] == 0 {
			return 0, 0, "", false
		}
		sampleRate = mpeg1SampleRates[srIdx]
	case 2:
		if mpeg2L3BitratesKbps[brIdx] == 0 {
			return 0, 0, "", false
		}
		sampleRate = mpeg2SampleRates[srIdx]
	default:
		return 0, 0, "", false
	}
	if chMode == 3 {
		return sampleRate, 1, "mono", true
	}
	return sampleRate, 2, "stereo", true
}
