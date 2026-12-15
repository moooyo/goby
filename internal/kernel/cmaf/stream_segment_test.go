package cmaf_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
)

// virtualMP4ReaderAt synthesizes deterministic AVCC4 H.264 sample payloads at
// arbitrary offsets without holding a multi-megabyte fixture in memory.
type virtualMP4ReaderAt struct {
	baseOffset  int64
	sampleSizes []uint32
	sampleOffs  []int64
	fileSize    int64

	readCalls atomic.Int64
	readBytes atomic.Int64

	// Optional fault injection: fail any ReadAt touching offset >= failAtOffset.
	failAtOffset int64
	failErr      error
	truncateAt   int64
}

func newVirtualMP4Fixture(t testing.TB, sampleSizes []uint32, timescale uint32, frameDur uint32) (*virtualMP4ReaderAt, *cmaf.MultiAudioIndex) {
	t.Helper()
	const baseOff int64 = 4096
	offs := make([]int64, len(sampleSizes))
	cur := baseOff
	for i, sz := range sampleSizes {
		offs[i] = cur
		cur += int64(sz)
	}
	v := &virtualMP4ReaderAt{
		baseOffset:   baseOff,
		sampleSizes:  sampleSizes,
		sampleOffs:   offs,
		fileSize:     cur,
		failAtOffset: -1,
		truncateAt:   -1,
	}
	totalTicks := int64(len(sampleSizes)) * int64(frameDur)
	durMS := cmaf.RescaleInt64(totalTicks, cmaf.MillisecondsPerSecond, int64(timescale))
	built := &cmaftest.BuiltIndex{
		Container:     "mp4",
		DurationMS:    durMS,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     timescale,
			Duration:      uint64(totalTicks),
			Width:         1920,
			Height:        1080,
			CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			NALLengthSize: 4,
		},
		Keyframes: []cmaf.Keyframe{
			{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: baseOff},
		},
		MP4: &cmaftest.MP4IndexData{
			FileSize:       cur,
			MovieTimescale: 1000,
			MovieDuration:  uint64(durMS),
			Video: &cmaftest.MP4TrackTable{
				SampleCount:   uint32(len(sampleSizes)),
				SampleSizes:   sampleSizes,
				CO64:          []uint64{uint64(baseOff)},
				STSC:          []cmaftest.MP4STSCEntry{{FirstChunk: 1, SamplesPerChunk: uint32(len(sampleSizes))}},
				STSS:          []uint32{1},
				HasSTSS:       true,
				STTS:          []cmaftest.MP4STTSEntry{{Count: uint32(len(sampleSizes)), Delta: frameDur}},
				TotalDuration: totalTicks,
			},
		},
	}
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(virtual MP4): %v", err)
	}
	return v, idx
}

func (v *virtualMP4ReaderAt) sampleByteAt(sampleIdx int, inSample int64) byte {
	sz := int64(v.sampleSizes[sampleIdx])
	nalLen := uint32(sz - 4)
	switch inSample {
	case 0:
		return byte(nalLen >> 24)
	case 1:
		return byte(nalLen >> 16)
	case 2:
		return byte(nalLen >> 8)
	case 3:
		return byte(nalLen)
	case 4:
		if sampleIdx == 0 {
			return 0x65 // IDR slice
		}
		return 0x41 // non-IDR slice
	case 5:
		return byte(sampleIdx >> 8)
	case 6:
		return byte(sampleIdx)
	default:
		if inSample == sz-1 {
			return byte(0xA5 ^ byte(sampleIdx))
		}
		return byte((inSample + int64(sampleIdx)*17) & 0xFF)
	}
}

func (v *virtualMP4ReaderAt) ReadAt(p []byte, off int64) (int, error) {
	v.readCalls.Add(1)
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if v.failAtOffset >= 0 && off+int64(len(p)) > v.failAtOffset {
		return 0, v.failErr
	}
	limit := v.fileSize
	if v.truncateAt >= 0 && v.truncateAt < limit {
		limit = v.truncateAt
	}
	if off >= limit {
		return 0, io.EOF
	}
	want := len(p)
	var retErr error
	if off+int64(want) > limit {
		want = int(limit - off)
		retErr = io.EOF
	}
	v.readBytes.Add(int64(want))

	// Binary search the first sample intersecting off.
	lo, hi := 0, len(v.sampleOffs)
	for lo < hi {
		mid := (lo + hi) / 2
		if v.sampleOffs[mid]+int64(v.sampleSizes[mid]) <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pos := 0
	for pos < want {
		curOff := off + int64(pos)
		if curOff < v.baseOffset || lo >= len(v.sampleOffs) {
			p[pos] = 0
			pos++
			continue
		}
		sStart := v.sampleOffs[lo]
		sEnd := sStart + int64(v.sampleSizes[lo])
		if curOff < sStart {
			p[pos] = 0
			pos++
			continue
		}
		if curOff >= sEnd {
			lo++
			continue
		}
		inSample := curOff - sStart
		avail := int(min(sEnd-curOff, int64(want-pos)))
		// Fast-fill middle region and stamp exact header/trailer bytes.
		for k := 0; k < avail; k++ {
			p[pos+k] = v.sampleByteAt(lo, inSample+int64(k))
		}
		pos += avail
	}
	return want, retErr
}

// virtualMKVElement describes one EBML element inside a virtual MKV cluster.
type virtualMKVElement struct {
	off       int64
	header    []byte // EBML header + SimpleBlock header (or full small element)
	payloadSz int64
	sampleIdx int
	isVideo   bool
}

// virtualMKVReaderAt synthesizes a valid arbitrarily large Matroska cluster on
// the fly with O(frames) header descriptors and zero stored payload memory.
type virtualMKVReaderAt struct {
	clusterOff int64
	elements   []virtualMKVElement
	fileSize   int64

	readCalls    atomic.Int64
	readBytes    atomic.Int64
	failAtOffset int64
	failErr      error
	truncateAt   int64
}

func appendEBMLVINT4(dst []byte, v int64) []byte {
	u := uint32(v) | 0x10000000
	return binary.BigEndian.AppendUint32(dst, u)
}

func newVirtualMKVFixture(t testing.TB, videoSizes []int, audioCount int, audioSize int, frameDurMS int64) (*virtualMKVReaderAt, *cmaf.MultiAudioIndex) {
	t.Helper()
	const (
		clusterOff     int64  = 256
		timestampScale uint64 = 1_000_000 // 1ms ticks
	)

	// Build cluster child elements starting after Cluster ID(4) + VINT4(4) = 8 bytes.
	var elems []virtualMKVElement
	cur := clusterOff + 8

	// Cluster Timestamp = 0 (ID 0xE7, VINT size 0x81, value 0x00)
	tsElem := []byte{0xE7, 0x81, 0x00}
	elems = append(elems, virtualMKVElement{off: cur, header: tsElem})
	cur += int64(len(tsElem))

	for i, vsz := range videoSizes {
		relTS := int16(int64(i) * frameDurMS)
		flags := byte(0x00)
		if i == 0 {
			flags = 0x80 // keyframe on sample 0 only
		}
		blockLen := int64(4 + vsz) // trackVINT(1) + relTS(2) + flags(1) + payload
		hdr := make([]byte, 0, 12)
		hdr = append(hdr, 0xA3) // SimpleBlock
		hdr = appendEBMLVINT4(hdr, blockLen)
		hdr = append(hdr, 0x81) // TrackNumber = 1 (video)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(relTS))
		hdr = append(hdr, flags)
		elems = append(elems, virtualMKVElement{
			off:       cur,
			header:    hdr,
			payloadSz: int64(vsz),
			sampleIdx: i,
			isVideo:   true,
		})
		cur += int64(len(hdr)) + int64(vsz)

		if i < audioCount {
			aBlockLen := int64(4 + audioSize)
			aHdr := make([]byte, 0, 12)
			aHdr = append(aHdr, 0xA3)
			aHdr = appendEBMLVINT4(aHdr, aBlockLen)
			aHdr = append(aHdr, 0x82) // TrackNumber = 2 (audio)
			aHdr = binary.BigEndian.AppendUint16(aHdr, uint16(relTS))
			aHdr = append(aHdr, 0x80)
			elems = append(elems, virtualMKVElement{
				off:       cur,
				header:    aHdr,
				payloadSz: int64(audioSize),
				sampleIdx: i,
				isVideo:   false,
			})
			cur += int64(len(aHdr)) + int64(audioSize)
		}
	}

	clusterPayloadLen := cur - (clusterOff + 8)
	clusterHdr := make([]byte, 0, 8)
	clusterHdr = binary.BigEndian.AppendUint32(clusterHdr, 0x1F43B675) // Cluster ID
	clusterHdr = appendEBMLVINT4(clusterHdr, clusterPayloadLen)

	allElems := make([]virtualMKVElement, 0, len(elems)+1)
	allElems = append(allElems, virtualMKVElement{off: clusterOff, header: clusterHdr})
	allElems = append(allElems, elems...)

	v := &virtualMKVReaderAt{
		clusterOff:   clusterOff,
		elements:     allElems,
		fileSize:     cur,
		failAtOffset: -1,
		truncateAt:   -1,
	}

	durMS := int64(len(videoSizes)) * frameDurMS
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    durMS,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     90_000,
			Width:         1920,
			Height:        1080,
			CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			NALLengthSize: 4,
		},
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_AC3",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     1,
					Codec:       cmaf.CodecAC3,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    6,
					CodecConfig: []byte{0x08, 0x18, 0x00},
					Language:    "eng",
				},
			},
		},
		Keyframes: []cmaf.Keyframe{
			{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: clusterOff},
		},
		MKV: &cmaftest.MKVIndexData{
			FileSize:       cur,
			SegDataOffset:  clusterOff,
			SegEndOffset:   cur,
			TimestampScale: timestampScale,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: uint64(frameDurMS) * 1_000_000},
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2, DefaultDurNs: 21_333_333}},
			Cues:           []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: clusterOff}},
		},
	}
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex(virtual MKV): %v", err)
	}
	return v, idx
}

func (v *virtualMKVReaderAt) payloadByteAt(el virtualMKVElement, inPayload int64) byte {
	if !el.isVideo {
		return byte((inPayload + int64(el.sampleIdx)*13 + 0x33) & 0xFF)
	}
	nalLen := uint32(el.payloadSz - 4)
	switch inPayload {
	case 0:
		return byte(nalLen >> 24)
	case 1:
		return byte(nalLen >> 16)
	case 2:
		return byte(nalLen >> 8)
	case 3:
		return byte(nalLen)
	case 4:
		if el.sampleIdx == 0 {
			return 0x65
		}
		return 0x41
	case 5:
		return byte(el.sampleIdx >> 8)
	case 6:
		return byte(el.sampleIdx)
	default:
		if inPayload == el.payloadSz-1 {
			return byte(0x5A ^ byte(el.sampleIdx))
		}
		return byte((inPayload + int64(el.sampleIdx)*29) & 0xFF)
	}
}

func (v *virtualMKVReaderAt) ReadAt(p []byte, off int64) (int, error) {
	v.readCalls.Add(1)
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if v.failAtOffset >= 0 && off+int64(len(p)) > v.failAtOffset {
		return 0, v.failErr
	}
	limit := v.fileSize
	if v.truncateAt >= 0 && v.truncateAt < limit {
		limit = v.truncateAt
	}
	if off >= limit {
		return 0, io.EOF
	}
	want := len(p)
	var retErr error
	if off+int64(want) > limit {
		want = int(limit - off)
		retErr = io.EOF
	}
	v.readBytes.Add(int64(want))

	lo, hi := 0, len(v.elements)
	for lo < hi {
		mid := (lo + hi) / 2
		elEnd := v.elements[mid].off + int64(len(v.elements[mid].header)) + v.elements[mid].payloadSz
		if elEnd <= off {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	pos := 0
	for pos < want {
		curOff := off + int64(pos)
		if lo >= len(v.elements) {
			p[pos] = 0
			pos++
			continue
		}
		el := v.elements[lo]
		if curOff < el.off {
			p[pos] = 0
			pos++
			continue
		}
		hdrEnd := el.off + int64(len(el.header))
		elEnd := hdrEnd + el.payloadSz
		if curOff >= elEnd {
			lo++
			continue
		}
		if curOff < hdrEnd {
			n := copy(p[pos:want], el.header[curOff-el.off:])
			pos += n
			continue
		}
		inPayload := curOff - hdrEnd
		avail := int(min(elEnd-curOff, int64(want-pos)))
		for k := 0; k < avail; k++ {
			p[pos+k] = v.payloadByteAt(el, inPayload+int64(k))
		}
		pos += avail
	}
	return want, retErr
}

func TestStreamMediaSegment_MP4ParityAndEditListClamp(t *testing.T) {
	t.Parallel()

	// Build a multi-fragment MP4 with B-frame CTS offsets and a negative-DTS
	// edit list shift so both non-negative and clamped timing paths are verified.
	const numFrames = 24
	const frameSize = 8192
	sampleSizes := make([]uint32, numFrames)
	for i := range sampleSizes {
		sampleSizes[i] = frameSize
	}
	vReader, _ := newVirtualMP4Fixture(t, sampleSizes, 90_000, 3_750)
	built := &cmaftest.BuiltIndex{
		Container:     "mp4",
		DurationMS:    1000,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     90_000,
			Duration:      uint64(numFrames * 3_750),
			Width:         1920,
			Height:        1080,
			CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			NALLengthSize: 4,
		},
		Keyframes: []cmaf.Keyframe{{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: vReader.baseOffset}},
		MP4: &cmaftest.MP4IndexData{
			FileSize:       vReader.fileSize,
			MovieTimescale: 1000,
			MovieDuration:  1000,
			Video: &cmaftest.MP4TrackTable{
				SampleCount: numFrames,
				SampleSizes: sampleSizes,
				CO64:        []uint64{uint64(vReader.baseOffset)},
				STSC:        []cmaftest.MP4STSCEntry{{FirstChunk: 1, SamplesPerChunk: numFrames}},
				STSS:        []uint32{1},
				HasSTSS:     true,
				STTS:        []cmaftest.MP4STTSEntry{{Count: numFrames, Delta: 3_750}},
				CTTS: []cmaftest.MP4CTTSEntry{
					{Count: 6, Offset: 7_500},
					{Count: 6, Offset: 3_750},
					{Count: 6, Offset: 0},
					{Count: 6, Offset: 3_750},
				},
				TotalDuration: int64(numFrames * 3_750),
				EditShift:     -7_500,
				DTSShift:      -7_500,
				CTSShift:      0,
			},
		},
	}
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	segs := idx.Segments(4_000)
	budget := cmaf.FragmentBudget{
		MaxBoxBytes:      cmaf.MaxBrowserBoxBytes,
		TargetBytes:      48 << 10,
		TargetDurationMS: 400,
	}

	// Reference output from decoded samples re-muxed via BuildSingleTrackMediaSegmentWithBudget.
	refTrack, err := testReadVideoTrack(idx, vReader, segs[0])
	if err != nil {
		t.Fatalf("testReadVideoTrack: %v", err)
	}
	refBytes, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(7, refTrack, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget: %v", err)
	}

	// Dry-run estimate must match exact byte length with zero payload reads.
	readsBefore := vReader.readCalls.Load()
	est, ok := idx.EstimateVideoSegmentBytesWithBudget(segs[0], budget)
	if !ok || est != int64(len(refBytes)) {
		t.Fatalf("EstimateVideoSegmentBytesWithBudget = (%d, %v), want (%d, true)", est, ok, len(refBytes))
	}
	dryRes, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 7, segs[0], cmaf.DefaultCoalescePolicy(), budget, nil)
	if err != nil {
		t.Fatalf("dry-run StreamVideoMediaSegmentWithBudget: %v", err)
	}
	if vReader.readCalls.Load() != readsBefore {
		t.Fatalf("dry-run read %d calls, want 0", vReader.readCalls.Load()-readsBefore)
	}
	if dryRes.TotalBytes != len(refBytes) {
		t.Fatalf("dryRes.TotalBytes = %d, want %d", dryRes.TotalBytes, len(refBytes))
	}

	// Streaming output must be byte-for-byte identical.
	var streamed bytes.Buffer
	res, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 7, segs[0], cmaf.RemoteCoalescePolicy(), budget, func(frag []byte, meta cmaf.FragmentMeta) error {
		if meta.SegmentEstimatedBytes != int64(len(refBytes)) {
			t.Fatalf("frag %d SegmentEstimatedBytes = %d, want %d", meta.Index, meta.SegmentEstimatedBytes, len(refBytes))
		}
		streamed.Write(frag)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamVideoMediaSegmentWithBudget: %v", err)
	}
	if !bytes.Equal(streamed.Bytes(), refBytes) {
		t.Fatalf("streamed MP4 bytes differ from reference (got %d bytes, want %d bytes)", streamed.Len(), len(refBytes))
	}
	if res.FragmentCount < 4 || res.FragmentCount != dryRes.FragmentCount {
		t.Fatalf("FragmentCount = %d (dry=%d), want >= 4", res.FragmentCount, dryRes.FragmentCount)
	}
}

func TestStreamMediaSegment_MKVParityLargeStreamingClusterAndAudio(t *testing.T) {
	t.Parallel()

	// > 8 MiB MKV cluster forces walkMKVClusterSpanRefsStreaming (metadata-only
	// ReadAt scan) while still small enough to compare byte-for-byte against
	// ReadVideoSegment + BuildSingleTrackMediaSegmentWithBudget.
	videoSizes := make([]int, 36)
	for i := range videoSizes {
		videoSizes[i] = 256 << 10 // 36 * 256 KiB = 9 MiB (> 8 MiB mkvClusterSingleReadCap)
	}
	vReader, idx := newVirtualMKVFixture(t, videoSizes, 36, 512, 40)
	segs := idx.Segments(10_000)
	budget := cmaf.FragmentBudget{
		MaxBoxBytes:      cmaf.MaxBrowserBoxBytes,
		TargetBytes:      2 << 20, // 2 MiB target -> 5 fragments
		TargetDurationMS: 8_000,
	}

	// Video parity
	refVTrack, err := testReadVideoTrack(idx, vReader, segs[0])
	if err != nil {
		t.Fatalf("testReadVideoTrack: %v", err)
	}
	refVBytes, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(3, refVTrack, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget(video): %v", err)
	}

	var gotV bytes.Buffer
	vRes, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 3, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(frag []byte, meta cmaf.FragmentMeta) error {
		if meta.SegmentEstimatedBytes != int64(len(refVBytes)) {
			t.Fatalf("video frag %d SegmentEstimatedBytes = %d, want %d", meta.Index, meta.SegmentEstimatedBytes, len(refVBytes))
		}
		gotV.Write(frag)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamVideoMediaSegmentWithBudget(MKV): %v", err)
	}
	if !bytes.Equal(gotV.Bytes(), refVBytes) {
		t.Fatalf("MKV streamed video differs from reference (got %d, want %d)", gotV.Len(), len(refVBytes))
	}
	if vRes.FragmentCount < 4 {
		t.Fatalf("expected >= 4 MKV video fragments, got %d", vRes.FragmentCount)
	}

	// Audio parity inside the same > 8 MiB MKV cluster (proving targetTrackNum
	// skipping avoids reading the 9 MiB of video payloads!).
	refATrack, err := testReadAudioTrack(idx, vReader, 0, segs[0])
	if err != nil {
		t.Fatalf("testReadAudioTrack: %v", err)
	}
	refABytes, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(3, refATrack, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget(audio): %v", err)
	}

	bytesBeforeAudio := vReader.readBytes.Load()
	var gotA bytes.Buffer
	if _, err := idx.StreamAudioMediaSegmentWithBudget(vReader, 0, 3, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(frag []byte, _ cmaf.FragmentMeta) error {
		gotA.Write(frag)
		return nil
	}); err != nil {
		t.Fatalf("StreamAudioMediaSegmentWithBudget(MKV): %v", err)
	}
	if !bytes.Equal(gotA.Bytes(), refABytes) {
		t.Fatalf("MKV streamed audio differs from reference")
	}
	audioReadBytes := vReader.readBytes.Load() - bytesBeforeAudio
	if audioReadBytes > 512<<10 {
		t.Fatalf("audio streaming read %d bytes from 9 MiB cluster, expected < 512 KiB (video blocks must be skipped)", audioReadBytes)
	}

	// Raw audio GBRA parity
	refRaw, err := idx.BuildRawAudioSegment(vReader, 0, segs[0])
	if err != nil {
		t.Fatalf("BuildRawAudioSegment: %v", err)
	}
	var gotRaw bytes.Buffer
	rawTotal, err := idx.StreamRawAudioSegmentWithPolicy(vReader, 0, segs[0], cmaf.DefaultCoalescePolicy(), func(chunk []byte, totalBytes int64) error {
		if totalBytes != int64(len(refRaw)) {
			t.Fatalf("raw audio totalBytes = %d, want %d", totalBytes, len(refRaw))
		}
		gotRaw.Write(chunk)
		return nil
	})
	if err != nil {
		t.Fatalf("StreamRawAudioSegmentWithPolicy: %v", err)
	}
	if rawTotal != int64(len(refRaw)) || !bytes.Equal(gotRaw.Bytes(), refRaw) {
		t.Fatalf("MKV streamed raw audio differs from reference")
	}
}

func TestStreamMediaSegment_UpfrontOversizedSampleEmitsZeroFragments(t *testing.T) {
	t.Parallel()

	oversizedSampleBytes := int(cmaf.MaxBrowserBoxBytes) - 7 // mdat = 32 MiB + 1 byte

	t.Run("MP4_late_oversized_sample_never_reads_payload", func(t *testing.T) {
		t.Parallel()
		sizes := []uint32{
			4 << 20, 4 << 20, 4 << 20, // enough for >1 fragment before offending sample
			uint32(oversizedSampleBytes),
			1 << 20,
		}
		vReader, idx := newVirtualMP4Fixture(t, sizes, 90_000, 3_750)
		segs := idx.Segments(10_000)

		emitted := 0
		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.RemoteCoalescePolicy(), cmaf.DefaultFragmentBudget(), func(_ []byte, _ cmaf.FragmentMeta) error {
			emitted++
			return nil
		})
		if emitted != 0 {
			t.Fatalf("expected 0 emitted fragments on deterministic oversize, got %d", emitted)
		}
		if !errors.Is(err, cmaf.ErrSampleTooLarge) || !errors.Is(err, cmaf.ErrUnsupported) {
			t.Fatalf("expected ErrSampleTooLarge/ErrUnsupported, got %v", err)
		}
		var ov cmaf.ErrOversizedSample
		if !errors.As(err, &ov) || ov.SampleIndex != 3 || ov.BoxType != "mdat" {
			t.Fatalf("unexpected ErrOversizedSample: %+v (err=%v)", ov, err)
		}
		if vReader.readCalls.Load() != 0 {
			t.Fatalf("expected 0 payload ReadAt calls on upfront MP4 oversize detection, got %d", vReader.readCalls.Load())
		}
	})

	t.Run("MKV_late_oversized_sample_never_reads_32MiB_payload", func(t *testing.T) {
		t.Parallel()
		sizes := []int{
			4 << 20, 4 << 20, 4 << 20,
			oversizedSampleBytes,
			1 << 20,
		}
		vReader, idx := newVirtualMKVFixture(t, sizes, 0, 0, 40)
		segs := idx.Segments(10_000)

		emitted := 0
		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), func(_ []byte, _ cmaf.FragmentMeta) error {
			emitted++
			return nil
		})
		if emitted != 0 {
			t.Fatalf("expected 0 emitted fragments on MKV deterministic oversize, got %d", emitted)
		}
		if !errors.Is(err, cmaf.ErrSampleTooLarge) || !errors.Is(err, cmaf.ErrUnsupported) {
			t.Fatalf("expected ErrSampleTooLarge/ErrUnsupported, got %v", err)
		}
		if vReader.readBytes.Load() > 4096 {
			t.Fatalf("expected only header reads (<4 KiB) on MKV oversize detection, read %d bytes", vReader.readBytes.Load())
		}
	})
}

func TestStreamMediaSegment_IOErrorAndTruncationNeverMistakenForEOS(t *testing.T) {
	t.Parallel()

	ioBoom := errors.New("simulated storage read failure")

	t.Run("MP4_mid_stream_io_error", func(t *testing.T) {
		t.Parallel()
		sizes := make([]uint32, 30)
		for i := range sizes {
			sizes[i] = 512 << 10 // 15 MiB total
		}
		vReader, idx := newVirtualMP4Fixture(t, sizes, 90_000, 3_750)
		vReader.failAtOffset = vReader.sampleOffs[18]
		vReader.failErr = ioBoom
		segs := idx.Segments(10_000)

		budget := cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 4 << 20}
		emitted := 0
		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(_ []byte, _ cmaf.FragmentMeta) error {
			emitted++
			return nil
		})
		if !errors.Is(err, ioBoom) {
			t.Fatalf("expected ioBoom, got %v", err)
		}
		if emitted == 0 {
			t.Fatalf("expected >= 1 fragment emitted before mid-stream failure")
		}
	})

	t.Run("MP4_mid_stream_truncation", func(t *testing.T) {
		t.Parallel()
		sizes := make([]uint32, 30)
		for i := range sizes {
			sizes[i] = 512 << 10
		}
		vReader, idx := newVirtualMP4Fixture(t, sizes, 90_000, 3_750)
		vReader.truncateAt = vReader.sampleOffs[20] + 1024
		segs := idx.Segments(10_000)

		budget := cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 4 << 20}
		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(_ []byte, _ cmaf.FragmentMeta) error {
			return nil
		})
		if err == nil {
			t.Fatal("expected error on truncated MP4 source, got nil (false EOS)")
		}
	})

	t.Run("MKV_large_cluster_header_io_error", func(t *testing.T) {
		t.Parallel()
		sizes := make([]int, 36)
		for i := range sizes {
			sizes[i] = 256 << 10 // 9 MiB cluster
		}
		vReader, idx := newVirtualMKVFixture(t, sizes, 0, 0, 40)
		vReader.failAtOffset = vReader.elements[20].off
		vReader.failErr = ioBoom
		segs := idx.Segments(10_000)

		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), func(_ []byte, _ cmaf.FragmentMeta) error {
			return nil
		})
		if !errors.Is(err, ioBoom) {
			t.Fatalf("expected ioBoom on MKV cluster scan error, got %v (must not swallow as EOS)", err)
		}
	})

	t.Run("MKV_large_cluster_truncation", func(t *testing.T) {
		t.Parallel()
		sizes := make([]int, 36)
		for i := range sizes {
			sizes[i] = 256 << 10 // 9 MiB cluster
		}
		vReader, idx := newVirtualMKVFixture(t, sizes, 0, 0, 40)
		vReader.truncateAt = vReader.elements[25].off + 64
		segs := idx.Segments(10_000)

		_, err := idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), func(_ []byte, _ cmaf.FragmentMeta) error {
			return nil
		})
		if err == nil {
			t.Fatal("expected error on truncated MKV cluster, got nil (false EOS)")
		}
	})
}

func TestStreamMediaSegment_Large96MiBSingleGOPBoundedMemory(t *testing.T) {
	// Not parallel so runtime.ReadMemStats measures this test's live heap cleanly.
	const (
		numFrames = 240
		frameSize = 400 << 10 // 400 KiB * 240 = ~93.75 MiB single GOP (> 64 MiB cache cap, > 32 MiB box cap)
		maxLiveMB = 48        // strictly bounded well below the 93.75 MiB segment size
	)

	verifyStreaming := func(t *testing.T, name string, stream func(emit func([]byte, cmaf.FragmentMeta) error) (cmaf.SegmentBuildResult, error), expectedTailXOR byte) {
		t.Helper()
		runtime.GC()
		var baseMS runtime.MemStats
		runtime.ReadMemStats(&baseMS)

		var (
			peakDelta   uint64
			totalBytes  int64
			totalSample int
			expectedDTS uint64
			expectedSeq uint32 = 1
		)
		res, err := stream(func(frag []byte, meta cmaf.FragmentMeta) error {
			if meta.SequenceNumber != expectedSeq {
				t.Fatalf("%s frag %d seq = %d, want %d", name, meta.Index, meta.SequenceNumber, expectedSeq)
			}
			expectedSeq++
			if meta.Index == 0 && !meta.StartsWithSync {
				t.Fatalf("%s frag 0 must start with sync", name)
			}
			if meta.Index > 0 && meta.StartsWithSync {
				t.Fatalf("%s frag %d must not fabricate sync flag", name, meta.Index)
			}
			if int64(meta.MoofBytes) > cmaf.MaxBrowserBoxBytes || int64(meta.MdatBytes) > cmaf.MaxBrowserBoxBytes {
				t.Fatalf("%s frag %d box exceeds 32 MiB: moof=%d mdat=%d", name, meta.Index, meta.MoofBytes, meta.MdatBytes)
			}

			// Verify ISO BMFF box structure & sample signatures for every fragment.
			boxes := parseBoxTree(t, frag)
			moofIdx := 0
			if meta.Index == 0 {
				if len(boxes) != 3 || boxes[0].typ != "styp" || boxes[1].typ != "moof" || boxes[2].typ != "mdat" {
					t.Fatalf("%s frag 0 unexpected boxes: len=%d", name, len(boxes))
				}
				moofIdx = 1
			} else {
				if len(boxes) != 2 || boxes[0].typ != "moof" || boxes[1].typ != "mdat" {
					t.Fatalf("%s frag %d unexpected boxes: len=%d", name, meta.Index, len(boxes))
				}
			}
			mdat := boxes[moofIdx+1]
			if mdat.size > int(cmaf.MaxBrowserBoxBytes) {
				t.Fatalf("%s frag %d mdat size %d exceeds 32 MiB", name, meta.Index, mdat.size)
			}
			trMeta := meta.Tracks[0]
			if trMeta.BaseMediaDecodeTime != expectedDTS {
				t.Fatalf("%s frag %d tfdt = %d, want %d", name, meta.Index, trMeta.BaseMediaDecodeTime, expectedDTS)
			}
			expectedDTS += trMeta.DurationTicks

			// Verify every frame's deterministic start/end signature inside mdat.
			payloadOff := mdat.offset + 8
			for s := 0; s < trMeta.SampleCount; s++ {
				sIdx := trMeta.SampleStart + s
				frameBytes := frag[payloadOff : payloadOff+frameSize]
				if binary.BigEndian.Uint32(frameBytes[0:4]) != uint32(frameSize-4) {
					t.Fatalf("%s sample %d corrupt AVCC length", name, sIdx)
				}
				if frameBytes[5] != byte(sIdx>>8) || frameBytes[6] != byte(sIdx) {
					t.Fatalf("%s sample %d header tag mismatch", name, sIdx)
				}
				if frameBytes[frameSize-1] != byte(expectedTailXOR^byte(sIdx)) {
					t.Fatalf("%s sample %d tail tag mismatch", name, sIdx)
				}
				payloadOff += frameSize
			}
			totalSample += trMeta.SampleCount
			totalBytes += int64(len(frag))

			// Sample live heap periodically during emission.
			if meta.Index%3 == 0 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > baseMS.HeapAlloc {
					delta := ms.HeapAlloc - baseMS.HeapAlloc
					if delta > peakDelta {
						peakDelta = delta
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("%s StreamVideoMediaSegmentWithBudget: %v", name, err)
		}
		if totalSample != numFrames {
			t.Fatalf("%s emitted %d samples, want %d", name, totalSample, numFrames)
		}
		if res.FragmentCount < 10 {
			t.Fatalf("%s expected >= 10 fragments for ~94 MiB segment, got %d", name, res.FragmentCount)
		}
		if totalBytes < 90<<20 {
			t.Fatalf("%s totalBytes = %d, want >= 90 MiB", name, totalBytes)
		}
		if peakDelta > maxLiveMB<<20 {
			t.Fatalf("%s peak live HeapAlloc delta = %.1f MiB while streaming %.1f MiB segment (want <= %d MiB)",
				name, float64(peakDelta)/(1<<20), float64(totalBytes)/(1<<20), maxLiveMB)
		}
	}

	t.Run("MP4_94MiB", func(t *testing.T) {
		sizes := make([]uint32, numFrames)
		for i := range sizes {
			sizes[i] = frameSize
		}
		vReader, idx := newVirtualMP4Fixture(t, sizes, 90_000, 3_750)
		segs := idx.Segments(15_000)
		verifyStreaming(t, "MP4", func(emit func([]byte, cmaf.FragmentMeta) error) (cmaf.SegmentBuildResult, error) {
			return idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.RemoteCoalescePolicy(), cmaf.DefaultFragmentBudget(), emit)
		}, 0xA5)
	})

	t.Run("MKV_94MiB", func(t *testing.T) {
		sizes := make([]int, numFrames)
		for i := range sizes {
			sizes[i] = frameSize
		}
		vReader, idx := newVirtualMKVFixture(t, sizes, 0, 0, 41)
		segs := idx.Segments(15_000)
		verifyStreaming(t, "MKV", func(emit func([]byte, cmaf.FragmentMeta) error) (cmaf.SegmentBuildResult, error) {
			return idx.StreamVideoMediaSegmentWithBudget(vReader, 1, segs[0], cmaf.DefaultCoalescePolicy(), cmaf.DefaultFragmentBudget(), emit)
		}, 0x5A)
	})
}

func TestStreamMediaSegment_MKVAllLacingModesBlockGroupAndBFrames(t *testing.T) {
	t.Parallel()

	// Build an in-memory MKV cluster > 8 MiB (using a large Void element before
	// the blocks) so walkMKVClusterSpanRefsStreaming exercises BlockGroup
	// (ReferenceBlock + BlockDuration), B-frame reordering, and all 4 Matroska
	// lacing modes (None, Xiph, Fixed, EBML) with Opus duration inspection.
	const (
		clusterOff     int64  = 64
		timestampScale uint64 = 1_000_000
	)
	var payload bytes.Buffer

	// Cluster Timestamp = 0
	payload.Write([]byte{0xE7, 0x81, 0x00})

	// 8.5 MiB Void element forces > mkvClusterSingleReadCap streaming path.
	const voidLen = (8 << 20) + (512 << 10)
	payload.WriteByte(0xEC) // Void ID
	payload.Write(appendEBMLVINT4(nil, voidLen))
	payload.Write(make([]byte, voidLen))

	makeAVCC4 := func(tag byte, isIDR bool, bodyLen int) []byte {
		b := make([]byte, 4+bodyLen)
		binary.BigEndian.PutUint32(b[0:4], uint32(bodyLen))
		if isIDR {
			b[4] = 0x65
		} else {
			b[4] = 0x41
		}
		for i := 5; i < len(b); i++ {
			b[i] = tag ^ byte(i)
		}
		return b
	}
	writeEBMLChild := func(dst *bytes.Buffer, id byte, body []byte) {
		dst.WriteByte(id)
		dst.Write(appendEBMLVINT4(nil, int64(len(body))))
		dst.Write(body)
	}
	writeVideoBlockGroup := func(relTS int16, dur uint64, hasRef bool, frame []byte) {
		var grp bytes.Buffer
		var blk bytes.Buffer
		blk.WriteByte(0x81) // track 1
		_ = binary.Write(&blk, binary.BigEndian, relTS)
		blk.WriteByte(0x00) // lacing = none
		blk.Write(frame)
		writeEBMLChild(&grp, 0xA1, blk.Bytes())
		writeEBMLChild(&grp, 0x9B, []byte{byte(dur)})
		if hasRef {
			writeEBMLChild(&grp, 0xFB, []byte{0xD8}) // -40ms ref
		}
		writeEBMLChild(&payload, 0xA0, grp.Bytes())
	}

	// B-frame pyramid in decode order: I(0), P(120), B(40), B(80), P(240), B(160), B(200)
	writeVideoBlockGroup(0, 40, false, makeAVCC4(0x10, true, 512))
	writeVideoBlockGroup(120, 40, true, makeAVCC4(0x20, false, 512))
	writeVideoBlockGroup(40, 40, true, makeAVCC4(0x30, false, 512))
	writeVideoBlockGroup(80, 40, true, makeAVCC4(0x40, false, 512))
	writeVideoBlockGroup(240, 40, true, makeAVCC4(0x50, false, 512))
	writeVideoBlockGroup(160, 40, true, makeAVCC4(0x60, false, 512))
	writeVideoBlockGroup(200, 40, true, makeAVCC4(0x70, false, 512))

	// Opus packets (TOC 0xFC => 20ms CELT fullband, code 0 = 1 frame).
	makeOpus := func(tag byte, n int) []byte {
		b := make([]byte, n)
		b[0] = 0xFC
		for i := 1; i < n; i++ {
			b[i] = tag + byte(i)
		}
		return b
	}
	writeSimpleBlock := func(relTS int16, lacing byte, body []byte) {
		var blk bytes.Buffer
		blk.WriteByte(0x82) // track 2 (Opus audio)
		_ = binary.Write(&blk, binary.BigEndian, relTS)
		blk.WriteByte(0x80 | (lacing << 1))
		blk.Write(body)
		writeEBMLChild(&payload, 0xA3, blk.Bytes())
	}

	// 1. Lacing None
	writeSimpleBlock(0, 0, makeOpus(0x01, 48))
	// 2. Lacing Xiph (3 frames: 300B, 40B, 60B; 300 = 255 + 45)
	var xiph bytes.Buffer
	xiph.Write([]byte{2, 255, 45, 40})
	xiph.Write(makeOpus(0x11, 300))
	xiph.Write(makeOpus(0x12, 40))
	xiph.Write(makeOpus(0x13, 60))
	writeSimpleBlock(20, 1, xiph.Bytes())
	// 3. Lacing Fixed (2 frames of 64B each)
	var fixed bytes.Buffer
	fixed.WriteByte(1) // numFrames-1 = 1 -> 2 frames
	fixed.Write(makeOpus(0x21, 64))
	fixed.Write(makeOpus(0x22, 64))
	writeSimpleBlock(80, 2, fixed.Bytes())
	// 4. Lacing EBML (3 frames: 50B, 40B (delta -10), 70B)
	var ebml bytes.Buffer
	ebml.WriteByte(2)          // 3 frames
	ebml.WriteByte(0x80 | 50)  // first size = 50
	ebml.WriteByte(0x80 | 53)  // signed 1-byte VINT bias=63 => 53-63 = -10 => 40
	ebml.Write(makeOpus(0x31, 50))
	ebml.Write(makeOpus(0x32, 40))
	ebml.Write(makeOpus(0x33, 70))
	writeSimpleBlock(120, 3, ebml.Bytes())

	var fileBuf bytes.Buffer
	fileBuf.Write(make([]byte, clusterOff))
	fileBuf.Write([]byte{0x1F, 0x43, 0xB6, 0x75})
	fileBuf.Write(appendEBMLVINT4(nil, int64(payload.Len())))
	fileBuf.Write(payload.Bytes())

	raw := fileBuf.Bytes()
	r := bytes.NewReader(raw)
	opusHead := []byte{'O', 'p', 'u', 's', 'H', 'e', 'a', 'd', 1, 2, 0, 0, 0x80, 0xBB, 0, 0, 0, 0, 0}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    280,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     90_000,
			Width:         1280,
			Height:        720,
			CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			NALLengthSize: 4,
		},
		AudioTracks: []cmaf.MultiAudioTrack{
			{
				ContainerTrackIndex: 1,
				TrackNumber:         2,
				CodecID:             "A_OPUS",
				CMAFMuxable:         true,
				Config: cmaf.TrackConfig{
					TrackID:     1,
					Codec:       cmaf.CodecOpus,
					Timescale:   48_000,
					SampleRate:  48_000,
					Channels:    2,
					CodecConfig: opusHead,
					Language:    "eng",
				},
			},
		},
		Keyframes: []cmaf.Keyframe{{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: clusterOff}},
		MKV: &cmaftest.MKVIndexData{
			FileSize:       int64(len(raw)),
			SegDataOffset:  clusterOff,
			SegEndOffset:   int64(len(raw)),
			TimestampScale: timestampScale,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: 40_000_000},
			Audios:         []*cmaftest.MKVTrackInfo{{TrackNumber: 2}},
			Cues:           []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: clusterOff}},
		},
	}
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	segs := idx.Segments(4_000)
	budget := cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 1500, TargetDurationMS: 120}

	// Video parity (B-frame pyramid + BlockGroup)
	refVTr, err := testReadVideoTrack(idx, r, segs[0])
	if err != nil {
		t.Fatalf("testReadVideoTrack: %v", err)
	}
	refV, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, refVTr, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget(video): %v", err)
	}
	var gotV bytes.Buffer
	if _, err := idx.StreamVideoMediaSegmentWithBudget(r, 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(frag []byte, _ cmaf.FragmentMeta) error {
		gotV.Write(frag)
		return nil
	}); err != nil {
		t.Fatalf("StreamVideoMediaSegmentWithBudget: %v", err)
	}
	if !bytes.Equal(gotV.Bytes(), refV) {
		t.Fatalf("MKV B-frame BlockGroup streamed video differs from reference")
	}

	// Audio parity (all 4 lacing modes + Opus duration inspection)
	refATr, err := testReadAudioTrack(idx, r, 0, segs[0])
	if err != nil {
		t.Fatalf("testReadAudioTrack: %v", err)
	}
	refA, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(1, refATr, budget)
	if err != nil {
		t.Fatalf("BuildSingleTrackMediaSegmentWithBudget(audio): %v", err)
	}
	var gotA bytes.Buffer
	if _, err := idx.StreamAudioMediaSegmentWithBudget(r, 0, 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(frag []byte, _ cmaf.FragmentMeta) error {
		gotA.Write(frag)
		return nil
	}); err != nil {
		t.Fatalf("StreamAudioMediaSegmentWithBudget: %v", err)
	}
	if !bytes.Equal(gotA.Bytes(), refA) {
		t.Fatalf("MKV 4-lacing Opus streamed audio differs from reference")
	}
}

type countingSpanReaderAt struct {
	data      []byte
	readCalls atomic.Int64
	spanCalls atomic.Int64
}

func (c *countingSpanReaderAt) ReadAt(p []byte, off int64) (int, error) {
	c.readCalls.Add(1)
	if off < 0 || off >= int64(len(c.data)) {
		return 0, io.EOF
	}
	n := copy(p, c.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (c *countingSpanReaderAt) ReadSpan(off, length int64) ([]byte, error) {
	c.spanCalls.Add(1)
	if off < 0 || length < 0 || off+length > int64(len(c.data)) {
		return nil, io.ErrUnexpectedEOF
	}
	return c.data[off : off+length], nil
}

func TestStreamMediaSegment_MKVSingleReadClusterZeroDoubleRead(t *testing.T) {
	t.Parallel()

	// Build a full-track MKV with 2 cues, each cluster well under mkvClusterSingleReadCap (8 MiB).
	mkvData, built := buildFullTrackSyntheticMKV(t)
	idx, err := cmaftest.UnmarshalBuiltIndex(built)
	if err != nil {
		t.Fatalf("UnmarshalBuiltIndex: %v", err)
	}
	segs := idx.Segments(4000)
	if len(segs) < 2 {
		t.Fatalf("expected >= 2 MKV segments, got %d", len(segs))
	}

	// 1. Video seg 0: scans cue 0 + cue 1 (stops at cue 1's keyframe), zero second ReadAt for payloads!
	crV := &countingReaderAt{r: bytes.NewReader(mkvData)}
	vSeg, err := idx.BuildVideoMediaSegment(crV, 1, segs[0])
	if err != nil || len(vSeg) == 0 {
		t.Fatalf("BuildVideoMediaSegment(seg 0): len=%d err=%v", len(vSeg), err)
	}
	// Cue 0 cluster + cue 1 cluster header/keyframe scan = at most 2 ReadAt calls (never a second read per frame!).
	if crV.calls > 2 {
		t.Fatalf("MKV video seg 0 issued %d ReadAt calls (double-read regression; want <= 2)", crV.calls)
	}

	// Video last seg (1 cluster, no lookahead cue): MUST issue literally 1 ReadAt call!
	lastSeg := segs[len(segs)-1]
	crVLast := &countingReaderAt{r: bytes.NewReader(mkvData)}
	vLast, err := idx.BuildVideoMediaSegment(crVLast, 2, lastSeg)
	if err != nil || len(vLast) == 0 {
		t.Fatalf("BuildVideoMediaSegment(last): len=%d err=%v", len(vLast), err)
	}
	if crVLast.calls != 1 {
		t.Fatalf("MKV video single-cluster segment issued %d ReadAt calls, want exactly 1 (zero double-read)", crVLast.calls)
	}

	// 2. CMAF Audio seg 0 (track 0 = AAC): scans cue 0 + cue 1 (+1 lookahead) = at most 2 ReadAt calls, zero payload re-read!
	crA := &countingReaderAt{r: bytes.NewReader(mkvData)}
	aSeg, err := idx.BuildAudioMediaSegment(crA, 0, 1, segs[0])
	if err != nil || len(aSeg) == 0 {
		t.Fatalf("BuildAudioMediaSegment(seg 0): len=%d err=%v", len(aSeg), err)
	}
	if crA.calls > 2 {
		t.Fatalf("MKV audio seg 0 issued %d ReadAt calls (double-read regression; want <= 2)", crA.calls)
	}

	// 3. Raw Audio (GBRA TrueHD track 1) seg 0: zero payload re-read!
	crRaw := &countingReaderAt{r: bytes.NewReader(mkvData)}
	rawSeg, err := idx.BuildRawAudioSegment(crRaw, 1, segs[0])
	if err != nil || len(rawSeg) == 0 {
		t.Fatalf("BuildRawAudioSegment(seg 0): len=%d err=%v", len(rawSeg), err)
	}
	if crRaw.calls > 2 {
		t.Fatalf("MKV raw audio seg 0 issued %d ReadAt calls (double-read regression; want <= 2)", crRaw.calls)
	}
	parsedRaw, err := cmaf.UnmarshalRawAudioSegment(rawSeg)
	if err != nil || len(parsedRaw.Packets) == 0 {
		t.Fatalf("UnmarshalRawAudioSegment: %v pkts=%d", err, len(parsedRaw.Packets))
	}
}

func TestStreamMediaSegment_MP4DirectMdatAndNormalizeFallbackParity(t *testing.T) {
	t.Parallel()

	// 1. Gapped/interleaved MP4 chunks: verify plain io.ReaderAt (scratch reuse) and
	// SpanReaderAt (borrowed span) produce byte-identical fMP4 matching BuildSingleTrackMediaSegmentWithBudget.
	t.Run("GappedAndSpanReaderAt", func(t *testing.T) {
		const n = 24
		samples := make([][]byte, n)
		for i := range n {
			nal := make([]byte, 512)
			nal[0] = 0x41
			if i%12 == 0 {
				nal[0] = 0x65
			}
			nal[1] = byte(i)
			nal[len(nal)-1] = byte(0xC3 ^ i)
			samples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
		}
		mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
			MovieTimescale:   90_000,
			MovieDuration:    90_000 * 2,
			GapBetweenChunks: 4 << 10, // <= CoalesceMaxGapBytes so batches have gaps
			Video: &cmaftest.SyntheticMP4TrackSpec{
				ContainerTrackIndex: 0,
				Config: cmaf.TrackConfig{
					TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000,
					Width: 1280, Height: 720, CodecConfig: sampleAVCC(4), NALLengthSize: 4,
				},
				STTS:        []cmaftest.MP4STTSEntry{{Count: n, Delta: 3750}},
				STSS:        []uint32{1, 13},
				Samples:     samples,
				ChunkStride: 2,
			},
		})
		idx, err := cmaftest.UnmarshalBuiltIndex(built)
		if err != nil {
			t.Fatalf("UnmarshalBuiltIndex: %v", err)
		}
		segs := idx.Segments(1_000)
		budget := cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 4 << 10, TargetDurationMS: 500}

		for segIdx, seg := range segs {
			plainOut, err := idx.BuildVideoMediaSegmentWithBudget(bytes.NewReader(mp4Bytes), uint32(segIdx+1), seg, cmaf.DefaultCoalescePolicy(), budget)
			if err != nil {
				t.Fatalf("plain seg %d: %v", segIdx, err)
			}
			sr := &countingSpanReaderAt{data: mp4Bytes}
			spanOut, err := idx.BuildVideoMediaSegmentWithBudget(sr, uint32(segIdx+1), seg, cmaf.DefaultCoalescePolicy(), budget)
			if err != nil {
				t.Fatalf("span seg %d: %v", segIdx, err)
			}
			if sr.spanCalls.Load() == 0 {
				t.Fatalf("seg %d: expected SpanReaderAt.ReadSpan to be invoked for gapped batch", segIdx)
			}
			if !bytes.Equal(plainOut, spanOut) {
				t.Fatalf("seg %d: plain vs SpanReaderAt bytes differ", segIdx)
			}
			// Admission helper must agree with exact EstimateVideoSegmentBytes across boundary.
			exact, ok := idx.EstimateVideoSegmentBytes(seg)
			if !ok {
				t.Fatalf("EstimateVideoSegmentBytes(%d) returned false", segIdx)
			}
			for _, tc := range []struct {
				limit      int64
				wantCached bool
				wantExceed bool
			}{
				{exact - 1, false, true},
				{exact, true, false},
				{exact + 1, true, false},
				{exact + 1<<20, true, false},
				{128, false, true},
			} {
				useCached, knownExceeds, _, aok := idx.CheckVideoSegmentAdmission(seg, tc.limit)
				if !aok || useCached != tc.wantCached || knownExceeds != tc.wantExceed {
					t.Fatalf("seg %d CheckVideoSegmentAdmission(limit=%d, exact=%d) = (%v,%v,%v), want (%v,%v,true)",
						segIdx, tc.limit, exact, useCached, knownExceeds, aok, tc.wantCached, tc.wantExceed)
				}
			}
		}
	})

	// 2. Normalization fallback cases: HEVC in-band VPS/SPS/PPS (shrink), AV1 TD OBU on
	// fragment > 0 (mid-segment shrink handoff), AAC ADTS (shrink), 2-byte AVCC (expand),
	// and 4-byte Annex-B (in-place same-size rewrite).
	t.Run("NormalizeFallbackCases", func(t *testing.T) {
		verifyCase := func(t *testing.T, name string, cfg cmaf.TrackConfig, rawSamples [][]byte, stss []uint32, segIdx int, budget cmaf.FragmentBudget) {
			t.Helper()
			mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
				MovieTimescale: cfg.Timescale,
				MovieDuration:  uint64(len(rawSamples)) * 3000,
				Video: &cmaftest.SyntheticMP4TrackSpec{
					ContainerTrackIndex: 0,
					Config:              cfg,
					STTS:                []cmaftest.MP4STTSEntry{{Count: uint32(len(rawSamples)), Delta: 3000}},
					STSS:                stss,
					Samples:             rawSamples,
					ChunkStride:         4,
				},
			})
			idx, err := cmaftest.UnmarshalBuiltIndex(built)
			if err != nil {
				t.Fatalf("%s UnmarshalBuiltIndex: %v", name, err)
			}
			segs := idx.Segments(200)
			if segIdx >= len(segs) {
				t.Fatalf("%s segIdx=%d out of range len=%d", name, segIdx, len(segs))
			}
			seg := segs[segIdx]

			// Build reference from ground-truth normalized samples.
			refSamples := make([]cmaf.Sample, 0, seg.EndVideoSample-seg.StartVideoSample)
			for i := seg.StartVideoSample; i < seg.EndVideoSample; i++ {
				norm, err := cmaf.NormalizeSample(cfg, rawSamples[i])
				if err != nil {
					t.Fatalf("%s NormalizeSample[%d]: %v", name, i, err)
				}
				isSync := false
				for _, s := range stss {
					if int(s-1) == i {
						isSync = true
						break
					}
				}
				refSamples = append(refSamples, cmaf.Sample{
					Data:     norm,
					Duration: 3000,
					IsSync:   isSync,
				})
			}
			refTrack := cmaf.SegmentTrack{
				TrackID:             1,
				Codec:               cfg.Codec,
				Timescale:           cfg.Timescale,
				BaseMediaDecodeTime: uint64(seg.StartVideoSample) * 3000,
				Samples:             refSamples,
			}
			wantBytes, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(5, refTrack, budget)
			if err != nil {
				t.Fatalf("%s BuildSingleTrackMediaSegmentWithBudget: %v", name, err)
			}
			gotBytes, err := idx.BuildVideoMediaSegmentWithBudget(bytes.NewReader(mp4Bytes), 5, seg, cmaf.DefaultCoalescePolicy(), budget)
			if err != nil {
				t.Fatalf("%s BuildVideoMediaSegmentWithBudget: %v", name, err)
			}
			if !bytes.Equal(gotBytes, wantBytes) {
				t.Fatalf("%s byte mismatch: got %d bytes, want %d bytes", name, len(gotBytes), len(wantBytes))
			}
		}

		// HEVC with in-band SPS (NAL type 33) on segment 1 keyframe (non-zero baseDTS + shrink).
		hevcCfg := cmaf.TrackConfig{
			TrackID: 1, Codec: cmaf.CodecHEVC, Timescale: 90_000,
			Width: 1920, Height: 1080, CodecConfig: sampleHVCC(1, false, 0x60000000, 93, 0xB0, 4), NALLengthSize: 4,
		}
		hevcSamples := make([][]byte, 16)
		for i := range hevcSamples {
			sliceNAL := append([]byte{byte(1 << 1), 0x01}, bytes.Repeat([]byte{byte(i)}, 600)...)
			if i%8 == 0 {
				sliceNAL[0] = byte(19 << 1) // IDR
				spsNAL := []byte{byte(33 << 1), 0x01, 0xAA, 0xBB, 0xCC}
				var buf []byte
				buf = binary.BigEndian.AppendUint32(buf, uint32(len(spsNAL)))
				buf = append(buf, spsNAL...)
				buf = binary.BigEndian.AppendUint32(buf, uint32(len(sliceNAL)))
				buf = append(buf, sliceNAL...)
				hevcSamples[i] = buf
			} else {
				hevcSamples[i] = append(binary.BigEndian.AppendUint32(nil, uint32(len(sliceNAL))), sliceNAL...)
			}
		}
		verifyCase(t, "HEVC_InBandSPS_Seg1", hevcCfg, hevcSamples, []uint32{1, 9}, 1,
			cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 1800, TargetDurationMS: 8000})

		// AV1 with OBU_TEMPORAL_DELIMITER ONLY on frame 6 (fragment 1+, exercises pfIdx > 0 handoff!).
		av1Cfg := cmaf.TrackConfig{
			TrackID: 1, Codec: cmaf.CodecAV1, Timescale: 90_000,
			Width: 1280, Height: 720, CodecConfig: []byte{0x81, 0x04, 0x0C, 0x00},
		}
		av1Samples := make([][]byte, 12)
		for i := range av1Samples {
			// Frame OBU (type 6): header 0x32 (type=6, hasSize=1), LEB128 size = 100, payload 100 bytes.
			frameOBU := append([]byte{0x32, 100}, bytes.Repeat([]byte{byte(i + 1)}, 100)...)
			if i == 6 {
				// Prepend OBU_TEMPORAL_DELIMITER (type 2): header 0x12, size 0.
				av1Samples[i] = append([]byte{0x12, 0x00}, frameOBU...)
			} else {
				av1Samples[i] = frameOBU
			}
		}
		verifyCase(t, "AV1_TDOnSecondFragment", av1Cfg, av1Samples, []uint32{1}, 0,
			cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 512, TargetDurationMS: 8000})

		// H.264 2-byte AVCC (always expands; exercises codecAlwaysRewritesNormalize on seg 1 with non-zero baseDTS).
		h264AVCC2Cfg := cmaf.TrackConfig{
			TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000,
			Width: 640, Height: 360, CodecConfig: sampleAVCC(2), NALLengthSize: 2,
		}
		avcc2Samples := make([][]byte, 16)
		for i := range avcc2Samples {
			nal := append([]byte{0x41}, bytes.Repeat([]byte{byte(i)}, 200)...)
			if i%8 == 0 {
				nal[0] = 0x65
			}
			avcc2Samples[i] = append(binary.BigEndian.AppendUint16(nil, uint16(len(nal))), nal...)
		}
		verifyCase(t, "H264_AVCC2_Seg1", h264AVCC2Cfg, avcc2Samples, []uint32{1, 9}, 1,
			cmaf.FragmentBudget{MaxBoxBytes: cmaf.MaxBrowserBoxBytes, TargetBytes: 1024, TargetDurationMS: 8000})

		// H.264 4-byte Annex-B (same size after rewrite -> in-place copy without fallback).
		h264AnnexBCfg := cmaf.TrackConfig{
			TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000,
			Width: 640, Height: 360, CodecConfig: sampleAVCC(4), NALLengthSize: 4,
		}
		annexBSamples := make([][]byte, 8)
		for i := range annexBSamples {
			nal := append([]byte{0x41}, bytes.Repeat([]byte{byte(i + 5)}, 128)...)
			if i == 0 {
				nal[0] = 0x65
			}
			annexBSamples[i] = append([]byte{0x00, 0x00, 0x00, 0x01}, nal...)
		}
		verifyCase(t, "H264_AnnexB4_InPlace", h264AnnexBCfg, annexBSamples, []uint32{1}, 0,
			cmaf.DefaultFragmentBudget())

		// AAC with 7-byte ADTS header (audio shrink fallback + CheckAudioSegmentAdmission).
		aacCfg := cmaf.TrackConfig{
			TrackID: 1, Codec: cmaf.CodecAAC, Timescale: 48_000,
			SampleRate: 48_000, Channels: 2, CodecConfig: sampleAACASC(2, 3, 2),
		}
		adtsSamples := make([][]byte, 8)
		rawAAC := make([]cmaf.Sample, 8)
		for i := range adtsSamples {
			payload := bytes.Repeat([]byte{byte(0x20 + i)}, 96)
			frameLen := 7 + len(payload)
			adts := []byte{
				0xFF, 0xF1, 0x4C,
				byte(0x80 | ((frameLen >> 11) & 0x03)),
				byte((frameLen >> 3) & 0xFF),
				byte(((frameLen & 0x07) << 5) | 0x1F),
				0xFC,
			}
			adtsSamples[i] = append(adts, payload...)
			rawAAC[i] = cmaf.Sample{Data: payload, Duration: 1024, IsSync: true}
		}
		mp4AAC, builtAAC := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
			MovieTimescale: 48_000,
			MovieDuration:  8 * 1024,
			Audios: []cmaftest.SyntheticMP4TrackSpec{{
				ContainerTrackIndex: 0,
				Config:              aacCfg,
				STTS:                []cmaftest.MP4STTSEntry{{Count: 8, Delta: 1024}},
				Samples:             adtsSamples,
				ChunkStride:         4,
			}},
		})
		idxAAC, err := cmaftest.UnmarshalBuiltIndex(builtAAC)
		if err != nil {
			t.Fatalf("AAC UnmarshalBuiltIndex: %v", err)
		}
		segAAC := cmaf.SegmentSpec{StartMS: 0, EndMS: 200}
		wantAAC, err := cmaf.BuildSingleTrackMediaSegmentWithBudget(2, cmaf.SegmentTrack{
			TrackID: 1, Codec: cmaf.CodecAAC, Timescale: 48_000, Samples: rawAAC,
		}, cmaf.DefaultFragmentBudget())
		if err != nil {
			t.Fatalf("AAC ref BuildSingleTrackMediaSegmentWithBudget: %v", err)
		}
		gotAAC, err := idxAAC.BuildAudioMediaSegment(bytes.NewReader(mp4AAC), 0, 2, segAAC)
		if err != nil {
			t.Fatalf("AAC BuildAudioMediaSegment: %v", err)
		}
		if !bytes.Equal(gotAAC, wantAAC) {
			t.Fatalf("AAC_ADTS byte mismatch: got %d want %d", len(gotAAC), len(wantAAC))
		}
		estA, okA := idxAAC.EstimateAudioSegmentBytes(0, segAAC)
		useC, exc, _, admOK := idxAAC.CheckAudioSegmentAdmission(0, segAAC, estA)
		if !okA || !admOK || !useC || exc {
			t.Fatalf("CheckAudioSegmentAdmission(exact=%d) = (%v,%v,%v), want (true,false,true)", estA, useC, exc, admOK)
		}
	})
}

func TestStreamMediaSegment_UpfrontNALExpansionCapEmitsZeroFragments(t *testing.T) {
	t.Parallel()

	const maxBoxBytes int64 = 1024
	const targetBytes int64 = 512

	t.Run("AVCC2_expanding_sample_in_fragment_1", func(t *testing.T) {
		t.Parallel()
		// Sample 0 (fragment 0): small valid 2-byte AVCC keyframe (200 bytes raw).
		nal0 := append([]byte{0x65}, bytes.Repeat([]byte{0x11}, 197)...)
		s0 := append(binary.BigEndian.AppendUint16(nil, uint16(len(nal0))), nal0...)

		// Sample 1 (fragment 1): rawSize = maxBoxBytes - 8 = 1016 bytes so
		// mdatHeaderSize + rawSize == 1024 <= maxBoxBytes, but rewriting the
		// 2-byte NAL length prefix to 4 bytes expands it to 1018 bytes
		// (mdat = 1026 > 1024). Upfront validation MUST reject before fragment 0.
		nal1 := append([]byte{0x41}, bytes.Repeat([]byte{0x22}, int(maxBoxBytes)-8-2-1)...)
		s1 := append(binary.BigEndian.AppendUint16(nil, uint16(len(nal1))), nal1...)
		if int64(len(s1))+8 != maxBoxBytes {
			t.Fatalf("test setup: len(s1)+8 = %d, want %d", len(s1)+8, maxBoxBytes)
		}

		mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
			MovieTimescale: 90_000,
			MovieDuration:  6_000,
			Video: &cmaftest.SyntheticMP4TrackSpec{
				ContainerTrackIndex: 0,
				Config: cmaf.TrackConfig{
					TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000,
					Width: 640, Height: 360, CodecConfig: sampleAVCC(2), NALLengthSize: 2,
				},
				STTS:    []cmaftest.MP4STTSEntry{{Count: 2, Delta: 3_000}},
				STSS:    []uint32{1},
				Samples: [][]byte{s0, s1},
			},
		})
		idx, err := cmaftest.UnmarshalBuiltIndex(built)
		if err != nil {
			t.Fatalf("UnmarshalBuiltIndex: %v", err)
		}
		segs := idx.Segments(10_000)

		emitted := 0
		budget := cmaf.FragmentBudget{MaxBoxBytes: maxBoxBytes, TargetBytes: targetBytes}
		_, err = idx.StreamVideoMediaSegmentWithBudget(bytes.NewReader(mp4Bytes), 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(_ []byte, _ cmaf.FragmentMeta) error {
			emitted++
			return nil
		})
		if emitted != 0 {
			t.Fatalf("emitted %d fragments before ErrOversizedSample, want 0", emitted)
		}
		var over cmaf.ErrOversizedSample
		if !errors.As(err, &over) {
			t.Fatalf("expected ErrOversizedSample, got %v", err)
		}
		if over.SampleIndex != 1 || over.BoxType != "mdat" || over.BoxBytes != maxBoxBytes+2 || over.MaxBoxBytes != maxBoxBytes {
			t.Fatalf("unexpected ErrOversizedSample: %+v", over)
		}
	})

	t.Run("AnnexB3_expanding_sample_in_fragment_1", func(t *testing.T) {
		t.Parallel()
		s0 := append([]byte{0x00, 0x00, 0x01, 0x65}, bytes.Repeat([]byte{0x33}, 196)...)
		// 3-byte start code + 1013-byte NAL = 1016 bytes raw -> 1017 bytes normalized (mdat=1025 > 1024).
		s1 := append([]byte{0x00, 0x00, 0x01, 0x41}, bytes.Repeat([]byte{0x44}, int(maxBoxBytes)-8-3-1)...)

		mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
			MovieTimescale: 90_000,
			MovieDuration:  6_000,
			Video: &cmaftest.SyntheticMP4TrackSpec{
				ContainerTrackIndex: 0,
				Config: cmaf.TrackConfig{
					TrackID: 1, Codec: cmaf.CodecH264, Timescale: 90_000,
					Width: 640, Height: 360, CodecConfig: sampleAVCC(4), NALLengthSize: 4,
				},
				STTS:    []cmaftest.MP4STTSEntry{{Count: 2, Delta: 3_000}},
				STSS:    []uint32{1},
				Samples: [][]byte{s0, s1},
			},
		})
		idx, err := cmaftest.UnmarshalBuiltIndex(built)
		if err != nil {
			t.Fatalf("UnmarshalBuiltIndex: %v", err)
		}
		segs := idx.Segments(10_000)

		emitted := 0
		budget := cmaf.FragmentBudget{MaxBoxBytes: maxBoxBytes, TargetBytes: targetBytes}
		_, err = idx.StreamVideoMediaSegmentWithBudget(bytes.NewReader(mp4Bytes), 1, segs[0], cmaf.DefaultCoalescePolicy(), budget, func(_ []byte, _ cmaf.FragmentMeta) error {
			emitted++
			return nil
		})
		if emitted != 0 {
			t.Fatalf("emitted %d fragments before ErrOversizedSample, want 0", emitted)
		}
		var over cmaf.ErrOversizedSample
		if !errors.As(err, &over) {
			t.Fatalf("expected ErrOversizedSample, got %v", err)
		}
		if over.SampleIndex != 1 || over.BoxType != "mdat" || over.BoxBytes != maxBoxBytes+1 {
			t.Fatalf("unexpected ErrOversizedSample: %+v", over)
		}
	})
}

func TestStreamRawAudioSegment_ADTSExactPostNormTotalBytes(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		numSamples int
	}{
		{"single_batch", 12},
		{"multi_batch", 4200}, // exceeds maxStreamReadBatchSamples (4096)
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			const payloadLen = 80
			aacCfg := cmaf.TrackConfig{
				TrackID: 1, Codec: cmaf.CodecAAC, Timescale: 48_000,
				SampleRate: 48_000, Channels: 2, CodecConfig: sampleAACASC(2, 3, 2),
			}
			adtsSamples := make([][]byte, tc.numSamples)
			for i := range adtsSamples {
				payload := bytes.Repeat([]byte{byte(0x30 + (i % 64))}, payloadLen)
				frameLen := 7 + len(payload)
				adts := []byte{
					0xFF, 0xF1, 0x4C,
					byte(0x80 | ((frameLen >> 11) & 0x03)),
					byte((frameLen >> 3) & 0xFF),
					byte(((frameLen & 0x07) << 5) | 0x1F),
					0xFC,
				}
				adtsSamples[i] = append(adts, payload...)
			}

			mp4Bytes, built := cmaftest.BuildSyntheticMP4Fixture(cmaftest.SyntheticMP4Spec{
				MovieTimescale: 48_000,
				MovieDuration:  uint64(tc.numSamples) * 1024,
				Audios: []cmaftest.SyntheticMP4TrackSpec{{
					ContainerTrackIndex: 0,
					Config:              aacCfg,
					STTS:                []cmaftest.MP4STTSEntry{{Count: uint32(tc.numSamples), Delta: 1024}},
					Samples:             adtsSamples,
					ChunkStride:         16,
				}},
			})
			idx, err := cmaftest.UnmarshalBuiltIndex(built)
			if err != nil {
				t.Fatalf("UnmarshalBuiltIndex: %v", err)
			}
			// Supply a valid GBRA container codec tag while keeping tbl.cfg.Codec == CodecAAC
			// so streamPlannedRawAudioSamples exercises its !noopNorm ADTS-stripping path.
			idx.AudioTracks[0].CodecID = "ac-3"
			seg := cmaf.SegmentSpec{StartMS: 0, EndMS: int64(tc.numSamples)*1024*1000/48_000 + 100}
			wantTotal := int64(32 + len(aacCfg.CodecConfig) + tc.numSamples*(8+payloadLen))

			// Dry-run (emit == nil) must return exact post-normalization byte count.
			dryTotal, err := idx.StreamRawAudioSegmentWithPolicy(bytes.NewReader(mp4Bytes), 0, seg, cmaf.DefaultCoalescePolicy(), nil)
			if err != nil {
				t.Fatalf("StreamRawAudioSegmentWithPolicy(nil): %v", err)
			}
			if dryTotal != wantTotal {
				t.Fatalf("dry-run totalBytes = %d, want %d (ADTS stripped)", dryTotal, wantTotal)
			}

			// Streaming emit must report exact post-normalization totalBytes on every chunk
			// and match the actual emitted byte length.
			var emitted bytes.Buffer
			gotTotal, err := idx.StreamRawAudioSegmentWithPolicy(bytes.NewReader(mp4Bytes), 0, seg, cmaf.DefaultCoalescePolicy(), func(chunk []byte, totalBytes int64) error {
				if totalBytes != wantTotal {
					t.Fatalf("emit totalBytes = %d, want %d", totalBytes, wantTotal)
				}
				emitted.Write(chunk)
				return nil
			})
			if err != nil {
				t.Fatalf("StreamRawAudioSegmentWithPolicy: %v", err)
			}
			if gotTotal != wantTotal || int64(emitted.Len()) != wantTotal {
				t.Fatalf("returned=%d emitted=%d want=%d", gotTotal, emitted.Len(), wantTotal)
			}
			parsed, err := cmaf.UnmarshalRawAudioSegment(emitted.Bytes())
			if err != nil {
				t.Fatalf("UnmarshalRawAudioSegment: %v", err)
			}
			if len(parsed.Packets) != tc.numSamples {
				t.Fatalf("packet count = %d, want %d", len(parsed.Packets), tc.numSamples)
			}
			for i, pkt := range parsed.Packets {
				if len(pkt.Data) != payloadLen {
					t.Fatalf("packet %d len = %d, want %d (ADTS header must be stripped)", i, len(pkt.Data), payloadLen)
				}
			}
		})
	}
}

func BenchmarkStreamMP4DirectMdat(b *testing.B) {
	sizes := make([]uint32, 96)
	for i := range sizes {
		sizes[i] = 32 << 10
	}
	vReader, idx := newVirtualMP4Fixture(b, sizes, 90_000, 3_750)
	seg := idx.Segments(4_000)[0]
	b.SetBytes(int64(len(sizes)) * (32 << 10))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := idx.BuildVideoMediaSegment(vReader, 1, seg); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkStreamMKVSingleReadCluster(b *testing.B) {
	sizes := make([]int, 96)
	for i := range sizes {
		sizes[i] = 32 << 10
	}
	vReader, idx := newVirtualMKVFixture(b, sizes, 96, 256, 41)
	seg := idx.Segments(4_000)[0]
	b.SetBytes(int64(len(sizes)) * (32 << 10))
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := idx.BuildVideoMediaSegment(vReader, 1, seg); err != nil {
			b.Fatal(err)
		}
	}
}
