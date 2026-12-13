package cmaf

import (
	"bufio"
	"encoding/binary"
	"io"
	"math"
	"sort"
)

const (
	mkvIDHeader              = 0x1A45DFA3
	mkvIDDocType             = 0x4282
	mkvIDSegment             = 0x18538067
	mkvIDSeekHead            = 0x114D9B74
	mkvIDSeek                = 0x4DBB
	mkvIDSeekID              = 0x53AB
	mkvIDSeekPosition        = 0x53AC
	mkvIDInfo                = 0x1549A966
	mkvIDTimestampScale      = 0x2AD7B1
	mkvIDDuration            = 0x4489
	mkvIDTracks              = 0x1654AE6B
	mkvIDTrackEntry          = 0xAE
	mkvIDTrackNumber         = 0xD7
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
	mkvIDContentEncodings    = 0x6D80
	mkvIDContentEncoding     = 0x6240
	mkvIDContentEncodingType = 0x5033
	mkvIDContentCompression  = 0x5034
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
	mkvIDCues                = 0x1C53BB6B
	mkvIDCuePoint            = 0xBB
	mkvIDCueTime             = 0xB3
	mkvIDCueTrackPositions   = 0xB7
	mkvIDCueTrack            = 0xF7
	mkvIDCueClusterPosition  = 0xF1
	mkvIDCluster             = 0x1F43B675
	mkvIDClusterTimestamp    = 0xE7
	mkvIDSimpleBlock         = 0xA3
	mkvIDBlockGroup          = 0xA0
	mkvIDBlock               = 0xA1
	mkvIDBlockDuration       = 0x9B
	mkvIDReferenceBlock      = 0xFB
	mkvIDChapters            = 0x1043A770
	mkvIDAttachments         = 0x1941A469
	mkvIDTags                = 0x1254C367
	mkvIDVoid                = 0xEC
	mkvIDCRC32               = 0xBF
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

type mkvCueEntry struct {
	cueTime       int64 // in TimestampScale units
	timeMS        int64 // in milliseconds
	clusterOffset int64 // absolute file offset of Cluster element
}

type mkvTrackInfo struct {
	cfg             TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool // true for A_AC3 / A_EAC3 without CodecPrivate
	codecID         string
	title           string
	cmafMuxable     bool
}

// DecodeMKVBlock decodes an MKV SimpleBlock (0xA3) or Block (0xA1) payload,
// supporting all 4 Matroska lacing modes: None, Xiph, Fixed-size, and EBML signed-delta.
func DecodeMKVBlock(block []byte, isSimpleBlock bool) (MKVDecodedBlock, error) {
	tNum, tLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || tLen+3 > len(block) {
		return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	relTS := int16(binary.BigEndian.Uint16(block[tLen : tLen+2]))
	flags := block[tLen+2]
	lacing := MKVLacingMode((flags >> 1) & 0x03)
	keyframe := isSimpleBlock && (flags&0x80) != 0

	pos := tLen + 3
	out := MKVDecodedBlock{
		TrackNumber: uint64(tNum),
		RelativeTS:  relTS,
		Keyframe:    keyframe,
		Lacing:      lacing,
	}

	switch lacing {
	case MKVLacingNone:
		out.Frames = [][]byte{block[pos:]}
		return out, nil

	case MKVLacingXiph:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		sizes := make([]int, numFrames)
		totalPrefix := 0
		for i := 0; i < numFrames-1; i++ {
			sz := 0
			for {
				if pos >= len(block) {
					return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
				}
				b := int(block[pos])
				pos++
				sz += b
				if b < 0xFF {
					break
				}
			}
			sizes[i] = sz
			totalPrefix += sz
		}
		rem := len(block) - pos
		if totalPrefix > rem {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_xiph_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		frames := make([][]byte, numFrames)
		for i, sz := range sizes {
			frames[i] = block[pos : pos+sz]
			pos += sz
		}
		out.Frames = frames
		return out, nil

	case MKVLacingFixed:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_fixed_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		rem := len(block) - pos
		if rem%numFrames != 0 {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_fixed_lacing"}
		}
		frameSize := rem / numFrames
		frames := make([][]byte, numFrames)
		for i := 0; i < numFrames; i++ {
			frames[i] = block[pos : pos+frameSize]
			pos += frameSize
		}
		out.Frames = frames
		return out, nil

	case MKVLacingEBML:
		if pos >= len(block) {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_truncated_ebml_lacing"}
		}
		numFrames := int(block[pos]) + 1
		pos++
		sizes := make([]int, numFrames)

		firstSz, nBytes, unk, ok := readEBMLSize(block, pos)
		if !ok || unk || firstSz < 0 {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		pos += nBytes
		sizes[0] = int(firstSz)
		prevSz := firstSz
		totalPrefix := int64(firstSz)

		for i := 1; i < numFrames-1; i++ {
			delta, dBytes, ok := readEBMLSignedVINT(block, pos)
			if !ok {
				return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
			}
			pos += dBytes
			curSz := prevSz + delta
			if curSz < 0 {
				return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_negative_ebml_lacing_size"}
			}
			sizes[i] = int(curSz)
			prevSz = curSz
			totalPrefix += curSz
		}

		rem := int64(len(block) - pos)
		if totalPrefix > rem {
			return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		sizes[numFrames-1] = int(rem - totalPrefix)
		frames := make([][]byte, numFrames)
		for i, sz := range sizes {
			frames[i] = block[pos : pos+sz]
			pos += sz
		}
		out.Frames = frames
		return out, nil

	default:
		return MKVDecodedBlock{}, ErrFallback{Reason: "mkv_unknown_lacing"}
	}
}

func readEBMLSignedVINT(data []byte, pos int) (val int64, length int, ok bool) {
	u, n, _, ok := readEBMLSize(data, pos)
	if !ok || n < 1 || n > 8 {
		return 0, 0, false
	}
	first := data[pos]
	mask := byte(0x80) >> (n - 1)
	raw := uint64(first & (mask - 1))
	for i := 1; i < n; i++ {
		raw = (raw << 8) | uint64(data[pos+i])
	}
	_ = u
	bias := (uint64(1) << (7*uint(n) - 1)) - 1
	return int64(raw) - int64(bias), n, true
}

type mkvRawVideoFrame struct {
	ptsMS int64
	ptsTS int64
	isKey bool
	data  []byte
}

type mkvRawAudioFrame struct {
	ptsNs int64
	ptsMS int64
	durNs int64
	data  []byte
}

type mkvVideoSliceState int

const (
	mkvVideoBeforeStart mkvVideoSliceState = iota
	mkvVideoCollecting
	mkvVideoDone
)

func readMKVTrackSegment(m *mkvMultiAudioIndex, durationMS int64, r io.ReaderAt, seg SegmentSpec, video, audio *mkvTrackInfo) ([]SegmentTrack, error) {
	if m == nil || len(m.cues) == 0 {
		return nil, ErrFallback{Reason: "mkv_not_indexed"}
	}

	startCue := 0
	if seg.StartCueIndex > 0 && seg.StartCueIndex < len(m.cues) {
		startCue = seg.StartCueIndex
	} else if seg.StartCueIndex == 0 && seg.EndCueIndex > 0 {
		startCue = 0
	} else {
		pos := sort.Search(len(m.cues), func(i int) bool {
			return m.cues[i].timeMS > seg.StartMS
		}) - 1
		if pos > 0 {
			startCue = pos
		}
	}

	isLastSeg := (seg.EndCueIndex > 0 && seg.EndCueIndex >= len(m.cues)) ||
		(seg.EndCueIndex == 0 && seg.EndMS >= durationMS)

	endCue := len(m.cues)
	if !isLastSeg {
		if seg.EndCueIndex > startCue && seg.EndCueIndex < len(m.cues) {
			endCue = seg.EndCueIndex
		} else {
			cand := sort.Search(len(m.cues), func(i int) bool {
				return m.cues[i].timeMS >= seg.EndMS
			})
			if cand <= startCue && startCue+1 < len(m.cues) {
				cand = startCue + 1
			}
			if cand < len(m.cues) {
				endCue = cand
			} else {
				isLastSeg = true
			}
		}
	}

	startClusterOffset := m.cues[startCue].clusterOffset
	endClusterOffset := m.segEndOffset
	if !isLastSeg && endCue < len(m.cues) {
		endClusterOffset = m.cues[endCue].clusterOffset
	}

	scanStartCue := startCue
	if audio != nil && scanStartCue > 0 {
		scanStartCue--
	}

	scanEndOffset := m.segEndOffset
	if !isLastSeg && endCue+1 < len(m.cues) {
		scanEndOffset = m.cues[endCue+1].clusterOffset
	}

	var videoFrames []mkvRawVideoFrame
	var audioFrames []mkvRawAudioFrame
	videoState := mkvVideoBeforeStart

	const postEndMarginMS = 2 * MillisecondsPerSecond

	onClusterTS := func(clusterTS int64) bool {
		return !isLastSeg && (video == nil || videoState == mkvVideoDone) &&
			mkvTimeToMS(clusterTS, m.timestampScale) > seg.EndMS+postEndMarginMS
	}
	onBlock := func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) bool {
		collectMKVBlockFrames(m.timestampScale, video, audio, blk, clusterTS, blockDur, clusterOffset, startClusterOffset, endClusterOffset, seg, isLastSeg, &videoState, &videoFrames, &audioFrames)
		return audio == nil && videoState == mkvVideoDone
	}

	for cueIdx := scanStartCue; cueIdx < len(m.cues); cueIdx++ {
		spanStart := m.cues[cueIdx].clusterOffset
		if spanStart >= scanEndOffset {
			break
		}
		spanEnd := m.segEndOffset
		if cueIdx+1 < len(m.cues) && m.cues[cueIdx+1].clusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].clusterOffset
		}
		if spanEnd > scanEndOffset {
			spanEnd = scanEndOffset
		}
		if spanEnd <= spanStart {
			continue
		}
		stopped, err := walkMKVClusterSpan(r, spanStart, spanEnd, m.segEndOffset, onClusterTS, onBlock)
		if err != nil {
			return nil, err
		}
		if stopped || (audio == nil && videoState == mkvVideoDone) {
			break
		}
	}

	tracks := make([]SegmentTrack, 0, 2)

	if video != nil && len(videoFrames) > 0 {
		vTrack, err := buildMKVVideoSegmentTrack(video, videoFrames, seg, isLastSeg, m.videoReorderShift)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, vTrack)
	}

	if audio != nil && len(audioFrames) > 0 {
		aTrack, err := buildMKVAudioSegmentTrack(audio, audioFrames)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, aTrack)
	}

	if len(tracks) == 0 {
		return nil, ErrFallback{Reason: "segment_empty"}
	}
	return tracks, nil
}

func decodeMKVBlockGroupPayload(buf []byte) (blk MKVDecodedBlock, blockDur uint64, hasBlock bool, err error) {
	var blockPayload []byte
	hasRef := false
	walkEBML(buf, func(bid uint32, bp []byte) bool {
		switch bid {
		case mkvIDBlock:
			blockPayload = bp
		case mkvIDBlockDuration:
			if v, ok := ebmlUint(bp); ok {
				blockDur = v
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		return true
	})
	if len(blockPayload) == 0 {
		return MKVDecodedBlock{}, 0, false, nil
	}
	blk, err = DecodeMKVBlock(blockPayload, false)
	if err != nil {
		return MKVDecodedBlock{}, 0, false, err
	}
	blk.Keyframe = !hasRef
	return blk, blockDur, true, nil
}

// SpanReaderAt is an optional io.ReaderAt extension implemented by read-only
// cluster caches (such as mediaplane.mkvClusterCache) to return an immutable
// borrowed byte slice covering [off, off+length) with zero allocation and zero copy.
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

// walkMKVClusterSpan walks all Matroska Cluster blocks within [spanStart, spanEnd).
// Spans <= mkvClusterSingleReadCap are read in a single ReaderAt call (or borrowed
// zero-copy via SpanReaderAt) to maximize MKV cluster LRU cache hit rate across
// video, audio, and subtitle readers.
// Larger spans (including >32 MiB 4K REMUX clusters) are streamed element-by-element.
func walkMKVClusterSpan(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset int64,
	onClusterTS func(clusterTS int64) (stop bool),
	onBlock func(blk MKVDecodedBlock, clusterTS int64, blockDur uint64, clusterOffset int64) (stop bool),
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	if spanLen > mkvClusterSingleReadCap {
		return walkMKVClusterSpanStreaming(r, spanStart, spanEnd, onClusterTS, onBlock)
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
				return walkMKVClusterSpanStreaming(r, clusterOffset, streamEnd, onClusterTS, onBlock)
			}
			clusterPayload = spanBuf[pStart : pStart+int(elSize)]
			pos = pStart + int(elSize)
		} else {
			clusterPayload = spanBuf[pStart:]
			pos = len(spanBuf)
		}
		stopped, err := walkMKVClusterPayload(clusterPayload, clusterOffset, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return false, nil
}

func walkMKVClusterPayload(
	payload []byte,
	clusterOffset int64,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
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
			break
		}
		stopped, err := dispatchMKVClusterChild(id, payload[pStart:pEnd], clusterOffset, &clusterTS, &hasClusterTS, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
		pos = pEnd
	}
	return false, nil
}

func walkMKVClusterSpanStreaming(
	r io.ReaderAt,
	spanStart, spanEnd int64,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	br := bufio.NewReaderSize(io.NewSectionReader(r, spanStart, spanLen), 256<<10)

	var (
		relOff         int64
		hasPending     bool
		pendingID      uint32
		pendingSize    int64
		pendingUnknown bool
		pendingOff     int64
	)
	for relOff < spanLen || hasPending {
		var (
			elID          uint32
			elSize        int64
			unknown       bool
			clusterOffset int64
		)
		if hasPending {
			elID, elSize, unknown, clusterOffset = pendingID, pendingSize, pendingUnknown, pendingOff
			hasPending = false
		} else {
			var hdrLen int
			var ok bool
			clusterOffset = spanStart + relOff
			elID, elSize, hdrLen, unknown, ok = readEBMLHeaderFromBufio(br)
			if !ok {
				break
			}
			relOff += int64(hdrLen)
		}
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 {
				if err := discardN(br, elSize); err != nil {
					break
				}
				relOff += elSize
				continue
			}
			break
		}
		if !unknown && elSize > MaxMKVClusterBytes {
			return false, ErrFallback{Reason: "mkv_cluster_too_large"}
		}

		var (
			consumed     int64
			clusterTS    int64
			hasClusterTS bool
		)
		for unknown || consumed < elSize {
			if relOff >= spanLen {
				break
			}
			childOff := spanStart + relOff
			cid, csz, chl, cunk, ok := readEBMLHeaderFromBufio(br)
			if !ok {
				break
			}
			relOff += int64(chl)
			if isMKVTopLevelID(cid) {
				hasPending, pendingID, pendingSize, pendingUnknown, pendingOff = true, cid, csz, cunk, childOff
				break
			}
			consumed += int64(chl)
			if cunk || csz < 0 || (!unknown && consumed+csz > elSize) {
				break
			}
			switch cid {
			case mkvIDClusterTimestamp, mkvIDSimpleBlock, mkvIDBlockGroup, mkvIDBlock:
				if csz > MaxMKVBlockBytes {
					return false, ErrFallback{Reason: "mkv_block_too_large"}
				}
				buf := make([]byte, csz)
				if _, err := io.ReadFull(br, buf); err != nil {
					return false, err
				}
				relOff += csz
				consumed += csz
				stopped, err := dispatchMKVClusterChild(cid, buf, clusterOffset, &clusterTS, &hasClusterTS, onClusterTS, onBlock)
				if err != nil || stopped {
					return stopped, err
				}
			default:
				if err := discardN(br, csz); err != nil {
					return false, err
				}
				relOff += csz
				consumed += csz
			}
		}
	}
	return false, nil
}

func dispatchMKVClusterChild(
	id uint32,
	buf []byte,
	clusterOffset int64,
	clusterTS *int64,
	hasClusterTS *bool,
	onClusterTS func(int64) bool,
	onBlock func(MKVDecodedBlock, int64, uint64, int64) bool,
) (bool, error) {
	switch id {
	case mkvIDClusterTimestamp:
		if v, ok := ebmlUint(buf); ok && v <= math.MaxInt64 {
			*clusterTS = int64(v)
			*hasClusterTS = true
			if onClusterTS != nil && onClusterTS(*clusterTS) {
				return true, nil
			}
		}
	case mkvIDSimpleBlock:
		if *hasClusterTS {
			blk, err := DecodeMKVBlock(buf, true)
			if err != nil {
				return false, err
			}
			if onBlock(blk, *clusterTS, 0, clusterOffset) {
				return true, nil
			}
		}
	case mkvIDBlockGroup:
		if *hasClusterTS {
			blk, blockDur, ok, err := decodeMKVBlockGroupPayload(buf)
			if err != nil {
				return false, err
			}
			if ok && onBlock(blk, *clusterTS, blockDur, clusterOffset) {
				return true, nil
			}
		}
	case mkvIDBlock:
		if *hasClusterTS {
			blk, err := DecodeMKVBlock(buf, false)
			if err != nil {
				return false, err
			}
			if onBlock(blk, *clusterTS, 0, clusterOffset) {
				return true, nil
			}
		}
	}
	return false, nil
}

func isMKVTopLevelID(id uint32) bool {
	switch id {
	case mkvIDCluster, mkvIDCues, mkvIDTags, mkvIDChapters, mkvIDAttachments, mkvIDSeekHead, mkvIDInfo, mkvIDTracks:
		return true
	}
	return false
}

func collectMKVBlockFrames(
	timestampScale uint64,
	video *mkvTrackInfo,
	audio *mkvTrackInfo,
	blk MKVDecodedBlock,
	clusterTS int64,
	blockDur uint64,
	clusterOffset int64,
	startClusterOffset int64,
	endClusterOffset int64,
	seg SegmentSpec,
	isLastSeg bool,
	videoState *mkvVideoSliceState,
	videoOut *[]mkvRawVideoFrame,
	audioOut *[]mkvRawAudioFrame,
) {
	blockTS := clusterTS + int64(blk.RelativeTS)

	if video != nil && blk.TrackNumber == video.trackNumber {
		// Slice video by GOP / decode-order cluster boundaries rather than PTS
		// window filtering so open-GOP leading B-frames and boundary frames keep
		// their decode references intact.
		if *videoState == mkvVideoDone || clusterOffset < startClusterOffset {
			return
		}
		vTS := int64(video.cfg.Timescale)
		frameDurNs := int64(video.defaultDurNs)
		if blockDur > 0 && len(blk.Frames) > 0 {
			frameDurNs = int64(blockDur*timestampScale) / int64(len(blk.Frames))
		}
		baseNs := blockTS * int64(timestampScale)
		for i, frame := range blk.Frames {
			isKey := blk.Keyframe && i == 0
			if *videoState == mkvVideoBeforeStart {
				if !isKey {
					continue
				}
				*videoState = mkvVideoCollecting
			} else if !isLastSeg && clusterOffset >= endClusterOffset && isKey {
				*videoState = mkvVideoDone
				return
			}
			ptsNs := baseNs + int64(i)*frameDurNs
			ptsMS := nsToMS(ptsNs)
			*videoOut = append(*videoOut, mkvRawVideoFrame{
				ptsMS: ptsMS,
				ptsTS: RescaleInt64(ptsNs, vTS, 1_000_000_000),
				isKey: isKey,
				data:  frame,
			})
		}
		return
	}

	if audio != nil && blk.TrackNumber == audio.trackNumber {
		baseNs := blockTS * int64(timestampScale)
		defaultFrameDurNs := inferMKVAudioFrameDurationNs(audio, blockDur, timestampScale, len(blk.Frames))
		curNs := baseNs
		for _, frame := range blk.Frames {
			fDurNs := defaultFrameDurNs
			if audio.cfg.Codec == CodecOpus && blockDur == 0 {
				if opusNs := opusPacketDurationNs(frame); opusNs > 0 {
					fDurNs = opusNs
				}
			}
			ptsMS := nsToMS(curNs)
			if ptsMS >= seg.StartMS && (isLastSeg || ptsMS < seg.EndMS) {
				*audioOut = append(*audioOut, mkvRawAudioFrame{
					ptsNs: curNs,
					ptsMS: ptsMS,
					durNs: fDurNs,
					data:  frame,
				})
			}
			curNs += fDurNs
		}
	}
}

func inferMKVAudioFrameDurationNs(audio *mkvTrackInfo, blockDur, timestampScale uint64, numFrames int) int64 {
	if blockDur > 0 && numFrames > 0 {
		return int64(blockDur*timestampScale) / int64(numFrames)
	}
	if audio.defaultDurNs > 0 {
		return int64(audio.defaultDurNs)
	}
	sr := int64(audio.cfg.SampleRate)
	if sr <= 0 {
		sr = 48000
	}
	switch audio.cfg.Codec {
	case CodecAAC:
		return RescaleInt64(1024, 1_000_000_000, sr)
	case CodecOpus:
		return 20_000_000
	case CodecAC3, CodecEAC3:
		return RescaleInt64(1536, 1_000_000_000, sr)
	case CodecFLAC:
		return RescaleInt64(4096, 1_000_000_000, sr)
	default:
		return RescaleInt64(1024, 1_000_000_000, sr)
	}
}

func opusPacketDurationNs(pkt []byte) int64 {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	config := toc >> 3
	code := toc & 0x03

	var frameNs int64
	switch {
	case config < 12:
		switch config & 0x03 {
		case 0:
			frameNs = 10_000_000
		case 1:
			frameNs = 20_000_000
		case 2:
			frameNs = 40_000_000
		case 3:
			frameNs = 60_000_000
		}
	case config < 16:
		if (config & 0x01) == 0 {
			frameNs = 10_000_000
		} else {
			frameNs = 20_000_000
		}
	default:
		switch config & 0x03 {
		case 0:
			frameNs = 2_500_000
		case 1:
			frameNs = 5_000_000
		case 2:
			frameNs = 10_000_000
		case 3:
			frameNs = 20_000_000
		}
	}

	var frameCount int64
	switch code {
	case 0:
		frameCount = 1
	case 1, 2:
		frameCount = 2
	case 3:
		if len(pkt) < 2 {
			return 0
		}
		frameCount = int64(pkt[1] & 0x3F)
		if frameCount == 0 {
			return 0
		}
	}
	return frameNs * frameCount
}

// computeMKVGOPReorder ranks decode-order PTS values in a single GOP to compute
// raw monotonically sorted DTS values (optional dst), maximum B-frame reorder
// displacement in frames, and maximum DTS-minus-PTS shift in timescale units.
func computeMKVGOPReorder(pts []int64, rawDTSDst []int64) (maxReorder int, maxShift int64) {
	n := len(pts)
	ordered := true
	for i := 1; i < n; i++ {
		if pts[i] < pts[i-1] {
			ordered = false
			break
		}
	}
	if ordered {
		if rawDTSDst != nil {
			copy(rawDTSDst, pts)
		}
		return 0, 0
	}
	type ptsRank struct {
		pts     int64
		origIdx int
	}
	ranked := make([]ptsRank, n)
	for i, p := range pts {
		ranked[i] = ptsRank{pts: p, origIdx: i}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].pts < ranked[j].pts })
	for r, pr := range ranked {
		disp := r - pr.origIdx
		if disp < 0 {
			disp = -disp
		}
		if disp > maxReorder {
			maxReorder = disp
		}
		d := ranked[r].pts
		if rawDTSDst != nil {
			rawDTSDst[r] = d
		}
		if d-pts[r] > maxShift {
			maxShift = d - pts[r]
		}
	}
	return maxReorder, maxShift
}

func buildMKVVideoSegmentTrack(video *mkvTrackInfo, frames []mkvRawVideoFrame, seg SegmentSpec, isLastSeg bool, globalReorderShift int64) (SegmentTrack, error) {
	n := len(frames)
	vTS := int64(video.cfg.Timescale)
	defaultDurTS := uint32(0)
	if video.defaultDurNs > 0 {
		defaultDurTS = uint32(RescaleInt64(int64(video.defaultDurNs), vTS, 1_000_000_000))
	}

	type gopRange struct{ start, end int }
	var gops []gopRange
	gStart := 0
	for i := 1; i < n; i++ {
		if frames[i].isKey {
			gops = append(gops, gopRange{gStart, i})
			gStart = i
		}
	}
	gops = append(gops, gopRange{gStart, n})

	pts := make([]int64, n)
	for i, f := range frames {
		pts[i] = max(int64(0), f.ptsTS)
	}

	rawDTS := make([]int64, n)
	var segReorderShift int64
	for _, g := range gops {
		maxReorder, gopShift := computeMKVGOPReorder(pts[g.start:g.end], rawDTS[g.start:g.end])
		if maxReorder > MaxMKVReorderDepth {
			return SegmentTrack{}, ErrFallback{Reason: "mkv_bframe_reorder"}
		}
		if gopShift > segReorderShift {
			segReorderShift = gopShift
		}
	}

	// Use the global full-file reorder shift across every segment so segments with
	// varying B-frame pyramid depths share one consistent DTS shift and never produce
	// cross-segment tfdt overlaps.
	effectiveShift := max(globalReorderShift, segReorderShift)

	// Shift DTS earlier by effectiveShift so DTS <= PTS (CTS >= 0) holds for every
	// frame without negative trun composition offsets or edit lists, clamping near
	// zero only when a leading GOP's shifted DTS would become negative.
	dts := make([]int64, n)
	cts := make([]int32, n)
	for i := 0; i < n; i++ {
		d := rawDTS[i] - effectiveShift
		if i == 0 {
			if d < 0 {
				d = 0
			}
		} else if d <= dts[i-1] {
			if dts[i-1]+1 <= pts[i] {
				d = dts[i-1] + 1
			} else {
				d = pts[i]
			}
		}
		if d > pts[i] {
			d = pts[i]
		}
		dts[i] = d
		cts[i] = int32(pts[i] - d)
	}

	dur := make([]uint32, n)
	segEndTS := RescaleInt64(seg.EndMS, vTS, MillisecondsPerSecond)
	for i := 0; i < n; i++ {
		if i+1 < n && dts[i+1] > dts[i] {
			dur[i] = uint32(dts[i+1] - dts[i])
		} else if i == n-1 {
			if effectiveShift > 0 {
				if !isLastSeg && segEndTS-effectiveShift > dts[i] && (defaultDurTS == 0 || segEndTS-effectiveShift-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else if !isLastSeg && segEndTS-effectiveShift > dts[i] {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else {
					dur[i] = 1
				}
			} else {
				if !isLastSeg && segEndTS > dts[i] && (defaultDurTS == 0 || segEndTS-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else {
					dur[i] = 1
				}
			}
		} else if defaultDurTS > 0 {
			dur[i] = defaultDurTS
		} else if i > 0 && dur[i-1] > 0 {
			dur[i] = dur[i-1]
		} else {
			dur[i] = 1
		}
	}

	samples := make([]Sample, n)
	for i, f := range frames {
		norm, err := NormalizeSample(video.cfg, f.data)
		if err != nil {
			return SegmentTrack{}, err
		}
		samples[i] = Sample{
			Data:      norm,
			Duration:  dur[i],
			CTSOffset: cts[i],
			IsSync:    f.isKey,
		}
	}

	baseDTS := dts[0]
	if baseDTS < 0 {
		baseDTS = 0
	}
	return SegmentTrack{
		TrackID:             video.cfg.TrackID,
		Codec:               video.cfg.Codec,
		BaseMediaDecodeTime: uint64(baseDTS),
		Samples:             samples,
	}, nil
}

func buildMKVAudioSegmentTrack(audio *mkvTrackInfo, frames []mkvRawAudioFrame) (SegmentTrack, error) {
	n := len(frames)
	aTS := int64(audio.cfg.Timescale)

	timestamps := make([]int64, n)
	for i, f := range frames {
		timestamps[i] = RescaleInt64(f.ptsNs, aTS, 1_000_000_000)
		if timestamps[i] < 0 {
			timestamps[i] = 0
		}
	}

	samples := make([]Sample, n)
	for i, f := range frames {
		norm, err := NormalizeSample(audio.cfg, f.data)
		if err != nil {
			return SegmentTrack{}, err
		}
		var dur uint32
		if i+1 < n && timestamps[i+1] > timestamps[i] {
			dur = uint32(timestamps[i+1] - timestamps[i])
		} else if f.durNs > 0 {
			dur = uint32(RescaleInt64(f.durNs, aTS, 1_000_000_000))
		}
		if dur == 0 {
			if i > 0 && samples[i-1].Duration > 0 {
				dur = samples[i-1].Duration
			} else {
				dur = 1024
			}
		}
		samples[i] = Sample{
			Data:     norm,
			Duration: dur,
			IsSync:   true,
		}
	}

	return SegmentTrack{
		TrackID:             audio.cfg.TrackID,
		Codec:               audio.cfg.Codec,
		BaseMediaDecodeTime: uint64(timestamps[0]),
		Samples:             samples,
	}, nil
}

func mkvTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return RescaleInt64(mkvTime, int64(timestampScale), 1_000_000)
}

func mkvTimeToTimescale(mkvTime int64, timestampScale uint64, timescale int64) int64 {
	return RescaleInt64(mkvTime*int64(timestampScale), timescale, 1_000_000_000)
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
	for i := 0; i < length; i++ {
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

func readEBMLHeaderFromBufio(br *bufio.Reader) (id uint32, size int64, hdrLen int, unknown bool, ok bool) {
	b0, err := br.ReadByte()
	if err != nil || b0 == 0 {
		return 0, 0, 0, false, false
	}
	mask := byte(0x80)
	idLen := 1
	for idLen <= 4 && (b0&mask) == 0 {
		mask >>= 1
		idLen++
	}
	if idLen > 4 {
		return 0, 0, 0, false, false
	}
	id = uint32(b0)
	for i := 1; i < idLen; i++ {
		b, err := br.ReadByte()
		if err != nil {
			return 0, 0, 0, false, false
		}
		id = (id << 8) | uint32(b)
	}

	s0, err := br.ReadByte()
	if err != nil || s0 == 0 {
		return 0, 0, 0, false, false
	}
	smask := byte(0x80)
	sizeLen := 1
	for sizeLen <= 8 && (s0&smask) == 0 {
		smask >>= 1
		sizeLen++
	}
	if sizeLen > 8 {
		return 0, 0, 0, false, false
	}
	val := uint64(s0 & (smask - 1))
	allOnes := uint64(smask - 1)
	for i := 1; i < sizeLen; i++ {
		b, err := br.ReadByte()
		if err != nil {
			return 0, 0, 0, false, false
		}
		val = (val << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return id, -1, idLen + sizeLen, true, true
	}
	if val > math.MaxInt64 {
		return 0, 0, 0, false, false
	}
	return id, int64(val), idLen + sizeLen, false, true
}

func discardN(br *bufio.Reader, n int64) error {
	if n <= 0 {
		return nil
	}
	_, err := io.CopyN(io.Discard, br, n)
	return err
}
