package cmaf

import (
	"encoding/binary"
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
	return e.pushSample(sampleIdx, len(s.Data), s, e.emit != nil)
}

func (e *singleTrackFragmentEmitter) pushMeta(sampleIdx int, sampleBytes int, dur uint32, cts int32, isSync bool) error {
	return e.pushSample(sampleIdx, sampleBytes, Sample{
		Duration:  dur,
		CTSOffset: cts,
		IsSync:    isSync,
	}, false)
}

func (e *singleTrackFragmentEmitter) pushSample(sampleIdx int, sampleBytes int, s Sample, storePayload bool) error {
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

	for {
		prefixBytes := int64(0)
		if e.fragIdx == 0 {
			prefixBytes = stypBoxSize
		}
		nextState := e.state.withSample(s, e.isVideo)
		nextState.payloadBytes += int64(sampleBytes - len(s.Data))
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
		if storePayload {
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

// emitStreamedTrackSamples reads raw sample spans in coalesced batches bounded by
// budget/policy, normalizes each sample, and emits atomic CMAF fragments.
func emitStreamedTrackSamples(
	r io.ReaderAt,
	cfg TrackConfig,
	baseDTS uint64,
	count int,
	getSize func(i int) int,
	getOffset func(i int) (int64, error),
	nextTiming func(i int) (dur uint32, cts int32, isSync bool),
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
			sz := getSize(pos)
			if pos > batchStart && batchBytes+int64(sz) > readBatchCap {
				break
			}
			off, oErr := getOffset(pos)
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
			norm, nErr := NormalizeSample(cfg, raw)
			if nErr != nil {
				return SegmentBuildResult{}, nErr
			}
			idx := batchStart + k
			dur, cts, isSync := nextTiming(idx)
			if err := emitter.push(idx, Sample{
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

// --- MP4 bounded streaming ---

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

	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	cursor := mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	return emitStreamedTrackSamples(
		r, tbl.cfg, timing.baseDTS, end-start,
		func(i int) int { return int(tbl.sampleSize(start + i)) },
		func(i int) (int64, error) {
			off, _, err := cursor.nextOffset(start + i)
			return off, err
		},
		func(_ int) (uint32, int32, bool) { return timing.next() },
		seq, policy, b, int64(plan.TotalBytes), emit,
	)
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

	segEndRawDTS := computeMP4SegEndRawDTS(tbl, start, end)
	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	dryEmitter, err := newSingleTrackFragmentEmitter(seq, tbl.cfg, timing.baseDTS, b, 0, nil)
	if err != nil {
		return SegmentBuildResult{}, 0, err
	}

	var cursor mp4ChunkCursor
	if fileSize > 0 {
		cursor = mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	}
	for i := range n {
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
		drySize := min(sz, int(b.MaxBoxBytes-mdatHeaderSize))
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

// --- MKV bounded metadata-first streaming ---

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
		baseDTS, dur, cts, err := computeMKVVideoRefTimings(video, videoRefs, seg, bounds.isLastSeg, m.videoReorderShift)
		if err != nil {
			return SegmentBuildResult{}, err
		}
		return planAndEmitMKVTrackRefs(r, video.cfg, baseDTS, len(videoRefs),
			func(i int) (int64, int, uint32, int32, bool) {
				return videoRefs[i].off, videoRefs[i].size, dur[i], cts[i], videoRefs[i].isKey
			},
			seq, policy, b, emit,
		)
	}

	if len(audioRefs) == 0 {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}
	baseDTS, dur := computeMKVAudioRefTimings(audio, audioRefs)
	return planAndEmitMKVTrackRefs(r, audio.cfg, baseDTS, len(audioRefs),
		func(i int) (int64, int, uint32, int32, bool) {
			return audioRefs[i].off, audioRefs[i].size, dur[i], 0, true
		},
		seq, policy, b, emit,
	)
}

func planAndEmitMKVTrackRefs(
	r io.ReaderAt,
	cfg TrackConfig,
	baseDTS uint64,
	count int,
	getRef func(i int) (off int64, size int, dur uint32, cts int32, isSync bool),
	seq uint32,
	policy CoalescePolicy,
	b FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	if stypBoxSize > b.MaxBoxBytes {
		_, firstSz, _, _, _ := getRef(0)
		return SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     1,
			SampleIndex: 0,
			SampleBytes: firstSz,
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}

	dryEmitter, err := newSingleTrackFragmentEmitter(seq, cfg, baseDTS, b, 0, nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	for i := range count {
		off, sz, dur, cts, isSync := getRef(i)
		if err := checkUpfrontSampleBoxCap(r, cfg, i, off, sz, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, err
		}
		drySize := min(sz, int(b.MaxBoxBytes-mdatHeaderSize))
		if err := dryEmitter.pushMeta(i, drySize, dur, cts, isSync); err != nil {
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

	return emitStreamedTrackSamples(
		r, cfg, baseDTS, count,
		func(i int) int {
			_, sz, _, _, _ := getRef(i)
			return sz
		},
		func(i int) (int64, error) {
			off, _, _, _, _ := getRef(i)
			return off, nil
		},
		func(i int) (uint32, int32, bool) {
			_, _, dur, cts, isSync := getRef(i)
			return dur, cts, isSync
		},
		seq, policy, b, int64(plan.TotalBytes), emit,
	)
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

func streamRawAudioSamples(
	r io.ReaderAt,
	hdrCfg TrackConfig,
	normCfg TrackConfig,
	containerCodecID string,
	baseDTS uint64,
	count int,
	getSize func(i int) int,
	getOffset func(i int) (int64, error),
	resetOffsets func(),
	nextDuration func(i int) uint32,
	policy CoalescePolicy,
	emit func(chunk []byte, totalBytes int64) error,
) (int64, error) {
	if count <= 0 {
		return 0, ErrFallback{Reason: "segment_empty"}
	}
	hdr, err := buildRawAudioHeaderBytes(hdrCfg, containerCodecID, baseDTS, count)
	if err != nil {
		return 0, err
	}
	totalBytes := int64(len(hdr))
	for i := range count {
		if _, err := getOffset(i); err != nil {
			return 0, err
		}
		sz := getSize(i)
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
	if resetOffsets != nil {
		resetOffsets()
	}

	p := policy.normalized()
	for pos := 0; pos < count; {
		batchStart := pos
		var (
			reqs       []sampleReadReq
			batchBytes int64
		)
		for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := getSize(pos)
			if pos > batchStart && batchBytes+8+int64(sz) > maxRawAudioStreamChunkBytes {
				break
			}
			off, oErr := getOffset(pos)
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
			norm, nErr := NormalizeSample(normCfg, raw)
			if nErr != nil {
				return 0, nErr
			}
			if len(norm) > maxRawAudioPacketBytes {
				return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
			}
			chunk = binary.BigEndian.AppendUint32(chunk, nextDuration(batchStart+k))
			chunk = binary.BigEndian.AppendUint32(chunk, uint32(len(norm)))
			chunk = append(chunk, norm...)
		}
		if err := emit(chunk, totalBytes); err != nil {
			return 0, err
		}
	}
	return totalBytes, nil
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
	timing := newMP4TimingIter(tbl, start, end, true, computeMP4SegEndRawDTS(tbl, start, end))
	cursor := mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	return streamRawAudioSamples(
		r, cfg, tbl.cfg, containerCodecID, timing.baseDTS, n,
		func(i int) int { return int(tbl.sampleSize(start + i)) },
		func(i int) (int64, error) {
			off, _, err := cursor.nextOffset(start + i)
			return off, err
		},
		func() { cursor = mp4ChunkCursor{tbl: tbl, fileSize: fileSize} },
		func(_ int) uint32 {
			dur, _, _ := timing.next()
			return dur
		},
		policy, emit,
	)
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
	return streamRawAudioSamples(
		r, cfg, audio.cfg, containerCodecID, baseDTS, len(audioRefs),
		func(i int) int { return audioRefs[i].size },
		func(i int) (int64, error) { return audioRefs[i].off, nil },
		nil,
		func(i int) uint32 { return dur[i] },
		policy, emit,
	)
}
