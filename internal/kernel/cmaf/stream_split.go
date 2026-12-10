package cmaf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"time"
)

const (
	// DefaultMaxInitBytes bounds the cumulative size of top-level boxes
	// collected into an fMP4 initialization segment (ftyp + moov).
	DefaultMaxInitBytes int64 = 4 << 20 // 4 MiB

	// DefaultMaxFragmentBytes bounds the cumulative size of a single media
	// fragment ([styp][sidx]moof + mdat) read from a live fMP4 stream.
	DefaultMaxFragmentBytes int64 = 64 << 20 // 64 MiB

	streamSplitReadBufferSize = 64 << 10 // 64 KiB

	// timestampRebaseDeadbandMS is the maximum anchor discrepancy tolerated
	// before rebasing fragment tfdt values. Kept at 20ms (well inside ITU-R
	// BT.1359 lip-sync bounds of +45ms/-125ms) to absorb sub-frame rounding
	// jitter while correcting any audible/visible A/V anchor drift.
	timestampRebaseDeadbandMS int64 = 20

	// Additional tfhd flags (ISO/IEC 14496-12 Section 8.8.7).
	tfhdFlagBaseDataOffsetPresent         uint32 = 0x000001
	tfhdFlagSampleDescriptionIndexPresent uint32 = 0x000002
	tfhdFlagDefaultSampleDurationPresent  uint32 = 0x000008
	tfhdFlagDefaultSampleSizePresent      uint32 = 0x000010
)

var (
	// ErrStreamInitTooLarge is returned when the initialization segment exceeds MaxInitBytes.
	ErrStreamInitTooLarge = errors.New("cmaf: stream init segment exceeds size cap")
	// ErrStreamFragmentTooLarge is returned when a media fragment exceeds MaxFragmentBytes.
	ErrStreamFragmentTooLarge = errors.New("cmaf: stream fragment exceeds size cap")
	// ErrStreamMalformed is returned when a fragmented MP4 stream violates ISO BMFF structure.
	ErrStreamMalformed = errors.New("cmaf: malformed fragmented mp4 stream")
)

// StreamSplitOptions configures resource caps and canonical timeline rebasing
// for StreamSplitter. Non-positive caps fall back to package defaults.
type StreamSplitOptions struct {
	MaxInitBytes     int64
	MaxFragmentBytes int64
	AnchorStartMS    int64
	StartSequence    uint32
}

// StreamFragment holds one standalone CMAF/fMP4 media fragment ([styp][sidx]moof+mdat)
// together with primary-track timing and keyframe metadata parsed from moof.
type StreamFragment struct {
	Sequence       uint32
	TrackID        uint32
	Timescale      uint32
	BaseDecodeTime uint64
	DurationUnits  uint64        // duration in primary track Timescale units
	DurationMS     int64         // rounded duration in milliseconds
	Duration       time.Duration // exact duration derived from DurationUnits / Timescale
	Keyframe       bool
	Bytes          []byte
}

type streamTrackMeta struct {
	trackID               uint32
	timescale             uint32
	handler               string
	defaultSampleDuration uint32
	defaultSampleSize     uint32
	defaultSampleFlags    uint32
	hasTrex               bool
}

// StreamSplitter incrementally splits a live fragmented MP4 byte stream
// (for example FFmpeg stdout with -movflags frag_keyframe+empty_moov+default_base_moof+omit_tfhd_offset)
// into its initialization segment (ftyp+moov) followed by standalone CMAF media fragments.
type StreamSplitter struct {
	r                *bufio.Reader
	maxInitBytes     int64
	maxFragmentBytes int64
	anchorStartMS    int64
	startSequence    uint32

	initDone bool
	initSeg  []byte
	tracks   map[uint32]*streamTrackMeta

	haveSeq       bool
	lastSeq       uint32
	rebaseDecided bool
	rebaseDeltaMS int64
	emittedCount  uint32
}

// NewStreamSplitter creates a StreamSplitter reading fragmented MP4 boxes from r.
func NewStreamSplitter(r io.Reader, opts ...StreamSplitOptions) *StreamSplitter {
	var cfg StreamSplitOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	if cfg.MaxInitBytes <= 0 {
		cfg.MaxInitBytes = DefaultMaxInitBytes
	}
	if cfg.MaxFragmentBytes <= 0 {
		cfg.MaxFragmentBytes = DefaultMaxFragmentBytes
	}
	var br *bufio.Reader
	if r != nil {
		if existing, ok := r.(*bufio.Reader); ok {
			br = existing
		} else {
			br = bufio.NewReaderSize(r, streamSplitReadBufferSize)
		}
	}
	return &StreamSplitter{
		r:                br,
		maxInitBytes:     cfg.MaxInitBytes,
		maxFragmentBytes: cfg.MaxFragmentBytes,
		anchorStartMS:    cfg.AnchorStartMS,
		startSequence:    cfg.StartSequence,
		tracks:           make(map[uint32]*streamTrackMeta),
	}
}

// InitSegment returns the previously read initialization segment bytes, or nil
// if ReadInit has not succeeded yet. Callers must treat the returned slice as read-only.
func (s *StreamSplitter) InitSegment() []byte {
	if s == nil {
		return nil
	}
	return s.initSeg
}

// ReadInit reads top-level boxes from the stream until ftyp and moov have been
// collected, parses track timescales and trex defaults, and returns the complete
// initialization segment bytes. Subsequent calls return the cached init segment.
func (s *StreamSplitter) ReadInit() ([]byte, error) {
	if s == nil || s.r == nil {
		return nil, fmt.Errorf("%w: nil reader", ErrStreamMalformed)
	}
	if s.initDone {
		return s.initSeg, nil
	}

	var (
		buf     []byte
		hasFTYP bool
		hasMoov bool
	)

	for !hasMoov {
		boxType, rawBox, hdrLen, err := s.readTopBox(int64(len(buf)), s.maxInitBytes, ErrStreamInitTooLarge)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(buf) == 0 {
					return nil, io.EOF
				}
				return nil, fmt.Errorf("%w: unexpected EOF before moov", ErrStreamMalformed)
			}
			return nil, err
		}

		switch boxType {
		case "ftyp":
			hasFTYP = true
			buf = append(buf, rawBox...)
		case "moov":
			if !hasFTYP {
				return nil, fmt.Errorf("%w: moov before ftyp", ErrStreamMalformed)
			}
			if err := s.parseMoov(rawBox[hdrLen:]); err != nil {
				return nil, err
			}
			buf = append(buf, rawBox...)
			hasMoov = true
		case "moof", "mdat", "styp", "sidx":
			return nil, fmt.Errorf("%w: media box %q before init moov", ErrStreamMalformed, boxType)
		default:
			buf = append(buf, rawBox...)
		}
	}

	s.initSeg = buf
	s.initDone = true
	return s.initSeg, nil
}

// NextFragment reads the next complete CMAF media fragment ([styp][sidx]moof+mdat)
// from the stream. If ReadInit has not been called yet, NextFragment reads the
// initialization segment first. Returns io.EOF at a clean stream boundary.
func (s *StreamSplitter) NextFragment() (StreamFragment, error) {
	if s == nil || s.r == nil {
		return StreamFragment{}, fmt.Errorf("%w: nil reader", ErrStreamMalformed)
	}
	if !s.initDone {
		if _, err := s.ReadInit(); err != nil {
			return StreamFragment{}, err
		}
	}

	var (
		fragBuf []byte
		hasMoof bool
		moofRes parsedMoof
	)

	for {
		boxType, rawBox, hdrLen, err := s.readTopBox(int64(len(fragBuf)), s.maxFragmentBytes, ErrStreamFragmentTooLarge)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(fragBuf) == 0 {
					return StreamFragment{}, io.EOF
				}
				return StreamFragment{}, fmt.Errorf("%w: truncated fragment before mdat", ErrStreamMalformed)
			}
			return StreamFragment{}, err
		}

		switch boxType {
		case "styp", "sidx", "prft", "emsg":
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: unexpected %q after moof before mdat", ErrStreamMalformed, boxType)
			}
			fragBuf = append(fragBuf, rawBox...)
		case "moof":
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: duplicate moof without mdat", ErrStreamMalformed)
			}
			parsed, err := s.parseMoof(rawBox[hdrLen:])
			if err != nil {
				return StreamFragment{}, err
			}
			moofRes = parsed
			hasMoof = true
			fragBuf = append(fragBuf, rawBox...)
		case "mdat":
			if !hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: mdat without preceding moof", ErrStreamMalformed)
			}
			fragBuf = append(fragBuf, rawBox...)

			if !s.rebaseDecided {
				s.rebaseDecided = true
				if s.anchorStartMS > 0 && moofRes.timescale > 0 {
					actualStartMS := rescaleInt64(int64(moofRes.baseDecodeTime), MillisecondsPerSecond, int64(moofRes.timescale))
					diff := s.anchorStartMS - actualStartMS
					if diff > timestampRebaseDeadbandMS || diff < -timestampRebaseDeadbandMS {
						s.rebaseDeltaMS = diff
					}
				}
			}

			var seq uint32
			var rewriteSeq uint32
			if s.startSequence > 0 {
				seq = s.startSequence + s.emittedCount
				rewriteSeq = seq
				s.haveSeq = true
				s.lastSeq = seq
			} else {
				seq = s.nextMonotonicSequence(moofRes.hasMFHD, moofRes.sequence)
				if moofRes.hasMFHD && seq != moofRes.sequence {
					rewriteSeq = seq
				}
			}
			s.emittedCount++

			baseDecodeTime := moofRes.baseDecodeTime
			if rewriteSeq > 0 || s.rebaseDeltaMS != 0 {
				rebased, err := RebaseFragmentTiming(fragBuf, rewriteSeq, s.trackTimescales(), s.rebaseDeltaMS)
				if err != nil {
					return StreamFragment{}, err
				}
				fragBuf = rebased
				if s.rebaseDeltaMS != 0 && moofRes.hasTFDT && moofRes.timescale > 0 {
					deltaUnits := rescaleInt64(s.rebaseDeltaMS, int64(moofRes.timescale), MillisecondsPerSecond)
					baseDecodeTime = applyDeltaU64(baseDecodeTime, deltaUnits)
				}
			}

			var durMS int64
			var dur time.Duration
			if moofRes.timescale > 0 {
				durMS = rescaleInt64(int64(moofRes.durationUnits), MillisecondsPerSecond, int64(moofRes.timescale))
				dur = time.Duration(rescaleInt64(int64(moofRes.durationUnits), int64(time.Second), int64(moofRes.timescale)))
			}
			return StreamFragment{
				Sequence:       seq,
				TrackID:        moofRes.trackID,
				Timescale:      moofRes.timescale,
				BaseDecodeTime: baseDecodeTime,
				DurationUnits:  moofRes.durationUnits,
				DurationMS:     durMS,
				Duration:       dur,
				Keyframe:       moofRes.keyframe,
				Bytes:          fragBuf,
			}, nil
		case "mfra", "free", "skip":
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: unexpected %q after moof before mdat", ErrStreamMalformed, boxType)
			}
			continue
		default:
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: unexpected box %q between moof and mdat", ErrStreamMalformed, boxType)
			}
			continue
		}
	}
}

func (s *StreamSplitter) nextMonotonicSequence(hasMFHD bool, mfhdSeq uint32) uint32 {
	if hasMFHD {
		if !s.haveSeq {
			s.haveSeq = true
			s.lastSeq = mfhdSeq
			return mfhdSeq
		}
		if mfhdSeq > s.lastSeq {
			s.lastSeq = mfhdSeq
			return mfhdSeq
		}
		s.lastSeq++
		return s.lastSeq
	}
	if !s.haveSeq {
		s.haveSeq = true
		s.lastSeq = 1
		return s.lastSeq
	}
	s.lastSeq++
	return s.lastSeq
}

func (s *StreamSplitter) readTopBox(existingBytes, maxBytes int64, capErr error) (string, []byte, int, error) {
	var hdr [16]byte
	if _, err := io.ReadFull(s.r, hdr[:8]); err != nil {
		if errors.Is(err, io.EOF) {
			return "", nil, 0, io.EOF
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return "", nil, 0, fmt.Errorf("%w: truncated top-level box header", ErrStreamMalformed)
		}
		return "", nil, 0, err
	}

	size32 := binary.BigEndian.Uint32(hdr[0:4])
	boxType := string(hdr[4:8])
	remainingCap := maxBytes - existingBytes
	if remainingCap < 0 {
		remainingCap = 0
	}

	var (
		hdrLen  int
		boxSize int64
	)

	switch {
	case size32 == 1:
		if _, err := io.ReadFull(s.r, hdr[8:16]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return "", nil, 0, fmt.Errorf("%w: truncated extended size for box %q", ErrStreamMalformed, boxType)
			}
			return "", nil, 0, err
		}
		extSize := binary.BigEndian.Uint64(hdr[8:16])
		if extSize < 16 {
			return "", nil, 0, fmt.Errorf("%w: invalid extended size %d for box %q", ErrStreamMalformed, extSize, boxType)
		}
		if extSize > uint64(remainingCap) {
			return "", nil, 0, fmt.Errorf("%w: box %q size %d exceeds remaining budget %d", capErr, boxType, extSize, remainingCap)
		}
		hdrLen = 16
		boxSize = int64(extSize)

	case size32 == 0:
		if remainingCap < 8 {
			return "", nil, 0, fmt.Errorf("%w: box %q exceeds remaining budget %d", capErr, boxType, remainingCap)
		}
		payloadLimit := remainingCap - 8
		payload, err := io.ReadAll(io.LimitReader(s.r, payloadLimit+1))
		if err != nil {
			return "", nil, 0, err
		}
		if int64(len(payload)) > payloadLimit {
			return "", nil, 0, fmt.Errorf("%w: unbounded box %q exceeds remaining budget %d", capErr, boxType, remainingCap)
		}
		raw := make([]byte, 8+len(payload))
		copy(raw[:8], hdr[:8])
		copy(raw[8:], payload)
		return boxType, raw, 8, nil

	case size32 < 8:
		return "", nil, 0, fmt.Errorf("%w: invalid box size %d for %q", ErrStreamMalformed, size32, boxType)

	default:
		if int64(size32) > remainingCap {
			return "", nil, 0, fmt.Errorf("%w: box %q size %d exceeds remaining budget %d", capErr, boxType, size32, remainingCap)
		}
		hdrLen = 8
		boxSize = int64(size32)
	}

	raw := make([]byte, int(boxSize))
	copy(raw[:hdrLen], hdr[:hdrLen])
	if boxSize > int64(hdrLen) {
		if _, err := io.ReadFull(s.r, raw[hdrLen:]); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return "", nil, 0, fmt.Errorf("%w: truncated payload for box %q", ErrStreamMalformed, boxType)
			}
			return "", nil, 0, err
		}
	}
	return boxType, raw, hdrLen, nil
}

func (s *StreamSplitter) trackMeta(trackID uint32) *streamTrackMeta {
	meta := s.tracks[trackID]
	if meta == nil {
		meta = &streamTrackMeta{trackID: trackID}
		s.tracks[trackID] = meta
	}
	return meta
}

func (s *StreamSplitter) trackTimescales() map[uint32]uint32 {
	out := make(map[uint32]uint32, len(s.tracks))
	for id, meta := range s.tracks {
		if meta != nil && meta.timescale > 0 {
			out[id] = meta.timescale
		}
	}
	return out
}

func (s *StreamSplitter) parseMoov(payload []byte) error {
	trakCount := 0
	err := walkMP4Boxes(payload, func(box mp4Box) error {
		switch box.typ {
		case "trak":
			if err := s.parseTrak(box.payload); err != nil {
				return err
			}
			trakCount++
		case "mvex":
			if err := s.parseMvex(box.payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrStreamMalformed) {
			return err
		}
		return fmt.Errorf("%w: moov: %v", ErrStreamMalformed, err)
	}
	if trakCount == 0 {
		return fmt.Errorf("%w: moov has no tracks", ErrStreamMalformed)
	}
	return nil
}

func (s *StreamSplitter) parseTrak(payload []byte) error {
	var (
		trackID   uint32
		hasTrack  bool
		timescale uint32
		handler   string
	)
	err := walkMP4Boxes(payload, func(box mp4Box) error {
		switch box.typ {
		case "tkhd":
			id, err := parseTKHDTrackID(box.payload)
			if err != nil {
				return err
			}
			trackID = id
			hasTrack = true
		case "mdia":
			return walkMP4Boxes(box.payload, func(mbox mp4Box) error {
				switch mbox.typ {
				case "mdhd":
					ts, err := parseMDHDTimescale(mbox.payload)
					if err != nil {
						return err
					}
					timescale = ts
				case "hdlr":
					if len(mbox.payload) < 12 {
						return fmt.Errorf("%w: truncated hdlr", ErrStreamMalformed)
					}
					handler = string(mbox.payload[8:12])
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrStreamMalformed) {
			return err
		}
		return fmt.Errorf("%w: trak: %v", ErrStreamMalformed, err)
	}
	if !hasTrack || trackID == 0 {
		return fmt.Errorf("%w: trak missing valid tkhd track_id", ErrStreamMalformed)
	}
	meta := s.trackMeta(trackID)
	if timescale > 0 {
		meta.timescale = timescale
	}
	if handler != "" {
		meta.handler = handler
	}
	return nil
}

func (s *StreamSplitter) parseMvex(payload []byte) error {
	return walkMP4Boxes(payload, func(box mp4Box) error {
		if box.typ != "trex" {
			return nil
		}
		if len(box.payload) < 24 {
			return fmt.Errorf("%w: truncated trex", ErrStreamMalformed)
		}
		trackID := binary.BigEndian.Uint32(box.payload[4:8])
		if trackID == 0 {
			return nil
		}
		meta := s.trackMeta(trackID)
		meta.defaultSampleDuration = binary.BigEndian.Uint32(box.payload[12:16])
		meta.defaultSampleSize = binary.BigEndian.Uint32(box.payload[16:20])
		meta.defaultSampleFlags = binary.BigEndian.Uint32(box.payload[20:24])
		meta.hasTrex = true
		return nil
	})
}

func parseTKHDTrackID(payload []byte) (uint32, error) {
	if len(payload) < 4 {
		return 0, fmt.Errorf("%w: truncated tkhd", ErrStreamMalformed)
	}
	switch payload[0] {
	case 0:
		if len(payload) < 16 {
			return 0, fmt.Errorf("%w: truncated tkhd v0", ErrStreamMalformed)
		}
		return binary.BigEndian.Uint32(payload[12:16]), nil
	case 1:
		if len(payload) < 24 {
			return 0, fmt.Errorf("%w: truncated tkhd v1", ErrStreamMalformed)
		}
		return binary.BigEndian.Uint32(payload[20:24]), nil
	default:
		return 0, fmt.Errorf("%w: unsupported tkhd version %d", ErrStreamMalformed, payload[0])
	}
}

func parseMDHDTimescale(payload []byte) (uint32, error) {
	if len(payload) < 4 {
		return 0, fmt.Errorf("%w: truncated mdhd", ErrStreamMalformed)
	}
	switch payload[0] {
	case 0:
		if len(payload) < 16 {
			return 0, fmt.Errorf("%w: truncated mdhd v0", ErrStreamMalformed)
		}
		return binary.BigEndian.Uint32(payload[12:16]), nil
	case 1:
		if len(payload) < 24 {
			return 0, fmt.Errorf("%w: truncated mdhd v1", ErrStreamMalformed)
		}
		return binary.BigEndian.Uint32(payload[20:24]), nil
	default:
		return 0, fmt.Errorf("%w: unsupported mdhd version %d", ErrStreamMalformed, payload[0])
	}
}

type parsedTraf struct {
	trackID                uint32
	hasTFHD                bool
	hasTFHDDefaultDuration bool
	tfhdDefaultDuration    uint32
	hasTFHDDefaultFlags    bool
	tfhdDefaultFlags       uint32

	hasTFDT        bool
	baseDecodeTime uint64

	sampleCount            uint64
	trunDurationSum        uint64
	defaultDurationSamples uint64
	totalDuration          uint64

	hasFirstSampleFlags bool
	firstSampleFlags    uint32
	keyframe            bool
	isVideo             bool
	timescale           uint32
}

type parsedMoof struct {
	hasMFHD        bool
	sequence       uint32
	trackID        uint32
	timescale      uint32
	hasTFDT        bool
	baseDecodeTime uint64
	durationUnits  uint64
	keyframe       bool
}

func (s *StreamSplitter) parseMoof(payload []byte) (parsedMoof, error) {
	var (
		hasMFHD bool
		seq     uint32
		trafs   []parsedTraf
	)

	err := walkMP4Boxes(payload, func(box mp4Box) error {
		switch box.typ {
		case "mfhd":
			if len(box.payload) < 8 {
				return fmt.Errorf("%w: truncated mfhd", ErrStreamMalformed)
			}
			seq = binary.BigEndian.Uint32(box.payload[4:8])
			hasMFHD = true
		case "traf":
			tr, err := s.parseTraf(box.payload)
			if err != nil {
				return err
			}
			trafs = append(trafs, tr)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrStreamMalformed) {
			return parsedMoof{}, err
		}
		return parsedMoof{}, fmt.Errorf("%w: moof: %v", ErrStreamMalformed, err)
	}
	if len(trafs) == 0 {
		return parsedMoof{}, fmt.Errorf("%w: moof contains no traf", ErrStreamMalformed)
	}

	primary := trafs[0]
	foundVideo := primary.isVideo && primary.sampleCount > 0
	for i := 1; i < len(trafs); i++ {
		cand := trafs[i]
		if !foundVideo && cand.isVideo && cand.sampleCount > 0 {
			primary = cand
			foundVideo = true
			break
		}
	}
	if !foundVideo && !primary.isVideo {
		for i := 1; i < len(trafs); i++ {
			if trafs[i].isVideo {
				primary = trafs[i]
				break
			}
		}
	}

	return parsedMoof{
		hasMFHD:        hasMFHD,
		sequence:       seq,
		trackID:        primary.trackID,
		timescale:      primary.timescale,
		hasTFDT:        primary.hasTFDT,
		baseDecodeTime: primary.baseDecodeTime,
		durationUnits:  primary.totalDuration,
		keyframe:       primary.keyframe,
	}, nil
}

func (s *StreamSplitter) parseTraf(payload []byte) (parsedTraf, error) {
	var tr parsedTraf

	err := walkMP4Boxes(payload, func(box mp4Box) error {
		switch box.typ {
		case "tfhd":
			if err := parseTFHD(box.payload, &tr); err != nil {
				return err
			}
		case "tfdt":
			bdt, err := parseTFDT(box.payload)
			if err != nil {
				return err
			}
			tr.hasTFDT = true
			tr.baseDecodeTime = bdt
		case "trun":
			if err := parseTRUN(box.payload, &tr); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrStreamMalformed) {
			return parsedTraf{}, err
		}
		return parsedTraf{}, fmt.Errorf("%w: traf: %v", ErrStreamMalformed, err)
	}
	if !tr.hasTFHD {
		return parsedTraf{}, fmt.Errorf("%w: traf missing tfhd", ErrStreamMalformed)
	}

	meta := s.tracks[tr.trackID]
	var defaultDur uint32
	if tr.hasTFHDDefaultDuration {
		defaultDur = tr.tfhdDefaultDuration
	} else if meta != nil {
		defaultDur = meta.defaultSampleDuration
	}
	tr.totalDuration = tr.trunDurationSum + tr.defaultDurationSamples*uint64(defaultDur)

	if meta != nil {
		tr.timescale = meta.timescale
		tr.isVideo = meta.handler == "vide"
	}

	switch {
	case tr.hasFirstSampleFlags:
		tr.keyframe = isSampleFlagsKeyframe(tr.firstSampleFlags)
	case tr.hasTFHDDefaultFlags:
		tr.keyframe = isSampleFlagsKeyframe(tr.tfhdDefaultFlags)
	case meta != nil && meta.hasTrex && meta.defaultSampleFlags != 0:
		tr.keyframe = isSampleFlagsKeyframe(meta.defaultSampleFlags)
	default:
		tr.keyframe = false
	}

	return tr, nil
}

func parseTFHD(payload []byte, tr *parsedTraf) error {
	if len(payload) < 8 {
		return fmt.Errorf("%w: truncated tfhd", ErrStreamMalformed)
	}
	flags := uint32(payload[1])<<16 | uint32(payload[2])<<8 | uint32(payload[3])
	tr.trackID = binary.BigEndian.Uint32(payload[4:8])
	tr.hasTFHD = true

	off := 8
	if flags&tfhdFlagBaseDataOffsetPresent != 0 {
		if off+8 > len(payload) {
			return fmt.Errorf("%w: truncated tfhd base_data_offset", ErrStreamMalformed)
		}
		off += 8
	}
	if flags&tfhdFlagSampleDescriptionIndexPresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated tfhd sample_description_index", ErrStreamMalformed)
		}
		off += 4
	}
	if flags&tfhdFlagDefaultSampleDurationPresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated tfhd default_sample_duration", ErrStreamMalformed)
		}
		tr.tfhdDefaultDuration = binary.BigEndian.Uint32(payload[off : off+4])
		tr.hasTFHDDefaultDuration = true
		off += 4
	}
	if flags&tfhdFlagDefaultSampleSizePresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated tfhd default_sample_size", ErrStreamMalformed)
		}
		off += 4
	}
	if flags&tfhdFlagDefaultSampleFlagsPresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated tfhd default_sample_flags", ErrStreamMalformed)
		}
		tr.tfhdDefaultFlags = binary.BigEndian.Uint32(payload[off : off+4])
		tr.hasTFHDDefaultFlags = true
		off += 4
	}
	return nil
}

func parseTFDT(payload []byte) (uint64, error) {
	if len(payload) < 8 {
		return 0, fmt.Errorf("%w: truncated tfdt", ErrStreamMalformed)
	}
	switch payload[0] {
	case 0:
		return uint64(binary.BigEndian.Uint32(payload[4:8])), nil
	case 1:
		if len(payload) < 12 {
			return 0, fmt.Errorf("%w: truncated tfdt v1", ErrStreamMalformed)
		}
		return binary.BigEndian.Uint64(payload[4:12]), nil
	default:
		return 0, fmt.Errorf("%w: unsupported tfdt version %d", ErrStreamMalformed, payload[0])
	}
}

func parseTRUN(payload []byte, tr *parsedTraf) error {
	if len(payload) < 8 {
		return fmt.Errorf("%w: truncated trun", ErrStreamMalformed)
	}
	flags := uint32(payload[1])<<16 | uint32(payload[2])<<8 | uint32(payload[3])
	sampleCount := binary.BigEndian.Uint32(payload[4:8])

	off := 8
	if flags&trunFlagDataOffsetPresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated trun data_offset", ErrStreamMalformed)
		}
		off += 4
	}

	var (
		hasFirstFlags bool
		firstFlags    uint32
	)
	if flags&trunFlagFirstSampleFlagsPresent != 0 {
		if off+4 > len(payload) {
			return fmt.Errorf("%w: truncated trun first_sample_flags", ErrStreamMalformed)
		}
		firstFlags = binary.BigEndian.Uint32(payload[off : off+4])
		hasFirstFlags = true
		off += 4
	}

	hasDur := flags&trunFlagSampleDurationPresent != 0
	hasSize := flags&trunFlagSampleSizePresent != 0
	hasFlags := flags&trunFlagSampleFlagsPresent != 0
	hasCTO := flags&trunFlagSampleCTOPresent != 0

	entryBytes := 0
	if hasDur {
		entryBytes += 4
	}
	if hasSize {
		entryBytes += 4
	}
	if hasFlags {
		entryBytes += 4
	}
	if hasCTO {
		entryBytes += 4
	}

	if uint64(sampleCount)*uint64(entryBytes) > uint64(len(payload)-off) {
		return fmt.Errorf("%w: truncated trun entries", ErrStreamMalformed)
	}

	if !tr.hasFirstSampleFlags && sampleCount > 0 {
		if hasFirstFlags {
			tr.firstSampleFlags = firstFlags
			tr.hasFirstSampleFlags = true
		} else if hasFlags {
			flagOff := off
			if hasDur {
				flagOff += 4
			}
			if hasSize {
				flagOff += 4
			}
			tr.firstSampleFlags = binary.BigEndian.Uint32(payload[flagOff : flagOff+4])
			tr.hasFirstSampleFlags = true
		}
	}

	tr.sampleCount += uint64(sampleCount)
	if hasDur {
		p := off
		for i := uint32(0); i < sampleCount; i++ {
			tr.trunDurationSum += uint64(binary.BigEndian.Uint32(payload[p : p+4]))
			p += entryBytes
		}
	} else {
		tr.defaultDurationSamples += uint64(sampleCount)
	}
	return nil
}

func isSampleFlagsKeyframe(flags uint32) bool {
	nonSync := (flags >> 16) & 1
	if nonSync != 0 {
		return false
	}
	dependsOn := (flags >> 24) & 0x3
	return dependsOn != 1
}

// RebaseFragmentTiming rewrites moof timing and sequence metadata in a single
// CMAF/fMP4 media fragment ([styp][sidx]moof+mdat) without touching mdat bytes.
//
// When seq > 0, mfhd.sequence_number is overwritten with seq.
// When deltaMS != 0, every traf whose track_id has a non-zero timescale in
// trackTimescales has its tfdt baseMediaDecodeTime shifted by
// round(deltaMS * timescale / 1000), clamped at 0. Version-0 tfdt boxes (16
// bytes) are promoted to version-1 (20 bytes), updating tfdt/traf/moof box
// sizes and incrementing every trun.data_offset inside moof by the total moof
// byte growth across all traf boxes.
func RebaseFragmentTiming(raw []byte, seq uint32, trackTimescales map[uint32]uint32, deltaMS int64) ([]byte, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("%w: empty fragment", ErrStreamMalformed)
	}

	out := make([]byte, 0, len(raw)+16)
	pos := 0
	foundMoof := false
	for pos < len(raw) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(raw, pos)
		if err != nil {
			return nil, err
		}
		if typ == "moof" {
			foundMoof = true
			rebasedMoof, err := rebaseMoof(boxRaw, hdrLen, seq, trackTimescales, deltaMS)
			if err != nil {
				return nil, err
			}
			out = append(out, rebasedMoof...)
		} else {
			out = append(out, boxRaw...)
		}
		pos = nextPos
	}
	if !foundMoof {
		return nil, fmt.Errorf("%w: fragment missing moof", ErrStreamMalformed)
	}
	return out, nil
}

func rebaseMoof(rawMoof []byte, hdrLen int, seq uint32, trackTimescales map[uint32]uint32, deltaMS int64) ([]byte, error) {
	out := make([]byte, 0, len(rawMoof)+16)
	out = append(out, rawMoof[:hdrLen]...)

	var trunDataOffsetPositions []int
	pos := hdrLen
	for pos < len(rawMoof) {
		typ, childRaw, childHdrLen, nextPos, err := nextRawBox(rawMoof, pos)
		if err != nil {
			return nil, err
		}
		childPayload := childRaw[childHdrLen:]
		switch typ {
		case "mfhd":
			if len(childPayload) < 8 {
				return nil, fmt.Errorf("%w: truncated mfhd", ErrStreamMalformed)
			}
			start := len(out)
			out = append(out, childRaw...)
			if seq > 0 {
				binary.BigEndian.PutUint32(out[start+childHdrLen+4:start+childHdrLen+8], seq)
			}
		case "traf":
			rebasedTraf, localTrunOffsets, err := rebaseTraf(childRaw, childHdrLen, trackTimescales, deltaMS)
			if err != nil {
				return nil, err
			}
			trafStart := len(out)
			out = append(out, rebasedTraf...)
			for _, off := range localTrunOffsets {
				trunDataOffsetPositions = append(trunDataOffsetPositions, trafStart+off)
			}
		default:
			out = append(out, childRaw...)
		}
		pos = nextPos
	}

	patchBoxSize(out, hdrLen)

	moofDelta := len(out) - len(rawMoof)
	if moofDelta != 0 {
		for _, off := range trunDataOffsetPositions {
			oldOffset := int32(binary.BigEndian.Uint32(out[off : off+4]))
			newOffset := oldOffset + int32(moofDelta)
			binary.BigEndian.PutUint32(out[off:off+4], uint32(newOffset))
		}
	}
	return out, nil
}

func rebaseTraf(rawTraf []byte, hdrLen int, trackTimescales map[uint32]uint32, deltaMS int64) ([]byte, []int, error) {
	var (
		trackID uint32
		hasTFHD bool
	)
	pos := hdrLen
	for pos < len(rawTraf) {
		typ, childRaw, childHdrLen, nextPos, err := nextRawBox(rawTraf, pos)
		if err != nil {
			return nil, nil, err
		}
		if typ == "tfhd" {
			childPayload := childRaw[childHdrLen:]
			if len(childPayload) < 8 {
				return nil, nil, fmt.Errorf("%w: truncated tfhd", ErrStreamMalformed)
			}
			trackID = binary.BigEndian.Uint32(childPayload[4:8])
			hasTFHD = true
		}
		pos = nextPos
	}
	if !hasTFHD {
		return nil, nil, fmt.Errorf("%w: traf missing tfhd", ErrStreamMalformed)
	}

	var timescale uint32
	if trackTimescales != nil {
		timescale = trackTimescales[trackID]
	}
	var deltaUnits int64
	if deltaMS != 0 && timescale > 0 {
		deltaUnits = rescaleInt64(deltaMS, int64(timescale), MillisecondsPerSecond)
	}

	out := make([]byte, 0, len(rawTraf)+4)
	out = append(out, rawTraf[:hdrLen]...)
	var trunOffsets []int

	pos = hdrLen
	for pos < len(rawTraf) {
		typ, childRaw, childHdrLen, nextPos, err := nextRawBox(rawTraf, pos)
		if err != nil {
			return nil, nil, err
		}
		childPayload := childRaw[childHdrLen:]
		switch typ {
		case "tfdt":
			if deltaUnits != 0 {
				if len(childPayload) < 8 {
					return nil, nil, fmt.Errorf("%w: truncated tfdt", ErrStreamMalformed)
				}
				switch childPayload[0] {
				case 0:
					oldBase := uint64(binary.BigEndian.Uint32(childPayload[4:8]))
					newBase := applyDeltaU64(oldBase, deltaUnits)
					var promoted [20]byte
					binary.BigEndian.PutUint32(promoted[0:4], 20)
					copy(promoted[4:8], "tfdt")
					promoted[8] = 1
					promoted[9] = childPayload[1]
					promoted[10] = childPayload[2]
					promoted[11] = childPayload[3]
					binary.BigEndian.PutUint64(promoted[12:20], newBase)
					out = append(out, promoted[:]...)
				case 1:
					if len(childPayload) < 12 {
						return nil, nil, fmt.Errorf("%w: truncated tfdt v1", ErrStreamMalformed)
					}
					oldBase := binary.BigEndian.Uint64(childPayload[4:12])
					newBase := applyDeltaU64(oldBase, deltaUnits)
					start := len(out)
					out = append(out, childRaw...)
					binary.BigEndian.PutUint64(out[start+childHdrLen+4:start+childHdrLen+12], newBase)
				default:
					return nil, nil, fmt.Errorf("%w: unsupported tfdt version %d", ErrStreamMalformed, childPayload[0])
				}
			} else {
				out = append(out, childRaw...)
			}
		case "trun":
			if len(childPayload) < 8 {
				return nil, nil, fmt.Errorf("%w: truncated trun", ErrStreamMalformed)
			}
			flags := uint32(childPayload[1])<<16 | uint32(childPayload[2])<<8 | uint32(childPayload[3])
			start := len(out)
			out = append(out, childRaw...)
			if flags&trunFlagDataOffsetPresent != 0 {
				if len(childPayload) < 12 {
					return nil, nil, fmt.Errorf("%w: truncated trun data_offset", ErrStreamMalformed)
				}
				trunOffsets = append(trunOffsets, start+childHdrLen+8)
			}
		default:
			out = append(out, childRaw...)
		}
		pos = nextPos
	}

	patchBoxSize(out, hdrLen)
	return out, trunOffsets, nil
}

func nextRawBox(data []byte, pos int) (typ string, rawBox []byte, hdrLen int, nextPos int, err error) {
	if pos+8 > len(data) {
		return "", nil, 0, 0, fmt.Errorf("%w: truncated box header", ErrStreamMalformed)
	}
	size32 := binary.BigEndian.Uint32(data[pos : pos+4])
	typ = string(data[pos+4 : pos+8])
	hdrLen = 8
	var boxSize int64
	switch {
	case size32 == 1:
		if pos+16 > len(data) {
			return "", nil, 0, 0, fmt.Errorf("%w: truncated extended box header for %q", ErrStreamMalformed, typ)
		}
		ext := binary.BigEndian.Uint64(data[pos+8 : pos+16])
		if ext < 16 || ext > uint64(len(data)-pos) {
			return "", nil, 0, 0, fmt.Errorf("%w: invalid extended size %d for %q", ErrStreamMalformed, ext, typ)
		}
		hdrLen = 16
		boxSize = int64(ext)
	case size32 == 0:
		boxSize = int64(len(data) - pos)
	case size32 < 8:
		return "", nil, 0, 0, fmt.Errorf("%w: invalid box size %d for %q", ErrStreamMalformed, size32, typ)
	default:
		if int64(size32) > int64(len(data)-pos) {
			return "", nil, 0, 0, fmt.Errorf("%w: box %q exceeds buffer", ErrStreamMalformed, typ)
		}
		boxSize = int64(size32)
	}
	nextPos = pos + int(boxSize)
	return typ, data[pos:nextPos], hdrLen, nextPos, nil
}

func patchBoxSize(box []byte, hdrLen int) {
	if hdrLen == 16 {
		binary.BigEndian.PutUint32(box[0:4], 1)
		binary.BigEndian.PutUint64(box[8:16], uint64(len(box)))
		return
	}
	binary.BigEndian.PutUint32(box[0:4], uint32(len(box)))
}

func applyDeltaU64(oldBase uint64, deltaUnits int64) uint64 {
	if deltaUnits >= 0 {
		u := uint64(deltaUnits)
		if oldBase > math.MaxUint64-u {
			return math.MaxUint64
		}
		return oldBase + u
	}
	uAbs := uint64(-(deltaUnits + 1)) + 1
	if oldBase <= uAbs {
		return 0
	}
	return oldBase - uAbs
}

// ChunkedSequenceStride is the canonical mfhd.sequence_number stride reserved
// per deterministic segment in progressive multi-chunk CMAF mode so chunk
// sequence numbers are strictly monotonic across segments and identical whether
// a segment was produced via sequential lookahead or random seek.
const ChunkedSequenceStride uint32 = 64

// SegmentChunk holds one progressive CMAF chunk (moof+mdat) or finalization
// signal belonging to deterministic segment Index.
type SegmentChunk struct {
	Index    int
	Data     []byte
	IsFinal  bool
	Fragment StreamFragment
}

// SegmentChunker groups live StreamSplitter fragments into deterministic
// gridMS segments while emitting each moof+mdat fragment immediately.
type SegmentChunker struct {
	splitter    *StreamSplitter
	gridMS      int64
	chunked     bool
	currentSeg  int
	chunkInSeg  uint32
	active      bool
	segDurMS    int64
	pendingFrag *StreamFragment
	eof         bool
}

// NewSegmentChunker wraps splitter to map fragments onto deterministic segment
// indices starting at startSeg. When chunked is false, every fragment is emitted
// directly as a final single-fragment segment with zero overhead.
func NewSegmentChunker(splitter *StreamSplitter, startSeg int, gridMS int64, chunked bool) *SegmentChunker {
	if startSeg < 0 {
		startSeg = 0
	}
	return &SegmentChunker{
		splitter:   splitter,
		gridMS:     gridMS,
		chunked:    chunked,
		currentSeg: startSeg,
	}
}

// NextChunk returns the next progressive CMAF chunk or io.EOF when complete.
// On a keyframe rollover or EOF, it emits a finalization chunk (IsFinal=true,
// Data=nil) for the completed segment before emitting the next segment's first chunk.
func (c *SegmentChunker) NextChunk() (SegmentChunk, error) {
	if c == nil || c.splitter == nil {
		return SegmentChunk{}, fmt.Errorf("%w: nil chunker", ErrStreamMalformed)
	}
	if !c.chunked {
		frag, err := c.splitter.NextFragment()
		if err != nil {
			return SegmentChunk{}, err
		}
		segIdx := c.currentSeg
		c.currentSeg++
		return SegmentChunk{Index: segIdx, Data: frag.Bytes, IsFinal: true, Fragment: frag}, nil
	}
	if c.pendingFrag != nil {
		frag := *c.pendingFrag
		c.pendingFrag = nil
		return c.emitFresh(frag), nil
	}
	if c.eof {
		return SegmentChunk{}, io.EOF
	}
	frag, err := c.splitter.NextFragment()
	if err != nil {
		if errors.Is(err, io.EOF) {
			c.eof = true
			if c.active {
				segIdx := c.currentSeg
				c.active = false
				c.currentSeg++
				c.chunkInSeg = 0
				c.segDurMS = 0
				return SegmentChunk{Index: segIdx, IsFinal: true}, nil
			}
			return SegmentChunk{}, io.EOF
		}
		return SegmentChunk{}, err
	}
	if !c.active {
		return c.emitFresh(frag), nil
	}
	if c.shouldRollover(frag) {
		prevSeg := c.currentSeg
		c.currentSeg++
		c.chunkInSeg = 0
		c.active = false
		c.segDurMS = 0
		fcopy := frag
		c.pendingFrag = &fcopy
		return SegmentChunk{Index: prevSeg, IsFinal: true}, nil
	}
	c.segDurMS += frag.DurationMS
	c.stampChunkSequence(&frag, c.currentSeg, c.chunkInSeg)
	c.chunkInSeg++
	return SegmentChunk{Index: c.currentSeg, Data: frag.Bytes, IsFinal: false, Fragment: frag}, nil
}

func (c *SegmentChunker) emitFresh(frag StreamFragment) SegmentChunk {
	segIdx := c.currentSeg
	c.stampChunkSequence(&frag, segIdx, 0)
	if c.gridMS > 0 && frag.DurationMS >= c.gridMS-250 {
		c.currentSeg++
		c.chunkInSeg = 0
		return SegmentChunk{Index: segIdx, Data: frag.Bytes, IsFinal: true, Fragment: frag}
	}
	c.active = true
	c.chunkInSeg = 1
	c.segDurMS = frag.DurationMS
	return SegmentChunk{Index: segIdx, Data: frag.Bytes, IsFinal: false, Fragment: frag}
}

func (c *SegmentChunker) stampChunkSequence(frag *StreamFragment, segIdx int, chunkInSeg uint32) {
	if frag == nil || len(frag.Bytes) == 0 {
		return
	}
	seq := uint32(segIdx)*ChunkedSequenceStride + chunkInSeg + 1
	if patchFragmentSequenceNumber(frag.Bytes, seq) {
		frag.Sequence = seq
	}
}

func patchFragmentSequenceNumber(raw []byte, seq uint32) bool {
	pos := 0
	for pos < len(raw) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(raw, pos)
		if err != nil {
			return false
		}
		if typ == "moof" {
			childPos := pos + hdrLen
			moofEnd := nextPos
			for childPos < moofEnd {
				ctyp, _, chdrLen, cnext, cerr := nextRawBox(raw, childPos)
				if cerr != nil {
					return false
				}
				if ctyp == "mfhd" && childPos+chdrLen+8 <= cnext {
					binary.BigEndian.PutUint32(raw[childPos+chdrLen+4:childPos+chdrLen+8], seq)
					return true
				}
				childPos = cnext
			}
			_ = boxRaw
			return false
		}
		pos = nextPos
	}
	return false
}

func (c *SegmentChunker) shouldRollover(frag StreamFragment) bool {
	if frag.Keyframe {
		return c.gridMS <= 0 || c.segDurMS >= c.gridMS-250 || (c.segDurMS == 0 && frag.DurationMS == 0)
	}
	return c.gridMS > 0 && c.segDurMS >= c.gridMS+500
}
