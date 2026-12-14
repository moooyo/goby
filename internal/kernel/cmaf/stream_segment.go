package cmaf

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"math"
)

const (
	// maxStreamReadBatchBytes bounds how many raw sample payload bytes are read
	// ahead per coalesced batch during bounded CMAF fragment streaming.
	maxStreamReadBatchBytes int64 = 4 << 20

	// maxStreamReadBatchSamples bounds the per-batch sample descriptor count so
	// high-rate audio tracks keep per-batch allocations tiny.
	maxStreamReadBatchSamples = 4096

	// maxNormalizeShrinkMargin bounds the maximum byte reduction possible from
	// NormalizeSample (ADTS header stripping, AV1 TD stripping, HEVC VPS/SPS/PPS
	// stripping) when validating borderline oversized samples upfront.
	maxNormalizeShrinkMargin int64 = 64 << 10

	// maxRawAudioStreamChunkBytes bounds each emitted chunk during streaming GBRA
	// raw-audio segment delivery.
	maxRawAudioStreamChunkBytes int64 = 4 << 20
)

// EstimateVideoSegmentBytes returns an estimated total CMAF segment byte length
// for seg using DefaultFragmentBudget() from in-memory index metadata with zero
// origin I/O. It returns (0, false) for containers (such as MKV) whose track
// sample sizes are not stored in the container index.
func (idx *MultiAudioIndex) EstimateVideoSegmentBytes(seg SegmentSpec) (int64, bool) {
	return idx.EstimateVideoSegmentBytesWithBudget(seg, DefaultFragmentBudget())
}

// EstimateVideoSegmentBytesWithBudget estimates the total CMAF byte length of
// the video track in seg under budget without reading sample payloads.
func (idx *MultiAudioIndex) EstimateVideoSegmentBytesWithBudget(seg SegmentSpec, budget FragmentBudget) (int64, bool) {
	if idx == nil || idx.Container != "mp4" || idx.mp4 == nil || idx.mp4.video == nil {
		return 0, false
	}
	vStart, vEnd := selectMP4VideoRange(idx.mp4.video, seg)
	if vEnd <= vStart {
		return 0, false
	}
	est, err := estimateMP4TrackSegmentBytes(idx.mp4.video, vStart, vEnd, false, budget)
	if err != nil {
		return 0, false
	}
	return est, true
}

// EstimateAudioSegmentBytes returns an estimated total CMAF segment byte length
// for audioPos in seg using DefaultFragmentBudget() with zero origin I/O.
func (idx *MultiAudioIndex) EstimateAudioSegmentBytes(audioPos int, seg SegmentSpec) (int64, bool) {
	return idx.EstimateAudioSegmentBytesWithBudget(audioPos, seg, DefaultFragmentBudget())
}

// EstimateAudioSegmentBytesWithBudget estimates the total CMAF byte length of
// audioPos in seg under budget without reading sample payloads.
func (idx *MultiAudioIndex) EstimateAudioSegmentBytesWithBudget(audioPos int, seg SegmentSpec, budget FragmentBudget) (int64, bool) {
	if idx == nil || idx.Container != "mp4" || idx.mp4 == nil || audioPos < 0 || audioPos >= len(idx.mp4.audios) || idx.mp4.audios[audioPos] == nil {
		return 0, false
	}
	if audioPos >= len(idx.AudioTracks) || !idx.AudioTracks[audioPos].CMAFMuxable {
		return 0, false
	}
	audio := idx.mp4.audios[audioPos]
	_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(idx.mp4.video, seg, idx.DurationMS)
	aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
	if aEnd <= aStart {
		return 0, false
	}
	est, err := estimateMP4TrackSegmentBytes(audio, aStart, aEnd, true, budget)
	if err != nil {
		return 0, false
	}
	return est, true
}

// EstimateRawAudioSegmentBytes returns the exact GBRA v1 byte length for
// audioPos in seg from in-memory MP4 metadata with zero origin I/O.
func (idx *MultiAudioIndex) EstimateRawAudioSegmentBytes(audioPos int, seg SegmentSpec) (int64, bool) {
	if idx == nil || idx.Container != "mp4" || idx.mp4 == nil || audioPos < 0 || audioPos >= len(idx.mp4.audios) || idx.mp4.audios[audioPos] == nil {
		return 0, false
	}
	if audioPos >= len(idx.AudioTracks) {
		return 0, false
	}
	audio := idx.mp4.audios[audioPos]
	_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(idx.mp4.video, seg, idx.DurationMS)
	aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
	if aEnd <= aStart {
		return 0, false
	}
	total := int64(rawAudioHeaderSize) + int64(len(idx.AudioTracks[audioPos].Config.CodecConfig))
	for i := aStart; i < aEnd; i++ {
		total += 8 + int64(audio.sampleSize(i))
	}
	return total, true
}

// StreamVideoMediaSegmentWithBudget demuxes, normalizes, and emits bounded
// atomic single-track (track_ID = 1) CMAF fragments progressively via emit
// without holding the entire segment's sample payloads in memory. Each emitted
// fragment has its own backing array; emit may retain it for immutable caching.
//
// Container offsets, MKV B-frame reorder depth, and per-box limits are
// validated before emit is invoked for fragment 0 so deterministic packaging
// incompatibilities (such as ErrOversizedSample) emit zero partial output.
// Passing emit == nil performs upfront validation and planning only.
func (idx *MultiAudioIndex) StreamVideoMediaSegmentWithBudget(
	r io.ReaderAt,
	seq uint32,
	seg SegmentSpec,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	if idx == nil || r == nil {
		return SegmentBuildResult{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if idx.VideoTrack == nil {
		return SegmentBuildResult{}, ErrFallback{Reason: "video_track_not_found"}
	}
	switch idx.Container {
	case "mp4":
		m := idx.mp4
		if m == nil || m.video == nil {
			return SegmentBuildResult{}, ErrFallback{Reason: "mp4_not_indexed"}
		}
		vStart, vEnd := selectMP4VideoRange(m.video, seg)
		return streamMP4TrackSegment(r, m.video, m.fileSize, vStart, vEnd, false, seq, policy, budget, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || m.video == nil || len(m.cues) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVTrackSegment(m, idx.DurationMS, r, seg, m.video, nil, seq, policy, budget, emit)
	default:
		return SegmentBuildResult{}, ErrFallback{Reason: "unknown_container"}
	}
}

// StreamAudioMediaSegmentWithBudget demuxes, normalizes, and emits bounded
// atomic single-track (track_ID = 1) CMAF audio fragments progressively via
// emit without materializing the full segment in memory. As for video, each
// emitted fragment has its own backing array and may be retained.
func (idx *MultiAudioIndex) StreamAudioMediaSegmentWithBudget(
	r io.ReaderAt,
	audioPos int,
	seq uint32,
	seg SegmentSpec,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	if idx == nil || r == nil {
		return SegmentBuildResult{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return SegmentBuildResult{}, ErrFallback{Reason: "audio_track_not_found"}
	}
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return SegmentBuildResult{}, ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
	}
	switch idx.Container {
	case "mp4":
		m := idx.mp4
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
			return SegmentBuildResult{}, ErrFallback{Reason: "mp4_not_indexed"}
		}
		audio := m.audios[audioPos]
		_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
		aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
		return streamMP4TrackSegment(r, audio, m.fileSize, aStart, aEnd, true, seq, policy, budget, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVTrackSegment(m, idx.DurationMS, r, seg, nil, m.audios[audioPos], seq, policy, budget, emit)
	default:
		return SegmentBuildResult{}, ErrFallback{Reason: "unknown_container"}
	}
}

// StreamRawAudioSegmentWithPolicy validates and streams a GBRA v1 raw-audio
// segment in bounded chunks via emit without holding the full segment in RAM.
// Passing emit == nil performs upfront validation and returns the total byte length.
func (idx *MultiAudioIndex) StreamRawAudioSegmentWithPolicy(
	r io.ReaderAt,
	audioPos int,
	seg SegmentSpec,
	policy CoalescePolicy,
	emit func(chunk []byte, totalBytes int64) error,
) (int64, error) {
	if idx == nil || r == nil {
		return 0, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return 0, ErrFallback{Reason: "audio_track_not_found"}
	}
	at := idx.AudioTracks[audioPos]
	switch idx.Container {
	case "mp4":
		m := idx.mp4
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
			return 0, ErrFallback{Reason: "mp4_not_indexed"}
		}
		audio := m.audios[audioPos]
		_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
		aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
		return streamMP4RawAudioSegment(r, audio, m.fileSize, aStart, aEnd, at.Config, at.CodecID, policy, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
			return 0, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVRawAudioSegment(m, idx.DurationMS, r, seg, m.audios[audioPos], at.Config, at.CodecID, policy, emit)
	default:
		return 0, ErrFallback{Reason: "unknown_container"}
	}
}

// singleTrackFragmentEmitter packs normalized samples for a single CMAF track
// (track_ID = 1) into consecutive bounded moof+mdat fragments on sample
// boundaries, retaining only the current fragment's samples in memory.
type singleTrackFragmentEmitter struct {
	seq               uint32
	codec             Codec
	timescale         uint32
	isVideo           bool
	budget            FragmentBudget
	estimatedSegBytes int64
	emit              func(frag []byte, meta FragmentMeta) error

	fragIdx         int
	sampleCursor    int
	curDTS          uint64
	state           trackFragState
	samples         []Sample
	metas           []FragmentMeta
	totalSegBytes   int64
	maxBoxBytesUsed int64
}

func newSingleTrackFragmentEmitter(
	seq uint32,
	cfg TrackConfig,
	baseDTS uint64,
	budget FragmentBudget,
	estimatedSegBytes int64,
	emit func(frag []byte, meta FragmentMeta) error,
) (*singleTrackFragmentEmitter, error) {
	b, err := budget.normalized()
	if err != nil {
		return nil, err
	}
	if !cfg.Codec.Valid() {
		return nil, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	return &singleTrackFragmentEmitter{
		seq:               seq,
		codec:             cfg.Codec,
		timescale:         cfg.Timescale,
		isVideo:           cfg.Codec.IsVideo(),
		budget:            b,
		estimatedSegBytes: estimatedSegBytes,
		emit:              emit,
		curDTS:            baseDTS,
		state: trackFragState{
			trackIdx: 0,
			start:    0,
			baseDTS:  baseDTS,
		},
		maxBoxBytesUsed: stypBoxSize,
	}, nil
}

func (e *singleTrackFragmentEmitter) push(sampleIdx int, s Sample) error {
	if stypBoxSize > e.budget.MaxBoxBytes {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: len(s.Data),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: e.budget.MaxBoxBytes,
		}
	}
	mdatSingle := mdatHeaderSize + int64(len(s.Data))
	if mdatSingle > e.budget.MaxBoxBytes {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: len(s.Data),
			BoxType:     "mdat",
			BoxBytes:    mdatSingle,
			MaxBoxBytes: e.budget.MaxBoxBytes,
		}
	}

	for {
		prefixBytes := int64(0)
		if e.fragIdx == 0 {
			prefixBytes = stypBoxSize
		}
		nextState := e.state.withSample(s, e.isVideo)
		newMoof := moofHeaderAndMFHDSize + nextState.trafSize(e.isVideo)
		newMdat := mdatHeaderSize + nextState.payloadBytes
		newTotal := prefixBytes + newMoof + newMdat

		if newMoof > e.budget.MaxBoxBytes {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: len(s.Data),
					BoxType:     "moof",
					BoxBytes:    newMoof,
					MaxBoxBytes: e.budget.MaxBoxBytes,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if newMdat > e.budget.MaxBoxBytes {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: len(s.Data),
					BoxType:     "mdat",
					BoxBytes:    newMdat,
					MaxBoxBytes: e.budget.MaxBoxBytes,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if newMoof+newMdat > math.MaxInt32 {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: len(s.Data),
					BoxType:     "mdat",
					BoxBytes:    newMdat,
					MaxBoxBytes: math.MaxInt32 - newMoof,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if e.state.count > 0 {
			if newTotal > e.budget.TargetBytes || exceedsDurationBudget(nextState.durationTicks, e.timescale, e.budget.TargetDurationMS) {
				if err := e.flush(); err != nil {
					return err
				}
				continue
			}
		}

		e.state = nextState
		if e.emit != nil {
			e.samples = append(e.samples, s)
		}
		e.curDTS += uint64(s.Duration)
		e.sampleCursor++
		return nil
	}
}

func (e *singleTrackFragmentEmitter) flush() error {
	if e.state.count == 0 {
		return nil
	}
	includeStyp := e.fragIdx == 0
	prefixBytes := int64(0)
	if includeStyp {
		prefixBytes = stypBoxSize
	}
	moofBytes := moofHeaderAndMFHDSize + e.state.trafSize(e.isVideo)
	mdatBytes := mdatHeaderSize + e.state.payloadBytes
	fragTotal := prefixBytes + moofBytes + mdatBytes
	fragSeq := e.seq + uint32(e.fragIdx)

	if moofBytes > e.maxBoxBytesUsed {
		e.maxBoxBytesUsed = moofBytes
	}
	if mdatBytes > e.maxBoxBytesUsed {
		e.maxBoxBytesUsed = mdatBytes
	}
	e.totalSegBytes += fragTotal

	meta := FragmentMeta{
		Index:                 e.fragIdx,
		SequenceNumber:        fragSeq,
		MoofBytes:             int(moofBytes),
		MdatBytes:             int(mdatBytes),
		TotalBytes:            int(fragTotal),
		SegmentEstimatedBytes: e.estimatedSegBytes,
		StartsWithSync:        e.state.firstIsSync,
		Tracks: []FragmentTrackMeta{
			{
				TrackID:             1,
				Codec:               e.codec,
				Timescale:           e.timescale,
				BaseMediaDecodeTime: e.state.baseDTS,
				DurationTicks:       e.state.durationTicks,
				SampleStart:         e.state.start,
				SampleCount:         e.state.count,
				FirstSampleIsSync:   e.state.firstIsSync,
				SyncSampleCount:     e.state.syncCount,
			},
		},
	}
	e.metas = append(e.metas, meta)

	if e.emit != nil {
		localState := e.state
		localState.start = 0
		pf := plannedFragment{
			includeStyp: includeStyp,
			seq:         fragSeq,
			tracks:      []trackFragState{localState},
			meta:        meta,
		}
		w := newBoxWriter(int(fragTotal))
		writeMediaFragment(w, []SegmentTrack{
			{
				TrackID:   1,
				Codec:     e.codec,
				Timescale: e.timescale,
				Samples:   e.samples,
			},
		}, pf)
		// Drop sample payload references before invoking emit so slow HTTP
		// flushes retain only the serialized fragment buffer.
		e.samples = nil
		if err := e.emit(w.bytes(), meta); err != nil {
			return err
		}
	} else {
		e.samples = nil
	}

	e.fragIdx++
	e.state = trackFragState{
		trackIdx: 0,
		start:    e.sampleCursor,
		baseDTS:  e.curDTS,
	}
	return nil
}

func (e *singleTrackFragmentEmitter) finish() (SegmentBuildResult, error) {
	if e.sampleCursor == 0 {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}
	if err := e.flush(); err != nil {
		return SegmentBuildResult{}, err
	}
	for i := range e.metas {
		if e.metas[i].SegmentEstimatedBytes == 0 {
			e.metas[i].SegmentEstimatedBytes = e.totalSegBytes
		}
	}
	return SegmentBuildResult{
		FragmentCount:      len(e.metas),
		TotalBytes:         int(e.totalSegBytes),
		MaxBoxBytesUsed:    int(e.maxBoxBytesUsed),
		NextSequenceNumber: e.seq + uint32(len(e.metas)),
		Fragments:          e.metas,
	}, nil
}

func codecCanShrinkOnNormalize(c Codec) bool {
	return c == CodecHEVC || c == CodecAV1 || c == CodecAAC
}

func checkUpfrontSampleBoxCap(
	r io.ReaderAt,
	cfg TrackConfig,
	sampleIdx int,
	off int64,
	rawSize int,
	maxBoxBytes int64,
) error {
	mdatRaw := mdatHeaderSize + int64(rawSize)
	if mdatRaw <= maxBoxBytes {
		return nil
	}
	if r == nil || !codecCanShrinkOnNormalize(cfg.Codec) || int64(rawSize) > maxBoxBytes+maxNormalizeShrinkMargin {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: rawSize,
			BoxType:     "mdat",
			BoxBytes:    mdatRaw,
			MaxBoxBytes: maxBoxBytes,
		}
	}
	buf := make([]byte, rawSize)
	if _, err := readFullAt(r, buf, off); err != nil {
		return err
	}
	norm, err := NormalizeSample(cfg, buf)
	if err != nil {
		return err
	}
	mdatNorm := mdatHeaderSize + int64(len(norm))
	if mdatNorm > maxBoxBytes {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: len(norm),
			BoxType:     "mdat",
			BoxBytes:    mdatNorm,
			MaxBoxBytes: maxBoxBytes,
		}
	}
	return nil
}

// mp4TimingIter computes exact per-sample Duration, CTSOffset, and IsSync in
// O(1) memory, matching buildMP4SegmentTrack for both non-negative and clamped
// negative-DTS edit-list timelines.
type mp4TimingIter struct {
	tbl     *mp4TrackTable
	start   int
	count   int
	isAudio bool

	negativeClamp bool
	minStep       int64
	segEndRawDTS  int64

	idx        int
	curRawDTS  int64
	curWantPTS int64
	curOrigDur uint32
	curAdjDTS  int64
	baseDTS    uint64
}

func newMP4TimingIter(tbl *mp4TrackTable, start, end int, isAudio bool, segEndRawDTS int64) mp4TimingIter {
	n := end - start
	it := mp4TimingIter{
		tbl:          tbl,
		start:        start,
		count:        n,
		isAudio:      isAudio,
		segEndRawDTS: segEndRawDTS,
	}
	if n <= 0 {
		return it
	}
	rawBaseDTS := tbl.dtsAt(start) + tbl.dtsShift
	if rawBaseDTS >= 0 {
		it.baseDTS = uint64(rawBaseDTS)
		return it
	}
	it.negativeClamp = true
	it.minStep = 1
	if tbl.cfg.Timescale > 90_000 {
		it.minStep = (int64(tbl.cfg.Timescale) + 89_999) / 90_000
	}
	it.curWantPTS, it.curAdjDTS, it.curOrigDur, it.curRawDTS = it.computeStep(0, rawBaseDTS, 0)
	it.baseDTS = uint64(it.curAdjDTS)
	return it
}

func (it *mp4TimingIter) computeStep(i int, rawDTS, prevAdjDTS int64) (wantPTS, adjDTS int64, origDur uint32, nextRawDTS int64) {
	sIdx := it.start + i
	origDur = it.tbl.durationAt(sIdx)
	wantPTS = rawDTS + int64(it.tbl.ctsAt(sIdx)) + int64(it.tbl.ctsShift)
	nextRawDTS = rawDTS + int64(origDur)
	d := rawDTS
	if i == 0 {
		if d < 0 {
			d = 0
		}
	} else if d <= prevAdjDTS {
		step := it.minStep
		if step > 1 && prevAdjDTS+step > wantPTS {
			step = 1
		}
		d = prevAdjDTS + step
	}
	adjDTS = d
	return wantPTS, adjDTS, origDur, nextRawDTS
}

func (it *mp4TimingIter) next() (dur uint32, cts int32, isSync bool) {
	i := it.idx
	sIdx := it.start + i
	it.idx++
	if it.isAudio {
		isSync = true
	} else {
		isSync = it.tbl.isSyncSample(sIdx)
	}
	if !it.negativeClamp {
		return it.tbl.durationAt(sIdx), it.tbl.ctsAt(sIdx) + it.tbl.ctsShift, isSync
	}
	if i+1 < it.count {
		nextWantPTS, nextAdjDTS, nextOrigDur, nextRawDTS := it.computeStep(i+1, it.curRawDTS, it.curAdjDTS)
		dur = uint32(nextAdjDTS - it.curAdjDTS)
		cts64 := it.curWantPTS - it.curAdjDTS
		if cts64 < 0 {
			cts64 = 0
		} else if cts64 > math.MaxInt32 {
			cts64 = math.MaxInt32
		}
		cts = int32(cts64)
		it.curWantPTS = nextWantPTS
		it.curAdjDTS = nextAdjDTS
		it.curOrigDur = nextOrigDur
		it.curRawDTS = nextRawDTS
		return dur, cts, isSync
	}
	if it.segEndRawDTS > it.curAdjDTS {
		dur = uint32(it.segEndRawDTS - it.curAdjDTS)
	} else {
		dur = it.curOrigDur
	}
	cts64 := it.curWantPTS - it.curAdjDTS
	if cts64 < 0 {
		cts64 = 0
	} else if cts64 > math.MaxInt32 {
		cts64 = math.MaxInt32
	}
	return dur, int32(cts64), isSync
}

// mp4ChunkCursor walks sequential sample file offsets in amortized O(1) per sample.
type mp4ChunkCursor struct {
	tbl               *mp4TrackTable
	fileSize          int64
	curChunkEndSample uint32
	curOffset         int64
	haveChunk         bool
}

func (c *mp4ChunkCursor) nextOffset(sampleIdx int) (off int64, sz int, err error) {
	sz = int(c.tbl.sampleSize(sampleIdx))
	if c.haveChunk && uint32(sampleIdx) < c.curChunkEndSample {
		off = c.curOffset
		c.curOffset += int64(sz)
	} else {
		chunkIdx, chunkFirstSample, spc, ok := c.tbl.locateSampleChunk(uint32(sampleIdx))
		if !ok {
			return 0, 0, ErrFallback{Reason: "mp4_invalid_stsc_lookup"}
		}
		base, ok := c.tbl.chunkOffset(chunkIdx)
		if !ok {
			return 0, 0, ErrFallback{Reason: "mp4_chunk_out_of_range"}
		}
		off = base
		if c.tbl.constSize != 0 {
			off += int64(uint32(sampleIdx)-chunkFirstSample) * int64(c.tbl.constSize)
		} else {
			for s := int(chunkFirstSample); s < sampleIdx; s++ {
				off += int64(c.tbl.sampleSizes[s])
			}
		}
		c.curChunkEndSample = chunkFirstSample + spc
		c.curOffset = off + int64(sz)
		c.haveChunk = true
	}
	if c.fileSize > 0 && (off < 0 || off+int64(sz) > c.fileSize) {
		return 0, 0, ErrFallback{Reason: "mp4_sample_past_eof"}
	}
	if off < 0 {
		return 0, 0, ErrFallback{Reason: "mp4_sample_past_eof"}
	}
	return off, sz, nil
}

func estimateMP4TrackSegmentBytes(tbl *mp4TrackTable, start, end int, isAudio bool, budget FragmentBudget) (int64, error) {
	b, err := budget.normalized()
	if err != nil {
		return 0, err
	}
	plan, _, err := validateAndPlanMP4TrackMeta(nil, tbl, 0, start, end, isAudio, 1, b)
	if err != nil {
		return 0, err
	}
	return int64(plan.TotalBytes), nil
}

func (e *singleTrackFragmentEmitter) pushMeta(sampleIdx int, sampleBytes int, dur uint32, cts int32, isSync bool) error {
	if stypBoxSize > e.budget.MaxBoxBytes {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: sampleBytes,
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: e.budget.MaxBoxBytes,
		}
	}
	mdatSingle := mdatHeaderSize + int64(sampleBytes)
	if mdatSingle > e.budget.MaxBoxBytes {
		return ErrOversizedSample{
			TrackID:     1,
			SampleIndex: sampleIdx,
			SampleBytes: sampleBytes,
			BoxType:     "mdat",
			BoxBytes:    mdatSingle,
			MaxBoxBytes: e.budget.MaxBoxBytes,
		}
	}
	s := Sample{
		Duration:  dur,
		CTSOffset: cts,
		IsSync:    isSync,
	}
	for {
		prefixBytes := int64(0)
		if e.fragIdx == 0 {
			prefixBytes = stypBoxSize
		}
		nextState := e.state.withSample(s, e.isVideo)
		nextState.payloadBytes += int64(sampleBytes)
		newMoof := moofHeaderAndMFHDSize + nextState.trafSize(e.isVideo)
		newMdat := mdatHeaderSize + nextState.payloadBytes
		newTotal := prefixBytes + newMoof + newMdat

		if newMoof > e.budget.MaxBoxBytes {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: sampleBytes,
					BoxType:     "moof",
					BoxBytes:    newMoof,
					MaxBoxBytes: e.budget.MaxBoxBytes,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if newMdat > e.budget.MaxBoxBytes {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: sampleBytes,
					BoxType:     "mdat",
					BoxBytes:    newMdat,
					MaxBoxBytes: e.budget.MaxBoxBytes,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if newMoof+newMdat > math.MaxInt32 {
			if e.state.count == 0 {
				return ErrOversizedSample{
					TrackID:     1,
					SampleIndex: sampleIdx,
					SampleBytes: sampleBytes,
					BoxType:     "mdat",
					BoxBytes:    newMdat,
					MaxBoxBytes: math.MaxInt32 - newMoof,
				}
			}
			if err := e.flush(); err != nil {
				return err
			}
			continue
		}
		if e.state.count > 0 {
			if newTotal > e.budget.TargetBytes || exceedsDurationBudget(nextState.durationTicks, e.timescale, e.budget.TargetDurationMS) {
				if err := e.flush(); err != nil {
					return err
				}
				continue
			}
		}

		e.state = nextState
		e.curDTS += uint64(dur)
		e.sampleCursor++
		return nil
	}
}

func streamMP4TrackSegment(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	isAudio bool,
	seq uint32,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	b, err := budget.normalized()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	plan, segEndRawDTS, err := validateAndPlanMP4TrackMeta(r, tbl, fileSize, start, end, isAudio, seq, b)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return plan, nil
	}

	p := policy.normalized()
	readBatchCap := min(b.TargetBytes, maxStreamReadBatchBytes)
	if p.MaxChunkBytes > 0 && p.MaxChunkBytes < readBatchCap {
		readBatchCap = p.MaxChunkBytes
	}
	if readBatchCap < 256<<10 {
		readBatchCap = min(b.TargetBytes, 256<<10)
	}

	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	emitter, err := newSingleTrackFragmentEmitter(seq, tbl.cfg, timing.baseDTS, b, int64(plan.TotalBytes), emit)
	if err != nil {
		return SegmentBuildResult{}, err
	}

	cursor := mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	for pos := start; pos < end; {
		batchStart := pos
		var (
			reqs       []sampleReadReq
			batchBytes int64
		)
		for pos < end && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := int(tbl.sampleSize(pos))
			if pos > batchStart && batchBytes+int64(sz) > readBatchCap {
				break
			}
			off, _, oErr := cursor.nextOffset(pos)
			if oErr != nil {
				return SegmentBuildResult{}, oErr
			}
			reqs = append(reqs, sampleReadReq{
				trackRole: 0,
				samplePos: pos - batchStart,
				offset:    off,
				size:      sz,
			})
			batchBytes += int64(sz)
			pos++
		}

		rawBufs := make([][]byte, len(reqs))
		if err := executeCoalescedReadsWithPolicy(r, reqs, rawBufs, nil, p); err != nil {
			return SegmentBuildResult{}, err
		}
		for k, raw := range rawBufs {
			rawBufs[k] = nil
			norm, nErr := NormalizeSample(tbl.cfg, raw)
			if nErr != nil {
				return SegmentBuildResult{}, nErr
			}
			dur, cts, isSync := timing.next()
			if err := emitter.push(batchStart-start+k, Sample{
				Data:      norm,
				Duration:  dur,
				CTSOffset: cts,
				IsSync:    isSync,
			}); err != nil {
				return SegmentBuildResult{}, err
			}
		}
	}

	return emitter.finish()
}

func validateAndPlanMP4TrackMeta(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	isAudio bool,
	seq uint32,
	b FragmentBudget,
) (SegmentBuildResult, int64, error) {
	n := end - start
	if n <= 0 {
		return SegmentBuildResult{}, 0, ErrFallback{Reason: "segment_empty"}
	}
	if !tbl.cfg.Codec.Valid() {
		return SegmentBuildResult{}, 0, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, 0, ErrOversizedSample{
			TrackID:     1,
			SampleIndex: 0,
			SampleBytes: int(tbl.sampleSize(start)),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}

	rawBaseDTS := tbl.dtsAt(start) + tbl.dtsShift
	segEndRawDTS := rawBaseDTS
	if rawBaseDTS < 0 {
		for i := start; i < end; i++ {
			segEndRawDTS += int64(tbl.durationAt(i))
		}
	}

	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	dryEmitter, err := newSingleTrackFragmentEmitter(seq, tbl.cfg, timing.baseDTS, b, 0, nil)
	if err != nil {
		return SegmentBuildResult{}, 0, err
	}

	var cursor mp4ChunkCursor
	if fileSize > 0 {
		cursor = mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	}
	for i := 0; i < n; i++ {
		sIdx := start + i
		var (
			off int64
			sz  int
		)
		if fileSize > 0 {
			off, sz, err = cursor.nextOffset(sIdx)
			if err != nil {
				return SegmentBuildResult{}, 0, err
			}
		} else {
			sz = int(tbl.sampleSize(sIdx))
		}
		if err := checkUpfrontSampleBoxCap(r, tbl.cfg, i, off, sz, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, 0, err
		}
		dur, cts, isSync := timing.next()
		drySize := sz
		if mdatHeaderSize+int64(drySize) > b.MaxBoxBytes {
			drySize = int(b.MaxBoxBytes - mdatHeaderSize)
		}
		if err := dryEmitter.pushMeta(i, drySize, dur, cts, isSync); err != nil {
			return SegmentBuildResult{}, 0, err
		}
	}
	res, err := dryEmitter.finish()
	if err != nil {
		return SegmentBuildResult{}, 0, err
	}
	return res, segEndRawDTS, nil
}

// --- Bounded MKV metadata-first streaming ---

type mkvFrameSpan struct {
	off  int64
	size int
}

type mkvDecodedBlockSpans struct {
	trackNumber uint64
	relativeTS  int16
	keyframe    bool
	lacing      MKVLacingMode
	frames      []mkvFrameSpan
}

type mkvVideoFrameRef struct {
	off   int64
	size  int
	ptsMS int64
	ptsTS int64
	isKey bool
}

type mkvAudioFrameRef struct {
	off   int64
	size  int
	ptsNs int64
	ptsMS int64
	durNs int64
}

func streamMKVTrackSegment(
	m *mkvMultiAudioIndex,
	durationMS int64,
	r io.ReaderAt,
	seg SegmentSpec,
	video, audio *mkvTrackInfo,
	seq uint32,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	b, err := budget.normalized()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if m == nil || len(m.cues) == 0 {
		return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	var cfg TrackConfig
	if video != nil {
		cfg = video.cfg
	} else if audio != nil {
		cfg = audio.cfg
	} else {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_no_tracks"}
	}
	if !cfg.Codec.Valid() {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_unsupported_codec"}
	}

	bounds, videoRefs, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, video, audio)
	if err != nil {
		return SegmentBuildResult{}, err
	}

	if video != nil {
		if len(videoRefs) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
		}
		if stypBoxSize > b.MaxBoxBytes {
			return SegmentBuildResult{}, ErrOversizedSample{
				TrackID:     1,
				SampleIndex: 0,
				SampleBytes: videoRefs[0].size,
				BoxType:     "styp",
				BoxBytes:    stypBoxSize,
				MaxBoxBytes: b.MaxBoxBytes,
			}
		}
		baseDTS, dur, cts, err := computeMKVVideoRefTimings(video, videoRefs, seg, bounds.isLastSeg, m.videoReorderShift)
		if err != nil {
			return SegmentBuildResult{}, err
		}

		dryEmitter, err := newSingleTrackFragmentEmitter(seq, video.cfg, baseDTS, b, 0, nil)
		if err != nil {
			return SegmentBuildResult{}, err
		}
		for i, ref := range videoRefs {
			if err := checkUpfrontSampleBoxCap(r, video.cfg, i, ref.off, ref.size, b.MaxBoxBytes); err != nil {
				return SegmentBuildResult{}, err
			}
			drySize := ref.size
			if mdatHeaderSize+int64(drySize) > b.MaxBoxBytes {
				drySize = int(b.MaxBoxBytes - mdatHeaderSize)
			}
			if err := dryEmitter.pushMeta(i, drySize, dur[i], cts[i], ref.isKey); err != nil {
				return SegmentBuildResult{}, err
			}
		}
		plan, err := dryEmitter.finish()
		if err != nil {
			return SegmentBuildResult{}, err
		}
		if emit == nil {
			return plan, nil
		}

		return emitMKVTrackRefs(r, video.cfg, baseDTS, len(videoRefs), func(i int) (int64, int, uint32, int32, bool) {
			return videoRefs[i].off, videoRefs[i].size, dur[i], cts[i], videoRefs[i].isKey
		}, seq, policy, b, int64(plan.TotalBytes), emit)
	}

	if len(audioRefs) == 0 {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}
	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     1,
			SampleIndex: 0,
			SampleBytes: audioRefs[0].size,
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}
	baseDTS, dur := computeMKVAudioRefTimings(audio, audioRefs)
	dryEmitter, err := newSingleTrackFragmentEmitter(seq, audio.cfg, baseDTS, b, 0, nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	for i, ref := range audioRefs {
		if err := checkUpfrontSampleBoxCap(r, audio.cfg, i, ref.off, ref.size, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, err
		}
		drySize := ref.size
		if mdatHeaderSize+int64(drySize) > b.MaxBoxBytes {
			drySize = int(b.MaxBoxBytes - mdatHeaderSize)
		}
		if err := dryEmitter.pushMeta(i, drySize, dur[i], 0, true); err != nil {
			return SegmentBuildResult{}, err
		}
	}
	plan, err := dryEmitter.finish()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return plan, nil
	}

	return emitMKVTrackRefs(r, audio.cfg, baseDTS, len(audioRefs), func(i int) (int64, int, uint32, int32, bool) {
		return audioRefs[i].off, audioRefs[i].size, dur[i], 0, true
	}, seq, policy, b, int64(plan.TotalBytes), emit)
}

func emitMKVTrackRefs(
	r io.ReaderAt,
	cfg TrackConfig,
	baseDTS uint64,
	count int,
	getRef func(i int) (off int64, size int, dur uint32, cts int32, isSync bool),
	seq uint32,
	policy CoalescePolicy,
	b FragmentBudget,
	estTotalBytes int64,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	p := policy.normalized()
	readBatchCap := min(b.TargetBytes, maxStreamReadBatchBytes)
	if p.MaxChunkBytes > 0 && p.MaxChunkBytes < readBatchCap {
		readBatchCap = p.MaxChunkBytes
	}
	if readBatchCap < 256<<10 {
		readBatchCap = min(b.TargetBytes, 256<<10)
	}

	emitter, err := newSingleTrackFragmentEmitter(seq, cfg, baseDTS, b, estTotalBytes, emit)
	if err != nil {
		return SegmentBuildResult{}, err
	}

	for pos := 0; pos < count; {
		batchStart := pos
		var (
			reqs       []sampleReadReq
			batchBytes int64
		)
		for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
			off, sz, _, _, _ := getRef(pos)
			if pos > batchStart && batchBytes+int64(sz) > readBatchCap {
				break
			}
			reqs = append(reqs, sampleReadReq{
				trackRole: 0,
				samplePos: pos - batchStart,
				offset:    off,
				size:      sz,
			})
			batchBytes += int64(sz)
			pos++
		}

		rawBufs := make([][]byte, len(reqs))
		if err := executeCoalescedReadsWithPolicy(r, reqs, rawBufs, nil, p); err != nil {
			return SegmentBuildResult{}, err
		}
		for k, raw := range rawBufs {
			rawBufs[k] = nil
			norm, nErr := NormalizeSample(cfg, raw)
			if nErr != nil {
				return SegmentBuildResult{}, nErr
			}
			_, _, dur, cts, isSync := getRef(batchStart + k)
			if err := emitter.push(batchStart+k, Sample{
				Data:      norm,
				Duration:  dur,
				CTSOffset: cts,
				IsSync:    isSync,
			}); err != nil {
				return SegmentBuildResult{}, err
			}
		}
	}

	return emitter.finish()
}

func scanMKVSegmentFrameRefs(
	m *mkvMultiAudioIndex,
	durationMS int64,
	r io.ReaderAt,
	seg SegmentSpec,
	video, audio *mkvTrackInfo,
) (mkvSegmentScanBounds, []mkvVideoFrameRef, []mkvAudioFrameRef, error) {
	bounds := resolveMKVSegmentScanBounds(m, durationMS, seg, audio != nil)
	var (
		videoRefs  []mkvVideoFrameRef
		audioRefs  []mkvAudioFrameRef
		videoState = mkvVideoBeforeStart
	)
	targetTrackNum := uint64(0)
	if video != nil && audio == nil {
		targetTrackNum = video.trackNumber
	} else if audio != nil && video == nil {
		targetTrackNum = audio.trackNumber
	}

	const postEndMarginMS = 2 * MillisecondsPerSecond
	onClusterTS := func(clusterTS int64) bool {
		return !bounds.isLastSeg && (video == nil || videoState == mkvVideoDone) &&
			mkvTimeToMS(clusterTS, m.timestampScale) > seg.EndMS+postEndMarginMS
	}
	onBlock := func(blk mkvDecodedBlockSpans, clusterTS int64, blockDur uint64, clusterOffset int64) (bool, error) {
		if err := collectMKVBlockFrameRefs(
			r, m.timestampScale, video, audio, blk, clusterTS, blockDur, clusterOffset,
			bounds.startClusterOffset, bounds.endClusterOffset, seg, bounds.isLastSeg,
			&videoState, &videoRefs, &audioRefs,
		); err != nil {
			return false, err
		}
		return audio == nil && videoState == mkvVideoDone, nil
	}

	for cueIdx := bounds.scanStartCue; cueIdx < len(m.cues); cueIdx++ {
		spanStart := m.cues[cueIdx].clusterOffset
		if spanStart >= bounds.scanEndOffset {
			break
		}
		spanEnd := m.segEndOffset
		if cueIdx+1 < len(m.cues) && m.cues[cueIdx+1].clusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].clusterOffset
		}
		if spanEnd > bounds.scanEndOffset {
			spanEnd = bounds.scanEndOffset
		}
		if spanEnd <= spanStart {
			continue
		}
		stopped, err := walkMKVClusterSpanRefs(r, spanStart, spanEnd, m.segEndOffset, m.fileSize, targetTrackNum, onClusterTS, onBlock)
		if err != nil {
			return bounds, nil, nil, err
		}
		if stopped || (audio == nil && videoState == mkvVideoDone) {
			break
		}
	}
	return bounds, videoRefs, audioRefs, nil
}

func walkMKVClusterSpanRefs(
	r io.ReaderAt,
	spanStart, spanEnd, segEndOffset, fileSize int64,
	targetTrackNum uint64,
	onClusterTS func(clusterTS int64) bool,
	onBlock func(blk mkvDecodedBlockSpans, clusterTS int64, blockDur uint64, clusterOffset int64) (bool, error),
) (bool, error) {
	spanLen := spanEnd - spanStart
	if spanLen <= 0 {
		return false, nil
	}
	if spanLen > mkvClusterSingleReadCap {
		return walkMKVClusterSpanRefsStreaming(r, spanStart, spanEnd, fileSize, targetTrackNum, onClusterTS, onBlock)
	}

	spanBuf, err := borrowSpanAt(r, spanStart, spanLen)
	if err != nil {
		return false, err
	}

	pos := 0
	for pos < len(spanBuf) {
		elID, elSize, hdrLen, unknown, ok := readEBMLHeader(spanBuf, pos)
		if !ok {
			break
		}
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 && int64(pos+hdrLen)+elSize <= int64(len(spanBuf)) {
				pos += hdrLen + int(elSize)
				continue
			}
			break
		}
		clusterOffset := spanStart + int64(pos)
		pStart := pos + hdrLen
		var clusterPayload []byte
		if !unknown && elSize >= 0 {
			if elSize > MaxMKVClusterBytes {
				return false, ErrFallback{Reason: "mkv_cluster_too_large"}
			}
			if int64(pStart)+elSize > int64(len(spanBuf)) {
				streamEnd := min(segEndOffset, clusterOffset+int64(hdrLen)+elSize)
				return walkMKVClusterSpanRefsStreaming(r, clusterOffset, streamEnd, fileSize, targetTrackNum, onClusterTS, onBlock)
			}
			clusterPayload = spanBuf[pStart : pStart+int(elSize)]
			pos = pStart + int(elSize)
		} else {
			clusterPayload = spanBuf[pStart:]
			pos = len(spanBuf)
		}
		stopped, err := walkMKVClusterPayloadRefs(clusterPayload, clusterOffset, clusterOffset+int64(hdrLen), targetTrackNum, onClusterTS, onBlock)
		if err != nil || stopped {
			return stopped, err
		}
	}
	return false, nil
}

func walkMKVClusterPayloadRefs(
	payload []byte,
	clusterOffset, payloadBaseOff int64,
	targetTrackNum uint64,
	onClusterTS func(int64) bool,
	onBlock func(mkvDecodedBlockSpans, int64, uint64, int64) (bool, error),
) (bool, error) {
	var (
		clusterTS    int64
		hasClusterTS bool
	)
	for pos := 0; pos < len(payload); {
		id, elSize, hdrLen, unknown, ok := readEBMLHeader(payload, pos)
		if !ok || unknown || elSize < 0 || isMKVTopLevelID(id) {
			break
		}
		pStart := pos + hdrLen
		pEnd := pStart + int(elSize)
		if pEnd > len(payload) {
			return false, io.ErrUnexpectedEOF
		}
		childBuf := payload[pStart:pEnd]
		childOff := payloadBaseOff + int64(pStart)
		switch id {
		case mkvIDClusterTimestamp:
			if v, ok := ebmlUint(childBuf); ok && v <= math.MaxInt64 {
				clusterTS = int64(v)
				hasClusterTS = true
				if onClusterTS != nil && onClusterTS(clusterTS) {
					return true, nil
				}
			}
		case mkvIDSimpleBlock:
			if hasClusterTS {
				blk, matched, err := decodeMKVBlockSpans(childBuf, childOff, true, targetTrackNum)
				if err != nil {
					return false, err
				}
				if matched {
					stop, err := onBlock(blk, clusterTS, 0, clusterOffset)
					if err != nil || stop {
						return stop, err
					}
				}
			}
		case mkvIDBlockGroup:
			if hasClusterTS {
				blk, blockDur, matched, err := decodeMKVBlockGroupSpans(childBuf, childOff, targetTrackNum)
				if err != nil {
					return false, err
				}
				if matched {
					stop, err := onBlock(blk, clusterTS, blockDur, clusterOffset)
					if err != nil || stop {
						return stop, err
					}
				}
			}
		case mkvIDBlock:
			if hasClusterTS {
				blk, matched, err := decodeMKVBlockSpans(childBuf, childOff, false, targetTrackNum)
				if err != nil {
					return false, err
				}
				if matched {
					stop, err := onBlock(blk, clusterTS, 0, clusterOffset)
					if err != nil || stop {
						return stop, err
					}
				}
			}
		}
		pos = pEnd
	}
	return false, nil
}

func walkMKVClusterSpanRefsStreaming(
	r io.ReaderAt,
	spanStart, spanEnd, fileSize int64,
	targetTrackNum uint64,
	onClusterTS func(int64) bool,
	onBlock func(mkvDecodedBlockSpans, int64, uint64, int64) (bool, error),
) (bool, error) {
	if spanEnd <= spanStart {
		return false, nil
	}
	if fileSize > 0 && spanStart > fileSize {
		return false, io.ErrUnexpectedEOF
	}
	limit := spanEnd
	if fileSize > 0 && limit > fileSize {
		limit = fileSize
	}

	off := spanStart
	for off < limit {
		clusterOffset := off
		elID, elSize, hdrLen, unknown, ok, err := readEBMLHeaderAtErr(r, limit, off)
		if err != nil {
			return false, err
		}
		if !ok {
			break
		}
		off += int64(hdrLen)
		if elID != mkvIDCluster {
			if (elID == mkvIDVoid || elID == mkvIDCRC32) && !unknown && elSize >= 0 {
				if off+elSize > limit {
					return false, io.ErrUnexpectedEOF
				}
				off += elSize
				continue
			}
			break
		}
		if !unknown && elSize > MaxMKVClusterBytes {
			return false, ErrFallback{Reason: "mkv_cluster_too_large"}
		}
		clusterEnd := limit
		if !unknown && elSize >= 0 {
			declaredEnd := off + elSize
			if fileSize > 0 && declaredEnd > fileSize {
				return false, io.ErrUnexpectedEOF
			}
			if declaredEnd < clusterEnd {
				clusterEnd = declaredEnd
			}
		}

		var (
			clusterTS    int64
			hasClusterTS bool
		)
		for off < clusterEnd {
			cid, csz, chl, cunk, ok, err := readEBMLHeaderAtErr(r, clusterEnd, off)
			if err != nil {
				return false, err
			}
			if !ok {
				if !unknown {
					return false, io.ErrUnexpectedEOF
				}
				break
			}
			if isMKVTopLevelID(cid) {
				break
			}
			childPayloadOff := off + int64(chl)
			if cunk || csz < 0 {
				break
			}
			if childPayloadOff+csz > clusterEnd {
				return false, io.ErrUnexpectedEOF
			}

			switch cid {
			case mkvIDClusterTimestamp:
				if csz <= 8 {
					var tsBuf [8]byte
					if _, err := readFullAt(r, tsBuf[:csz], childPayloadOff); err != nil {
						return false, err
					}
					if v, ok := ebmlUint(tsBuf[:csz]); ok && v <= math.MaxInt64 {
						clusterTS = int64(v)
						hasClusterTS = true
						if onClusterTS != nil && onClusterTS(clusterTS) {
							return true, nil
						}
					}
				}
			case mkvIDSimpleBlock:
				if hasClusterTS {
					blk, matched, err := parseMKVBlockFrameSpansAt(r, childPayloadOff, csz, true, targetTrackNum)
					if err != nil {
						return false, err
					}
					if matched {
						stop, err := onBlock(blk, clusterTS, 0, clusterOffset)
						if err != nil || stop {
							return stop, err
						}
					}
				}
			case mkvIDBlockGroup:
				if hasClusterTS {
					blk, blockDur, matched, err := parseMKVBlockGroupSpansAt(r, childPayloadOff, csz, targetTrackNum)
					if err != nil {
						return false, err
					}
					if matched {
						stop, err := onBlock(blk, clusterTS, blockDur, clusterOffset)
						if err != nil || stop {
							return stop, err
						}
					}
				}
			case mkvIDBlock:
				if hasClusterTS {
					blk, matched, err := parseMKVBlockFrameSpansAt(r, childPayloadOff, csz, false, targetTrackNum)
					if err != nil {
						return false, err
					}
					if matched {
						stop, err := onBlock(blk, clusterTS, 0, clusterOffset)
						if err != nil || stop {
							return stop, err
						}
					}
				}
			}
			off = childPayloadOff + csz
		}
	}
	return false, nil
}

func readEBMLHeaderAtErr(r io.ReaderAt, limit, offset int64) (id uint32, size int64, hdrLen int, unknown bool, ok bool, err error) {
	if offset < 0 || offset >= limit {
		return 0, 0, 0, false, false, nil
	}
	var tmp [16]byte
	rem := min(limit-offset, int64(len(tmp)))
	n, rErr := r.ReadAt(tmp[:rem], offset)
	if rErr != nil && !errors.Is(rErr, io.EOF) {
		return 0, 0, 0, false, false, rErr
	}
	if n == 0 {
		if errors.Is(rErr, io.EOF) {
			return 0, 0, 0, false, false, io.ErrUnexpectedEOF
		}
		return 0, 0, 0, false, false, nil
	}
	id, size, hdrLen, unknown, ok = readEBMLHeader(tmp[:n], 0)
	if !ok && errors.Is(rErr, io.EOF) && int64(n) < rem {
		return 0, 0, 0, false, false, io.ErrUnexpectedEOF
	}
	return id, size, hdrLen, unknown, ok, nil
}

func decodeMKVBlockSpans(block []byte, blockOff int64, isSimpleBlock bool, targetTrackNum uint64) (mkvDecodedBlockSpans, bool, error) {
	tNum, tLen, unknown, ok := readEBMLSize(block, 0)
	if !ok || unknown || tNum <= 0 || tLen+3 > len(block) {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if targetTrackNum != 0 && uint64(tNum) != targetTrackNum {
		return mkvDecodedBlockSpans{}, false, nil
	}
	blk, err := DecodeMKVBlock(block, isSimpleBlock)
	if err != nil {
		return mkvDecodedBlockSpans{}, false, err
	}
	spans := make([]mkvFrameSpan, len(blk.Frames))
	// Recompute exact frame offsets within block.
	if len(blk.Frames) > 0 {
		basePtr := uintptr(0)
		// Compute offsets cleanly without unsafe by walking block length from the end.
		_ = basePtr
		endOff := blockOff + int64(len(block))
		for i := len(blk.Frames) - 1; i >= 0; i-- {
			sz := len(blk.Frames[i])
			endOff -= int64(sz)
			spans[i] = mkvFrameSpan{off: endOff, size: sz}
		}
	}
	return mkvDecodedBlockSpans{
		trackNumber: blk.TrackNumber,
		relativeTS:  blk.RelativeTS,
		keyframe:    blk.Keyframe,
		lacing:      blk.Lacing,
		frames:      spans,
	}, true, nil
}

func decodeMKVBlockGroupSpans(buf []byte, groupOff int64, targetTrackNum uint64) (mkvDecodedBlockSpans, uint64, bool, error) {
	var (
		blockBuf []byte
		blockOff int64
		blockDur uint64
		hasRef   bool
	)
	pos := 0
	for pos < len(buf) {
		id, size, hdrLen, unknown, ok := readEBMLHeader(buf, pos)
		if !ok || unknown || size < 0 || int64(pos+hdrLen)+size > int64(len(buf)) {
			break
		}
		pStart := pos + hdrLen
		bp := buf[pStart : pStart+int(size)]
		switch id {
		case mkvIDBlock:
			blockBuf = bp
			blockOff = groupOff + int64(pStart)
		case mkvIDBlockDuration:
			if v, ok := ebmlUint(bp); ok {
				blockDur = v
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		pos = pStart + int(size)
	}
	if len(blockBuf) == 0 {
		return mkvDecodedBlockSpans{}, 0, false, nil
	}
	blk, matched, err := decodeMKVBlockSpans(blockBuf, blockOff, false, targetTrackNum)
	if err != nil || !matched {
		return mkvDecodedBlockSpans{}, 0, false, err
	}
	blk.keyframe = !hasRef
	return blk, blockDur, true, nil
}

func parseMKVBlockGroupSpansAt(r io.ReaderAt, groupOff, groupLen int64, targetTrackNum uint64) (mkvDecodedBlockSpans, uint64, bool, error) {
	var (
		blockOff int64
		blockLen int64
		hasBlock bool
		blockDur uint64
		hasRef   bool
	)
	end := groupOff + groupLen
	for off := groupOff; off < end; {
		id, size, hdrLen, unknown, ok, err := readEBMLHeaderAtErr(r, end, off)
		if err != nil {
			return mkvDecodedBlockSpans{}, 0, false, err
		}
		if !ok || unknown || size < 0 {
			break
		}
		pStart := off + int64(hdrLen)
		if pStart+size > end {
			return mkvDecodedBlockSpans{}, 0, false, io.ErrUnexpectedEOF
		}
		switch id {
		case mkvIDBlock:
			blockOff = pStart
			blockLen = size
			hasBlock = true
		case mkvIDBlockDuration:
			if size <= 8 {
				var dbuf [8]byte
				if _, err := readFullAt(r, dbuf[:size], pStart); err != nil {
					return mkvDecodedBlockSpans{}, 0, false, err
				}
				if v, ok := ebmlUint(dbuf[:size]); ok {
					blockDur = v
				}
			}
		case mkvIDReferenceBlock:
			hasRef = true
		}
		off = pStart + size
	}
	if !hasBlock || blockLen == 0 {
		return mkvDecodedBlockSpans{}, 0, false, nil
	}
	blk, matched, err := parseMKVBlockFrameSpansAt(r, blockOff, blockLen, false, targetTrackNum)
	if err != nil || !matched {
		return mkvDecodedBlockSpans{}, 0, false, err
	}
	blk.keyframe = !hasRef
	return blk, blockDur, true, nil
}

func parseMKVBlockFrameSpansAt(r io.ReaderAt, blockOff, blockLen int64, isSimpleBlock bool, targetTrackNum uint64) (mkvDecodedBlockSpans, bool, error) {
	var hdr [16]byte
	hdrWant := min(blockLen, int64(len(hdr)))
	if hdrWant < 4 {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if _, err := readFullAt(r, hdr[:hdrWant], blockOff); err != nil {
		return mkvDecodedBlockSpans{}, false, err
	}
	tNum, tLen, unknown, ok := readEBMLSize(hdr[:hdrWant], 0)
	if !ok || unknown || tNum <= 0 || int64(tLen)+3 > blockLen {
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_block_header"}
	}
	if targetTrackNum != 0 && uint64(tNum) != targetTrackNum {
		return mkvDecodedBlockSpans{}, false, nil
	}

	relTS := int16(binary.BigEndian.Uint16(hdr[tLen : tLen+2]))
	flags := hdr[tLen+2]
	lacing := MKVLacingMode((flags >> 1) & 0x03)
	keyframe := isSimpleBlock && (flags&0x80) != 0
	pos := int64(tLen + 3)

	out := mkvDecodedBlockSpans{
		trackNumber: uint64(tNum),
		relativeTS:  relTS,
		keyframe:    keyframe,
		lacing:      lacing,
	}

	switch lacing {
	case MKVLacingNone:
		frameLen := blockLen - pos
		if frameLen < 0 || frameLen > math.MaxInt {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_block_too_large"}
		}
		out.frames = []mkvFrameSpan{{off: blockOff + pos, size: int(frameLen)}}
		return out, true, nil

	case MKVLacingFixed:
		if blockLen > MaxMKVBlockBytes {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_block_too_large"}
		}
		if pos >= blockLen {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_fixed_lacing"}
		}
		var cnt [1]byte
		if _, err := readFullAt(r, cnt[:], blockOff+pos); err != nil {
			return mkvDecodedBlockSpans{}, false, err
		}
		numFrames := int(cnt[0]) + 1
		pos++
		rem := blockLen - pos
		if rem%int64(numFrames) != 0 {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_fixed_lacing"}
		}
		frameSize := rem / int64(numFrames)
		spans := make([]mkvFrameSpan, numFrames)
		cur := blockOff + pos
		for i := 0; i < numFrames; i++ {
			spans[i] = mkvFrameSpan{off: cur, size: int(frameSize)}
			cur += frameSize
		}
		out.frames = spans
		return out, true, nil

	case MKVLacingXiph:
		if blockLen > MaxMKVBlockBytes {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_block_too_large"}
		}
		if pos >= blockLen {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
		}
		br := bufio.NewReaderSize(io.NewSectionReader(r, blockOff+pos, blockLen-pos), 256)
		cntByte, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
			}
			return mkvDecodedBlockSpans{}, false, err
		}
		numFrames := int(cntByte) + 1
		lacingBytes := int64(1)
		sizes := make([]int64, numFrames)
		var totalPrefix int64
		for i := 0; i < numFrames-1; i++ {
			var sz int64
			for {
				b, err := br.ReadByte()
				if err != nil {
					if errors.Is(err, io.EOF) {
						return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_xiph_lacing"}
					}
					return mkvDecodedBlockSpans{}, false, err
				}
				lacingBytes++
				sz += int64(b)
				if b < 0xFF {
					break
				}
			}
			sizes[i] = sz
			totalPrefix += sz
		}
		rem := blockLen - pos - lacingBytes
		if totalPrefix > rem {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_xiph_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		spans := make([]mkvFrameSpan, numFrames)
		cur := blockOff + pos + lacingBytes
		for i, sz := range sizes {
			spans[i] = mkvFrameSpan{off: cur, size: int(sz)}
			cur += sz
		}
		out.frames = spans
		return out, true, nil

	case MKVLacingEBML:
		if blockLen > MaxMKVBlockBytes {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_block_too_large"}
		}
		if pos >= blockLen {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_ebml_lacing"}
		}
		br := bufio.NewReaderSize(io.NewSectionReader(r, blockOff+pos, blockLen-pos), 256)
		cntByte, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_truncated_ebml_lacing"}
			}
			return mkvDecodedBlockSpans{}, false, err
		}
		numFrames := int(cntByte) + 1
		lacingBytes := int64(1)
		sizes := make([]int64, numFrames)

		firstSz, nBytes, unk, ok, err := readEBMLSizeFromBufio(br)
		if err != nil {
			return mkvDecodedBlockSpans{}, false, err
		}
		if !ok || unk || firstSz < 0 {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		lacingBytes += int64(nBytes)
		sizes[0] = firstSz
		prevSz := firstSz
		totalPrefix := firstSz

		for i := 1; i < numFrames-1; i++ {
			delta, dBytes, ok, err := readEBMLSignedVINTFromBufio(br)
			if err != nil {
				return mkvDecodedBlockSpans{}, false, err
			}
			if !ok {
				return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
			}
			lacingBytes += int64(dBytes)
			curSz := prevSz + delta
			if curSz < 0 {
				return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_negative_ebml_lacing_size"}
			}
			sizes[i] = curSz
			prevSz = curSz
			totalPrefix += curSz
		}
		rem := blockLen - pos - lacingBytes
		if totalPrefix > rem {
			return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_invalid_ebml_lacing"}
		}
		sizes[numFrames-1] = rem - totalPrefix
		spans := make([]mkvFrameSpan, numFrames)
		cur := blockOff + pos + lacingBytes
		for i, sz := range sizes {
			spans[i] = mkvFrameSpan{off: cur, size: int(sz)}
			cur += sz
		}
		out.frames = spans
		return out, true, nil

	default:
		return mkvDecodedBlockSpans{}, false, ErrFallback{Reason: "mkv_unknown_lacing"}
	}
}

func readEBMLSizeFromBufio(br *bufio.Reader) (size int64, length int, unknown bool, ok bool, err error) {
	first, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, false, false, nil
		}
		return 0, 0, false, false, err
	}
	if first == 0 {
		return 0, 0, false, false, nil
	}
	mask := byte(0x80)
	length = 1
	for length <= 8 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 {
		return 0, 0, false, false, nil
	}
	val := uint64(first & (mask - 1))
	allOnes := uint64(mask - 1)
	for i := 1; i < length; i++ {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, 0, false, false, nil
			}
			return 0, 0, false, false, err
		}
		val = (val << 8) | uint64(b)
		allOnes = (allOnes << 8) | 0xFF
	}
	if val == allOnes {
		return -1, length, true, true, nil
	}
	if val > math.MaxInt64 {
		return 0, 0, false, false, nil
	}
	return int64(val), length, false, true, nil
}

func readEBMLSignedVINTFromBufio(br *bufio.Reader) (val int64, length int, ok bool, err error) {
	first, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	if first == 0 {
		return 0, 0, false, nil
	}
	mask := byte(0x80)
	length = 1
	for length <= 8 && (first&mask) == 0 {
		mask >>= 1
		length++
	}
	if length > 8 {
		return 0, 0, false, nil
	}
	raw := uint64(first & (mask - 1))
	for i := 1; i < length; i++ {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, 0, false, nil
			}
			return 0, 0, false, err
		}
		raw = (raw << 8) | uint64(b)
	}
	bias := (uint64(1) << (7*uint(length) - 1)) - 1
	return int64(raw) - int64(bias), length, true, nil
}

func collectMKVBlockFrameRefs(
	r io.ReaderAt,
	timestampScale uint64,
	video *mkvTrackInfo,
	audio *mkvTrackInfo,
	blk mkvDecodedBlockSpans,
	clusterTS int64,
	blockDur uint64,
	clusterOffset int64,
	startClusterOffset int64,
	endClusterOffset int64,
	seg SegmentSpec,
	isLastSeg bool,
	videoState *mkvVideoSliceState,
	videoOut *[]mkvVideoFrameRef,
	audioOut *[]mkvAudioFrameRef,
) error {
	blockTS := clusterTS + int64(blk.relativeTS)

	if video != nil && blk.trackNumber == video.trackNumber {
		if *videoState == mkvVideoDone || clusterOffset < startClusterOffset {
			return nil
		}
		vTS := int64(video.cfg.Timescale)
		frameDurNs := int64(video.defaultDurNs)
		if blockDur > 0 && len(blk.frames) > 0 {
			frameDurNs = int64(blockDur*timestampScale) / int64(len(blk.frames))
		}
		baseNs := blockTS * int64(timestampScale)
		for i, sp := range blk.frames {
			isKey := blk.keyframe && i == 0
			if *videoState == mkvVideoBeforeStart {
				if !isKey {
					continue
				}
				*videoState = mkvVideoCollecting
			} else if !isLastSeg && clusterOffset >= endClusterOffset && isKey {
				*videoState = mkvVideoDone
				return nil
			}
			ptsNs := baseNs + int64(i)*frameDurNs
			ptsMS := nsToMS(ptsNs)
			*videoOut = append(*videoOut, mkvVideoFrameRef{
				off:   sp.off,
				size:  sp.size,
				ptsMS: ptsMS,
				ptsTS: RescaleInt64(ptsNs, vTS, 1_000_000_000),
				isKey: isKey,
			})
		}
		return nil
	}

	if audio != nil && blk.trackNumber == audio.trackNumber {
		baseNs := blockTS * int64(timestampScale)
		defaultFrameDurNs := inferMKVAudioFrameDurationNs(audio, blockDur, timestampScale, len(blk.frames))
		curNs := baseNs
		for _, sp := range blk.frames {
			fDurNs := defaultFrameDurNs
			if audio.cfg.Codec == CodecOpus && blockDur == 0 && sp.size > 0 {
				var opusHdr [2]byte
				want := min(sp.size, len(opusHdr))
				if _, err := readFullAt(r, opusHdr[:want], sp.off); err != nil {
					return err
				}
				if opusNs := opusPacketDurationNs(opusHdr[:want]); opusNs > 0 {
					fDurNs = opusNs
				}
			}
			ptsMS := nsToMS(curNs)
			if ptsMS >= seg.StartMS && (isLastSeg || ptsMS < seg.EndMS) {
				*audioOut = append(*audioOut, mkvAudioFrameRef{
					off:   sp.off,
					size:  sp.size,
					ptsNs: curNs,
					ptsMS: ptsMS,
					durNs: fDurNs,
				})
			}
			curNs += fDurNs
		}
	}
	return nil
}

func computeMKVVideoRefTimings(
	video *mkvTrackInfo,
	frames []mkvVideoFrameRef,
	seg SegmentSpec,
	isLastSeg bool,
	globalReorderShift int64,
) (baseDTS uint64, dur []uint32, cts []int32, err error) {
	n := len(frames)
	vTS := int64(video.cfg.Timescale)
	defaultDurTS := uint32(0)
	if video.defaultDurNs > 0 {
		defaultDurTS = uint32(RescaleInt64(int64(video.defaultDurNs), vTS, 1_000_000_000))
	}

	type gopRange struct{ start, end int }
	var gops []gopRange
	gStart := 0
	for i := 1; i < n; i++ {
		if frames[i].isKey {
			gops = append(gops, gopRange{gStart, i})
			gStart = i
		}
	}
	gops = append(gops, gopRange{gStart, n})

	pts := make([]int64, n)
	for i, f := range frames {
		pts[i] = max(int64(0), f.ptsTS)
	}

	rawDTS := make([]int64, n)
	var segReorderShift int64
	for _, g := range gops {
		maxReorder, gopShift := computeMKVGOPReorder(pts[g.start:g.end], rawDTS[g.start:g.end])
		if maxReorder > MaxMKVReorderDepth {
			return 0, nil, nil, ErrFallback{Reason: "mkv_bframe_reorder"}
		}
		if gopShift > segReorderShift {
			segReorderShift = gopShift
		}
	}

	effectiveShift := max(globalReorderShift, segReorderShift)
	dts := make([]int64, n)
	cts = make([]int32, n)
	for i := 0; i < n; i++ {
		d := rawDTS[i] - effectiveShift
		if i == 0 {
			if d < 0 {
				d = 0
			}
		} else if d <= dts[i-1] {
			if dts[i-1]+1 <= pts[i] {
				d = dts[i-1] + 1
			} else {
				d = pts[i]
			}
		}
		if d > pts[i] {
			d = pts[i]
		}
		dts[i] = d
		cts[i] = int32(pts[i] - d)
	}

	dur = make([]uint32, n)
	segEndTS := RescaleInt64(seg.EndMS, vTS, MillisecondsPerSecond)
	for i := 0; i < n; i++ {
		if i+1 < n && dts[i+1] > dts[i] {
			dur[i] = uint32(dts[i+1] - dts[i])
		} else if i == n-1 {
			if effectiveShift > 0 {
				if !isLastSeg && segEndTS-effectiveShift > dts[i] && (defaultDurTS == 0 || segEndTS-effectiveShift-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else if !isLastSeg && segEndTS-effectiveShift > dts[i] {
					dur[i] = uint32(segEndTS - effectiveShift - dts[i])
				} else {
					dur[i] = 1
				}
			} else {
				if !isLastSeg && segEndTS > dts[i] && (defaultDurTS == 0 || segEndTS-dts[i] <= int64(defaultDurTS)*2) {
					dur[i] = uint32(segEndTS - dts[i])
				} else if defaultDurTS > 0 {
					dur[i] = defaultDurTS
				} else if i > 0 && dur[i-1] > 0 {
					dur[i] = dur[i-1]
				} else {
					dur[i] = 1
				}
			}
		} else if defaultDurTS > 0 {
			dur[i] = defaultDurTS
		} else if i > 0 && dur[i-1] > 0 {
			dur[i] = dur[i-1]
		} else {
			dur[i] = 1
		}
	}

	base := dts[0]
	if base < 0 {
		base = 0
	}
	return uint64(base), dur, cts, nil
}

func computeMKVAudioRefTimings(audio *mkvTrackInfo, frames []mkvAudioFrameRef) (baseDTS uint64, dur []uint32) {
	n := len(frames)
	aTS := int64(audio.cfg.Timescale)
	timestamps := make([]int64, n)
	for i, f := range frames {
		timestamps[i] = RescaleInt64(f.ptsNs, aTS, 1_000_000_000)
		if timestamps[i] < 0 {
			timestamps[i] = 0
		}
	}
	dur = make([]uint32, n)
	for i, f := range frames {
		var d uint32
		if i+1 < n && timestamps[i+1] > timestamps[i] {
			d = uint32(timestamps[i+1] - timestamps[i])
		} else if f.durNs > 0 {
			d = uint32(RescaleInt64(f.durNs, aTS, 1_000_000_000))
		}
		if d == 0 {
			if i > 0 && dur[i-1] > 0 {
				d = dur[i-1]
			} else {
				d = 1024
			}
		}
		dur[i] = d
	}
	return uint64(timestamps[0]), dur
}

// --- Bounded GBRA raw-audio streaming ---

func buildRawAudioHeaderBytes(cfg TrackConfig, containerCodecID string, baseDTS uint64, packetCount int) ([]byte, error) {
	cid := RawAudioCodecIDFromCodec(cfg.Codec, containerCodecID)
	if cid == RawAudioCodecUnknown {
		return nil, ErrFallback{Reason: "raw_audio_codec_unsupported"}
	}
	if len(cfg.CodecConfig) > maxRawAudioCodecCfg {
		return nil, ErrFallback{Reason: "raw_audio_codec_config_too_large"}
	}
	if packetCount > maxRawAudioSamples {
		return nil, ErrFallback{Reason: "raw_audio_too_many_samples"}
	}
	sampleRate := cfg.Timescale
	if sampleRate == 0 {
		sampleRate = 48000
	}
	timescale := cfg.Timescale
	if timescale == 0 {
		timescale = sampleRate
	}
	channels := cfg.Channels
	if channels == 0 {
		channels = 2
	}
	hdr := make([]byte, rawAudioHeaderSize+len(cfg.CodecConfig))
	copy(hdr[0:4], RawAudioMagic[:])
	hdr[4] = RawAudioFormatVersion
	hdr[5] = byte(cid)
	binary.BigEndian.PutUint16(hdr[6:8], channels)
	binary.BigEndian.PutUint32(hdr[8:12], sampleRate)
	binary.BigEndian.PutUint32(hdr[12:16], timescale)
	binary.BigEndian.PutUint64(hdr[16:24], baseDTS)
	binary.BigEndian.PutUint32(hdr[24:28], uint32(packetCount))
	binary.BigEndian.PutUint32(hdr[28:32], uint32(len(cfg.CodecConfig)))
	copy(hdr[rawAudioHeaderSize:], cfg.CodecConfig)
	return hdr, nil
}

func streamMP4RawAudioSegment(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	cfg TrackConfig,
	containerCodecID string,
	policy CoalescePolicy,
	emit func(chunk []byte, totalBytes int64) error,
) (int64, error) {
	n := end - start
	if n <= 0 {
		return 0, ErrFallback{Reason: "segment_empty"}
	}
	rawBaseDTS := tbl.dtsAt(start) + tbl.dtsShift
	segEndRawDTS := rawBaseDTS
	if rawBaseDTS < 0 {
		for i := start; i < end; i++ {
			segEndRawDTS += int64(tbl.durationAt(i))
		}
	}
	timing := newMP4TimingIter(tbl, start, end, true, segEndRawDTS)
	hdr, err := buildRawAudioHeaderBytes(cfg, containerCodecID, timing.baseDTS, n)
	if err != nil {
		return 0, err
	}

	cursor := mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	totalBytes := int64(len(hdr))
	for i := start; i < end; i++ {
		_, sz, oErr := cursor.nextOffset(i)
		if oErr != nil {
			return 0, oErr
		}
		if sz > maxRawAudioPacketBytes {
			return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
		}
		totalBytes += 8 + int64(sz)
	}
	if emit == nil {
		return totalBytes, nil
	}
	if err := emit(hdr, totalBytes); err != nil {
		return 0, err
	}

	p := policy.normalized()
	cursor = mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	for pos := start; pos < end; {
		batchStart := pos
		var (
			reqs       []sampleReadReq
			batchBytes int64
		)
		for pos < end && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := int(tbl.sampleSize(pos))
			if pos > batchStart && batchBytes+8+int64(sz) > maxRawAudioStreamChunkBytes {
				break
			}
			off, _, oErr := cursor.nextOffset(pos)
			if oErr != nil {
				return 0, oErr
			}
			reqs = append(reqs, sampleReadReq{
				trackRole: 0,
				samplePos: pos - batchStart,
				offset:    off,
				size:      sz,
			})
			batchBytes += 8 + int64(sz)
			pos++
		}

		rawBufs := make([][]byte, len(reqs))
		if err := executeCoalescedReadsWithPolicy(r, reqs, rawBufs, nil, p); err != nil {
			return 0, err
		}
		chunk := make([]byte, 0, batchBytes)
		for k, raw := range rawBufs {
			rawBufs[k] = nil
			norm, nErr := NormalizeSample(tbl.cfg, raw)
			if nErr != nil {
				return 0, nErr
			}
			if len(norm) > maxRawAudioPacketBytes {
				return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
			}
			dur, _, _ := timing.next()
			chunk = binary.BigEndian.AppendUint32(chunk, dur)
			chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(norm)))
			chunk = append(chunk, norm...)
		}
		if err := emit(chunk, totalBytes); err != nil {
			return 0, err
		}
	}
	return totalBytes, nil
}

func streamMKVRawAudioSegment(
	m *mkvMultiAudioIndex,
	durationMS int64,
	r io.ReaderAt,
	seg SegmentSpec,
	audio *mkvTrackInfo,
	cfg TrackConfig,
	containerCodecID string,
	policy CoalescePolicy,
	emit func(chunk []byte, totalBytes int64) error,
) (int64, error) {
	_, _, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, nil, audio)
	if err != nil {
		return 0, err
	}
	if len(audioRefs) == 0 {
		return 0, ErrFallback{Reason: "segment_empty"}
	}
	baseDTS, dur := computeMKVAudioRefTimings(audio, audioRefs)
	hdr, err := buildRawAudioHeaderBytes(cfg, containerCodecID, baseDTS, len(audioRefs))
	if err != nil {
		return 0, err
	}
	totalBytes := int64(len(hdr))
	for _, ref := range audioRefs {
		if ref.size > maxRawAudioPacketBytes {
			return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
		}
		totalBytes += 8 + int64(ref.size)
	}
	if emit == nil {
		return totalBytes, nil
	}
	if err := emit(hdr, totalBytes); err != nil {
		return 0, err
	}

	p := policy.normalized()
	for pos := 0; pos < len(audioRefs); {
		batchStart := pos
		var (
			reqs       []sampleReadReq
			batchBytes int64
		)
		for pos < len(audioRefs) && (pos-batchStart) < maxStreamReadBatchSamples {
			ref := audioRefs[pos]
			if pos > batchStart && batchBytes+8+int64(ref.size) > maxRawAudioStreamChunkBytes {
				break
			}
			reqs = append(reqs, sampleReadReq{
				trackRole: 0,
				samplePos: pos - batchStart,
				offset:    ref.off,
				size:      ref.size,
			})
			batchBytes += 8 + int64(ref.size)
			pos++
		}

		rawBufs := make([][]byte, len(reqs))
		if err := executeCoalescedReadsWithPolicy(r, reqs, rawBufs, nil, p); err != nil {
			return 0, err
		}
		chunk := make([]byte, 0, batchBytes)
		for k, raw := range rawBufs {
			rawBufs[k] = nil
			norm, nErr := NormalizeSample(audio.cfg, raw)
			if nErr != nil {
				return 0, nErr
			}
			if len(norm) > maxRawAudioPacketBytes {
				return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
			}
			chunk = binary.BigEndian.AppendUint32(chunk, dur[batchStart+k])
			chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(norm)))
			chunk = append(chunk, norm...)
		}
		if err := emit(chunk, totalBytes); err != nil {
			return 0, err
		}
	}
	return totalBytes, nil
}
