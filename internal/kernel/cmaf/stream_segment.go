package cmaf

import (
	"encoding/binary"
	"io"
	"math"
	"sort"
)

const (
	// maxStreamReadBatchBytes bounds how many raw sample payload bytes are read
	// ahead per coalesced batch during fallback/raw-audio streaming.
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

	// Per-fragment box header overhead bounds for fast admission estimation:
	// moof(8) + mfhd(16) + traf(8) + tfhd(20) + tfdt(20) + trun_hdr(20..24) + mdat(8).
	minSingleTrackFragOverhead int64 = stypBoxSize + moofHeaderAndMFHDSize + 48 + 20 + mdatHeaderSize
	maxSingleTrackFragOverhead int64 = moofHeaderAndMFHDSize + 48 + 24 + mdatHeaderSize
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

func (idx *MultiAudioIndex) resolveMP4AudioRange(audioPos int, seg SegmentSpec, requireMuxable bool) (audio *mp4TrackTable, aStart, aEnd int, winDurMS int64, ok bool) {
	if idx == nil || idx.Container != "mp4" || idx.mp4 == nil || audioPos < 0 || audioPos >= len(idx.mp4.audios) || idx.mp4.audios[audioPos] == nil {
		return nil, 0, 0, 0, false
	}
	if audioPos >= len(idx.AudioTracks) || (requireMuxable && !idx.AudioTracks[audioPos].CMAFMuxable) {
		return nil, 0, 0, 0, false
	}
	audio = idx.mp4.audios[audioPos]
	_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(idx.mp4.video, seg, idx.DurationMS)
	aStart, aEnd = selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
	return audio, aStart, aEnd, winEndMS - winStartMS, true
}

// EstimateAudioSegmentBytes returns an estimated total CMAF segment byte length
// for audioPos in seg using DefaultFragmentBudget() with zero origin I/O.
func (idx *MultiAudioIndex) EstimateAudioSegmentBytes(audioPos int, seg SegmentSpec) (int64, bool) {
	return idx.EstimateAudioSegmentBytesWithBudget(audioPos, seg, DefaultFragmentBudget())
}

// EstimateAudioSegmentBytesWithBudget estimates the total CMAF byte length of
// audioPos in seg under budget without reading sample payloads.
func (idx *MultiAudioIndex) EstimateAudioSegmentBytesWithBudget(audioPos int, seg SegmentSpec, budget FragmentBudget) (int64, bool) {
	audio, aStart, aEnd, _, ok := idx.resolveMP4AudioRange(audioPos, seg, true)
	if !ok || aEnd <= aStart {
		return 0, false
	}
	est, err := estimateMP4TrackSegmentBytes(audio, aStart, aEnd, true, budget)
	if err != nil {
		return 0, false
	}
	return est, true
}

// CheckVideoSegmentAdmission decides whether the video track in seg fits within
// limit using O(1)/bounded payload-size bounds, avoiding a full STTS/CTTS/STSS
// walk except in the narrow ~1-2 KiB band straddling limit.
func (idx *MultiAudioIndex) CheckVideoSegmentAdmission(seg SegmentSpec, limit int64) (useCached, knownExceeds bool, estBytes int64, ok bool) {
	if idx == nil || idx.Container != "mp4" || idx.mp4 == nil || idx.mp4.video == nil || limit <= 0 {
		return false, false, 0, false
	}
	vStart, vEnd := selectMP4VideoRange(idx.mp4.video, seg)
	return checkMP4TrackAdmission(idx.mp4.video, vStart, vEnd, false, seg.DurationMS(), DefaultFragmentBudget(), limit)
}

// CheckAudioSegmentAdmission decides whether audioPos in seg fits within limit
// using O(1)/bounded payload-size bounds, avoiding a full STTS/CTTS/STSS walk
// except in the narrow band straddling limit.
func (idx *MultiAudioIndex) CheckAudioSegmentAdmission(audioPos int, seg SegmentSpec, limit int64) (useCached, knownExceeds bool, estBytes int64, ok bool) {
	if limit <= 0 {
		return false, false, 0, false
	}
	audio, aStart, aEnd, winDurMS, ok := idx.resolveMP4AudioRange(audioPos, seg, true)
	if !ok {
		return false, false, 0, false
	}
	return checkMP4TrackAdmission(audio, aStart, aEnd, true, winDurMS, DefaultFragmentBudget(), limit)
}

func checkMP4TrackAdmission(tbl *mp4TrackTable, start, end int, isAudio bool, segDurMS int64, budget FragmentBudget, limit int64) (useCached, knownExceeds bool, estBytes int64, ok bool) {
	n := end - start
	if n <= 0 {
		return false, false, 0, false
	}
	b, err := budget.normalized()
	if err != nil {
		return false, false, 0, false
	}
	payload := tbl.sampleSizeSum(start, end)
	minBytes := minSingleTrackFragOverhead + payload + int64(n)*8
	if minBytes > limit {
		return false, true, minBytes, true
	}

	estFrags := max(int64(1), (payload+b.TargetBytes-1)/b.TargetBytes)
	if b.TargetDurationMS > 0 {
		durMS := segDurMS
		if durMS <= 0 && tbl.cfg.Timescale > 0 {
			durTicks := tbl.dtsAt(end) - tbl.dtsAt(start)
			if durTicks > 0 {
				durMS = RescaleInt64(durTicks, MillisecondsPerSecond, int64(tbl.cfg.Timescale))
			}
		}
		if durMS > 0 {
			durFrags := (durMS + b.TargetDurationMS - 1) / b.TargetDurationMS
			if durFrags > estFrags {
				estFrags = durFrags
			}
		}
	}
	maxFrags := min(estFrags+1, int64(n))
	maxBytes := stypBoxSize + payload + int64(n)*16 + maxFrags*maxSingleTrackFragOverhead
	if maxBytes <= limit {
		return true, false, maxBytes, true
	}

	// Narrow borderline band: compute exact size.
	est, err := estimateMP4TrackSegmentBytes(tbl, start, end, isAudio, b)
	if err != nil {
		return false, false, 0, false
	}
	return est <= limit, est > limit, est, true
}

// EstimateRawAudioSegmentBytes returns the exact GBRA v1 byte length for
// audioPos in seg from in-memory MP4 metadata with zero origin I/O.
func (idx *MultiAudioIndex) EstimateRawAudioSegmentBytes(audioPos int, seg SegmentSpec) (int64, bool) {
	audio, aStart, aEnd, _, ok := idx.resolveMP4AudioRange(audioPos, seg, false)
	if !ok || aEnd <= aStart {
		return 0, false
	}
	n := int64(aEnd - aStart)
	total := int64(rawAudioHeaderSize) + int64(len(idx.AudioTracks[audioPos].Config.CodecConfig)) + n*8 + audio.sampleSizeSum(aStart, aEnd)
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
		return streamMP4TrackSegment(r, m.video, m.fileSize, vStart, vEnd, false, 1, seq, policy, budget, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || m.video == nil || len(m.cues) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVTrackSegment(m, idx.DurationMS, r, seg, m.video, nil, 1, seq, policy, budget, emit)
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
	return idx.StreamAudioTrackMediaSegmentWithBudget(r, audioPos, 1, seq, seg, policy, budget, emit)
}

// StreamAudioTrackMediaSegmentWithBudget demuxes, normalizes, and emits bounded
// atomic single-track CMAF audio fragments stamped with trackID (e.g. track_ID=1
// for standalone audio renditions, track_ID=2 for muxed Demux-at-Edge windows).
func (idx *MultiAudioIndex) StreamAudioTrackMediaSegmentWithBudget(
	r io.ReaderAt,
	audioPos int,
	trackID uint32,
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
	if trackID == 0 {
		trackID = 1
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
		return streamMP4TrackSegment(r, audio, m.fileSize, aStart, aEnd, true, trackID, seq, policy, budget, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVTrackSegment(m, idx.DurationMS, r, seg, nil, m.audios[audioPos], trackID, seq, policy, budget, emit)
	default:
		return SegmentBuildResult{}, ErrFallback{Reason: "unknown_container"}
	}
}

// StreamMuxedMediaSegmentWithBudget demuxes, normalizes, and emits bounded
// time-interleaved dual-track CMAF fragments (video track_ID=1, audio track_ID=2)
// progressively via emit without holding the entire segment's sample payloads in
// memory. When the selected audio track has no samples in seg (for example when
// audio ends before video), video-only fragments (track_ID=1) are emitted cleanly.
func (idx *MultiAudioIndex) StreamMuxedMediaSegmentWithBudget(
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
	if idx.VideoTrack == nil {
		return SegmentBuildResult{}, ErrFallback{Reason: "video_track_not_found"}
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
		if m == nil || m.video == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
			return SegmentBuildResult{}, ErrFallback{Reason: "mp4_not_indexed"}
		}
		vStart, vEnd, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
		if vEnd <= vStart {
			return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
		}
		audio := m.audios[audioPos]
		aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
		if aEnd <= aStart {
			return streamMP4TrackSegment(r, m.video, m.fileSize, vStart, vEnd, false, 1, seq, policy, budget, emit)
		}
		return streamMP4MuxedSegment(r, m.video, audio, m.fileSize, vStart, vEnd, aStart, aEnd, seq, policy, budget, emit)
	case "mkv":
		m := idx.mkv
		if m == nil || m.video == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return streamMKVMuxedSegment(m, idx.DurationMS, r, seg, m.video, m.audios[audioPos], seq, policy, budget, emit)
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

type plannedSample struct {
	off    int64
	size   int32
	dur    uint32
	cts    int32
	isSync bool
	data   []byte // non-nil when sliced from a retained <=8 MiB MKV cluster span
}

type plannedSingleTrackFragment struct {
	includeStyp bool
	seq         uint32
	state       trackFragState
	meta        FragmentMeta
}

type sampleDstReq struct {
	srcOff int64
	dstOff int
	size   int
}

// singleTrackFragmentEmitter packs normalized samples for a single CMAF track
// into consecutive bounded moof+mdat fragments on sample boundaries, retaining
// only the current fragment's samples in memory.
type singleTrackFragmentEmitter struct {
	trackID           uint32
	seq               uint32
	codec             Codec
	timescale         uint32
	isVideo           bool
	budget            FragmentBudget
	estimatedSegBytes int64
	emit              func(frag []byte, meta FragmentMeta) error
	recordPlan        bool

	fragIdx         int
	sampleCursor    int
	curDTS          uint64
	state           trackFragState
	samples         []Sample
	metas           []FragmentMeta
	plan            []plannedSingleTrackFragment
	totalSegBytes   int64
	maxBoxBytesUsed int64
}

func newSingleTrackFragmentEmitter(
	trackID uint32,
	seq uint32,
	cfg TrackConfig,
	baseDTS uint64,
	budget FragmentBudget,
	estimatedSegBytes int64,
	recordPlan bool,
	emit func(frag []byte, meta FragmentMeta) error,
) (*singleTrackFragmentEmitter, error) {
	b, err := budget.normalized()
	if err != nil {
		return nil, err
	}
	if !cfg.Codec.Valid() {
		return nil, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	if trackID == 0 {
		trackID = 1
	}
	return &singleTrackFragmentEmitter{
		trackID:           trackID,
		seq:               seq,
		codec:             cfg.Codec,
		timescale:         cfg.Timescale,
		isVideo:           cfg.Codec.IsVideo(),
		budget:            b,
		estimatedSegBytes: estimatedSegBytes,
		emit:              emit,
		recordPlan:        recordPlan,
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
			TrackID:     e.trackID,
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
			TrackID:     e.trackID,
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
					TrackID:     e.trackID,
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
					TrackID:     e.trackID,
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
					TrackID:     e.trackID,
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
				TrackID:             e.trackID,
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
	if e.recordPlan {
		e.plan = append(e.plan, plannedSingleTrackFragment{
			includeStyp: includeStyp,
			seq:         fragSeq,
			state:       e.state,
			meta:        meta,
		})
	}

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
				TrackID:   e.trackID,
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
	for i := range e.plan {
		if e.plan[i].meta.SegmentEstimatedBytes == 0 {
			e.plan[i].meta.SegmentEstimatedBytes = e.totalSegBytes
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

func codecAlwaysNoopNormalize(c Codec) bool {
	switch c {
	case CodecOpus, CodecAC3, CodecEAC3, CodecFLAC, CodecTrueHD, CodecDTS, CodecPCM:
		return true
	default:
		return false
	}
}

func codecAlwaysRewritesNormalize(cfg TrackConfig) bool {
	return (cfg.Codec == CodecH264 || cfg.Codec == CodecHEVC) &&
		cfg.NALLengthSize >= 1 && cfg.NALLengthSize <= 3
}

// worstCaseNormalizedSampleBytes returns a conservative upper bound on the byte
// length of a raw sample after NormalizeSample. H.264/HEVC samples with 1/2/3-byte
// AVCC/HVCC length prefixes or 3-byte Annex-B start codes (00 00 01) can expand
// when rewritten to 4-byte AVCC/HVCC length prefixes.
func worstCaseNormalizedSampleBytes(cfg TrackConfig, rawSize int) int64 {
	sz := int64(rawSize)
	if sz <= 0 {
		return 0
	}
	if cfg.Codec != CodecH264 && cfg.Codec != CodecHEVC {
		return sz
	}
	switch cfg.NALLengthSize {
	case 1:
		// Min 2 bytes per NAL (1-byte length + >=1 payload byte) -> +3 bytes/NAL.
		return sz + (sz/2)*3
	case 2:
		// Min 3 bytes per NAL (2-byte length + >=1 payload byte) -> +2 bytes/NAL.
		return sz + (sz/3)*2
	default:
		// NALLengthSize == 3 or 3-byte Annex-B start code (min 4 bytes/NAL) -> +1 byte/NAL.
		return sz + sz/4
	}
}

func checkUpfrontSampleBoxCap(
	r io.ReaderAt,
	cfg TrackConfig,
	trackID uint32,
	sampleIdx int,
	off int64,
	rawSize int,
	inMemData []byte,
	maxBoxBytes int64,
) error {
	mdatRaw := mdatHeaderSize + int64(rawSize)
	if mdatRaw <= maxBoxBytes {
		if (r == nil && inMemData == nil) || mdatHeaderSize+worstCaseNormalizedSampleBytes(cfg, rawSize) <= maxBoxBytes {
			return nil
		}
	} else if (r == nil && inMemData == nil) || !codecCanShrinkOnNormalize(cfg.Codec) || int64(rawSize) > maxBoxBytes+maxNormalizeShrinkMargin {
		return ErrOversizedSample{
			TrackID:     trackID,
			SampleIndex: sampleIdx,
			SampleBytes: rawSize,
			BoxType:     "mdat",
			BoxBytes:    mdatRaw,
			MaxBoxBytes: maxBoxBytes,
		}
	}
	raw := inMemData
	if raw == nil {
		raw = make([]byte, rawSize)
		if _, err := readFullAt(r, raw, off); err != nil {
			return err
		}
	}
	norm, err := NormalizeSample(cfg, raw)
	if err != nil {
		return err
	}
	mdatNorm := mdatHeaderSize + int64(len(norm))
	if mdatNorm > maxBoxBytes {
		return ErrOversizedSample{
			TrackID:     trackID,
			SampleIndex: sampleIdx,
			SampleBytes: len(norm),
			BoxType:     "mdat",
			BoxBytes:    mdatNorm,
			MaxBoxBytes: maxBoxBytes,
		}
	}
	return nil
}

// fillSamplePayloadsInto writes sample payloads for reqs directly into dst,
// coalescing reads per policy:
//   - contiguous runs read straight into dst with zero intermediate buffer or copy
//   - gapped runs borrow from SpanReaderAt with zero allocation when available,
//     or reuse a single scratch buffer across batches.
func fillSamplePayloadsInto(
	r io.ReaderAt,
	sr SpanReaderAt,
	reqs []sampleDstReq,
	sorted bool,
	dst []byte,
	p CoalescePolicy,
	scratch *[]byte,
) error {
	if len(reqs) == 0 {
		return nil
	}
	if !sorted {
		sort.Slice(reqs, func(i, j int) bool {
			return reqs[i].srcOff < reqs[j].srcOff
		})
	}
	for i := 0; i < len(reqs); {
		batchStart := reqs[i].srcOff
		batchEnd := batchStart + int64(reqs[i].size)
		contiguous := true
		dstStart := reqs[i].dstOff
		expectedDst := dstStart + reqs[i].size
		j := i + 1
		for j < len(reqs) {
			nextStart := reqs[j].srcOff
			nextEnd := nextStart + int64(reqs[j].size)
			gap := nextStart - batchEnd
			newEnd := max(batchEnd, nextEnd)
			if gap <= p.MaxGapBytes && newEnd-batchStart <= p.MaxChunkBytes {
				if gap != 0 || reqs[j].dstOff != expectedDst {
					contiguous = false
				}
				expectedDst += reqs[j].size
				batchEnd = newEnd
				j++
			} else {
				break
			}
		}

		chunkLen := int(batchEnd - batchStart)
		if chunkLen == 0 {
			i = j
			continue
		}
		if contiguous {
			if _, err := readFullAt(r, dst[dstStart:dstStart+chunkLen], batchStart); err != nil {
				return err
			}
		} else if sr != nil {
			span, err := sr.ReadSpan(batchStart, int64(chunkLen))
			if err != nil {
				return err
			}
			if len(span) != chunkLen {
				return io.ErrUnexpectedEOF
			}
			for k := i; k < j; k++ {
				rel := int(reqs[k].srcOff - batchStart)
				copy(dst[reqs[k].dstOff:reqs[k].dstOff+reqs[k].size], span[rel:rel+reqs[k].size])
			}
		} else {
			if cap(*scratch) < chunkLen {
				*scratch = make([]byte, chunkLen)
			}
			buf := (*scratch)[:chunkLen]
			if _, err := readFullAt(r, buf, batchStart); err != nil {
				return err
			}
			for k := i; k < j; k++ {
				rel := int(reqs[k].srcOff - batchStart)
				copy(dst[reqs[k].dstOff:reqs[k].dstOff+reqs[k].size], buf[rel:rel+reqs[k].size])
			}
		}
		i = j
	}
	return nil
}

// fillPlannedSamplesInto copies in-memory (retained MKV span) sample payloads
// and queues/reads remaining samples via fillSamplePayloadsInto. When
// withGBRAHeader is true, an 8-byte (duration, size) header is written before
// each sample payload inside dst.
func fillPlannedSamplesInto(
	r io.ReaderAt,
	sr SpanReaderAt,
	samples []plannedSample,
	dst []byte,
	withGBRAHeader bool,
	copyInMem bool,
	p CoalescePolicy,
	reqs *[]sampleDstReq,
	scratch *[]byte,
) error {
	q := (*reqs)[:0]
	sorted := true
	var prevSrcOff int64
	off := 0
	for i := range samples {
		sz := int(samples[i].size)
		if withGBRAHeader {
			binary.BigEndian.PutUint32(dst[off:off+4], samples[i].dur)
			binary.BigEndian.PutUint32(dst[off+4:off+8], uint32(sz))
			off += 8
		}
		if samples[i].data != nil {
			if copyInMem {
				if sz > 0 {
					copy(dst[off:off+sz], samples[i].data)
				}
				samples[i].data = nil
			}
		} else if sz > 0 {
			srcOff := samples[i].off
			if len(q) > 0 && srcOff < prevSrcOff {
				sorted = false
			}
			prevSrcOff = srcOff
			q = append(q, sampleDstReq{srcOff: srcOff, dstOff: off, size: sz})
		}
		off += sz
	}
	*reqs = q
	return fillSamplePayloadsInto(r, sr, q, sorted, dst, p, scratch)
}

// writeSingleTrackFragmentHeader writes styp (optional) + moof + mdat header
// directly into dst[:0], which shares backing storage with the pre-sized
// fragment buffer whose mdat payload already occupies dst[payloadOff:].
func writeSingleTrackFragmentHeader(
	dst []byte,
	trackID uint32,
	cfg TrackConfig,
	pf plannedSingleTrackFragment,
	samples []plannedSample,
) {
	w := boxWriter{buf: dst[:0]}
	if pf.includeStyp {
		styp := w.beginBox("styp")
		w.fourCC("msdh")
		w.u32(0)
		w.fourCC("msdh")
		w.fourCC("msix")
		w.fourCC("cmfc")
		w.endBox(styp)
	}

	isVideo := cfg.Codec.IsVideo()
	moofStart := w.beginBox("moof")

	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(pf.seq)
	w.endBox(mfhd)

	traf := w.beginBox("traf")

	tfhd := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
	w.u32(trackID)
	if isVideo {
		w.u32(sampleFlagNonSync)
	} else {
		w.u32(sampleFlagSync)
	}
	w.endBox(tfhd)

	tfdt := w.beginFullBox("tfdt", 1, 0)
	w.u64(pf.state.baseDTS)
	w.endBox(tfdt)

	trunVersion, trunFlags, useFirstSampleFlags, usePerSampleFlags, hasCTO := pf.state.trunFlagsAndVersion(isVideo)
	trun := w.beginFullBox("trun", trunVersion, trunFlags)
	w.u32(uint32(len(samples)))
	w.i32(int32(pf.meta.MoofBytes) + int32(mdatHeaderSize))
	if useFirstSampleFlags {
		w.u32(sampleFlagSync)
	}
	for _, s := range samples {
		w.u32(s.dur)
		w.u32(uint32(s.size))
		if usePerSampleFlags {
			if s.isSync {
				w.u32(sampleFlagSync)
			} else {
				w.u32(sampleFlagNonSync)
			}
		}
		if hasCTO {
			if trunVersion == 0 {
				w.u32(uint32(s.cts))
			} else {
				w.i32(s.cts)
			}
		}
	}
	w.endBox(trun)
	w.endBox(traf)
	w.endBox(moofStart)

	w.u32(uint32(pf.meta.MdatBytes))
	w.fourCC("mdat")
}

// emitPlannedTrackFragments emits planned single-track CMAF fragments directly
// into pre-sized fragment buffers (zero intermediate coalesced-buf -> boxWriter
// copy on the standard no-op normalization path), seamlessly falling back to
// singleTrackFragmentEmitter if any sample changes length during normalization.
func emitPlannedTrackFragments(
	r io.ReaderAt,
	cfg TrackConfig,
	trackID uint32,
	seq uint32,
	policy CoalescePolicy,
	b FragmentBudget,
	planRes SegmentBuildResult,
	plan []plannedSingleTrackFragment,
	samples []plannedSample,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	if codecAlwaysRewritesNormalize(cfg) {
		return emitPlannedSamplesFallback(
			r, cfg, trackID, seq, policy, b, int64(planRes.TotalBytes), emit,
			samples, 0, plan[0].state.baseDTS, nil, stypBoxSize, 0, nil, 0, 0, 0, nil,
		)
	}

	p := policy.normalized()
	sr, _ := r.(SpanReaderAt)
	noopNorm := codecAlwaysNoopNormalize(cfg.Codec)
	var (
		reqs    []sampleDstReq
		scratch []byte
	)

	for pfIdx, pf := range plan {
		prefixBytes := 0
		if pf.includeStyp {
			prefixBytes = int(stypBoxSize)
		}
		payloadOff := prefixBytes + pf.meta.MoofBytes + int(mdatHeaderSize)
		fragBuf := make([]byte, pf.meta.TotalBytes)
		mdatPayload := fragBuf[payloadOff:]
		fragSamples := samples[pf.state.start : pf.state.start+pf.state.count]

		if err := fillPlannedSamplesInto(r, sr, fragSamples, mdatPayload, false, true, p, &reqs, &scratch); err != nil {
			return SegmentBuildResult{}, err
		}

		if !noopNorm {
			off := 0
			for k := range fragSamples {
				sz := int(fragSamples[k].size)
				raw := mdatPayload[off : off+sz]
				norm, nErr := NormalizeSample(cfg, raw)
				if nErr != nil {
					return SegmentBuildResult{}, nErr
				}
				if len(norm) == sz {
					if sz > 0 && &norm[0] != &raw[0] {
						copy(raw, norm)
					}
					off += sz
					continue
				}
				// Rare size-changing normalization: hand off from pfIdx onward
				// while reusing all bytes already read into mdatPayload.
				priorMaxBox := stypBoxSize
				var priorTotal int64
				priorMetas := make([]FragmentMeta, pfIdx)
				for i := range pfIdx {
					m := planRes.Fragments[i]
					priorMetas[i] = m
					priorTotal += int64(m.TotalBytes)
					priorMaxBox = max(priorMaxBox, int64(m.MoofBytes), int64(m.MdatBytes))
				}
				return emitPlannedSamplesFallback(
					r, cfg, trackID, seq, policy, b, int64(planRes.TotalBytes), emit,
					samples, pfIdx, pf.state.baseDTS, priorMetas, priorMaxBox, priorTotal,
					mdatPayload, pf.state.start, pf.state.count, k, norm,
				)
			}
		}

		writeSingleTrackFragmentHeader(fragBuf, trackID, cfg, pf, fragSamples)
		if err := emit(fragBuf, pf.meta); err != nil {
			return SegmentBuildResult{}, err
		}
	}
	return planRes, nil
}

func emitPlannedSamplesFallback(
	r io.ReaderAt,
	cfg TrackConfig,
	trackID uint32,
	seq uint32,
	policy CoalescePolicy,
	b FragmentBudget,
	estTotalBytes int64,
	emit func(frag []byte, meta FragmentMeta) error,
	samples []plannedSample,
	startFragIdx int,
	startBaseDTS uint64,
	priorMetas []FragmentMeta,
	priorMaxBox int64,
	priorTotal int64,
	preReadPayload []byte,
	preReadStart int,
	preReadCount int,
	changedLocalIdx int,
	changedNorm []byte,
) (SegmentBuildResult, error) {
	emitter, err := newSingleTrackFragmentEmitter(trackID, seq, cfg, startBaseDTS, b, estTotalBytes, false, emit)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if startFragIdx > 0 {
		emitter.fragIdx = startFragIdx
		emitter.sampleCursor = preReadStart
		emitter.curDTS = startBaseDTS
		emitter.state = trackFragState{trackIdx: 0, start: preReadStart, baseDTS: startBaseDTS}
		emitter.metas = priorMetas
		emitter.totalSegBytes = priorTotal
		emitter.maxBoxBytesUsed = priorMaxBox
	}

	pos := preReadStart
	if preReadPayload != nil && preReadCount > 0 {
		// Push samples already read into preReadPayload (covering one planned fragment).
		off := 0
		for localIdx := range preReadCount {
			s := samples[pos]
			sz := int(s.size)
			var norm []byte
			switch {
			case localIdx < changedLocalIdx:
				norm = preReadPayload[off : off+sz]
			case localIdx == changedLocalIdx:
				norm = changedNorm
			default:
				var nErr error
				norm, nErr = NormalizeSample(cfg, preReadPayload[off:off+sz])
				if nErr != nil {
					return SegmentBuildResult{}, nErr
				}
			}
			off += sz
			if err := emitter.push(pos, Sample{
				Data:      norm,
				Duration:  s.dur,
				CTSOffset: s.cts,
				IsSync:    s.isSync,
			}); err != nil {
				return SegmentBuildResult{}, err
			}
			pos++
		}
	}

	p := policy.normalized()
	sr, _ := r.(SpanReaderAt)
	readBatchCap := min(b.TargetBytes, maxStreamReadBatchBytes)
	if p.MaxChunkBytes > 0 && p.MaxChunkBytes < readBatchCap {
		readBatchCap = p.MaxChunkBytes
	}
	if readBatchCap < 256<<10 {
		readBatchCap = min(b.TargetBytes, 256<<10)
	}

	var (
		reqs    []sampleDstReq
		scratch []byte
		count   = len(samples)
	)
	for pos < count {
		batchStart := pos
		var batchBytes int64
		for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := int64(samples[pos].size)
			if pos > batchStart && batchBytes+sz > readBatchCap {
				break
			}
			batchBytes += sz
			pos++
		}
		batchSamples := samples[batchStart:pos]
		needBatchBuf := false
		for i := range batchSamples {
			if batchSamples[i].data == nil && batchSamples[i].size > 0 {
				needBatchBuf = true
				break
			}
		}
		var batchBuf []byte
		if needBatchBuf {
			// Allocate a fresh buffer per batch because emitter.samples retains
			// sub-slices until the current fragment flushes across batch boundaries.
			batchBuf = make([]byte, batchBytes)
			if err := fillPlannedSamplesInto(r, sr, batchSamples, batchBuf, false, false, p, &reqs, &scratch); err != nil {
				return SegmentBuildResult{}, err
			}
		}

		dst := 0
		for i := range batchSamples {
			s := batchSamples[i]
			sz := int(s.size)
			var raw []byte
			if s.data != nil {
				raw = s.data
				batchSamples[i].data = nil
			} else if sz > 0 {
				raw = batchBuf[dst : dst+sz]
			}
			dst += sz
			norm, nErr := NormalizeSample(cfg, raw)
			if nErr != nil {
				return SegmentBuildResult{}, nErr
			}
			if err := emitter.push(batchStart+i, Sample{
				Data:      norm,
				Duration:  s.dur,
				CTSOffset: s.cts,
				IsSync:    s.isSync,
			}); err != nil {
				return SegmentBuildResult{}, err
			}
		}
	}

	return emitter.finish()
}

// --- MP4 single-pass bounded streaming ---

func estimateMP4TrackSegmentBytes(tbl *mp4TrackTable, start, end int, isAudio bool, budget FragmentBudget) (int64, error) {
	b, err := budget.normalized()
	if err != nil {
		return 0, err
	}
	planRes, _, _, err := planMP4TrackMeta(nil, tbl, 0, start, end, isAudio, 1, 1, b, false)
	if err != nil {
		return 0, err
	}
	return int64(planRes.TotalBytes), nil
}

func streamMP4TrackSegment(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	isAudio bool,
	trackID uint32,
	seq uint32,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	b, err := budget.normalized()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	planRes, plan, samples, err := planMP4TrackMeta(r, tbl, fileSize, start, end, isAudio, trackID, seq, b, emit != nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return planRes, nil
	}
	return emitPlannedTrackFragments(r, tbl.cfg, trackID, seq, policy, b, planRes, plan, samples, emit)
}

func planMP4TrackMeta(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	isAudio bool,
	trackID uint32,
	seq uint32,
	b FragmentBudget,
	captureSamples bool,
) (SegmentBuildResult, []plannedSingleTrackFragment, []plannedSample, error) {
	n := end - start
	if n <= 0 {
		return SegmentBuildResult{}, nil, nil, ErrFallback{Reason: "segment_empty"}
	}
	if !tbl.cfg.Codec.Valid() {
		return SegmentBuildResult{}, nil, nil, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, nil, nil, ErrOversizedSample{
			TrackID:     trackID,
			SampleIndex: 0,
			SampleBytes: int(tbl.sampleSize(start)),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}

	segEndRawDTS := computeMP4SegEndRawDTS(tbl, start, end)
	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	dryEmitter, err := newSingleTrackFragmentEmitter(trackID, seq, tbl.cfg, timing.baseDTS, b, 0, captureSamples, nil)
	if err != nil {
		return SegmentBuildResult{}, nil, nil, err
	}

	var (
		cursor   mp4ChunkCursor
		samples  []plannedSample
		needOffs = fileSize > 0 || captureSamples || r != nil
	)
	if needOffs {
		cursor = mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	}
	if captureSamples {
		samples = make([]plannedSample, n)
	}
	for i := range n {
		sIdx := start + i
		var (
			off int64
			sz  int
		)
		if needOffs {
			off, sz, err = cursor.nextOffset(sIdx)
			if err != nil {
				return SegmentBuildResult{}, nil, nil, err
			}
		} else {
			sz = int(tbl.sampleSize(sIdx))
		}
		if err := checkUpfrontSampleBoxCap(r, tbl.cfg, trackID, i, off, sz, nil, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, nil, nil, err
		}
		dur, cts, isSync := timing.next()
		drySize := min(sz, int(b.MaxBoxBytes-mdatHeaderSize))
		if err := dryEmitter.pushMeta(i, drySize, dur, cts, isSync); err != nil {
			return SegmentBuildResult{}, nil, nil, err
		}
		if captureSamples {
			samples[i] = plannedSample{
				off:    off,
				size:   int32(sz),
				dur:    dur,
				cts:    cts,
				isSync: isSync,
			}
		}
	}
	res, err := dryEmitter.finish()
	if err != nil {
		return SegmentBuildResult{}, nil, nil, err
	}
	return res, dryEmitter.plan, samples, nil
}

// --- MKV single-read cluster + bounded streaming ---

func streamMKVTrackSegment(
	m *mkvMultiAudioIndex,
	durationMS int64,
	r io.ReaderAt,
	seg SegmentSpec,
	video, audio *mkvTrackInfo,
	trackID uint32,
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

	bounds, videoRefs, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, video, audio, emit != nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}

	var (
		baseDTS uint64
		samples []plannedSample
	)
	if video != nil {
		if len(videoRefs) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
		}
		var (
			dur []uint32
			cts []int32
		)
		baseDTS, dur, cts, err = computeMKVVideoRefTimings(video, videoRefs, seg, bounds.isLastSeg, m.videoReorderShift)
		if err != nil {
			return SegmentBuildResult{}, err
		}
		samples = make([]plannedSample, len(videoRefs))
		for i, ref := range videoRefs {
			samples[i] = plannedSample{
				off:    ref.off,
				size:   int32(ref.size),
				dur:    dur[i],
				cts:    cts[i],
				isSync: ref.isKey,
				data:   ref.data,
			}
			videoRefs[i].data = nil
		}
	} else {
		if len(audioRefs) == 0 {
			return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
		}
		var dur []uint32
		baseDTS, dur = computeMKVAudioRefTimings(audio, audioRefs)
		samples = make([]plannedSample, len(audioRefs))
		for i, ref := range audioRefs {
			samples[i] = plannedSample{
				off:    ref.off,
				size:   int32(ref.size),
				dur:    dur[i],
				cts:    0,
				isSync: true,
				data:   ref.data,
			}
			audioRefs[i].data = nil
		}
	}

	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     trackID,
			SampleIndex: 0,
			SampleBytes: int(samples[0].size),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}

	dryEmitter, err := newSingleTrackFragmentEmitter(trackID, seq, cfg, baseDTS, b, 0, emit != nil, nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	for i := range samples {
		s := &samples[i]
		sz := int(s.size)
		if err := checkUpfrontSampleBoxCap(r, cfg, trackID, i, s.off, sz, s.data, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, err
		}
		drySize := min(sz, int(b.MaxBoxBytes-mdatHeaderSize))
		if err := dryEmitter.pushMeta(i, drySize, s.dur, s.cts, s.isSync); err != nil {
			return SegmentBuildResult{}, err
		}
	}
	planRes, err := dryEmitter.finish()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return planRes, nil
	}
	return emitPlannedTrackFragments(r, cfg, trackID, seq, policy, b, planRes, dryEmitter.plan, samples, emit)
}

// --- Time-interleaved dual-track (muxed) bounded streaming ---

type plannedTrackInput struct {
	trackID uint32
	cfg     TrackConfig
	baseDTS uint64
	samples []plannedSample
}

func collectMP4PlannedTrack(
	r io.ReaderAt,
	tbl *mp4TrackTable,
	fileSize int64,
	start, end int,
	isAudio bool,
	trackID uint32,
	maxBoxBytes int64,
) (plannedTrackInput, error) {
	n := end - start
	if n <= 0 {
		return plannedTrackInput{}, ErrFallback{Reason: "segment_empty"}
	}
	if !tbl.cfg.Codec.Valid() {
		return plannedTrackInput{}, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	segEndRawDTS := computeMP4SegEndRawDTS(tbl, start, end)
	timing := newMP4TimingIter(tbl, start, end, isAudio, segEndRawDTS)
	cursor := mp4ChunkCursor{tbl: tbl, fileSize: fileSize}
	samples := make([]plannedSample, n)
	for i := range n {
		off, sz, err := cursor.nextOffset(start + i)
		if err != nil {
			return plannedTrackInput{}, err
		}
		if err := checkUpfrontSampleBoxCap(r, tbl.cfg, trackID, i, off, sz, nil, maxBoxBytes); err != nil {
			return plannedTrackInput{}, err
		}
		dur, cts, isSync := timing.next()
		samples[i] = plannedSample{
			off:    off,
			size:   int32(sz),
			dur:    dur,
			cts:    cts,
			isSync: isSync,
		}
	}
	return plannedTrackInput{
		trackID: trackID,
		cfg:     tbl.cfg,
		baseDTS: timing.baseDTS,
		samples: samples,
	}, nil
}

func streamMP4MuxedSegment(
	r io.ReaderAt,
	video, audio *mp4TrackTable,
	fileSize int64,
	vStart, vEnd, aStart, aEnd int,
	seq uint32,
	policy CoalescePolicy,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	b, err := budget.normalized()
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     1,
			SampleIndex: 0,
			SampleBytes: int(video.sampleSize(vStart)),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}
	vTrack, err := collectMP4PlannedTrack(r, video, fileSize, vStart, vEnd, false, 1, b.MaxBoxBytes)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	aTrack, err := collectMP4PlannedTrack(r, audio, fileSize, aStart, aEnd, true, 2, b.MaxBoxBytes)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	return streamPlannedMultiTrackFragments(r, []plannedTrackInput{vTrack, aTrack}, seq, policy, b, emit)
}

func streamMKVMuxedSegment(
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
	if m == nil || len(m.cues) == 0 || video == nil {
		return SegmentBuildResult{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	if !video.cfg.Codec.Valid() || (audio != nil && !audio.cfg.Codec.Valid()) {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_unsupported_codec"}
	}
	bounds, videoRefs, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, video, audio, emit != nil)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if len(videoRefs) == 0 {
		return SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}
	vBaseDTS, vDur, vCTS, err := computeMKVVideoRefTimings(video, videoRefs, seg, bounds.isLastSeg, m.videoReorderShift)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	vSamples := make([]plannedSample, len(videoRefs))
	for i, ref := range videoRefs {
		if err := checkUpfrontSampleBoxCap(r, video.cfg, 1, i, ref.off, int(ref.size), ref.data, b.MaxBoxBytes); err != nil {
			return SegmentBuildResult{}, err
		}
		vSamples[i] = plannedSample{
			off:    ref.off,
			size:   int32(ref.size),
			dur:    vDur[i],
			cts:    vCTS[i],
			isSync: ref.isKey,
			data:   ref.data,
		}
		videoRefs[i].data = nil
	}
	tracks := []plannedTrackInput{
		{trackID: 1, cfg: video.cfg, baseDTS: vBaseDTS, samples: vSamples},
	}
	if audio != nil && len(audioRefs) > 0 {
		aBaseDTS, aDur := computeMKVAudioRefTimings(audio, audioRefs)
		aSamples := make([]plannedSample, len(audioRefs))
		for i, ref := range audioRefs {
			if err := checkUpfrontSampleBoxCap(r, audio.cfg, 2, i, ref.off, int(ref.size), ref.data, b.MaxBoxBytes); err != nil {
				return SegmentBuildResult{}, err
			}
			aSamples[i] = plannedSample{
				off:    ref.off,
				size:   int32(ref.size),
				dur:    aDur[i],
				cts:    0,
				isSync: true,
				data:   ref.data,
			}
			audioRefs[i].data = nil
		}
		tracks = append(tracks, plannedTrackInput{
			trackID: 2,
			cfg:     audio.cfg,
			baseDTS: aBaseDTS,
			samples: aSamples,
		})
	}
	if stypBoxSize > b.MaxBoxBytes {
		return SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     1,
			SampleIndex: 0,
			SampleBytes: int(vSamples[0].size),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}
	return streamPlannedMultiTrackFragments(r, tracks, seq, policy, b, emit)
}

func planPlannedMultiTrackFragments(
	seq uint32,
	tracks []plannedTrackInput,
	b FragmentBudget,
) ([]plannedFragment, SegmentBuildResult, error) {
	if len(tracks) == 0 {
		return nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_no_tracks"}
	}
	remainingSamples := 0
	primaryIdx := 0
	foundVideo := false
	for i, tr := range tracks {
		remainingSamples += len(tr.samples)
		if !foundVideo && tr.cfg.Codec.IsVideo() {
			primaryIdx = i
			foundVideo = true
		}
	}
	if remainingSamples == 0 {
		return nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}

	cursors := make([]int, len(tracks))
	curDTS := make([]uint64, len(tracks))
	for i, tr := range tracks {
		curDTS[i] = tr.baseDTS
	}

	var (
		planned         []plannedFragment
		metas           []FragmentMeta
		totalSegBytes   int64
		maxBoxBytesUsed = stypBoxSize
	)

	for remainingSamples > 0 {
		fragIdx := len(planned)
		includeStyp := fragIdx == 0
		prefixBytes := int64(0)
		if includeStyp {
			prefixBytes = stypBoxSize
		}

		states := make([]trackFragState, len(tracks))
		for i := range tracks {
			states[i] = trackFragState{
				trackIdx: i,
				start:    cursors[i],
				baseDTS:  curDTS[i],
			}
		}

		fragSampleCount := 0
		fragMoofTrafSum := int64(0)
		fragMdatPayload := int64(0)

		tryAddSample := func(ti int) (bool, error) {
			tr := tracks[ti]
			sIdx := cursors[ti]
			ps := tr.samples[sIdx]
			isVideo := tr.cfg.Codec.IsVideo()
			drySize := min(int(ps.size), int(b.MaxBoxBytes-mdatHeaderSize))

			oldTraf := states[ti].trafSize(isVideo)
			nextState := states[ti].withSample(Sample{
				Duration:  ps.dur,
				CTSOffset: ps.cts,
				IsSync:    ps.isSync,
			}, isVideo)
			nextState.payloadBytes += int64(drySize)
			newTraf := nextState.trafSize(isVideo)
			newMoof := moofHeaderAndMFHDSize + fragMoofTrafSum - oldTraf + newTraf
			newMdat := mdatHeaderSize + fragMdatPayload + int64(drySize)
			newTotal := prefixBytes + newMoof + newMdat

			if newMoof > b.MaxBoxBytes {
				if fragSampleCount == 0 {
					return false, ErrOversizedSample{
						TrackID:     tr.trackID,
						SampleIndex: sIdx,
						SampleBytes: drySize,
						BoxType:     "moof",
						BoxBytes:    newMoof,
						MaxBoxBytes: b.MaxBoxBytes,
					}
				}
				return false, nil
			}
			if newMdat > b.MaxBoxBytes {
				if fragSampleCount == 0 {
					return false, ErrOversizedSample{
						TrackID:     tr.trackID,
						SampleIndex: sIdx,
						SampleBytes: drySize,
						BoxType:     "mdat",
						BoxBytes:    newMdat,
						MaxBoxBytes: b.MaxBoxBytes,
					}
				}
				return false, nil
			}
			if newMoof+newMdat > math.MaxInt32 {
				if fragSampleCount == 0 {
					return false, ErrOversizedSample{
						TrackID:     tr.trackID,
						SampleIndex: sIdx,
						SampleBytes: drySize,
						BoxType:     "mdat",
						BoxBytes:    newMdat,
						MaxBoxBytes: math.MaxInt32 - newMoof,
					}
				}
				return false, nil
			}
			if fragSampleCount > 0 {
				if newTotal > b.TargetBytes {
					return false, nil
				}
				if states[ti].count > 0 && exceedsDurationBudget(nextState.durationTicks, tr.cfg.Timescale, b.TargetDurationMS) {
					return false, nil
				}
			}

			states[ti] = nextState
			fragMoofTrafSum = fragMoofTrafSum - oldTraf + newTraf
			fragMdatPayload += int64(drySize)
			fragSampleCount++
			cursors[ti]++
			curDTS[ti] += uint64(ps.dur)
			remainingSamples--
			return true, nil
		}

		leadIdx := primaryIdx
		if cursors[leadIdx] >= len(tracks[leadIdx].samples) {
			for i := range tracks {
				if cursors[i] < len(tracks[i].samples) {
					leadIdx = i
					break
				}
			}
		}

		for cursors[leadIdx] < len(tracks[leadIdx].samples) {
			added, addErr := tryAddSample(leadIdx)
			if addErr != nil {
				return nil, SegmentBuildResult{}, addErr
			}
			if !added {
				break
			}

			if len(tracks) > 1 && leadIdx == primaryIdx {
				prim := tracks[primaryIdx]
				primDone := cursors[primaryIdx] >= len(prim.samples)
				primEndDTS := curDTS[primaryIdx]
				for j := range tracks {
					if j == primaryIdx {
						continue
					}
					sec := tracks[j]
					for cursors[j] < len(sec.samples) {
						if !primDone {
							if prim.cfg.Timescale > 0 && sec.cfg.Timescale > 0 {
								if !u128Less(curDTS[j], uint64(prim.cfg.Timescale), primEndDTS, uint64(sec.cfg.Timescale)) {
									break
								}
							} else {
								if !u128Less(uint64(cursors[j]), uint64(len(prim.samples)), uint64(cursors[primaryIdx]), uint64(len(sec.samples))) {
									break
								}
							}
						}
						secAdded, secErr := tryAddSample(j)
						if secErr != nil {
							return nil, SegmentBuildResult{}, secErr
						}
						if !secAdded {
							break
						}
					}
				}
			}
		}

		fragTracks := make([]trackFragState, 0, len(tracks))
		trackMetas := make([]FragmentTrackMeta, 0, len(tracks))
		startsWithSync := true
		for i, st := range states {
			if st.count == 0 {
				continue
			}
			tr := tracks[i]
			fragTracks = append(fragTracks, st)
			trackMetas = append(trackMetas, FragmentTrackMeta{
				TrackID:             tr.trackID,
				Codec:               tr.cfg.Codec,
				Timescale:           tr.cfg.Timescale,
				BaseMediaDecodeTime: st.baseDTS,
				DurationTicks:       st.durationTicks,
				SampleStart:         st.start,
				SampleCount:         st.count,
				FirstSampleIsSync:   st.firstIsSync,
				SyncSampleCount:     st.syncCount,
			})
			if !st.firstIsSync {
				startsWithSync = false
			}
		}
		if len(fragTracks) == 0 {
			startsWithSync = false
		}

		moofBytes := moofHeaderAndMFHDSize + fragMoofTrafSum
		mdatBytes := mdatHeaderSize + fragMdatPayload
		fragTotal := prefixBytes + moofBytes + mdatBytes
		fragSeq := seq + uint32(fragIdx)

		if moofBytes > maxBoxBytesUsed {
			maxBoxBytesUsed = moofBytes
		}
		if mdatBytes > maxBoxBytesUsed {
			maxBoxBytesUsed = mdatBytes
		}
		totalSegBytes += fragTotal

		meta := FragmentMeta{
			Index:          fragIdx,
			SequenceNumber: fragSeq,
			MoofBytes:      int(moofBytes),
			MdatBytes:      int(mdatBytes),
			TotalBytes:     int(fragTotal),
			StartsWithSync: startsWithSync,
			Tracks:         trackMetas,
		}
		metas = append(metas, meta)
		planned = append(planned, plannedFragment{
			includeStyp: includeStyp,
			seq:         fragSeq,
			tracks:      fragTracks,
			meta:        meta,
		})
	}

	for i := range metas {
		metas[i].SegmentEstimatedBytes = totalSegBytes
		planned[i].meta.SegmentEstimatedBytes = totalSegBytes
	}

	return planned, SegmentBuildResult{
		FragmentCount:      len(planned),
		TotalBytes:         int(totalSegBytes),
		MaxBoxBytesUsed:    int(maxBoxBytesUsed),
		NextSequenceNumber: seq + uint32(len(planned)),
		Fragments:          metas,
	}, nil
}

func writeMultiTrackFragmentHeader(
	dst []byte,
	tracks []plannedTrackInput,
	pf plannedFragment,
) {
	w := boxWriter{buf: dst[:0]}
	if pf.includeStyp {
		styp := w.beginBox("styp")
		w.fourCC("msdh")
		w.u32(0)
		w.fourCC("msdh")
		w.fourCC("msix")
		w.fourCC("cmfc")
		w.endBox(styp)
	}

	moofStart := w.beginBox("moof")

	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(pf.seq)
	w.endBox(mfhd)

	runningPayloadOff := int64(0)
	for _, st := range pf.tracks {
		tr := tracks[st.trackIdx]
		isVideo := tr.cfg.Codec.IsVideo()
		samples := tr.samples[st.start : st.start+st.count]

		traf := w.beginBox("traf")

		tfhd := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
		w.u32(tr.trackID)
		if isVideo {
			w.u32(sampleFlagNonSync)
		} else {
			w.u32(sampleFlagSync)
		}
		w.endBox(tfhd)

		tfdt := w.beginFullBox("tfdt", 1, 0)
		w.u64(st.baseDTS)
		w.endBox(tfdt)

		trunVersion, trunFlags, useFirstSampleFlags, usePerSampleFlags, hasCTO := st.trunFlagsAndVersion(isVideo)
		trun := w.beginFullBox("trun", trunVersion, trunFlags)
		w.u32(uint32(len(samples)))
		w.i32(int32(int64(pf.meta.MoofBytes) + mdatHeaderSize + runningPayloadOff))
		if useFirstSampleFlags {
			w.u32(sampleFlagSync)
		}
		for _, s := range samples {
			w.u32(s.dur)
			w.u32(uint32(s.size))
			if usePerSampleFlags {
				if s.isSync {
					w.u32(sampleFlagSync)
				} else {
					w.u32(sampleFlagNonSync)
				}
			}
			if hasCTO {
				if trunVersion == 0 {
					w.u32(uint32(s.cts))
				} else {
					w.i32(s.cts)
				}
			}
		}
		w.endBox(trun)
		w.endBox(traf)

		runningPayloadOff += st.payloadBytes
	}

	w.endBox(moofStart)

	w.u32(uint32(pf.meta.MdatBytes))
	w.fourCC("mdat")
}

func streamPlannedMultiTrackFragments(
	r io.ReaderAt,
	tracks []plannedTrackInput,
	seq uint32,
	policy CoalescePolicy,
	b FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	plan, planRes, err := planPlannedMultiTrackFragments(seq, tracks, b)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return planRes, nil
	}

	p := policy.normalized()
	sr, _ := r.(SpanReaderAt)
	var (
		reqs            []sampleDstReq
		scratch         []byte
		emittedMetas    = make([]FragmentMeta, 0, len(plan))
		emittedTotal    int64
		emittedMaxBox   = stypBoxSize
		nextSeq         = seq
		fastPathTrackOK = make([]bool, len(tracks))
		noopNormTrack   = make([]bool, len(tracks))
	)
	for i, tr := range tracks {
		fastPathTrackOK[i] = !codecAlwaysRewritesNormalize(tr.cfg)
		noopNormTrack[i] = codecAlwaysNoopNormalize(tr.cfg.Codec)
	}

	emitNormalizedFrag := func(segTracks []SegmentTrack) error {
		active, subPlan, _, pErr := planMediaSegmentFragments(nextSeq, segTracks, b)
		if pErr != nil {
			return pErr
		}
		for _, spf := range subPlan {
			wantStyp := len(emittedMetas) == 0
			if spf.includeStyp != wantStyp {
				if spf.includeStyp && !wantStyp {
					spf.includeStyp = false
					spf.meta.TotalBytes -= int(stypBoxSize)
				} else if !spf.includeStyp && wantStyp {
					spf.includeStyp = true
					spf.meta.TotalBytes += int(stypBoxSize)
				}
			}
			spf.seq = nextSeq
			spf.meta.Index = len(emittedMetas)
			spf.meta.SequenceNumber = nextSeq
			spf.meta.SegmentEstimatedBytes = int64(planRes.TotalBytes)

			w := newBoxWriter(spf.meta.TotalBytes)
			writeMediaFragment(w, active, spf)
			if err := emit(w.bytes(), spf.meta); err != nil {
				return err
			}
			emittedMetas = append(emittedMetas, spf.meta)
			emittedTotal += int64(spf.meta.TotalBytes)
			emittedMaxBox = max(emittedMaxBox, int64(spf.meta.MoofBytes), int64(spf.meta.MdatBytes))
			nextSeq++
		}
		return nil
	}

	for _, pf := range plan {
		canFast := true
		for _, st := range pf.tracks {
			if !fastPathTrackOK[st.trackIdx] {
				canFast = false
				break
			}
		}

		if canFast {
			wantStyp := len(emittedMetas) == 0
			prefixBytes := 0
			if wantStyp {
				prefixBytes = int(stypBoxSize)
			}
			pf.includeStyp = wantStyp
			pf.seq = nextSeq
			pf.meta.Index = len(emittedMetas)
			pf.meta.SequenceNumber = nextSeq
			pf.meta.TotalBytes = prefixBytes + pf.meta.MoofBytes + pf.meta.MdatBytes

			payloadOff := prefixBytes + pf.meta.MoofBytes + int(mdatHeaderSize)
			fragBuf := make([]byte, pf.meta.TotalBytes)
			mdatPayload := fragBuf[payloadOff:]

			// Read every active track slice in this fragment into its mdat region.
			trackOffsets := make([]int, len(pf.tracks))
			runningOff := 0
			for ti, st := range pf.tracks {
				trackOffsets[ti] = runningOff
				fragSamples := tracks[st.trackIdx].samples[st.start : st.start+st.count]
				dst := mdatPayload[runningOff : runningOff+int(st.payloadBytes)]
				if err := fillPlannedSamplesInto(r, sr, fragSamples, dst, false, true, p, &reqs, &scratch); err != nil {
					return SegmentBuildResult{}, err
				}
				runningOff += int(st.payloadBytes)
			}

			sizeChanged := false
			var segTracks []SegmentTrack
			for ti, st := range pf.tracks {
				if noopNormTrack[st.trackIdx] {
					continue
				}
				tr := tracks[st.trackIdx]
				fragSamples := tr.samples[st.start : st.start+st.count]
				trackBuf := mdatPayload[trackOffsets[ti] : trackOffsets[ti]+int(st.payloadBytes)]
				off := 0
				for k := range fragSamples {
					sz := int(fragSamples[k].size)
					raw := trackBuf[off : off+sz]
					norm, nErr := NormalizeSample(tr.cfg, raw)
					if nErr != nil {
						return SegmentBuildResult{}, nErr
					}
					if len(norm) == sz {
						if sz > 0 && &norm[0] != &raw[0] {
							copy(raw, norm)
						}
						off += sz
						continue
					}
					sizeChanged = true
					break
				}
				if sizeChanged {
					break
				}
			}

			if !sizeChanged {
				writeMultiTrackFragmentHeader(fragBuf, tracks, pf)
				if err := emit(fragBuf, pf.meta); err != nil {
					return SegmentBuildResult{}, err
				}
				emittedMetas = append(emittedMetas, pf.meta)
				emittedTotal += int64(pf.meta.TotalBytes)
				emittedMaxBox = max(emittedMaxBox, int64(pf.meta.MoofBytes), int64(pf.meta.MdatBytes))
				nextSeq++
				continue
			}

			// Normalization changed at least one sample size in this fragment:
			// reuse all already-read payloads from mdatPayload and emit cleanly.
			segTracks = make([]SegmentTrack, len(pf.tracks))
			for ti, st := range pf.tracks {
				tr := tracks[st.trackIdx]
				fragSamples := tr.samples[st.start : st.start+st.count]
				trackBuf := mdatPayload[trackOffsets[ti] : trackOffsets[ti]+int(st.payloadBytes)]
				outSamples := make([]Sample, len(fragSamples))
				off := 0
				for k, ps := range fragSamples {
					sz := int(ps.size)
					raw := trackBuf[off : off+sz]
					off += sz
					norm := raw
					if !noopNormTrack[st.trackIdx] {
						var nErr error
						norm, nErr = NormalizeSample(tr.cfg, raw)
						if nErr != nil {
							return SegmentBuildResult{}, nErr
						}
					}
					outSamples[k] = Sample{
						Data:      norm,
						Duration:  ps.dur,
						CTSOffset: ps.cts,
						IsSync:    ps.isSync,
					}
				}
				segTracks[ti] = SegmentTrack{
					TrackID:             tr.trackID,
					Codec:               tr.cfg.Codec,
					Timescale:           tr.cfg.Timescale,
					BaseMediaDecodeTime: st.baseDTS,
					Samples:             outSamples,
				}
			}
			if err := emitNormalizedFrag(segTracks); err != nil {
				return SegmentBuildResult{}, err
			}
			continue
		}

		// Rewriting codec path (e.g. 1/2/3-byte AVCC): read & normalize just this fragment.
		segTracks := make([]SegmentTrack, len(pf.tracks))
		for ti, st := range pf.tracks {
			tr := tracks[st.trackIdx]
			fragSamples := tr.samples[st.start : st.start+st.count]
			rawBuf := make([]byte, st.payloadBytes)
			if err := fillPlannedSamplesInto(r, sr, fragSamples, rawBuf, false, true, p, &reqs, &scratch); err != nil {
				return SegmentBuildResult{}, err
			}
			outSamples := make([]Sample, len(fragSamples))
			off := 0
			for k, ps := range fragSamples {
				sz := int(ps.size)
				raw := rawBuf[off : off+sz]
				off += sz
				norm := raw
				if !noopNormTrack[st.trackIdx] {
					var nErr error
					norm, nErr = NormalizeSample(tr.cfg, raw)
					if nErr != nil {
						return SegmentBuildResult{}, nErr
					}
				}
				outSamples[k] = Sample{
					Data:      norm,
					Duration:  ps.dur,
					CTSOffset: ps.cts,
					IsSync:    ps.isSync,
				}
			}
			segTracks[ti] = SegmentTrack{
				TrackID:             tr.trackID,
				Codec:               tr.cfg.Codec,
				Timescale:           tr.cfg.Timescale,
				BaseMediaDecodeTime: st.baseDTS,
				Samples:             outSamples,
			}
		}
		if err := emitNormalizedFrag(segTracks); err != nil {
			return SegmentBuildResult{}, err
		}
	}

	return SegmentBuildResult{
		FragmentCount:      len(emittedMetas),
		TotalBytes:         int(emittedTotal),
		MaxBoxBytesUsed:    int(emittedMaxBox),
		NextSequenceNumber: nextSeq,
		Fragments:          emittedMetas,
	}, nil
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

func normalizeRawAudioBatch(
	r io.ReaderAt,
	sr SpanReaderAt,
	normCfg TrackConfig,
	batch []plannedSample,
	batchBytes int64,
	copyInMem bool,
	p CoalescePolicy,
	reqs *[]sampleDstReq,
	scratch *[]byte,
) ([]byte, error) {
	rawBuf := make([]byte, batchBytes)
	if err := fillPlannedSamplesInto(r, sr, batch, rawBuf, true, copyInMem, p, reqs, scratch); err != nil {
		return nil, err
	}
	out := make([]byte, 0, batchBytes)
	off := 0
	for i := range batch {
		sz := int(batch[i].size)
		var raw []byte
		if !copyInMem && batch[i].data != nil {
			raw = batch[i].data
		} else {
			raw = rawBuf[off+8 : off+8+sz]
		}
		off += 8 + sz
		norm, nErr := NormalizeSample(normCfg, raw)
		if nErr != nil {
			return nil, nErr
		}
		if len(norm) > maxRawAudioPacketBytes {
			return nil, ErrFallback{Reason: "raw_audio_packet_too_large"}
		}
		out = binary.BigEndian.AppendUint32(out, batch[i].dur)
		out = binary.BigEndian.AppendUint32(out, uint32(len(norm)))
		out = append(out, norm...)
	}
	return out, nil
}

func streamPlannedRawAudioSamples(
	r io.ReaderAt,
	hdrCfg TrackConfig,
	normCfg TrackConfig,
	containerCodecID string,
	baseDTS uint64,
	samples []plannedSample,
	policy CoalescePolicy,
	emit func(chunk []byte, totalBytes int64) error,
) (int64, error) {
	count := len(samples)
	if count <= 0 {
		return 0, ErrFallback{Reason: "segment_empty"}
	}
	hdr, err := buildRawAudioHeaderBytes(hdrCfg, containerCodecID, baseDTS, count)
	if err != nil {
		return 0, err
	}
	var estPayloadBytes int64
	for i := range samples {
		sz := int(samples[i].size)
		if sz > maxRawAudioPacketBytes {
			return 0, ErrFallback{Reason: "raw_audio_packet_too_large"}
		}
		estPayloadBytes += 8 + int64(sz)
	}

	p := policy.normalized()
	sr, _ := r.(SpanReaderAt)
	noopNorm := codecAlwaysNoopNormalize(normCfg.Codec)
	var (
		reqs    []sampleDstReq
		scratch []byte
	)

	if noopNorm {
		totalBytes := int64(len(hdr)) + estPayloadBytes
		if emit == nil {
			return totalBytes, nil
		}
		if err := emit(hdr, totalBytes); err != nil {
			return 0, err
		}
		for pos := 0; pos < count; {
			batchStart := pos
			var batchBytes int64
			for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
				sz := int64(samples[pos].size)
				if pos > batchStart && batchBytes+8+sz > maxRawAudioStreamChunkBytes {
					break
				}
				batchBytes += 8 + sz
				pos++
			}
			chunk := make([]byte, batchBytes)
			if err := fillPlannedSamplesInto(r, sr, samples[batchStart:pos], chunk, true, true, p, &reqs, &scratch); err != nil {
				return 0, err
			}
			if err := emit(chunk, totalBytes); err != nil {
				return 0, err
			}
		}
		return totalBytes, nil
	}

	// Single-batch fast path for normalizing codecs (e.g. ADTS-framed AAC):
	// read and normalize once so exact post-normalization totalBytes is known
	// before emitting hdr with zero extra origin I/O.
	if count <= maxStreamReadBatchSamples && estPayloadBytes <= maxRawAudioStreamChunkBytes {
		chunk, err := normalizeRawAudioBatch(r, sr, normCfg, samples, estPayloadBytes, true, p, &reqs, &scratch)
		if err != nil {
			return 0, err
		}
		totalBytes := int64(len(hdr)) + int64(len(chunk))
		if emit == nil {
			return totalBytes, nil
		}
		if err := emit(hdr, totalBytes); err != nil {
			return 0, err
		}
		if err := emit(chunk, totalBytes); err != nil {
			return 0, err
		}
		return totalBytes, nil
	}

	// Multi-batch normalizing path: compute exact post-normalization totalBytes
	// in bounded memory before emitting hdr, then stream normalized chunks.
	totalBytes := int64(len(hdr))
	for pos := 0; pos < count; {
		batchStart := pos
		var batchBytes int64
		for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := int64(samples[pos].size)
			if pos > batchStart && batchBytes+8+sz > maxRawAudioStreamChunkBytes {
				break
			}
			batchBytes += 8 + sz
			pos++
		}
		normBatch, err := normalizeRawAudioBatch(r, sr, normCfg, samples[batchStart:pos], batchBytes, false, p, &reqs, &scratch)
		if err != nil {
			return 0, err
		}
		totalBytes += int64(len(normBatch))
	}
	if emit == nil {
		return totalBytes, nil
	}
	if err := emit(hdr, totalBytes); err != nil {
		return 0, err
	}
	for pos := 0; pos < count; {
		batchStart := pos
		var batchBytes int64
		for pos < count && (pos-batchStart) < maxStreamReadBatchSamples {
			sz := int64(samples[pos].size)
			if pos > batchStart && batchBytes+8+sz > maxRawAudioStreamChunkBytes {
				break
			}
			batchBytes += 8 + sz
			pos++
		}
		chunk, err := normalizeRawAudioBatch(r, sr, normCfg, samples[batchStart:pos], batchBytes, true, p, &reqs, &scratch)
		if err != nil {
			return 0, err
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
	samples := make([]plannedSample, n)
	for i := range n {
		off, sz, err := cursor.nextOffset(start + i)
		if err != nil {
			return 0, err
		}
		dur, _, _ := timing.next()
		samples[i] = plannedSample{
			off:  off,
			size: int32(sz),
			dur:  dur,
		}
	}
	return streamPlannedRawAudioSamples(r, cfg, tbl.cfg, containerCodecID, timing.baseDTS, samples, policy, emit)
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
	_, _, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, nil, audio, emit != nil)
	if err != nil {
		return 0, err
	}
	if len(audioRefs) == 0 {
		return 0, ErrFallback{Reason: "segment_empty"}
	}
	baseDTS, dur := computeMKVAudioRefTimings(audio, audioRefs)
	samples := make([]plannedSample, len(audioRefs))
	for i, ref := range audioRefs {
		samples[i] = plannedSample{
			off:  ref.off,
			size: int32(ref.size),
			dur:  dur[i],
			data: ref.data,
		}
		audioRefs[i].data = nil
	}
	return streamPlannedRawAudioSamples(r, cfg, audio.cfg, containerCodecID, baseDTS, samples, policy, emit)
}
