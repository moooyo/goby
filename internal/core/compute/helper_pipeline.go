package compute

import (
	"errors"
	"fmt"
	"io"

	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const defaultHelperGridMS int64 = 4000

// BuildHelperPayload translates a SegmentRequest + HardwareMatrix directly into
// a helperwire.JobStartPayload for Rust goby-media-worker.
func BuildHelperPayload(
	req SegmentRequest,
	jobID, inputMode, inputURL string,
	defaultHW hwspec.HardwareMatrix,
) (payload helperwire.JobStartPayload, durMS int64, chunked bool, err error) {
	startSeg := max(0, req.SegmentIndex)
	gridMS := req.GridDurationMS
	if gridMS <= 0 {
		gridMS = defaultHelperGridMS
	}
	useAudioSchedule := req.Mode == ModeAudioCMAF && len(req.SegmentSchedule) > startSeg
	startMS := int64(startSeg) * gridMS
	var wireSchedule []helperwire.SegmentWindow
	if useAudioSchedule {
		sched := req.SegmentSchedule[startSeg:]
		startMS = sched[0].StartMS
		wireSchedule = make([]helperwire.SegmentWindow, len(sched))
		for i, seg := range sched {
			wireSchedule[i] = helperwire.SegmentWindow{
				StartMS: seg.StartMS,
				EndMS:   seg.EndMS,
			}
		}
	}

	payload = helperwire.JobStartPayload{
		JobID:            jobID,
		StreamKey:        StreamKeyForRequest(req),
		Mode:             req.Mode,
		InputMode:        inputMode,
		InputURL:         inputURL,
		VideoStreamIndex: -1,
		AudioStreamIndex: -1,
		OutputFraming:    helperwire.FramingMediaFrameV1,
		StartSegment:     startSeg,
		SegmentSchedule:  wireSchedule,
	}

	switch req.Mode {
	case ModeWindowCMAF:
		if req.WindowSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: window_spec is required for %s", ErrUnsupportedInput, ModeWindowCMAF)
		}
		s := *req.WindowSpec
		if s.GridDurationMS <= 0 {
			s.GridDurationMS = gridMS
		}
		if s.StartMS == 0 {
			s.StartMS = startMS
		}
		if chunkMS := hwspec.EffectiveChunkDurationMS(s.GridDurationMS, s.ChunkDurationMS); chunkMS > 0 && chunkMS < s.GridDurationMS {
			chunked = true
		}

		hw := defaultHW
		if s.Hardware.Backend != "" {
			hw = s.Hardware
		}
		sel := hw.SelectBackend(s.BackendRequest())

		payload.InputFormat = s.InputFormat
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
		payload.DVProfile = s.DVProfile
		payload.DVBLCompatID = s.DVBLCompatID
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
		if req.AudioSpec == nil {
			return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: audio_spec is required for %s", ErrUnsupportedInput, ModeAudioCMAF)
		}
		s := *req.AudioSpec
		if s.SegmentDurationMS <= 0 {
			s.SegmentDurationMS = gridMS
		}
		if useAudioSchedule || (s.StartMS == 0 && startMS > 0) {
			s.StartMS = startMS
		}
		payload.InputFormat = s.InputFormat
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
		return helperwire.JobStartPayload{}, 0, false, fmt.Errorf("%w: unsupported mode %q", ErrUnsupportedInput, req.Mode)
	}
}

// MediaFrameConsumeOptions configures the zero-reparse 32-byte mediaframe.v1
// output consumer for local goby-media-worker streams.
type MediaFrameConsumeOptions struct {
	Chunked     bool
	MaxSegments int  // 0 = continuous until EOS/EOF; >0 = stop once N final segments emitted
	RequireEOS  bool // when true, raw io.EOF before TypeEOS returns io.ErrUnexpectedEOF
}

// arenaRangeCoalescer merges sequential CMAF parts into a single zero-copy
// contiguous byte range inside one ArenaFile whenever possible, falling back
// cleanly to an owned byte slice only when parts are non-contiguous, inline,
// or explicitly materialized (e.g. small init.mp4 segments).
type arenaRangeCoalescer struct {
	arena     *segcache.ArenaFile
	offset    int64
	length    int64
	buf       []byte
	count     int
	assembled bool // true when buf is freshly allocated/owned (safe for PutOwned)
}

func (c *arenaRangeCoalescer) empty() bool {
	return c.count == 0
}

func (c *arenaRangeCoalescer) reset() {
	c.arena = nil
	c.offset = 0
	c.length = 0
	c.buf = nil
	c.count = 0
	c.assembled = false
}

func (c *arenaRangeCoalescer) add(arena *segcache.ArenaFile, offset, length int64, data []byte, sizeHint int) error {
	if arena != nil {
		if length <= 0 {
			return nil
		}
	} else if len(data) == 0 {
		return nil
	}

	if c.count == 0 {
		if arena != nil {
			c.arena = arena
			c.offset = offset
			c.length = length
		} else {
			c.buf = data
		}
		c.count = 1
		return nil
	}

	if c.arena != nil && len(c.buf) == 0 && arena == c.arena && offset == c.offset+c.length {
		c.length += length
		c.count++
		return nil
	}

	// Non-contiguous or mixed inline/arena: materialize into an owned byte slice.
	if c.arena != nil && len(c.buf) == 0 {
		raw, err := c.arena.ReadRange(c.offset, c.length)
		if err != nil {
			return err
		}
		if capHint := max(sizeHint, int(c.length)+int(length)+len(data)); cap(raw) < capHint {
			grown := make([]byte, len(raw), capHint)
			copy(grown, raw)
			raw = grown
		}
		c.buf = raw
		c.arena = nil
		c.offset = 0
		c.length = 0
		c.assembled = true
	} else if !c.assembled {
		capHint := max(sizeHint, len(c.buf)+int(length)+len(data))
		owned := make([]byte, len(c.buf), capHint)
		copy(owned, c.buf)
		c.buf = owned
		c.assembled = true
	}

	if arena != nil {
		raw, err := arena.ReadRange(offset, length)
		if err != nil {
			return err
		}
		c.buf = append(c.buf, raw...)
	} else {
		c.buf = append(c.buf, data...)
	}
	c.count++
	return nil
}

// materializeIfAtMost copies a small contiguous ArenaFile range out into an
// owned byte slice so tiny init.mp4 payloads never pin multi-segment memfds.
func (c *arenaRangeCoalescer) materializeIfAtMost(maxBytes int64) error {
	if c.arena == nil || c.length <= 0 || c.length > maxBytes {
		return nil
	}
	raw, err := c.arena.ReadRange(c.offset, c.length)
	if err != nil {
		return err
	}
	c.buf = raw
	c.arena = nil
	c.offset = 0
	c.length = 0
	c.assembled = true
	return nil
}

func (c *arenaRangeCoalescer) streamPart(hdr mediaframe.Header) StreamPart {
	if c.arena != nil && len(c.buf) == 0 {
		hdr.PayloadLen = uint32(c.length)
		return StreamPart{
			Header: hdr,
			Arena:  c.arena,
			Offset: c.offset,
			Length: c.length,
		}
	}
	hdr.PayloadLen = uint32(len(c.buf))
	return StreamPart{
		Header: hdr,
		Data:   c.buf,
	}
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
	return consumeMediaFrameArenaParts(r, arena, nil, opts, emit)
}

// consumeMediaFrameArenaParts is the unified mediaframe.v1 consumer for both
// static single-arena streams (ctrl == nil) and live in-place OpSeek streams
// (ctrl != nil), discarding stale pre-seek epochs and resolving each epoch's
// ArenaFile without duplicating framing or coalescing state machines.
func consumeMediaFrameArenaParts(
	r io.Reader,
	staticArena *segcache.ArenaFile,
	ctrl *helperLiveSeekController,
	opts MediaFrameConsumeOptions,
	emit func(segIndex int, part StreamPart, isFinal bool) error,
) (windowReached bool, err error) {
	fr := mediaframe.NewReader(r)
	curEpoch := uint32(0)
	completed := 0
	openSeg := -1
	lastFinalizedSeg := -1
	var (
		accSeg   int = -1
		accHdr   mediaframe.Header
		accDurUS uint64
		acc      arenaRangeCoalescer
	)
	hasAccum := func() bool {
		return !acc.empty()
	}
	resetAccum := func() {
		acc.reset()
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
		outPart := acc.streamPart(accHdr)
		resetAccum()
		return emit(seg, outPart, true)
	}
	appendAccum := func(part StreamPart) error {
		if !hasAccum() {
			accSeg = int(part.Header.SegIndex)
			accHdr = part.Header
			accHdr.PartIndex = 0
			accDurUS = 0
		}
		if err := acc.add(part.Arena, part.Offset, part.Length, part.Data, 0); err != nil {
			return err
		}
		accDurUS += uint64(part.Header.DurationUS)
		accHdr.Flags |= part.Header.Flags & (mediaframe.FlagVideo | mediaframe.FlagAudio | mediaframe.FlagDiscont)
		return nil
	}
	windowDone := func() bool {
		if ctrl != nil {
			targetEpoch, maxSegs := ctrl.state()
			if targetEpoch > curEpoch {
				return false
			}
			return maxSegs > 0 && completed >= maxSegs
		}
		return opts.MaxSegments > 0 && completed >= opts.MaxSegments
	}

	for {
		if windowDone() {
			return true, nil
		}
		f, rerr := fr.ReadFrameMeta()
		if errors.Is(rerr, io.EOF) {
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

		arena := staticArena
		if ctrl != nil {
			targetEpoch, _ := ctrl.state()
			if hdr.StreamEpoch < targetEpoch {
				// Stale pre-seek frame still draining from pipe before SeekReset.
				continue
			}
			if hdr.StreamEpoch > curEpoch {
				curEpoch = hdr.StreamEpoch
				completed = 0
				openSeg = -1
				lastFinalizedSeg = -1
				resetAccum()
				ctrl.evictArenasBefore(curEpoch)
			}
			arena = ctrl.arenaForEpoch(hdr.StreamEpoch)
		}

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
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, StreamEpoch: hdr.StreamEpoch, SegIndex: uint32(openSeg)}}, true); err != nil {
						return false, err
					}
					lastFinalizedSeg = openSeg
					openSeg = -1
					completed++
					if windowDone() {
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
					if windowDone() {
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
					if err := emit(openSeg, StreamPart{Header: mediaframe.Header{Type: mediaframe.TypeSegDone, StreamEpoch: hdr.StreamEpoch, SegIndex: uint32(openSeg)}}, true); err != nil {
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
