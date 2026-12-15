package indexer

import (
	"encoding/binary"
	"hash/crc32"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

// Type aliases to exported cmaf domain types.
type (
	Codec           = cmaf.Codec
	ColorInfo       = cmaf.ColorInfo
	ErrFallback     = cmaf.ErrFallback
	Keyframe        = cmaf.Keyframe
	MKVDecodedBlock = cmaf.MKVDecodedBlock
	MultiAudioTrack = cmaf.MultiAudioTrack
	PrebuiltInits   = cmaf.PrebuiltInits
	SubtitleTrack   = cmaf.SubtitleTrack
	TrackConfig     = cmaf.TrackConfig
)

const (
	CodecH264   = cmaf.CodecH264
	CodecHEVC   = cmaf.CodecHEVC
	CodecAV1    = cmaf.CodecAV1
	CodecAAC    = cmaf.CodecAAC
	CodecOpus   = cmaf.CodecOpus
	CodecFLAC   = cmaf.CodecFLAC
	CodecAC3    = cmaf.CodecAC3
	CodecEAC3   = cmaf.CodecEAC3
	CodecDTS    = cmaf.CodecDTS
	CodecTrueHD = cmaf.CodecTrueHD
	CodecMP3    = cmaf.CodecMP3
	CodecMP2    = cmaf.CodecMP2
	CodecVorbis = cmaf.CodecVorbis
	CodecPCM    = cmaf.CodecPCM
	CodecOther  = cmaf.CodecOther

	IndexFormatVersion       = cmaf.IndexFormatVersion
	IndexFlagPrebuiltInits   = cmaf.IndexFlagPrebuiltInits
	MaxIndexMemoryBytes      = cmaf.MaxIndexMemoryBytes
	MaxMP4MoovBytes          = cmaf.MaxMP4MoovBytes
	MaxMKVHeaderElementBytes = cmaf.MaxMKVHeaderElementBytes
	MaxMKVCuesBytes          = cmaf.MaxMKVCuesBytes
	MaxMKVReorderDepth       = cmaf.MaxMKVReorderDepth
	MKVTrailingCuesScanBytes = cmaf.MKVTrailingCuesScanBytes
	MillisecondsPerSecond    = cmaf.MillisecondsPerSecond

	indexHeaderSize             = 64
	indexTOCEntrySize           = 16
	indexKnownFlagsMask         = cmaf.IndexFlagPrebuiltInits | cmaf.IndexFlagScannedMKVCues
	indexMaxAudioTracks         = 64
	indexMaxSubtitleTracks      = 128
	indexMaxKeyframes           = 500_000
	indexMaxMKVCues             = 500_000
	indexMaxInitBytes           = 2 << 20
	indexMaxCodecConfig         = 1 << 20
	indexContainerMP4     uint8 = 1
	indexContainerMKV     uint8 = 2
	indexSectionSummary   uint16 = 1
	indexSectionContainerTables uint16 = 2
	indexCodecRaw         uint8 = 0
	indexCodecDeflate     uint8 = 1

	mkvIDSegment             = 0x18538067
	mkvIDSeekHead            = 0x114D9B74
	mkvIDInfo                = 0x1549A966
	mkvIDTracks              = 0x1654AE6B
	mkvIDTrackEntry          = 0xAE
	mkvIDTrackNumber         = 0xD7
	mkvIDContentEncodings    = 0x6D80
	mkvIDContentEncoding     = 0x6240
	mkvIDContentEncodingType = 0x5033
	mkvIDContentCompression  = 0x5034
	mkvIDCues                = 0x1C53BB6B
	mkvIDCluster             = 0x1F43B675
	mkvIDSimpleBlock         = 0xA3
	mkvIDBlockGroup          = 0xA0
	mkvIDBlock               = 0xA1
)

var (
	ErrInvalidIndexBlob = cmaf.ErrInvalidIndexBlob
	indexMagicBytes     = [4]byte{'G', 'B', 'I', 'X'}
	castagnoliTable     = crc32.MakeTable(crc32.Castagnoli)

	BuildDFLaPayload    = cmaf.BuildDFLaPayload
	OpusHeadToDOps      = cmaf.OpusHeadToDOps
	RescaleInt64        = cmaf.RescaleInt64
	DecodeMKVBlock      = cmaf.DecodeMKVBlock
	readFullAt          = cmaf.ReadFullAt
	parseESDSFullBox    = cmaf.ParseESDSFullBox
	parseFLACMetadata   = cmaf.ParseFLACMetadata
	normalizeISO639Lang = cmaf.NormalizeISO639Lang
	readEBMLHeader      = cmaf.ReadEBMLHeader
	readEBMLHeaderAt    = cmaf.ReadEBMLHeaderAt
	walkEBML            = cmaf.WalkEBML
	ebmlUint            = cmaf.EBMLUint
	mkvTimeToMS         = cmaf.MKVTimeToMS
	computeMKVGOPReorder = cmaf.ComputeMKVGOPReorder
	walkMKVClusterSpan  = cmaf.WalkMKVClusterSpan
)

type indexTOCEntry struct {
	sectionType uint16
	codec       uint8
	flags       uint8
	offset      uint32
	encodedLen  uint32
	decodedLen  uint32
}

// MultiAudioIndex is the intermediate container index built before serializing
// into the binary goby.idx.v2 format.
type MultiAudioIndex struct {
	Container             string
	DurationMS            int64
	OriginMS              int64
	VideoTrackIdx         int
	VideoTrack            *TrackConfig
	AudioTracks           []MultiAudioTrack
	SubtitleTracks        []SubtitleTrack
	Keyframes             []Keyframe
	GlobalMaxReorderDepth int
	VideoReorderShift     int64
	memoryBytes           int64

	mp4 *mp4MultiAudioIndex
	mkv *mkvMultiAudioIndex
}

func (idx *MultiAudioIndex) BuildVideoInitSegment() ([]byte, error) {
	if idx == nil || idx.VideoTrack == nil {
		return nil, ErrFallback{Reason: "no_video_track"}
	}
	return cmaf.BuildVideoOnlyInitSegment(*idx.VideoTrack)
}

func (idx *MultiAudioIndex) BuildAudioInitSegment(audioPos int) ([]byte, error) {
	if idx == nil || audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return nil, ErrFallback{Reason: "audio_track_out_of_range"}
	}
	return cmaf.BuildAudioOnlyInitSegment(idx.AudioTracks[audioPos].Config)
}

type mp4Box struct {
	typ     string
	payload []byte
}

func walkMP4Boxes(data []byte, fn func(box mp4Box) error) error {
	pos := 0
	for pos+8 <= len(data) {
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		if size == 1 {
			if pos+16 > len(data) {
				return ErrFallback{Reason: "mp4_truncated_box"}
			}
			u := binary.BigEndian.Uint64(data[pos+8 : pos+16])
			if u < 16 || u > uint64(len(data)-pos) {
				return ErrFallback{Reason: "mp4_invalid_box_size"}
			}
			size = int64(u)
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || int64(pos)+size > int64(len(data)) {
			return ErrFallback{Reason: "mp4_invalid_box_size"}
		}
		if err := fn(mp4Box{typ: typ, payload: data[pos+hdrLen : pos+int(size)]}); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

type mp4STTSEntry struct {
	count uint32
	delta uint32
}

type mp4CTTSEntry struct {
	count  uint32
	offset int32
}

type mp4STSCEntry struct {
	firstChunk      uint32
	samplesPerChunk uint32
	firstSample     uint32
}

type mp4TimeCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
	cumDTS      int64
}

type mp4CTSCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
}

type mp4TrackTable struct {
	cfg           TrackConfig
	sampleCount   uint32
	constSize     uint32
	sampleSizes   []uint32
	stco32        []uint32
	co64          []uint64
	stsc          []mp4STSCEntry
	stss          []uint32
	hasSTSS       bool
	stts          []mp4STTSEntry
	sttsCheckpts  []mp4TimeCheckpoint
	ctts          []mp4CTTSEntry
	cttsCheckpts  []mp4CTSCheckpoint
	totalDuration int64
	editShift     int64
	dtsShift      int64
	ctsShift      int32
	rawELST       []byte
}

func (t *mp4TrackTable) chunkCount() uint32 {
	if len(t.co64) > 0 {
		return uint32(len(t.co64))
	}
	return uint32(len(t.stco32))
}

func (t *mp4TrackTable) sampleOffsetAndSize(idx int) (int64, uint32, error) {
	if idx < 0 || uint32(idx) >= t.sampleCount {
		return 0, 0, ErrFallback{Reason: "mp4_sample_out_of_range"}
	}
	lo, hi := 0, len(t.stsc)-1
	entryIdx := 0
	for lo <= hi {
		mid := (lo + hi) / 2
		if t.stsc[mid].firstSample <= uint32(idx) {
			entryIdx = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	e := t.stsc[entryIdx]
	if e.samplesPerChunk == 0 {
		return 0, 0, ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
	}
	chunkOffset := (uint32(idx) - e.firstSample) / e.samplesPerChunk
	chunkIdx := int(e.firstChunk-1) + int(chunkOffset)
	chunkFirstSample := e.firstSample + chunkOffset*e.samplesPerChunk

	var base int64
	if len(t.co64) > 0 {
		if chunkIdx < 0 || chunkIdx >= len(t.co64) {
			return 0, 0, ErrFallback{Reason: "mp4_chunk_out_of_range"}
		}
		base = int64(t.co64[chunkIdx])
	} else {
		if chunkIdx < 0 || chunkIdx >= len(t.stco32) {
			return 0, 0, ErrFallback{Reason: "mp4_chunk_out_of_range"}
		}
		base = int64(t.stco32[chunkIdx])
	}
	if t.constSize != 0 {
		return base + int64(uint32(idx)-chunkFirstSample)*int64(t.constSize), t.constSize, nil
	}
	off := base
	for s := int(chunkFirstSample); s < idx; s++ {
		off += int64(t.sampleSizes[s])
	}
	return off, t.sampleSizes[idx], nil
}

func (t *mp4TrackTable) dtsAt(idx int) int64 {
	if idx <= 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	var curSample uint32
	var dts int64
	for _, e := range t.stts {
		if curSample >= uIdx {
			break
		}
		need := uIdx - curSample
		if need < e.count {
			dts += int64(need) * int64(e.delta)
			return dts
		}
		dts += int64(e.count) * int64(e.delta)
		curSample += e.count
	}
	return dts
}

func (t *mp4TrackTable) ctsAt(idx int) int32 {
	if idx < 0 || len(t.ctts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	var curSample uint32
	for _, e := range t.ctts {
		if uIdx < curSample+e.count {
			return e.offset
		}
		curSample += e.count
	}
	return 0
}

type mp4MultiAudioIndex struct {
	fileSize       int64
	movieTimescale uint32
	movieDuration  uint64
	video          *mp4TrackTable
	audios         []*mp4TrackTable
}

type mkvCueEntry struct {
	cueTime       int64
	timeMS        int64
	clusterOffset int64
}

type mkvTrackInfo struct {
	cfg             TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool
	codecID         string
	title           string
	cmafMuxable     bool
}

type mkvMultiAudioIndex struct {
	fileSize              int64
	segDataOffset         int64
	segEndOffset          int64
	timestampScale        uint64
	durationMS            int64
	rawHeader             []byte
	video                 *mkvTrackInfo
	audios                []*mkvTrackInfo
	subtitles             []SubtitleTrack
	cues                  []mkvCueEntry
	cuesScanned           bool
	globalMaxReorderDepth int
	videoReorderShift     int64
}

func populateSTSCFirstSamples(entries []mp4STSCEntry) error {
	var curSample uint64
	for i := range entries {
		if entries[i].firstChunk == 0 || entries[i].samplesPerChunk == 0 {
			return ErrFallback{Reason: "mp4_invalid_stsc"}
		}
		if i > 0 {
			if entries[i].firstChunk <= entries[i-1].firstChunk {
				return ErrFallback{Reason: "mp4_non_monotonic_stsc"}
			}
			chunks := uint64(entries[i].firstChunk - entries[i-1].firstChunk)
			curSample += chunks * uint64(entries[i-1].samplesPerChunk)
			if curSample > 0xFFFFFFFF {
				return ErrFallback{Reason: "mp4_stsc_overflow"}
			}
		}
		entries[i].firstSample = uint32(curSample)
	}
	return nil
}

func buildSTTSCheckpoints(entries []mp4STTSEntry, memSoFar int64) ([]mp4TimeCheckpoint, int64, int64, error) {
	var totalDur int64
	for _, e := range entries {
		totalDur += int64(e.count) * int64(e.delta)
	}
	return nil, totalDur, 0, nil
}

func buildCTTSCheckpoints(entries []mp4CTTSEntry, memSoFar int64) ([]mp4CTSCheckpoint, int64, error) {
	return nil, 0, nil
}
