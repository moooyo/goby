package fmp4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/bits"
	"strings"
)

// CodecString returns the RFC 6381 / ISO 14496-15 codec string for cfg.
func CodecString(cfg TrackConfig) (string, error) {
	switch cfg.Codec {
	case CodecH264:
		if len(cfg.CodecConfig) < 4 || cfg.CodecConfig[0] != 1 {
			return "", ErrFallback{Reason: "h264_invalid_avcc"}
		}
		return fmt.Sprintf("avc1.%02X%02X%02X", cfg.CodecConfig[1], cfg.CodecConfig[2], cfg.CodecConfig[3]), nil

	case CodecHEVC:
		if len(cfg.CodecConfig) < 23 || cfg.CodecConfig[0] != 1 {
			return "", ErrFallback{Reason: "hevc_invalid_hvcc"}
		}
		c := cfg.CodecConfig
		space := ""
		switch (c[1] >> 6) & 0x03 {
		case 1:
			space = "A"
		case 2:
			space = "B"
		case 3:
			space = "C"
		}
		tier := "L"
		if (c[1] & 0x20) != 0 {
			tier = "H"
		}
		profileIDC := c[1] & 0x1F
		compat := bits.Reverse32(binary.BigEndian.Uint32(c[2:6]))
		levelIDC := c[12]

		// Trim trailing zero constraint bytes, keeping at least 1 byte.
		lastNonZero := 0
		for i := 5; i >= 0; i-- {
			if c[6+i] != 0 {
				lastNonZero = i
				break
			}
		}
		var cb strings.Builder
		for i := 0; i <= lastNonZero; i++ {
			if i > 0 {
				cb.WriteByte('.')
			}
			fmt.Fprintf(&cb, "%02X", c[6+i])
		}
		return fmt.Sprintf("hvc1.%s%d.%X.%s%d.%s", space, profileIDC, compat, tier, levelIDC, cb.String()), nil

	case CodecAV1:
		if len(cfg.CodecConfig) < 4 || cfg.CodecConfig[0] != 0x81 {
			return "", ErrFallback{Reason: "av1_invalid_av1c"}
		}
		c := cfg.CodecConfig
		profile := (c[1] >> 5) & 0x07
		levelIdx := c[1] & 0x1F
		tier := byte('M')
		if (c[2] & 0x80) != 0 {
			tier = 'H'
		}
		depth := 8
		if (c[2] & 0x40) != 0 {
			if (c[2] & 0x20) != 0 {
				depth = 12
			} else {
				depth = 10
			}
		}
		return fmt.Sprintf("av01.%d.%02d%c.%02d", profile, levelIdx, tier, depth), nil

	case CodecAAC:
		asc, ok := extractAACAudioSpecificConfig(cfg.CodecConfig)
		if !ok || len(asc) < 2 {
			return "", ErrFallback{Reason: "aac_invalid_config"}
		}
		aot := int((asc[0] >> 3) & 0x1F)
		if aot == 31 {
			if len(asc) < 2 {
				return "", ErrFallback{Reason: "aac_invalid_config"}
			}
			ext := int(asc[0]&0x07)<<3 | int(asc[1]>>5)
			aot = 32 + ext
		}
		if aot <= 0 {
			return "", ErrFallback{Reason: "aac_invalid_aot"}
		}
		return fmt.Sprintf("mp4a.40.%d", aot), nil

	case CodecOpus:
		return "Opus", nil

	case CodecAC3:
		return "ac-3", nil

	case CodecEAC3:
		return "ec-3", nil

	case CodecFLAC:
		return "fLaC", nil

	default:
		return "", ErrFallback{Reason: "unsupported_codec"}
	}
}

// NormalizeSample normalizes a single encoded sample for CMAF/fMP4 muxing based on
// the track's codec and source NAL length prefix size.
func NormalizeSample(cfg TrackConfig, sample []byte) ([]byte, error) {
	switch cfg.Codec {
	case CodecH264:
		return NormalizeH264Sample(sample, cfg.NALLengthSize)
	case CodecHEVC:
		return NormalizeHEVCSample(sample, cfg.NALLengthSize)
	case CodecAV1:
		return NormalizeAV1Sample(sample)
	case CodecAAC:
		return StripADTS(sample)
	case CodecOpus, CodecAC3, CodecEAC3, CodecFLAC:
		return sample, nil
	default:
		return nil, ErrFallback{Reason: "unsupported_codec"}
	}
}

// NormalizeH264Sample converts Annex-B (00 00 01 / 00 00 00 01) or 1/2/3/4-byte
// AVCC length-prefixed H.264 NAL units into 4-byte big-endian length-prefixed NALs.
func NormalizeH264Sample(sample []byte, nalLengthSize int) ([]byte, error) {
	return normalizeNALSample(sample, nalLengthSize, false)
}

// NormalizeHEVCSample enforces 4-byte big-endian NAL length prefixes on an HEVC
// sample (converting Annex-B or 1/2/3-byte length prefixes if needed) and strips
// in-band VPS (32), SPS (33), and PPS (34) NAL units per ISO/IEC 14496-15 for hvc1.
func NormalizeHEVCSample(sample []byte, nalLengthSize int) ([]byte, error) {
	return normalizeNALSample(sample, nalLengthSize, true)
}

func isHEVCParamSetNAL(nal []byte) bool {
	if len(nal) < 1 {
		return false
	}
	nalType := (nal[0] >> 1) & 0x3F
	return nalType == 32 || nalType == 33 || nalType == 34
}

func normalizeNALSample(sample []byte, nalLengthSize int, stripHEVCParamSets bool) ([]byte, error) {
	if len(sample) == 0 {
		return sample, nil
	}

	// Fast path / validation when length-prefixed mode is known.
	if nalLengthSize >= 1 && nalLengthSize <= 4 {
		valid, needsRewrite := inspectLengthPrefixedNALs(sample, nalLengthSize, stripHEVCParamSets)
		if valid {
			if !needsRewrite {
				return sample, nil
			}
			return rewriteLengthPrefixedNALs(sample, nalLengthSize, stripHEVCParamSets), nil
		}
		// Fall through to Annex-B if the sample actually carries Annex-B start codes.
		if hasAnnexBStartCode(sample) {
			return convertAnnexBToAVCC4(sample, stripHEVCParamSets), nil
		}
		return nil, ErrFallback{Reason: "invalid_nal_sample"}
	}

	// nalLengthSize == 0: auto-detect Annex-B first, then 4-byte length-prefixed.
	if hasAnnexBStartCode(sample) {
		return convertAnnexBToAVCC4(sample, stripHEVCParamSets), nil
	}
	valid, needsRewrite := inspectLengthPrefixedNALs(sample, 4, stripHEVCParamSets)
	if valid {
		if !needsRewrite {
			return sample, nil
		}
		return rewriteLengthPrefixedNALs(sample, 4, stripHEVCParamSets), nil
	}
	return nil, ErrFallback{Reason: "invalid_nal_sample"}
}

func readNALUintBE(b []byte, n int) uint32 {
	switch n {
	case 1:
		return uint32(b[0])
	case 2:
		return uint32(binary.BigEndian.Uint16(b))
	case 3:
		return uint32(b[0])<<16 | uint32(b[1])<<8 | uint32(b[2])
	case 4:
		return binary.BigEndian.Uint32(b)
	default:
		return 0
	}
}

func inspectLengthPrefixedNALs(sample []byte, nalLengthSize int, stripHEVCParamSets bool) (valid bool, needsRewrite bool) {
	pos := 0
	count := 0
	if nalLengthSize != 4 {
		needsRewrite = true
	}
	for pos < len(sample) {
		if pos+nalLengthSize > len(sample) {
			return false, false
		}
		nalLen := int(readNALUintBE(sample[pos:pos+nalLengthSize], nalLengthSize))
		pos += nalLengthSize
		if nalLen <= 0 || pos+nalLen > len(sample) {
			return false, false
		}
		if stripHEVCParamSets && isHEVCParamSetNAL(sample[pos:pos+nalLen]) {
			needsRewrite = true
		}
		pos += nalLen
		count++
	}
	return count > 0 && pos == len(sample), needsRewrite
}

func rewriteLengthPrefixedNALs(sample []byte, nalLengthSize int, stripHEVCParamSets bool) []byte {
	out := make([]byte, 0, len(sample)+16)
	pos := 0
	for pos+nalLengthSize <= len(sample) {
		nalLen := int(readNALUintBE(sample[pos:pos+nalLengthSize], nalLengthSize))
		pos += nalLengthSize
		if nalLen <= 0 || pos+nalLen > len(sample) {
			break
		}
		nal := sample[pos : pos+nalLen]
		pos += nalLen
		if stripHEVCParamSets && isHEVCParamSetNAL(nal) {
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(nal)))
		out = append(out, nal...)
	}
	return out
}

func hasAnnexBStartCode(b []byte) bool {
	if len(b) >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1 {
		return true
	}
	if len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1 {
		return true
	}
	return false
}

// findAnnexBStartCode locates the next 00 00 01 or 00 00 00 01 start code at or after start.
// Returns (codePos, codeLen) or (-1, 0) if not found.
func findAnnexBStartCode(b []byte, start int) (int, int) {
	n := len(b)
	for i := start; i+2 < n; i++ {
		if b[i] == 0 && b[i+1] == 0 {
			if b[i+2] == 1 {
				return i, 3
			}
			if i+3 < n && b[i+2] == 0 && b[i+3] == 1 {
				return i, 4
			}
		}
	}
	return -1, 0
}

func convertAnnexBToAVCC4(sample []byte, stripHEVCParamSets bool) []byte {
	out := make([]byte, 0, len(sample)+16)
	pos, codeLen := findAnnexBStartCode(sample, 0)
	for pos >= 0 {
		nalStart := pos + codeLen
		nextPos, nextLen := findAnnexBStartCode(sample, nalStart)
		var nalEnd int
		if nextPos < 0 {
			nalEnd = len(sample)
		} else {
			nalEnd = nextPos
			// Trim any trailing zero padding immediately preceding a 3-byte start code.
			for nalEnd > nalStart && sample[nalEnd-1] == 0 {
				nalEnd--
			}
		}
		if nalEnd > nalStart {
			nal := sample[nalStart:nalEnd]
			if !stripHEVCParamSets || !isHEVCParamSetNAL(nal) {
				out = binary.BigEndian.AppendUint32(out, uint32(len(nal)))
				out = append(out, nal...)
			}
		}
		pos, codeLen = nextPos, nextLen
	}
	return out
}

// NormalizeAV1Sample strips OBU_TEMPORAL_DELIMITER (OBU type 2) from an AV1
// temporal unit per the AV1 ISO BMFF specification.
func NormalizeAV1Sample(sample []byte) ([]byte, error) {
	if len(sample) == 0 {
		return sample, nil
	}

	// First pass: validate OBU framing and check whether any TD OBU exists.
	hasTD := false
	pos := 0
	for pos < len(sample) {
		obuType, end, err := parseAV1OBU(sample, pos)
		if err != nil {
			return nil, err
		}
		if obuType == 2 { // OBU_TEMPORAL_DELIMITER
			hasTD = true
		}
		pos = end
	}
	if !hasTD {
		return sample, nil
	}

	// Second pass: copy all non-TD OBUs.
	out := make([]byte, 0, len(sample))
	pos = 0
	for pos < len(sample) {
		obuType, end, err := parseAV1OBU(sample, pos)
		if err != nil {
			return nil, err
		}
		if obuType != 2 {
			out = append(out, sample[pos:end]...)
		}
		pos = end
	}
	return out, nil
}

func parseAV1OBU(data []byte, pos int) (obuType byte, end int, err error) {
	if pos >= len(data) {
		return 0, 0, ErrFallback{Reason: "av1_truncated_obu"}
	}
	hdr := data[pos]
	if (hdr & 0x80) != 0 {
		return 0, 0, ErrFallback{Reason: "av1_forbidden_bit"}
	}
	obuType = (hdr >> 3) & 0x0F
	hasExt := (hdr & 0x04) != 0
	hasSize := (hdr & 0x02) != 0
	cur := pos + 1
	if hasExt {
		if cur >= len(data) {
			return 0, 0, ErrFallback{Reason: "av1_truncated_obu_ext"}
		}
		cur++
	}
	if !hasSize {
		return obuType, len(data), nil
	}
	var sz uint64
	var shift uint
	for {
		if cur >= len(data) || shift > 56 {
			return 0, 0, ErrFallback{Reason: "av1_invalid_obu_size"}
		}
		b := data[cur]
		cur++
		sz |= uint64(b&0x7F) << shift
		if (b & 0x80) == 0 {
			break
		}
		shift += 7
	}
	if sz > uint64(len(data)-cur) {
		return 0, 0, ErrFallback{Reason: "av1_truncated_obu_payload"}
	}
	return obuType, cur + int(sz), nil
}

// StripADTS removes a 7-byte (no CRC) or 9-byte (with CRC) ADTS header from an
// AAC sample if present. Raw AAC payloads without an ADTS syncword are returned unchanged.
func StripADTS(sample []byte) ([]byte, error) {
	if len(sample) < 7 {
		return sample, nil
	}
	// ADTS syncword = 0xFFF (12 bits), layer = 00 (bits 2..1 of byte 1).
	if sample[0] != 0xFF || (sample[1]&0xF6) != 0xF0 {
		return sample, nil
	}
	protectionAbsent := (sample[1] & 0x01) != 0
	hdrLen := 7
	if !protectionAbsent {
		hdrLen = 9
	}
	if len(sample) < hdrLen {
		return nil, ErrFallback{Reason: "aac_truncated_adts"}
	}
	frameLen := int(sample[3]&0x03)<<11 | int(sample[4])<<3 | int(sample[5]>>5)
	if frameLen == 0 || frameLen == len(sample) {
		return sample[hdrLen:], nil
	}
	if frameLen > hdrLen && frameLen < len(sample) {
		return sample[hdrLen:frameLen], nil
	}
	// If frameLen doesn't fit the buffer, this wasn't a valid ADTS frame.
	if frameLen < hdrLen {
		return nil, ErrFallback{Reason: "aac_invalid_adts_length"}
	}
	return sample, nil
}

// OpusHeadToDOps converts a Matroska/Ogg little-endian OpusHead header (RFC 7845)
// into an ISO BMFF big-endian dOps version 0 box payload. If input is already a
// valid dOps v0 payload, it is validated and returned as a copy.
func OpusHeadToDOps(in []byte) ([]byte, error) {
	if len(in) >= 19 && bytes.Equal(in[0:8], []byte("OpusHead")) {
		version := in[8]
		if (version & 0xF0) != 0 {
			return nil, ErrFallback{Reason: "opus_unsupported_version"}
		}
		channels := in[9]
		if channels == 0 {
			return nil, ErrFallback{Reason: "opus_zero_channels"}
		}
		preSkip := binary.LittleEndian.Uint16(in[10:12])
		inputSampleRate := binary.LittleEndian.Uint32(in[12:16])
		outputGain := binary.LittleEndian.Uint16(in[16:18])
		mappingFamily := in[18]

		extra := 0
		if mappingFamily != 0 {
			extra = 2 + int(channels)
			if len(in) < 19+extra {
				return nil, ErrFallback{Reason: "opus_truncated_mapping"}
			}
		}

		out := make([]byte, 11+extra)
		out[0] = 0 // dOps version 0
		out[1] = channels
		binary.BigEndian.PutUint16(out[2:4], preSkip)
		binary.BigEndian.PutUint32(out[4:8], inputSampleRate)
		binary.BigEndian.PutUint16(out[8:10], outputGain)
		out[10] = mappingFamily
		if extra > 0 {
			copy(out[11:], in[19:19+extra])
		}
		return out, nil
	}

	// Already a dOps v0 payload.
	if len(in) >= 11 && in[0] == 0 && in[1] > 0 {
		channels := int(in[1])
		mappingFamily := in[10]
		expected := 11
		if mappingFamily != 0 {
			expected += 2 + channels
		}
		if len(in) < expected {
			return nil, ErrFallback{Reason: "opus_truncated_dops"}
		}
		out := make([]byte, expected)
		copy(out, in[:expected])
		return out, nil
	}
	return nil, ErrFallback{Reason: "opus_invalid_config"}
}

// BuildESDSPayload encodes an ISO/IEC 14496-14 esds FullBox payload containing
// ES_Descriptor (0x03), DecoderConfigDescriptor (0x04), DecoderSpecificInfo (0x05),
// and SLConfigDescriptor (0x06) wrapping the provided AudioSpecificConfig.
func BuildESDSPayload(asc []byte, avgBitrate, maxBitrate uint32) []byte {
	// Tag 0x05: DecoderSpecificInfo
	decSpec := appendMPEG4Descriptor(nil, 0x05, asc)

	// Tag 0x04: DecoderConfigDescriptor (13-byte fixed header + DecSpecificInfo)
	decCfgBody := make([]byte, 0, 13+len(decSpec))
	decCfgBody = append(decCfgBody,
		0x40,       // objectTypeIndication: MPEG-4 Audio (ISO/IEC 14496-3)
		0x15,       // streamType: audio (5<<2) | upstream(0) | reserved(1)
		0x00, 0x00, 0x00, // bufferSizeDB (24-bit)
	)
	decCfgBody = binary.BigEndian.AppendUint32(decCfgBody, maxBitrate)
	decCfgBody = binary.BigEndian.AppendUint32(decCfgBody, avgBitrate)
	decCfgBody = append(decCfgBody, decSpec...)
	decCfg := appendMPEG4Descriptor(nil, 0x04, decCfgBody)

	// Tag 0x06: SLConfigDescriptor (predefined = 0x02 for MP4)
	slCfg := appendMPEG4Descriptor(nil, 0x06, []byte{0x02})

	// Tag 0x03: ES_Descriptor (ES_ID=0, flags=0 + DecConfig + SLConfig)
	esBody := make([]byte, 0, 3+len(decCfg)+len(slCfg))
	esBody = append(esBody, 0x00, 0x00, 0x00)
	esBody = append(esBody, decCfg...)
	esBody = append(esBody, slCfg...)
	esDescr := appendMPEG4Descriptor(nil, 0x03, esBody)

	// FullBox header: version=0, flags=0
	out := make([]byte, 4+len(esDescr))
	copy(out[4:], esDescr)
	return out
}

func appendMPEG4Descriptor(dst []byte, tag byte, body []byte) []byte {
	dst = append(dst, tag)
	n := len(body)
	// Encode length in big-endian base-128 with MSB continuation bits.
	var lenBytes [4]byte
	count := 1
	lenBytes[0] = byte(n & 0x7F)
	n >>= 7
	for n > 0 && count < 4 {
		lenBytes[count] = byte(n&0x7F) | 0x80
		n >>= 7
		count++
	}
	for i := count - 1; i >= 0; i-- {
		dst = append(dst, lenBytes[i])
	}
	return append(dst, body...)
}

// extractAACAudioSpecificConfig extracts raw AudioSpecificConfig from either
// a full esds FullBox payload or a raw AudioSpecificConfig slice.
func extractAACAudioSpecificConfig(data []byte) ([]byte, bool) {
	if len(data) < 2 {
		return nil, false
	}
	// Check if data looks like an esds FullBox (4 zero version/flags bytes + tag 0x03).
	if len(data) >= 8 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 0 && data[4] == 0x03 {
		if asc, objType, ok := parseESDSFullBox(data); ok && objType == 0x40 {
			return asc, true
		}
		return nil, false
	}
	return data, true
}

// parseESDSFullBox extracts the objectTypeIndication and DecoderSpecificInfo
// bytes from an MP4 esds FullBox payload.
func parseESDSFullBox(payload []byte) (asc []byte, objectType byte, ok bool) {
	if len(payload) < 8 {
		return nil, 0, false
	}
	b := payload[4:]
	pos := 0
	readLen := func() (int, bool) {
		val := 0
		for i := 0; i < 4; i++ {
			if pos >= len(b) {
				return 0, false
			}
			cur := b[pos]
			pos++
			val = (val << 7) | int(cur&0x7F)
			if (cur & 0x80) == 0 {
				return val, true
			}
		}
		return val, true
	}

	if pos >= len(b) || b[pos] != 0x03 {
		return nil, 0, false
	}
	pos++
	if _, ok := readLen(); !ok || pos+3 > len(b) {
		return nil, 0, false
	}
	flags := b[pos+2]
	pos += 3
	if (flags & 0x80) != 0 {
		pos += 2
	}
	if (flags & 0x40) != 0 {
		if pos >= len(b) {
			return nil, 0, false
		}
		pos += 1 + int(b[pos])
	}
	if (flags & 0x20) != 0 {
		pos += 2
	}
	if pos >= len(b) || b[pos] != 0x04 {
		return nil, 0, false
	}
	pos++
	if _, ok := readLen(); !ok || pos+13 > len(b) {
		return nil, 0, false
	}
	objectType = b[pos]
	pos += 13
	if objectType != 0x40 {
		return nil, objectType, true
	}
	if pos >= len(b) || b[pos] != 0x05 {
		return nil, 0, false
	}
	pos++
	ascLen, ok := readLen()
	if !ok || ascLen < 2 || pos+ascLen > len(b) {
		return nil, 0, false
	}
	out := make([]byte, ascLen)
	copy(out, b[pos:pos+ascLen])
	return out, objectType, true
}

var aacSampleRateTable = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

// synthesizeAACAudioSpecificConfig builds a minimal 2-byte AudioSpecificConfig
// for MKV tracks like A_AAC/MPEG4/LC that omit CodecPrivate.
func synthesizeAACAudioSpecificConfig(aot, sampleRate, channels int) ([]byte, error) {
	if aot <= 0 || aot > 30 || channels <= 0 || channels > 8 {
		return nil, ErrFallback{Reason: "aac_invalid_params"}
	}
	srIdx := -1
	for i, sr := range aacSampleRateTable {
		if sr == sampleRate {
			srIdx = i
			break
		}
	}
	if srIdx < 0 {
		return nil, ErrFallback{Reason: "aac_unsupported_sample_rate"}
	}
	chCfg := channels
	if channels == 8 {
		chCfg = 7
	}
	b0 := byte(aot<<3) | byte((srIdx>>1)&0x07)
	b1 := byte((srIdx&0x01)<<7) | byte((chCfg&0x0F)<<3)
	return []byte{b0, b1}, nil
}

// BuildDFLaPayload normalizes FLAC CodecPrivate (MKV "fLaC" + metadata blocks)
// or an existing MP4 dfLa FullBox payload into a valid dfLa FullBox payload.
func BuildDFLaPayload(in []byte) ([]byte, error) {
	if len(in) < 38 {
		return nil, ErrFallback{Reason: "flac_invalid_config"}
	}
	var blocks []byte
	switch {
	case bytes.Equal(in[0:4], []byte("fLaC")):
		blocks = in[4:]
	case in[0] == 0 && in[1] == 0 && in[2] == 0 && in[3] == 0 && len(in) >= 42 && (in[4]&0x7F) == 0:
		blocks = in[4:]
	case (in[0] & 0x7F) == 0:
		blocks = in
	default:
		return nil, ErrFallback{Reason: "flac_invalid_config"}
	}
	if len(blocks) < 38 || (blocks[0]&0x7F) != 0 {
		return nil, ErrFallback{Reason: "flac_missing_streaminfo"}
	}
	blockLen := int(blocks[1])<<16 | int(blocks[2])<<8 | int(blocks[3])
	if blockLen < 34 || 4+blockLen > len(blocks) {
		return nil, ErrFallback{Reason: "flac_truncated_streaminfo"}
	}
	out := make([]byte, 4+len(blocks))
	copy(out[4:], blocks)
	return out, nil
}

// parseFLACMetadata extracts sample rate and channel count from a FLAC
// CodecPrivate or dfLa FullBox payload.
func parseFLACMetadata(in []byte) (sampleRate uint32, channels uint16, bitDepth uint16, ok bool) {
	dfla, err := BuildDFLaPayload(in)
	if err != nil || len(dfla) < 4+4+34 {
		return 0, 0, 0, false
	}
	si := dfla[8 : 8+34]
	val := binary.BigEndian.Uint32(si[10:14])
	sr := val >> 12
	ch := ((val >> 9) & 0x07) + 1
	bd := ((val >> 4) & 0x1F) + 1
	if sr == 0 || ch == 0 {
		return 0, 0, 0, false
	}
	return sr, uint16(ch), uint16(bd), true
}

var ac3SampleRateTable = [...]uint32{48000, 44100, 32000}

var ac3ChannelCounts = [...]uint16{2, 1, 2, 3, 3, 4, 4, 5}

// synthesizeDAC3FromFrame derives a 3-byte ETSI TS 102 366 dac3 payload from an
// AC-3 syncframe header (used for Matroska A_AC3 tracks that have no CodecPrivate).
func synthesizeDAC3FromFrame(frame []byte) (dac3 []byte, sampleRate uint32, channels uint16, err error) {
	if len(frame) < 8 || frame[0] != 0x0B || frame[1] != 0x77 {
		return nil, 0, 0, ErrFallback{Reason: "ac3_invalid_syncframe"}
	}
	fscod := (frame[4] >> 6) & 0x03
	frmsizecod := frame[4] & 0x3F
	bsid := (frame[5] >> 3) & 0x1F
	bsmod := frame[5] & 0x07
	if bsid > 10 || int(fscod) >= len(ac3SampleRateTable) {
		return nil, 0, 0, ErrFallback{Reason: "ac3_invalid_header"}
	}
	br := fmp4BitReader{data: frame[6:]}
	acmod, ok := br.readBits(3)
	if !ok {
		return nil, 0, 0, ErrFallback{Reason: "ac3_truncated_header"}
	}
	if (acmod&0x01) != 0 && acmod != 1 {
		if !br.skipBits(2) {
			return nil, 0, 0, ErrFallback{Reason: "ac3_truncated_header"}
		}
	}
	if (acmod & 0x04) != 0 {
		if !br.skipBits(2) {
			return nil, 0, 0, ErrFallback{Reason: "ac3_truncated_header"}
		}
	}
	if acmod == 2 {
		if !br.skipBits(2) {
			return nil, 0, 0, ErrFallback{Reason: "ac3_truncated_header"}
		}
	}
	lfeon, ok := br.readBits(1)
	if !ok {
		return nil, 0, 0, ErrFallback{Reason: "ac3_truncated_header"}
	}
	bitRateCode := frmsizecod >> 1
	// Pack 24-bit dac3: fscod(2) bsid(5) bsmod(3) acmod(3) lfeon(1) bit_rate_code(5) reserved(5)
	val := uint32(fscod)<<22 |
		uint32(bsid)<<17 |
		uint32(bsmod)<<14 |
		uint32(acmod)<<11 |
		uint32(lfeon)<<10 |
		uint32(bitRateCode)<<5
	dac3 = []byte{byte(val >> 16), byte(val >> 8), byte(val)}
	ch := ac3ChannelCounts[acmod]
	if lfeon != 0 {
		ch++
	}
	return dac3, ac3SampleRateTable[fscod], ch, nil
}

// synthesizeDEC3FromFrame derives a 5-byte ETSI TS 102 366 dec3 payload from a
// single-substream E-AC-3 syncframe header.
func synthesizeDEC3FromFrame(frame []byte) (dec3 []byte, sampleRate uint32, channels uint16, err error) {
	if len(frame) < 8 || frame[0] != 0x0B || frame[1] != 0x77 {
		return nil, 0, 0, ErrFallback{Reason: "eac3_invalid_syncframe"}
	}
	br := fmp4BitReader{data: frame[2:]}
	strmtyp, ok1 := br.readBits(2)
	_, ok2 := br.readBits(3) // substreamid
	frmsiz, ok3 := br.readBits(11)
	fscod, ok4 := br.readBits(2)
	fscod2OrBlk, ok5 := br.readBits(2)
	acmod, ok6 := br.readBits(3)
	lfeon, ok7 := br.readBits(1)
	bsid, ok8 := br.readBits(5)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 {
		return nil, 0, 0, ErrFallback{Reason: "eac3_truncated_header"}
	}
	if strmtyp != 0 || bsid < 11 || bsid > 16 || int(fscod) >= len(ac3SampleRateTable) {
		return nil, 0, 0, ErrFallback{Reason: "eac3_unsupported_header"}
	}
	frameBytes := int(frmsiz+1) * 2
	// Reject multi-substream / dependent Atmos frames for FFmpeg fallback.
	if len(frame) > frameBytes+2 && frame[frameBytes] == 0x0B && frame[frameBytes+1] == 0x77 {
		return nil, 0, 0, ErrFallback{Reason: "eac3_dependent_substream"}
	}
	var numBlocks uint32
	switch fscod2OrBlk {
	case 0:
		numBlocks = 1
	case 1:
		numBlocks = 2
	case 2:
		numBlocks = 3
	default:
		numBlocks = 6
	}
	sr := ac3SampleRateTable[fscod]
	dataRateKbps := (uint64(frameBytes) * 8 * uint64(sr)) / (uint64(numBlocks) * 256 * 1000)
	if dataRateKbps > 0x1FFF {
		dataRateKbps = 0x1FFF
	}
	// Pack 40-bit dec3: data_rate(13) num_ind_sub(3=0) fscod(2) bsid(5) reserved(1)
	// asvc(1) bsmod(3) acmod(3) lfeon(1) reserved(3) num_dep_sub(4=0) reserved(1)
	b01 := uint16(dataRateKbps)<<3 | 0
	b234 := uint32(fscod)<<22 |
		uint32(bsid)<<17 |
		uint32(acmod)<<10 |
		uint32(lfeon)<<9
	dec3 = []byte{
		byte(b01 >> 8), byte(b01),
		byte(b234 >> 16), byte(b234 >> 8), byte(b234),
	}
	ch := ac3ChannelCounts[acmod]
	if lfeon != 0 {
		ch++
	}
	return dec3, sr, ch, nil
}

type fmp4BitReader struct {
	data []byte
	pos  int
}

func (r *fmp4BitReader) readBits(n int) (uint32, bool) {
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

func (r *fmp4BitReader) skipBits(n int) bool {
	if n < 0 || r.pos+n > len(r.data)*8 {
		return false
	}
	r.pos += n
	return true
}

// writeSampleEntry writes the codec-specific SampleEntry box inside stsd.
func writeSampleEntry(w *boxWriter, cfg TrackConfig) error {
	if cfg.Codec.IsVideo() {
		return writeVideoSampleEntry(w, cfg)
	}
	if cfg.Codec.IsAudio() {
		return writeAudioSampleEntry(w, cfg)
	}
	return ErrFallback{Reason: "unsupported_codec"}
}

func writeVideoSampleEntry(w *boxWriter, cfg TrackConfig) error {
	if cfg.Width == 0 || cfg.Height == 0 {
		return ErrFallback{Reason: "video_missing_dimensions"}
	}
	var entryType, cfgBoxType string
	var cfgPayload []byte

	switch cfg.Codec {
	case CodecH264:
		if len(cfg.CodecConfig) < 7 || cfg.CodecConfig[0] != 1 {
			return ErrFallback{Reason: "h264_invalid_avcc"}
		}
		entryType = "avc1"
		cfgBoxType = "avcC"
		cfgPayload = make([]byte, len(cfg.CodecConfig))
		copy(cfgPayload, cfg.CodecConfig)
		// Force lengthSizeMinusOne = 3 (4-byte NAL length prefixes) to match NormalizeH264Sample.
		cfgPayload[4] = (cfgPayload[4] & 0xFC) | 0x03

	case CodecHEVC:
		if len(cfg.CodecConfig) < 23 || cfg.CodecConfig[0] != 1 {
			return ErrFallback{Reason: "hevc_invalid_hvcc"}
		}
		entryType = "hvc1"
		cfgBoxType = "hvcC"
		cfgPayload = make([]byte, len(cfg.CodecConfig))
		copy(cfgPayload, cfg.CodecConfig)
		// Force lengthSizeMinusOne = 3 (4-byte NAL length prefixes) to match NormalizeHEVCSample.
		cfgPayload[21] = (cfgPayload[21] & 0xFC) | 0x03

	case CodecAV1:
		if len(cfg.CodecConfig) < 4 || cfg.CodecConfig[0] != 0x81 {
			return ErrFallback{Reason: "av1_invalid_av1c"}
		}
		entryType = "av01"
		cfgBoxType = "av1C"
		cfgPayload = cfg.CodecConfig

	default:
		return ErrFallback{Reason: "unsupported_video_codec"}
	}

	entry := w.beginBox(entryType)
	// VisualSampleEntry fixed header (78 bytes)
	w.zeros(6)       // reserved
	w.u16(1)         // data_reference_index
	w.zeros(16)      // pre_defined + reserved
	w.u16(cfg.Width) // width
	w.u16(cfg.Height)
	w.u32(0x00480000) // horizresolution (72 dpi)
	w.u32(0x00480000) // vertresolution (72 dpi)
	w.u32(0)          // reserved
	w.u16(1)          // frame_count
	w.zeros(32)       // compressorname
	w.u16(0x0018)     // depth (24-bit color)
	w.u16(0xFFFF)     // pre_defined = -1

	// Codec configuration box (avcC / hvcC / av1C)
	cb := w.beginBox(cfgBoxType)
	w.raw(cfgPayload)
	w.endBox(cb)

	// Optional pasp box
	if cfg.PixelAspect[0] > 0 && cfg.PixelAspect[1] > 0 {
		pasp := w.beginBox("pasp")
		w.u32(cfg.PixelAspect[0])
		w.u32(cfg.PixelAspect[1])
		w.endBox(pasp)
	}

	// Optional nclx colr box
	if cfg.ColorInfo != nil {
		colr := w.beginBox("colr")
		w.fourCC("nclx")
		w.u16(cfg.ColorInfo.ColourPrimaries)
		w.u16(cfg.ColorInfo.TransferCharacteristics)
		w.u16(cfg.ColorInfo.MatrixCoefficients)
		if cfg.ColorInfo.FullRange {
			w.u8(0x80)
		} else {
			w.u8(0x00)
		}
		w.endBox(colr)
	}

	w.endBox(entry)
	return nil
}

func writeAudioSampleEntry(w *boxWriter, cfg TrackConfig) error {
	var entryType, cfgBoxType string
	var cfgPayload []byte

	channels := cfg.Channels
	sampleRate := cfg.SampleRate
	sampleSize := cfg.SampleSize
	if sampleSize == 0 {
		sampleSize = 16
	}

	switch cfg.Codec {
	case CodecAAC:
		asc, ok := extractAACAudioSpecificConfig(cfg.CodecConfig)
		if !ok {
			return ErrFallback{Reason: "aac_invalid_config"}
		}
		entryType = "mp4a"
		cfgBoxType = "esds"
		cfgPayload = BuildESDSPayload(asc, 0, 0)

	case CodecOpus:
		dops, err := OpusHeadToDOps(cfg.CodecConfig)
		if err != nil {
			return err
		}
		entryType = "Opus"
		cfgBoxType = "dOps"
		cfgPayload = dops
		if channels == 0 {
			channels = uint16(dops[1])
		}
		// Per Opus in ISO BMFF spec, sampleRate in AudioSampleEntry is always 48000.
		sampleRate = 48000

	case CodecAC3:
		if len(cfg.CodecConfig) < 3 {
			return ErrFallback{Reason: "ac3_invalid_dac3"}
		}
		entryType = "ac-3"
		cfgBoxType = "dac3"
		cfgPayload = cfg.CodecConfig[:3]

	case CodecEAC3:
		if len(cfg.CodecConfig) < 5 {
			return ErrFallback{Reason: "eac3_invalid_dec3"}
		}
		entryType = "ec-3"
		cfgBoxType = "dec3"
		cfgPayload = cfg.CodecConfig

	case CodecFLAC:
		dfla, err := BuildDFLaPayload(cfg.CodecConfig)
		if err != nil {
			return err
		}
		entryType = "fLaC"
		cfgBoxType = "dfLa"
		cfgPayload = dfla
		if sr, ch, bd, ok := parseFLACMetadata(dfla); ok {
			if sampleRate == 0 {
				sampleRate = sr
			}
			if channels == 0 {
				channels = ch
			}
			if cfg.SampleSize == 0 && bd > 0 {
				sampleSize = bd
			}
		}

	default:
		return ErrFallback{Reason: "unsupported_audio_codec"}
	}

	if sampleRate == 0 || channels == 0 {
		return ErrFallback{Reason: "audio_missing_params"}
	}

	entry := w.beginBox(entryType)
	// AudioSampleEntry v0 fixed header (28 bytes)
	w.zeros(6)            // reserved
	w.u16(1)              // data_reference_index
	w.zeros(8)            // reserved
	w.u16(channels)       // channelcount
	w.u16(sampleSize)     // samplesize
	w.u16(0)              // pre_defined
	w.u16(0)              // reserved
	w.u32(sampleRate << 16) // samplerate (16.16 fixed point)

	cb := w.beginBox(cfgBoxType)
	w.raw(cfgPayload)
	w.endBox(cb)

	w.endBox(entry)
	return nil
}
