package cmaf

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

// BuildMediaSegment constructs a CMAF/fMP4 media segment containing styp
// (msdh/msix/cmfc), moof (mfhd + per-track traf/tfhd/tfdt v1/trun with exact
// data_offset), and a contiguous mdat box holding all track sample payloads.
// Tracks with only non-negative composition offsets emit trun v0 (unsigned CTO);
// tracks with any negative composition offset emit trun v1 (signed int32 CTO).
func BuildMediaSegment(seq uint32, tracks []SegmentTrack) ([]byte, error) {
	if len(tracks) == 0 {
		return nil, ErrFallback{Reason: "segment_no_tracks"}
	}

	active := make([]SegmentTrack, 0, len(tracks))
	totalDataBytes := 0
	totalSampleCount := 0
	for _, tr := range tracks {
		if len(tr.Samples) == 0 {
			continue
		}
		if tr.TrackID == 0 {
			return nil, ErrFallback{Reason: "segment_zero_track_id"}
		}
		if !tr.Codec.Valid() {
			return nil, ErrFallback{Reason: "segment_unsupported_codec"}
		}
		active = append(active, tr)
		totalSampleCount += len(tr.Samples)
		for _, s := range tr.Samples {
			totalDataBytes += len(s.Data)
		}
	}
	if len(active) == 0 {
		return nil, ErrFallback{Reason: "segment_empty"}
	}

	w := newBoxWriter(256 + totalSampleCount*16 + totalDataBytes)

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

	// mfhd
	mfhd := w.beginFullBox("mfhd", 0, 0)
	w.u32(seq)
	w.endBox(mfhd)

	dataOffsetPositions := make([]int, len(active))
	for i, tr := range active {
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
		w.u64(tr.BaseMediaDecodeTime)
		w.endBox(tfdt)

		hasCTO := false
		hasNegCTO := false
		hasLaterSync := false
		for idx, s := range tr.Samples {
			if s.CTSOffset != 0 {
				hasCTO = true
				if s.CTSOffset < 0 {
					hasNegCTO = true
				}
			}
			if idx > 0 && s.IsSync {
				hasLaterSync = true
			}
		}

		trunFlags := trunFlagDataOffsetPresent | trunFlagSampleDurationPresent | trunFlagSampleSizePresent
		useFirstSampleFlags := false
		usePerSampleFlags := false
		if tr.Codec.IsVideo() {
			if hasLaterSync {
				trunFlags |= trunFlagSampleFlagsPresent
				usePerSampleFlags = true
			} else if tr.Samples[0].IsSync {
				trunFlags |= trunFlagFirstSampleFlagsPresent
				useFirstSampleFlags = true
			}
		}
		if hasCTO {
			trunFlags |= trunFlagSampleCTOPresent
		}

		// Use trun v0 (unsigned CTO) when all composition offsets are non-negative,
		// and trun v1 (signed int32 CTO) only when a negative offset is present.
		trunVersion := uint8(0)
		if hasNegCTO {
			trunVersion = 1
		}
		trun := w.beginFullBox("trun", trunVersion, trunFlags)
		w.u32(uint32(len(tr.Samples)))
		dataOffsetPositions[i] = w.len()
		w.i32(0) // patched once mdat starts
		if useFirstSampleFlags {
			w.u32(sampleFlagSync)
		}
		for _, s := range tr.Samples {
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

	// mdat: contiguous sample payloads
	mdat := w.beginBox("mdat")
	for i, tr := range active {
		dataOffset := w.len() - moofStart
		w.patchI32(dataOffsetPositions[i], int32(dataOffset))
		for _, s := range tr.Samples {
			w.raw(s.Data)
		}
	}
	w.endBox(mdat)

	return w.bytes(), nil
}
