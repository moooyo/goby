// Package cmaf provides pure Go CMAF/fMP4 data types, RFC 6381 codec string
// formatting, and GBRA v1 raw-audio wire definitions.
// Container parsing, indexing, CMAF init/segment remuxing, and live fMP4
// timing/alignment execute in Rust (cmd/goby-media-worker); HLS v7 CMAF
// manifest generation lives in internal/kernel/cmaf/hls.
package cmaf

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/bits"
	"strings"
)

const (
	// MillisecondsPerSecond is the millisecond timebase unit used by exported APIs.
	MillisecondsPerSecond int64 = 1_000

	// DefaultSegmentDurationMS is the default target duration for CMAF segments (4s).
	DefaultSegmentDurationMS int64 = 4_000

	// MaxBrowserBoxBytes matches the 32 MiB per-box cap enforced by the Web CMAF
	// framer (web/player/src/lib/mediaframe/cmafFramer.ts).
	MaxBrowserBoxBytes              int64 = 32 << 20
	DefaultFragmentTargetBytes      int64 = 8 << 20
	DefaultFragmentTargetDurationMS int64 = 8_000

	// Coalesced ReaderAt read batching thresholds.
	CoalesceMaxGapBytes         int64 = 64 << 10
	CoalesceMaxChunkBytes       int64 = 256 << 10
	RemoteCoalesceMaxGapBytes   int64 = 1 << 20
	RemoteCoalesceMaxChunkBytes int64 = 4 << 20
)

// CoalescePolicy tunes ReaderAt read batching thresholds.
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

// RemoteCoalescePolicy returns wider coalescing thresholds (1 MiB gap, 4 MiB chunk).
func RemoteCoalescePolicy() CoalescePolicy {
	return CoalescePolicy{
		MaxGapBytes:   RemoteCoalesceMaxGapBytes,
		MaxChunkBytes: RemoteCoalesceMaxChunkBytes,
	}
}

// FragmentBudget bounds the size and duration of each emitted moof+mdat
// fragment inside a single CMAF media segment.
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

// Sentinel errors returned by CMAF operations.
var (
	// ErrUnsupported is the sentinel error matched by every ErrFallback via errors.Is.
	ErrUnsupported = errors.New("cmaf: unsupported")
	// ErrStreamMalformed is returned when a fragmented MP4 stream violates ISO BMFF structure.
	ErrStreamMalformed = errors.New("cmaf: malformed fragmented mp4 stream")
	// ErrSampleTooLarge is matched via errors.Is when a single encoded sample exceeds MaxBoxBytes.
	ErrSampleTooLarge = errors.New("cmaf: sample exceeds max box bytes")
	// ErrInvalidIndex is returned when an indexed container fails bounds or file-size verification.
	ErrInvalidIndex = errors.New("cmaf: invalid media index")
)

// ErrOversizedSample reports a deterministic packaging incompatibility where a
// single encoded sample cannot fit within the configured per-box byte cap.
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
// handled natively by Tier-1 remux and callers should fall back to transcode.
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

// Codec identifies a normalized media codec.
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

	// Non-CMAF (transcode-only or WASM raw-audio) audio codecs.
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
// non-CMAF audio codec.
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

// SubtitleTrack describes one embedded subtitle track indexed from a container.
type SubtitleTrack struct {
	ContainerTrackIndex int    `json:"stream_index"`
	CodecID             string `json:"codec_id"`
	Language            string `json:"language,omitempty"`
	Title               string `json:"title,omitempty"`
	CodecPrivate        []byte `json:"codec_private,omitempty"`
	IsDefault           bool   `json:"is_default,omitempty"`
	IsForced            bool   `json:"is_forced,omitempty"`
	Text                bool   `json:"is_text,omitempty"`
}

// IsText reports whether the subtitle track uses a UTF-8 text codec.
func (s SubtitleTrack) IsText() bool {
	if s.Text {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(s.CodecID)) {
	case "srt", "subrip", "vtt", "webvtt", "ass", "ssa", "mov_text", "text",
		"s_text/utf8", "s_text/ascii", "s_text/webvtt", "s_text/ass", "s_text/ssa", "s_ass", "s_ssa":
		return true
	default:
		return false
	}
}

// NormalizedCodec returns a short canonical subtitle format identifier
// ("srt", "vtt", "ass", "ssa", "pgs", "vobsub", or lowercase CodecID).
func (s SubtitleTrack) NormalizedCodec() string {
	switch strings.ToLower(strings.TrimSpace(s.CodecID)) {
	case "srt", "subrip", "s_text/utf8", "s_text/ascii":
		return "srt"
	case "vtt", "webvtt", "s_text/webvtt":
		return "vtt"
	case "ass", "s_text/ass", "s_ass":
		return "ass"
	case "ssa", "s_text/ssa", "s_ssa":
		return "ssa"
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup", "s_hdmv/pgs":
		return "pgs"
	case "vobsub", "dvdsub", "dvd_subtitle", "s_vobsub":
		return "vobsub"
	default:
		return strings.ToLower(strings.TrimSpace(s.CodecID))
	}
}

// SubtitleCue represents one decoded text subtitle cue.
type SubtitleCue struct {
	StartMS int64
	EndMS   int64
	Text    string
}

// ColorInfo holds ISO/IEC 23091-4 / CICP color parameters for an nclx colr box.
type ColorInfo struct {
	ColourPrimaries         uint16 `json:"colour_primaries"`
	TransferCharacteristics uint16 `json:"transfer_characteristics"`
	MatrixCoefficients      uint16 `json:"matrix_coefficients"`
	FullRange               bool   `json:"full_range"`
}

// TrackConfig describes a video or audio track's codec and timing parameters.
type TrackConfig struct {
	TrackID   uint32 `json:"track_id"`
	Codec     Codec  `json:"codec"`
	Timescale uint32 `json:"timescale"`
	Duration  uint64 `json:"duration,omitempty"`
	Language  string `json:"language,omitempty"`

	// Video fields
	Width       uint16     `json:"width,omitempty"`
	Height      uint16     `json:"height,omitempty"`
	PixelAspect [2]uint32  `json:"pixel_aspect,omitempty"`
	ColorInfo   *ColorInfo `json:"color_info,omitempty"`

	// Optional HDR10 / Dolby Vision sample entry metadata.
	SampleEntryType   string `json:"sample_entry_type,omitempty"`
	MasteringDisplay  []byte `json:"mastering_display,omitempty"`
	ContentLightLevel []byte `json:"content_light_level,omitempty"`
	DVConfigBoxType   string `json:"dv_config_box_type,omitempty"`
	DVConfig          []byte `json:"dv_config,omitempty"`

	// Audio fields
	SampleRate uint32 `json:"sample_rate,omitempty"`
	Channels   uint16 `json:"channels,omitempty"`
	SampleSize uint16 `json:"sample_size,omitempty"`

	CodecConfig []byte `json:"codec_config,omitempty"`

	DefaultSampleDuration uint32 `json:"default_sample_duration,omitempty"`
	DefaultSampleSize     uint32 `json:"default_sample_size,omitempty"`
	NALLengthSize         int    `json:"nal_length_size,omitempty"`
}

func (c TrackConfig) approxMemBytes() int64 {
	return int64(256 + len(c.CodecConfig) + len(c.MasteringDisplay) + len(c.ContentLightLevel) + len(c.DVConfig))
}

// Sample represents a single encoded media frame.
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
	Timescale           uint32
	BaseMediaDecodeTime uint64
	Samples             []Sample
}

// Keyframe marks a seekable video sync point in an indexed container.
type Keyframe struct {
	SampleIndex int   `json:"sample_index"`
	PTS         int64 `json:"pts"`
	DTS         int64 `json:"dts"`
	TimeMS      int64 `json:"time_ms"`
	Offset      int64 `json:"offset"`
}

// SegmentSpec defines the presentation range of one CMAF segment.
type SegmentSpec struct {
	StartVideoSample int   `json:"start_video_sample,omitempty"`
	EndVideoSample   int   `json:"end_video_sample,omitempty"`
	StartMS          int64 `json:"start_ms"`
	EndMS            int64 `json:"end_ms"`
	StartCueIndex    int   `json:"start_cue_index,omitempty"`
	EndCueIndex      int   `json:"end_cue_index,omitempty"`
	ByteOffset       int64 `json:"byte_offset,omitempty"`
}

// DurationMS returns the segment's non-negative duration in milliseconds.
func (s SegmentSpec) DurationMS() int64 {
	if s.EndMS <= s.StartMS {
		return 0
	}
	return s.EndMS - s.StartMS
}

// MultiAudioTrack describes one indexed audio track within a MultiAudioIndex.
type MultiAudioTrack struct {
	ContainerTrackIndex int             `json:"stream_index"`
	CodecID             string          `json:"codec_id,omitempty"`
	Title               string          `json:"title,omitempty"`
	CMAFMuxable         bool            `json:"cmaf_muxable"`
	RawAudioCodecID     RawAudioCodecID `json:"raw_audio_codec_id,omitempty"`
	Config              TrackConfig     `json:"config"`
}

// MultiAudioIndex holds lean container metadata, track descriptors, keyframes,
// and segment grid produced by the canonical Rust Tier-1 index engine.
type MultiAudioIndex struct {
	Container      string            `json:"container"`
	DurationMS     int64             `json:"duration_ms"`
	OriginMS       int64             `json:"origin_ms"`
	FileSize       int64             `json:"file_size,omitempty"`
	VideoTrack     *TrackConfig      `json:"video_track,omitempty"`
	VideoTrackIdx  int               `json:"video_track_idx"`
	AudioTracks    []MultiAudioTrack `json:"audio_tracks,omitempty"`
	SubtitleTracks []SubtitleTrack   `json:"subtitle_tracks,omitempty"`
	Keyframes      []Keyframe        `json:"keyframes,omitempty"`
	SegmentSpecs   []SegmentSpec     `json:"segments,omitempty"`
}

// SourceFileSize returns the declared source media byte length for idx.
func (idx *MultiAudioIndex) SourceFileSize() int64 {
	if idx == nil {
		return 0
	}
	return idx.FileSize
}

// MemoryBytes returns an approximate heap footprint for bounded cache accounting.
func (idx *MultiAudioIndex) MemoryBytes() int64 {
	if idx == nil {
		return 0
	}
	n := int64(512)
	if idx.VideoTrack != nil {
		n += idx.VideoTrack.approxMemBytes()
	}
	for i := range idx.AudioTracks {
		n += idx.AudioTracks[i].Config.approxMemBytes() + 128
	}
	for i := range idx.SubtitleTracks {
		n += int64(128 + len(idx.SubtitleTracks[i].CodecPrivate))
	}
	n += int64(len(idx.Keyframes)) * 40
	n += int64(len(idx.SegmentSpecs)) * 56
	return n
}

// Segments returns the keyframe-aligned segment grid for targetDurationMS.
// When SegmentSpecs was populated by Rust build_index it is returned directly;
// otherwise Keyframes are partitioned into >= targetDurationMS GOP spans.
func (idx *MultiAudioIndex) Segments(targetDurationMS int64) []SegmentSpec {
	if idx == nil {
		return nil
	}
	if len(idx.SegmentSpecs) > 0 {
		out := make([]SegmentSpec, len(idx.SegmentSpecs))
		copy(out, idx.SegmentSpecs)
		return out
	}
	return partitionSegments(idx.Keyframes, idx.OriginMS, idx.DurationMS, 0, targetDurationMS)
}

// SegmentByteRange estimates the source container byte span [offset, offset+length)
// for seg using SegmentSpecs / Keyframes offsets (used for remote read-ahead prefetch).
func (idx *MultiAudioIndex) SegmentByteRange(seg SegmentSpec) (offset, length int64, ok bool) {
	if idx == nil {
		return 0, 0, false
	}
	if len(idx.SegmentSpecs) > 0 {
		for i, s := range idx.SegmentSpecs {
			if s.StartMS == seg.StartMS && s.EndMS == seg.EndMS {
				if s.ByteOffset < 0 {
					return 0, 0, false
				}
				var endOff int64
				if i+1 < len(idx.SegmentSpecs) && idx.SegmentSpecs[i+1].ByteOffset > s.ByteOffset {
					endOff = idx.SegmentSpecs[i+1].ByteOffset
				} else if idx.FileSize > s.ByteOffset {
					endOff = idx.FileSize
				}
				if endOff > s.ByteOffset {
					return s.ByteOffset, endOff - s.ByteOffset, true
				}
				return 0, 0, false
			}
		}
	}
	if len(idx.Keyframes) == 0 {
		return 0, 0, false
	}
	startIdx := -1
	for i, kf := range idx.Keyframes {
		if kf.TimeMS >= seg.StartMS {
			startIdx = i
			break
		}
	}
	if startIdx < 0 || idx.Keyframes[startIdx].Offset < 0 {
		return 0, 0, false
	}
	startOff := idx.Keyframes[startIdx].Offset
	var endOff int64
	for j := startIdx + 1; j < len(idx.Keyframes); j++ {
		if idx.Keyframes[j].TimeMS >= seg.EndMS && idx.Keyframes[j].Offset > startOff {
			endOff = idx.Keyframes[j].Offset
			break
		}
	}
	if endOff <= startOff && idx.FileSize > startOff {
		endOff = idx.FileSize
	}
	if endOff <= startOff {
		return 0, 0, false
	}
	return startOff, endOff - startOff, true
}

var multiAudioIndexBinaryMagic = [4]byte{'G', 'I', 'D', 'X'}

const multiAudioIndexBinaryVersion byte = 3

// MarshalBinary encodes idx into a versioned binary representation.
func (idx *MultiAudioIndex) MarshalBinary() ([]byte, error) {
	if idx == nil {
		return nil, ErrInvalidIndex
	}
	payload, err := json.Marshal(idx)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 5+len(payload))
	copy(out[0:4], multiAudioIndexBinaryMagic[:])
	out[4] = multiAudioIndexBinaryVersion
	copy(out[5:], payload)
	return out, nil
}

// UnmarshalBinary decodes a versioned binary representation into idx.
func (idx *MultiAudioIndex) UnmarshalBinary(data []byte) error {
	if idx == nil || len(data) < 6 {
		return ErrInvalidIndex
	}
	if data[0] != multiAudioIndexBinaryMagic[0] ||
		data[1] != multiAudioIndexBinaryMagic[1] ||
		data[2] != multiAudioIndexBinaryMagic[2] ||
		data[3] != multiAudioIndexBinaryMagic[3] ||
		data[4] != multiAudioIndexBinaryVersion {
		return ErrInvalidIndex
	}
	var decoded MultiAudioIndex
	if err := json.Unmarshal(data[5:], &decoded); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidIndex, err)
	}
	*idx = decoded
	return nil
}

// PrebuiltInits holds optional cached single-track CMAF init.mp4 byte slices.
type PrebuiltInits struct {
	Video  []byte
	Audios [][]byte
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
			ByteOffset:       keyframes[i].Offset,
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

// CodecString returns the RFC 6381 / ISO 14496-15 codec string for cfg (used
// for HLS master playlist CODECS attributes).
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
		if (cfg.SampleEntryType == "dvh1" || cfg.SampleEntryType == "dvhe") && len(cfg.DVConfig) >= 4 {
			dvProfile := (cfg.DVConfig[2] >> 1) & 0x7F
			dvLevel := ((cfg.DVConfig[2] & 0x01) << 5) | (cfg.DVConfig[3] >> 3)
			return fmt.Sprintf("dvh1.%02d.%02d", dvProfile, dvLevel), nil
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
		if cfg.SampleEntryType == "dav1" && len(cfg.DVConfig) >= 4 {
			dvProfile := (cfg.DVConfig[2] >> 1) & 0x7F
			dvLevel := ((cfg.DVConfig[2] & 0x01) << 5) | (cfg.DVConfig[3] >> 3)
			return fmt.Sprintf("dav1.%02d.%02d", dvProfile, dvLevel), nil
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

func extractAACAudioSpecificConfig(data []byte) ([]byte, bool) {
	if len(data) < 2 {
		return nil, false
	}
	if len(data) >= 8 && data[0] == 0 && data[1] == 0 && data[2] == 0 && data[3] == 0 && data[4] == 0x03 {
		if asc, objType, ok := parseESDSFullBox(data); ok && objType == 0x40 {
			return asc, true
		}
		return nil, false
	}
	return data, true
}

func parseESDSFullBox(payload []byte) (asc []byte, objectType byte, ok bool) {
	if len(payload) < 8 {
		return nil, 0, false
	}
	b := payload[4:]
	pos := 0
	readLen := func() (int, bool) {
		val := 0
		for range 4 {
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
