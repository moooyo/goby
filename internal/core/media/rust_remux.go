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
	"github.com/moooyo/goby/internal/platform/netguard"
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
//   - RangeURL (a loopback HTTP Range proxy URL or local file path), or
//   - Backend + RelPath (resolved automatically to a POSIX FD, loopback range bridge URL, or temp file).
type RustRemuxInput struct {
	File        *os.File
	RangeURL    string
	Backend     storage.Backend
	RelPath     string
	InputFormat string
	// StreamKey optionally identifies the logical asset revision (for example
	// "asset:42:r1") so stateless CPU worker pool dispatch routes repeated
	// indexing, remux, and subtitle jobs to the same warm DemuxCache worker.
	StreamKey string
}

func remuxStreamKey(in RustRemuxInput) string {
	if k := strings.TrimSpace(in.StreamKey); k != "" {
		return k
	}
	if p := strings.TrimSpace(in.RelPath); p != "" {
		return "path:" + p
	}
	if in.File != nil {
		if name := strings.TrimSpace(in.File.Name()); name != "" {
			return "fd:" + name
		}
	}
	if u := strings.TrimSpace(in.RangeURL); u != "" {
		return "url:" + u
	}
	return ""
}

func wrapRemuxSpec(spec any, in RustRemuxInput) any {
	if sk := remuxStreamKey(in); sk != "" {
		return gpupool.KeyedSpec{Spec: spec, StreamKey: sk}
	}
	return spec
}

// Wire types generated from internal/kernel/helperwire/schema.json.
type (
	RemuxColorInfo     = helperwire.IndexColorInfo
	RemuxVideoTrack    = helperwire.IndexVideoTrack
	RemuxAudioTrack    = helperwire.IndexAudioTrack
	RemuxSubtitleTrack = helperwire.IndexSubtitleTrack
	RemuxKeyframe      = helperwire.IndexKeyframe
	RemuxSegmentEntry  = helperwire.IndexSegmentSpec
)

// RemuxIndex wraps helperwire.BuildIndexResult to attach CMAF conversion
// methods while preserving exact wire fields and JSON tags.
type RemuxIndex helperwire.BuildIndexResult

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

// RemuxSegmentResult is the generated wire result for a completed remux_segment job.
type RemuxSegmentResult = helperwire.RemuxSegmentResult

// RemuxRawAudioRequest configures one GBRA v1 raw-audio segment extraction job.
type RemuxRawAudioRequest struct {
	StreamIndex   int
	StartMS       int64
	EndMS         int64
	IsLastSegment bool
	ArenaOffset   int64
}

// RemuxRawAudioResult is the generated wire result for a completed remux_raw_audio job.
type RemuxRawAudioResult = helperwire.RemuxRawAudioResult

// ExtractTextSubsResult holds an extracted embedded text subtitle document
// alongside the metadata decoded from helperwire.ExtractTextSubsResult.
type ExtractTextSubsResult struct {
	Data         []byte
	BytesWritten int64
	Format       string
	CueCount     int
}

// ExtractPGSWindowResult holds an extracted Blu-ray PGS `.sup` byte window
// alongside the metadata decoded from helperwire.ExtractPGSWindowResult.
type ExtractPGSWindowResult struct {
	Data         []byte
	BytesWritten int64
	ArenaOffset  int64
	PacketCount  int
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
			if !strings.HasPrefix(lower, "http://") || !netguard.IsLoopbackURL(u) {
				return nil, "", "", nil, fmt.Errorf("rust_remux: %w: non-loopback range_url rejected", netguard.ErrBlockedAddress)
			}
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
	spec := helperwire.BuildIndexSpec{
		JobID:              fmt.Sprintf("remux-idx-%d", rustRemuxJobSeq.Add(1)),
		InputMode:          inputMode,
		InputURL:           inputURL,
		InputFormat:        input.InputFormat,
		GridMS:             gridMS,
		VideoStreamIndex:   videoIdx,
		AudioStreamIndices: append([]int(nil), audioIdxs...),
	}

	var (
		arena       *segcache.ArenaFile
		arenaOSFile *os.File
	)
	if a, aErr := segcache.NewArenaFile(); aErr == nil {
		arena = a
		arenaOSFile = a.File()
		defer func() { _ = arena.Release() }()
	}

	rawRes, err := e.pool.RunJobWithFDsAndArenaInLane(
		ctx,
		helperwire.LaneInteractive,
		helperwire.JobKindBuildIndex,
		wrapRemuxSpec(spec, input),
		inFile,
		nil,
		arenaOSFile,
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

	spec := helperwire.RemuxInitSpec{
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
		wrapRemuxSpec(spec, input),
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

func buildRemuxSegmentSpec(inputMode, inputURL, inputFormat string, req RemuxSegmentRequest) helperwire.RemuxSegmentSpec {
	trackID := req.TrackID
	if trackID == 0 {
		trackID = 1
	}
	seq := req.SequenceNumber
	if seq == 0 {
		seq = 1
	}
	return helperwire.RemuxSegmentSpec{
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
		wrapRemuxSpec(spec, input),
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
		wrapRemuxSpec(spec, input),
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

func buildRemuxRawAudioSpec(inputMode, inputURL, inputFormat string, req RemuxRawAudioRequest) helperwire.RemuxRawAudioSpec {
	return helperwire.RemuxRawAudioSpec{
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
		wrapRemuxSpec(spec, input),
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
		wrapRemuxSpec(spec, input),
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

	spec := helperwire.ExtractTextSubsSpec{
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
		wrapRemuxSpec(spec, input),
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
	var meta helperwire.ExtractTextSubsResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &meta); err != nil {
			return ExtractTextSubsResult{}, fmt.Errorf("rust_remux: decode extract_text_subs output: %w", err)
		}
	}
	return ExtractTextSubsResult{
		Data:         out.Bytes(),
		BytesWritten: meta.BytesWritten,
		Format:       meta.Format,
		CueCount:     meta.CueCount,
	}, nil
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

	spec := helperwire.ExtractPGSWindowSpec{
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
		wrapRemuxSpec(spec, input),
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
	var meta helperwire.ExtractPGSWindowResult
	if len(rawRes) > 0 {
		if err := json.Unmarshal(rawRes, &meta); err != nil {
			return ExtractPGSWindowResult{}, fmt.Errorf("rust_remux: decode extract_pgs_window output: %w", err)
		}
	}
	return ExtractPGSWindowResult{
		Data:         out.Bytes(),
		BytesWritten: meta.BytesWritten,
		ArenaOffset:  meta.ArenaOffset,
		PacketCount:  meta.PacketCount,
	}, nil
}
