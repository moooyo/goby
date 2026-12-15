package indexer

import "github.com/moooyo/goby/internal/kernel/cmaf"

// Type aliases to exported cmaf domain types.
type (
	Codec              = cmaf.Codec
	ColorInfo          = cmaf.ColorInfo
	ErrFallback        = cmaf.ErrFallback
	IndexEncodeOptions = cmaf.IndexEncodeOptions
	Keyframe           = cmaf.Keyframe
	MKVCueEntry        = cmaf.MKVCueEntry
	MKVDecodedBlock    = cmaf.MKVDecodedBlock
	MP4Box             = cmaf.MP4Box
	MP4CTTSEntry       = cmaf.MP4CTTSEntry
	MP4STSCEntry       = cmaf.MP4STSCEntry
	MP4STTSEntry       = cmaf.MP4STTSEntry
	MP4TrackTable      = cmaf.MP4TrackTable
	MultiAudioIndex    = cmaf.MultiAudioIndex
	MultiAudioTrack    = cmaf.MultiAudioTrack
	PrebuiltInits      = cmaf.PrebuiltInits
	SubtitleTrack      = cmaf.SubtitleTrack
	TrackConfig        = cmaf.TrackConfig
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
	ErrInvalidIndexBlob    = cmaf.ErrInvalidIndexBlob
	MarshalMultiAudioIndex = cmaf.MarshalMultiAudioIndex

	BuildDFLaPayload     = cmaf.BuildDFLaPayload
	OpusHeadToDOps       = cmaf.OpusHeadToDOps
	RescaleInt64         = cmaf.RescaleInt64
	DecodeMKVBlock       = cmaf.DecodeMKVBlock
	walkMP4Boxes         = cmaf.WalkMP4Boxes
	readFullAt           = cmaf.ReadFullAt
	parseESDSFullBox     = cmaf.ParseESDSFullBox
	parseFLACMetadata    = cmaf.ParseFLACMetadata
	normalizeISO639Lang  = cmaf.NormalizeISO639Lang
	readEBMLHeader       = cmaf.ReadEBMLHeader
	readEBMLHeaderAt     = cmaf.ReadEBMLHeaderAt
	walkEBML             = cmaf.WalkEBML
	ebmlUint             = cmaf.EBMLUint
	mkvTimeToMS          = cmaf.MKVTimeToMS
	computeMKVGOPReorder = cmaf.ComputeMKVGOPReorder
	walkMKVClusterSpan   = cmaf.WalkMKVClusterSpan
)

type mkvTrackInfo struct {
	cfg             TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool
	codecID         string
	title           string
	cmafMuxable     bool
}
