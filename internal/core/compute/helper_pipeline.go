package compute

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const defaultHelperGridMS int64 = 4000

// HelperPayloadInput captures the normalized parameters required to construct a
// resident Rust goby-media-worker JobStartPayload.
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
	WindowSpec       *hwspec.WindowTranscodeSpec
	AudioSpec        *hwspec.AudioTranscodeSpec
}

// BuildHelperPayload translates a Window/Audio transcode spec + HardwareMatrix
// into a helperwire.JobStartPayload for Rust goby-media-worker.
func BuildHelperPayload(
	in HelperPayloadInput,
	defaultHW hwspec.HardwareMatrix,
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
		JobID:            in.JobID,
		StreamKey:        in.StreamKey,
		Mode:             in.Mode,
		InputMode:        in.InputMode,
		InputURL:         in.InputURL,
		VideoStreamIndex: -1,
		AudioStreamIndex: -1,
		OutputFraming:    helperwire.FramingMediaFrameV1,
		StartSegment:     max(0, in.StartSegment),
		SegmentSchedule:  wireSchedule,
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
		if chunkMS := hwspec.EffectiveChunkDurationMS(s.GridDurationMS, s.ChunkDurationMS); chunkMS > 0 && chunkMS < s.GridDurationMS {
			chunked = true
		}

		hw := defaultHW
		if s.Hardware.Backend != "" {
			hw = s.Hardware
		}
		sel := hw.SelectBackend(hwspec.BackendRequest{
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
		payload.DecodeBackend = hwspec.BackendSoftware
		payload.FilterBackend = hwspec.BackendSoftware
		payload.EncodeBackend = hwspec.BackendSoftware
		payload.Threads = s.Threads
		return payload, s.DurationMS, false, nil

	default:
		return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, in.Mode)
	}
}

// MediaFrameConsumeOptions configures the zero-reparse 32-byte mediaframe.v1
// output consumer for local goby-media-worker streams.
type MediaFrameConsumeOptions struct {
	Chunked        bool
	MaxSegments    int // 0 = continuous until EOS/EOF; >0 = stop once N final segments emitted
	ErrorOnInitEOF bool
	RequireEOS     bool // when true, raw io.EOF before TypeEOS returns io.ErrUnexpectedEOF
}

// ConsumeMediaFrameStreamParts consumes a structured 32-byte mediaframe.v1 stream
// directly from goby-media-worker with ZERO ISO BMFF / fMP4 box re-parsing while
// preserving every frame's verbatim mediaframe.Header metadata (StartUS,
// DurationUS, PartIndex, Flags) end-to-end.
//
// When opts.Chunked is false, multiple parts belonging to the same segment are
// coalesced until FlagFinalPart so callers receive one complete segment per emit.
func ConsumeMediaFrameStreamParts(
	r io.Reader,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, hdr mediaframe.Header, data []byte, isFinal bool) error,
) (windowReached bool, err error) {
	return ConsumeMediaFrameArenaParts(r, nil, opts, func(segIndex int, part StreamPart, isFinal bool) error {
		raw, berr := part.Bytes()
		if berr != nil {
			return berr
		}
		return emit(segIndex, part.Header, raw, isFinal)
	})
}

// ConsumeMediaFrameArenaParts consumes a structured 32-byte mediaframe.v1 stream
// supporting both inline payloads (FlagArenaOffset == 0) and zero-copy shared
// Arena FD offset descriptors (FlagArenaOffset != 0). When opts.Chunked is false
// and consecutive parts of a segment are contiguous in arena, coalescing advances
// only the (offset, length) range with zero Go heap allocation or byte copying.
func ConsumeMediaFrameArenaParts(
	r io.Reader,
	arena *segcache.ArenaFile,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, part StreamPart, isFinal bool) error,
) (windowReached bool, err error) {
	fr := mediaframe.NewReader(r)
	completed := 0
	initSeen := false
	openSeg := -1
	lastFinalizedSeg := -1
	var (
		accSeg    int = -1
		accHdr    mediaframe.Header
		accDurUS  uint64
		accBuf    []byte
		accArena  *segcache.ArenaFile
		accOffset int64
		accLen    int64
	)
	hasAccum := func() bool {
		return len(accBuf) > 0 || (accArena != nil && accLen > 0)
	}
	resetAccum := func() {
		accBuf = nil
		accArena = nil
		accOffset = 0
		accLen = 0
		accSeg = -1
		accDurUS = 0
	}
	flushAccum := func() error {
		if !hasAccum() || accSeg < 0 {
			resetAccum()
			return nil
		}
		accHdr.Flags |= mediaframe.FlagFinalPart
		if accDurUS > uint64(0xFFFFFFFF) {
			accHdr.DurationUS = 0xFFFFFFFF
		} else {
			accHdr.DurationUS = uint32(accDurUS)
		}
		seg := accSeg
		hdr := accHdr
		var outPart StreamPart
		if accArena != nil && len(accBuf) == 0 {
			hdr.PayloadLen = uint32(accLen)
			outPart = StreamPart{
				Header: hdr,
				Arena:  accArena,
				Offset: accOffset,
				Length: accLen,
			}
		} else {
			hdr.PayloadLen = uint32(len(accBuf))
			outPart = StreamPart{
				Header: hdr,
				Data:   accBuf,
			}
		}
		resetAccum()
		return emit(seg, outPart, true)
	}
	appendAccum := func(part StreamPart) error {
		if !hasAccum() {
			accSeg = int(part.Header.SegIndex)
			accHdr = part.Header
			accHdr.PartIndex = 0
			accDurUS = 0
			if part.Arena != nil {
				accArena = part.Arena
				accOffset = part.Offset
				accLen = part.Length
			} else {
				accBuf = append(accBuf, part.Data...)
			}
		} else if accArena != nil && len(accBuf) == 0 && part.Arena == accArena && part.Offset == accOffset+accLen {
			accLen += part.Length
		} else {
			if accArena != nil && len(accBuf) == 0 {
				raw, rerr := accArena.ReadRange(accOffset, accLen)
				if rerr != nil {
					return rerr
				}
				accBuf = raw
				accArena = nil
				accOffset = 0
				accLen = 0
			}
			raw, rerr := part.Bytes()
			if rerr != nil {
				return rerr
			}
			accBuf = append(accBuf, raw...)
		}
		accDurUS += uint64(part.Header.DurationUS)
		accHdr.Flags |= part.Header.Flags & (mediaframe.FlagVideo | mediaframe.FlagAudio | mediaframe.FlagDiscont)
		return nil
	}

	for {
		if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
			return true, nil
		}
		f, rerr := fr.ReadFrameMeta()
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

		hdr := f.Header
		hdr.Flags &^= mediaframe.FlagArenaOffset

		makePart := func() (StreamPart, error) {
			if f.HasArena {
				if arena == nil {
					return StreamPart{}, errors.New("read mediaframe: received FlagArenaOffset without shared arena")
				}
				return StreamPart{
					Header: hdr,
					Arena:  arena,
					Offset: int64(f.ArenaOffset),
					Length: int64(hdr.PayloadLen),
				}, nil
			}
			return StreamPart{
				Header: hdr,
				Data:   f.Payload,
			}, nil
		}

		switch hdr.Type {
		case mediaframe.TypeHeartbeat:
			continue
		case mediaframe.TypeSegDone:
			if hdr.SegIndex == mediaframe.NoSegment {
				continue
			}
			segIdx := int(hdr.SegIndex)
			if opts.Chunked {
				if segIdx != lastFinalizedSeg && (openSeg == segIdx || segIdx >= 0) {
					if err := emit(segIdx, StreamPart{Header: hdr}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					openSeg = -1
					completed++
				}
			} else {
				if accSeg == segIdx && hasAccum() && segIdx != lastFinalizedSeg {
					if err := flushAccum(); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
				}
			}
		case mediaframe.TypeInit:
			initSeen = true
			part, perr := makePart()
			if perr != nil {
				return false, perr
			}
			if err := emit(-1, part, true); err != nil {
				return false, err
			}
		case mediaframe.TypePart:
			segIdx := int(hdr.SegIndex)
			isFinal := hdr.IsFinalPart()
			part, perr := makePart()
			if perr != nil {
				return false, perr
			}
			if opts.Chunked {
				if openSeg >= 0 && openSeg != segIdx && openSeg != lastFinalizedSeg {
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, SegIndex: uint32(openSeg)}}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
					if opts.MaxSegments > 0 && completed >= opts.MaxSegments {
						return true, nil
					}
				}
				if err := emit(segIdx, part, isFinal); err != nil {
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
				if accSeg != segIdx && hasAccum() {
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
				if isFinal && !hasAccum() {
					if err := emit(segIdx, part, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = segIdx
					completed++
					resetAccum()
				} else {
					if err := appendAccum(part); err != nil {
						return false, err
					}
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
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, SegIndex: uint32(openSeg)}}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
				}
			} else if hasAccum() && accSeg >= 0 {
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
