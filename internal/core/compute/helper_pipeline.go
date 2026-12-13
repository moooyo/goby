package compute

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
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
		payload.BurnSubtitleFontsDir = s.BurnSubtitleFontsDir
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

// MediaFrameConsumeOptions configures the zero-reparse 32-byte mediaframe.v1
// output consumer shared by local HelperPoolRunner and remote goby-worker.
type MediaFrameConsumeOptions struct {
	Chunked        bool
	MaxSegments    int  // 0 = continuous until EOS/EOF; >0 = stop once N final segments emitted
	ErrorOnInitEOF bool
	RequireEOS     bool // when true, raw io.EOF before TypeEOS returns io.ErrUnexpectedEOF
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
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	return ConsumeMediaFrameStreamParts(r, opts, func(segIndex int, _ mediaframe.Header, data []byte, isFinal bool) error {
		return emit(segIndex, data, isFinal)
	})
}

// ConsumeMediaFrameStreamParts consumes a structured 32-byte mediaframe.v1 stream
// directly from goby-gpu-helper while preserving every frame's verbatim
// mediaframe.Header metadata (StartUS, DurationUS, PartIndex, Flags) end-to-end.
func ConsumeMediaFrameStreamParts(
	r io.Reader,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	fr := mediaframe.NewReader(r)
	completed := 0
	initSeen := false
	openSeg := -1
	lastFinalizedSeg := -1
	var (
		accSeg   int = -1
		accHdr   mediaframe.Header
		accDurUS uint64
		accBuf   []byte
	)
	flushAccum := func() error {
		if len(accBuf) == 0 || accSeg < 0 {
			accBuf = nil
			accSeg = -1
			accDurUS = 0
			return nil
		}
		accHdr.Flags |= mediaframe.FlagFinalPart
		if accDurUS > uint64(0xFFFFFFFF) {
			accHdr.DurationUS = 0xFFFFFFFF
		} else {
			accHdr.DurationUS = uint32(accDurUS)
		}
		accHdr.PayloadLen = uint32(len(accBuf))
		seg := accSeg
		hdr := accHdr
		buf := accBuf
		accBuf = nil
		accSeg = -1
		accDurUS = 0
		return emit(seg, hdr, buf, true)
	}
	for {
		if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
			return true, nil
		}
		f, rerr := fr.ReadFrame()
		if errors.Is(rerr, io.EOF) {
			if !initSeen && opts.ErrorOnInitEOF {
				return false, fmt.Errorf("read cmaf init: %w", io.EOF)
			}
			if opts.RequireEOS {
				return false, io.ErrUnexpectedEOF
			}
			return false, nil
		}
		if rerr != nil {
			return false, fmt.Errorf("read mediaframe: %w", rerr)
		}
		switch f.Header.Type {
		case mediaframe.TypeHeartbeat:
			continue
		case mediaframe.TypeSegDone:
			if f.Header.SegIndex == mediaframe.NoSegment {
				continue
			}
			segIdx := int(f.Header.SegIndex)
			if opts.Chunked {
				if segIdx != lastFinalizedSeg && (openSeg == segIdx || segIdx >= 0) {
					if err := emit(segIdx, f.Header, nil, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					openSeg = -1
					completed++
				}
			} else {
				if accSeg == segIdx && len(accBuf) > 0 && segIdx != lastFinalizedSeg {
					if err := flushAccum(); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
				}
			}
		case mediaframe.TypeInit:
			initSeen = true
			if err := emit(-1, f.Header, f.Payload, true); err != nil {
				return false, err
			}
		case mediaframe.TypePart:
			segIdx := int(f.Header.SegIndex)
			isFinal := f.Header.IsFinalPart()
			if opts.Chunked {
				if openSeg >= 0 && openSeg != segIdx && openSeg != lastFinalizedSeg {
					if err := emit(openSeg, mediaframe.Header{Type: mediaframe.TypeSegDone, SegIndex: uint32(openSeg)}, nil, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
					if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
						return true, nil
					}
				}
				if err := emit(segIdx, f.Header, f.Payload, isFinal); err != nil {
					return false, err
				}
				if isFinal {
					lastFinalizedSeg = segIdx
					openSeg = -1
					completed++
				} else {
					openSeg = segIdx
				}
			} else {
				if accSeg != segIdx && len(accBuf) > 0 {
					prevSeg := accSeg
					if err := flushAccum(); err != nil {
						return false, err
					}
					lastFinalizedSeg = prevSeg
					completed++
					if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
						return true, nil
					}
				}
				if isFinal && len(accBuf) == 0 {
					if err := emit(segIdx, f.Header, f.Payload, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
					accSeg = -1
					accDurUS = 0
				} else {
					if len(accBuf) == 0 {
						accSeg = segIdx
						accHdr = f.Header
						accHdr.PartIndex = 0
						accDurUS = 0
					}
					accDurUS += uint64(f.Header.DurationUS)
					accHdr.Flags |= f.Header.Flags & (mediaframe.FlagVideo | mediaframe.FlagAudio | mediaframe.FlagDiscont)
					accBuf = append(accBuf, f.Payload...)
					if isFinal {
						if err := flushAccum(); err != nil {
							return false, err
						}
						lastFinalizedSeg = segIdx
						completed++
					}
				}
			}
		case mediaframe.TypeEOS:
			if opts.Chunked {
				if openSeg >= 0 && openSeg != lastFinalizedSeg {
					if err := emit(openSeg, mediaframe.Header{Type: mediaframe.TypeSegDone, SegIndex: uint32(openSeg)}, nil, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
				}
			} else if len(accBuf) > 0 && accSeg >= 0 {
				prevSeg := accSeg
				if err := flushAccum(); err != nil {
					return false, err
				}
				lastFinalizedSeg = prevSeg
				completed++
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
