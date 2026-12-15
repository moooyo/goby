package cmaf

import (
	"io"
	"sort"
)

// MKVCueEntry is a single Matroska cue point pointing to a Cluster offset.
type MKVCueEntry struct {
	CueTime       int64 // in TimestampScale units
	TimeMS        int64 // in milliseconds
	ClusterOffset int64 // absolute file offset of Cluster element
}

type mkvTrackInfo struct {
	cfg             TrackConfig
	trackNumber     uint64
	defaultDurNs    uint64
	needFrameConfig bool
	codecID         string
	title           string
	cmafMuxable     bool
}

type mkvVideoSliceState int

const (
	mkvVideoBeforeStart mkvVideoSliceState = iota
	mkvVideoCollecting
	mkvVideoDone
)

type mkvSegmentScanBounds struct {
	startCue           int
	endCue             int
	isLastSeg          bool
	startClusterOffset int64
	endClusterOffset   int64
	scanStartCue       int
	scanEndOffset      int64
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

func resolveMKVSegmentScanBounds(m *mkvMultiAudioIndex, durationMS int64, seg SegmentSpec, hasAudio bool) mkvSegmentScanBounds {
	startCue := 0
	if seg.StartCueIndex > 0 && seg.StartCueIndex < len(m.cues) {
		startCue = seg.StartCueIndex
	} else if seg.StartCueIndex == 0 && seg.EndCueIndex > 0 {
		startCue = 0
	} else {
		pos := sort.Search(len(m.cues), func(i int) bool {
			return m.cues[i].TimeMS > seg.StartMS
		}) - 1
		if pos > 0 {
			startCue = pos
		}
	}

	isLastSeg := (seg.EndCueIndex > 0 && seg.EndCueIndex >= len(m.cues)) ||
		(seg.EndCueIndex == 0 && seg.EndMS >= durationMS)

	endCue := len(m.cues)
	if !isLastSeg {
		if seg.EndCueIndex > startCue && seg.EndCueIndex < len(m.cues) {
			endCue = seg.EndCueIndex
		} else {
			cand := sort.Search(len(m.cues), func(i int) bool {
				return m.cues[i].TimeMS >= seg.EndMS
			})
			if cand <= startCue && startCue+1 < len(m.cues) {
				cand = startCue + 1
			}
			if cand < len(m.cues) {
				endCue = cand
			} else {
				isLastSeg = true
			}
		}
	}

	startClusterOffset := m.cues[startCue].ClusterOffset
	endClusterOffset := m.segEndOffset
	if !isLastSeg && endCue < len(m.cues) {
		endClusterOffset = m.cues[endCue].ClusterOffset
	}

	scanStartCue := startCue
	if hasAudio && scanStartCue > 0 {
		scanStartCue--
	}

	scanEndOffset := m.segEndOffset
	if !isLastSeg && endCue+1 < len(m.cues) {
		scanEndOffset = m.cues[endCue+1].ClusterOffset
	}

	return mkvSegmentScanBounds{
		startCue:           startCue,
		endCue:             endCue,
		isLastSeg:          isLastSeg,
		startClusterOffset: startClusterOffset,
		endClusterOffset:   endClusterOffset,
		scanStartCue:       scanStartCue,
		scanEndOffset:      scanEndOffset,
	}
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
	onBlock := func(blk mkvDecodedBlockSpans, clusterTS int64, blockDur uint64, clusterOffset int64, spanBuf []byte, spanStart int64) (bool, error) {
		if err := collectMKVBlockFrameRefs(
			r, spanBuf, spanStart, m.timestampScale, video, audio, blk, clusterTS, blockDur, clusterOffset,
			bounds.startClusterOffset, bounds.endClusterOffset, seg, bounds.isLastSeg,
			&videoState, &videoRefs, &audioRefs,
		); err != nil {
			return false, err
		}
		return audio == nil && videoState == mkvVideoDone, nil
	}

	for cueIdx := bounds.scanStartCue; cueIdx < len(m.cues); cueIdx++ {
		spanStart := m.cues[cueIdx].ClusterOffset
		if spanStart >= bounds.scanEndOffset {
			break
		}
		spanEnd := m.segEndOffset
		if cueIdx+1 < len(m.cues) && m.cues[cueIdx+1].ClusterOffset > spanStart {
			spanEnd = m.cues[cueIdx+1].ClusterOffset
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

func readMKVSingleTrackWithPolicy(
	m *mkvMultiAudioIndex,
	durationMS int64,
	r io.ReaderAt,
	seg SegmentSpec,
	video, audio *mkvTrackInfo,
	policy CoalescePolicy,
) (SegmentTrack, error) {
	if m == nil || len(m.cues) == 0 {
		return SegmentTrack{}, ErrFallback{Reason: "mkv_not_indexed"}
	}
	bounds, videoRefs, audioRefs, err := scanMKVSegmentFrameRefs(m, durationMS, r, seg, video, audio)
	if err != nil {
		return SegmentTrack{}, err
	}
	if video != nil {
		if len(videoRefs) == 0 {
			return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
		}
		baseDTS, dur, cts, err := computeMKVVideoRefTimings(video, videoRefs, seg, bounds.isLastSeg, m.videoReorderShift)
		if err != nil {
			return SegmentTrack{}, err
		}
		return readSampleRefs(r, video.cfg, baseDTS, len(videoRefs), policy, func(i int) (int64, int, uint32, int32, bool) {
			return videoRefs[i].off, videoRefs[i].size, dur[i], cts[i], videoRefs[i].isKey
		})
	}
	if audio != nil {
		if len(audioRefs) == 0 {
			return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
		}
		baseDTS, dur := computeMKVAudioRefTimings(audio, audioRefs)
		return readSampleRefs(r, audio.cfg, baseDTS, len(audioRefs), policy, func(i int) (int64, int, uint32, int32, bool) {
			return audioRefs[i].off, audioRefs[i].size, dur[i], 0, true
		})
	}
	return SegmentTrack{}, ErrFallback{Reason: "segment_empty"}
}

func readSampleRefs(
	r io.ReaderAt,
	cfg TrackConfig,
	baseDTS uint64,
	count int,
	policy CoalescePolicy,
	getRef func(i int) (off int64, size int, dur uint32, cts int32, isSync bool),
) (SegmentTrack, error) {
	reqs := make([]sampleReadReq, count)
	for i := range count {
		off, sz, _, _, _ := getRef(i)
		reqs[i] = sampleReadReq{
			trackRole: 0,
			samplePos: i,
			offset:    off,
			size:      sz,
		}
	}
	rawBufs := make([][]byte, count)
	if err := executeCoalescedReadsWithPolicy(r, reqs, rawBufs, nil, policy); err != nil {
		return SegmentTrack{}, err
	}
	samples := make([]Sample, count)
	for i, raw := range rawBufs {
		norm, err := NormalizeSample(cfg, raw)
		if err != nil {
			return SegmentTrack{}, err
		}
		_, _, dur, cts, isSync := getRef(i)
		samples[i] = Sample{
			Data:      norm,
			Duration:  dur,
			CTSOffset: cts,
			IsSync:    isSync,
		}
	}
	return SegmentTrack{
		TrackID:             1,
		Codec:               cfg.Codec,
		Timescale:           cfg.Timescale,
		BaseMediaDecodeTime: baseDTS,
		Samples:             samples,
	}, nil
}

func collectMKVBlockFrameRefs(
	r io.ReaderAt,
	spanBuf []byte,
	spanStart int64,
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
		// Slice video by GOP / decode-order cluster boundaries rather than PTS
		// window filtering so open-GOP leading B-frames and boundary frames keep
		// their decode references intact.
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
			*videoOut = append(*videoOut, mkvVideoFrameRef{
				off:   sp.off,
				size:  sp.size,
				ptsMS: nsToMS(ptsNs),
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
				if spanBuf != nil {
					rel := int(sp.off - spanStart)
					copy(opusHdr[:want], spanBuf[rel:rel+want])
				} else if _, err := readFullAt(r, opusHdr[:want], sp.off); err != nil {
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

func inferMKVAudioFrameDurationNs(audio *mkvTrackInfo, blockDur, timestampScale uint64, numFrames int) int64 {
	if blockDur > 0 && numFrames > 0 {
		return int64(blockDur*timestampScale) / int64(numFrames)
	}
	if audio.defaultDurNs > 0 {
		return int64(audio.defaultDurNs)
	}
	sr := int64(audio.cfg.SampleRate)
	if sr <= 0 {
		sr = 48000
	}
	switch audio.cfg.Codec {
	case CodecAAC:
		return RescaleInt64(1024, 1_000_000_000, sr)
	case CodecOpus:
		return 20_000_000
	case CodecAC3, CodecEAC3:
		return RescaleInt64(1536, 1_000_000_000, sr)
	case CodecFLAC:
		return RescaleInt64(4096, 1_000_000_000, sr)
	default:
		return RescaleInt64(1024, 1_000_000_000, sr)
	}
}

func opusPacketDurationNs(pkt []byte) int64 {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	config := toc >> 3
	code := toc & 0x03

	var frameNs int64
	switch {
	case config < 12:
		switch config & 0x03 {
		case 0:
			frameNs = 10_000_000
		case 1:
			frameNs = 20_000_000
		case 2:
			frameNs = 40_000_000
		case 3:
			frameNs = 60_000_000
		}
	case config < 16:
		if (config & 0x01) == 0 {
			frameNs = 10_000_000
		} else {
			frameNs = 20_000_000
		}
	default:
		switch config & 0x03 {
		case 0:
			frameNs = 2_500_000
		case 1:
			frameNs = 5_000_000
		case 2:
			frameNs = 10_000_000
		case 3:
			frameNs = 20_000_000
		}
	}

	var frameCount int64
	switch code {
	case 0:
		frameCount = 1
	case 1, 2:
		frameCount = 2
	case 3:
		if len(pkt) < 2 {
			return 0
		}
		frameCount = int64(pkt[1] & 0x3F)
		if frameCount == 0 {
			return 0
		}
	}
	return frameNs * frameCount
}

// computeMKVGOPReorder ranks decode-order PTS values in a single GOP to compute
// raw monotonically sorted DTS values (optional dst), maximum B-frame reorder
// displacement in frames, and maximum DTS-minus-PTS shift in timescale units.
func computeMKVGOPReorder(pts []int64, rawDTSDst []int64) (maxReorder int, maxShift int64) {
	n := len(pts)
	ordered := true
	for i := 1; i < n; i++ {
		if pts[i] < pts[i-1] {
			ordered = false
			break
		}
	}
	if ordered {
		if rawDTSDst != nil {
			copy(rawDTSDst, pts)
		}
		return 0, 0
	}
	type ptsRank struct {
		pts     int64
		origIdx int
	}
	ranked := make([]ptsRank, n)
	for i, p := range pts {
		ranked[i] = ptsRank{pts: p, origIdx: i}
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].pts < ranked[j].pts })
	for r, pr := range ranked {
		disp := r - pr.origIdx
		if disp < 0 {
			disp = -disp
		}
		if disp > maxReorder {
			maxReorder = disp
		}
		d := ranked[r].pts
		if rawDTSDst != nil {
			rawDTSDst[r] = d
		}
		if d-pts[r] > maxShift {
			maxShift = d - pts[r]
		}
	}
	return maxReorder, maxShift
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

	// Use the global full-file reorder shift across every segment so segments with
	// varying B-frame pyramid depths share one consistent DTS shift and never produce
	// cross-segment tfdt overlaps.
	effectiveShift := max(globalReorderShift, segReorderShift)

	// Shift DTS earlier by effectiveShift so DTS <= PTS (CTS >= 0) holds for every
	// frame without negative trun composition offsets or edit lists, clamping near
	// zero only when a leading GOP's shifted DTS would become negative.
	dts := make([]int64, n)
	cts = make([]int32, n)
	for i := range n {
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
	shiftedEnd := RescaleInt64(seg.EndMS, vTS, MillisecondsPerSecond) - effectiveShift
	for i := range n {
		if i+1 < n && dts[i+1] > dts[i] {
			dur[i] = uint32(dts[i+1] - dts[i])
		} else if i == n-1 {
			switch {
			case !isLastSeg && shiftedEnd > dts[i] && (defaultDurTS == 0 || shiftedEnd-dts[i] <= int64(defaultDurTS)*2):
				dur[i] = uint32(shiftedEnd - dts[i])
			case defaultDurTS > 0:
				dur[i] = defaultDurTS
			case i > 0 && dur[i-1] > 0:
				dur[i] = dur[i-1]
			case effectiveShift > 0 && !isLastSeg && shiftedEnd > dts[i]:
				dur[i] = uint32(shiftedEnd - dts[i])
			default:
				dur[i] = 1
			}
		} else if defaultDurTS > 0 {
			dur[i] = defaultDurTS
		} else if i > 0 && dur[i-1] > 0 {
			dur[i] = dur[i-1]
		} else {
			dur[i] = 1
		}
	}

	base := max(int64(0), dts[0])
	return uint64(base), dur, cts, nil
}

func computeMKVAudioRefTimings(audio *mkvTrackInfo, frames []mkvAudioFrameRef) (baseDTS uint64, dur []uint32) {
	n := len(frames)
	aTS := int64(audio.cfg.Timescale)
	timestamps := make([]int64, n)
	for i, f := range frames {
		timestamps[i] = max(int64(0), RescaleInt64(f.ptsNs, aTS, 1_000_000_000))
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

func mkvTimeToMS(mkvTime int64, timestampScale uint64) int64 {
	return RescaleInt64(mkvTime, int64(timestampScale), 1_000_000)
}

func mkvTimeToTimescale(mkvTime int64, timestampScale uint64, timescale int64) int64 {
	return RescaleInt64(mkvTime*int64(timestampScale), timescale, 1_000_000_000)
}
