package cmaf

import (
	"io"
	"math"
	"sort"
)

// MP4STTSEntry is a run-length entry in an MP4 stts (decoding time-to-sample) table.
type MP4STTSEntry struct {
	Count uint32
	Delta uint32
}

// MP4CTTSEntry is a run-length entry in an MP4 ctts (composition time offset) table.
type MP4CTTSEntry struct {
	Count  uint32
	Offset int32
}

type mp4TimeCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
	cumDTS      int64
}

type mp4CTSCheckpoint struct {
	sampleIdx   uint32
	entryIdx    uint32
	entryOffset uint32
}

// MP4STSCEntry maps a starting 1-based chunk index to its samples-per-chunk count
// and cumulative 0-based first sample index.
type MP4STSCEntry struct {
	FirstChunk      uint32 // 1-based
	SamplesPerChunk uint32
	FirstSample     uint32 // 0-based cumulative sample index at FirstChunk
}

// MP4TrackTable holds the parsed, checkpointed sample tables for one MP4 track.
type MP4TrackTable = mp4TrackTable

type mp4TrackTable struct {
	cfg           TrackConfig
	sampleCount   uint32
	constSize     uint32   // non-zero when stsz has uniform sample size
	sampleSizes   []uint32 // nil when constSize != 0
	stco32        []uint32 // populated when stco is present
	co64          []uint64 // populated when co64 is present
	stsc          []MP4STSCEntry
	stss          []uint32 // 1-based sync sample indices; nil means all samples are sync
	hasSTSS       bool
	stts          []MP4STTSEntry
	sttsCheckpts  []mp4TimeCheckpoint
	ctts          []MP4CTTSEntry
	cttsCheckpts  []mp4CTSCheckpoint
	totalDuration int64

	// Edit list timing adjustments (in track media timescale):
	// effectivePTS(i) = dts(i) + cts(i) + editShift
	// Muxing uses adjDTS(i) = dts(i) + dtsShift, adjCTS(i) = cts(i) + ctsShift,
	// with dtsShift + ctsShift == editShift. When a negative dtsShift pushes
	// leading decode times below 0 on the initial segment, buildMP4SegmentTrack
	// clamps the leading DTS prefix monotonically from 0 while preserving
	// adjDTS + adjCTS == effectivePTS and adjCTS >= 0 (trun v0).
	editShift int64
	dtsShift  int64
	ctsShift  int32
}

// MP4TrackTableSpec carries raw parsed MP4 sample-table slices used to build a
// checkpointed MP4TrackTable in place without intermediate copies.
type MP4TrackTableSpec struct {
	Config      TrackConfig
	SampleCount uint32
	ConstSize   uint32
	SampleSizes []uint32
	STCO32      []uint32
	CO64        []uint64
	STSC        []MP4STSCEntry
	STSS        []uint32
	HasSTSS     bool
	STTS        []MP4STTSEntry
	CTTS        []MP4CTTSEntry
	EditShift   int64
	DTSShift    int64
	CTSShift    int32
}

// NewMP4TrackTable validates STSC, builds O(log N) STTS/CTTS checkpoints, and
// returns a ready-to-use MP4TrackTable plus the additional checkpoint memory bytes.
func NewMP4TrackTable(spec MP4TrackTableSpec, memSoFar int64) (*MP4TrackTable, int64, error) {
	if err := populateSTSCFirstSamples(spec.STSC); err != nil {
		return nil, 0, err
	}
	sttsCk, totalDur, sttsCkMem, err := buildSTTSCheckpoints(spec.STTS, memSoFar)
	if err != nil {
		return nil, 0, err
	}
	var cttsCk []mp4CTSCheckpoint
	var cttsCkMem int64
	if len(spec.CTTS) > 0 {
		cttsCk, cttsCkMem, err = buildCTTSCheckpoints(spec.CTTS, memSoFar+sttsCkMem)
		if err != nil {
			return nil, 0, err
		}
	}
	if len(spec.SampleSizes) == 0 {
		spec.SampleSizes = nil
	}
	if len(spec.STCO32) == 0 {
		spec.STCO32 = nil
	}
	if len(spec.CO64) == 0 {
		spec.CO64 = nil
	}
	if len(spec.STSS) == 0 {
		spec.STSS = nil
	}
	if len(spec.STTS) == 0 {
		spec.STTS = nil
	}
	if len(spec.CTTS) == 0 {
		spec.CTTS = nil
	}
	return &mp4TrackTable{
		cfg:           spec.Config,
		sampleCount:   spec.SampleCount,
		constSize:     spec.ConstSize,
		sampleSizes:   spec.SampleSizes,
		stco32:        spec.STCO32,
		co64:          spec.CO64,
		stsc:          spec.STSC,
		stss:          spec.STSS,
		hasSTSS:       spec.HasSTSS,
		stts:          spec.STTS,
		sttsCheckpts:  sttsCk,
		ctts:          spec.CTTS,
		cttsCheckpts:  cttsCk,
		totalDuration: totalDur,
		editShift:     spec.EditShift,
		dtsShift:      spec.DTSShift,
		ctsShift:      spec.CTSShift,
	}, sttsCkMem + cttsCkMem, nil
}

func (t *mp4TrackTable) chunkCount() uint32 {
	if len(t.co64) > 0 {
		return uint32(len(t.co64))
	}
	return uint32(len(t.stco32))
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	n, err := r.ReadAt(buf, off)
	if err == io.EOF && n == len(buf) {
		return n, nil
	}
	return n, err
}

func populateSTSCFirstSamples(entries []MP4STSCEntry) error {
	if len(entries) == 0 {
		return ErrFallback{Reason: "mp4_truncated_stsc"}
	}
	var cumSamples uint64
	for i := range entries {
		firstChunk := entries[i].FirstChunk
		spc := entries[i].SamplesPerChunk
		if firstChunk == 0 || spc == 0 || (i > 0 && firstChunk <= entries[i-1].FirstChunk) {
			return ErrFallback{Reason: "mp4_invalid_stsc"}
		}
		if i > 0 {
			chunksInPrev := uint64(firstChunk - entries[i-1].FirstChunk)
			cumSamples += chunksInPrev * uint64(entries[i-1].SamplesPerChunk)
			if cumSamples > math.MaxUint32 {
				return ErrFallback{Reason: "mp4_invalid_stsc"}
			}
		}
		entries[i].FirstSample = uint32(cumSamples)
	}
	return nil
}

func buildSTTSCheckpoints(entries []MP4STTSEntry, memSoFar int64) ([]mp4TimeCheckpoint, int64, int64, error) {
	var checkpoints []mp4TimeCheckpoint
	var curSample uint32
	var curDTS int64
	var nextCk uint32

	for i, e := range entries {
		if e.Count == 0 {
			continue
		}
		runEnd := curSample + e.Count
		if runEnd < curSample {
			return nil, 0, 0, ErrFallback{Reason: "mp4_invalid_stts"}
		}
		for nextCk < runEnd {
			inRun := nextCk - curSample
			checkpoints = append(checkpoints, mp4TimeCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    uint32(i),
				entryOffset: inRun,
				cumDTS:      curDTS + int64(inRun)*int64(e.Delta),
			})
			if memSoFar+int64(len(checkpoints))*24 > MaxIndexMemoryBytes {
				return nil, 0, 0, ErrFallback{Reason: "mp4_index_too_large"}
			}
			if nextCk > math.MaxUint32-MP4TimeCheckpointInterval {
				nextCk = math.MaxUint32
				break
			}
			nextCk += MP4TimeCheckpointInterval
		}
		curSample = runEnd
		curDTS += int64(e.Count) * int64(e.Delta)
	}
	return checkpoints, curDTS, int64(len(checkpoints)) * 24, nil
}

func buildCTTSCheckpoints(entries []MP4CTTSEntry, memSoFar int64) ([]mp4CTSCheckpoint, int64, error) {
	var checkpoints []mp4CTSCheckpoint
	var curSample uint32
	var nextCk uint32

	for i, e := range entries {
		if e.Count == 0 {
			continue
		}
		runEnd := curSample + e.Count
		if runEnd < curSample {
			return nil, 0, ErrFallback{Reason: "mp4_invalid_ctts"}
		}
		for nextCk < runEnd {
			checkpoints = append(checkpoints, mp4CTSCheckpoint{
				sampleIdx:   nextCk,
				entryIdx:    uint32(i),
				entryOffset: nextCk - curSample,
			})
			if memSoFar+int64(len(checkpoints))*12 > MaxIndexMemoryBytes {
				return nil, 0, ErrFallback{Reason: "mp4_index_too_large"}
			}
			if nextCk > math.MaxUint32-MP4TimeCheckpointInterval {
				nextCk = math.MaxUint32
				break
			}
			nextCk += MP4TimeCheckpointInterval
		}
		curSample = runEnd
	}
	return checkpoints, int64(len(checkpoints)) * 12, nil
}

func (t *mp4TrackTable) chunkOffset(chunkIdx uint32) (int64, bool) {
	if len(t.co64) > 0 {
		if int(chunkIdx) >= len(t.co64) {
			return 0, false
		}
		return int64(t.co64[chunkIdx]), true
	}
	if int(chunkIdx) >= len(t.stco32) {
		return 0, false
	}
	return int64(t.stco32[chunkIdx]), true
}

func (t *mp4TrackTable) sampleSize(idx int) uint32 {
	if t.constSize != 0 {
		return t.constSize
	}
	if idx < 0 || idx >= len(t.sampleSizes) {
		return 0
	}
	return t.sampleSizes[idx]
}

func (t *mp4TrackTable) dtsAt(idx int) int64 {
	if idx <= 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	var dts int64
	if ckIdx < len(t.sttsCheckpts) {
		ck := t.sttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	} else if len(t.sttsCheckpts) > 0 {
		ck := t.sttsCheckpts[len(t.sttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	}
	for int(eIdx) < len(t.stts) && curSample < uIdx {
		avail := t.stts[eIdx].Count - eOff
		need := uIdx - curSample
		if need < avail {
			dts += int64(need) * int64(t.stts[eIdx].Delta)
			return dts
		}
		dts += int64(avail) * int64(t.stts[eIdx].Delta)
		curSample += avail
		eIdx++
		eOff = 0
	}
	return dts
}

func (t *mp4TrackTable) durationAt(idx int) uint32 {
	if idx < 0 || len(t.stts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	if ckIdx < len(t.sttsCheckpts) {
		ck := t.sttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	} else if len(t.sttsCheckpts) > 0 {
		ck := t.sttsCheckpts[len(t.sttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	}
	for int(eIdx) < len(t.stts) {
		avail := t.stts[eIdx].Count - eOff
		if uIdx < curSample+avail {
			return t.stts[eIdx].Delta
		}
		curSample += avail
		eIdx++
		eOff = 0
	}
	return t.stts[len(t.stts)-1].Delta
}

func (t *mp4TrackTable) ctsAt(idx int) int32 {
	if idx < 0 || len(t.ctts) == 0 {
		return 0
	}
	uIdx := uint32(idx)
	ckIdx := int(uIdx / MP4TimeCheckpointInterval)
	var eIdx, eOff, curSample uint32
	if ckIdx < len(t.cttsCheckpts) {
		ck := t.cttsCheckpts[ckIdx]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	} else if len(t.cttsCheckpts) > 0 {
		ck := t.cttsCheckpts[len(t.cttsCheckpts)-1]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
	}
	for int(eIdx) < len(t.ctts) {
		avail := t.ctts[eIdx].Count - eOff
		if uIdx < curSample+avail {
			return t.ctts[eIdx].Offset
		}
		curSample += avail
		eIdx++
		eOff = 0
	}
	return 0
}

func (t *mp4TrackTable) sampleAtDTS(targetDTS int64) int {
	if targetDTS <= 0 || t.sampleCount == 0 || len(t.stts) == 0 {
		return 0
	}
	if targetDTS >= t.totalDuration {
		return int(t.sampleCount)
	}
	var eIdx, eOff, curSample uint32
	var dts int64
	if len(t.sttsCheckpts) > 0 {
		ckPos := sort.Search(len(t.sttsCheckpts), func(i int) bool {
			return t.sttsCheckpts[i].cumDTS > targetDTS
		}) - 1
		if ckPos < 0 {
			ckPos = 0
		}
		ck := t.sttsCheckpts[ckPos]
		eIdx = ck.entryIdx
		eOff = ck.entryOffset
		curSample = ck.sampleIdx
		dts = ck.cumDTS
	}
	for int(eIdx) < len(t.stts) {
		e := t.stts[eIdx]
		avail := e.Count - eOff
		runDur := int64(avail) * int64(e.Delta)
		if dts+runDur > targetDTS {
			if e.Delta == 0 {
				return int(curSample)
			}
			rem := targetDTS - dts
			step := uint32((rem + int64(e.Delta) - 1) / int64(e.Delta))
			return int(curSample + step)
		}
		dts += runDur
		curSample += avail
		eIdx++
		eOff = 0
	}
	return int(t.sampleCount)
}

func (t *mp4TrackTable) isSyncSample(idx int) bool {
	if !t.hasSTSS {
		return true
	}
	target := uint32(idx + 1)
	pos := sort.Search(len(t.stss), func(i int) bool {
		return t.stss[i] >= target
	})
	return pos < len(t.stss) && t.stss[pos] == target
}

func (t *mp4TrackTable) locateSampleChunk(sampleIdx uint32) (chunkIdx uint32, chunkFirstSample uint32, spc uint32, ok bool) {
	if len(t.stsc) == 0 || sampleIdx >= t.sampleCount {
		return 0, 0, 0, false
	}
	pos := sort.Search(len(t.stsc), func(i int) bool {
		return t.stsc[i].FirstSample > sampleIdx
	}) - 1
	if pos < 0 {
		return 0, 0, 0, false
	}
	e := t.stsc[pos]
	rel := sampleIdx - e.FirstSample
	chunkDelta := rel / e.SamplesPerChunk
	chunkIdx = (e.FirstChunk - 1) + chunkDelta
	chunkFirstSample = e.FirstSample + chunkDelta*e.SamplesPerChunk
	return chunkIdx, chunkFirstSample, e.SamplesPerChunk, true
}

// mp4ChunkCursor walks sequential sample file offsets in amortized O(1) per sample.
type mp4ChunkCursor struct {
	tbl               *mp4TrackTable
	fileSize          int64
	nextSample        uint32
	curChunkEndSample uint32
	curOffset         int64
	haveChunk         bool
}

func (c *mp4ChunkCursor) nextOffset(sampleIdx int) (off int64, sz int, err error) {
	sz = int(c.tbl.sampleSize(sampleIdx))
	if c.haveChunk && uint32(sampleIdx) == c.nextSample && uint32(sampleIdx) < c.curChunkEndSample {
		off = c.curOffset
		c.curOffset += int64(sz)
		c.nextSample++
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
		c.nextSample = uint32(sampleIdx) + 1
		c.haveChunk = true
	}
	if off < 0 || (c.fileSize > 0 && off+int64(sz) > c.fileSize) {
		return 0, 0, ErrFallback{Reason: "mp4_sample_past_eof"}
	}
	return off, sz, nil
}

// mp4TimingIter computes exact per-sample Duration, CTSOffset, and IsSync in
// O(1) memory for both non-negative and clamped negative-DTS edit-list timelines.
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

func computeMP4SegEndRawDTS(tbl *mp4TrackTable, start, end int) int64 {
	rawBaseDTS := tbl.dtsAt(start) + tbl.dtsShift
	segEndRawDTS := rawBaseDTS
	if rawBaseDTS < 0 {
		for i := start; i < end; i++ {
			segEndRawDTS += int64(tbl.durationAt(i))
		}
	}
	return segEndRawDTS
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
	// When a negative dtsShift (from an edit list skipping initial B-frame
	// reorder delay or pre-roll) pushes the leading decode times below 0,
	// tfdt cannot encode negative timestamps. Clamp only the leading negative
	// DTS prefix monotonically starting at 0 while preserving every sample's
	// exact presentation time (adjDTS + adjCTS == wantPTS) and keeping
	// adjCTS >= 0 so the segment emits trun v0 with exact cross-segment continuity.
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
	cts64 := it.curWantPTS - it.curAdjDTS
	if cts64 < 0 {
		cts64 = 0
	} else if cts64 > math.MaxInt32 {
		cts64 = math.MaxInt32
	}
	cts = int32(cts64)
	if i+1 < it.count {
		nextWantPTS, nextAdjDTS, nextOrigDur, nextRawDTS := it.computeStep(i+1, it.curRawDTS, it.curAdjDTS)
		dur = uint32(nextAdjDTS - it.curAdjDTS)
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
	return dur, cts, isSync
}

type sampleReadReq struct {
	trackRole int // 0 = video, 1 = audio
	samplePos int // index into the track's output sample slice
	offset    int64
	size      int
}

func (t *mp4TrackTable) appendReadReqs(reqs []sampleReadReq, role, start, end int, fileSize int64) ([]sampleReadReq, error) {
	if start >= end {
		return reqs, nil
	}
	cursor := mp4ChunkCursor{tbl: t, fileSize: fileSize}
	for i := start; i < end; i++ {
		off, sz, err := cursor.nextOffset(i)
		if err != nil {
			return nil, err
		}
		reqs = append(reqs, sampleReadReq{
			trackRole: role,
			samplePos: i - start,
			offset:    off,
			size:      sz,
		})
	}
	return reqs, nil
}

func executeCoalescedReadsWithPolicy(r io.ReaderAt, reqs []sampleReadReq, videoBufs, audioBufs [][]byte, policy CoalescePolicy) error {
	if len(reqs) == 0 {
		return nil
	}
	p := policy.normalized()
	sort.Slice(reqs, func(i, j int) bool {
		return reqs[i].offset < reqs[j].offset
	})

	i := 0
	for i < len(reqs) {
		batchStart := reqs[i].offset
		batchEnd := batchStart + int64(reqs[i].size)
		j := i + 1
		for j < len(reqs) {
			nextStart := reqs[j].offset
			nextEnd := nextStart + int64(reqs[j].size)
			gap := nextStart - batchEnd
			newEnd := batchEnd
			if nextEnd > newEnd {
				newEnd = nextEnd
			}
			if gap <= p.MaxGapBytes && newEnd-batchStart <= p.MaxChunkBytes {
				batchEnd = newEnd
				j++
			} else {
				break
			}
		}

		chunkLen := int(batchEnd - batchStart)
		if chunkLen == 0 {
			for k := i; k < j; k++ {
				assignSampleBuf(reqs[k], nil, videoBufs, audioBufs)
			}
			i = j
			continue
		}
		buf := make([]byte, chunkLen)
		if _, err := readFullAt(r, buf, batchStart); err != nil {
			return err
		}
		for k := i; k < j; k++ {
			rel := int(reqs[k].offset - batchStart)
			end := rel + reqs[k].size
			assignSampleBuf(reqs[k], buf[rel:end], videoBufs, audioBufs)
		}
		i = j
	}
	return nil
}

// ReadVideoSegmentWithPolicy extracts and normalizes video-only samples for seg
// using the caller-provided read coalescing policy.
func (idx *MultiAudioIndex) ReadVideoSegmentWithPolicy(r io.ReaderAt, seg SegmentSpec, policy CoalescePolicy) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if idx.VideoTrack == nil {
		return SegmentTrack{}, ErrFallback{Reason: "video_track_not_found"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4VideoSegmentWithPolicy(r, seg, policy)
	case "mkv":
		m := idx.mkv
		if m == nil || m.video == nil || len(m.cues) == 0 {
			return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return readMKVSingleTrackWithPolicy(m, idx.DurationMS, r, seg, m.video, nil, policy)
	default:
		return SegmentTrack{}, ErrFallback{Reason: "unknown_container"}
	}
}

// ReadAudioSegmentWithPolicy extracts and normalizes audio-only samples for
// audioPos using the caller-provided read coalescing policy.
func (idx *MultiAudioIndex) ReadAudioSegmentWithPolicy(r io.ReaderAt, audioPos int, seg SegmentSpec, policy CoalescePolicy) (SegmentTrack, error) {
	if idx == nil || r == nil {
		return SegmentTrack{}, ErrFallback{Reason: "nil_index_or_reader"}
	}
	if audioPos < 0 || audioPos >= len(idx.AudioTracks) {
		return SegmentTrack{}, ErrFallback{Reason: "audio_track_not_found"}
	}
	if !idx.AudioTracks[audioPos].CMAFMuxable {
		return SegmentTrack{}, ErrFallback{Reason: "audio_track_not_cmaf_muxable"}
	}
	switch idx.Container {
	case "mp4":
		return idx.readMP4AudioSegmentWithPolicy(r, audioPos, seg, policy)
	case "mkv":
		m := idx.mkv
		if m == nil || audioPos >= len(m.audios) || m.audios[audioPos] == nil || len(m.cues) == 0 {
			return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
		}
		return readMKVSingleTrackWithPolicy(m, idx.DurationMS, r, seg, nil, m.audios[audioPos], policy)
	default:
		return SegmentTrack{}, ErrFallback{Reason: "unknown_container"}
	}
}

// BuildVideoMediaSegmentWithPolicy reads and muxes a single video-only CMAF
// media segment (track_ID = 1) using policy for MP4 read coalescing and
// DefaultFragmentBudget() for bounded multi-fragment packaging.
func (idx *MultiAudioIndex) BuildVideoMediaSegmentWithPolicy(r io.ReaderAt, seq uint32, seg SegmentSpec, policy CoalescePolicy) ([]byte, error) {
	return idx.BuildVideoMediaSegmentWithBudget(r, seq, seg, policy, DefaultFragmentBudget())
}

// BuildAudioMediaSegmentWithPolicy reads and muxes a single audio-only CMAF
// media segment (track_ID = 1) using policy for MP4 read coalescing and
// DefaultFragmentBudget() for bounded multi-fragment packaging.
func (idx *MultiAudioIndex) BuildAudioMediaSegmentWithPolicy(r io.ReaderAt, audioPos int, seq uint32, seg SegmentSpec, policy CoalescePolicy) ([]byte, error) {
	return idx.BuildAudioMediaSegmentWithBudget(r, audioPos, seq, seg, policy, DefaultFragmentBudget())
}

func collectStreamedMediaSegment(stream func(emit func(frag []byte, meta FragmentMeta) error) (SegmentBuildResult, error)) ([]byte, error) {
	var out []byte
	_, err := stream(func(frag []byte, meta FragmentMeta) error {
		if out == nil && meta.SegmentEstimatedBytes > 0 {
			out = make([]byte, 0, int(meta.SegmentEstimatedBytes))
		}
		out = append(out, frag...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// BuildVideoMediaSegmentWithBudget reads and muxes a single video-only CMAF
// media segment (track_ID = 1) using policy for MP4 read coalescing and budget
// for bounded multi-fragment packaging.
func (idx *MultiAudioIndex) BuildVideoMediaSegmentWithBudget(r io.ReaderAt, seq uint32, seg SegmentSpec, policy CoalescePolicy, budget FragmentBudget) ([]byte, error) {
	return collectStreamedMediaSegment(func(emit func(frag []byte, meta FragmentMeta) error) (SegmentBuildResult, error) {
		return idx.StreamVideoMediaSegmentWithBudget(r, seq, seg, policy, budget, emit)
	})
}

// BuildAudioMediaSegmentWithBudget reads and muxes a single audio-only CMAF
// media segment (track_ID = 1) using policy for MP4 read coalescing and budget
// for bounded multi-fragment packaging.
func (idx *MultiAudioIndex) BuildAudioMediaSegmentWithBudget(r io.ReaderAt, audioPos int, seq uint32, seg SegmentSpec, policy CoalescePolicy, budget FragmentBudget) ([]byte, error) {
	return collectStreamedMediaSegment(func(emit func(frag []byte, meta FragmentMeta) error) (SegmentBuildResult, error) {
		return idx.StreamAudioMediaSegmentWithBudget(r, audioPos, seq, seg, policy, budget, emit)
	})
}

func (idx *MultiAudioIndex) readMP4VideoSegmentWithPolicy(r io.ReaderAt, seg SegmentSpec, policy CoalescePolicy) (SegmentTrack, error) {
	m := idx.mp4
	if m == nil || m.video == nil {
		return SegmentTrack{}, ErrFallback{Reason: "mp4_not_indexed"}
	}
	vStart, vEnd := selectMP4VideoRange(m.video, seg)
	vCount := vEnd - vStart
	if vCount <= 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}
	reqs, err := m.video.appendReadReqs(make([]sampleReadReq, 0, vCount), 0, vStart, vEnd, m.fileSize)
	if err != nil {
		return SegmentTrack{}, err
	}
	videoBufs := make([][]byte, vCount)
	if err := executeCoalescedReadsWithPolicy(r, reqs, videoBufs, nil, policy); err != nil {
		return SegmentTrack{}, err
	}
	return buildMP4SegmentTrack(m.video, 1, vStart, videoBufs, false)
}

func (idx *MultiAudioIndex) readMP4AudioSegmentWithPolicy(r io.ReaderAt, audioPos int, seg SegmentSpec, policy CoalescePolicy) (SegmentTrack, error) {
	m := idx.mp4
	if m == nil || audioPos < 0 || audioPos >= len(m.audios) || m.audios[audioPos] == nil {
		return SegmentTrack{}, ErrFallback{Reason: "mp4_not_indexed"}
	}
	audio := m.audios[audioPos]
	_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
	aStart, aEnd := selectMP4AudioRange(audio, winStartMS, winEndMS, isLastSeg)
	aCount := aEnd - aStart
	if aCount <= 0 {
		return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
	}
	reqs, err := audio.appendReadReqs(make([]sampleReadReq, 0, aCount), 1, aStart, aEnd, m.fileSize)
	if err != nil {
		return SegmentTrack{}, err
	}
	audioBufs := make([][]byte, aCount)
	if err := executeCoalescedReadsWithPolicy(r, reqs, nil, audioBufs, policy); err != nil {
		return SegmentTrack{}, err
	}
	return buildMP4SegmentTrack(audio, 1, aStart, audioBufs, true)
}

func (t *mp4TrackTable) sampleByteOffset(sampleIdx int) (int64, int64, bool) {
	if t == nil || sampleIdx < 0 || uint32(sampleIdx) >= t.sampleCount {
		return 0, 0, false
	}
	c := mp4ChunkCursor{tbl: t}
	off, sz, err := c.nextOffset(sampleIdx)
	if err != nil {
		return 0, 0, false
	}
	return off, int64(sz), true
}

// SegmentByteRange returns the approximate bounding container byte span
// [offset, offset+length) covering seg so callers can asynchronously prefetch
// seg N+1 into a block read-ahead cache.
func (idx *MultiAudioIndex) SegmentByteRange(seg SegmentSpec) (offset int64, length int64, ok bool) {
	if idx == nil {
		return 0, 0, false
	}
	switch idx.Container {
	case "mp4":
		m := idx.mp4
		if m == nil {
			return 0, 0, false
		}
		var (
			hasSpan bool
			minOff  int64
			maxEnd  int64
		)
		expand := func(off, sz int64) {
			if off < 0 || sz <= 0 {
				return
			}
			end := off + sz
			if !hasSpan {
				minOff, maxEnd, hasSpan = off, end, true
				return
			}
			if off < minOff {
				minOff = off
			}
			if end > maxEnd {
				maxEnd = end
			}
		}
		if m.video != nil {
			vStart, vEnd := selectMP4VideoRange(m.video, seg)
			if vEnd > vStart {
				if off, sz, ok := m.video.sampleByteOffset(vStart); ok {
					expand(off, sz)
				}
				if off, sz, ok := m.video.sampleByteOffset(vEnd - 1); ok {
					expand(off, sz)
				}
			}
		}
		if !hasSpan && len(m.audios) > 0 && m.audios[0] != nil {
			_, _, winStartMS, winEndMS, isLastSeg := resolveMP4SegmentWindow(m.video, seg, idx.DurationMS)
			aStart, aEnd := selectMP4AudioRange(m.audios[0], winStartMS, winEndMS, isLastSeg)
			if aEnd > aStart {
				if off, sz, ok := m.audios[0].sampleByteOffset(aStart); ok {
					expand(off, sz)
				}
				if off, sz, ok := m.audios[0].sampleByteOffset(aEnd - 1); ok {
					expand(off, sz)
				}
			}
		}
		if !hasSpan || maxEnd <= minOff {
			return 0, 0, false
		}
		return minOff, maxEnd - minOff, true

	case "mkv":
		m := idx.mkv
		if m == nil || len(m.cues) == 0 {
			return 0, 0, false
		}
		startCue := seg.StartCueIndex
		if startCue < 0 {
			startCue = 0
		}
		if startCue >= len(m.cues) {
			return 0, 0, false
		}
		endCue := seg.EndCueIndex
		if endCue <= startCue {
			endCue = startCue + 1
		}
		startOff := m.cues[startCue].ClusterOffset
		// Match readMKVSegmentTracks's +1 lookahead cue scan span so
		// BlockReadAheadCache.PrefetchRange warms every block the next
		// sequential MKV segment will read.
		endOff := m.segEndOffset
		if endCue+1 < len(m.cues) && m.cues[endCue+1].ClusterOffset > startOff {
			endOff = m.cues[endCue+1].ClusterOffset
		}
		if endOff <= startOff {
			return 0, 0, false
		}
		return startOff, endOff - startOff, true
	}
	return 0, 0, false
}

func assignSampleBuf(req sampleReadReq, data []byte, videoBufs, audioBufs [][]byte) {
	if req.trackRole == 0 {
		videoBufs[req.samplePos] = data
	} else {
		audioBufs[req.samplePos] = data
	}
}

func buildMP4SegmentTrack(tbl *mp4TrackTable, trackID uint32, start int, bufs [][]byte, isAudio bool) (SegmentTrack, error) {
	n := len(bufs)
	samples := make([]Sample, n)
	if n == 0 {
		return SegmentTrack{
			TrackID:             trackID,
			Codec:               tbl.cfg.Codec,
			Timescale:           tbl.cfg.Timescale,
			BaseMediaDecodeTime: 0,
			Samples:             samples,
		}, nil
	}

	end := start + n
	timing := newMP4TimingIter(tbl, start, end, isAudio, computeMP4SegEndRawDTS(tbl, start, end))
	for i, raw := range bufs {
		norm, err := NormalizeSample(tbl.cfg, raw)
		if err != nil {
			return SegmentTrack{}, err
		}
		dur, cts, isSync := timing.next()
		samples[i] = Sample{
			Data:      norm,
			Duration:  dur,
			CTSOffset: cts,
			IsSync:    isSync,
		}
	}
	return SegmentTrack{
		TrackID:             trackID,
		Codec:               tbl.cfg.Codec,
		Timescale:           tbl.cfg.Timescale,
		BaseMediaDecodeTime: timing.baseDTS,
		Samples:             samples,
	}, nil
}

func selectMP4VideoRange(video *mp4TrackTable, seg SegmentSpec) (int, int) {
	if video == nil || video.sampleCount == 0 {
		return 0, 0
	}
	var vStart, vEnd int
	if seg.EndVideoSample > seg.StartVideoSample {
		vStart = seg.StartVideoSample
		vEnd = seg.EndVideoSample
	} else {
		targetStartDTS := RescaleInt64(seg.StartMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
		vStart = video.sampleAtDTS(targetStartDTS)
		if seg.EndMS > seg.StartMS {
			targetEndDTS := RescaleInt64(seg.EndMS, int64(video.cfg.Timescale), MillisecondsPerSecond) - video.editShift
			vEnd = video.sampleAtDTS(targetEndDTS)
		} else {
			vEnd = int(video.sampleCount)
		}
	}
	if vStart < 0 {
		vStart = 0
	}
	if vEnd > int(video.sampleCount) {
		vEnd = int(video.sampleCount)
	}
	if vEnd < vStart {
		vEnd = vStart
	}
	return vStart, vEnd
}

func resolveMP4SegmentWindow(video *mp4TrackTable, seg SegmentSpec, durationMS int64) (vStart, vEnd int, winStartMS, winEndMS int64, isLastSeg bool) {
	winStartMS, winEndMS = seg.StartMS, seg.EndMS
	if video != nil && video.sampleCount > 0 {
		vStart, vEnd = selectMP4VideoRange(video, seg)
		if vEnd == int(video.sampleCount) {
			isLastSeg = true
		}
		if vEnd > vStart && winEndMS <= winStartMS {
			startPTS := video.dtsAt(vStart) + int64(video.ctsAt(vStart)) + video.editShift
			winStartMS = RescaleInt64(startPTS, MillisecondsPerSecond, int64(video.cfg.Timescale))
			if vEnd < int(video.sampleCount) {
				endPTS := video.dtsAt(vEnd) + int64(video.ctsAt(vEnd)) + video.editShift
				winEndMS = RescaleInt64(endPTS, MillisecondsPerSecond, int64(video.cfg.Timescale))
			} else {
				winEndMS = durationMS
			}
		}
	} else if seg.EndMS >= durationMS {
		isLastSeg = true
	}
	return vStart, vEnd, winStartMS, winEndMS, isLastSeg
}

func selectMP4AudioRange(audio *mp4TrackTable, winStartMS, winEndMS int64, isLastSeg bool) (int, int) {
	if audio.sampleCount == 0 {
		return 0, 0
	}
	ts := int64(audio.cfg.Timescale)
	approxStartDTS := RescaleInt64(winStartMS, ts, MillisecondsPerSecond) - audio.editShift
	start := audio.sampleAtDTS(approxStartDTS)
	for start > 0 {
		prevPTS := audio.dtsAt(start-1) + int64(audio.ctsAt(start-1)) + audio.editShift
		if prevPTS < 0 {
			break
		}
		if RescaleInt64(prevPTS, MillisecondsPerSecond, ts) >= winStartMS {
			start--
		} else {
			break
		}
	}
	for start < int(audio.sampleCount) {
		pts := audio.dtsAt(start) + int64(audio.ctsAt(start)) + audio.editShift
		if pts >= 0 && RescaleInt64(pts, MillisecondsPerSecond, ts) >= winStartMS {
			break
		}
		start++
	}
	if isLastSeg {
		return start, int(audio.sampleCount)
	}

	approxEndDTS := RescaleInt64(winEndMS, ts, MillisecondsPerSecond) - audio.editShift
	end := audio.sampleAtDTS(approxEndDTS)
	if end < start {
		end = start
	}
	for end > start {
		prevPTS := audio.dtsAt(end-1) + int64(audio.ctsAt(end-1)) + audio.editShift
		if RescaleInt64(prevPTS, MillisecondsPerSecond, ts) >= winEndMS {
			end--
		} else {
			break
		}
	}
	for end < int(audio.sampleCount) {
		pts := audio.dtsAt(end) + int64(audio.ctsAt(end)) + audio.editShift
		if RescaleInt64(pts, MillisecondsPerSecond, ts) >= winEndMS {
			break
		}
		end++
	}
	return start, end
}
