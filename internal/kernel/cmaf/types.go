// Package cmaf provides a pure Go standard-library CMAF/fMP4 demuxer (MP4/MOV
// and Matroska/WebM), muxer, and multi-track demuxer.
// Live fMP4 timing/alignment runs in Rust (cmd/goby-media-worker)
// and HLS v7 CMAF manifest generation lives in internal/kernel/cmaf/hls.
package cmaf

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"strings"
)

const (
	// MillisecondsPerSecond is the millisecond timebase unit used by exported APIs.
	MillisecondsPerSecond int64 = 1_000

	// DefaultSegmentDurationMS is the default target duration for CMAF segments (4s).
	DefaultSegmentDurationMS int64 = 4_000

	// Bounded CMAF media fragment packaging defaults (RFC v6.0 Section 5.2 / G3).
	// MaxBrowserBoxBytes matches the 32 MiB per-box cap enforced by the Web CMAF
	// framer (web/player/src/lib/mediaframe/cmafFramer.ts).
	MaxBrowserBoxBytes              int64 = 32 << 20 // 32 MiB hard per-box cap
	DefaultFragmentTargetBytes      int64 = 8 << 20  // 8 MiB target fragment byte budget
	DefaultFragmentTargetDurationMS int64 = 8_000    // 8s target fragment duration budget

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

	// Remote/cached coalesced ReaderAt read batching thresholds.
	RemoteCoalesceMaxGapBytes   int64 = 1 << 20 // 1 MiB
	RemoteCoalesceMaxChunkBytes int64 = 4 << 20 // 4 MiB

	// Checkpoint stride for O(log N) MP4 stts/ctts timestamp lookups.
	MP4TimeCheckpointInterval uint32 = 1024
)

// CoalescePolicy tunes ReaderAt read batching thresholds for MP4 sample
// extraction. Zero values default to CoalesceMaxGapBytes and CoalesceMaxChunkBytes.
type CoalescePolicy struct {
	MaxGapBytes   int64
	MaxChunkBytes int64
}

// DefaultCoalescePolicy returns the baseline coalescing thresholds (64 KiB gap, 256 KiB chunk).
func DefaultCoalescePolicy() CoalescePolicy {
	return CoalescePolicy{
		MaxGapBytes:   CoalesceMaxGapBytes,
		MaxChunkBytes: CoalesceMaxChunkBytes,
	}
}

// RemoteCoalescePolicy returns wider coalescing thresholds (1 MiB gap, 4 MiB chunk)
// tailored for BlockReadAheadCache and remote object storage backends.
func RemoteCoalescePolicy() CoalescePolicy {
	return CoalescePolicy{
		MaxGapBytes:   RemoteCoalesceMaxGapBytes,
		MaxChunkBytes: RemoteCoalesceMaxChunkBytes,
	}
}

func (p CoalescePolicy) normalized() CoalescePolicy {
	if p.MaxGapBytes <= 0 {
		p.MaxGapBytes = CoalesceMaxGapBytes
	}
	if p.MaxChunkBytes <= 0 {
		p.MaxChunkBytes = CoalesceMaxChunkBytes
	}
	return p
}

// FragmentBudget bounds the size and duration of each emitted moof+mdat
// fragment inside a single CMAF media segment.
//
// Byte and duration budgets are evaluated independently:
//   - MaxBoxBytes is a hard per-box upper limit applied to every emitted ISO
//     BMFF box (styp, moof, mdat). If a single encoded sample cannot fit within
//     MaxBoxBytes without splitting the sample, packaging returns ErrOversizedSample.
//   - TargetBytes is the soft per-fragment byte target (including styp on the
//     first fragment plus moof and mdat headers and payloads). A single sample
//     larger than TargetBytes but within MaxBoxBytes is emitted intact in its
//     own fragment rather than split.
//   - TargetDurationMS is the soft per-fragment duration target in milliseconds,
//     evaluated in exact integer track ticks via each track's Timescale.
//
// A completely zero FragmentBudget{} normalizes to DefaultFragmentBudget().
// When any field is explicitly set, unset MaxBoxBytes defaults to MaxBrowserBoxBytes,
// unset TargetBytes defaults to min(DefaultFragmentTargetBytes, MaxBoxBytes), and
// TargetDurationMS <= 0 disables duration-based splitting.
type FragmentBudget struct {
	MaxBoxBytes      int64
	TargetBytes      int64
	TargetDurationMS int64
}

// DefaultFragmentBudget returns the production remux fragment budget:
// 32 MiB hard per-box cap, 8 MiB target per fragment, and 8s target duration.
func DefaultFragmentBudget() FragmentBudget {
	return FragmentBudget{
		MaxBoxBytes:      MaxBrowserBoxBytes,
		TargetBytes:      DefaultFragmentTargetBytes,
		TargetDurationMS: DefaultFragmentTargetDurationMS,
	}
}

func (b FragmentBudget) normalized() (FragmentBudget, error) {
	if b == (FragmentBudget{}) {
		return DefaultFragmentBudget(), nil
	}
	if b.MaxBoxBytes <= 0 {
		b.MaxBoxBytes = MaxBrowserBoxBytes
	}
	if b.MaxBoxBytes > math.MaxUint32 {
		return FragmentBudget{}, ErrFallback{Reason: "fragment_budget_invalid_max_box_bytes"}
	}
	if b.TargetBytes <= 0 {
		b.TargetBytes = min(DefaultFragmentTargetBytes, b.MaxBoxBytes)
	} else if b.TargetBytes > b.MaxBoxBytes {
		b.TargetBytes = b.MaxBoxBytes
	}
	if b.TargetDurationMS < 0 {
		b.TargetDurationMS = 0
	}
	return b, nil
}

// FragmentTrackMeta describes one track's sample slice inside an emitted CMAF fragment.
type FragmentTrackMeta struct {
	TrackID             uint32
	Codec               Codec
	Timescale           uint32
	BaseMediaDecodeTime uint64
	DurationTicks       uint64
	SampleStart         int // 0-based start index within the input SegmentTrack.Samples
	SampleCount         int
	FirstSampleIsSync   bool
	SyncSampleCount     int
}

// FragmentMeta describes one emitted atomic CMAF fragment (styp+moof+mdat for
// Index == 0, or moof+mdat for Index > 0).
type FragmentMeta struct {
	Index                 int
	SequenceNumber        uint32
	MoofBytes             int
	MdatBytes             int
	TotalBytes            int
	SegmentEstimatedBytes int64
	StartsWithSync        bool
	Tracks                []FragmentTrackMeta
}

// SegmentBuildResult summarizes a completed multi-fragment CMAF media segment build.
type SegmentBuildResult struct {
	FragmentCount      int
	TotalBytes         int
	MaxBoxBytesUsed    int
	NextSequenceNumber uint32
	Fragments          []FragmentMeta
}

// ErrUnsupported is the sentinel error matched by every ErrFallback via errors.Is.
var (
	ErrUnsupported = errors.New("cmaf: unsupported")
	// ErrStreamMalformed is returned when a fragmented MP4 stream violates ISO BMFF structure.
	ErrStreamMalformed = errors.New("cmaf: malformed fragmented mp4 stream")
	// ErrSampleTooLarge is matched via errors.Is when a single encoded sample (or
	// an enclosing ISO BMFF box header) exceeds FragmentBudget.MaxBoxBytes and
	// cannot be packaged without arbitrarily splitting the sample.
	ErrSampleTooLarge = errors.New("cmaf: sample exceeds max box bytes")
)

// ErrOversizedSample reports a deterministic packaging incompatibility where a
// single encoded sample cannot fit within the configured per-box byte cap (e.g.
// the 32 MiB browser CMAF framer limit) without splitting the sample.
// It matches ErrSampleTooLarge, ErrUnsupported, and
// ErrFallback{Reason: "sample_exceeds_max_box_bytes"} via errors.Is.
type ErrOversizedSample struct {
	TrackID     uint32
	SampleIndex int
	SampleBytes int
	BoxType     string
	BoxBytes    int64
	MaxBoxBytes int64
}

// Error implements the error interface.
func (e ErrOversizedSample) Error() string {
	return fmt.Sprintf(
		"cmaf: track %d sample %d (%d bytes) requires %s box of %d bytes exceeding max box cap %d",
		e.TrackID, e.SampleIndex, e.SampleBytes, e.BoxType, e.BoxBytes, e.MaxBoxBytes,
	)
}

// Is matches ErrSampleTooLarge, ErrUnsupported, and ErrFallback for oversized samples.
func (e ErrOversizedSample) Is(target error) bool {
	if target == ErrSampleTooLarge || target == ErrUnsupported {
		return true
	}
	if other, ok := target.(ErrOversizedSample); ok {
		return (other.BoxType == "" || other.BoxType == e.BoxType) &&
			(other.TrackID == 0 || other.TrackID == e.TrackID)
	}
	if other, ok := target.(ErrFallback); ok {
		return other.Reason == "" || other.Reason == "sample_exceeds_max_box_bytes"
	}
	if other, ok := target.(*ErrFallback); ok && other != nil {
		return other.Reason == "" || other.Reason == "sample_exceeds_max_box_bytes"
	}
	return false
}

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

func (c TrackConfig) approxMemBytes() int64 {
	return int64(256 + len(c.CodecConfig) + len(c.MasteringDisplay) + len(c.ContentLightLevel) + len(c.DVConfig))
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
	Timescale           uint32 // optional track timescale (ticks/sec) used for duration budgeting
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

// ErrInvalidIndex is returned when an indexed container fails bounds or
// source-file-size consistency verification.
var ErrInvalidIndex = errors.New("cmaf: invalid media index")

// PrebuiltInits holds pre-muxed single-track CMAF init.mp4 byte slices
// built alongside an in-memory MultiAudioIndex for zero-compute serving.
type PrebuiltInits struct {
	Video  []byte
	Audios [][]byte
}
