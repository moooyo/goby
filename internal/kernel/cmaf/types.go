// Package cmaf provides a pure Go standard-library CMAF/fMP4 demuxer (MP4/MOV
// and Matroska/WebM), muxer, index codec, and multi-track demuxer.
// Minimal fMP4 stream parsing/chunking lives in internal/kernel/cmaf/stream
// (live production timing/alignment runs in Rust cmd/goby-gpu-helper/src/mediaframe.rs)
// and HLS v7 CMAF manifest generation lives in internal/kernel/cmaf/hls.
package cmaf

import (
	"errors"
	"io"
	"math/bits"
	"strings"
)

const (
	// MillisecondsPerSecond is the millisecond timebase unit used by exported APIs.
	MillisecondsPerSecond int64 = 1_000

	// DefaultSegmentDurationMS is the default target duration for CMAF segments (4s).
	DefaultSegmentDurationMS int64 = 4_000

	// Bounded resource caps so large or malformed files fall back cleanly.
	MaxMP4MoovBytes          int64 = 32 << 20  // 32 MiB
	MaxIndexMemoryBytes      int64 = 24 << 20  // 24 MiB
	MaxMKVCuesBytes          int64 = 8 << 20   // 8 MiB
	MaxMKVHeaderElementBytes int64 = 8 << 20   // 8 MiB
	MaxMKVClusterBytes       int64 = 256 << 20 // 256 MiB (high-bitrate 4K REMUX clusters)
	MaxMKVBlockBytes         int64 = 32 << 20  // 32 MiB single Matroska block cap
	MKVTrailingCuesScanBytes int64 = 64 << 10  // 64 KiB
	MaxMKVReorderDepth       int   = 16

	// mkvClusterSingleReadCap is the upper byte span for reading a cue's cluster
	// range in one ReaderAt call (maximizing MKV cluster LRU cache hit rate).
	// Spans larger than this are streamed element-by-element without full buffering.
	mkvClusterSingleReadCap int64 = 8 << 20 // 8 MiB

	// Coalesced ReaderAt read batching thresholds.
	CoalesceMaxGapBytes   int64 = 64 << 10  // 64 KiB
	CoalesceMaxChunkBytes int64 = 256 << 10 // 256 KiB

	// Checkpoint stride for O(log N) MP4 stts/ctts timestamp lookups.
	MP4TimeCheckpointInterval uint32 = 1024
)

// ErrUnsupported is the sentinel error matched by every ErrFallback via errors.Is.
var (
	ErrUnsupported = errors.New("cmaf: unsupported")
	// ErrStreamMalformed is returned when a fragmented MP4 stream violates ISO BMFF structure.
	ErrStreamMalformed = errors.New("cmaf: malformed fragmented mp4 stream")
)

// ErrFallback signals that a container, box, codec, or edit structure cannot be
// handled natively by kernel/cmaf and callers should fall back to FFmpeg.
type ErrFallback struct {
	Reason string
}

// Error implements the error interface.
func (e ErrFallback) Error() string {
	if e.Reason == "" {
		return ErrUnsupported.Error()
	}
	return "cmaf: unsupported: " + e.Reason
}

// Is matches ErrUnsupported and any ErrFallback with an empty or identical Reason.
func (e ErrFallback) Is(target error) bool {
	if target == ErrUnsupported {
		return true
	}
	if other, ok := target.(ErrFallback); ok {
		return other.Reason == "" || other.Reason == e.Reason
	}
	if other, ok := target.(*ErrFallback); ok && other != nil {
		return other.Reason == "" || other.Reason == e.Reason
	}
	return false
}

// Codec identifies a media codec. Video and CMAF-muxable audio codecs satisfy
// Valid(); transcode-only audio codecs (TrueHD, DTS, PCM, Vorbis, MP3, MP2, Other)
// are indexed in goby.idx.v2 for Demux-at-Edge awareness while excluded from Tier 1 Remux.
type Codec string

const (
	CodecH264 Codec = "h264"
	CodecHEVC Codec = "hevc"
	CodecAV1  Codec = "av1"
	CodecAAC  Codec = "aac"
	CodecOpus Codec = "opus"
	CodecAC3  Codec = "ac3"
	CodecEAC3 Codec = "eac3"
	CodecFLAC Codec = "flac"

	// Non-CMAF (transcode-only) audio codecs captured in full-track MKV indices.
	CodecTrueHD Codec = "truehd"
	CodecDTS    Codec = "dts"
	CodecPCM    Codec = "pcm"
	CodecVorbis Codec = "vorbis"
	CodecMP3    Codec = "mp3"
	CodecMP2    Codec = "mp2"
	CodecOther  Codec = "other"
)

// IsVideo reports whether c is a supported CMAF video codec.
func (c Codec) IsVideo() bool {
	return c == CodecH264 || c == CodecHEVC || c == CodecAV1
}

// IsAudio reports whether c is a supported CMAF-muxable audio codec.
func (c Codec) IsAudio() bool {
	return c == CodecAAC || c == CodecOpus || c == CodecAC3 || c == CodecEAC3 || c == CodecFLAC
}

// IsAnyAudio reports whether c is either a CMAF-muxable audio codec or a known
// non-CMAF transcode-only audio codec.
func (c Codec) IsAnyAudio() bool {
	if c.IsAudio() {
		return true
	}
	switch c {
	case CodecTrueHD, CodecDTS, CodecPCM, CodecVorbis, CodecMP3, CodecMP2, CodecOther:
		return true
	default:
		return false
	}
}

// Valid reports whether c is one of the supported CMAF-muxable video or audio codecs.
func (c Codec) Valid() bool {
	return c.IsVideo() || c.IsAudio()
}

// SubtitleTrack describes one embedded subtitle track indexed from a Matroska container.
type SubtitleTrack struct {
	ContainerTrackIndex int    // 0-based container track entry index
	TrackNumber         uint64 // Matroska TrackNumber (0xD7)
	CodecID             string // raw Matroska CodecID (e.g. "S_TEXT/UTF8", "S_TEXT/ASS", "S_HDMV/PGS")
	Language            string // normalized ISO-639 language code (e.g. "eng", "zho", "und")
	Title               string // optional Matroska track Name (0x536E)
	CodecPrivate        []byte // optional raw CodecPrivate bytes (e.g. ASS/SSA script header)
	DefaultDurationNs   uint64 // optional Matroska DefaultDuration in nanoseconds
	IsDefault           bool   // Matroska FlagDefault (0x88)
	IsForced            bool   // Matroska FlagForced (0x55AA)
}

// IsText reports whether the subtitle track uses a UTF-8 text codec extractable
// on the fly in pure Go without FFmpeg.
func (s SubtitleTrack) IsText() bool {
	switch strings.ToUpper(strings.TrimSpace(s.CodecID)) {
	case "S_TEXT/UTF8", "S_TEXT/ASCII", "S_TEXT/WEBVTT", "S_TEXT/ASS", "S_TEXT/SSA", "S_ASS", "S_SSA":
		return true
	default:
		return false
	}
}

// NormalizedCodec returns a short canonical subtitle format identifier
// ("srt", "vtt", "ass", "ssa", "pgs", "vobsub", or lowercase CodecID).
func (s SubtitleTrack) NormalizedCodec() string {
	switch strings.ToUpper(strings.TrimSpace(s.CodecID)) {
	case "S_TEXT/UTF8", "S_TEXT/ASCII":
		return "srt"
	case "S_TEXT/WEBVTT":
		return "vtt"
	case "S_TEXT/ASS", "S_ASS":
		return "ass"
	case "S_TEXT/SSA", "S_SSA":
		return "ssa"
	case "S_HDMV/PGS":
		return "pgs"
	case "S_VOBSUB":
		return "vobsub"
	default:
		return strings.ToLower(strings.TrimSpace(s.CodecID))
	}
}

// SubtitleCue represents one decoded text subtitle cue extracted directly from
// Matroska cluster blocks.
type SubtitleCue struct {
	StartMS int64
	EndMS   int64
	Text    string
}

// ColorInfo holds ISO/IEC 23091-4 / CICP color parameters for an nclx colr box.
type ColorInfo struct {
	ColourPrimaries         uint16
	TransferCharacteristics uint16
	MatrixCoefficients      uint16
	FullRange               bool
}

// TrackConfig describes a video or audio track for CMAF init segment muxing
// and bitstream normalization.
type TrackConfig struct {
	TrackID   uint32
	Codec     Codec
	Timescale uint32
	Duration  uint64
	Language  string

	// Video fields
	Width       uint16
	Height      uint16
	PixelAspect [2]uint32  // optional [hSpacing, vSpacing] for pasp
	ColorInfo   *ColorInfo // optional nclx colr box

	// Optional HDR10 / Dolby Vision sample entry metadata preserved in stsd.
	SampleEntryType   string // optional override ("dvh1", "dav1"); empty uses codec default
	MasteringDisplay  []byte // optional raw 24-byte mdcv box payload (SMPTE ST 2086)
	ContentLightLevel []byte // optional raw 4-byte clli box payload (CEA-861.3)
	DVConfigBoxType   string // optional Dolby Vision config box type ("dvcC", "dvvC", "dvwC")
	DVConfig          []byte // optional raw Dolby Vision configuration record payload

	// Audio fields
	SampleRate uint32
	Channels   uint16
	SampleSize uint16 // bits per sample, defaults to 16

	// Codec-specific configuration record:
	//   H264: raw avcC payload
	//   HEVC: raw hvcC payload
	//   AV1:  raw av1C payload
	//   AAC:  raw AudioSpecificConfig or full esds box payload
	//   Opus: raw MKV OpusHead or MP4 dOps payload
	//   AC3:  raw 3-byte dac3 payload
	//   EAC3: raw dec3 payload
	//   FLAC: raw dfLa FullBox payload or MKV CodecPrivate ("fLaC" + metadata)
	CodecConfig []byte

	// Optional trex defaults.
	DefaultSampleDuration uint32
	DefaultSampleSize     uint32

	// Source NAL length prefix size in bytes (1, 2, or 4) for H.264/HEVC.
	// Zero means auto-detect from CodecConfig or Annex-B start codes.
	NALLengthSize int
}

// Sample represents a single encoded media frame ready to be muxed into a trun/mdat.
type Sample struct {
	Data      []byte
	Duration  uint32
	CTSOffset int32
	IsSync    bool
}

// SegmentTrack holds all samples for one track within a single fMP4 media segment.
type SegmentTrack struct {
	TrackID             uint32
	Codec               Codec
	BaseMediaDecodeTime uint64
	Samples             []Sample
}

// Keyframe marks a seekable video sync point in an indexed container.
type Keyframe struct {
	SampleIndex int   // 0-based video sample index (MP4) or cue index (MKV)
	PTS         int64 // presentation time in video track timescale
	DTS         int64 // decode time in video track timescale
	TimeMS      int64 // presentation time in milliseconds
	Offset      int64 // byte offset in source container
}

// SegmentSpec defines the media range to extract for one CMAF segment.
type SegmentSpec struct {
	// Optional explicit video sample range [StartVideoSample, EndVideoSample) for MP4.
	StartVideoSample int
	EndVideoSample   int

	// Presentation time range [StartMS, EndMS) in milliseconds.
	StartMS int64
	EndMS   int64

	// Optional explicit cue index range [StartCueIndex, EndCueIndex) for MKV.
	StartCueIndex int
	EndCueIndex   int
}

// DurationMS returns the segment's non-negative duration in milliseconds.
func (s SegmentSpec) DurationMS() int64 {
	if s.EndMS <= s.StartMS {
		return 0
	}
	return s.EndMS - s.StartMS
}

// Index holds bounded container metadata and sample/cue tables for MP4 or MKV.
type Index struct {
	Container  string // "mp4" or "mkv"
	DurationMS int64
	VideoTrack *TrackConfig
	AudioTrack *TrackConfig
	Keyframes  []Keyframe

	memoryBytes int64
	mp4         *mp4Index
	mkv         *mkvIndex
}

// Tracks returns the active TrackConfigs (video first, then audio) ready for BuildInitSegment.
func (idx *Index) Tracks() []TrackConfig {
	if idx == nil {
		return nil
	}
	tracks := make([]TrackConfig, 0, 2)
	if idx.VideoTrack != nil {
		tracks = append(tracks, *idx.VideoTrack)
	}
	if idx.AudioTrack != nil {
		tracks = append(tracks, *idx.AudioTrack)
	}
	return tracks
}

// MemoryBytes returns the approximate in-memory footprint of the parsed index tables.
func (idx *Index) MemoryBytes() int64 {
	if idx == nil {
		return 0
	}
	return idx.memoryBytes
}

// Segments partitions the indexed media into keyframe-aligned SegmentSpecs targeting
// at least targetDurationMS per segment (defaulting to DefaultSegmentDurationMS when <= 0).
func (idx *Index) Segments(targetDurationMS int64) []SegmentSpec {
	if idx == nil {
		return nil
	}
	totalVideoSamples := 0
	if idx.mp4 != nil && idx.mp4.video != nil {
		totalVideoSamples = int(idx.mp4.video.sampleCount)
	}
	return partitionSegments(idx.Keyframes, 0, idx.DurationMS, totalVideoSamples, targetDurationMS)
}

func partitionSegments(keyframes []Keyframe, originMS, durationMS int64, totalVideoSamples int, targetDurationMS int64) []SegmentSpec {
	if targetDurationMS <= 0 {
		targetDurationMS = DefaultSegmentDurationMS
	}
	if len(keyframes) == 0 {
		if durationMS <= 0 {
			return nil
		}
		var segs []SegmentSpec
		for t := originMS; t < durationMS; t += targetDurationMS {
			segs = append(segs, SegmentSpec{StartMS: t, EndMS: min(t+targetDurationMS, durationMS)})
		}
		return segs
	}

	var segs []SegmentSpec
	for i := 0; i < len(keyframes); {
		j := i + 1
		for j < len(keyframes) && keyframes[j].TimeMS-keyframes[i].TimeMS < targetDurationMS {
			j++
		}
		spec := SegmentSpec{
			StartVideoSample: keyframes[i].SampleIndex,
			StartMS:          keyframes[i].TimeMS,
			StartCueIndex:    i,
		}
		if j < len(keyframes) {
			spec.EndVideoSample = keyframes[j].SampleIndex
			spec.EndMS = keyframes[j].TimeMS
			spec.EndCueIndex = j
		} else {
			spec.EndVideoSample = totalVideoSamples
			spec.EndMS = max(durationMS, spec.StartMS)
			spec.EndCueIndex = len(keyframes)
		}
		segs = append(segs, spec)
		i = j
	}
	return segs
}

// ReadSegment extracts and normalizes media samples for seg from r, returning
// SegmentTracks ready to pass directly to BuildMediaSegment.
func (idx *Index) ReadSegment(r io.ReaderAt, seg SegmentSpec) ([]SegmentTrack, error) {
	if idx == nil || r == nil {
		return nil, ErrFallback{Reason: "nil_index_or_reader"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4Segment(r, seg)
	case "mkv":
		return idx.readMKVSegment(r, seg)
	default:
		return nil, ErrFallback{Reason: "unknown_container"}
	}
}

// RescaleInt64 computes round-to-nearest (val * num) / den using 128-bit
// intermediate arithmetic to avoid int64 overflow.
func RescaleInt64(val, num, den int64) int64 {
	if val == 0 || num == 0 || den <= 0 {
		return 0
	}
	neg := false
	var uv uint64
	if val < 0 {
		neg = !neg
		uv = uint64(-val)
	} else {
		uv = uint64(val)
	}
	var un uint64
	if num < 0 {
		neg = !neg
		un = uint64(-num)
	} else {
		un = uint64(num)
	}
	ud := uint64(den)

	hi, lo := bits.Mul64(uv, un)
	// Round to nearest by adding den/2 before dividing.
	half := ud >> 1
	var carry uint64
	lo, carry = bits.Add64(lo, half, 0)
	hi += carry

	if hi >= ud {
		remHi := hi % ud
		qLo, _ := bits.Div64(remHi, lo, ud)
		if neg {
			return -int64(qLo)
		}
		return int64(qLo)
	}
	q, _ := bits.Div64(hi, lo, ud)
	if neg {
		return -int64(q)
	}
	return int64(q)
}

func nsToMS(ns int64) int64 {
	if ns >= 0 {
		return (ns + 500_000) / 1_000_000
	}
	return (ns - 500_000) / 1_000_000
}
