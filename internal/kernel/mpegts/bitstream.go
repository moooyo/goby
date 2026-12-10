// Package mpegts implements a pure Go standard-library zero-transcode MPEG-TS
// (ISO/IEC 13818-1) segment muxer, bitstream converter (H.264/HEVC Annex-B,
// AAC ADTS, AC-3/E-AC-3 passthrough), and HLS v3 playlist generator.
package mpegts

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

var (
	// ErrUnsupported indicates a codec or configuration unsupported by MPEG-TS remuxing.
	ErrUnsupported = errors.New("mpegts: unsupported")

	// ErrInvalidBitstream indicates malformed codec configuration or sample payload.
	ErrInvalidBitstream = errors.New("mpegts: invalid bitstream")
)

var (
	annexBStartCode = [4]byte{0x00, 0x00, 0x00, 0x01}
	h264DefaultAUD  = [6]byte{0x00, 0x00, 0x00, 0x01, 0x09, 0xF0}
	hevcDefaultAUD  = [7]byte{0x00, 0x00, 0x00, 0x01, 0x46, 0x01, 0x50}
)

// aacSampleRates maps ISO/IEC 14496-3 samplingFrequencyIndex (0..12) to Hz.
var aacSampleRates = [13]uint32{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

// SupportsVideoCodec reports whether c can be zero-transcode muxed into MPEG-TS.
func SupportsVideoCodec(c cmaf.Codec) bool {
	return c == cmaf.CodecH264 || c == cmaf.CodecHEVC
}

// SupportsAudioCodec reports whether c can be zero-transcode muxed into MPEG-TS.
func SupportsAudioCodec(c cmaf.Codec) bool {
	return c == cmaf.CodecAAC || c == cmaf.CodecAC3 || c == cmaf.CodecEAC3
}

// H264ParamSets holds parsed H.264 SPS/PPS NAL units and AVCC length-prefix size.
type H264ParamSets struct {
	SPS           [][]byte
	PPS           [][]byte
	NALLengthSize int
}

// HEVCParamSets holds parsed HEVC VPS/SPS/PPS NAL units and HVCC length-prefix size.
type HEVCParamSets struct {
	VPS           [][]byte
	SPS           [][]byte
	PPS           [][]byte
	NALLengthSize int
}

// AACConfig holds the ADTS header parameters extracted from AudioSpecificConfig.
type AACConfig struct {
	AudioObjectType uint8
	SampleRateIndex uint8
	ChannelConfig   uint8
}

// ParseAVCC extracts SPS, PPS, and NAL length size from an ISO/IEC 14496-15
// avcC configuration record (or Annex-B parameter sets as a fallback).
func ParseAVCC(avcC []byte) (H264ParamSets, error) {
	if len(avcC) >= 7 && avcC[0] == 1 {
		params := H264ParamSets{
			NALLengthSize: int(avcC[4]&0x03) + 1,
		}
		pos := 5
		numSPS := int(avcC[pos] & 0x1F)
		pos++
		for i := 0; i < numSPS; i++ {
			if pos+2 > len(avcC) {
				return H264ParamSets{}, fmt.Errorf("%w: truncated avcC SPS length", ErrInvalidBitstream)
			}
			n := int(binary.BigEndian.Uint16(avcC[pos : pos+2]))
			pos += 2
			if n <= 0 || pos+n > len(avcC) {
				return H264ParamSets{}, fmt.Errorf("%w: truncated avcC SPS data", ErrInvalidBitstream)
			}
			nal := make([]byte, n)
			copy(nal, avcC[pos:pos+n])
			params.SPS = append(params.SPS, nal)
			pos += n
		}
		if pos >= len(avcC) {
			return H264ParamSets{}, fmt.Errorf("%w: missing avcC PPS count", ErrInvalidBitstream)
		}
		numPPS := int(avcC[pos])
		pos++
		for i := 0; i < numPPS; i++ {
			if pos+2 > len(avcC) {
				return H264ParamSets{}, fmt.Errorf("%w: truncated avcC PPS length", ErrInvalidBitstream)
			}
			n := int(binary.BigEndian.Uint16(avcC[pos : pos+2]))
			pos += 2
			if n <= 0 || pos+n > len(avcC) {
				return H264ParamSets{}, fmt.Errorf("%w: truncated avcC PPS data", ErrInvalidBitstream)
			}
			nal := make([]byte, n)
			copy(nal, avcC[pos:pos+n])
			params.PPS = append(params.PPS, nal)
			pos += n
		}
		return params, nil
	}

	if hasAnnexBStartCode(avcC) {
		nals := splitAnnexBNALs(avcC)
		params := H264ParamSets{NALLengthSize: 4}
		for _, nal := range nals {
			if len(nal) == 0 {
				continue
			}
			switch nal[0] & 0x1F {
			case 7:
				params.SPS = append(params.SPS, append([]byte(nil), nal...))
			case 8:
				params.PPS = append(params.PPS, append([]byte(nil), nal...))
			}
		}
		if len(params.SPS) > 0 || len(params.PPS) > 0 {
			return params, nil
		}
	}

	return H264ParamSets{}, fmt.Errorf("%w: invalid avcC configuration", ErrInvalidBitstream)
}

// H264ToAnnexB converts an AVCC length-prefixed (or already Annex-B) H.264 access
// unit into Annex-B format, prepending an AUD if absent and injecting SPS + PPS
// before sync/keyframes when not already present in the frame.
func H264ToAnnexB(sample []byte, params H264ParamSets, isSync bool) ([]byte, error) {
	if len(sample) == 0 {
		return nil, fmt.Errorf("%w: empty H.264 sample", ErrInvalidBitstream)
	}
	nals, err := extractVideoNALs(sample, params.NALLengthSize)
	if err != nil {
		return nil, err
	}

	var hasSPS, hasPPS bool
	for _, nal := range nals {
		if len(nal) == 0 {
			continue
		}
		switch nal[0] & 0x1F {
		case 7:
			hasSPS = true
		case 8:
			hasPPS = true
		}
	}
	firstIsAUD := len(nals[0]) > 0 && (nals[0][0]&0x1F) == 9

	extra := len(h264DefaultAUD) + len(nals)*4
	if isSync {
		if !hasSPS {
			for _, sps := range params.SPS {
				extra += 4 + len(sps)
			}
		}
		if !hasPPS {
			for _, pps := range params.PPS {
				extra += 4 + len(pps)
			}
		}
	}

	out := make([]byte, 0, len(sample)+extra)
	startIdx := 0
	if firstIsAUD {
		out = append(out, annexBStartCode[:]...)
		out = append(out, nals[0]...)
		startIdx = 1
	} else {
		out = append(out, h264DefaultAUD[:]...)
	}

	if isSync {
		if !hasSPS {
			for _, sps := range params.SPS {
				out = append(out, annexBStartCode[:]...)
				out = append(out, sps...)
			}
		}
		if !hasPPS {
			for _, pps := range params.PPS {
				out = append(out, annexBStartCode[:]...)
				out = append(out, pps...)
			}
		}
	}

	for i := startIdx; i < len(nals); i++ {
		out = append(out, annexBStartCode[:]...)
		out = append(out, nals[i]...)
	}
	return out, nil
}

// ParseHVCC extracts VPS, SPS, PPS, and NAL length size from an ISO/IEC 14496-15
// hvcC configuration record (or Annex-B parameter sets as a fallback).
func ParseHVCC(hvcC []byte) (HEVCParamSets, error) {
	if len(hvcC) >= 23 && hvcC[0] == 1 {
		params := HEVCParamSets{
			NALLengthSize: int(hvcC[21]&0x03) + 1,
		}
		numArrays := int(hvcC[22])
		pos := 23
		for i := 0; i < numArrays; i++ {
			if pos+3 > len(hvcC) {
				return HEVCParamSets{}, fmt.Errorf("%w: truncated hvcC array header", ErrInvalidBitstream)
			}
			nalType := hvcC[pos] & 0x3F
			numNalus := int(binary.BigEndian.Uint16(hvcC[pos+1 : pos+3]))
			pos += 3
			for j := 0; j < numNalus; j++ {
				if pos+2 > len(hvcC) {
					return HEVCParamSets{}, fmt.Errorf("%w: truncated hvcC NAL length", ErrInvalidBitstream)
				}
				n := int(binary.BigEndian.Uint16(hvcC[pos : pos+2]))
				pos += 2
				if n <= 0 || pos+n > len(hvcC) {
					return HEVCParamSets{}, fmt.Errorf("%w: truncated hvcC NAL data", ErrInvalidBitstream)
				}
				nal := make([]byte, n)
				copy(nal, hvcC[pos:pos+n])
				pos += n
				switch nalType {
				case 32:
					params.VPS = append(params.VPS, nal)
				case 33:
					params.SPS = append(params.SPS, nal)
				case 34:
					params.PPS = append(params.PPS, nal)
				}
			}
		}
		return params, nil
	}

	if hasAnnexBStartCode(hvcC) {
		nals := splitAnnexBNALs(hvcC)
		params := HEVCParamSets{NALLengthSize: 4}
		for _, nal := range nals {
			if len(nal) < 2 {
				continue
			}
			switch (nal[0] >> 1) & 0x3F {
			case 32:
				params.VPS = append(params.VPS, append([]byte(nil), nal...))
			case 33:
				params.SPS = append(params.SPS, append([]byte(nil), nal...))
			case 34:
				params.PPS = append(params.PPS, append([]byte(nil), nal...))
			}
		}
		if len(params.VPS) > 0 || len(params.SPS) > 0 || len(params.PPS) > 0 {
			return params, nil
		}
	}

	return HEVCParamSets{}, fmt.Errorf("%w: invalid hvcC configuration", ErrInvalidBitstream)
}

// HEVCToAnnexB converts an HVCC length-prefixed (or already Annex-B) HEVC access
// unit into Annex-B format, prepending an AUD if absent and injecting VPS + SPS
// + PPS before sync/keyframes when not already present in the frame.
func HEVCToAnnexB(sample []byte, params HEVCParamSets, isSync bool) ([]byte, error) {
	if len(sample) == 0 {
		return nil, fmt.Errorf("%w: empty HEVC sample", ErrInvalidBitstream)
	}
	nals, err := extractVideoNALs(sample, params.NALLengthSize)
	if err != nil {
		return nil, err
	}

	var hasVPS, hasSPS, hasPPS bool
	for _, nal := range nals {
		if len(nal) < 2 {
			continue
		}
		switch (nal[0] >> 1) & 0x3F {
		case 32:
			hasVPS = true
		case 33:
			hasSPS = true
		case 34:
			hasPPS = true
		}
	}
	firstIsAUD := len(nals[0]) >= 2 && ((nals[0][0]>>1)&0x3F) == 35

	extra := len(hevcDefaultAUD) + len(nals)*4
	if isSync {
		if !hasVPS {
			for _, vps := range params.VPS {
				extra += 4 + len(vps)
			}
		}
		if !hasSPS {
			for _, sps := range params.SPS {
				extra += 4 + len(sps)
			}
		}
		if !hasPPS {
			for _, pps := range params.PPS {
				extra += 4 + len(pps)
			}
		}
	}

	out := make([]byte, 0, len(sample)+extra)
	startIdx := 0
	if firstIsAUD {
		out = append(out, annexBStartCode[:]...)
		out = append(out, nals[0]...)
		startIdx = 1
	} else {
		out = append(out, hevcDefaultAUD[:]...)
	}

	if isSync {
		if !hasVPS {
			for _, vps := range params.VPS {
				out = append(out, annexBStartCode[:]...)
				out = append(out, vps...)
			}
		}
		if !hasSPS {
			for _, sps := range params.SPS {
				out = append(out, annexBStartCode[:]...)
				out = append(out, sps...)
			}
		}
		if !hasPPS {
			for _, pps := range params.PPS {
				out = append(out, annexBStartCode[:]...)
				out = append(out, pps...)
			}
		}
	}

	for i := startIdx; i < len(nals); i++ {
		out = append(out, annexBStartCode[:]...)
		out = append(out, nals[i]...)
	}
	return out, nil
}

// ParseAACConfig extracts ADTS header fields from raw AudioSpecificConfig or an
// ISO/IEC 14496-14 esds box payload. If codecConfig is empty, fallbackSampleRate
// and fallbackChannels are used to synthesize AAC-LC ADTS parameters.
func ParseAACConfig(codecConfig []byte, fallbackSampleRate uint32, fallbackChannels uint16) (AACConfig, error) {
	if len(codecConfig) == 0 {
		sfIdx, ok := sampleRateToAACIndex(fallbackSampleRate)
		if !ok {
			return AACConfig{}, fmt.Errorf("%w: missing AAC config and unsupported sample rate %d", ErrInvalidBitstream, fallbackSampleRate)
		}
		chCfg := channelsToAACConfig(fallbackChannels)
		return AACConfig{
			AudioObjectType: 2,
			SampleRateIndex: sfIdx,
			ChannelConfig:   chCfg,
		}, nil
	}

	asc, ok := extractASC(codecConfig)
	if !ok || len(asc) < 2 {
		return AACConfig{}, fmt.Errorf("%w: invalid AAC AudioSpecificConfig", ErrInvalidBitstream)
	}

	br := bitReader{data: asc}
	aot, ok := br.readBits(5)
	if !ok {
		return AACConfig{}, fmt.Errorf("%w: truncated AAC audioObjectType", ErrInvalidBitstream)
	}
	if aot == 31 {
		ext, ok := br.readBits(6)
		if !ok {
			return AACConfig{}, fmt.Errorf("%w: truncated AAC extended audioObjectType", ErrInvalidBitstream)
		}
		aot = 32 + ext
	}

	sfIdx, ok := br.readBits(4)
	if !ok {
		return AACConfig{}, fmt.Errorf("%w: truncated AAC samplingFrequencyIndex", ErrInvalidBitstream)
	}
	if sfIdx == 15 {
		freq, ok := br.readBits(24)
		if !ok {
			return AACConfig{}, fmt.Errorf("%w: truncated AAC explicit samplingFrequency", ErrInvalidBitstream)
		}
		mapped, ok := sampleRateToAACIndex(freq)
		if !ok {
			return AACConfig{}, fmt.Errorf("%w: unsupported explicit AAC sample rate %d", ErrInvalidBitstream, freq)
		}
		sfIdx = uint32(mapped)
	} else if sfIdx >= uint32(len(aacSampleRates)) {
		return AACConfig{}, fmt.Errorf("%w: invalid AAC samplingFrequencyIndex %d", ErrInvalidBitstream, sfIdx)
	}

	chCfg, ok := br.readBits(4)
	if !ok {
		return AACConfig{}, fmt.Errorf("%w: truncated AAC channelConfiguration", ErrInvalidBitstream)
	}
	if chCfg == 0 && fallbackChannels > 0 {
		chCfg = uint32(channelsToAACConfig(fallbackChannels))
	}
	if chCfg > 7 {
		return AACConfig{}, fmt.Errorf("%w: invalid AAC channelConfiguration %d", ErrInvalidBitstream, chCfg)
	}

	// HE-AAC (SBR=5, PS=29) uses AAC-LC (2) in the 2-bit ADTS profile field.
	if aot == 5 || aot == 29 {
		aot = 2
	}
	if aot < 1 || aot > 4 {
		return AACConfig{}, fmt.Errorf("%w: unsupported AAC audioObjectType %d for ADTS", ErrInvalidBitstream, aot)
	}

	return AACConfig{
		AudioObjectType: uint8(aot),
		SampleRateIndex: uint8(sfIdx),
		ChannelConfig:   uint8(chCfg),
	}, nil
}

// AACToADTS wraps a raw AAC frame with a 7-byte MPEG-4 ADTS header (no CRC).
// Samples that already begin with a valid ADTS syncword are returned unchanged.
func AACToADTS(sample []byte, cfg AACConfig) ([]byte, error) {
	if len(sample) == 0 {
		return nil, fmt.Errorf("%w: empty AAC sample", ErrInvalidBitstream)
	}
	if hasADTSHeader(sample) {
		return sample, nil
	}
	frameLen := 7 + len(sample)
	if frameLen > 0x1FFF {
		return nil, fmt.Errorf("%w: AAC frame too large for ADTS (%d bytes)", ErrInvalidBitstream, frameLen)
	}

	profile := uint8(1) // AAC-LC
	if cfg.AudioObjectType >= 1 && cfg.AudioObjectType <= 4 {
		profile = cfg.AudioObjectType - 1
	}

	out := make([]byte, frameLen)
	out[0] = 0xFF
	out[1] = 0xF1 // MPEG-4 (ID=0), layer=00, protection_absent=1
	out[2] = ((profile & 0x03) << 6) | ((cfg.SampleRateIndex & 0x0F) << 2) | ((cfg.ChannelConfig >> 2) & 0x01)
	out[3] = ((cfg.ChannelConfig & 0x03) << 6) | byte((frameLen>>11)&0x03)
	out[4] = byte((frameLen >> 3) & 0xFF)
	out[5] = byte(((frameLen & 0x07) << 5) | 0x1F)
	out[6] = 0xFC
	copy(out[7:], sample)
	return out, nil
}

func hasADTSHeader(b []byte) bool {
	if len(b) < 7 || b[0] != 0xFF || (b[1]&0xF6) != 0xF0 {
		return false
	}
	frameLen := int(b[3]&0x03)<<11 | int(b[4])<<3 | int(b[5]>>5)
	return frameLen >= 7 && frameLen <= len(b)
}

func extractVideoNALs(sample []byte, preferredLengthSize int) ([][]byte, error) {
	// A 4-byte Annex-B start code (00 00 00 01) cannot be a valid 4-byte AVCC/HVCC
	// length prefix for real video frames (a 1-byte NAL would be invalid/empty),
	// whereas a 3-byte prefix (00 00 01 XX) IS a valid 4-byte AVCC length for any
	// NAL between 256 and 511 bytes. Therefore only short-circuit to Annex-B on a
	// 4-byte start code; otherwise try strict length-prefixed parsing first.
	if len(sample) >= 4 && sample[0] == 0 && sample[1] == 0 && sample[2] == 0 && sample[3] == 1 {
		if nals := splitAnnexBNALs(sample); len(nals) > 0 {
			return nals, nil
		}
	}

	if preferredLengthSize >= 1 && preferredLengthSize <= 4 {
		if nals, ok := splitLengthPrefixedNALs(sample, preferredLengthSize); ok {
			return nals, nil
		}
	}
	if preferredLengthSize != 4 {
		if nals, ok := splitLengthPrefixedNALs(sample, 4); ok {
			return nals, nil
		}
	}
	if hasAnnexBStartCode(sample) {
		if nals := splitAnnexBNALs(sample); len(nals) > 0 {
			return nals, nil
		}
	}
	return nil, fmt.Errorf("%w: unable to parse H.264/HEVC NAL units", ErrInvalidBitstream)
}

func splitLengthPrefixedNALs(sample []byte, nalLengthSize int) ([][]byte, bool) {
	pos := 0
	var nals [][]byte
	for pos < len(sample) {
		if pos+nalLengthSize > len(sample) {
			return nil, false
		}
		var n int
		switch nalLengthSize {
		case 1:
			n = int(sample[pos])
		case 2:
			n = int(binary.BigEndian.Uint16(sample[pos : pos+2]))
		case 3:
			n = int(sample[pos])<<16 | int(sample[pos+1])<<8 | int(sample[pos+2])
		case 4:
			n = int(binary.BigEndian.Uint32(sample[pos : pos+4]))
		default:
			return nil, false
		}
		pos += nalLengthSize
		if n <= 0 || pos+n > len(sample) {
			return nil, false
		}
		nals = append(nals, sample[pos:pos+n])
		pos += n
	}
	return nals, len(nals) > 0 && pos == len(sample)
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

func splitAnnexBNALs(sample []byte) [][]byte {
	var nals [][]byte
	pos, codeLen := findAnnexBStartCode(sample, 0)
	for pos >= 0 {
		nalStart := pos + codeLen
		nextPos, nextLen := findAnnexBStartCode(sample, nalStart)
		nalEnd := len(sample)
		if nextPos >= 0 {
			nalEnd = nextPos
			for nalEnd > nalStart && sample[nalEnd-1] == 0 {
				nalEnd--
			}
		}
		if nalEnd > nalStart {
			nals = append(nals, sample[nalStart:nalEnd])
		}
		pos, codeLen = nextPos, nextLen
	}
	return nals
}

func extractASC(data []byte) ([]byte, bool) {
	if len(data) < 2 {
		return nil, false
	}
	// Full esds box payload: 4-byte version/flags followed by ES_Descriptor tag 0x03.
	if len(data) >= 8 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 0 && data[4] == 0x03 {
		return parseESDSDescriptor(data[4:])
	}
	// Bare ES_Descriptor starting at tag 0x03.
	if len(data) >= 6 && data[0] == 0x03 {
		if asc, ok := parseESDSDescriptor(data); ok {
			return asc, true
		}
	}
	return data, true
}

func parseESDSDescriptor(b []byte) ([]byte, bool) {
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
		return nil, false
	}
	pos++
	esLen, ok := readLen()
	if !ok || pos+esLen > len(b) || esLen < 3 {
		return nil, false
	}
	esEnd := pos + esLen
	pos += 2 // ES_ID
	flags := b[pos]
	pos++
	if (flags & 0x80) != 0 { // streamDependenceFlag
		pos += 2
	}
	if (flags & 0x40) != 0 { // URL_Flag
		if pos >= esEnd {
			return nil, false
		}
		pos += 1 + int(b[pos])
	}
	if (flags & 0x20) != 0 { // OCRstreamFlag
		pos += 2
	}
	if pos >= esEnd {
		return nil, false
	}

	for pos < esEnd {
		tag := b[pos]
		pos++
		sz, ok := readLen()
		if !ok || pos+sz > esEnd {
			return nil, false
		}
		if tag != 0x04 { // DecoderConfigDescriptor
			pos += sz
			continue
		}
		dcEnd := pos + sz
		if sz < 13 {
			return nil, false
		}
		objType := b[pos]
		if objType != 0x40 && objType != 0x67 {
			return nil, false
		}
		pos += 13
		for pos < dcEnd {
			subTag := b[pos]
			pos++
			subLen, ok := readLen()
			if !ok || pos+subLen > dcEnd {
				return nil, false
			}
			if subTag == 0x05 { // DecoderSpecificInfo
				return b[pos : pos+subLen], true
			}
			pos += subLen
		}
	}
	return nil, false
}

func sampleRateToAACIndex(sr uint32) (uint8, bool) {
	for i, rate := range aacSampleRates {
		if rate == sr {
			return uint8(i), true
		}
	}
	return 0, false
}

func channelsToAACConfig(ch uint16) uint8 {
	if ch == 0 {
		return 2
	}
	if ch == 8 {
		return 7
	}
	if ch <= 6 {
		return uint8(ch)
	}
	return 2
}

type bitReader struct {
	data   []byte
	bitPos int
}

func (r *bitReader) readBits(n int) (uint32, bool) {
	if n <= 0 || n > 32 || r.bitPos+n > len(r.data)*8 {
		return 0, false
	}
	var out uint32
	for i := 0; i < n; i++ {
		byteIdx := r.bitPos >> 3
		bitIdx := 7 - (r.bitPos & 7)
		out = (out << 1) | uint32((r.data[byteIdx]>>bitIdx)&1)
		r.bitPos++
	}
	return out, true
}
