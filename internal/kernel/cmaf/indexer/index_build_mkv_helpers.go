package indexer

import (
	"encoding/binary"
	"io"
	"math"
)

const (
	mkvIDHeader              = 0x1A45DFA3
	mkvIDDocType             = 0x4282
	mkvIDSeek                = 0x4DBB
	mkvIDSeekID              = 0x53AB
	mkvIDSeekPosition        = 0x53AC
	mkvIDTimestampScale      = 0x2AD7B1
	mkvIDDuration            = 0x4489
	mkvIDTrackType           = 0x83
	mkvIDFlagDefault         = 0x88
	mkvIDFlagForced          = 0x55AA
	mkvIDDefaultDuration     = 0x23E383
	mkvIDTrackName           = 0x536E
	mkvIDLanguage            = 0x22B59C
	mkvIDLanguageBCP47       = 0x22B59D
	mkvIDCodecID             = 0x86
	mkvIDCodecPrivate        = 0x63A2
	mkvIDBlockAddMapping     = 0x41E4
	mkvIDBlockAddIDType      = 0x41E7
	mkvIDBlockAddIDExtraData = 0x41ED
	mkvIDContentEncryption   = 0x5035
	mkvIDVideo               = 0xE0
	mkvIDPixelWidth          = 0xB0
	mkvIDPixelHeight         = 0xBA
	mkvIDColour              = 0x55B0
	mkvIDMatrixCoeffs        = 0x55B1
	mkvIDColorRange          = 0x55B9
	mkvIDTransferChars       = 0x55BA
	mkvIDPrimaries           = 0x55BB
	mkvIDMaxCLL              = 0x55BC
	mkvIDMaxFALL             = 0x55BD
	mkvIDMasteringMetadata   = 0x55D0
	mkvIDPrimaryRX           = 0x55D1
	mkvIDPrimaryRY           = 0x55D2
	mkvIDPrimaryGX           = 0x55D3
	mkvIDPrimaryGY           = 0x55D4
	mkvIDPrimaryBX           = 0x55D5
	mkvIDPrimaryBY           = 0x55D6
	mkvIDWhitePointX         = 0x55D7
	mkvIDWhitePointY         = 0x55D8
	mkvIDLuminanceMax        = 0x55D9
	mkvIDLuminanceMin        = 0x55DA
	mkvIDAudio               = 0xE1
	mkvIDSamplingFreq        = 0xB5
	mkvIDOutputSamplingFreq  = 0x78B5
	mkvIDChannels            = 0x9F
	mkvIDBitDepth            = 0x6264
	mkvIDCuePoint            = 0xBB
	mkvIDCueTime             = 0xB3
	mkvIDCueTrackPositions   = 0xB7
	mkvIDCueTrack            = 0xF7
	mkvIDCueClusterPosition  = 0xF1
)

func mkvTimeToTimescale(mkvTime int64, timestampScale uint64, timescale int64) int64 {
	return RescaleInt64(mkvTime*int64(timestampScale), timescale, 1_000_000_000)
}

func readWindowOrReader(r io.ReaderAt, window []byte, offset, size, maxCap int64) ([]byte, bool) {
	if size < 0 || size > maxCap {
		return nil, false
	}
	if len(window) > 0 && offset >= 0 && offset+size <= int64(len(window)) {
		return window[offset : offset+size], true
	}
	out := make([]byte, size)
	if _, err := readFullAt(r, out, offset); err != nil {
		return nil, false
	}
	return out, true
}

func readEBMLElementPayloadAt(r io.ReaderAt, limit, offset int64, expectedID uint32, maxCap int64) ([]byte, error) {
	if offset < 0 || offset >= limit {
		return nil, ErrFallback{Reason: "mkv_seek_out_of_range"}
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return nil, ErrFallback{Reason: "mkv_seek_read_failed"}
	}
	id, size, hdrLen, unknown, ok := readEBMLHeader(tmp[:n], 0)
	if !ok || id != expectedID || unknown || size < 0 {
		return nil, ErrFallback{Reason: "mkv_seek_mismatch"}
	}
	if size > maxCap {
		if expectedID == mkvIDCues {
			return nil, ErrFallback{Reason: "mkv_cues_too_large"}
		}
		return nil, ErrFallback{Reason: "mkv_element_too_large"}
	}
	if offset+int64(hdrLen)+size > limit {
		return nil, ErrFallback{Reason: "mkv_seek_truncated"}
	}
	out := make([]byte, size)
	if _, err := readFullAt(r, out, offset+int64(hdrLen)); err != nil {
		return nil, ErrFallback{Reason: "mkv_seek_read_failed"}
	}
	return out, nil
}

func ebmlFloat(data []byte) (float64, bool) {
	switch len(data) {
	case 0:
		return 0, true
	case 4:
		return float64(math.Float32frombits(binary.BigEndian.Uint32(data))), true
	case 8:
		return math.Float64frombits(binary.BigEndian.Uint64(data)), true
	default:
		return 0, false
	}
}

// BuildIndexBlob parses an MP4/MOV or MKV/WebM container on demand in pure Go
// and serializes the resulting MultiAudioIndex (with prebuilt init segments)
// into a binary goby.idx.v2 blob for persistent caching.
func BuildIndexBlob(r io.ReaderAt, size int64, videoTrackIdx int, audioTrackIdxs []int, sourceMtimeNS int64) ([]byte, error) {
	idx, prebuilt, err := BuildMultiAudioIndex(r, size, videoTrackIdx, audioTrackIdxs)
	if err != nil {
		return nil, err
	}
	return MarshalMultiAudioIndex(idx, sourceMtimeNS, IndexEncodeOptions{
		IncludePrebuiltInits: true,
		PrebuiltInits:        prebuilt,
	})
}

type cmafBitReader struct {
	data []byte
	pos  int // bit offset
}

func (r *cmafBitReader) readBits(n int) (uint32, bool) {
	if n < 0 || n > 32 || r.pos+n > len(r.data)*8 {
		return 0, false
	}
	var out uint32
	for range n {
		b := r.data[r.pos>>3]
		bit := (b >> uint(7-(r.pos&7))) & 1
		out = (out << 1) | uint32(bit)
		r.pos++
	}
	return out, true
}

func (r *cmafBitReader) skipBits(n int) bool {
	if n < 0 || r.pos+n > len(r.data)*8 {
		return false
	}
	r.pos += n
	return true
}

var aacSampleRateTable = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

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

var ac3SampleRateTable = [...]uint32{48000, 44100, 32000}

var ac3ChannelCounts = [...]uint16{2, 1, 2, 3, 3, 4, 4, 5}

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
	br := cmafBitReader{data: frame[6:]}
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

func synthesizeDEC3FromFrame(frame []byte) (dec3 []byte, sampleRate uint32, channels uint16, err error) {
	if len(frame) < 8 || frame[0] != 0x0B || frame[1] != 0x77 {
		return nil, 0, 0, ErrFallback{Reason: "eac3_invalid_syncframe"}
	}
	br := cmafBitReader{data: frame[2:]}
	strmtyp, ok1 := br.readBits(2)
	_, ok2 := br.readBits(3)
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
	b01 := uint16(dataRateKbps) << 3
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
