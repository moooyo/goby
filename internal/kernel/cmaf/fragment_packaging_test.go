package cmaf_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

const (
	testSampleFlagSync         uint32 = 0x02000000
	testSampleFlagNonSync      uint32 = 0x01010000
	testTrunFlagSampleFlagsPre uint32 = 0x000400
)

type decodedFragmentTrack struct {
	trackID             uint32
	defaultSampleFlags  uint32
	baseMediaDecodeTime uint64
	trunVersion         uint8
	trunFlags           uint32
	samples             []cmaf.Sample
}

type decodedMediaFragment struct {
	hasStyp  bool
	seq      uint32
	moofSize int
	mdatSize int
	tracks   []decodedFragmentTrack
}

// decodeCMAFMediaSegment parses every top-level box in a CMAF media segment
// (styp + one or more moof+mdat pairs) and reconstructs each fragment's exact
// sequence number, per-track tfdt, sample durations, CTS offsets, sync flags,
// and sample payloads referenced via trun.data_offset relative to moofStart.
func decodeCMAFMediaSegment(t *testing.T, segBytes []byte, maxBoxBytes int) []decodedMediaFragment {
	t.Helper()
	top := parseBoxTree(t, segBytes)
	if len(top) < 3 {
		t.Fatalf("expected at least 3 top-level boxes (styp+moof+mdat), got %d", len(top))
	}
	if top[0].typ != "styp" {
		t.Fatalf("expected leading styp box, got %q", top[0].typ)
	}
	if maxBoxBytes > 0 && top[0].size > maxBoxBytes {
		t.Fatalf("styp size %d exceeds maxBoxBytes %d", top[0].size, maxBoxBytes)
	}
	if (len(top)-1)%2 != 0 {
		t.Fatalf("expected styp followed by moof+mdat pairs, got %d top-level boxes", len(top))
	}

	frags := make([]decodedMediaFragment, 0, (len(top)-1)/2)
	for i := 1; i < len(top); i += 2 {
		moof := top[i]
		mdat := top[i+1]
		if moof.typ != "moof" || mdat.typ != "mdat" {
			t.Fatalf("fragment %d expected moof+mdat, got %q+%q", len(frags), moof.typ, mdat.typ)
		}
		if maxBoxBytes > 0 {
			if moof.size > maxBoxBytes {
				t.Fatalf("fragment %d moof size %d exceeds maxBoxBytes %d", len(frags), moof.size, maxBoxBytes)
			}
			if mdat.size > maxBoxBytes {
				t.Fatalf("fragment %d mdat size %d exceeds maxBoxBytes %d", len(frags), mdat.size, maxBoxBytes)
			}
		}

		mfhd := findBox(moof.children, "mfhd")
		if mfhd == nil || len(mfhd.payload) < 8 {
			t.Fatalf("fragment %d missing valid mfhd", len(frags))
		}
		seq := binary.BigEndian.Uint32(mfhd.payload[4:8])

		trafs := findAllBoxes(moof.children, "traf")
		if len(trafs) == 0 {
			t.Fatalf("fragment %d moof has 0 traf boxes", len(frags))
		}

		df := decodedMediaFragment{
			hasStyp:  i == 1,
			seq:      seq,
			moofSize: moof.size,
			mdatSize: mdat.size,
			tracks:   make([]decodedFragmentTrack, 0, len(trafs)),
		}

		for _, traf := range trafs {
			tfhd := findBox(traf.children, "tfhd")
			tfdt := findBox(traf.children, "tfdt")
			trun := findBox(traf.children, "trun")
			if tfhd == nil || tfdt == nil || trun == nil {
				t.Fatalf("fragment %d traf missing tfhd/tfdt/trun", len(frags))
			}

			tfhdFlags := uint32(tfhd.payload[1])<<16 | uint32(tfhd.payload[2])<<8 | uint32(tfhd.payload[3])
			if tfhdFlags&tfhdFlagDefaultBaseIsMoof == 0 {
				t.Fatalf("fragment %d tfhd missing default-base-is-moof flag (0x%X)", len(frags), tfhdFlags)
			}
			trackID := binary.BigEndian.Uint32(tfhd.payload[4:8])
			defaultFlags := binary.BigEndian.Uint32(tfhd.payload[8:12])

			if tfdt.payload[0] != 1 || len(tfdt.payload) < 12 {
				t.Fatalf("fragment %d expected tfdt v1, got v%d len=%d", len(frags), tfdt.payload[0], len(tfdt.payload))
			}
			baseDTS := binary.BigEndian.Uint64(tfdt.payload[4:12])

			trunVer := trun.payload[0]
			trunFlags := uint32(trun.payload[1])<<16 | uint32(trun.payload[2])<<8 | uint32(trun.payload[3])
			sampleCount := int(binary.BigEndian.Uint32(trun.payload[4:8]))
			pos := 8
			if trunFlags&trunFlagDataOffsetPresent == 0 {
				t.Fatalf("fragment %d trun missing data_offset", len(frags))
			}
			dataOff := int(int32(binary.BigEndian.Uint32(trun.payload[pos : pos+4])))
			pos += 4

			var firstFlags uint32
			hasFirstFlags := trunFlags&trunFlagFirstSampleFlagsPresent != 0
			if hasFirstFlags {
				firstFlags = binary.BigEndian.Uint32(trun.payload[pos : pos+4])
				pos += 4
			}

			hasDur := trunFlags&trunFlagSampleDurationPresent != 0
			hasSize := trunFlags&trunFlagSampleSizePresent != 0
			hasSampleFlags := trunFlags&testTrunFlagSampleFlagsPre != 0
			hasCTO := trunFlags&trunFlagSampleCTOPresent != 0

			mdatPayloadStart := mdat.offset + 8
			mdatPayloadEnd := mdat.offset + mdat.size
			curOff := moof.offset + dataOff
			if curOff < mdatPayloadStart || curOff > mdatPayloadEnd {
				t.Fatalf("fragment %d track %d data_offset %d lands outside mdat [%d,%d]",
					len(frags), trackID, curOff, mdatPayloadStart, mdatPayloadEnd)
			}

			samples := make([]cmaf.Sample, sampleCount)
			for sIdx := 0; sIdx < sampleCount; sIdx++ {
				var dur, sz uint32
				if hasDur {
					dur = binary.BigEndian.Uint32(trun.payload[pos : pos+4])
					pos += 4
				}
				if hasSize {
					sz = binary.BigEndian.Uint32(trun.payload[pos : pos+4])
					pos += 4
				}
				flags := defaultFlags
				if hasSampleFlags {
					flags = binary.BigEndian.Uint32(trun.payload[pos : pos+4])
					pos += 4
				} else if sIdx == 0 && hasFirstFlags {
					flags = firstFlags
				}
				var cto int32
				if hasCTO {
					rawCTO := binary.BigEndian.Uint32(trun.payload[pos : pos+4])
					pos += 4
					if trunVer == 0 && rawCTO > math.MaxInt32 {
						t.Fatalf("fragment %d trun v0 CTO overflow: %d", len(frags), rawCTO)
					}
					cto = int32(rawCTO)
				}

				endOff := curOff + int(sz)
				if endOff > mdatPayloadEnd {
					t.Fatalf("fragment %d sample %d payload [%d,%d) exceeds mdat end %d",
						len(frags), sIdx, curOff, endOff, mdatPayloadEnd)
				}
				// ISO/IEC 14496-12 8.8.3.1: sample_is_non_sync_sample is bit 16 (0x00010000).
				isSync := (flags & 0x00010000) == 0
				samples[sIdx] = cmaf.Sample{
					Data:      segBytes[curOff:endOff],
					Duration:  dur,
					CTSOffset: cto,
					IsSync:    isSync,
				}
				curOff = endOff
			}
			if pos != len(trun.payload) {
				t.Fatalf("fragment %d trun trailing bytes: pos=%d len=%d", len(frags), pos, len(trun.payload))
			}

			df.tracks = append(df.tracks, decodedFragmentTrack{
				trackID:             trackID,
				defaultSampleFlags:  defaultFlags,
				baseMediaDecodeTime: baseDTS,
				trunVersion:         trunVer,
				trunFlags:           trunFlags,
				samples:             samples,
			})
		}
		frags = append(frags, df)
	}
	return frags
}

// webCmafFramerMirror mirrors web/player/src/lib/mediaframe/cmafFramer.ts
// (32 MiB per-box cap, grouping leading styp/sidx + moof + mdat into atomic
// SourceBuffer.appendBuffer fragments, rejecting unbounded or truncated boxes).
type webCmafFramerMirror struct {
	buf       []byte
	fragStart int
	scanPos   int
	sawMoof   bool
}

func (f *webCmafFramerMirror) push(chunk []byte) ([][]byte, error) {
	if len(chunk) > 0 {
		f.buf = append(f.buf, chunk...)
	}
	var out [][]byte
	for len(f.buf)-f.scanPos >= 8 {
		size32 := binary.BigEndian.Uint32(f.buf[f.scanPos : f.scanPos+4])
		boxType := string(f.buf[f.scanPos+4 : f.scanPos+8])

		var boxSize int64
		switch {
		case size32 == 1:
			if len(f.buf)-f.scanPos < 16 {
				goto compact
			}
			boxSize = int64(binary.BigEndian.Uint64(f.buf[f.scanPos+8 : f.scanPos+16]))
			if boxSize < 16 {
				return nil, fmt.Errorf("invalid 64-bit box size %d", boxSize)
			}
		case size32 == 0:
			return nil, errors.New("unsupported unbounded box (size=0)")
		case size32 < 8:
			return nil, fmt.Errorf("invalid box size %d", size32)
		default:
			boxSize = int64(size32)
		}

		if boxSize > cmaf.MaxBrowserBoxBytes {
			return nil, fmt.Errorf("box %q size %d exceeds %d cap", boxType, boxSize, cmaf.MaxBrowserBoxBytes)
		}
		if int64(len(f.buf)-f.scanPos) < boxSize {
			break
		}

		boxEnd := f.scanPos + int(boxSize)
		if boxType == "moof" {
			if f.sawMoof && f.scanPos > f.fragStart {
				out = append(out, append([]byte(nil), f.buf[f.fragStart:f.scanPos]...))
				f.fragStart = f.scanPos
			}
			f.scanPos = boxEnd
			f.sawMoof = true
		} else if boxType == "mdat" && f.sawMoof {
			f.scanPos = boxEnd
			out = append(out, append([]byte(nil), f.buf[f.fragStart:f.scanPos]...))
			f.fragStart = f.scanPos
			f.sawMoof = false
		} else {
			f.scanPos = boxEnd
		}
	}

compact:
	if f.fragStart == len(f.buf) {
		f.buf = f.buf[:0]
		f.fragStart = 0
		f.scanPos = 0
	} else if f.fragStart > 0 && f.fragStart >= cap(f.buf)/2 {
		rem := copy(f.buf, f.buf[f.fragStart:])
		f.buf = f.buf[:rem]
		f.scanPos -= f.fragStart
		f.fragStart = 0
	}
	return out, nil
}

func (f *webCmafFramerMirror) finish() ([][]byte, error) {
	if len(f.buf) > f.scanPos {
		return nil, fmt.Errorf("truncated box (%d trailing bytes)", len(f.buf)-f.scanPos)
	}
	if f.sawMoof {
		return nil, errors.New("truncated fragment: moof without mdat")
	}
	if f.scanPos <= f.fragStart {
		return nil, nil
	}
	trailing := append([]byte(nil), f.buf[f.fragStart:f.scanPos]...)
	f.buf = f.buf[:0]
	f.fragStart = 0
	f.scanPos = 0
	return [][]byte{trailing}, nil
}

func makeStampedAVCCSample(size int, isIDR bool, idx int) []byte {
	if size < 8 {
		size = 8
	}
	buf := make([]byte, size)
	nalLen := uint32(size - 4)
	binary.BigEndian.PutUint32(buf[0:4], nalLen)
	if isIDR {
		buf[4] = 0x65 // H.264 IDR
	} else {
		buf[4] = 0x41 // H.264 non-IDR slice
	}
	buf[5] = byte(idx >> 8)
	buf[6] = byte(idx)
	buf[size-1] = byte(idx ^ 0xA5)
	return buf
}

// TestG3E6SingleKeyframeLongGOPBoundedMultiFragment reproduces RFC v6.0 E6:
// an 8s, 36 Mbps, single-keyframe GOP (36,000,000 payload bytes -> single mdat
// would be 36,000,008 bytes > 32 MiB browser cap). Under the default remux path
// (BuildSingleTrackMediaSegment), it must package into multiple bounded
// moof+mdat fragments (<= 8 MiB target, strictly <= 32 MiB per box), preserving
// exact GOP decode/presentation ticks, B-frame CTOs, payloads, monotonic
// sequence numbers, and zero false random-access claims on continuation fragments.
func TestG3E6SingleKeyframeLongGOPBoundedMultiFragment(t *testing.T) {
	const (
		frameCount = 240     // 8s @ 30fps
		frameSize  = 150_000 // 36 Mbps => 36,000,000 bytes (> 32 MiB)
		timescale  = 90_000
		frameDur   = 3_000
		baseDTS    = uint64(180_000) // starts at 2.0s
	)

	ctoPattern := []int32{0, 6000, -3000, 0}
	origSamples := make([]cmaf.Sample, frameCount)
	for i := 0; i < frameCount; i++ {
		isSync := i == 0
		origSamples[i] = cmaf.Sample{
			Data:      makeStampedAVCCSample(frameSize, isSync, i),
			Duration:  frameDur,
			CTSOffset: ctoPattern[i%len(ctoPattern)],
			IsSync:    isSync,
		}
	}

	track := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		Timescale:           timescale,
		BaseMediaDecodeTime: baseDTS,
		Samples:             origSamples,
	}

	segBytes, err := cmaf.BuildSingleTrackMediaSegment(1, track)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegment(E6): %v", err)
	}

	frags := decodeCMAFMediaSegment(t, segBytes, int(cmaf.MaxBrowserBoxBytes))
	if len(frags) < 4 {
		t.Fatalf("expected E6 36 MB GOP to split into >= 4 bounded fragments, got %d", len(frags))
	}

	// Verify streaming fragment API produces identical fragments and exact metadata.
	var streamed [][]byte
	res, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, track, cmaf.DefaultFragmentBudget(), func(frag []byte, meta cmaf.FragmentMeta) error {
		streamed = append(streamed, frag)
		if len(frag) != meta.TotalBytes {
			t.Fatalf("frag %d len=%d != meta.TotalBytes=%d", meta.Index, len(frag), meta.TotalBytes)
		}
		if int64(meta.TotalBytes) > cmaf.DefaultFragmentTargetBytes {
			t.Fatalf("frag %d TotalBytes=%d exceeds default target %d", meta.Index, meta.TotalBytes, cmaf.DefaultFragmentTargetBytes)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentFragments(E6): %v", err)
	}
	if res.FragmentCount != len(frags) || len(streamed) != len(frags) {
		t.Fatalf("fragment count mismatch: res=%d streamed=%d decoded=%d", res.FragmentCount, len(streamed), len(frags))
	}
	if res.NextSequenceNumber != 1+uint32(len(frags)) {
		t.Fatalf("NextSequenceNumber = %d, want %d", res.NextSequenceNumber, 1+uint32(len(frags)))
	}
	if !bytes.Equal(bytes.Join(streamed, nil), segBytes) {
		t.Fatal("concatenated streamed fragments differ from BuildSingleTrackMediaSegment")
	}

	// Verify every decoded fragment's sequence, tfdt continuity, sync flags, and exact samples.
	reconstructed := make([]cmaf.Sample, 0, frameCount)
	wantDTS := baseDTS
	for i, f := range frags {
		if f.seq != uint32(1+i) {
			t.Fatalf("fragment %d seq=%d, want %d", i, f.seq, 1+i)
		}
		if len(f.tracks) != 1 {
			t.Fatalf("fragment %d expected 1 track, got %d", i, len(f.tracks))
		}
		ft := f.tracks[0]
		if ft.trackID != 1 {
			t.Fatalf("fragment %d trackID=%d, want 1", i, ft.trackID)
		}
		if ft.baseMediaDecodeTime != wantDTS {
			t.Fatalf("fragment %d tfdt=%d, want %d", i, ft.baseMediaDecodeTime, wantDTS)
		}
		if ft.defaultSampleFlags != testSampleFlagNonSync {
			t.Fatalf("fragment %d tfhd default_sample_flags=0x%X, want non-sync 0x%X", i, ft.defaultSampleFlags, testSampleFlagNonSync)
		}

		meta := res.Fragments[i]
		if meta.MoofBytes != f.moofSize || meta.MdatBytes != f.mdatSize {
			t.Fatalf("fragment %d meta box sizes (%d/%d) != actual (%d/%d)",
				i, meta.MoofBytes, meta.MdatBytes, f.moofSize, f.mdatSize)
		}

		if i == 0 {
			if !meta.StartsWithSync {
				t.Fatal("fragment 0 must report StartsWithSync=true for IDR start")
			}
			if ft.trunFlags&trunFlagFirstSampleFlagsPresent == 0 {
				t.Fatalf("fragment 0 expected first_sample_flags_present, got 0x%X", ft.trunFlags)
			}
		} else {
			if meta.StartsWithSync {
				t.Fatalf("fragment %d must NOT claim StartsWithSync=true inside a single-keyframe GOP", i)
			}
			if ft.trunFlags&(trunFlagFirstSampleFlagsPresent|testTrunFlagSampleFlagsPre) != 0 {
				t.Fatalf("continuation fragment %d must not emit sync flag overrides, got trunFlags=0x%X", i, ft.trunFlags)
			}
		}

		for _, s := range ft.samples {
			wantDTS += uint64(s.Duration)
			reconstructed = append(reconstructed, s)
		}
	}

	if len(reconstructed) != frameCount {
		t.Fatalf("reconstructed %d samples, want %d", len(reconstructed), frameCount)
	}
	for i, got := range reconstructed {
		want := origSamples[i]
		if got.Duration != want.Duration || got.CTSOffset != want.CTSOffset || got.IsSync != want.IsSync {
			t.Fatalf("sample %d metadata mismatch: got(dur=%d cto=%d sync=%v) want(dur=%d cto=%d sync=%v)",
				i, got.Duration, got.CTSOffset, got.IsSync, want.Duration, want.CTSOffset, want.IsSync)
		}
		if !bytes.Equal(got.Data, want.Data) {
			t.Fatalf("sample %d payload mismatch (len %d vs %d)", i, len(got.Data), len(want.Data))
		}
	}
}

// TestG3ProgressiveMultiFragmentFramingParity verifies progressive framing
// compatibility with web/player/src/lib/mediaframe/cmafFramer.ts across
// arbitrary TCP split sizes and truncated response detection.
func TestG3ProgressiveMultiFragmentFramingParity(t *testing.T) {
	samples := make([]cmaf.Sample, 20)
	for i := range samples {
		samples[i] = cmaf.Sample{
			Data:      makeStampedAVCCSample(3000, i == 0, i),
			Duration:  3000,
			CTSOffset: int32((i%3)-1) * 1500,
			IsSync:    i == 0,
		}
	}
	track := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		Timescale:           90_000,
		BaseMediaDecodeTime: 90_000,
		Samples:             samples,
	}
	budget := cmaf.FragmentBudget{
		MaxBoxBytes: cmaf.MaxBrowserBoxBytes,
		TargetBytes: 16 * 1024,
	}

	var wantFrags [][]byte
	_, err := cmaf.BuildSingleTrackMediaSegmentFragments(5, track, budget, func(frag []byte, _ cmaf.FragmentMeta) error {
		wantFrags = append(wantFrags, frag)
		return nil
	})
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentFragments: %v", err)
	}
	if len(wantFrags) < 4 {
		t.Fatalf("expected >= 4 fragments, got %d", len(wantFrags))
	}

	fullSeg, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(5, track, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget: %v", err)
	}

	for _, chunkSize := range []int{1, 3, 7, 28, 29, 257, 4096, len(fullSeg)} {
		var framer webCmafFramerMirror
		var gotFrags [][]byte
		for off := 0; off < len(fullSeg); off += chunkSize {
			end := min(off+chunkSize, len(fullSeg))
			emitted, pushErr := framer.push(fullSeg[off:end])
			if pushErr != nil {
				t.Fatalf("chunkSize=%d push at %d: %v", chunkSize, off, pushErr)
			}
			gotFrags = append(gotFrags, emitted...)
		}
		trailing, finErr := framer.finish()
		if finErr != nil {
			t.Fatalf("chunkSize=%d finish: %v", chunkSize, finErr)
		}
		gotFrags = append(gotFrags, trailing...)

		if len(gotFrags) != len(wantFrags) {
			t.Fatalf("chunkSize=%d emitted %d fragments, want %d", chunkSize, len(gotFrags), len(wantFrags))
		}
		for i := range wantFrags {
			if !bytes.Equal(gotFrags[i], wantFrags[i]) {
				t.Fatalf("chunkSize=%d fragment %d bytes differ", chunkSize, i)
			}
		}
	}

	// Verify truncated responses (mid-moof, after-moof-before-mdat, mid-mdat) are rejected.
	top := parseBoxTree(t, fullSeg)
	truncPoints := []int{
		top[1].offset + 4,             // mid-moof header
		top[1].offset + top[1].size,   // orphan moof without mdat
		top[2].offset + top[2].size/2, // mid-mdat payload
	}
	for _, cut := range truncPoints {
		var framer webCmafFramerMirror
		if _, err := framer.push(fullSeg[:cut]); err != nil {
			continue
		}
		if _, err := framer.finish(); err == nil {
			t.Fatalf("expected framer error on truncated segment at byte %d", cut)
		}
	}
}

// TestG3Exact32MiBBoxBoundaryAndOversizedSample verifies the exact 32 MiB
// per-box browser limit:
//   - a single sample of 32 MiB - 8 bytes produces an mdat of exactly 32 MiB
//     and succeeds intact as its own fragment without splitting;
//   - a single sample of 32 MiB - 7 bytes requires a 32 MiB + 1 byte mdat and
//     deterministically fails with ErrOversizedSample (matching ErrSampleTooLarge
//     and ErrUnsupported) while emitting zero partial fragments.
func TestG3Exact32MiBBoxBoundaryAndOversizedSample(t *testing.T) {
	const exactMaxPayload = int(cmaf.MaxBrowserBoxBytes) - 8

	// 1. Exact 32 MiB boundary passes intact without splitting.
	s0 := makeStampedAVCCSample(128, true, 0)
	sBig := makeStampedAVCCSample(exactMaxPayload, false, 1)
	s2 := makeStampedAVCCSample(128, false, 2)

	okTrack := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		Timescale:           90_000,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: s0, Duration: 3000, IsSync: true},
			{Data: sBig, Duration: 3000, IsSync: false},
			{Data: s2, Duration: 3000, IsSync: false},
		},
	}

	var emittedFrags [][]byte
	res, err := cmaf.BuildSingleTrackMediaSegmentFragments(10, okTrack, cmaf.DefaultFragmentBudget(), func(frag []byte, meta cmaf.FragmentMeta) error {
		emittedFrags = append(emittedFrags, frag)
		return nil
	})
	if err != nil {
		t.Fatalf("exact 32 MiB mdat sample unexpectedly failed: %v", err)
	}
	if res.FragmentCount != 3 {
		t.Fatalf("expected 3 fragments (small, solo 32 MiB, small), got %d", res.FragmentCount)
	}
	if res.Fragments[1].MdatBytes != int(cmaf.MaxBrowserBoxBytes) {
		t.Fatalf("frag 1 MdatBytes = %d, want exact %d", res.Fragments[1].MdatBytes, cmaf.MaxBrowserBoxBytes)
	}
	if res.MaxBoxBytesUsed != int(cmaf.MaxBrowserBoxBytes) {
		t.Fatalf("MaxBoxBytesUsed = %d, want %d", res.MaxBoxBytesUsed, cmaf.MaxBrowserBoxBytes)
	}
	if !res.Fragments[0].StartsWithSync || res.Fragments[1].StartsWithSync || res.Fragments[2].StartsWithSync {
		t.Fatalf("unexpected StartsWithSync flags: %v, %v, %v",
			res.Fragments[0].StartsWithSync, res.Fragments[1].StartsWithSync, res.Fragments[2].StartsWithSync)
	}

	// Verify the exact 32 MiB segment passes the Web CmafFragmentFramer mirror cleanly.
	var framer webCmafFramerMirror
	var framed [][]byte
	for _, f := range emittedFrags {
		got, pushErr := framer.push(f)
		if pushErr != nil {
			t.Fatalf("web framer rejected exact 32 MiB fragment: %v", pushErr)
		}
		framed = append(framed, got...)
	}
	if _, finErr := framer.finish(); finErr != nil {
		t.Fatalf("web framer finish failed: %v", finErr)
	}
	if len(framed) != 3 {
		t.Fatalf("web framer emitted %d fragments, want 3", len(framed))
	}

	// 2. Exact 32 MiB + 1 byte fails deterministically with zero emitted fragments.
	sTooBig := make([]byte, exactMaxPayload+1)
	badTrack := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		Timescale:           90_000,
		BaseMediaDecodeTime: 0,
		Samples: []cmaf.Sample{
			{Data: s0, Duration: 3000, IsSync: true},
			{Data: sTooBig, Duration: 3000, IsSync: false},
			{Data: s2, Duration: 3000, IsSync: false},
		},
	}

	emitCount := 0
	_, err = cmaf.BuildSingleTrackMediaSegmentFragments(10, badTrack, cmaf.DefaultFragmentBudget(), func(_ []byte, _ cmaf.FragmentMeta) error {
		emitCount++
		return nil
	})
	if err == nil {
		t.Fatal("expected deterministic error for 32 MiB + 1 byte mdat sample")
	}
	if emitCount != 0 {
		t.Fatalf("expected 0 emitted fragments on deterministic oversize error, got %d", emitCount)
	}
	if !errors.Is(err, cmaf.ErrSampleTooLarge) {
		t.Fatalf("expected errors.Is(err, ErrSampleTooLarge), got %v", err)
	}
	if !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected errors.Is(err, ErrUnsupported), got %v", err)
	}
	if !errors.Is(err, cmaf.ErrFallback{Reason: "sample_exceeds_max_box_bytes"}) {
		t.Fatalf("expected errors.Is(err, ErrFallback{sample_exceeds_max_box_bytes}), got %v", err)
	}
	var oversized cmaf.ErrOversizedSample
	if !errors.As(err, &oversized) {
		t.Fatalf("expected ErrOversizedSample, got %T: %v", err, err)
	}
	if oversized.TrackID != 1 || oversized.SampleIndex != 1 || oversized.BoxType != "mdat" ||
		oversized.BoxBytes != cmaf.MaxBrowserBoxBytes+1 || oversized.MaxBoxBytes != cmaf.MaxBrowserBoxBytes {
		t.Fatalf("unexpected ErrOversizedSample fields: %+v", oversized)
	}

	// 3. Hard cap failures for styp and moof with tiny MaxBoxBytes.
	if _, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, cmaf.SegmentTrack{
		Codec:   cmaf.CodecH264,
		Samples: []cmaf.Sample{{Data: []byte{1, 2, 3, 4}, Duration: 3000, IsSync: true}},
	}, cmaf.FragmentBudget{MaxBoxBytes: 20}); !errors.Is(err, cmaf.ErrOversizedSample{BoxType: "styp"}) {
		t.Fatalf("expected styp ErrOversizedSample, got %v", err)
	}
	if _, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, cmaf.SegmentTrack{
		Codec:   cmaf.CodecH264,
		Samples: []cmaf.Sample{{Data: []byte{1, 2, 3, 4}, Duration: 3000, IsSync: true}},
	}, cmaf.FragmentBudget{MaxBoxBytes: 64}); !errors.Is(err, cmaf.ErrOversizedSample{BoxType: "moof"}) {
		t.Fatalf("expected moof ErrOversizedSample, got %v", err)
	}
}

// TestG3SeparateByteAndDurationBudgets verifies independent byte and duration
// budgeting, exact integer tick arithmetic (23.976fps 1001/24000), single-sample
// duration preservation, and multi-GOP mid-fragment sync flag accuracy.
func TestG3SeparateByteAndDurationBudgets(t *testing.T) {
	// 1. Normal 4s 23.976fps GOP (96 frames * 1001 / 24000 = 4.004s, low bitrate)
	// stays a single fragment under DefaultFragmentBudget (no 1-frame tail).
	make23976Track := func(n int) cmaf.SegmentTrack {
		samples := make([]cmaf.Sample, n)
		for i := range samples {
			samples[i] = cmaf.Sample{
				Data:     makeStampedAVCCSample(128, i == 0, i),
				Duration: 1001,
				IsSync:   i == 0,
			}
		}
		return cmaf.SegmentTrack{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			Timescale:           24_000,
			BaseMediaDecodeTime: 24_024,
			Samples:             samples,
		}
	}

	normalSeg, err := cmaf.BuildSingleTrackMediaSegment(1, make23976Track(96))
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegment(4s 23.976fps): %v", err)
	}
	normalFrags := decodeCMAFMediaSegment(t, normalSeg, int(cmaf.MaxBrowserBoxBytes))
	if len(normalFrags) != 1 {
		t.Fatalf("expected 4.004s low-bitrate GOP to stay 1 fragment, got %d", len(normalFrags))
	}

	// 2. Low-bitrate 12s single-keyframe GOP (~37 KB << 8 MiB) splits by the
	// default 8s duration budget with exact integer tick boundaries.
	longLowBitrate := make23976Track(288) // 288 * 1001 / 24000 = 12.012s
	longSeg, err := cmaf.BuildSingleTrackMediaSegment(1, longLowBitrate)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegment(12s low-bitrate): %v", err)
	}
	longFrags := decodeCMAFMediaSegment(t, longSeg, int(cmaf.MaxBrowserBoxBytes))
	if len(longFrags) != 2 {
		t.Fatalf("expected 12.012s GOP under 8s duration budget to emit 2 fragments, got %d", len(longFrags))
	}
	// floor(8000 * 24000 / 1000 / 1001) = floor(192000 / 1001) = 191 frames.
	if len(longFrags[0].tracks[0].samples) != 191 || len(longFrags[1].tracks[0].samples) != 97 {
		t.Fatalf("unexpected duration split counts: %d + %d, want 191 + 97",
			len(longFrags[0].tracks[0].samples), len(longFrags[1].tracks[0].samples))
	}
	wantSecondTFDT := uint64(24_024) + 191*1001
	if longFrags[1].tracks[0].baseMediaDecodeTime != wantSecondTFDT {
		t.Fatalf("frag 1 tfdt = %d, want exact integer tick %d", longFrags[1].tracks[0].baseMediaDecodeTime, wantSecondTFDT)
	}
	if longFrags[1].tracks[0].samples[0].IsSync {
		t.Fatal("frag 1 first sample must remain non-sync")
	}

	// 3. Explicit tight duration budget (2000ms) with high byte budget.
	tightDurRes, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, longLowBitrate, cmaf.FragmentBudget{
		TargetDurationMS: 2_000,
	}, nil)
	if err != nil {
		t.Fatalf("tight duration plan: %v", err)
	}
	if tightDurRes.FragmentCount != 7 { // 288 / 47 = 6 rem 6 => 7 fragments
		t.Fatalf("expected 7 fragments for 12s @ 2s budget, got %d", tightDurRes.FragmentCount)
	}
	for _, fm := range tightDurRes.Fragments {
		durTicks := fm.Tracks[0].DurationTicks
		if durTicks*1000 > 2000*24000 {
			t.Fatalf("frag %d duration %d ticks exceeds 2000ms @ 24kHz", fm.Index, durTicks)
		}
	}

	// 4. Byte-only budget (TargetDurationMS == 0) does NOT trigger default 8s duration split.
	byteOnlyRes, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, longLowBitrate, cmaf.FragmentBudget{
		TargetBytes: 1 << 20, // 1 MiB, TargetDurationMS unset (0 = disabled)
	}, nil)
	if err != nil {
		t.Fatalf("byte-only budget plan: %v", err)
	}
	if byteOnlyRes.FragmentCount != 1 {
		t.Fatalf("expected byte-only budget on 37 KB 12s track to emit 1 fragment, got %d", byteOnlyRes.FragmentCount)
	}

	// 5. Single sample exceeding TargetDurationMS is never split.
	stillTrack := cmaf.SegmentTrack{
		TrackID:   1,
		Codec:     cmaf.CodecH264,
		Timescale: 1000,
		Samples: []cmaf.Sample{
			{Data: makeStampedAVCCSample(64, true, 0), Duration: 5000, IsSync: true},
			{Data: makeStampedAVCCSample(64, false, 1), Duration: 500, IsSync: false},
		},
	}
	stillRes, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, stillTrack, cmaf.FragmentBudget{
		TargetDurationMS: 1000,
	}, nil)
	if err != nil {
		t.Fatalf("still-frame duration budget: %v", err)
	}
	if stillRes.FragmentCount != 2 || stillRes.Fragments[0].Tracks[0].SampleCount != 1 || stillRes.Fragments[1].Tracks[0].SampleCount != 1 {
		t.Fatalf("expected 2 intact fragments (1 sample each), got %+v", stillRes.Fragments)
	}

	// 6. Multi-GOP segment where a second keyframe lands MID-fragment:
	// verify exact per-sample sync flags and StartsWithSync == false.
	multiGOP := make([]cmaf.Sample, 20)
	for i := range multiGOP {
		isKey := i == 0 || i == 15
		multiGOP[i] = cmaf.Sample{
			Data:      makeStampedAVCCSample(1024, isKey, i),
			Duration:  3000,
			CTSOffset: int32(i%2) * 3000,
			IsSync:    isKey,
		}
	}
	mgTrack := cmaf.SegmentTrack{
		TrackID:   1,
		Codec:     cmaf.CodecH264,
		Timescale: 90_000,
		Samples:   multiGOP,
	}
	mgBudget := cmaf.FragmentBudget{TargetBytes: 11 * 1024} // ~10 samples per fragment
	mgSeg, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, mgTrack, mgBudget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget(multiGOP): %v", err)
	}
	mgPlan, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, mgTrack, mgBudget, nil)
	if err != nil {
		t.Fatalf("plan multiGOP: %v", err)
	}
	mgFrags := decodeCMAFMediaSegment(t, mgSeg, int(cmaf.MaxBrowserBoxBytes))
	if len(mgFrags) != 2 {
		t.Fatalf("expected 2 fragments for multiGOP, got %d", len(mgFrags))
	}
	if mgPlan.Fragments[1].StartsWithSync {
		t.Fatal("fragment 1 starts on non-sync sample 10 and must have StartsWithSync=false")
	}
	if mgPlan.Fragments[1].Tracks[0].SyncSampleCount != 1 {
		t.Fatalf("fragment 1 SyncSampleCount=%d, want 1", mgPlan.Fragments[1].Tracks[0].SyncSampleCount)
	}
	if mgFrags[1].tracks[0].trunFlags&testTrunFlagSampleFlagsPre == 0 {
		t.Fatalf("fragment 1 with mid-fragment IDR must set trun sample_flags_present, got 0x%X", mgFrags[1].tracks[0].trunFlags)
	}
	idx := 0
	for _, f := range mgFrags {
		for _, s := range f.tracks[0].samples {
			wantSync := idx == 0 || idx == 15
			if s.IsSync != wantSync {
				t.Fatalf("multiGOP sample %d IsSync=%v, want %v", idx, s.IsSync, wantSync)
			}
			idx++
		}
	}
}

// TestG3AudioAndMultiTrackTimeAlignedFragments verifies bounded multi-fragment
// packaging for both single-track audio remux and multi-track video+audio muxing.
func TestG3AudioAndMultiTrackTimeAlignedFragments(t *testing.T) {
	// 1. Audio-only single-track remux (10s @ 48kHz AAC, 469 frames) splits under 8s default duration budget.
	audioSamples := make([]cmaf.Sample, 469)
	for i := range audioSamples {
		b := make([]byte, 256)
		b[0] = byte(i >> 8)
		b[1] = byte(i)
		b[255] = 0xEE
		audioSamples[i] = cmaf.Sample{
			Data:     b,
			Duration: 1024,
			IsSync:   true,
		}
	}
	audioTrack := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecAAC,
		Timescale:           48_000,
		BaseMediaDecodeTime: 48_000,
		Samples:             audioSamples,
	}
	aSeg, err := cmaf.BuildSingleTrackMediaSegment(3, audioTrack)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegment(audio): %v", err)
	}
	aFrags := decodeCMAFMediaSegment(t, aSeg, int(cmaf.MaxBrowserBoxBytes))
	if len(aFrags) != 2 {
		t.Fatalf("expected 10s audio track to split into 2 fragments under 8s budget, got %d", len(aFrags))
	}
	// floor(8000 * 48000 / 1000 / 1024) = 375 frames.
	if len(aFrags[0].tracks[0].samples) != 375 || len(aFrags[1].tracks[0].samples) != 94 {
		t.Fatalf("audio split counts = %d + %d, want 375 + 94",
			len(aFrags[0].tracks[0].samples), len(aFrags[1].tracks[0].samples))
	}
	if aFrags[1].tracks[0].baseMediaDecodeTime != 48_000+375*1024 {
		t.Fatalf("audio frag 1 tfdt = %d, want %d", aFrags[1].tracks[0].baseMediaDecodeTime, 48_000+375*1024)
	}
	if aFrags[0].seq != 3 || aFrags[1].seq != 4 {
		t.Fatalf("audio seqs = %d,%d, want 3,4", aFrags[0].seq, aFrags[1].seq)
	}

	// 2. Multi-track Video (90kHz) + Audio (48kHz) time-aligned multi-fragment packaging.
	videoSamples := make([]cmaf.Sample, 120) // 4s @ 30fps
	for i := range videoSamples {
		videoSamples[i] = cmaf.Sample{
			Data:      makeStampedAVCCSample(12_000, i == 0, i),
			Duration:  3000,
			CTSOffset: int32(i%2) * 3000,
			IsSync:    i == 0,
		}
	}
	mtAudio := audioSamples[:188] // ~4.01s @ 48kHz
	tracks := []cmaf.SegmentTrack{
		{
			TrackID:             1,
			Codec:               cmaf.CodecH264,
			Timescale:           90_000,
			BaseMediaDecodeTime: 90_000,
			Samples:             videoSamples,
		},
		{
			TrackID:             2,
			Codec:               cmaf.CodecAAC,
			Timescale:           48_000,
			BaseMediaDecodeTime: 48_000,
			Samples:             mtAudio,
		},
	}

	mtBudget := cmaf.FragmentBudget{TargetBytes: 400 * 1024}
	mtBytes, err := cmaf.BuildMediaSegmentWithBudget(1, tracks, mtBudget)
	if err != nil {
		t.Fatalf("BuildMediaSegmentWithBudget(multi-track): %v", err)
	}
	mtRes, err := cmaf.BuildMediaSegmentFragments(1, tracks, mtBudget, nil)
	if err != nil {
		t.Fatalf("BuildMediaSegmentFragments(multi-track): %v", err)
	}
	mtFrags := decodeCMAFMediaSegment(t, mtBytes, int(cmaf.MaxBrowserBoxBytes))
	if len(mtFrags) < 4 {
		t.Fatalf("expected >= 4 multi-track fragments, got %d", len(mtFrags))
	}

	var (
		gotVideo []cmaf.Sample
		gotAudio []cmaf.Sample
		wantVDTS = uint64(90_000)
		wantADTS = uint64(48_000)
	)
	for i, f := range mtFrags {
		if f.seq != uint32(1+i) {
			t.Fatalf("mt frag %d seq=%d, want %d", i, f.seq, 1+i)
		}
		if i == 0 && !mtRes.Fragments[i].StartsWithSync {
			t.Fatal("mt frag 0 must have StartsWithSync=true")
		}
		if i > 0 && mtRes.Fragments[i].StartsWithSync {
			t.Fatalf("mt frag %d must have StartsWithSync=false (video continuation is non-sync)", i)
		}
		if len(f.tracks) != 2 {
			t.Fatalf("mt frag %d expected both video and audio trafs, got %d", i, len(f.tracks))
		}
		vt, at := f.tracks[0], f.tracks[1]
		if vt.trackID != 1 || at.trackID != 2 {
			t.Fatalf("mt frag %d track IDs = (%d,%d), want (1,2)", i, vt.trackID, at.trackID)
		}
		if vt.baseMediaDecodeTime != wantVDTS || at.baseMediaDecodeTime != wantADTS {
			t.Fatalf("mt frag %d tfdt = (%d,%d), want (%d,%d)",
				i, vt.baseMediaDecodeTime, at.baseMediaDecodeTime, wantVDTS, wantADTS)
		}
		// Check time alignment between video and audio start within 1 audio frame (~25ms).
		vStartMS := cmaf.RescaleInt64(int64(vt.baseMediaDecodeTime), 1000, 90_000)
		aStartMS := cmaf.RescaleInt64(int64(at.baseMediaDecodeTime), 1000, 48_000)
		diff := vStartMS - aStartMS
		if diff < 0 {
			diff = -diff
		}
		if diff > 30 {
			t.Fatalf("mt frag %d A/V start drift %dms (v=%dms a=%dms)", i, diff, vStartMS, aStartMS)
		}

		for _, s := range vt.samples {
			wantVDTS += uint64(s.Duration)
			gotVideo = append(gotVideo, s)
		}
		for _, s := range at.samples {
			wantADTS += uint64(s.Duration)
			gotAudio = append(gotAudio, s)
		}
	}
	if len(gotVideo) != len(videoSamples) || len(gotAudio) != len(mtAudio) {
		t.Fatalf("reconstructed counts = (%d,%d), want (%d,%d)",
			len(gotVideo), len(gotAudio), len(videoSamples), len(mtAudio))
	}
	for i := range videoSamples {
		if !bytes.Equal(gotVideo[i].Data, videoSamples[i].Data) || gotVideo[i].IsSync != videoSamples[i].IsSync {
			t.Fatalf("video sample %d mismatch", i)
		}
	}
	for i := range mtAudio {
		if !bytes.Equal(gotAudio[i].Data, mtAudio[i].Data) {
			t.Fatalf("audio sample %d mismatch", i)
		}
	}
}

// TestG3EndToEndMP4AndMKVRemuxLongGOP verifies end-to-end production remux
// paths (Index -> BuildVideoMediaSegment / BuildVideoMediaSegmentWithPolicy /
// BuildVideoMediaSegmentWithBudget / BuildAudioMediaSegment) on both MP4 and MKV
// containers with a single-keyframe long GOP exceeding the default 8 MiB target.
func TestG3EndToEndMP4AndMKVRemuxLongGOP(t *testing.T) {
	// --- 1. MP4 end-to-end: 100 frames * 100 KB = 10 MB (> 8 MiB target) single-keyframe GOP ---
	const (
		mp4Frames    = 100
		mp4FrameSize = 100_000
		mp4AudioN    = 100
	)
	vSamples := make([][]byte, mp4Frames)
	for i := range vSamples {
		vSamples[i] = makeStampedAVCCSample(mp4FrameSize, i == 0, i)
	}
	aSamples := make([][]byte, mp4AudioN)
	for i := range aSamples {
		aSamples[i] = []byte{0x21, 0x10, byte(i), 0xAA, 0xBB, 0xCC}
	}

	mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
		MovieTimescale: 1000,
		MovieDuration:  4000,
		Video: &cmaftest.SyntheticMP4TrackSpec{
			ContainerTrackIndex: 0,
			Config: cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     90_000,
				Width:         1920,
				Height:        1080,
				Language:      "und",
				CodecConfig:   sampleAVCC(4),
				NALLengthSize: 4,
			},
			STTS:        []cmaftest.MP4STTSEntry{{Count: mp4Frames, Delta: 3600}}, // 4.0s
			STSS:        []uint32{1},                                             // single keyframe GOP
			Samples:     vSamples,
			ChunkStride: 10,
		},
		Audios: []cmaftest.SyntheticMP4TrackSpec{
			{
				ContainerTrackIndex: 1,
				Config: cmaf.TrackConfig{
					TrackID:     2,
					Codec:       cmaf.CodecAAC,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: sampleAACASC(2, 3, 2),
				},
				STTS:        []cmaftest.MP4STTSEntry{{Count: mp4AudioN, Delta: 1920}},
				Samples:     aSamples,
				ChunkStride: 10,
			},
		},
	})

	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(MP4): %v", err)
	}
	r := bytes.NewReader(mp4Bytes)
	segs := idx.Segments(4000)
	if len(segs) != 1 {
		t.Fatalf("expected 1 single-keyframe MP4 segment, got %d", len(segs))
	}

	// Verify streaming metadata reports exact track timescales.
	vDry, err := idx.StreamVideoMediaSegmentWithBudget(r, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), nil)
	if err != nil || len(vDry.Fragments) == 0 || vDry.Fragments[0].Tracks[0].Timescale != 90_000 {
		t.Fatalf("StreamVideoMediaSegmentWithBudget timescale err=%v dry=%+v, want 90000", err, vDry)
	}
	aDry, err := idx.StreamAudioMediaSegmentWithBudget(r, 0, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), nil)
	if err != nil || len(aDry.Fragments) == 0 || aDry.Fragments[0].Tracks[0].Timescale != 48_000 {
		t.Fatalf("StreamAudioMediaSegmentWithBudget timescale err=%v dry=%+v, want 48000", err, aDry)
	}

	vSegDefault, err := idx.BuildVideoMediaSegment(r, 1, segs[0])
	if err != nil {
		t.Fatalf("MP4 BuildVideoMediaSegment: %v", err)
	}
	vSegRemote, err := idx.BuildVideoMediaSegmentWithPolicy(r, 1, segs[0], cmaf.RemoteCoalescePolicy())
	if err != nil {
		t.Fatalf("MP4 BuildVideoMediaSegmentWithPolicy: %v", err)
	}
	if !bytes.Equal(vSegDefault, vSegRemote) {
		t.Fatal("MP4 BuildVideoMediaSegment and BuildVideoMediaSegmentWithPolicy bytes differ")
	}

	mp4Frags := decodeCMAFMediaSegment(t, vSegDefault, int(cmaf.MaxBrowserBoxBytes))
	if len(mp4Frags) != 2 { // 10 MB under 8 MiB target => 2 fragments
		t.Fatalf("expected 2 fragments for 10 MB MP4 GOP, got %d", len(mp4Frags))
	}
	if !mp4Frags[0].tracks[0].samples[0].IsSync || mp4Frags[1].tracks[0].samples[0].IsSync {
		t.Fatal("MP4 multi-fragment sync flags incorrect")
	}
	totalMP4Samples := len(mp4Frags[0].tracks[0].samples) + len(mp4Frags[1].tracks[0].samples)
	if totalMP4Samples != mp4Frames {
		t.Fatalf("MP4 reconstructed %d samples, want %d", totalMP4Samples, mp4Frames)
	}

	// Custom budget via BuildVideoMediaSegmentWithBudget (1000ms duration cap => 4 fragments).
	vSegCustom, err := idx.BuildVideoMediaSegmentWithBudget(r, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.FragmentBudget{
		TargetDurationMS: 1000,
	})
	if err != nil {
		t.Fatalf("MP4 BuildVideoMediaSegmentWithBudget: %v", err)
	}
	mp4CustomFrags := decodeCMAFMediaSegment(t, vSegCustom, int(cmaf.MaxBrowserBoxBytes))
	if len(mp4CustomFrags) != 4 {
		t.Fatalf("expected 4 fragments for 4s MP4 GOP @ 1s budget, got %d", len(mp4CustomFrags))
	}

	// --- 2. MKV end-to-end: 10s single-keyframe long Cluster (> 8s duration budget) ---
	const mkvFrames = 20 // 20 * 500ms = 10s single-keyframe Cluster
	var blocks [][]byte
	blocks = append(blocks, ebmlUintElem(mkvIDClusterTimestamp, 0))
	for i := 0; i < mkvFrames; i++ {
		ts := int16(i * 500)
		vFrame := makeStampedAVCCSample(2048, i == 0, i)
		blocks = append(blocks, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(1, ts, i == 0, cmaf.MKVLacingNone, vFrame)))
		aFrame := []byte{0x21, 0x00, byte(i), 0x77}
		blocks = append(blocks, ebmlElem(mkvIDSimpleBlock, makeMKVSimpleBlock(2, ts, true, cmaf.MKVLacingNone, aFrame)))
	}
	cluster := ebmlElem(mkvIDCluster, bytes.Join(blocks, nil))

	mkvInfo := ebmlElem(mkvIDInfo, append(
		ebmlUintElem(mkvIDTimestampScale, 1_000_000),
		ebmlFloat64Elem(mkvIDDuration, 10_000.0)...,
	))
	mkvVideoEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 1),
		ebmlUintElem(mkvIDTrackType, 1),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDCodecID, []byte("V_MPEG4/ISO/AVC")),
		ebmlElem(mkvIDCodecPrivate, sampleAVCC(4)),
		ebmlElem(mkvIDVideo, append(ebmlUintElem(mkvIDPixelWidth, 1920), ebmlUintElem(mkvIDPixelHeight, 1080)...)),
	}, nil))
	mkvAudioEntry := ebmlElem(mkvIDTrackEntry, bytes.Join([][]byte{
		ebmlUintElem(mkvIDTrackNumber, 2),
		ebmlUintElem(mkvIDTrackType, 2),
		ebmlUintElem(mkvIDDefaultDuration, 500_000_000),
		ebmlElem(mkvIDLanguage, []byte("eng")),
		ebmlElem(mkvIDCodecID, []byte("A_AAC")),
		ebmlElem(mkvIDCodecPrivate, sampleAACASC(2, 3, 2)),
		ebmlElem(mkvIDAudio, append(ebmlFloat64Elem(mkvIDSamplingFreq, 48000), ebmlUintElem(mkvIDChannels, 2)...)),
	}, nil))
	mkvTracks := ebmlElem(mkvIDTracks, append(mkvVideoEntry, mkvAudioEntry...))

	ebmlHdr := ebmlElem(mkvIDHeader, ebmlElem(mkvIDDocType, []byte("matroska")))
	segBody := bytes.Join([][]byte{mkvInfo, mkvTracks, cluster}, nil)
	segHdr := appendEBMLSize(appendEBMLID(nil, mkvIDSegment), uint64(len(segBody)))
	mkvBytes := append(append(ebmlHdr, segHdr...), segBody...)
	segDataOff := int64(len(ebmlHdr) + len(segHdr))
	clusterOff := segDataOff + int64(len(mkvInfo)+len(mkvTracks))

	mkvBuilt := &cmaftest.BuiltIndex{
		Container:  "mkv",
		DurationMS: 10_000,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     1000,
			Width:         1920,
			Height:        1080,
			Language:      "und",
			CodecConfig:   sampleAVCC(4),
			NALLengthSize: 4,
		},
		VideoTrackIdx: 0,
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_AAC",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     1,
					Codec:       cmaf.CodecAAC,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    2,
					SampleSize:  16,
					Language:    "eng",
					CodecConfig: sampleAACASC(2, 3, 2),
				},
			},
		},
		Keyframes: []cmaf.Keyframe{
			{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: clusterOff},
		},
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(mkvBytes)),
			SegDataOffset:  segDataOff,
			SegEndOffset:   int64(len(mkvBytes)),
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 500_000_000},
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2, DefaultDurNs: 500_000_000}},
			Cues:           []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: clusterOff}},
		},
	}

	mkvIdx, err := cmaftest.UnmarshalBuiltIndex(mkvBuilt)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(MKV): %v", err)
	}
	mkvR := bytes.NewReader(mkvBytes)
	mkvSegs := mkvIdx.Segments(4000)
	if len(mkvSegs) != 1 {
		t.Fatalf("expected 1 single-keyframe MKV segment, got %d", len(mkvSegs))
	}

	mkvVSeg, err := mkvIdx.BuildVideoMediaSegment(mkvR, 1, mkvSegs[0])
	if err != nil {
		t.Fatalf("MKV BuildVideoMediaSegment: %v", err)
	}
	mkvVFrags := decodeCMAFMediaSegment(t, mkvVSeg, int(cmaf.MaxBrowserBoxBytes))
	if len(mkvVFrags) != 2 { // 10s under 8s default duration budget => 16 frames (8s) + 4 frames (2s)
		t.Fatalf("expected 2 MKV video fragments for 10s single-keyframe GOP, got %d", len(mkvVFrags))
	}
	if len(mkvVFrags[0].tracks[0].samples) != 16 || len(mkvVFrags[1].tracks[0].samples) != 4 {
		t.Fatalf("MKV video split counts = %d + %d, want 16 + 4",
			len(mkvVFrags[0].tracks[0].samples), len(mkvVFrags[1].tracks[0].samples))
	}
	if mkvVFrags[1].tracks[0].baseMediaDecodeTime != 8000 {
		t.Fatalf("MKV video frag 1 tfdt = %d, want 8000", mkvVFrags[1].tracks[0].baseMediaDecodeTime)
	}
	if !mkvVFrags[0].tracks[0].samples[0].IsSync || mkvVFrags[1].tracks[0].samples[0].IsSync {
		t.Fatal("MKV video multi-fragment sync flags incorrect")
	}

	mkvASeg, err := mkvIdx.BuildAudioMediaSegment(mkvR, 0, 1, mkvSegs[0])
	if err != nil {
		t.Fatalf("MKV BuildAudioMediaSegment: %v", err)
	}
	mkvAFrags := decodeCMAFMediaSegment(t, mkvASeg, int(cmaf.MaxBrowserBoxBytes))
	if len(mkvAFrags) != 2 {
		t.Fatalf("expected 2 MKV audio fragments for 10s segment, got %d", len(mkvAFrags))
	}
	if mkvAFrags[1].tracks[0].baseMediaDecodeTime != 8*48_000 {
		t.Fatalf("MKV audio frag 1 tfdt = %d, want %d", mkvAFrags[1].tracks[0].baseMediaDecodeTime, 8*48_000)
	}
}

// TestG3DryRunPlanAndBudgetValidation verifies dry-run planning (emit == nil),
// emit error propagation, and invalid MaxBoxBytes validation.
func TestG3DryRunPlanAndBudgetValidation(t *testing.T) {
	track := cmaf.SegmentTrack{
		TrackID:   1,
		Codec:     cmaf.CodecH264,
		Timescale: 90_000,
		Samples: []cmaf.Sample{
			{Data: makeStampedAVCCSample(2048, true, 0), Duration: 3000, IsSync: true},
			{Data: makeStampedAVCCSample(2048, false, 1), Duration: 3000, IsSync: false},
			{Data: makeStampedAVCCSample(2048, false, 2), Duration: 3000, IsSync: false},
		},
	}
	budget := cmaf.FragmentBudget{TargetBytes: 3000}

	plan, err := cmaf.BuildSingleTrackMediaSegmentFragments(7, track, budget, nil)
	if err != nil {
		t.Fatalf("dry-run BuildSingleTrackMediaSegmentFragments: %v", err)
	}
	full, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(7, track, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget: %v", err)
	}
	if plan.FragmentCount != 3 || plan.TotalBytes != len(full) || plan.NextSequenceNumber != 10 {
		t.Fatalf("dry-run plan mismatch: %+v vs len(full)=%d", plan, len(full))
	}

	stopErr := errors.New("consumer_aborted")
	seen := 0
	_, err = cmaf.BuildSingleTrackMediaSegmentFragments(7, track, budget, func(_ []byte, _ cmaf.FragmentMeta) error {
		seen++
		if seen == 2 {
			return stopErr
		}
		return nil
	})
	if !errors.Is(err, stopErr) || seen != 2 {
		t.Fatalf("expected stopErr after 2 emissions, got err=%v seen=%d", err, seen)
	}

	if _, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, track, cmaf.FragmentBudget{
		MaxBoxBytes: int64(math.MaxUint32) + 1,
	}); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("expected ErrUnsupported for MaxBoxBytes > MaxUint32, got %v", err)
	}
}

// TestG3TrunFlagTransitionsAndTailDrain verifies exact moof/mdat size planning
// across per-fragment trun v0/v1 and CTO flag transitions, zero-sync tracks
// (no fabricated random-access claims even on fragment 0), and multi-track
// secondary audio tail draining past primary video completion.
func TestG3TrunFlagTransitionsAndTailDrain(t *testing.T) {
	// 1. Fragment 0 has negative CTO (trun v1), Fragment 1 has positive CTO only
	// (trun v0), Fragment 2 has zero CTO (no CTO flag). None are sync samples.
	samples := []cmaf.Sample{
		{Data: makeStampedAVCCSample(2048, false, 0), Duration: 3000, CTSOffset: -3000, IsSync: false},
		{Data: makeStampedAVCCSample(2048, false, 1), Duration: 3000, CTSOffset: 3000, IsSync: false},
		{Data: makeStampedAVCCSample(2048, false, 2), Duration: 3000, CTSOffset: 0, IsSync: false},
	}
	track := cmaf.SegmentTrack{
		TrackID:             1,
		Codec:               cmaf.CodecH264,
		Timescale:           90_000,
		BaseMediaDecodeTime: 900_000,
		Samples:             samples,
	}
	budget := cmaf.FragmentBudget{TargetBytes: 3000}

	segBytes, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, track, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget: %v", err)
	}
	plan, err := cmaf.BuildSingleTrackMediaSegmentFragments(1, track, budget, nil)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	frags := decodeCMAFMediaSegment(t, segBytes, int(cmaf.MaxBrowserBoxBytes))
	if len(frags) != 3 || plan.FragmentCount != 3 {
		t.Fatalf("expected 3 fragments, got decoded=%d plan=%d", len(frags), plan.FragmentCount)
	}

	if frags[0].tracks[0].trunVersion != 1 || frags[0].tracks[0].trunFlags&trunFlagSampleCTOPresent == 0 {
		t.Fatalf("frag 0 expected trun v1 with CTO, got v%d flags=0x%X", frags[0].tracks[0].trunVersion, frags[0].tracks[0].trunFlags)
	}
	if frags[1].tracks[0].trunVersion != 0 || frags[1].tracks[0].trunFlags&trunFlagSampleCTOPresent == 0 {
		t.Fatalf("frag 1 expected trun v0 with CTO, got v%d flags=0x%X", frags[1].tracks[0].trunVersion, frags[1].tracks[0].trunFlags)
	}
	if frags[2].tracks[0].trunVersion != 0 || frags[2].tracks[0].trunFlags&trunFlagSampleCTOPresent != 0 {
		t.Fatalf("frag 2 expected trun v0 without CTO, got v%d flags=0x%X", frags[2].tracks[0].trunVersion, frags[2].tracks[0].trunFlags)
	}
	for i, f := range frags {
		if plan.Fragments[i].StartsWithSync {
			t.Fatalf("zero-sync track frag %d must have StartsWithSync=false", i)
		}
		if f.tracks[0].samples[0].IsSync {
			t.Fatalf("zero-sync track frag %d sample 0 decoded as sync", i)
		}
		if plan.Fragments[i].MoofBytes != f.moofSize || plan.Fragments[i].MdatBytes != f.mdatSize {
			t.Fatalf("frag %d planned (%d/%d) != actual (%d/%d)",
				i, plan.Fragments[i].MoofBytes, plan.Fragments[i].MdatBytes, f.moofSize, f.mdatSize)
		}
	}

	// 2. Multi-track where audio extends well past video end: remaining audio
	// drains into bounded audio-only tail fragments without exceeding budget.
	vShort := []cmaf.Sample{
		{Data: makeStampedAVCCSample(1024, true, 0), Duration: 3000, IsSync: true},
		{Data: makeStampedAVCCSample(1024, false, 1), Duration: 3000, IsSync: false},
	}
	aLong := make([]cmaf.Sample, 30)
	for i := range aLong {
		aLong[i] = cmaf.Sample{Data: bytes.Repeat([]byte{byte(i)}, 512), Duration: 1024, IsSync: true}
	}
	mtBytes, err := cmaf.BuildMediaSegmentWithBudget(1, []cmaf.SegmentTrack{
		{TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000, BaseMediaDecodeTime: 0, Samples: vShort},
		{TrackID: 2, Codec: cmaf.CodecAAC, Timescale: 48_000, BaseMediaDecodeTime: 0, Samples: aLong},
	}, cmaf.FragmentBudget{TargetBytes: 4096})
	if err != nil {
		t.Fatalf("BuildMediaSegmentWithBudget(audio tail): %v", err)
	}
	mtFrags := decodeCMAFMediaSegment(t, mtBytes, int(cmaf.MaxBrowserBoxBytes))
	if len(mtFrags) < 4 {
		t.Fatalf("expected >= 4 fragments for long audio tail, got %d", len(mtFrags))
	}
	gotV, gotA := 0, 0
	for _, f := range mtFrags {
		if f.moofSize+f.mdatSize > 4096 {
			t.Fatalf("tail fragment size %d exceeds 4096 target", f.moofSize+f.mdatSize)
		}
		for _, tr := range f.tracks {
			switch tr.trackID {
			case 1:
				gotV += len(tr.samples)
			case 2:
				gotA += len(tr.samples)
			}
		}
	}
	if gotV != len(vShort) || gotA != len(aLong) {
		t.Fatalf("tail drain reconstructed (v=%d, a=%d), want (%d, %d)", gotV, gotA, len(vShort), len(aLong))
	}
}
