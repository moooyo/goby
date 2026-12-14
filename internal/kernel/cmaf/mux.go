package cmaf

import (
	"math"
	"math/bits"
)

const (
	// tfhd flags (ISO/IEC 14496-12 Section 8.8.7)
	tfhdFlagDefaultSampleFlagsPresent uint32 = 0x000020
	tfhdFlagDefaultBaseIsMoof         uint32 = 0x020000

	// trun flags (ISO/IEC 14496-12 Section 8.8.8)
	trunFlagDataOffsetPresent       uint32 = 0x000001
	trunFlagFirstSampleFlagsPresent uint32 = 0x000004
	trunFlagSampleDurationPresent   uint32 = 0x000100
	trunFlagSampleSizePresent       uint32 = 0x000200
	trunFlagSampleFlagsPresent      uint32 = 0x000400
	trunFlagSampleCTOPresent        uint32 = 0x000800

	// ISO/IEC 14496-12 Section 8.8.3.1 sample_flags
	// Sync/IDR: sample_depends_on=2 (does not depend on others), sample_is_non_sync_sample=0
	sampleFlagSync uint32 = 0x02000000
	// Non-sync: sample_depends_on=1 (depends on others), sample_is_non_sync_sample=1
	sampleFlagNonSync uint32 = 0x01010000

	// Exact ISO BMFF overhead constants for styp (msdh/msix/cmfc) and moof+mfhd.
	stypBoxSize           int64 = 28 // hdr(8) + major(4) + minor(4) + 3 compat brands(12)
	moofHeaderAndMFHDSize int64 = 24 // moof hdr(8) + mfhd fullbox(16)
	mdatHeaderSize        int64 = 8  // mdat hdr(8)
)

// BuildInitSegment constructs a deterministic CMAF/fMP4 initialization segment
// containing ftyp (iso5/iso6/mp41/cmfc) and moov (mvhd v1, per-track trak with
// empty stts/stsc/stsz/stco and zero edts/elst, plus mvex/trex).
func BuildInitSegment(tracks []TrackConfig) ([]byte, error) {
	if len(tracks) == 0 {
		return nil, ErrFallback{Reason: "init_no_tracks"}
	}

	resolved := make([]TrackConfig, len(tracks))
	usedIDs := make(map[uint32]bool, len(tracks))
	var maxTrackID uint32
	for i, tr := range tracks {
		if !tr.Codec.Valid() {
			return nil, ErrFallback{Reason: "init_unsupported_codec"}
		}
		if tr.Timescale == 0 {
			return nil, ErrFallback{Reason: "init_zero_timescale"}
		}
		if tr.TrackID == 0 {
			tr.TrackID = uint32(i + 1)
		}
		if usedIDs[tr.TrackID] {
			return nil, ErrFallback{Reason: "init_duplicate_track_id"}
		}
		usedIDs[tr.TrackID] = true
		if tr.TrackID > maxTrackID {
			maxTrackID = tr.TrackID
		}
		resolved[i] = tr
	}

	w := newBoxWriter(1024)

	// ftyp: iso5 / iso6 / mp41 / cmfc
	ftyp := w.beginBox("ftyp")
	w.fourCC("iso5")
	w.u32(0x00000200)
	w.fourCC("iso5")
	w.fourCC("iso6")
	w.fourCC("mp41")
	w.fourCC("cmfc")
	w.endBox(ftyp)

	// moov
	moov := w.beginBox("moov")

	// mvhd v1
	mvhd := w.beginFullBox("mvhd", 1, 0)
	w.u64(0)                 // creation_time
	w.u64(0)                 // modification_time
	w.u32(1000)              // movie timescale
	w.u64(0)                 // duration (0 for fragmented init)
	w.i32(0x00010000)        // rate = 1.0
	w.i16(0x0100)            // volume = 1.0
	w.zeros(10)              // reserved
	w.raw(identityMatrix[:]) // matrix
	w.zeros(24)              // pre_defined
	w.u32(maxTrackID + 1)    // next_track_ID
	w.endBox(mvhd)

	// per-track trak (zero edts/elst)
	for _, tr := range resolved {
		if err := writeInitTrak(w, tr); err != nil {
			return nil, err
		}
	}

	// mvex / trex
	mvex := w.beginBox("mvex")
	for _, tr := range resolved {
		trex := w.beginFullBox("trex", 0, 0)
		w.u32(tr.TrackID)
		w.u32(1) // default_sample_description_index
		w.u32(tr.DefaultSampleDuration)
		w.u32(tr.DefaultSampleSize)
		w.u32(0) // default_sample_flags
		w.endBox(trex)
	}
	w.endBox(mvex)

	w.endBox(moov)
	return w.bytes(), nil
}

func writeInitTrak(w *boxWriter, cfg TrackConfig) error {
	trak := w.beginBox("trak")

	// tkhd v1 (flags: 0x000003 = track_enabled | track_in_movie)
	tkhd := w.beginFullBox("tkhd", 1, 0x000003)
	w.u64(0) // creation_time
	w.u64(0) // modification_time
	w.u32(cfg.TrackID)
	w.u32(0)   // reserved
	w.u64(0)   // duration (0 for fragmented init)
	w.zeros(8) // reserved
	w.i16(0)   // layer
	w.i16(0)   // alternate_group
	if cfg.Codec.IsAudio() {
		w.i16(0x0100) // volume = 1.0
	} else {
		w.i16(0)
	}
	w.u16(0) // reserved
	w.raw(identityMatrix[:])
	if cfg.Codec.IsVideo() {
		w.u32(uint32(cfg.Width) << 16)
		w.u32(uint32(cfg.Height) << 16)
	} else {
		w.u32(0)
		w.u32(0)
	}
	w.endBox(tkhd)

	// mdia
	mdia := w.beginBox("mdia")

	// mdhd v1
	mdhd := w.beginFullBox("mdhd", 1, 0)
	w.u64(0) // creation_time
	w.u64(0) // modification_time
	w.u32(cfg.Timescale)
	w.u64(0) // duration
	w.u16(encodeISO639Lang(cfg.Language))
	w.u16(0) // pre_defined
	w.endBox(mdhd)

	// hdlr
	hdlr := w.beginFullBox("hdlr", 0, 0)
	w.u32(0) // pre_defined
	if cfg.Codec.IsVideo() {
		w.fourCC("vide")
		w.zeros(12)
		w.raw([]byte("VideoHandler\x00"))
	} else {
		w.fourCC("soun")
		w.zeros(12)
		w.raw([]byte("SoundHandler\x00"))
	}
	w.endBox(hdlr)

	// minf
	minf := w.beginBox("minf")

	if cfg.Codec.IsVideo() {
		vmhd := w.beginFullBox("vmhd", 0, 1)
		w.zeros(8) // graphicsmode(2) + opcolor(6)
		w.endBox(vmhd)
	} else {
		smhd := w.beginFullBox("smhd", 0, 0)
		w.zeros(4) // balance(2) + reserved(2)
		w.endBox(smhd)
	}

	// dinf -> dref -> url
	dinf := w.beginBox("dinf")
	dref := w.beginFullBox("dref", 0, 0)
	w.u32(1) // entry_count
	url := w.beginFullBox("url ", 0, 1)
	w.endBox(url)
	w.endBox(dref)
	w.endBox(dinf)

	// stbl
	stbl := w.beginBox("stbl")

	// stsd
	stsd := w.beginFullBox("stsd", 0, 0)
	w.u32(1) // entry_count
	if err := writeSampleEntry(w, cfg); err != nil {
		return err
	}
	w.endBox(stsd)

	// Empty stts, stsc, stsz, stco
	stts := w.beginFullBox("stts", 0, 0)
	w.u32(0)
	w.endBox(stts)

	stsc := w.beginFullBox("stsc", 0, 0)
	w.u32(0)
	w.endBox(stsc)

	stsz := w.beginFullBox("stsz", 0, 0)
	w.u32(0) // sample_size
	w.u32(0) // sample_count
	w.endBox(stsz)

	stco := w.beginFullBox("stco", 0, 0)
	w.u32(0)
	w.endBox(stco)

	w.endBox(stbl)
	w.endBox(minf)
	w.endBox(mdia)
	w.endBox(trak)
	return nil
}

// BuildMediaSegment constructs a bounded CMAF/fMP4 media segment using
// DefaultFragmentBudget() (32 MiB hard per-box cap, 8 MiB target fragment byte
// budget, 8s target fragment duration budget).
//
// Segments that fit within the budget emit a single styp + moof + mdat sequence.
// Larger or longer GOPs emit one leading styp followed by consecutive complete
// moof + mdat pairs on sample boundaries, preserving exact per-track decode
// times (tfdt v1), composition offsets (trun v0/v1), sample durations, monotonic
// sequence numbers (seq, seq+1, ...), and true sync flags without fabricating
// random-access claims on non-sync fragments or arbitrarily splitting samples.
func BuildMediaSegment(seq uint32, tracks []SegmentTrack) ([]byte, error) {
	return BuildMediaSegmentWithBudget(seq, tracks, DefaultFragmentBudget())
}

// BuildMediaSegmentWithBudget constructs a CMAF/fMP4 media segment bounded by
// budget, returning a single contiguous segment byte slice.
func BuildMediaSegmentWithBudget(seq uint32, tracks []SegmentTrack, budget FragmentBudget) ([]byte, error) {
	active, plan, result, err := planMediaSegmentFragments(seq, tracks, budget)
	if err != nil {
		return nil, err
	}

	w := newBoxWriter(result.TotalBytes)
	for _, pf := range plan {
		writeMediaFragment(w, active, pf)
	}
	return w.bytes(), nil
}

// BuildMediaSegmentFragments plans and emits bounded atomic CMAF fragments
// (styp+moof+mdat for fragment 0, moof+mdat for subsequent fragments) one at a
// time via emit without concatenating the entire segment in memory.
//
// All samples and per-box limits are validated before emit is invoked for the
// first fragment, so deterministic oversize errors emit zero partial fragments.
// Passing emit == nil performs validation and planning only and returns the
// SegmentBuildResult with zero sample payload allocation.
func BuildMediaSegmentFragments(
	seq uint32,
	tracks []SegmentTrack,
	budget FragmentBudget,
	emit func(frag []byte, meta FragmentMeta) error,
) (SegmentBuildResult, error) {
	active, plan, result, err := planMediaSegmentFragments(seq, tracks, budget)
	if err != nil {
		return SegmentBuildResult{}, err
	}
	if emit == nil {
		return result, nil
	}
	for _, pf := range plan {
		w := newBoxWriter(pf.meta.TotalBytes)
		writeMediaFragment(w, active, pf)
		if err := emit(w.bytes(), pf.meta); err != nil {
			return SegmentBuildResult{}, err
		}
	}
	return result, nil
}

type trackFragState struct {
	trackIdx      int
	start         int
	count         int
	baseDTS       uint64
	durationTicks uint64
	payloadBytes  int64
	firstIsSync   bool
	hasLaterSync  bool
	syncCount     int
	hasCTO        bool
	hasNegCTO     bool
}

func (st trackFragState) withSample(s Sample, isVideo bool) trackFragState {
	next := st
	isSync := s.IsSync
	if !isVideo {
		isSync = true
	}
	if next.count == 0 {
		next.firstIsSync = isSync
	} else if isSync {
		next.hasLaterSync = true
	}
	if isSync {
		next.syncCount++
	}
	if s.CTSOffset != 0 {
		next.hasCTO = true
		if s.CTSOffset < 0 {
			next.hasNegCTO = true
		}
	}
	next.count++
	next.durationTicks += uint64(s.Duration)
	next.payloadBytes += int64(len(s.Data))
	return next
}

func (st trackFragState) trunFlagsAndVersion(isVideo bool) (version uint8, flags uint32, useFirstSampleFlags, usePerSampleFlags, hasCTO bool) {
	flags = trunFlagDataOffsetPresent | trunFlagSampleDurationPresent | trunFlagSampleSizePresent
	if isVideo {
		if st.hasLaterSync {
			flags |= trunFlagSampleFlagsPresent
			usePerSampleFlags = true
		} else if st.count > 0 && st.firstIsSync {
			flags |= trunFlagFirstSampleFlagsPresent
			useFirstSampleFlags = true
		}
	}
	if st.hasCTO {
		flags |= trunFlagSampleCTOPresent
		hasCTO = true
	}
	if st.hasNegCTO {
		version = 1
	}
	return version, flags, useFirstSampleFlags, usePerSampleFlags, hasCTO
}

func (st trackFragState) trafSize(isVideo bool) int64 {
	if st.count == 0 {
		return 0
	}
	_, _, useFirst, usePer, hasCTO := st.trunFlagsAndVersion(isVideo)
	entrySize := int64(8) // duration(4) + size(4)
	if usePer {
		entrySize += 4
	}
	if hasCTO {
		entrySize += 4
	}
	trunSize := int64(20) // hdr(8) + ver/flags(4) + sample_count(4) + data_offset(4)
	if useFirst {
		trunSize += 4
	}
	trunSize += int64(st.count) * entrySize
	// traf hdr(8) + tfhd(20) + tfdt v1(20) + trunSize
	return 48 + trunSize
}

type plannedFragment struct {
	includeStyp bool
	seq         uint32
	tracks      []trackFragState
	meta        FragmentMeta
}

func u128Less(a, b, c, d uint64) bool {
	aHi, aLo := bits.Mul64(a, b)
	cHi, cLo := bits.Mul64(c, d)
	if aHi != cHi {
		return aHi < cHi
	}
	return aLo < cLo
}

func u128LessOrEqual(a, b, c, d uint64) bool {
	aHi, aLo := bits.Mul64(a, b)
	cHi, cLo := bits.Mul64(c, d)
	if aHi != cHi {
		return aHi < cHi
	}
	return aLo <= cLo
}

func exceedsDurationBudget(ticks uint64, timescale uint32, targetDurationMS int64) bool {
	if targetDurationMS <= 0 || timescale == 0 {
		return false
	}
	return !u128LessOrEqual(ticks, uint64(MillisecondsPerSecond), uint64(targetDurationMS), uint64(timescale))
}

func planMediaSegmentFragments(
	seq uint32,
	tracks []SegmentTrack,
	budget FragmentBudget,
) ([]SegmentTrack, []plannedFragment, SegmentBuildResult, error) {
	b, err := budget.normalized()
	if err != nil {
		return nil, nil, SegmentBuildResult{}, err
	}
	if len(tracks) == 0 {
		return nil, nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_no_tracks"}
	}

	active := make([]SegmentTrack, 0, len(tracks))
	remainingSamples := 0
	for _, tr := range tracks {
		if len(tr.Samples) == 0 {
			continue
		}
		if tr.TrackID == 0 {
			return nil, nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_zero_track_id"}
		}
		if !tr.Codec.Valid() {
			return nil, nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_unsupported_codec"}
		}
		active = append(active, tr)
		remainingSamples += len(tr.Samples)
	}
	if len(active) == 0 {
		return nil, nil, SegmentBuildResult{}, ErrFallback{Reason: "segment_empty"}
	}

	if stypBoxSize > b.MaxBoxBytes {
		return nil, nil, SegmentBuildResult{}, ErrOversizedSample{
			TrackID:     active[0].TrackID,
			SampleIndex: 0,
			SampleBytes: len(active[0].Samples[0].Data),
			BoxType:     "styp",
			BoxBytes:    stypBoxSize,
			MaxBoxBytes: b.MaxBoxBytes,
		}
	}

	// Upfront per-sample hard mdat cap check so deterministic oversize fails
	// immediately on the first offending track/sample with zero partial output.
	for _, tr := range active {
		for sIdx, s := range tr.Samples {
			mdatSingle := mdatHeaderSize + int64(len(s.Data))
			if mdatSingle > b.MaxBoxBytes {
				return nil, nil, SegmentBuildResult{}, ErrOversizedSample{
					TrackID:     tr.TrackID,
					SampleIndex: sIdx,
					SampleBytes: len(s.Data),
					BoxType:     "mdat",
					BoxBytes:    mdatSingle,
					MaxBoxBytes: b.MaxBoxBytes,
				}
			}
		}
	}

	// Choose primary track (first video track if present, otherwise track 0) so
	// multi-track fragments align secondary audio slices to video decode time.
	primaryIdx := 0
	for i, tr := range active {
		if tr.Codec.IsVideo() {
			primaryIdx = i
			break
		}
	}

	cursors := make([]int, len(active))
	curDTS := make([]uint64, len(active))
	for i, tr := range active {
		curDTS[i] = tr.BaseMediaDecodeTime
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

		states := make([]trackFragState, len(active))
		for i := range active {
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
			tr := active[ti]
			sIdx := cursors[ti]
			s := tr.Samples[sIdx]
			isVideo := tr.Codec.IsVideo()

			oldTraf := states[ti].trafSize(isVideo)
			nextState := states[ti].withSample(s, isVideo)
			newTraf := nextState.trafSize(isVideo)
			newMoof := moofHeaderAndMFHDSize + fragMoofTrafSum - oldTraf + newTraf
			newMdat := mdatHeaderSize + fragMdatPayload + int64(len(s.Data))
			newTotal := prefixBytes + newMoof + newMdat

			if newMoof > b.MaxBoxBytes {
				if fragSampleCount == 0 {
					return false, ErrOversizedSample{
						TrackID:     tr.TrackID,
						SampleIndex: sIdx,
						SampleBytes: len(s.Data),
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
						TrackID:     tr.TrackID,
						SampleIndex: sIdx,
						SampleBytes: len(s.Data),
						BoxType:     "mdat",
						BoxBytes:    newMdat,
						MaxBoxBytes: b.MaxBoxBytes,
					}
				}
				return false, nil
			}
			// trun.data_offset is a signed 32-bit integer relative to moofStart.
			if newMoof+newMdat > math.MaxInt32 {
				if fragSampleCount == 0 {
					return false, ErrOversizedSample{
						TrackID:     tr.TrackID,
						SampleIndex: sIdx,
						SampleBytes: len(s.Data),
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
				if exceedsDurationBudget(nextState.durationTicks, tr.Timescale, b.TargetDurationMS) {
					return false, nil
				}
			}

			states[ti] = nextState
			fragMoofTrafSum = fragMoofTrafSum - oldTraf + newTraf
			fragMdatPayload += int64(len(s.Data))
			fragSampleCount++
			cursors[ti]++
			curDTS[ti] += uint64(s.Duration)
			remainingSamples--
			return true, nil
		}

		leadIdx := primaryIdx
		if cursors[leadIdx] >= len(active[leadIdx].Samples) {
			for i := range active {
				if cursors[i] < len(active[i].Samples) {
					leadIdx = i
					break
				}
			}
		}

		for cursors[leadIdx] < len(active[leadIdx].Samples) {
			added, addErr := tryAddSample(leadIdx)
			if addErr != nil {
				return nil, nil, SegmentBuildResult{}, addErr
			}
			if !added {
				break
			}

			if len(active) > 1 && leadIdx == primaryIdx {
				prim := active[primaryIdx]
				primDone := cursors[primaryIdx] >= len(prim.Samples)
				primEndDTS := curDTS[primaryIdx]
				for j := range active {
					if j == primaryIdx {
						continue
					}
					sec := active[j]
					for cursors[j] < len(sec.Samples) {
						if !primDone {
							if prim.Timescale > 0 && sec.Timescale > 0 {
								if !u128Less(curDTS[j], uint64(prim.Timescale), primEndDTS, uint64(sec.Timescale)) {
									break
								}
							} else {
								if !u128Less(uint64(cursors[j]), uint64(len(prim.Samples)), uint64(cursors[primaryIdx]), uint64(len(sec.Samples))) {
									break
								}
							}
						}
						secAdded, secErr := tryAddSample(j)
						if secErr != nil {
							return nil, nil, SegmentBuildResult{}, secErr
						}
						if !secAdded {
							break
						}
					}
				}
			}
		}

		fragTracks := make([]trackFragState, 0, len(active))
		trackMetas := make([]FragmentTrackMeta, 0, len(active))
		startsWithSync := true
		for i, st := range states {
			if st.count == 0 {
				continue
			}
			tr := active[i]
			fragTracks = append(fragTracks, st)
			trackMetas = append(trackMetas, FragmentTrackMeta{
				TrackID:             tr.TrackID,
				Codec:               tr.Codec,
				Timescale:           tr.Timescale,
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

	result := SegmentBuildResult{
		FragmentCount:      len(planned),
		TotalBytes:         int(totalSegBytes),
		MaxBoxBytesUsed:    int(maxBoxBytesUsed),
		NextSequenceNumber: seq + uint32(len(planned)),
		Fragments:          metas,
	}
	return active, planned, result, nil
}

func writeMediaFragment(w *boxWriter, active []SegmentTrack, pf plannedFragment) {
	if pf.includeStyp {
		// styp: msdh / msix / cmfc
		styp := w.beginBox("styp")
		w.fourCC("msdh")
		w.u32(0)
		w.fourCC("msdh")
		w.fourCC("msix")
		w.fourCC("cmfc")
		w.endBox(styp)
	}

	// moof
	moofStart := w.beginBox("moof")

	// mfhd
	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(pf.seq)
	w.endBox(mfhd)

	dataOffsetPositions := make([]int, len(pf.tracks))
	for i, st := range pf.tracks {
		tr := active[st.trackIdx]
		samples := tr.Samples[st.start : st.start+st.count]

		traf := w.beginBox("traf")

		// tfhd: default-base-is-moof | default-sample-flags-present
		tfhd := w.beginFullBox("tfhd", 0, tfhdFlagDefaultBaseIsMoof|tfhdFlagDefaultSampleFlagsPresent)
		w.u32(tr.TrackID)
		if tr.Codec.IsVideo() {
			w.u32(sampleFlagNonSync)
		} else {
			w.u32(sampleFlagSync)
		}
		w.endBox(tfhd)

		// tfdt v1 (64-bit baseMediaDecodeTime)
		tfdt := w.beginFullBox("tfdt", 1, 0)
		w.u64(st.baseDTS)
		w.endBox(tfdt)

		// Use trun v0 (unsigned CTO) when all composition offsets in this fragment
		// are non-negative, and trun v1 (signed int32 CTO) only when negative CTO is present.
		trunVersion, trunFlags, useFirstSampleFlags, usePerSampleFlags, hasCTO := st.trunFlagsAndVersion(tr.Codec.IsVideo())

		trun := w.beginFullBox("trun", trunVersion, trunFlags)
		w.u32(uint32(len(samples)))
		dataOffsetPositions[i] = w.len()
		w.i32(0) // patched once mdat starts
		if useFirstSampleFlags {
			w.u32(sampleFlagSync)
		}
		for _, s := range samples {
			w.u32(s.Duration)
			w.u32(uint32(len(s.Data)))
			if usePerSampleFlags {
				if s.IsSync {
					w.u32(sampleFlagSync)
				} else {
					w.u32(sampleFlagNonSync)
				}
			}
			if hasCTO {
				if trunVersion == 0 {
					w.u32(uint32(s.CTSOffset))
				} else {
					w.i32(s.CTSOffset)
				}
			}
		}
		w.endBox(trun)

		w.endBox(traf)
	}

	w.endBox(moofStart)

	// mdat: contiguous sample payloads for this fragment
	mdat := w.beginBox("mdat")
	for i, st := range pf.tracks {
		tr := active[st.trackIdx]
		samples := tr.Samples[st.start : st.start+st.count]
		dataOffset := w.len() - moofStart
		w.patchI32(dataOffsetPositions[i], int32(dataOffset))
		for _, s := range samples {
			w.raw(s.Data)
		}
	}
	w.endBox(mdat)
}
