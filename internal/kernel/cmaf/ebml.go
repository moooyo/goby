package cmaf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"
)

const (
	mkvIDHeader              uint32 = 0x1A45DFA3
	mkvIDDocType             uint32 = 0x4282
	mkvIDSegment             uint32 = 0x18538067
	mkvIDSeekHead            uint32 = 0x114D9B74
	mkvIDSeek                uint32 = 0x4DBB
	mkvIDSeekID              uint32 = 0x53AB
	mkvIDSeekPosition        uint32 = 0x53AC
	mkvIDInfo                uint32 = 0x1549A966
	mkvIDTimestampScale      uint32 = 0x2AD7B1
	mkvIDDuration            uint32 = 0x4489
	mkvIDTracks              uint32 = 0x1654AE6B
	mkvIDTrackEntry          uint32 = 0xAE
	mkvIDTrackNumber         uint32 = 0xD7
	mkvIDTrackType           uint32 = 0x83
	mkvIDFlagDefault         uint32 = 0x88
	mkvIDFlagForced          uint32 = 0x55AA
	mkvIDDefaultDuration     uint32 = 0x23E383
	mkvIDTrackName           uint32 = 0x536E
	mkvIDLanguage            uint32 = 0x22B59C
	mkvIDLanguageBCP47       uint32 = 0x22B59D
	mkvIDCodecID             uint32 = 0x86
	mkvIDCodecPrivate        uint32 = 0x63A2
	mkvIDBlockAddMapping     uint32 = 0x41E4
	mkvIDBlockAddIDType      uint32 = 0x41E7
	mkvIDBlockAddIDExtraData uint32 = 0x41ED
	mkvIDContentEncodings    uint32 = 0x6D80
	mkvIDContentEncoding     uint32 = 0x6240
	mkvIDContentEncodingType uint32 = 0x5033
	mkvIDContentCompression  uint32 = 0x5034
	mkvIDContentEncryption   uint32 = 0x5035
	mkvIDContentCompAlgo     uint32 = 0x4254
	mkvIDContentCompSettings uint32 = 0x4255
	mkvIDVideo               uint32 = 0xE0
	mkvIDPixelWidth          uint32 = 0xB0
	mkvIDPixelHeight         uint32 = 0xBA
	mkvIDColour              uint32 = 0x55B0
	mkvIDMatrixCoeffs        uint32 = 0x55B1
	mkvIDColorRange          uint32 = 0x55B9
	mkvIDTransferChars       uint32 = 0x55BA
	mkvIDPrimaries           uint32 = 0x55BB
	mkvIDMaxCLL              uint32 = 0x55BC
	mkvIDMaxFALL             uint32 = 0x55BD
	mkvIDMasteringMetadata   uint32 = 0x55D0
	mkvIDPrimaryRX           uint32 = 0x55D1
	mkvIDPrimaryRY           uint32 = 0x55D2
	mkvIDPrimaryGX           uint32 = 0x55D3
	mkvIDPrimaryGY           uint32 = 0x55D4
	mkvIDPrimaryBX           uint32 = 0x55D5
	mkvIDPrimaryBY           uint32 = 0x55D6
	mkvIDWhitePointX         uint32 = 0x55D7
	mkvIDWhitePointY         uint32 = 0x55D8
	mkvIDLuminanceMax        uint32 = 0x55D9
	mkvIDLuminanceMin        uint32 = 0x55DA
	mkvIDAudio               uint32 = 0xE1
	mkvIDSamplingFreq        uint32 = 0xB5
	mkvIDOutputSamplingFreq  uint32 = 0x78B5
	mkvIDChannels            uint32 = 0x9F
	mkvIDBitDepth            uint32 = 0x6264
	mkvIDCues                uint32 = 0x1C53BB6B
	mkvIDCuePoint            uint32 = 0xBB
	mkvIDCueTime             uint32 = 0xB3
	mkvIDCueTrackPositions   uint32 = 0xB7
	mkvIDCueTrack            uint32 = 0xF7
	mkvIDCueClusterPosition  uint32 = 0xF1
	mkvIDCluster             uint32 = 0x1F43B675
	mkvIDClusterTimestamp    uint32 = 0xE7
	mkvIDSimpleBlock         uint32 = 0xA3
	mkvIDBlockGroup          uint32 = 0xA0
	mkvIDBlock               uint32 = 0xA1
	mkvIDBlockDuration       uint32 = 0x9B
	mkvIDReferenceBlock      uint32 = 0xFB
	mkvIDChapters            uint32 = 0x1043A770
	mkvIDAttachments         uint32 = 0x1941A469
	mkvIDTags                uint32 = 0x1254C367
	mkvIDVoid                uint32 = 0xEC
	mkvIDCRC32               uint32 = 0xBF
)

// MKVLacingMode identifies the Matroska block lacing mode (RFC 9559 Section 10.3).
type MKVLacingMode uint8

const (
	MKVLacingNone  MKVLacingMode = 0
	MKVLacingXiph  MKVLacingMode = 1
	MKVLacingFixed MKVLacingMode = 2
	MKVLacingEBML  MKVLacingMode = 3
)

// MKVDecodedBlock holds the parsed header and unlaced frame payloads of an MKV
// SimpleBlock (0xA3) or Block (0xA1).
type MKVDecodedBlock struct {
	TrackNumber uint64
	RelativeTS  int16
	Keyframe    bool
	Lacing      MKVLacingMode
	Frames      [][]byte
}

type mkvFrameSpan struct {
	off  int64
	size int
}

type mkvDecodedBlockSpans struct {
	trackNumber uint64
	relativeTS  int16
	keyframe    bool
	lacing      MKVLacingMode
	frames      []mkvFrameSpan
}

// SpanReaderAt is an optional io.ReaderAt extension implemented by read-only
// block caches (such as mediaplane.BlockReadAheadCache) to return an immutable
// borrowed byte slice covering [off, off+length) with zero allocation and zero copy
// when the span lies within a single cached block.
type SpanReaderAt interface {
	ReadSpan(off, length int64) ([]byte, error)
}

func borrowSpanAt(r io.ReaderAt, off, length int64) ([]byte, error) {
	if sr, ok := r.(SpanReaderAt); ok {
		buf, err := sr.ReadSpan(off, length)
		if err == nil && int64(len(buf)) == length {
			return buf, nil
		}
		if err != nil {
			return nil, err
		}
		return nil, io.ErrUnexpectedEOF
	}
	buf := make([]byte, length)
	if _, err := readFullAt(r, buf, off); err != nil {
		return nil, err
	}
	return buf, nil
}

func isMKVTopLevelID(id uint32) bool {
	switch id {
	case mkvIDCluster, mkvIDCues, mkvIDTags, mkvIDChapters, mkvIDAttachments, mkvIDSeekHead, mkvIDInfo, mkvIDTracks:
		return true
	}
	return false
}

// --- EBML VINT, scalar, and element header readers ---

func readEBMLID(data []byte, pos int) (id uint32, length int, ok bool) {
	if pos >= len(data) {
		return 0, 0, false
	}
	first := data[pos]
	if first == 0 {
		return 0, 0, false
	}
	mask := byte(0x80)
	length = 1
	for length <= 4 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 4 || pos+length > len(data) {
		return 0, 0, false
	}
	for i := range length {
		id = (id << 8) | uint32(data[pos+i])
	}
	return id, length, true
}

func readEBMLSize(data []byte, pos int) (size int64, length int, unknown bool, ok bool) {
	if pos >= len(data) {
		return 0, 0, false, false
	}
	first := data[pos]
	if first == 0 {
		return 0, 0, false, false
	}
	mask := byte(0x80)
	length = 1
	for length <= 8 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 || pos+length > len(data) {
		return 0, 0, false, false
	}
	val := uint64(first & (mask - 1))
	allOnes := uint64(mask - 1)
	for i := 1; i < length; i++ {
		val = (val << 8) | uint64(data[pos+i])
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return -1, length, true, true
	}
	if val > math.MaxInt64 {
		return 0, 0, false, false
	}
	return int64(val), length, false, true
}

func readEBMLHeader(data []byte, pos int) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	id, idLen, ok := readEBMLID(data, pos)
	if !ok {
		return 0, 0, 0, false, false
	}
	size, sizeLen, unknown, ok := readEBMLSize(data, pos+idLen)
	if !ok {
		return 0, 0, 0, false, false
	}
	return id, size, idLen + sizeLen, unknown, true
}

func readEBMLHeaderAt(r io.ReaderAt, limit int64, window []byte, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	if offset < 0 || offset >= limit {
		return 0, 0, 0, false, false
	}
	if len(window) > 0 && offset+16 <= int64(len(window)) {
		return readEBMLHeader(window, int(offset))
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, err := r.ReadAt(tmp[:rem], offset)
	if err != nil && n < 2 {
		return 0, 0, 0, false, false
	}
	return readEBMLHeader(tmp[:n], 0)
}

func readEBMLHeaderAtErr(r io.ReaderAt, limit, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool, err error) {
	if offset < 0 || offset >= limit {
		return 0, 0, 0, false, false, nil
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, rErr := r.ReadAt(tmp[:rem], offset)
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return 0, 0, 0, false, false, rErr
	}
	if n == 0 {
		if errors.Is(rErr, io.EOF) {
			return 0, 0, 0, false, false, io.ErrUnexpectedEOF
		}
		return 0, 0, 0, false, false, nil
	}
	id, size, hdrLen, unknown, ok = readEBMLHeader(tmp[:n], 0)
	if !ok && errors.Is(rErr, io.EOF) && int64(n) < rem {
		return 0, 0, 0, false, false, io.ErrUnexpectedEOF
	}
	return id, size, hdrLen, unknown, ok, nil
}

func readEBMLVINTFromByteReader(br io.ByteReader) (raw uint64, allOnes uint64, length int, ok bool, err error) {
	first, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, 0, false, nil
		}
		return 0, 0, 0, false, err
	}
	if first == 0 {
		return 0, 0, 0, false, nil
	}
	mask := byte(0x80)
	length = 1
	for length <= 8 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 {
		return 0, 0, 0, false, nil
	}
	raw = uint64(first & (mask - 1))
	allOnes = uint64(mask - 1)
	for i := 1; i < length; i++ {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, 0, 0, false, nil
			}
			return 0, 0, 0, false, err
		}
		raw = (raw << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	return raw, allOnes, length, true, nil
}

func readEBMLSizeFromByteReader(br io.ByteReader) (size int64, length int, unknown bool, ok bool, err error) {
	raw, allOnes, length, ok, err := readEBMLVINTFromByteReader(br)
	if err != nil || !ok {
		return 0, 0, false, false, err
	}
	if raw == allOnes {
		return -1, length, true, true, nil
	}
	if raw > math.MaxInt64 {
		return 0, 0, false, false, nil
	}
	return int64(raw), length, false, true, nil
}

func readEBMLSignedVINTFromByteReader(br io.ByteReader) (val int64, length int, ok bool, err error) {
	raw, _, length, ok, err := readEBMLVINTFromByteReader(br)
	if err != nil || !ok {
		return 0, 0, false, err
	}
	bias := (uint64(1) << (7*uint(length) - 1)) - 1
	return int64(raw) - int64(bias), length, true, nil
}

func walkEBML(data []byte, fn func(id uint32, payload []byte) bool) bool {
	pos := 0
	for pos < len(data) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(data, pos)
		if !ok || unknown || size < 0 || int64(pos+hdrLen)+size > int64(len(data)) {
			return false
		}
		payload := data[pos+hdrLen : pos+hdrLen+int(size)]
		if !fn(id, payload) {
			return false
		}
		pos += hdrLen + int(size)
	}
	return true
}

func ebmlUint(data []byte) (uint64, bool) {
	if len(data) > 8 {
		return 0, false
	}
	var v uint64
	for _, b := range data {
		v = (v << 8) | uint64(b)
	}
	return v, true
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

func appendEBMLID(dst []byte, id uint32) []byte {
	switch {
	case id <= 0xFF:
		return append(dst, byte(id))
	case id <= 0xFFFF:
		return append(dst, byte(id>>8), byte(id))
	case id <= 0xFFFFFF:
		return append(dst, byte(id>>16), byte(id>>8), byte(id))
	default:
		return append(dst, byte(id>>24), byte(id>>16), byte(id>>8), byte(id))
	}
}

func appendEBMLSize(dst []byte, size uint64) []byte {
	for n := uint(1); n <= 8; n++ {
		// Maximum representable known size in n bytes is (1 << (7*n)) - 2
		// (all-ones is reserved for unknown size).
		maxKnown := (uint64(1) << (7 * n)) - 2
		if size <= maxKnown {
			var tmp [8]byte
			for i := int(n) - 1; i >= 0; i-- {
				tmp[i] = byte(size & 0xFF)
				size >>= 8
			}
			tmp[0] |= byte(0x80) >> (n - 1)
			return append(dst, tmp[:n]...)
		}
	}
	// Fallback 8-byte unknown size marker if >= 2^56-1.
	return append(dst, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
}

func appendEBMLElement(dst []byte, id uint32, payload []byte) []byte {
	dst = appendEBMLID(dst, id)
	dst = appendEBMLSize(dst, uint64(len(payload)))
	return append(dst, payload...)
}

// --- Unified MKV Block & Lacing Decoders ---

type sliceByteReader struct {
	data []byte
	pos  int
}

func (s *sliceByteReader) ReadByte() (byte, error) {
	if s.pos >= len(s.data) {
		return 0, io.EOF
	}
	b := s.data[s.pos]
	s.pos++
	return b, nil
}

func buildMKVFrameSpans(baseOff int64, sizes []int64) []mkvFrameSpan {
	spans := make([]mkvFrameSpan, len(sizes))
	cur := baseOff
	for i, sz := range sizes {
		spans[i] = mkvFrameSpan{off: cur, size: int(sz)}
		cur += sz
	}
	return spans
}

func readLacingByte(br io.ByteReader, truncReason string) (byte, error) {
	b, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, ErrFallback{Reason: truncReason}
		}
		return 0, err
	}
	return b, nil
}

// decodeMKVLacingSpans parses all 4 Matroska block lacing modes (RFC 9559 Section 10.3)
// from br positioned immediately after the 3-byte block header (relative TS + flags).
func decodeMKVLacingSpans(lacing MKVLacingMode, dataOff, dataLen int64, br io.ByteReader) ([]mkvFrameSpan, error) {
	switch lacing {
	case MKVLacingNone:
		if dataLen < 0 || dataLen > math.MaxInt {
			return nil, ErrFallback{Reason: "mkv_block_too_large"}
		}
		return []mkvFrameSpan{{off: dataOff, size: int(dataLen)}}, nil

	case MKVLacingFixed:
		if dataLen <= 0 {
			return nil, ErrFallback{Reason: "mkv_truncated_fixed_lacing"}
		}
		cntByte, err := readLacingByte(br, "mkv_truncated_fixed_lacing")
		if err != nil {
			return nil, err
		}
		numFrames := int(cntByte) + 1
		rem := dataLen - 1
		if rem%int64(numFrames) != 0 {
			return nil, ErrFallback{Reason: "mkv_invalid_fixed_lacing"}
		}
		frameSize := rem / int64(numFrames)
		spans := make([]mkvFrameSpan, numFrames)
		cur := dataOff + 1
		for i := range numFrames {
			spans[i] = mkvFrameSpan{off: cur, size: int(frameSize)}
			cur += frameSize
		}
		return spans, nil

	case MKVLacingXiph:
		if dataLen <= 0 {
			return nil, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
		}
		cntByte, err := readLacingByte(br, "mkv_truncated_xiph_lacing")
		if err != nil {
			return nil, err
		}
		numFrames := int(cntByte) + 1
		lacingBytes := int64(1)
		sizes := make([]int64, numFrames)
		var totalPrefix int64
		for i := 0; i < numFrames-1; i++ {
			var sz int64
			for {
				b, err := readLacingByte(br, "mkv_truncated_xiph_lacing")
				if err != nil {
					return nil, err
				}
				lacingBytes++
				sz += int64(b)
				if b < 0xFF {
					break
				}
			}
			sizes[i] = sz
			totalPrefix += sz
		}
		rem := dataLen - lacingBytes
		if totalPrefix > rem {
			return nil, ErrFallback{Reason: "mkv_invalid_xiph_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		return buildMKVFrameSpans(dataOff+lacingBytes, sizes), nil

	case MKVLacingEBML:
		if dataLen <= 0 {
			return nil, ErrFallback{Reason: "mkv_truncated_ebml_lacing"}
		}
		cntByte, err := readLacingByte(br, "mkv_truncated_ebml_lacing")
		if err != nil {
			return nil, err
		}
		numFrames := int(cntByte) + 1
		lacingBytes := int64(1)
		sizes := make([]int64, numFrames)

		firstSz, nBytes, unk, ok, err := readEBMLSizeFromByteReader(br)
		if err != nil {
			return nil, err
		}
		if !ok || unk || firstSz < 0 {
			return nil, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		lacingBytes += int64(nBytes)
		sizes[0] = firstSz
		prevSz := firstSz
		totalPrefix := firstSz

		for i := 1; i < numFrames-1; i++ {
			delta, dBytes, ok, err := readEBMLSignedVINTFromByteReader(br)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
			}
			lacingBytes += int64(dBytes)
			curSz := prevSz + delta
			if curSz < 0 {
				return nil, ErrFallback{Reason: "mkv_negative_ebml_lacing_size"}
			}
			sizes[i] = curSz
			prevSz = curSz
			totalPrefix += curSz
		}
		rem := dataLen - lacingBytes
		if totalPrefix > rem {
			return nil, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		return buildMKVFrameSpans(dataOff+lacingBytes, sizes), nil

	default:
		return nil, ErrFallback{Reason: "mkv_unknown_lacing"}
	}
}

func decodeMKVBlockSpans(block []byte, blockOff int64, isSimpleBlock bool, targetTrackNum uint64) (mkvDecodedBlockSpans, bool, error) {
	tNum, tLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || tLen+3 > len(block) {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if targetTrackNum != 0 && uint64(tNum) != targetTrackNum {
		return mkvDecodedBlockSpans{}, false, nil
	}
	relTS := int16(binary.BigEndian.Uint16(block[tLen : tLen+2]))
	flags := block[tLen+2]
	lacing := MKVLacingMode((flags >> 1) & 0x03)
	keyframe := isSimpleBlock && (flags&0x80) != 0
	pos := tLen + 3

	var (
		spans []mkvFrameSpan
		err   error
	)
	if lacing == MKVLacingNone {
		spans = []mkvFrameSpan{{off: blockOff + int64(pos), size: len(block) - pos}}
	} else {
		sbr := sliceByteReader{data: block[pos:]}
		spans, err = decodeMKVLacingSpans(lacing, blockOff+int64(pos), int64(len(block)-pos), &sbr)
		if err != nil {
			return mkvDecodedBlockSpans{}, false, err
		}
	}
	return mkvDecodedBlockSpans{
		trackNumber: uint64(tNum),
		relativeTS:  relTS,
		keyframe:    keyframe,
		lacing:      lacing,
		frames:      spans,
	}, true, nil
}

// DecodeMKVBlock decodes an MKV SimpleBlock (0xA3) or Block (0xA1) payload,
// supporting all 4 Matroska lacing modes: None, Xiph, Fixed-size, and EBML signed-delta.
func DecodeMKVBlock(block []byte, isSimpleBlock bool) (MKVDecodedBlock, error) {
	blk, _, err := decodeMKVBlockSpans(block, 0, isSimpleBlock, 0)
	if err != nil {
		return MKVDecodedBlock{}, err
	}
	frames := make([][]byte, len(blk.frames))
	for i, sp := range blk.frames {
		frames[i] = block[sp.off : sp.off+int64(sp.size)]
	}
	return MKVDecodedBlock{
		TrackNumber: blk.trackNumber,
		RelativeTS:  blk.relativeTS,
		Keyframe:    blk.keyframe,
		Lacing:      blk.lacing,
		Frames:      frames,
	}, nil
}

func parseMKVBlockFrameSpansAt(r io.ReaderAt, blockOff, blockLen int64, isSimpleBlock bool, targetTrackNum uint64) (mkvDecodedBlockSpans, bool, error) {
	var hdr [16]byte
	hdrWant := min(blockLen, int64(len(hdr)))
	if hdrWant < 4 {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if _, err := readFullAt(r, hdr[:hdrWant], blockOff); err != nil {
		return mkvDecodedBlockSpans{}, false, err
	}
	tNum, tLen, unknown, ok := readEBMLSize(hdr[:hdrWant], 0)
	if !ok || unknown || tNum <= 0 || int64(tLen)+3 > blockLen {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if targetTrackNum != 0 && uint64(tNum) != targetTrackNum {
		return mkvDecodedBlockSpans{}, false, nil
	}

	relTS := int16(binary.BigEndian.Uint16(hdr[tLen : tLen+2]))
	flags := hdr[tLen+2]
	lacing := MKVLacingMode((flags >> 1) & 0x03)
	keyframe := isSimpleBlock && (flags&0x80) != 0
	pos := int64(tLen + 3)

	if lacing != MKVLacingNone && blockLen > MaxMKVBlockBytes {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_block_too_large"}
	}

	var br io.ByteReader
	if lacing != MKVLacingNone && pos < blockLen {
		if lacing == MKVLacingFixed && pos < hdrWant {
			sbr := sliceByteReader{data: hdr[pos:hdrWant]}
			br = &sbr
		} else {
			br = bufio.NewReaderSize(io.NewSectionReader(r, blockOff+pos, blockLen-pos), 256)
		}
	}
	spans, err := decodeMKVLacingSpans(lacing, blockOff+pos, blockLen-pos, br)
	if err != nil {
		return mkvDecodedBlockSpans{}, false, err
	}
	return mkvDecodedBlockSpans{
		trackNumber: uint64(tNum),
		relativeTS:  relTS,
		keyframe:    keyframe,
		lacing:      lacing,
		frames:      spans,
	}, true, nil
}

func decodeMKVBlockGroupSpans(buf []byte, groupOff int64, targetTrackNum uint64) (mkvDecodedBlockSpans, uint64, bool, error) {
	var (
		blockBuf []byte
		blockOff int64
		blockDur uint64
		hasRef   bool
	)
	pos := 0
	for pos < len(buf) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(buf, pos)
		if !ok || unknown || size < 0 || int64(pos+hdrLen)+size > int64(len(buf)) {
			break
		}
		pStart := pos + hdrLen
		bp := buf[pStart : pStart+int(size)]
		switch id {
		case mkvIDBlock:
			blockBuf = bp
			blockOff = groupOff + int64(pStart)
		case mkvIDBlockDuration:
			if v, ok := ebmlUint(bp); ok {
				blockDur = v
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		pos = pStart + int(size)
	}
	if len(blockBuf) == 0 {
		return mkvDecodedBlockSpans{}, 0, false, nil
	}
	blk, matched, err := decodeMKVBlockSpans(blockBuf, blockOff, false, targetTrackNum)
	if err != nil || !matched {
		return mkvDecodedBlockSpans{}, 0, false, err
	}
	blk.keyframe = !hasRef
	return blk, blockDur, true, nil
}

func parseMKVBlockGroupSpansAt(r io.ReaderAt, groupOff, groupLen int64, targetTrackNum uint64, strictTruncate bool) (mkvDecodedBlockSpans, uint64, bool, error) {
	var (
		blockOff int64
		blockLen int64
		hasBlock bool
		blockDur uint64
		hasRef   bool
	)
	end := groupOff + groupLen
	for off := groupOff; off < end; {
		id, size, hdrLen, unknown, ok, err := readEBMLHeaderAtErr(r, end, off)
		if err != nil {
			return mkvDecodedBlockSpans{}, 0, false, err
		}
		if !ok || unknown || size < 0 {
			break
		}
		pStart := off + int64(hdrLen)
		if pStart+size > end {
			if strictTruncate {
				return mkvDecodedBlockSpans{}, 0, false, io.ErrUnexpectedEOF
			}
			break
		}
		switch id {
		case mkvIDBlock:
			blockOff = pStart
			blockLen = size
			hasBlock = true
		case mkvIDBlockDuration:
			if size <= 8 {
				var dbuf [8]byte
				if _, err := readFullAt(r, dbuf[:size], pStart); err != nil {
					return mkvDecodedBlockSpans{}, 0, false, err
				}
				if v, ok := ebmlUint(dbuf[:size]); ok {
					blockDur = v
				}
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		off = pStart + size
	}
	if !hasBlock || blockLen == 0 {
		return mkvDecodedBlockSpans{}, 0, false, nil
	}
	blk, matched, err := parseMKVBlockFrameSpansAt(r, blockOff, blockLen, false, targetTrackNum)
	if err != nil || !matched {
		return mkvDecodedBlockSpans{}, 0, false, err
	}
	blk.keyframe = !hasRef
	return blk, blockDur, true, nil
}

// --- Unified MKV Cluster Span Walkers ---

type mkvClusterSpanCallback func(
	blk mkvDecodedBlockSpans,
	clusterTS int64,
	blockDur uint64,
	clusterOffset int64,
	spanBuf []byte,
	spanStart int64,
) (stop bool, err error)

// walkMKVClusterSpanRefs walks all Matroska Cluster blocks within [spanStart, spanEnd)
// without loading frame payloads on large (>8 MiB) clusters.
func walkMKVClusterSpanRefs(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset, fileSize int64,
	targetTrackNum uint64,
	onClusterTS func(clusterTS int64) bool,
	onBlock func(blk mkvDecodedBlockSpans, clusterTS int64, blockDur uint64, clusterOffset int64, spanBuf []byte, spanStart int64) (bool, error),
) (bool, error) {
	return walkMKVClusterSpanCore(r, spanStart, spanEnd, segEndOffset, fileSize, targetTrackNum, true, onClusterTS, onBlock)
}

// walkMKVClusterSpanForTrack walks Matroska Cluster blocks matching targetTrackNum
// (0 matches all tracks), slicing zero-copy from borrowed spans for <=8 MiB spans
// and reading only matched block payloads on larger clusters.
func walkMKVClusterSpanForTrack(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	targetTrackNum uint64,
	onClusterTS func(clusterTS int64) (stop bool),
	onBlock func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	return walkMKVClusterSpanCore(r, spanStart, spanEnd, segEndOffset, 0, targetTrackNum, false, onClusterTS,
		func(blk mkvDecodedBlockSpans, clusterTS int64, blockDur uint64, clusterOffset int64, spanBuf []byte, bufStart int64) (bool, error) {
			frames := make([][]byte, len(blk.frames))
			if spanBuf != nil {
				for i, sp := range blk.frames {
					rel := int(sp.off - bufStart)
					frames[i] = spanBuf[rel : rel+sp.size]
				}
			} else if len(blk.frames) > 0 {
				firstOff := blk.frames[0].off
				last := blk.frames[len(blk.frames)-1]
				totalLen := (last.off + int64(last.size)) - firstOff
				if totalLen > MaxMKVBlockBytes {
					return false, ErrFallback{Reason: "mkv_block_too_large"}
				}
				payload := make([]byte, totalLen)
				if totalLen > 0 {
					if _, err := readFullAt(r, payload, firstOff); err != nil {
						return false, err
					}
				}
				for i, sp := range blk.frames {
					rel := int(sp.off - firstOff)
					frames[i] = payload[rel : rel+sp.size]
				}
			}
			mat := MKVDecodedBlock{
				TrackNumber: blk.trackNumber,
				RelativeTS:  blk.relativeTS,
				Keyframe:    blk.keyframe,
				Lacing:      blk.lacing,
				Frames:      frames,
			}
			return onBlock(mat, clusterTS, blockDur, clusterOffset), nil
		},
	)
}

func walkMKVClusterSpanCore(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset, fileSize int64,
	targetTrackNum uint64,
	strictTruncate bool,
	onClusterTS func(clusterTS int64) bool,
	onBlock mkvClusterSpanCallback,
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	if spanLen > mkvClusterSingleReadCap {
		return walkMKVClusterSpanRefsStreaming(r, spanStart, spanEnd, fileSize, targetTrackNum, strictTruncate, onClusterTS, onBlock)
	}

	spanBuf, err := borrowSpanAt(r, spanStart, spanLen)
	if err != nil {
		return false, err
	}

	pos := 0
	for pos < len(spanBuf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(spanBuf, pos)
		if !ok {
			break
		}
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 && int64(pos+hdrLen)+elSize <= int64(len(spanBuf)) {
				pos += hdrLen + int(elSize)
				continue
			}
			break
		}
		clusterOffset := spanStart + int64(pos)
		pStart := pos + hdrLen
		var clusterPayload []byte
		if !unknown && elSize >= 0 {
			if elSize > MaxMKVClusterBytes {
				return false, ErrFallback{Reason: "mkv_cluster_too_large"}
			}
			if int64(pStart)+elSize > int64(len(spanBuf)) {
				streamEnd := min(segEndOffset, clusterOffset+int64(hdrLen)+elSize)
				return walkMKVClusterSpanRefsStreaming(r, clusterOffset, streamEnd, fileSize, targetTrackNum, strictTruncate, onClusterTS, onBlock)
			}
			clusterPayload = spanBuf[pStart : pStart+int(elSize)]
			pos = pStart + int(elSize)
		} else {
			clusterPayload = spanBuf[pStart:]
			pos = len(spanBuf)
		}
		stopped, err := walkMKVClusterPayloadRefs(clusterPayload, clusterOffset, clusterOffset+int64(hdrLen), spanBuf, spanStart, targetTrackNum, strictTruncate, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return false, nil
}

func walkMKVClusterPayloadRefs(
	payload []byte,
	clusterOffset, payloadBaseOff int64,
	spanBuf []byte,
	spanStart int64,
	targetTrackNum uint64,
	strictTruncate bool,
	onClusterTS func(int64) bool,
	onBlock mkvClusterSpanCallback,
) (bool, error) {
	var (
		clusterTS    int64
		hasClusterTS bool
	)
	for pos := 0; pos < len(payload); {
		id, elSize, hdrLen, unknown, ok := readEBMLHeader(payload, pos)
		if !ok || unknown || elSize < 0 || isMKVTopLevelID(id) {
			break
		}
		pStart := pos + hdrLen
		pEnd := pStart + int(elSize)
		if pEnd > len(payload) {
			if strictTruncate {
				return false, io.ErrUnexpectedEOF
			}
			break
		}
		childBuf := payload[pStart:pEnd]
		childOff := payloadBaseOff + int64(pStart)
		switch id {
		case mkvIDClusterTimestamp:
			if v, ok := ebmlUint(childBuf); ok && v <= math.MaxInt64 {
				clusterTS = int64(v)
				hasClusterTS = true
				if onClusterTS != nil && onClusterTS(clusterTS) {
					return true, nil
				}
			}
		case mkvIDSimpleBlock, mkvIDBlock:
			if hasClusterTS {
				blk, matched, err := decodeMKVBlockSpans(childBuf, childOff, id == mkvIDSimpleBlock, targetTrackNum)
				if err != nil {
					return false, err
				}
				if matched {
					stop, err := onBlock(blk, clusterTS, 0, clusterOffset, spanBuf, spanStart)
					if err != nil || stop {
						return stop, err
					}
				}
			}
		case mkvIDBlockGroup:
			if hasClusterTS {
				blk, blockDur, matched, err := decodeMKVBlockGroupSpans(childBuf, childOff, targetTrackNum)
				if err != nil {
					return false, err
				}
				if matched {
					stop, err := onBlock(blk, clusterTS, blockDur, clusterOffset, spanBuf, spanStart)
					if err != nil || stop {
						return stop, err
					}
				}
			}
		}
		pos = pEnd
	}
	return false, nil
}

func walkMKVClusterSpanRefsStreaming(
	r io.ReaderAt,
	spanStart, spanEnd, fileSize int64,
	targetTrackNum uint64,
	strictTruncate bool,
	onClusterTS func(int64) bool,
	onBlock mkvClusterSpanCallback,
) (bool, error) {
	if spanEnd <= spanStart {
		return false, nil
	}
	if fileSize > 0 && spanStart > fileSize {
		return false, io.ErrUnexpectedEOF
	}
	limit := spanEnd
	if fileSize > 0 && limit > fileSize {
		limit = fileSize
	}

	off := spanStart
	for off < limit {
		clusterOffset := off
		elID, elSize, hdrLen, unknown, ok, err := readEBMLHeaderAtErr(r, limit, off)
		if err != nil {
			return false, err
		}
		if !ok {
			break
		}
		off += int64(hdrLen)
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 {
				if off+elSize > limit {
					if strictTruncate {
						return false, io.ErrUnexpectedEOF
					}
					break
				}
				off += elSize
				continue
			}
			break
		}
		if !unknown && elSize > MaxMKVClusterBytes {
			return false, ErrFallback{Reason: "mkv_cluster_too_large"}
		}
		clusterEnd := limit
		if !unknown && elSize >= 0 {
			declaredEnd := off + elSize
			if fileSize > 0 && declaredEnd > fileSize {
				return false, io.ErrUnexpectedEOF
			}
			if declaredEnd < clusterEnd {
				clusterEnd = declaredEnd
			}
		}

		var (
			clusterTS    int64
			hasClusterTS bool
		)
		for off < clusterEnd {
			cid, csz, chl, cunk, ok, err := readEBMLHeaderAtErr(r, clusterEnd, off)
			if err != nil {
				return false, err
			}
			if !ok {
				if strictTruncate && !unknown {
					return false, io.ErrUnexpectedEOF
				}
				break
			}
			if isMKVTopLevelID(cid) {
				break
			}
			childPayloadOff := off + int64(chl)
			if cunk || csz < 0 {
				break
			}
			if childPayloadOff+csz > clusterEnd {
				if strictTruncate {
					return false, io.ErrUnexpectedEOF
				}
				break
			}

			switch cid {
			case mkvIDClusterTimestamp:
				if csz <= 8 {
					var tsBuf [8]byte
					if _, err := readFullAt(r, tsBuf[:csz], childPayloadOff); err != nil {
						return false, err
					}
					if v, ok := ebmlUint(tsBuf[:csz]); ok && v <= math.MaxInt64 {
						clusterTS = int64(v)
						hasClusterTS = true
						if onClusterTS != nil && onClusterTS(clusterTS) {
							return true, nil
						}
					}
				}
			case mkvIDSimpleBlock, mkvIDBlock:
				if hasClusterTS {
					blk, matched, err := parseMKVBlockFrameSpansAt(r, childPayloadOff, csz, cid == mkvIDSimpleBlock, targetTrackNum)
					if err != nil {
						return false, err
					}
					if matched {
						stop, err := onBlock(blk, clusterTS, 0, clusterOffset, nil, 0)
						if err != nil || stop {
							return stop, err
						}
					}
				}
			case mkvIDBlockGroup:
				if hasClusterTS {
					blk, blockDur, matched, err := parseMKVBlockGroupSpansAt(r, childPayloadOff, csz, targetTrackNum, strictTruncate)
					if err != nil {
						return false, err
					}
					if matched {
						stop, err := onBlock(blk, clusterTS, blockDur, clusterOffset, nil, 0)
						if err != nil || stop {
							return stop, err
						}
					}
				}
			}
			off = childPayloadOff + csz
		}
	}
	return false, nil
}
