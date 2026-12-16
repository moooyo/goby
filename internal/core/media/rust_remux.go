package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	maxRustRemuxInitBytes = 4 << 20   // 4 MiB init.mp4 cap
	maxRustRemuxSegBytes  = 128 << 20 // 128 MiB media/raw-audio segment cap
	maxRustRemuxSubBytes  = 32 << 20  // 32 MiB extracted subtitle/PGS window cap
)

var rustRemuxJobSeq atomic.Uint64

// RustRemuxInput identifies the media source for a RustRemuxEngine job.
// Callers may supply:
//   - File (an open read-only *os.File passed zero-copy via SCM_RIGHTS; caller owns lifecycle),
//   - RangeURL (an HTTP/HTTPS URL such as mediaplane's loopback Range proxy or presigned S3 URL), or
//   - Backend + RelPath (resolved automatically to a POSIX FD, presigned URL, or temp file).
type RustRemuxInput struct {
	File        *os.File
	RangeURL    string
	Backend     storage.Backend
	RelPath     string
	InputFormat string
}

// RemuxColorInfo holds ISO/IEC 23091-4 / CICP color parameters returned by build_index.
type RemuxColorInfo struct {
	ColourPrimaries         uint16 `json:"colour_primaries"`
	TransferCharacteristics uint16 `json:"transfer_characteristics"`
	MatrixCoefficients      uint16 `json:"matrix_coefficients"`
	FullRange               bool   `json:"full_range"`
}

// RemuxVideoTrack describes the indexed primary video stream from Rust build_index.
type RemuxVideoTrack struct {
	StreamIndex           int             `json:"stream_index"`
	Codec                 string          `json:"codec"`
	CMAFMuxable           bool            `json:"cmaf_muxable"`
	Timescale             uint32          `json:"timescale"`
	DurationTicks         uint64          `json:"duration_ticks"`
	Width                 uint16          `json:"width"`
	Height                uint16          `json:"height"`
	BitDepth              uint8           `json:"bit_depth"`
	Language              string          `json:"language"`
	PixelAspect           *[2]uint32      `json:"pixel_aspect,omitempty"`
	ColorInfo             *RemuxColorInfo `json:"color_info,omitempty"`
	SampleEntryType       string          `json:"sample_entry_type,omitempty"`
	MasteringDisplay      []byte          `json:"mastering_display_b64,omitempty"`
	ContentLightLevel     []byte          `json:"content_light_level_b64,omitempty"`
	DVProfile             int             `json:"dv_profile"`
	DVBLCompatID          int             `json:"dv_bl_compat_id"`
	DVELPresent           bool            `json:"dv_el_present"`
	DVConfigBoxType       string          `json:"dv_config_box_type,omitempty"`
	DVConfig              []byte          `json:"dv_config_b64,omitempty"`
	CodecConfig           []byte          `json:"codec_config_b64,omitempty"`
	DefaultSampleDuration uint32          `json:"default_sample_duration"`
}

// RemuxAudioTrack describes one indexed audio stream from Rust build_index.
type RemuxAudioTrack struct {
	StreamIndex     int                  `json:"stream_index"`
	Codec           string               `json:"codec"`
	CodecID         string               `json:"codec_id"`
	CMAFMuxable     bool                 `json:"cmaf_muxable"`
	RawAudioCodecID cmaf.RawAudioCodecID `json:"raw_audio_codec_id"`
	Timescale       uint32               `json:"timescale"`
	SampleRate      uint32               `json:"sample_rate"`
	Channels        uint16               `json:"channels"`
	SampleSize      uint16               `json:"sample_size"`
	Language        string               `json:"language"`
	Title           string               `json:"title"`
	IsDefault       bool                 `json:"is_default"`
	IsForced        bool                 `json:"is_forced"`
	CodecConfig     []byte               `json:"codec_config_b64,omitempty"`
}

// RemuxSubtitleTrack describes one indexed embedded subtitle stream from Rust build_index.
type RemuxSubtitleTrack struct {
	StreamIndex  int    `json:"stream_index"`
	Codec        string `json:"codec"`
	IsText       bool   `json:"is_text"`
	Language     string `json:"language"`
	Title        string `json:"title"`
	IsDefault    bool   `json:"is_default"`
	IsForced     bool   `json:"is_forced"`
	CodecPrivate []byte `json:"codec_private_b64,omitempty"`
}

// RemuxKeyframe describes one video random-access sync point from Rust build_index.
type RemuxKeyframe struct {
	SampleIndex int   `json:"sample_index"`
	PTS         int64 `json:"pts"`
	DTS         int64 `json:"dts"`
	TimeMS      int64 `json:"time_ms"`
	Offset      int64 `json:"offset"`
}

// RemuxSegmentEntry describes one keyframe-aligned CMAF segment slot from Rust build_index.
type RemuxSegmentEntry struct {
	Index          int   `json:"index"`
	StartMS        int64 `json:"start_ms"`
	EndMS          int64 `json:"end_ms"`
	KeyframeTimeMS int64 `json:"keyframe_time_ms"`
	StartSample    int   `json:"start_sample"`
	EndSample      int   `json:"end_sample"`
	ByteOffset     int64 `json:"byte_offset"`
}

// RemuxIndex is the canonical Tier-1 container index returned by Rust build_index.
type RemuxIndex struct {
	Container        string               `json:"container"`
	DurationMS       int64                `json:"duration_ms"`
	OriginMS         int64                `json:"origin_ms"`
	GridMS           int64                `json:"grid_ms"`
	VideoStreamIndex int                  `json:"video_stream_index"`
	VideoTrack       *RemuxVideoTrack     `json:"video_track,omitempty"`
	AudioTracks      []RemuxAudioTrack    `json:"audio_tracks"`
	SubtitleTracks   []RemuxSubtitleTrack `json:"subtitle_tracks"`
	Keyframes        []RemuxKeyframe      `json:"keyframes"`
	Segments         []RemuxSegmentEntry  `json:"segments"`
}

// SegmentSpecs converts the Rust segment grid into []cmaf.SegmentSpec.
func (idx *RemuxIndex) SegmentSpecs() []cmaf.SegmentSpec {
	if idx == nil || len(idx.Segments) == 0 {
		return nil
	}
	out := make([]cmaf.SegmentSpec, len(idx.Segments))
	for i, s := range idx.Segments {
		out[i] = cmaf.SegmentSpec{
			StartVideoSample: s.StartSample,
			EndVideoSample:   s.EndSample,
			StartMS:          s.StartMS,
			EndMS:            s.EndMS,
			ByteOffset:       s.ByteOffset,
		}
	}
	return out
}

// VideoTrackConfig converts the indexed video track into a cmaf.TrackConfig.
func (idx *RemuxIndex) VideoTrackConfig() *cmaf.TrackConfig {
	if idx == nil || idx.VideoTrack == nil {
		return nil
	}
	v := idx.VideoTrack
	cfg := cmaf.TrackConfig{
		TrackID:               1,
		Codec:                 cmaf.Codec(v.Codec),
		Timescale:             v.Timescale,
		Duration:              v.DurationTicks,
		Language:              v.Language,
		Width:                 v.Width,
		Height:                v.Height,
		SampleEntryType:       v.SampleEntryType,
		MasteringDisplay:      v.MasteringDisplay,
		ContentLightLevel:     v.ContentLightLevel,
		DVConfigBoxType:       v.DVConfigBoxType,
		DVConfig:              v.DVConfig,
		CodecConfig:           v.CodecConfig,
		DefaultSampleDuration: v.DefaultSampleDuration,
	}
	if v.PixelAspect != nil {
		cfg.PixelAspect = *v.PixelAspect
	}
	if v.ColorInfo != nil {
		cfg.ColorInfo = &cmaf.ColorInfo{
			ColourPrimaries:         v.ColorInfo.ColourPrimaries,
			TransferCharacteristics: v.ColorInfo.TransferCharacteristics,
			MatrixCoefficients:      v.ColorInfo.MatrixCoefficients,
			FullRange:               v.ColorInfo.FullRange,
		}
	}
	return &cfg
}

// AudioTrackMetas converts indexed audio tracks into []cmaf.MultiAudioTrack.
func (idx *RemuxIndex) AudioTrackMetas() []cmaf.MultiAudioTrack {
	if idx == nil || len(idx.AudioTracks) == 0 {
		return nil
	}
	out := make([]cmaf.MultiAudioTrack, len(idx.AudioTracks))
	for i, a := range idx.AudioTracks {
		out[i] = cmaf.MultiAudioTrack{
			ContainerTrackIndex: a.StreamIndex,
			CodecID:             a.CodecID,
			Title:               a.Title,
			CMAFMuxable:         a.CMAFMuxable,
			RawAudioCodecID:     a.RawAudioCodecID,
			Config: cmaf.TrackConfig{
				TrackID:     1,
				Codec:       cmaf.Codec(a.Codec),
				Timescale:   a.Timescale,
				Language:    a.Language,
				SampleRate:  a.SampleRate,
				Channels:    a.Channels,
				SampleSize:  a.SampleSize,
				CodecConfig: a.CodecConfig,
			},
		}
	}
	return out
}

// ToMultiAudioIndex converts a Rust build_index result into the lean
// cmaf.MultiAudioIndex metadata representation used by mediaplane.
func (idx *RemuxIndex) ToMultiAudioIndex(fileSize int64) *cmaf.MultiAudioIndex {
	if idx == nil {
		return nil
	}
	var subs []cmaf.SubtitleTrack
	if len(idx.SubtitleTracks) > 0 {
		subs = make([]cmaf.SubtitleTrack, len(idx.SubtitleTracks))
		for i, st := range idx.SubtitleTracks {
			subs[i] = cmaf.SubtitleTrack{
				ContainerTrackIndex: st.StreamIndex,
				CodecID:             st.Codec,
				Language:            st.Language,
				Title:               st.Title,
				CodecPrivate:        st.CodecPrivate,
				IsDefault:           st.IsDefault,
				IsForced:            st.IsForced,
				Text:                st.IsText,
			}
		}
	}
	var keyframes []cmaf.Keyframe
	if len(idx.Keyframes) > 0 {
		keyframes = make([]cmaf.Keyframe, len(idx.Keyframes))
		for i, kf := range idx.Keyframes {
			keyframes[i] = cmaf.Keyframe{
				SampleIndex: kf.SampleIndex,
				PTS:         kf.PTS,
				DTS:         kf.DTS,
				TimeMS:      kf.TimeMS,
				Offset:      kf.Offset,
			}
		}
	}
	return &cmaf.MultiAudioIndex{
		Container:      idx.Container,
		DurationMS:     idx.DurationMS,
		OriginMS:       idx.OriginMS,
		FileSize:       fileSize,
		VideoTrack:     idx.VideoTrackConfig(),
		VideoTrackIdx:  idx.VideoStreamIndex,
		AudioTracks:    idx.AudioTrackMetas(),
		SubtitleTracks: subs,
		Keyframes:      keyframes,
		SegmentSpecs:   idx.SegmentSpecs(),
	}
}

// RemuxSegmentRequest configures one Tier-1 CMAF media segment remux job.
type RemuxSegmentRequest struct {
	StreamIndex    int
	TrackID        uint32 // defaults to 1
	StartMS        int64
	EndMS          int64
	SequenceNumber uint32 // defaults to 1
	IsLastSegment  bool
	ArenaOffset    int64
	IncludeStyp    *bool // defaults to true when nil
}

// RemuxSegmentResult summarizes a completed remux_segment job.
type RemuxSegmentResult struct {
	BytesWritten       int64  `json:"bytes_written"`
	ArenaOffset        int64  `json:"arena_offset"`
	FragmentCount      int    `json:"fragment_count"`
	SampleCount        int    `json:"sample_count"`
	BaseDecodeTime     uint64 `json:"base_decode_time"`
	DurationTicks      uint64 `json:"duration_ticks"`
	Timescale          uint32 `json:"timescale"`
	NextSequenceNumber uint32 `json:"next_sequence_number"`
}

// RemuxRawAudioRequest configures one GBRA v1 raw-audio segment extraction job.
type RemuxRawAudioRequest struct {
	StreamIndex   int
	StartMS       int64
	EndMS         int64
	IsLastSegment bool
	ArenaOffset   int64
}

// RemuxRawAudioResult summarizes a completed remux_raw_audio job.
type RemuxRawAudioResult struct {
	BytesWritten   int64                `json:"bytes_written"`
	ArenaOffset    int64                `json:"arena_offset"`
	PacketCount    int                  `json:"packet_count"`
	BaseDecodeTime uint64               `json:"base_decode_time"`
	Timescale      uint32               `json:"timescale"`
	CodecID        cmaf.RawAudioCodecID `json:"codec_id"`
}

// ExtractTextSubsResult holds an extracted embedded text subtitle document.
type ExtractTextSubsResult struct {
	Data         []byte
	BytesWritten int64  `json:"bytes_written"`
	Format       string `json:"format"`
	CueCount     int    `json:"cue_count"`
}

// ExtractPGSWindowResult holds an extracted Blu-ray PGS `.sup` byte window.
type ExtractPGSWindowResult struct {
	Data         []byte
	BytesWritten int64 `json:"bytes_written"`
	ArenaOffset  int64 `json:"arena_offset"`
	PacketCount  int   `json:"packet_count"`
}

// RustRemuxEngine executes Tier-1 CMAF indexing, init/segment remuxing, GBRA
// raw-audio packing, and embedded text/PGS subtitle extraction on a resident
// lane-multiplexed Rust goby-cpu-worker Pool.
type RustRemuxEngine struct {
	pool *gpupool.Pool
}

// NewRustRemuxEngine wraps pool as a Tier-1 Rust remux engine.
func NewRustRemuxEngine(pool *gpupool.Pool) *RustRemuxEngine {
	return &RustRemuxEngine{pool: pool}
}

// Enabled reports whether the underlying Rust CPU worker pool is configured.
func (e *RustRemuxEngine) Enabled() bool {
	return e != nil && e.pool != nil && e.pool.Enabled()
}

func (e *RustRemuxEngine) resolveInput(
	ctx context.Context,
	in RustRemuxInput,
) (inFile *os.File, inputMode, inputURL string, cleanup func(), err error) {
	if in.File != nil {
		return in.File, "fd", "", func() {}, nil
	}
	if u := strings.TrimSpace(in.RangeURL); u != "" {
		lower := strings.ToLower(u)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return nil, "range_url", u, func() {}, nil
		}
		return nil, "local_file", u, func() {}, nil
	}
	if in.Backend != nil && strings.TrimSpace(in.RelPath) != "" {
		f, rURL, clean, oerr := openRustMediaJobInput(ctx, in.Backend, in.RelPath)
		if oerr != nil {
			return nil, "", "", nil, oerr
		}
		if f != nil {
			return f, "fd", "", clean, nil
		}
		return nil, "range_url", rURL, clean, nil
	}
	return nil, "", "", nil, errors.New("rust_remux: input requires File, RangeURL, or Backend+RelPath")
}

// BuildIndex opens an MKV/MP4 container on goby-cpu-worker and returns its
// keyframe/segment grid, video/audio/subtitle stream metadata, and HDR/DV config.
func (e *RustRemuxEngine) BuildIndex(
	ctx context.Context,
	input RustRemuxInput,
	gridMS int64,
	videoIdx int,
	audioIdxs []int,
) (*RemuxIndex, error) {
	if !e.Enabled() {
		return nil, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	if gridMS <= 0 {
		gridMS = cmaf.DefaultSegmentDurationMS
	}
	spec := struct {
		JobID              string `json:"job_id"`
		InputMode          string `json:"input_mode,omitempty"`
		InputURL           string `json:"input_url,omitempty"`
		InputFormat        string `json:"input_format,omitempty"`
		GridMS             int64  `json:"grid_ms"`
		VideoStreamIndex   int    `json:"video_stream_index"`
		AudioStreamIndices []int  `json:"audio_stream_indices,omitempty"`
	}{
		JobID:              fmt.Sprintf("remux-idx-%d", rustRemuxJobSeq.Add(1)),
		InputMode:          inputMode,
		InputURL:           inputURL,
		InputFormat:        input.InputFormat,
		GridMS:             gridMS,
		VideoStreamIndex:   videoIdx,
		AudioStreamIndices: append([]int(nil), audioIdxs...),
	}

	rawRes, err := e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindBuildIndex,
		spec,
		inFile,
		nil,
		false,
		nil,
	)
	if err != nil {
		return nil, err
	}
	var out RemuxIndex
	if err := json.Unmarshal(rawRes, &out); err != nil {
		return nil, fmt.Errorf("rust_remux: decode build_index output: %w", err)
	}
	return &out, nil
}

// BuildInit builds a standalone single-track CMAF init.mp4 (ftyp + moov) for
// streamIdx using goby-cpu-worker's resident memfd Slab (zero os.Pipe).
func (e *RustRemuxEngine) BuildInit(
	ctx context.Context,
	input RustRemuxInput,
	streamIdx int,
) ([]byte, error) {
	if !e.Enabled() {
		return nil, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	spec := struct {
		JobID       string `json:"job_id"`
		InputMode   string `json:"input_mode,omitempty"`
		InputURL    string `json:"input_url,omitempty"`
		InputFormat string `json:"input_format,omitempty"`
		StreamIndex int    `json:"stream_index"`
		TrackID     uint32 `json:"track_id"`
	}{
		JobID:       fmt.Sprintf("remux-init-%d", rustRemuxJobSeq.Add(1)),
		InputMode:   inputMode,
		InputURL:    inputURL,
		InputFormat: input.InputFormat,
		StreamIndex: streamIdx,
		TrackID:     1,
	}

	var out bytes.Buffer
	_, err = e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindRemuxInit,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			out.Reset()
			n, cerr := io.Copy(&out, io.LimitReader(r, maxRustRemuxInitBytes+1))
			if cerr != nil {
				return false, cerr
			}
			if n > maxRustRemuxInitBytes {
				return false, fmt.Errorf("rust_remux: init segment exceeds %d bytes", maxRustRemuxInitBytes)
			}
			return false, nil
		},
	)
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func buildRemuxSegmentSpec(inputMode, inputURL, inputFormat string, req RemuxSegmentRequest) any {
	trackID := req.TrackID
	if trackID == 0 {
		trackID = 1
	}
	seq := req.SequenceNumber
	if seq == 0 {
		seq = 1
	}
	return struct {
		JobID          string `json:"job_id"`
		InputMode      string `json:"input_mode,omitempty"`
		InputURL       string `json:"input_url,omitempty"`
		InputFormat    string `json:"input_format,omitempty"`
		StreamIndex    int    `json:"stream_index"`
		TrackID        uint32 `json:"track_id"`
		StartMS        int64  `json:"start_ms"`
		EndMS          int64  `json:"end_ms"`
		SequenceNumber uint32 `json:"sequence_number"`
		IsLastSegment  bool   `json:"is_last_segment,omitempty"`
		ArenaOffset    int64  `json:"arena_offset,omitempty"`
		IncludeStyp    *bool  `json:"include_styp,omitempty"`
	}{
		JobID:          fmt.Sprintf("remux-seg-%d", rustRemuxJobSeq.Add(1)),
		InputMode:      inputMode,
		InputURL:       inputURL,
		InputFormat:    inputFormat,
		StreamIndex:    req.StreamIndex,
		TrackID:        trackID,
		StartMS:        req.StartMS,
		EndMS:          req.EndMS,
		SequenceNumber: seq,
		IsLastSegment:  req.IsLastSegment,
		ArenaOffset:    max(int64(0), req.ArenaOffset),
		IncludeStyp:    req.IncludeStyp,
	}
}

// RemuxSegmentToArena writes a Tier-1 CMAF media segment (styp + moof + mdat)
// zero-copy straight into arena at req.ArenaOffset via SCM_RIGHTS without
// creating an output os.Pipe() or copying segment bytes onto the Go heap.
func (e *RustRemuxEngine) RemuxSegmentToArena(
	ctx context.Context,
	input RustRemuxInput,
	req RemuxSegmentRequest,
	arena *segcache.ArenaFile,
) (RemuxSegmentResult, error) {
	if !e.Enabled() {
		return RemuxSegmentResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	if arena == nil || arena.File() == nil {
		return RemuxSegmentResult{}, errors.New("rust_remux: nil arena file")
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return RemuxSegmentResult{}, err
	}
	defer cleanup()

	spec := buildRemuxSegmentSpec(inputMode, inputURL, input.InputFormat, req)
	rawRes, err := e.pool.RunJobWithFDsAndArenaInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindRemuxSegment,
		spec,
		inFile,
		nil,
		arena.File(),
		false,
		nil,
	)
	if err != nil {
		return RemuxSegmentResult{}, err
	}
	var res RemuxSegmentResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return RemuxSegmentResult{}, fmt.Errorf("rust_remux: decode remux_segment output: %w", err)
		}
	}
	return res, nil
}

// RemuxSegment remuxes a single Tier-1 CMAF media segment and returns its bytes.
func (e *RustRemuxEngine) RemuxSegment(
	ctx context.Context,
	input RustRemuxInput,
	req RemuxSegmentRequest,
) ([]byte, RemuxSegmentResult, error) {
	if !e.Enabled() {
		return nil, RemuxSegmentResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return nil, RemuxSegmentResult{}, err
	}
	defer cleanup()

	spec := buildRemuxSegmentSpec(inputMode, inputURL, input.InputFormat, req)
	var out bytes.Buffer
	rawRes, err := e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindRemuxSegment,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			out.Reset()
			n, cerr := io.Copy(&out, io.LimitReader(r, maxRustRemuxSegBytes+1))
			if cerr != nil {
				return false, cerr
			}
			if n > maxRustRemuxSegBytes {
				return false, fmt.Errorf("rust_remux: segment exceeds %d bytes", maxRustRemuxSegBytes)
			}
			return false, nil
		},
	)
	if err != nil {
		return nil, RemuxSegmentResult{}, err
	}
	var res RemuxSegmentResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return nil, RemuxSegmentResult{}, fmt.Errorf("rust_remux: decode remux_segment output: %w", err)
		}
	}
	return out.Bytes(), res, nil
}

func buildRemuxRawAudioSpec(inputMode, inputURL, inputFormat string, req RemuxRawAudioRequest) any {
	return struct {
		JobID         string `json:"job_id"`
		InputMode     string `json:"input_mode,omitempty"`
		InputURL      string `json:"input_url,omitempty"`
		InputFormat   string `json:"input_format,omitempty"`
		StreamIndex   int    `json:"stream_index"`
		StartMS       int64  `json:"start_ms"`
		EndMS         int64  `json:"end_ms"`
		IsLastSegment bool   `json:"is_last_segment,omitempty"`
		ArenaOffset   int64  `json:"arena_offset,omitempty"`
	}{
		JobID:         fmt.Sprintf("remux-gbra-%d", rustRemuxJobSeq.Add(1)),
		InputMode:     inputMode,
		InputURL:      inputURL,
		InputFormat:   inputFormat,
		StreamIndex:   req.StreamIndex,
		StartMS:       req.StartMS,
		EndMS:         req.EndMS,
		IsLastSegment: req.IsLastSegment,
		ArenaOffset:   max(int64(0), req.ArenaOffset),
	}
}

// RemuxRawAudioToArena packs a GBRA v1 raw-audio segment directly into arena
// with zero Go heap copy.
func (e *RustRemuxEngine) RemuxRawAudioToArena(
	ctx context.Context,
	input RustRemuxInput,
	req RemuxRawAudioRequest,
	arena *segcache.ArenaFile,
) (RemuxRawAudioResult, error) {
	if !e.Enabled() {
		return RemuxRawAudioResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	if arena == nil || arena.File() == nil {
		return RemuxRawAudioResult{}, errors.New("rust_remux: nil arena file")
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return RemuxRawAudioResult{}, err
	}
	defer cleanup()

	spec := buildRemuxRawAudioSpec(inputMode, inputURL, input.InputFormat, req)
	rawRes, err := e.pool.RunJobWithFDsAndArenaInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindRemuxRawAudio,
		spec,
		inFile,
		nil,
		arena.File(),
		false,
		nil,
	)
	if err != nil {
		return RemuxRawAudioResult{}, err
	}
	var res RemuxRawAudioResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return RemuxRawAudioResult{}, fmt.Errorf("rust_remux: decode remux_raw_audio output: %w", err)
		}
	}
	return res, nil
}

// RemuxRawAudio extracts a GBRA v1 raw-audio segment for WASM audio decoding.
func (e *RustRemuxEngine) RemuxRawAudio(
	ctx context.Context,
	input RustRemuxInput,
	req RemuxRawAudioRequest,
) ([]byte, RemuxRawAudioResult, error) {
	if !e.Enabled() {
		return nil, RemuxRawAudioResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return nil, RemuxRawAudioResult{}, err
	}
	defer cleanup()

	spec := buildRemuxRawAudioSpec(inputMode, inputURL, input.InputFormat, req)
	var out bytes.Buffer
	rawRes, err := e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindRemuxRawAudio,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			out.Reset()
			n, cerr := io.Copy(&out, io.LimitReader(r, maxRustRemuxSegBytes+1))
			if cerr != nil {
				return false, cerr
			}
			if n > maxRustRemuxSegBytes {
				return false, fmt.Errorf("rust_remux: raw audio segment exceeds %d bytes", maxRustRemuxSegBytes)
			}
			return false, nil
		},
	)
	if err != nil {
		return nil, RemuxRawAudioResult{}, err
	}
	var res RemuxRawAudioResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return nil, RemuxRawAudioResult{}, fmt.Errorf("rust_remux: decode remux_raw_audio output: %w", err)
		}
	}
	return out.Bytes(), res, nil
}

// ExtractTextSubtitles extracts embedded text subtitle cues (vtt/srt/ass/ssa)
// for streamIdx using AVDISCARD_ALL on non-target streams and resident Slab IPC.
func (e *RustRemuxEngine) ExtractTextSubtitles(
	ctx context.Context,
	input RustRemuxInput,
	streamIdx int,
	format string,
	startMS, endMS int64,
) (ExtractTextSubsResult, error) {
	if !e.Enabled() {
		return ExtractTextSubsResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return ExtractTextSubsResult{}, err
	}
	defer cleanup()

	spec := struct {
		JobID        string `json:"job_id"`
		InputMode    string `json:"input_mode,omitempty"`
		InputURL     string `json:"input_url,omitempty"`
		InputFormat  string `json:"input_format,omitempty"`
		StreamIndex  int    `json:"stream_index"`
		OutputFormat string `json:"output_format,omitempty"`
		StartMS      int64  `json:"start_ms,omitempty"`
		EndMS        int64  `json:"end_ms,omitempty"`
	}{
		JobID:        fmt.Sprintf("remux-sub-%d", rustRemuxJobSeq.Add(1)),
		InputMode:    inputMode,
		InputURL:     inputURL,
		InputFormat:  input.InputFormat,
		StreamIndex:  streamIdx,
		OutputFormat: format,
		StartMS:      startMS,
		EndMS:        endMS,
	}

	var out bytes.Buffer
	rawRes, err := e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindExtractTextSubs,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			out.Reset()
			n, cerr := io.Copy(&out, io.LimitReader(r, maxRustRemuxSubBytes+1))
			if cerr != nil {
				return false, cerr
			}
			if n > maxRustRemuxSubBytes {
				return false, fmt.Errorf("rust_remux: text subtitle output exceeds %d bytes", maxRustRemuxSubBytes)
			}
			return false, nil
		},
	)
	if err != nil {
		return ExtractTextSubsResult{}, err
	}
	var res ExtractTextSubsResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return ExtractTextSubsResult{}, fmt.Errorf("rust_remux: decode extract_text_subs output: %w", err)
		}
	}
	res.Data = out.Bytes()
	return res, nil
}

// ExtractPGSWindow extracts a Blu-ray PGS `.sup` window [startMS, endMS) for
// streamIdx using AVDISCARD_ALL on non-target streams.
func (e *RustRemuxEngine) ExtractPGSWindow(
	ctx context.Context,
	input RustRemuxInput,
	streamIdx int,
	startMS, endMS int64,
) (ExtractPGSWindowResult, error) {
	if !e.Enabled() {
		return ExtractPGSWindowResult{}, fmt.Errorf("%w: rust remux cpu pool disabled", gpupool.ErrHelperUnavailable)
	}
	inFile, inputMode, inputURL, cleanup, err := e.resolveInput(ctx, input)
	if err != nil {
		return ExtractPGSWindowResult{}, err
	}
	defer cleanup()

	spec := struct {
		JobID       string `json:"job_id"`
		InputMode   string `json:"input_mode,omitempty"`
		InputURL    string `json:"input_url,omitempty"`
		InputFormat string `json:"input_format,omitempty"`
		StreamIndex int    `json:"stream_index"`
		StartMS     int64  `json:"start_ms,omitempty"`
		EndMS       int64  `json:"end_ms,omitempty"`
	}{
		JobID:       fmt.Sprintf("remux-pgs-%d", rustRemuxJobSeq.Add(1)),
		InputMode:   inputMode,
		InputURL:    inputURL,
		InputFormat: input.InputFormat,
		StreamIndex: streamIdx,
		StartMS:     startMS,
		EndMS:       endMS,
	}

	var out bytes.Buffer
	rawRes, err := e.pool.RunJobWithFDsInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindExtractPGSWindow,
		spec,
		inFile,
		nil,
		true,
		func(r io.Reader) (bool, error) {
			out.Reset()
			n, cerr := io.Copy(&out, io.LimitReader(r, maxRustRemuxSubBytes+1))
			if cerr != nil {
				return false, cerr
			}
			if n > maxRustRemuxSubBytes {
				return false, fmt.Errorf("rust_remux: PGS window output exceeds %d bytes", maxRustRemuxSubBytes)
			}
			return false, nil
		},
	)
	if err != nil {
		return ExtractPGSWindowResult{}, err
	}
	var res ExtractPGSWindowResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &res); err != nil {
			return ExtractPGSWindowResult{}, fmt.Errorf("rust_remux: decode extract_pgs_window output: %w", err)
		}
	}
	res.Data = out.Bytes()
	return res, nil
}
