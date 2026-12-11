package stream

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

type alignedAudioSample struct {
	dts      uint64
	duration uint32
	data     []byte
}

// AudioScheduleAligner re-frames a continuous single-track fragmented MP4 audio
// stream (for example FFmpeg stdout in Tier 2 Demuxed Hybrid mode) onto exact
// Tier 1 natural-GOP cmaf.SegmentSpec boundaries in pure Go without spawning
// per-segment FFmpeg processes or introducing encoder-priming boundary clicks.
//
// The initialization segment (ftyp+moov) emitted by FFmpeg is preserved
// verbatim so any audio codec configuration box (esds, dOps, dac3, dec3, dfLa)
// works unchanged. When schedule is empty, AudioScheduleAligner transparently
// passes through StreamSplitter fragments unmodified.
type AudioScheduleAligner struct {
	splitter         *StreamSplitter
	schedule         []cmaf.SegmentSpec
	startSequence    uint32
	maxFragmentBytes int64

	initDone              bool
	initSeg               []byte
	trackID               uint32
	timescale             uint32
	defaultSampleDuration uint32
	defaultSampleSize     uint32
	defaultSampleFlags    uint32

	anchorDecided    bool
	anchorDeltaUnits int64
	streamDTS        uint64

	pending     []alignedAudioSample
	pendingHead int
	eof         bool

	slotIdx      int
	emittedCount uint32
}

// NewAudioScheduleAligner wraps r to align a continuous single-track audio fMP4
// stream onto schedule (where schedule[0] corresponds to startSequence,
// schedule[1] to startSequence+1, and so on). If schedule is empty, fragments
// are passed through from StreamSplitter unchanged.
func NewAudioScheduleAligner(
	r io.Reader,
	schedule []cmaf.SegmentSpec,
	startSequence uint32,
	opts ...StreamSplitOptions,
) *AudioScheduleAligner {
	var cfg StreamSplitOptions
	if len(opts) > 0 {
		cfg = opts[0]
	}
	maxFragBytes := cfg.MaxFragmentBytes
	if maxFragBytes <= 0 {
		maxFragBytes = DefaultMaxFragmentBytes
	}

	var schedCopy []cmaf.SegmentSpec
	if len(schedule) > 0 {
		schedCopy = append([]cmaf.SegmentSpec(nil), schedule...)
	}

	var innerOpts StreamSplitOptions
	if len(schedCopy) == 0 {
		innerOpts = cfg
		if startSequence > 0 && innerOpts.StartSequence == 0 {
			innerOpts.StartSequence = startSequence
		}
	} else {
		// Aligner manages timestamp anchoring and sequence numbering directly on
		// emitted fragments; keep raw input fragments untouched.
		innerOpts = StreamSplitOptions{
			MaxInitBytes:     cfg.MaxInitBytes,
			MaxFragmentBytes: maxFragBytes,
		}
	}

	seq := startSequence
	if seq == 0 {
		seq = cfg.StartSequence
	}
	if seq == 0 {
		seq = 1
	}

	return &AudioScheduleAligner{
		splitter:         NewStreamSplitter(r, innerOpts),
		schedule:         schedCopy,
		startSequence:    seq,
		maxFragmentBytes: maxFragBytes,
	}
}

// InitSegment returns the cached initialization segment bytes, or nil if
// ReadInit has not succeeded yet. Callers must treat the slice as read-only.
func (a *AudioScheduleAligner) InitSegment() []byte {
	if a == nil {
		return nil
	}
	return a.initSeg
}

// ReadInit reads and caches the verbatim ftyp+moov initialization segment from
// the underlying stream and parses the audio track's timescale and trex defaults.
func (a *AudioScheduleAligner) ReadInit() ([]byte, error) {
	if a == nil || a.splitter == nil {
		return nil, fmt.Errorf("%w: nil aligner", ErrStreamMalformed)
	}
	if a.initDone {
		return a.initSeg, nil
	}

	initSeg, err := a.splitter.ReadInit()
	if err != nil {
		return nil, err
	}

	if len(a.schedule) > 0 {
		meta := a.selectAudioTrackMeta()
		if meta == nil {
			return nil, fmt.Errorf("%w: moov contains no audio track", ErrStreamMalformed)
		}
		a.trackID = meta.trackID
		a.timescale = meta.timescale
		a.defaultSampleDuration = meta.defaultSampleDuration
		a.defaultSampleSize = meta.defaultSampleSize
		a.defaultSampleFlags = meta.defaultSampleFlags
	}

	a.initSeg = initSeg
	a.initDone = true
	return a.initSeg, nil
}

// NextAlignedFragment emits the next standalone CMAF audio fragment aligned to
// the next cmaf.SegmentSpec in schedule, preserving leftover samples across calls
// with zero dropped or duplicated samples. Returns io.EOF at stream/schedule end.
func (a *AudioScheduleAligner) NextAlignedFragment() (StreamFragment, error) {
	if a == nil || a.splitter == nil {
		return StreamFragment{}, fmt.Errorf("%w: nil aligner", ErrStreamMalformed)
	}
	if !a.initDone {
		if _, err := a.ReadInit(); err != nil {
			return StreamFragment{}, err
		}
	}

	// Transparent passthrough when no explicit schedule is configured.
	if len(a.schedule) == 0 {
		return a.splitter.NextFragment()
	}

	if a.slotIdx >= len(a.schedule) {
		return StreamFragment{}, io.EOF
	}

	targetSpec := a.schedule[a.slotIdx]
	isFinalSlot := a.slotIdx == len(a.schedule)-1

	var endUnits uint64
	if a.timescale > 0 && targetSpec.EndMS > 0 {
		endUnits = uint64(cmaf.RescaleInt64(targetSpec.EndMS, int64(a.timescale), cmaf.MillisecondsPerSecond))
	}

	var (
		batch      []alignedAudioSample
		batchBytes int64
	)
	for {
		if err := a.ensurePending(); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return StreamFragment{}, err
		}
		// If a source audio gap pushed the next sample past the current slot's
		// boundary, close this slot before popping it so the next slot starts
		// cleanly at the post-gap tfdt.
		if len(batch) > 0 && !isFinalSlot && a.peekPending().dts >= endUnits {
			break
		}
		samp := a.popPending()
		batch = append(batch, samp)
		batchBytes += int64(len(samp.data))

		sampleEnd := samp.dts + uint64(samp.duration)
		if !isFinalSlot && sampleEnd >= endUnits {
			break
		}
		if batchBytes >= a.maxFragmentBytes {
			break
		}
	}

	if len(batch) == 0 {
		return StreamFragment{}, io.EOF
	}

	seq := a.startSequence + a.emittedCount
	fragBytes, durUnits := buildAlignedAudioFragment(seq, a.trackID, batch)
	a.emittedCount++
	a.slotIdx++

	var (
		durMS int64
		dur   time.Duration
	)
	if a.timescale > 0 {
		durMS = cmaf.RescaleInt64(int64(durUnits), cmaf.MillisecondsPerSecond, int64(a.timescale))
		dur = time.Duration(cmaf.RescaleInt64(int64(durUnits), int64(time.Second), int64(a.timescale)))
	}

	return StreamFragment{
		Sequence:       seq,
		TrackID:        a.trackID,
		Timescale:      a.timescale,
		BaseDecodeTime: batch[0].dts,
		DurationUnits:  durUnits,
		DurationMS:     durMS,
		Duration:       dur,
		Keyframe:       true,
		Bytes:          fragBytes,
	}, nil
}

func (a *AudioScheduleAligner) selectAudioTrackMeta() *streamTrackMeta {
	var (
		bestAudio *streamTrackMeta
		bestAny   *streamTrackMeta
	)
	for _, meta := range a.splitter.tracks {
		if meta == nil {
			continue
		}
		if meta.handler == "soun" {
			if bestAudio == nil || meta.trackID < bestAudio.trackID {
				bestAudio = meta
			}
		}
		if bestAny == nil || meta.trackID < bestAny.trackID {
			bestAny = meta
		}
	}
	if bestAudio != nil {
		return bestAudio
	}
	if len(a.splitter.tracks) == 1 {
		return bestAny
	}
	return nil
}

func (a *AudioScheduleAligner) ensurePending() error {
	for a.pendingHead >= len(a.pending) {
		a.pending = a.pending[:0]
		a.pendingHead = 0
		if a.eof {
			return io.EOF
		}
		rawFrag, err := a.splitter.NextFragment()
		if err != nil {
			if errors.Is(err, io.EOF) {
				a.eof = true
				return io.EOF
			}
			return err
		}
		if err := a.ingestRawFragment(rawFrag.Bytes); err != nil {
			return err
		}
	}
	return nil
}

func (a *AudioScheduleAligner) peekPending() alignedAudioSample {
	return a.pending[a.pendingHead]
}

func (a *AudioScheduleAligner) popPending() alignedAudioSample {
	s := a.pending[a.pendingHead]
	a.pending[a.pendingHead] = alignedAudioSample{}
	a.pendingHead++
	return s
}

func (a *AudioScheduleAligner) ingestRawFragment(raw []byte) error {
	var (
		hasMoof          bool
		moofStart        int
		moofRaw          []byte
		moofHdrLen       int
		hasMdat          bool
		mdatPayloadStart int
		mdatEnd          int
	)

	pos := 0
	for pos < len(raw) {
		typ, boxRaw, hdrLen, nextPos, err := nextRawBox(raw, pos)
		if err != nil {
			return err
		}
		switch typ {
		case "moof":
			hasMoof = true
			moofStart = pos
			moofRaw = boxRaw
			moofHdrLen = hdrLen
		case "mdat":
			hasMdat = true
			mdatPayloadStart = pos + hdrLen
			mdatEnd = nextPos
		}
		pos = nextPos
	}
	if !hasMoof || !hasMdat {
		return fmt.Errorf("%w: audio fragment missing moof or mdat", ErrStreamMalformed)
	}

	mpos := moofHdrLen
	for mpos < len(moofRaw) {
		mtyp, childRaw, childHdrLen, nextPos, err := nextRawBox(moofRaw, mpos)
		if err != nil {
			return err
		}
		if mtyp == "traf" {
			if err := a.ingestAudioTraf(childRaw[childHdrLen:], raw, moofStart, mdatPayloadStart, mdatEnd); err != nil {
				return err
			}
		}
		mpos = nextPos
	}
	return nil
}

type parsedAudioTFHD struct {
	trackID            uint32
	hasDefaultDuration bool
	defaultDuration    uint32
	hasDefaultSize     bool
	defaultSize        uint32
}

func parseAudioTFHD(payload []byte) (parsedAudioTFHD, error) {
	if len(payload) < 8 {
		return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd", ErrStreamMalformed)
	}
	flags := uint32(payload[1])<<16 | uint32(payload[2])<<8 | uint32(payload[3])
	res := parsedAudioTFHD{
		trackID: binary.BigEndian.Uint32(payload[4:8]),
	}

	off := 8
	if flags&tfhdFlagBaseDataOffsetPresent != 0 {
		if off+8 > len(payload) {
			return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd base_data_offset", ErrStreamMalformed)
		}
		off += 8
	}
	if flags&tfhdFlagSampleDescriptionIndexPresent != 0 {
		if off+4 > len(payload) {
			return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd sample_description_index", ErrStreamMalformed)
		}
		off += 4
	}
	if flags&tfhdFlagDefaultSampleDurationPresent != 0 {
		if off+4 > len(payload) {
			return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd default_sample_duration", ErrStreamMalformed)
		}
		res.defaultDuration = binary.BigEndian.Uint32(payload[off : off+4])
		res.hasDefaultDuration = true
		off += 4
	}
	if flags&tfhdFlagDefaultSampleSizePresent != 0 {
		if off+4 > len(payload) {
			return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd default_sample_size", ErrStreamMalformed)
		}
		res.defaultSize = binary.BigEndian.Uint32(payload[off : off+4])
		res.hasDefaultSize = true
		off += 4
	}
	if flags&tfhdFlagDefaultSampleFlagsPresent != 0 {
		if off+4 > len(payload) {
			return parsedAudioTFHD{}, fmt.Errorf("%w: truncated tfhd default_sample_flags", ErrStreamMalformed)
		}
		off += 4
	}
	return res, nil
}

func (a *AudioScheduleAligner) ingestAudioTraf(
	trafPayload []byte,
	rawFrag []byte,
	moofStart int,
	mdatPayloadStart int,
	mdatEnd int,
) error {
	var (
		hasTFHD    bool
		hasTFDT    bool
		tfhd       parsedAudioTFHD
		rawBaseDTS uint64
		truns      [][]byte
	)

	tpos := 0
	for tpos < len(trafPayload) {
		ttyp, childRaw, childHdrLen, nextPos, err := nextRawBox(trafPayload, tpos)
		if err != nil {
			return err
		}
		childPayload := childRaw[childHdrLen:]
		switch ttyp {
		case "tfhd":
			parsed, err := parseAudioTFHD(childPayload)
			if err != nil {
				return err
			}
			tfhd = parsed
			hasTFHD = true
		case "tfdt":
			bdt, err := parseTFDT(childPayload)
			if err != nil {
				return err
			}
			rawBaseDTS = bdt
			hasTFDT = true
		case "trun":
			truns = append(truns, childPayload)
		}
		tpos = nextPos
	}
	if !hasTFHD {
		return fmt.Errorf("%w: audio traf missing tfhd", ErrStreamMalformed)
	}
	if a.trackID != 0 && tfhd.trackID != a.trackID {
		return nil
	}
	if a.trackID == 0 {
		a.trackID = tfhd.trackID
	}

	defaultDur := a.defaultSampleDuration
	if tfhd.hasDefaultDuration {
		defaultDur = tfhd.defaultDuration
	}
	defaultSize := a.defaultSampleSize
	if tfhd.hasDefaultSize {
		defaultSize = tfhd.defaultSize
	}

	if !a.anchorDecided {
		a.anchorDecided = true
		anchorStartMS := a.schedule[0].StartMS
		if a.timescale > 0 && anchorStartMS > 0 {
			actualStartMS := cmaf.RescaleInt64(int64(rawBaseDTS), cmaf.MillisecondsPerSecond, int64(a.timescale))
			diffMS := anchorStartMS - actualStartMS
			if diffMS > timestampRebaseDeadbandMS || diffMS < -timestampRebaseDeadbandMS {
				targetUnits := uint64(cmaf.RescaleInt64(anchorStartMS, int64(a.timescale), cmaf.MillisecondsPerSecond))
				a.anchorDeltaUnits = int64(targetUnits) - int64(rawBaseDTS)
			}
		}
		a.streamDTS = applyDeltaU64(rawBaseDTS, a.anchorDeltaUnits)
	} else if hasTFDT && a.timescale > 0 {
		// Resync on real source audio gaps/discontinuities (>20ms) while absorbing
		// smaller encoder/container rounding jitter smoothly.
		expectedDTS := applyDeltaU64(rawBaseDTS, a.anchorDeltaUnits)
		var diffUnits uint64
		if expectedDTS >= a.streamDTS {
			diffUnits = expectedDTS - a.streamDTS
		} else {
			diffUnits = a.streamDTS - expectedDTS
		}
		thresholdUnits := uint64(cmaf.RescaleInt64(timestampRebaseDeadbandMS, int64(a.timescale), cmaf.MillisecondsPerSecond))
		if diffUnits > thresholdUnits {
			a.streamDTS = expectedDTS
		}
	}

	dataPos := mdatPayloadStart
	for _, trunPayload := range truns {
		if len(trunPayload) < 8 {
			return fmt.Errorf("%w: truncated trun", ErrStreamMalformed)
		}
		flags := uint32(trunPayload[1])<<16 | uint32(trunPayload[2])<<8 | uint32(trunPayload[3])
		sampleCount := binary.BigEndian.Uint32(trunPayload[4:8])

		off := 8
		if flags&trunFlagDataOffsetPresent != 0 {
			if off+4 > len(trunPayload) {
				return fmt.Errorf("%w: truncated trun data_offset", ErrStreamMalformed)
			}
			dataOff := int32(binary.BigEndian.Uint32(trunPayload[off : off+4]))
			dataPos = moofStart + int(dataOff)
			if dataPos < mdatPayloadStart || dataPos > mdatEnd {
				return fmt.Errorf("%w: trun data_offset %d outside mdat [%d,%d]", ErrStreamMalformed, dataOff, mdatPayloadStart-moofStart, mdatEnd-moofStart)
			}
			off += 4
		}
		if flags&trunFlagFirstSampleFlagsPresent != 0 {
			if off+4 > len(trunPayload) {
				return fmt.Errorf("%w: truncated trun first_sample_flags", ErrStreamMalformed)
			}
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
		if uint64(sampleCount)*uint64(entryBytes) > uint64(len(trunPayload)-off) {
			return fmt.Errorf("%w: truncated trun sample entries", ErrStreamMalformed)
		}

		for i := uint32(0); i < sampleCount; i++ {
			dur := defaultDur
			if hasDur {
				dur = binary.BigEndian.Uint32(trunPayload[off : off+4])
				off += 4
			}
			sz := defaultSize
			if hasSize {
				sz = binary.BigEndian.Uint32(trunPayload[off : off+4])
				off += 4
			}
			if hasFlags {
				off += 4
			}
			if hasCTO {
				off += 4
			}

			if int64(sz) > int64(mdatEnd-dataPos) {
				return fmt.Errorf("%w: audio sample size %d exceeds mdat remaining %d", ErrStreamMalformed, sz, mdatEnd-dataPos)
			}
			payload := rawFrag[dataPos : dataPos+int(sz)]
			dataPos += int(sz)

			a.pending = append(a.pending, alignedAudioSample{
				dts:      a.streamDTS,
				duration: dur,
				data:     payload,
			})
			a.streamDTS += uint64(dur)
		}
	}

	return nil
}

func buildAlignedAudioFragment(seq, trackID uint32, batch []alignedAudioSample) ([]byte, uint64) {
	var (
		totalDataBytes int
		durUnits       uint64
	)
	for _, s := range batch {
		totalDataBytes += len(s.data)
		durUnits += uint64(s.duration)
	}

	w := newBoxWriter(128 + len(batch)*8 + totalDataBytes)

	// styp: msdh / msix / cmfc
	styp := w.beginBox("styp")
	w.fourCC("msdh")
	w.u32(0)
	w.fourCC("msdh")
	w.fourCC("msix")
	w.fourCC("cmfc")
	w.endBox(styp)

	// moof
	moofStart := w.beginBox("moof")

	// mfhd v0
	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(seq)
	w.endBox(mfhd)

	// traf
	traf := w.beginBox("traf")

	// tfhd v0: default-base-is-moof | default-sample-flags-present
	tfhd := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
	w.u32(trackID)
	w.u32(sampleFlagSync)
	w.endBox(tfhd)

	// tfdt v1 (64-bit baseMediaDecodeTime)
	tfdt := w.beginFullBox("tfdt", 1, 0)
	w.u64(batch[0].dts)
	w.endBox(tfdt)

	// trun v0: data_offset + per-sample duration and size
	trunFlags := trunFlagDataOffsetPresent | trunFlagSampleDurationPresent | trunFlagSampleSizePresent
	trun := w.beginFullBox("trun", 0, trunFlags)
	w.u32(uint32(len(batch)))
	dataOffsetPos := w.len()
	w.i32(0) // patched once mdat payload starts
	for _, s := range batch {
		w.u32(s.duration)
		w.u32(uint32(len(s.data)))
	}
	w.endBox(trun)

	w.endBox(traf)
	w.endBox(moofStart)

	// mdat
	mdat := w.beginBox("mdat")
	dataOffset := w.len() - moofStart
	w.patchI32(dataOffsetPos, int32(dataOffset))
	for _, s := range batch {
		w.raw(s.data)
	}
	w.endBox(mdat)

	return w.bytes(), durUnits
}
