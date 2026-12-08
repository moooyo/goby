package fmp4

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

const (
	// DefaultMaxInitBytes bounds the cumulative size of top-level boxes
	// collected into an fMP4 initialization segment (ftyp + moov).
	DefaultMaxInitBytes int64 = 4 << 20 // 4 MiB

	// DefaultMaxFragmentBytes bounds the cumulative size of a single media
	// fragment ([styp][sidx]moof + mdat) read from a live fMP4 stream.
	DefaultMaxFragmentBytes int64 = 64 << 20 // 64 MiB

	streamSplitReadBufferSize = 64 << 10 // 64 KiB

	// Additional tfhd flags (ISO/IEC 14496-12 Section 8.8.7).
	tfhdFlagBaseDataOffsetPresent         uint32 = 0x000001
	tfhdFlagSampleDescriptionIndexPresent uint32 = 0x000002
	tfhdFlagDefaultSampleDurationPresent  uint32 = 0x000008
	tfhdFlagDefaultSampleSizePresent      uint32 = 0x000010
)

var (
	// ErrStreamInitTooLarge is returned when the initialization segment exceeds MaxInitBytes.
	ErrStreamInitTooLarge = errors.New("fmp4: stream init segment exceeds size cap")
	// ErrStreamFragmentTooLarge is returned when a media fragment exceeds MaxFragmentBytes.
	ErrStreamFragmentTooLarge = errors.New("fmp4: stream fragment exceeds size cap")
	// ErrStreamMalformed is returned when a fragmented MP4 stream violates ISO BMFF structure.
	ErrStreamMalformed = errors.New("fmp4: malformed fragmented mp4 stream")
)

// StreamSplitOptions configures resource caps for StreamSplitter.
// Non-positive caps fall back to package defaults.
type StreamSplitOptions struct {
	MaxInitBytes     int64
	MaxFragmentBytes int64
}

// StreamFragment holds one standalone CMAF/fMP4 media fragment ([styp][sidx]moof+mdat)
// together with primary-track timing and keyframe metadata parsed from moof.
type StreamFragment struct {
	Sequence        uint32
	TrackID         uint32
	Timescale       uint32
	BaseDecodeTime  uint64
	DurationTicks   uint64
	DurationSeconds float64
	Keyframe        bool
	Bytes           []byte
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

	initDone bool
	initSeg  []byte
	tracks   map[uint32]*streamTrackMeta

	haveSeq bool
	lastSeq uint32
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
			// Preserve benign top-level init-adjacent boxes (e.g. free, skip, meta, udta).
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

			seq := s.nextMonotonicSequence(moofRes.hasMFHD, moofRes.sequence)
			var durSec float64
			if moofRes.timescale > 0 {
				durSec = float64(moofRes.durationTicks) / float64(moofRes.timescale)
			}
			return StreamFragment{
				Sequence:        seq,
				TrackID:         moofRes.trackID,
				Timescale:       moofRes.timescale,
				BaseDecodeTime:  moofRes.baseDecodeTime,
				DurationTicks:   moofRes.durationTicks,
				DurationSeconds: durSec,
				Keyframe:        moofRes.keyframe,
				Bytes:           fragBuf,
			}, nil
		case "mfra", "free", "skip":
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: unexpected %q after moof before mdat", ErrStreamMalformed, boxType)
			}
			// Ignore trailing movie-fragment-random-access or padding boxes between fragments.
			continue
		default:
			if hasMoof {
				return StreamFragment{}, fmt.Errorf("%w: unexpected box %q between moof and mdat", ErrStreamMalformed, boxType)
			}
			// Ignore other benign top-level non-fragment boxes outside moof+mdat.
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

// readTopBox reads a single ISO BMFF top-level box from s.r, enforcing that
// existingBytes + boxSize <= maxBytes before allocating payload memory.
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
		// ISO BMFF size == 0 means the box extends to EOF. Read bounded up to remainingCap.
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
	baseDecodeTime uint64
	durationTicks  uint64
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

	// Prefer the first video traf (preferring one with samples if multiple exist),
	// otherwise fall back to the first traf in moof.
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
		baseDecodeTime: primary.baseDecodeTime,
		durationTicks:  primary.totalDuration,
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

// isSampleFlagsKeyframe interprets ISO/IEC 14496-12 Section 8.8.3.1 sample_flags.
func isSampleFlagsKeyframe(flags uint32) bool {
	nonSync := (flags >> 16) & 1
	if nonSync != 0 {
		return false
	}
	dependsOn := (flags >> 24) & 0x3
	return dependsOn != 1
}
