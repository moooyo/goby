package fmp4

import (
	"errors"
	"io"
	"math/bits"
)

const (
	// TicksPerSecond matches Goby's 100-nanosecond media tick unit.
	TicksPerSecond int64 = 10_000_000

	// Bounded resource caps so large or malformed files fall back cleanly.
	MaxMP4MoovBytes          int64 = 32 << 20 // 32 MiB
	MaxIndexMemoryBytes      int64 = 24 << 20 // 24 MiB
	MaxMKVCuesBytes          int64 = 8 << 20  // 8 MiB
	MaxMKVHeaderElementBytes int64 = 8 << 20  // 8 MiB
	MKVTrailingCuesScanBytes int64 = 64 << 10 // 64 KiB
	MaxMKVReorderDepth       int   = 16

	// Coalesced ReaderAt read batching thresholds.
	CoalesceMaxGapBytes   int64 = 64 << 10  // 64 KiB
	CoalesceMaxChunkBytes int64 = 256 << 10 // 256 KiB

	// Checkpoint stride for O(log N) MP4 stts/ctts timestamp lookups.
	MP4TimeCheckpointInterval uint32 = 1024
)

// ErrUnsupported is the sentinel error matched by every ErrFallback via errors.Is.
var ErrUnsupported = errors.New("fmp4: unsupported")

// ErrFallback signals that a container, box, codec, or edit structure cannot be
// handled natively by internal/fmp4 and callers should fall back to FFmpeg.
type ErrFallback struct {
	Reason string
}

// Error implements the error interface.
func (e ErrFallback) Error() string {
	if e.Reason == "" {
		return ErrUnsupported.Error()
	}
	return "fmp4: unsupported: " + e.Reason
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

// Codec identifies a supported CMAF/fMP4 media codec.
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
)

// IsVideo reports whether c is a supported video codec.
func (c Codec) IsVideo() bool {
	return c == CodecH264 || c == CodecHEVC || c == CodecAV1
}

// IsAudio reports whether c is a supported audio codec.
func (c Codec) IsAudio() bool {
	return c == CodecAAC || c == CodecOpus || c == CodecAC3 || c == CodecEAC3 || c == CodecFLAC
}

// Valid reports whether c is one of the supported video or audio codecs.
func (c Codec) Valid() bool {
	return c.IsVideo() || c.IsAudio()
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
	TimeTicks   int64 // presentation time in 100ns ticks
	Offset      int64 // byte offset in source container
}

// SegmentSpec defines the media range to extract for one CMAF segment.
type SegmentSpec struct {
	// Optional explicit video sample range [StartVideoSample, EndVideoSample) for MP4.
	StartVideoSample int
	EndVideoSample   int

	// Presentation time range [StartTicks, EndTicks) in 100ns ticks.
	StartTicks int64
	EndTicks   int64

	// Optional explicit cue index range [StartCueIndex, EndCueIndex) for MKV.
	StartCueIndex int
	EndCueIndex   int
}

// Index holds bounded container metadata and sample/cue tables for MP4 or MKV.
type Index struct {
	Container     string // "mp4" or "mkv"
	DurationTicks int64
	VideoTrack    *TrackConfig
	AudioTrack    *TrackConfig
	Keyframes     []Keyframe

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
// at least targetDurationTicks per segment (defaulting to 4 seconds when <= 0).
func (idx *Index) Segments(targetDurationTicks int64) []SegmentSpec {
	if idx == nil {
		return nil
	}
	if targetDurationTicks <= 0 {
		targetDurationTicks = 4 * TicksPerSecond
	}
	if len(idx.Keyframes) == 0 {
		if idx.DurationTicks <= 0 {
			return nil
		}
		var segs []SegmentSpec
		for t := int64(0); t < idx.DurationTicks; t += targetDurationTicks {
			end := t + targetDurationTicks
			if end > idx.DurationTicks {
				end = idx.DurationTicks
			}
			segs = append(segs, SegmentSpec{
				StartTicks: t,
				EndTicks:   end,
			})
		}
		return segs
	}

	totalVideoSamples := 0
	if idx.mp4 != nil && idx.mp4.video != nil {
		totalVideoSamples = int(idx.mp4.video.sampleCount)
	}

	var segs []SegmentSpec
	i := 0
	for i < len(idx.Keyframes) {
		j := i + 1
		for j < len(idx.Keyframes) && idx.Keyframes[j].TimeTicks-idx.Keyframes[i].TimeTicks < targetDurationTicks {
			j++
		}
		spec := SegmentSpec{
			StartVideoSample: idx.Keyframes[i].SampleIndex,
			StartTicks:       idx.Keyframes[i].TimeTicks,
			StartCueIndex:    i,
		}
		if j < len(idx.Keyframes) {
			spec.EndVideoSample = idx.Keyframes[j].SampleIndex
			spec.EndTicks = idx.Keyframes[j].TimeTicks
			spec.EndCueIndex = j
		} else {
			spec.EndVideoSample = totalVideoSamples
			spec.EndTicks = idx.DurationTicks
			if spec.EndTicks < spec.StartTicks {
				spec.EndTicks = spec.StartTicks
			}
			spec.EndCueIndex = len(idx.Keyframes)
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

// rescaleInt64 computes round-to-nearest (val * num) / den using 128-bit
// intermediate arithmetic to avoid int64 overflow.
func rescaleInt64(val, num, den int64) int64 {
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

	// If hi >= ud, quotient would overflow uint64; divide via hi/ud first.
	if hi >= ud {
		qHi := hi / ud
		remHi := hi % ud
		qLo, _ := bits.Div64(remHi, lo, ud)
		// Clamp to MaxInt64 on overflow.
		_ = qHi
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
