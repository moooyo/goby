package compute

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/stream"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
)

const defaultHelperGridMS int64 = 4000

// HelperPayloadInput captures the normalized parameters required to construct a
// resident Rust goby-gpu-helper JobStartPayload across both local goby nodes
// and remote goby-worker nodes.
type HelperPayloadInput struct {
	JobID            string
	StreamKey        string
	Mode             string
	InputMode        string
	InputURL         string
	DemuxInputFormat string
	StartMS          int64
	StartSegment     int
	GridDurationMS   int64
	UseAudioSchedule bool
	AudioSchedule    []cmaf.SegmentSpec
	WindowSpec       *ffmpeg.WindowTranscodeSpec
	AudioSpec        *ffmpeg.AudioTranscodeSpec
}

// BuildHelperPayload is the single source of truth translating a Window/Audio
// transcode spec + HardwareMatrix into a helperwire.JobStartPayload for Rust
// goby-gpu-helper, with zero CLI ffmpeg arg scraping.
func BuildHelperPayload(
	in HelperPayloadInput,
	defaultHW ffmpeg.HardwareMatrix,
) (payload helperwire.JobStartPayload, durMS int64, chunked bool, err error) {
	gridMS := in.GridDurationMS
	if gridMS <= 0 {
		gridMS = defaultHelperGridMS
	}

	var wireSchedule []helperwire.SegmentWindow
	if len(in.AudioSchedule) > 0 {
		wireSchedule = make([]helperwire.SegmentWindow, len(in.AudioSchedule))
		for i, seg := range in.AudioSchedule {
			wireSchedule[i] = helperwire.SegmentWindow{
				StartMS: seg.StartMS,
				EndMS:   seg.EndMS,
			}
		}
	}

	payload = helperwire.JobStartPayload{
		JobID:                   in.JobID,
		StreamKey:               in.StreamKey,
		Mode:                    in.Mode,
		InputMode:               in.InputMode,
		InputURL:                in.InputURL,
		VideoStreamIndex:        -1,
		AudioStreamIndex:        -1,
		VAAPIVulkanReverseHWMap: defaultHW.Filters.VAAPIVulkanReverseHWMap,
		OutputFraming:           helperwire.FramingMediaFrameV1,
		StartSegment:            max(0, in.StartSegment),
		SegmentSchedule:         wireSchedule,
	}

	switch in.Mode {
	case ModeWindowCMAF:
		if in.WindowSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		s := *in.WindowSpec
		if s.GridDurationMS <= 0 {
			s.GridDurationMS = gridMS
		}
		if s.StartMS == 0 && in.StartMS > 0 {
			s.StartMS = in.StartMS
		}
		if chunkMS := ffmpeg.EffectiveChunkDurationMS(s.GridDurationMS, s.ChunkDurationMS); chunkMS > 0 && chunkMS < s.GridDurationMS {
			chunked = true
		}

		hw := defaultHW
		if s.Hardware.Backend != "" {
			hw = s.Hardware
		}
		sel := hw.SelectBackend(ffmpeg.BackendRequest{
			SourceCodec:      s.SourceCodec,
			SourceBitDepth:   s.SourceBitDepth,
			SourceChroma:     s.SourceChroma,
			SourceHDR:        s.SourceHDR,
			SourceInterlaced: s.SourceInterlaced,
			PreserveHDR:      s.PreserveHDR,
			TargetCodec:      s.VideoCodec,
			TargetBitDepth:   s.TargetBitDepth,
			BurnSubtitle:     s.BurnSubtitlePath != "" || len(s.BurnSubtitleData) > 0 || strings.TrimSpace(s.BurnSubtitleCodec) != "",
		})

		payload.InputFormat = s.InputFormat
		if payload.InputFormat == "" && payload.InputMode == InputModeDemuxStream && in.DemuxInputFormat != "" {
			payload.InputFormat = in.DemuxInputFormat
		}
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.GridDurationMS
		payload.ChunkDurationMS = s.ChunkDurationMS
		payload.VideoStreamIndex = s.VideoStreamIndex
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.VideoCodec = s.VideoCodec
		payload.AudioCodec = s.AudioCodec
		payload.TargetWidth = s.TargetWidth
		payload.TargetHeight = s.TargetHeight
		payload.VideoBitrateBPS = s.VideoBitrateBPS
		payload.TargetBitDepth = s.TargetBitDepth
		payload.AudioChannels = s.AudioChannels
		payload.AudioBitrateBPS = s.AudioBitrateBPS
		payload.AudioSampleRate = s.AudioSampleRate
		payload.SourceCodec = s.SourceCodec
		payload.SourceBitDepth = s.SourceBitDepth
		payload.SourceHDR = s.SourceHDR
		payload.SourceInterlaced = s.SourceInterlaced
		payload.PreserveHDR = s.PreserveHDR
		payload.VAAPIVulkanReverseHWMap = hw.Filters.VAAPIVulkanReverseHWMap
		payload.DecodeBackend = sel.Decode
		payload.FilterBackend = sel.Filter
		payload.EncodeBackend = sel.Encode
		payload.Threads = s.Threads
		payload.BurnSubtitlePath = s.BurnSubtitlePath
		payload.BurnSubtitleCodec = s.BurnSubtitleCodec
		if s.BurnSubtitleStreamIndex >= 0 {
			idx := s.BurnSubtitleStreamIndex
			payload.BurnSubtitleStreamIndex = &idx
		}
		return payload, s.DurationMS, chunked, nil

	case ModeAudioCMAF:
		if in.AudioSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		s := *in.AudioSpec
		if s.SegmentDurationMS <= 0 {
			s.SegmentDurationMS = gridMS
		}
		if in.UseAudioSchedule {
			s.StartMS = in.StartMS
		} else if s.StartMS == 0 && in.StartMS > 0 {
			s.StartMS = in.StartMS
		}
		payload.InputFormat = s.InputFormat
		if payload.InputFormat == "" && payload.InputMode == InputModeDemuxStream && in.DemuxInputFormat != "" {
			payload.InputFormat = in.DemuxInputFormat
		}
		payload.StartMS = s.StartMS
		payload.PreRollMS = s.PreRollMS
		payload.DurationMS = s.DurationMS
		payload.GridDurationMS = s.SegmentDurationMS
		payload.AudioStreamIndex = s.AudioStreamIndex
		payload.AudioCodec = s.AudioCodec
		payload.AudioChannels = s.Channels
		payload.AudioBitrateBPS = s.BitrateBPS
		payload.AudioSampleRate = s.SampleRate
		payload.DecodeBackend = ffmpeg.BackendSoftware
		payload.FilterBackend = ffmpeg.BackendSoftware
		payload.EncodeBackend = ffmpeg.BackendSoftware
		payload.Threads = s.Threads
		return payload, s.DurationMS, false, nil

	default:
		return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, in.Mode)
	}
}

// CMAFConsumeOptions configures the shared fMP4 output pipeline consumed from
// goby-gpu-helper across both continuous local streams and bounded remote batches.
type CMAFConsumeOptions struct {
	StartSegment  int
	GridMS        int64
	Chunked       bool
	MaxSegments   int // 0 = continuous until EOF; >0 = stop cleanly once N final segments emitted
	AudioSchedule []cmaf.SegmentSpec
	SplitOpts     stream.StreamSplitOptions
	ErrorOnInitEOF bool
}

// ConsumeCMAFStream parses the fMP4 byte stream emitted by goby-gpu-helper using
// AudioScheduleAligner (when AudioSchedule is non-empty) or StreamSplitter +
// SegmentChunker, invoking emit(-1, init, true) followed by each media chunk.
// Returns windowReached=true when MaxSegments completed segments were emitted.
func ConsumeCMAFStream(
	r io.Reader,
	opts CMAFConsumeOptions,
	emit func(segIndex int, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	startSeg := opts.StartSegment
	if startSeg < 0 {
		startSeg = 0
	}
	gridMS := opts.GridMS
	if gridMS <= 0 {
		gridMS = defaultHelperGridMS
	}

	if len(opts.AudioSchedule) > 0 {
		aligner := stream.NewAudioScheduleAligner(r, opts.AudioSchedule, uint32(startSeg+1), opts.SplitOpts)
		initSeg, ierr := aligner.ReadInit()
		if ierr != nil {
			if errors.Is(ierr, io.EOF) && !opts.ErrorOnInitEOF {
				return false, nil
			}
			return false, fmt.Errorf("read cmaf init: %w", ierr)
		}
		if err := emit(-1, initSeg, true); err != nil {
			return false, err
		}
		emitted := 0
		for {
			if opts.MaxSegments > 0 && emitted >= opts.MaxSegments {
				return true, nil
			}
			frag, ferr := aligner.NextAlignedFragment()
			if errors.Is(ferr, io.EOF) {
				return false, nil
			}
			if ferr != nil {
				return false, fmt.Errorf("read cmaf fragment: %w", ferr)
			}
			if err := emit(startSeg+emitted, frag.Bytes, true); err != nil {
				return false, err
			}
			emitted++
		}
	}

	splitter := stream.NewStreamSplitter(r, opts.SplitOpts)
	initSeg, ierr := splitter.ReadInit()
	if ierr != nil {
		if errors.Is(ierr, io.EOF) && !opts.ErrorOnInitEOF {
			return false, nil
		}
		return false, fmt.Errorf("read cmaf init: %w", ierr)
	}
	if err := emit(-1, initSeg, true); err != nil {
		return false, err
	}

	chunker := stream.NewSegmentChunker(splitter, startSeg, gridMS, opts.Chunked)
	completed := 0
	for {
		if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
			return true, nil
		}
		ch, ferr := chunker.NextChunk()
		if errors.Is(ferr, io.EOF) {
			return false, nil
		}
		if ferr != nil {
			return false, fmt.Errorf("read cmaf fragment: %w", ferr)
		}
		if err := emit(ch.Index, ch.Data, ch.IsFinal); err != nil {
			return false, err
		}
		if ch.IsFinal {
			completed++
		}
	}
}

// ConsumeHelperOutput consumes output from goby-gpu-helper, automatically
// taking the zero-reparse 32-byte mediaframe.v1 fast path whenever the stream
// begins with the "GF" magic header (including Rust-aligned hybrid audio
// schedules), and falling back to ConsumeCMAFStream only for raw fMP4 streams.
func ConsumeHelperOutput(
	r io.Reader,
	opts CMAFConsumeOptions,
	emit func(segIndex int, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	br := bufio.NewReaderSize(r, 64<<10)
	magic, perr := br.Peek(2)
	if perr != nil {
		if errors.Is(perr, io.EOF) && !opts.ErrorOnInitEOF {
			return false, nil
		}
		if errors.Is(perr, io.EOF) {
			return false, fmt.Errorf("read cmaf init: %w", perr)
		}
		return false, fmt.Errorf("peek helper output: %w", perr)
	}
	if magic[0] == mediaframe.Magic[0] && magic[1] == mediaframe.Magic[1] {
		return ConsumeMediaFrameStream(br, opts, emit)
	}
	return ConsumeCMAFStream(br, opts, emit)
}

// ConsumeMediaFrameStream consumes a structured 32-byte mediaframe.v1 stream
// directly from goby-gpu-helper with ZERO ISO BMFF / fMP4 box re-parsing,
// invoking emit(-1, init, true) for TypeInit and emit(segIdx, payload, isFinal)
// for each TypePart up to opts.MaxSegments completed segments.
//
// When opts.Chunked is false, multiple parts belonging to the same segment are
// coalesced until FlagFinalPart so callers receive one complete segment per emit.
func ConsumeMediaFrameStream(
	r io.Reader,
	opts CMAFConsumeOptions,
	emit func(segIndex int, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	fr := mediaframe.NewReader(r)
	completed := 0
	initSeen := false
	var (
		accSeg int = -1
		accBuf []byte
	)
	for {
		if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
			return true, nil
		}
		f, rerr := fr.ReadFrame()
		if errors.Is(rerr, io.EOF) {
			if !initSeen && opts.ErrorOnInitEOF {
				return false, fmt.Errorf("read cmaf init: %w", io.EOF)
			}
			return false, nil
		}
		if rerr != nil {
			return false, fmt.Errorf("read mediaframe: %w", rerr)
		}
		switch f.Header.Type {
		case mediaframe.TypeHeartbeat, mediaframe.TypeSegDone:
			continue
		case mediaframe.TypeInit:
			initSeen = true
			if err := emit(-1, f.Payload, true); err != nil {
				return false, err
			}
		case mediaframe.TypePart:
			segIdx := int(f.Header.SegIndex)
			isFinal := f.Header.IsFinalPart()
			if opts.Chunked {
				if err := emit(segIdx, f.Payload, isFinal); err != nil {
					return false, err
				}
				if isFinal {
					completed++
				}
			} else {
				if accSeg != segIdx && len(accBuf) > 0 {
					if err := emit(accSeg, accBuf, true); err != nil {
						return false, err
					}
					completed++
					accBuf = nil
					if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
						return true, nil
					}
				}
				accSeg = segIdx
				if isFinal && len(accBuf) == 0 {
					if err := emit(segIdx, f.Payload, true); err != nil {
						return false, err
					}
					completed++
					accSeg = -1
				} else {
					accBuf = append(accBuf, f.Payload...)
					if isFinal {
						if err := emit(segIdx, accBuf, true); err != nil {
							return false, err
						}
						completed++
						accBuf = nil
						accSeg = -1
					}
				}
			}
		case mediaframe.TypeEOS:
			if len(accBuf) > 0 && accSeg >= 0 {
				if err := emit(accSeg, accBuf, true); err != nil {
					return false, err
				}
			}
			return false, nil
		case mediaframe.TypeError:
			ep, derr := mediaframe.DecodeErrorPayload(f.Payload)
			if derr != nil {
				return false, fmt.Errorf("mediaframe remote error: %s", string(f.Payload))
			}
			return false, fmt.Errorf("mediaframe remote error (%s): %s", ep.Code, ep.Message)
		}
	}
}
