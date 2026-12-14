package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

// virtualReaderAtCloser adapts any io.ReaderAt into storage.ReaderAtCloser.
type virtualReaderAtCloser struct {
	io.ReaderAt
}

func (virtualReaderAtCloser) Close() error { return nil }

// virtualFileBackend implements storage.Backend over procedural io.ReaderAt
// fixtures so 80+ MiB tests run with < 1 MiB of fixture memory.
type virtualFileBackend struct {
	files     map[string]virtualFileEntry
	openCalls atomic.Int64
	readCalls atomic.Int64
	readBytes atomic.Int64
}

type virtualFileEntry struct {
	ra   io.ReaderAt
	size int64
}

func (b *virtualFileBackend) Walk(context.Context, string, string, int) (storage.WalkPage, error) {
	return storage.WalkPage{}, nil
}

func (b *virtualFileBackend) Stat(_ context.Context, relPath string) (storage.FileEntry, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return storage.FileEntry{}, storage.ErrNotFound
	}
	return storage.FileEntry{RelPath: relPath, Size: ent.size, MtimeNS: 1}, nil
}

func (b *virtualFileBackend) OpenRange(_ context.Context, relPath string, offset, length int64) (io.ReadCloser, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return nil, storage.ErrNotFound
	}
	b.openCalls.Add(1)
	if offset >= ent.size {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	rem := ent.size - offset
	if length > 0 && length < rem {
		rem = length
	}
	return io.NopCloser(io.NewSectionReader(&countingVirtualRA{b: b, ra: ent.ra}, offset, rem)), nil
}

func (b *virtualFileBackend) OpenReaderAt(_ context.Context, relPath string) (storage.ReaderAtCloser, int64, error) {
	ent, ok := b.files[relPath]
	if !ok {
		return nil, 0, storage.ErrNotFound
	}
	b.openCalls.Add(1)
	return virtualReaderAtCloser{&countingVirtualRA{b: b, ra: ent.ra}}, ent.size, nil
}

func (b *virtualFileBackend) Close() error { return nil }

type countingVirtualRA struct {
	b  *virtualFileBackend
	ra io.ReaderAt
}

func (c *countingVirtualRA) ReadAt(p []byte, off int64) (int, error) {
	c.b.readCalls.Add(1)
	n, err := c.ra.ReadAt(p, off)
	c.b.readBytes.Add(int64(n))
	return n, err
}

// staticIndexBuilder returns pre-encoded goby.idx.v2 blobs keyed by relPath.
type staticIndexBuilder struct {
	blobs map[string][]byte
}

func (b *staticIndexBuilder) BuildMediaIndex(_ context.Context, _ storage.Backend, relPath string, _ int64, _ int, _ []int) ([]byte, error) {
	raw, ok := b.blobs[relPath]
	if !ok {
		return nil, ErrAssetNotFound
	}
	return raw, nil
}

// mpVirtualMP4RA synthesizes deterministic AVCC4 H.264 samples across multiple
// GOP segments without retaining the payload bytes in RAM.
type mpVirtualMP4RA struct {
	baseOffset   int64
	sampleSizes  []uint32
	sampleOffs   []int64
	keySet       map[int]bool
	fileSize     int64
	failAtOffset int64
	failErr      error
	truncateAt   int64
	maxOffRead   atomic.Int64
}

func buildVirtualMP4Asset(t testing.TB, segFrameCounts []int, segFrameSizes []uint32, segDursMS []int64) (*mpVirtualMP4RA, []byte, int64) {
	t.Helper()
	const (
		baseOff   int64  = 4096
		timescale uint32 = 90_000
	)
	var (
		sampleSizes []uint32
		sampleOffs  []int64
		stts        []cmaftest.MP4STTSEntry
		stss        []uint32
		keyframes   []cmaf.Keyframe
		keySet      = make(map[int]bool)
		curOff      = baseOff
		curDTS      int64
		curMS       int64
	)
	for segIdx, count := range segFrameCounts {
		frameDur := uint32((segDursMS[segIdx] * int64(timescale)) / (int64(count) * 1000))
		startSample := len(sampleSizes)
		keySet[startSample] = true
		stss = append(stss, uint32(startSample+1))
		keyframes = append(keyframes, cmaf.Keyframe{
			SampleIndex: startSample,
			PTS:         curDTS,
			DTS:         curDTS,
			TimeMS:      curMS,
			Offset:      curOff,
		})
		stts = append(stts, cmaftest.MP4STTSEntry{Count: uint32(count), Delta: frameDur})
		for j := 0; j < count; j++ {
			sz := segFrameSizes[segIdx]
			sampleSizes = append(sampleSizes, sz)
			sampleOffs = append(sampleOffs, curOff)
			curOff += int64(sz)
			curDTS += int64(frameDur)
		}
		curMS += segDursMS[segIdx]
	}

	ra := &mpVirtualMP4RA{
		baseOffset:   baseOff,
		sampleSizes:  sampleSizes,
		sampleOffs:   sampleOffs,
		keySet:       keySet,
		fileSize:     curOff,
		failAtOffset: -1,
		truncateAt:   -1,
	}

	built := &cmaftest.BuiltIndex{
		Container:     "mp4",
		DurationMS:    curMS,
		VideoTrackIdx: 0,
		VideoTrack: &cmaf.TrackConfig{
			TrackID:       1,
			Codec:         cmaf.CodecH264,
			Timescale:     timescale,
			Duration:      uint64(curDTS),
			Width:         1920,
			Height:        1080,
			CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
			NALLengthSize: 4,
		},
		Keyframes: keyframes,
		MP4: &cmaftest.MP4IndexData{
			FileSize:       curOff,
			MovieTimescale: 1000,
			MovieDuration:  uint64(curMS),
			Video: &cmaftest.MP4TrackTable{
				SampleCount:   uint32(len(sampleSizes)),
				SampleSizes:   sampleSizes,
				CO64:          []uint64{uint64(baseOff)},
				STSC:          []cmaftest.MP4STSCEntry{{FirstChunk: 1, SamplesPerChunk: uint32(len(sampleSizes))}},
				STSS:          stss,
				HasSTSS:       true,
				STTS:          stts,
				TotalDuration: curDTS,
			},
		},
	}
	blob, err := cmaftest.MarshalMultiAudioIndex(built, 1, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(MP4): %v", err)
	}
	return ra, blob, curMS
}

func (v *mpVirtualMP4RA) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if end := off + int64(len(p)); end > v.maxOffRead.Load() {
		v.maxOffRead.Store(end)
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
		sz := int64(v.sampleSizes[lo])
		nalLen := uint32(sz - 4)
		avail := int(min(sEnd-curOff, int64(want-pos)))
		for k := 0; k < avail; k++ {
			idx := inSample + int64(k)
			var b byte
			switch idx {
			case 0:
				b = byte(nalLen >> 24)
			case 1:
				b = byte(nalLen >> 16)
			case 2:
				b = byte(nalLen >> 8)
			case 3:
				b = byte(nalLen)
			case 4:
				if v.keySet[lo] {
					b = 0x65
				} else {
					b = 0x41
				}
			case 5:
				b = byte(lo >> 8)
			case 6:
				b = byte(lo)
			default:
				if idx == sz-1 {
					b = byte(0xC3 ^ byte(lo))
				} else {
					b = byte((idx + int64(lo)*11) & 0xFF)
				}
			}
			p[pos+k] = b
		}
		pos += avail
	}
	return want, retErr
}

// mpVirtualMKVElement / mpVirtualMKVRA synthesize arbitrarily large MKV
// clusters (video + AC-3 audio) on the fly with O(frames) metadata memory.
type mpVirtualMKVElement struct {
	off       int64
	header    []byte
	payloadSz int64
	sampleIdx int
	isVideo   bool
}

type mpVirtualMKVRA struct {
	elements     []mpVirtualMKVElement
	fileSize     int64
	failAtOffset int64
	failErr      error
	truncateAt   int64
}

func appendTestEBMLVINT4(dst []byte, v int64) []byte {
	return binary.BigEndian.AppendUint32(dst, uint32(v)|0x10000000)
}

func buildVirtualMKVAsset(t *testing.T, videoSizes []int, audioSize int, frameDurMS int64) (*mpVirtualMKVRA, []byte, int64) {
	t.Helper()
	const (
		clusterOff     int64  = 256
		timestampScale uint64 = 1_000_000
	)
	var elems []mpVirtualMKVElement
	cur := clusterOff + 8

	tsElem := []byte{0xE7, 0x81, 0x00}
	elems = append(elems, mpVirtualMKVElement{off: cur, header: tsElem})
	cur += int64(len(tsElem))

	for i, vsz := range videoSizes {
		relTS := int16(int64(i) * frameDurMS)
		flags := byte(0x00)
		if i == 0 {
			flags = 0x80
		}
		hdr := make([]byte, 0, 12)
		hdr = append(hdr, 0xA3)
		hdr = appendTestEBMLVINT4(hdr, int64(4+vsz))
		hdr = append(hdr, 0x81)
		hdr = binary.BigEndian.AppendUint16(hdr, uint16(relTS))
		hdr = append(hdr, flags)
		elems = append(elems, mpVirtualMKVElement{
			off:       cur,
			header:    hdr,
			payloadSz: int64(vsz),
			sampleIdx: i,
			isVideo:   true,
		})
		cur += int64(len(hdr)) + int64(vsz)

		if audioSize > 0 {
			aHdr := make([]byte, 0, 12)
			aHdr = append(aHdr, 0xA3)
			aHdr = appendTestEBMLVINT4(aHdr, int64(4+audioSize))
			aHdr = append(aHdr, 0x82)
			aHdr = binary.BigEndian.AppendUint16(aHdr, uint16(relTS))
			aHdr = append(aHdr, 0x80)
			elems = append(elems, mpVirtualMKVElement{
				off:       cur,
				header:    aHdr,
				payloadSz: int64(audioSize),
				sampleIdx: i,
				isVideo:   false,
			})
			cur += int64(len(aHdr)) + int64(audioSize)
		}
	}

	clusterHdr := binary.BigEndian.AppendUint32(nil, 0x1F43B675)
	clusterHdr = appendTestEBMLVINT4(clusterHdr, cur-(clusterOff+8))
	all := make([]mpVirtualMKVElement, 0, len(elems)+1)
	all = append(all, mpVirtualMKVElement{off: clusterOff, header: clusterHdr})
	all = append(all, elems...)

	ra := &mpVirtualMKVRA{
		elements:     all,
		fileSize:     cur,
		failAtOffset: -1,
		truncateAt:   -1,
	}
	durMS := int64(len(videoSizes)) * frameDurMS
	var audioTracks []cmaf.MultiAudioTrack
	var mkvAudios []*cmaftest.MKVTrackInfo
	if audioSize > 0 {
		audioTracks = []cmaf.MultiAudioTrack{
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
		}
		mkvAudios = []*cmaftest.MKVTrackInfo{{TrackNumber: 2, DefaultDurNs: 32_000_000}}
	}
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
		AudioTracks: audioTracks,
		Keyframes:   []cmaf.Keyframe{{SampleIndex: 0, PTS: 0, DTS: 0, TimeMS: 0, Offset: clusterOff}},
		MKV: &cmaftest.MKVIndexData{
			FileSize:       cur,
			SegDataOffset:  clusterOff,
			SegEndOffset:   cur,
			TimestampScale: timestampScale,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1, DefaultDurNs: uint64(frameDurMS) * 1_000_000},
			Audios:         mkvAudios,
			Cues:           []cmaftest.MKVCueEntry{{CueTime: 0, TimeMS: 0, ClusterOffset: clusterOff}},
		},
	}
	blob, err := cmaftest.MarshalMultiAudioIndex(built, 1, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(MKV): %v", err)
	}
	return ra, blob, durMS
}

func (v *mpVirtualMKVRA) ReadAt(p []byte, off int64) (int, error) {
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
		if !el.isVideo {
			for k := 0; k < avail; k++ {
				p[pos+k] = byte((inPayload + int64(k) + int64(el.sampleIdx)*7 + 0x22) & 0xFF)
			}
			pos += avail
			continue
		}
		nalLen := uint32(el.payloadSz - 4)
		for k := 0; k < avail; k++ {
			idx := inPayload + int64(k)
			var b byte
			switch idx {
			case 0:
				b = byte(nalLen >> 24)
			case 1:
				b = byte(nalLen >> 16)
			case 2:
				b = byte(nalLen >> 8)
			case 3:
				b = byte(nalLen)
			case 4:
				if el.sampleIdx == 0 {
					b = 0x65
				} else {
					b = 0x41
				}
			case 5:
				b = byte(el.sampleIdx >> 8)
			case 6:
				b = byte(el.sampleIdx)
			default:
				if idx == el.payloadSz-1 {
					b = byte(0x7E ^ byte(el.sampleIdx))
				} else {
					b = byte((idx + int64(el.sampleIdx)*19) & 0xFF)
				}
			}
			p[pos+k] = b
		}
		pos += avail
	}
	return want, retErr
}

// httpCMAFFramer mirrors web/player/src/lib/mediaframe/cmafFramer.ts,
// verifying every ISO BMFF box <= 32 MiB and yielding atomic moof+mdat
// fragments incrementally as HTTP body chunks arrive.
type httpCMAFFramer struct {
	buf       []byte
	fragStart int
	scanPos   int
	sawMoof   bool
}

func (f *httpCMAFFramer) push(chunk []byte) ([][]byte, error) {
	if len(chunk) > 0 {
		f.buf = append(f.buf, chunk...)
	}
	var out [][]byte
	for len(f.buf)-f.scanPos >= 8 {
		size32 := binary.BigEndian.Uint32(f.buf[f.scanPos : f.scanPos+4])
		boxType := string(f.buf[f.scanPos+4 : f.scanPos+8])
		if size32 < 8 {
			return nil, errors.New("invalid box size")
		}
		if int64(size32) > cmaf.MaxBrowserBoxBytes {
			return nil, errors.New("box exceeds 32 MiB cap")
		}
		if len(f.buf)-f.scanPos < int(size32) {
			break
		}
		boxEnd := f.scanPos + int(size32)
		switch boxType {
		case "moof":
			if f.sawMoof && f.scanPos > f.fragStart {
				out = append(out, append([]byte(nil), f.buf[f.fragStart:f.scanPos]...))
				f.fragStart = f.scanPos
			}
			f.scanPos = boxEnd
			f.sawMoof = true
		case "mdat":
			if f.sawMoof {
				f.scanPos = boxEnd
				out = append(out, append([]byte(nil), f.buf[f.fragStart:f.scanPos]...))
				f.fragStart = f.scanPos
				f.sawMoof = false
			} else {
				f.scanPos = boxEnd
			}
		default:
			f.scanPos = boxEnd
		}
	}
	if f.fragStart == len(f.buf) {
		f.buf = f.buf[:0]
		f.fragStart = 0
		f.scanPos = 0
	} else if f.fragStart > 0 && f.fragStart >= len(f.buf)/2 {
		n := copy(f.buf, f.buf[f.fragStart:])
		f.buf = f.buf[:n]
		f.scanPos -= f.fragStart
		f.fragStart = 0
	}
	return out, nil
}

func (f *httpCMAFFramer) finish() error {
	if len(f.buf) > f.scanPos || f.sawMoof {
		return errors.New("truncated CMAF fragment")
	}
	return nil
}

func parseFragmentHeaderSummary(t *testing.T, frag []byte) (hasStyp bool, seq uint32, baseDTS uint64, sampleCount int, firstIsSync bool) {
	t.Helper()
	pos := 0
	for pos+8 <= len(frag) {
		sz := int(binary.BigEndian.Uint32(frag[pos : pos+4]))
		typ := string(frag[pos+4 : pos+8])
		if sz < 8 || pos+sz > len(frag) {
			t.Fatalf("corrupt box %q sz=%d at %d (len=%d)", typ, sz, pos, len(frag))
		}
		if typ == "styp" {
			hasStyp = true
		} else if typ == "moof" {
			// Parse mfhd and traf->(tfhd, tfdt, trun) inside moof.
			mp := pos + 8
			mend := pos + sz
			for mp+8 <= mend {
				csz := int(binary.BigEndian.Uint32(frag[mp : mp+4]))
				ctyp := string(frag[mp+4 : mp+8])
				if ctyp == "mfhd" {
					seq = binary.BigEndian.Uint32(frag[mp+12 : mp+16])
				} else if ctyp == "traf" {
					tp := mp + 8
					tend := mp + csz
					var defFlags uint32
					for tp+8 <= tend {
						tsz := int(binary.BigEndian.Uint32(frag[tp : tp+4]))
						ttyp := string(frag[tp+4 : tp+8])
						switch ttyp {
						case "tfhd":
							defFlags = binary.BigEndian.Uint32(frag[tp+16 : tp+20])
						case "tfdt":
							baseDTS = binary.BigEndian.Uint64(frag[tp+12 : tp+20])
						case "trun":
							trunFlags := uint32(frag[tp+9])<<16 | uint32(frag[tp+10])<<8 | uint32(frag[tp+11])
							sampleCount = int(binary.BigEndian.Uint32(frag[tp+12 : tp+16]))
							firstFlags := defFlags
							if trunFlags&0x000004 != 0 {
								firstFlags = binary.BigEndian.Uint32(frag[tp+20 : tp+24])
							} else if trunFlags&0x000400 != 0 {
								firstFlags = binary.BigEndian.Uint32(frag[tp+28 : tp+32])
							}
							firstIsSync = (firstFlags & 0x00010000) == 0
						}
						tp += tsz
					}
				}
				mp += csz
			}
		}
		pos += sz
	}
	return hasStyp, seq, baseDTS, sampleCount, firstIsSync
}

func mintRemuxTestTicket(t *testing.T, signer *ticket.Signer, assetID int64, winStartMS, winEndMS int64) string {
	t.Helper()
	tok, _, err := signer.Sign(ticket.Claims{
		UserID:         1,
		SessionID:      10,
		AssetID:        assetID,
		MediaRevision:  1,
		AllowDirect:    true,
		AllowedPrefix:  "/media/v1/assets/" + strconv.FormatInt(assetID, 10) + "/",
		SegmentStartMS: winStartMS,
		SegmentEndMS:   winEndMS,
		AuthGen:        1,
		PolicyVersion:  1,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	return tok
}

func TestRemuxBoundedDelivery_LargeMP4OverHTTPBoundedMemoryAndCachePreserved(t *testing.T) {
	// Not parallel so runtime.ReadMemStats captures clean live heap bounds.
	const (
		seg0Frames = 200
		seg0Size   = 400 << 10 // ~78.1 MiB (> 64 MiB MaxCacheableSegmentBytes & > 32 MiB box cap)
		seg1Frames = 40
		seg1Size   = 4 << 10 // 160 KiB normal cacheable segment
	)
	ra, idxBlob, durMS := buildVirtualMP4Asset(
		t,
		[]int{seg0Frames, seg1Frames},
		[]uint32{seg0Size, seg1Size},
		[]int64{10_000, 4_000},
	)
	backend := &virtualFileBackend{
		files: map[string]virtualFileEntry{
			"movies/huge.mp4": {ra: ra, size: ra.fileSize},
		},
	}
	ring, err := segcache.NewRingStore(256<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:              signer,
		Segments:            ring,
		BlockCacheBlockSize: 2 << 20,
		BlockCacheMaxBytes:  8 << 20,
		IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"movies/huge.mp4": idxBlob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				501: {
					AssetID:       501,
					ItemID:        51,
					LibraryID:     1,
					RelPath:       "movies/huge.mp4",
					Container:     "mp4",
					FileSize:      ra.fileSize,
					DurationMS:    durMS,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	tok := mintRemuxTestTicket(t, signer, 501, 0, 0)

	// 1. Warm normal seg 1 -> MISS then HIT with exact Content-Length and 0 origin reads on HIT.
	respWarm1, err := http.Get(srv.URL + "/media/v1/assets/501/remux/video/seg/1.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET seg 1 (cold): %v", err)
	}
	seg1Body, err := io.ReadAll(respWarm1.Body)
	_ = respWarm1.Body.Close()
	if err != nil || respWarm1.StatusCode != http.StatusOK {
		t.Fatalf("seg 1 cold status=%d err=%v", respWarm1.StatusCode, err)
	}
	if respWarm1.Header.Get(headerGobyCache) != "MISS" || respWarm1.ContentLength != int64(len(seg1Body)) {
		t.Fatalf("seg 1 cold cache=%q contentLength=%d len=%d", respWarm1.Header.Get(headerGobyCache), respWarm1.ContentLength, len(seg1Body))
	}

	readsAfterWarm := backend.readCalls.Load()
	respWarm2, err := http.Get(srv.URL + "/media/v1/assets/501/remux/video/seg/1.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET seg 1 (warm): %v", err)
	}
	seg1Body2, err := io.ReadAll(respWarm2.Body)
	_ = respWarm2.Body.Close()
	if err != nil || respWarm2.StatusCode != http.StatusOK {
		t.Fatalf("seg 1 warm status=%d err=%v", respWarm2.StatusCode, err)
	}
	if respWarm2.Header.Get(headerGobyCache) != "HIT" || !bytes.Equal(seg1Body, seg1Body2) {
		t.Fatalf("seg 1 warm cache=%q equal=%v", respWarm2.Header.Get(headerGobyCache), bytes.Equal(seg1Body, seg1Body2))
	}
	if backend.readCalls.Load() != readsAfterWarm {
		t.Fatalf("warm hit touched origin (%d reads)", backend.readCalls.Load()-readsAfterWarm)
	}
	statsBeforeHuge := ring.Stats()

	// 2. HEAD on huge ~78 MiB seg 0 must validate without reading sample payloads.
	readsBeforeHead := backend.readCalls.Load()
	respHead, err := http.Head(srv.URL + "/media/v1/assets/501/remux/video/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("HEAD seg 0: %v", err)
	}
	_ = respHead.Body.Close()
	if respHead.StatusCode != http.StatusOK || respHead.Header.Get(headerGobyCache) != "MISS" {
		t.Fatalf("HEAD seg 0 status=%d cache=%q", respHead.StatusCode, respHead.Header.Get(headerGobyCache))
	}
	if backend.readCalls.Load() != readsBeforeHead {
		t.Fatalf("HEAD on huge MP4 segment read %d times, want 0", backend.readCalls.Load()-readsBeforeHead)
	}

	// 3. Stream huge ~78 MiB seg 0 over real HTTP, parsing fragments incrementally
	// while asserting bounded live heap and zero eviction of warm seg 1.
	runtime.GC()
	var baseMS runtime.MemStats
	runtime.ReadMemStats(&baseMS)

	respHuge, err := http.Get(srv.URL + "/media/v1/assets/501/remux/video/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET huge seg 0: %v", err)
	}
	defer func() { _ = respHuge.Body.Close() }()
	if respHuge.StatusCode != http.StatusOK {
		t.Fatalf("huge seg 0 status=%d", respHuge.StatusCode)
	}
	if got := respHuge.Header.Get(headerGobyCache); got != "MISS" {
		t.Fatalf("huge seg 0 X-Goby-Cache = %q, want MISS", got)
	}
	if got := respHuge.Header.Get(headerGobySegIndex); got != "0" {
		t.Fatalf("huge seg 0 X-Goby-Seg-Index = %q, want 0", got)
	}
	if got := respHuge.Header.Get(headerGobySegCount); got != "2" {
		t.Fatalf("huge seg 0 X-Goby-Seg-Count = %q, want 2", got)
	}
	if got := respHuge.Header.Get(headerGobySegEndMS); got != "10000" {
		t.Fatalf("huge seg 0 X-Goby-Seg-End-MS = %q, want 10000", got)
	}

	var (
		framer       httpCMAFFramer
		buf          = make([]byte, 64<<10)
		totalBytes   int64
		fragCount    int
		totalSamples int
		expectedSeq  uint32 = 1
		prevDTS      uint64
		peakDelta    uint64
	)
	for {
		n, rErr := respHuge.Body.Read(buf)
		if n > 0 {
			totalBytes += int64(n)
			frags, fErr := framer.push(buf[:n])
			if fErr != nil {
				t.Fatalf("CMAF framer error on huge seg 0: %v", fErr)
			}
			for _, frag := range frags {
				hasStyp, seq, baseDTS, sampleCount, firstIsSync := parseFragmentHeaderSummary(t, frag)
				if fragCount == 0 && (!hasStyp || !firstIsSync) {
					t.Fatalf("frag 0 expected styp+sync, got hasStyp=%v sync=%v", hasStyp, firstIsSync)
				}
				if fragCount > 0 && (hasStyp || firstIsSync) {
					t.Fatalf("frag %d unexpected styp=%v sync=%v", fragCount, hasStyp, firstIsSync)
				}
				if seq != expectedSeq {
					t.Fatalf("frag %d seq=%d, want %d", fragCount, seq, expectedSeq)
				}
				if fragCount > 0 && baseDTS <= prevDTS {
					t.Fatalf("frag %d non-monotonic tfdt %d <= %d", fragCount, baseDTS, prevDTS)
				}
				prevDTS = baseDTS
				expectedSeq++
				totalSamples += sampleCount
				fragCount++

				if fragCount%3 == 0 {
					runtime.GC()
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					if ms.HeapAlloc > baseMS.HeapAlloc {
						if d := ms.HeapAlloc - baseMS.HeapAlloc; d > peakDelta {
							peakDelta = d
						}
					}
				}
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatalf("reading huge seg 0 HTTP body: %v", rErr)
		}
	}
	if err := framer.finish(); err != nil {
		t.Fatalf("framer.finish(): %v", err)
	}
	if totalSamples != seg0Frames || fragCount < 9 || totalBytes < 75<<20 {
		t.Fatalf("huge seg 0 summary: samples=%d (want %d), frags=%d, bytes=%d", totalSamples, seg0Frames, fragCount, totalBytes)
	}
	const maxLiveBytes = 48 << 20
	if peakDelta > maxLiveBytes {
		t.Fatalf("peak live HeapAlloc delta = %.1f MiB while streaming %.1f MiB HTTP segment (want <= %.1f MiB)",
			float64(peakDelta)/(1<<20), float64(totalBytes)/(1<<20), float64(maxLiveBytes)/(1<<20))
	}
	if bcUsed := svc.BlockCache().Stats().UsedBytes; bcUsed > 8<<20 {
		t.Fatalf("BlockReadAheadCache UsedBytes = %d, exceeds 8 MiB budget", bcUsed)
	}

	// 4. Warm seg 1 must remain cached and unperturbed (huge seg 0 bypassed segcache).
	statsAfterHuge := ring.Stats()
	if statsAfterHuge.Entries != statsBeforeHuge.Entries || statsAfterHuge.UsedBytes != statsBeforeHuge.UsedBytes {
		t.Fatalf("huge seg 0 perturbed segcache: before=%+v after=%+v", statsBeforeHuge, statsAfterHuge)
	}
}

func TestRemuxBoundedDelivery_LargeMKVVideoBypassesCacheWhileSmallAudioCaches(t *testing.T) {
	const (
		numFrames = 190
		videoSize = 400 << 10 // ~74.2 MiB single-GOP MKV cluster (> 64 MiB cache cap)
		audioSize = 512       // ~95 KiB AC-3 audio inside the same cluster
	)
	vSizes := make([]int, numFrames)
	for i := range vSizes {
		vSizes[i] = videoSize
	}
	ra, idxBlob, durMS := buildVirtualMKVAsset(t, vSizes, audioSize, 40)
	backend := &virtualFileBackend{
		files: map[string]virtualFileEntry{
			"movies/huge.mkv": {ra: ra, size: ra.fileSize},
		},
	}
	ring, err := segcache.NewRingStore(256<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:              signer,
		Segments:            ring,
		BlockCacheBlockSize: 2 << 20,
		BlockCacheMaxBytes:  8 << 20,
		IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"movies/huge.mkv": idxBlob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				502: {
					AssetID:       502,
					ItemID:        52,
					LibraryID:     1,
					RelPath:       "movies/huge.mkv",
					Container:     "mkv",
					FileSize:      ra.fileSize,
					DurationMS:    durMS,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					AudioTracks:   []TrackMeta{{Index: 1, Codec: "ac3", Channels: 6, Language: "eng", IsDefault: true}},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	srv := httptest.NewServer(svc.Handler())
	defer srv.Close()
	tok := mintRemuxTestTicket(t, signer, 502, 0, 0)

	// 1. Huge 74 MiB MKV video streams progressively with bounded heap and bypasses segcache.
	runtime.GC()
	var baseMS runtime.MemStats
	runtime.ReadMemStats(&baseMS)

	respV, err := http.Get(srv.URL + "/media/v1/assets/502/remux/video/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET MKV huge video: %v", err)
	}
	defer func() { _ = respV.Body.Close() }()
	if respV.StatusCode != http.StatusOK || respV.Header.Get(headerGobyCache) != "MISS" {
		t.Fatalf("MKV huge video status=%d cache=%q", respV.StatusCode, respV.Header.Get(headerGobyCache))
	}

	var (
		framer       httpCMAFFramer
		buf          = make([]byte, 64<<10)
		fragCount    int
		totalSamples int
		totalBytes   int64
		peakDelta    uint64
	)
	for {
		n, rErr := respV.Body.Read(buf)
		if n > 0 {
			totalBytes += int64(n)
			frags, fErr := framer.push(buf[:n])
			if fErr != nil {
				t.Fatalf("MKV framer error: %v", fErr)
			}
			for _, frag := range frags {
				_, _, _, sc, _ := parseFragmentHeaderSummary(t, frag)
				totalSamples += sc
				fragCount++
				if fragCount%3 == 0 {
					runtime.GC()
					var ms runtime.MemStats
					runtime.ReadMemStats(&ms)
					if ms.HeapAlloc > baseMS.HeapAlloc {
						if d := ms.HeapAlloc - baseMS.HeapAlloc; d > peakDelta {
							peakDelta = d
						}
					}
				}
			}
		}
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			t.Fatalf("reading MKV video body: %v", rErr)
		}
	}
	if err := framer.finish(); err != nil {
		t.Fatalf("MKV framer.finish: %v", err)
	}
	if totalSamples != numFrames || fragCount < 9 || totalBytes < 70<<20 {
		t.Fatalf("MKV huge video summary: samples=%d frags=%d bytes=%d", totalSamples, fragCount, totalBytes)
	}
	if peakDelta > 48<<20 {
		t.Fatalf("MKV peak live HeapAlloc delta = %.1f MiB while streaming %.1f MiB", float64(peakDelta)/(1<<20), float64(totalBytes)/(1<<20))
	}
	if ring.Stats().Entries != 0 {
		t.Fatalf("expected huge MKV video to bypass segcache, got entries=%d", ring.Stats().Entries)
	}

	// 2. Small AC-3 audio track inside the same 74 MiB MKV cluster MUST still be cached!
	respA1, err := http.Get(srv.URL + "/media/v1/assets/502/remux/audio-1/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET MKV audio (cold): %v", err)
	}
	aBody1, err := io.ReadAll(respA1.Body)
	_ = respA1.Body.Close()
	if err != nil || respA1.StatusCode != http.StatusOK || respA1.Header.Get(headerGobyCache) != "MISS" {
		t.Fatalf("MKV audio cold status=%d cache=%q err=%v", respA1.StatusCode, respA1.Header.Get(headerGobyCache), err)
	}
	if ring.Stats().Entries != 1 {
		t.Fatalf("expected small MKV audio to be cached in segcache, entries=%d", ring.Stats().Entries)
	}

	readsBeforeAudioHit := backend.readCalls.Load()
	respA2, err := http.Get(srv.URL + "/media/v1/assets/502/remux/audio-1/seg/0.m4s?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET MKV audio (warm): %v", err)
	}
	aBody2, err := io.ReadAll(respA2.Body)
	_ = respA2.Body.Close()
	if err != nil || respA2.StatusCode != http.StatusOK || respA2.Header.Get(headerGobyCache) != "HIT" {
		t.Fatalf("MKV audio warm status=%d cache=%q err=%v", respA2.StatusCode, respA2.Header.Get(headerGobyCache), err)
	}
	if !bytes.Equal(aBody1, aBody2) || backend.readCalls.Load() != readsBeforeAudioHit {
		t.Fatalf("MKV audio warm hit mismatch or touched origin")
	}

	// 3. Raw GBRA audio from the same huge cluster also streams cleanly and caches.
	respRaw1, err := http.Get(srv.URL + "/media/v1/assets/502/remux/raw-audio-1/seg/0.gbra?ticket=" + tok)
	if err != nil {
		t.Fatalf("GET MKV raw audio: %v", err)
	}
	rawBody, err := io.ReadAll(respRaw1.Body)
	_ = respRaw1.Body.Close()
	if err != nil || respRaw1.StatusCode != http.StatusOK {
		t.Fatalf("MKV raw audio status=%d err=%v", respRaw1.StatusCode, err)
	}
	parsedRaw, err := cmaf.UnmarshalRawAudioSegment(rawBody)
	if err != nil || len(parsedRaw.Packets) != numFrames {
		t.Fatalf("UnmarshalRawAudioSegment: err=%v packets=%d", err, len(parsedRaw.Packets))
	}
}

func TestRemuxBoundedDelivery_CacheAdmissionLimitIndependentOfBoxLimit(t *testing.T) {
	t.Parallel()

	// Configure a 4 MiB segcache while streaming a 12 MiB multi-fragment segment
	// (well within the 32 MiB box limit, but exceeding the 4 MiB cache budget).
	ra, idxBlob, durMS := buildVirtualMP4Asset(
		t,
		[]int{48, 8},
		[]uint32{256 << 10, 16 << 10}, // seg 0 = 12 MiB, seg 1 = 128 KiB
		[]int64{4_000, 4_000},
	)
	backend := &virtualFileBackend{
		files: map[string]virtualFileEntry{"movies/tightcache.mp4": {ra: ra, size: ra.fileSize}},
	}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:       signer,
		Segments:     ring,
		IndexBuilder: &staticIndexBuilder{blobs: map[string][]byte{"movies/tightcache.mp4": idxBlob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				503: {
					AssetID:       503,
					RelPath:       "movies/tightcache.mp4",
					Container:     "mp4",
					FileSize:      ra.fileSize,
					DurationMS:    durMS,
					MediaRevision: 1,
					Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	tok := mintRemuxTestTicket(t, signer, 503, 0, 0)

	// Warm seg 1 (128 KiB).
	recWarm := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recWarm, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recWarm.Code != http.StatusOK || recWarm.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("warm seg 1 status=%d cache=%q", recWarm.Code, recWarm.Header().Get(headerGobyCache))
	}
	before := ring.Stats()

	// Serve 12 MiB seg 0 -> must stream with MISS without evicting seg 1.
	recBig := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recBig, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/0.m4s?ticket="+tok, nil))
	if recBig.Code != http.StatusOK || recBig.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("12 MiB seg 0 status=%d cache=%q", recBig.Code, recBig.Header().Get(headerGobyCache))
	}
	if recBig.Body.Len() < 12<<20 {
		t.Fatalf("12 MiB seg 0 truncated: len=%d", recBig.Body.Len())
	}
	after := ring.Stats()
	if after.Entries != before.Entries || after.UsedBytes != before.UsedBytes {
		t.Fatalf("12 MiB seg 0 evicted/mutated 4 MiB cache: before=%+v after=%+v", before, after)
	}

	// Verify seg 1 is still a warm HIT.
	recHit := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recHit, httptest.NewRequest(http.MethodGet, "/media/v1/assets/503/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recHit.Code != http.StatusOK || recHit.Header().Get(headerGobyCache) != "HIT" {
		t.Fatalf("seg 1 expected HIT after streaming 12 MiB seg 0, got status=%d cache=%q", recHit.Code, recHit.Header().Get(headerGobyCache))
	}
}

func TestRemuxBoundedDelivery_OversizedSingleSampleReturns422ZeroPartialBytes(t *testing.T) {
	t.Parallel()

	oversized := int(cmaf.MaxBrowserBoxBytes) - 7 // mdat = 32 MiB + 1 byte

	t.Run("MP4_GET_and_HEAD", func(t *testing.T) {
		t.Parallel()
		const baseOff int64 = 4096
		sizes := []uint32{4 << 20, 4 << 20, 4 << 20, uint32(oversized), 1 << 20}
		offs := make([]int64, len(sizes))
		cur := baseOff
		for i, sz := range sizes {
			offs[i] = cur
			cur += int64(sz)
		}
		ra := &mpVirtualMP4RA{
			baseOffset:   baseOff,
			sampleSizes:  sizes,
			sampleOffs:   offs,
			keySet:       map[int]bool{0: true},
			fileSize:     cur,
			failAtOffset: -1,
			truncateAt:   -1,
		}
		built := &cmaftest.BuiltIndex{
			Container:     "mp4",
			DurationMS:    4_000,
			VideoTrackIdx: 0,
			VideoTrack: &cmaf.TrackConfig{
				TrackID:       1,
				Codec:         cmaf.CodecH264,
				Timescale:     90_000,
				Duration:      5 * 3600,
				Width:         1920,
				Height:        1080,
				CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
				NALLengthSize: 4,
			},
			Keyframes: []cmaf.Keyframe{{SampleIndex: 0, Offset: baseOff}},
			MP4: &cmaftest.MP4IndexData{
				FileSize:       cur,
				MovieTimescale: 1000,
				MovieDuration:  4_000,
				Video: &cmaftest.MP4TrackTable{
					SampleCount:   uint32(len(sizes)),
					SampleSizes:   sizes,
					CO64:          []uint64{uint64(baseOff)},
					STSC:          []cmaftest.MP4STSCEntry{{FirstChunk: 1, SamplesPerChunk: uint32(len(sizes))}},
					STSS:          []uint32{1},
					HasSTSS:       true,
					STTS:          []cmaftest.MP4STTSEntry{{Count: uint32(len(sizes)), Delta: 3600}},
					TotalDuration: 5 * 3600,
				},
			},
		}
		blob, err := cmaftest.MarshalMultiAudioIndex(built, 1, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
		if err != nil {
			t.Fatalf("MarshalMultiAudioIndex: %v", err)
		}
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"oversize.mp4": {ra: ra, size: cur}}}
		ring, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()

		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:       signer,
			Segments:     ring,
			IndexBuilder: &staticIndexBuilder{blobs: map[string][]byte{"oversize.mp4": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					504: {
						AssetID: 504, RelPath: "oversize.mp4", Container: "mp4",
						FileSize: cur, DurationMS: 4_000, MediaRevision: 1,
						Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		tok := mintRemuxTestTicket(t, signer, 504, 0, 0)

		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/media/v1/assets/504/remux/video/seg/0.m4s?ticket="+tok, nil))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s oversized MP4 status = %d, want 422 (body=%q)", method, rec.Code, rec.Body.String())
			}
		}
		if backend.readCalls.Load() != 0 {
			t.Fatalf("oversized MP4 sample read %d times, want 0", backend.readCalls.Load())
		}
		if ring.Stats().Entries != 0 {
			t.Fatalf("oversized MP4 must not cache anything, entries=%d", ring.Stats().Entries)
		}
	})

	t.Run("MKV_GET_and_HEAD", func(t *testing.T) {
		t.Parallel()
		ra, blob, durMS := buildVirtualMKVAsset(t, []int{4 << 20, 4 << 20, 4 << 20, oversized, 1 << 20}, 0, 40)
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"oversize.mkv": {ra: ra, size: ra.fileSize}}}
		ring, err := segcache.NewRingStore(16<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()

		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:              signer,
			Segments:            ring,
			BlockCacheBlockSize: 2 << 20,
			BlockCacheMaxBytes:  8 << 20,
			IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"oversize.mkv": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					505: {
						AssetID: 505, RelPath: "oversize.mkv", Container: "mkv",
						FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
						Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		tok := mintRemuxTestTicket(t, signer, 505, 0, 0)

		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/media/v1/assets/505/remux/video/seg/0.m4s?ticket="+tok, nil))
			if rec.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%s oversized MKV status = %d, want 422 (body=%q)", method, rec.Code, rec.Body.String())
			}
		}
		if ring.Stats().Entries != 0 {
			t.Fatalf("oversized MKV must not cache anything, entries=%d", ring.Stats().Entries)
		}
	})
}

func TestRemuxBoundedDelivery_MidStreamFailureAbortsHTTPNeverFalseEOS(t *testing.T) {
	t.Parallel()

	ioErr := errors.New("injected backend mid-stream error")

	assertAbortedHTTP := func(t *testing.T, srvURL, path string, ring *segcache.RingStore) {
		t.Helper()
		resp, err := http.Get(srvURL + path)
		if err != nil {
			t.Fatalf("expected HTTP 200 headers from fragment 0 before mid-stream abort, got request error: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected HTTP 200 after fragment 0 flushed before mid-stream failure, got status %d", resp.StatusCode)
		}
		body, readErr := io.ReadAll(resp.Body)
		if readErr == nil {
			t.Fatalf("mid-stream failure returned clean HTTP 200 EOF (false EOS! read %d bytes)", len(body))
		}
		if len(body) == 0 {
			t.Fatalf("expected >= 1 flushed fragment before mid-stream abort, got 0 bytes (err=%v)", readErr)
		}
		if ring.Stats().Entries != 0 {
			t.Fatalf("partial failed segment must NEVER be cached: entries=%d", ring.Stats().Entries)
		}
	}

	t.Run("MP4_io_error_after_first_fragment", func(t *testing.T) {
		t.Parallel()
		// 24 MiB segment (3 fragments of ~8 MiB) on a 4 MiB cache -> streams progressively.
		ra, blob, durMS := buildVirtualMP4Asset(t, []int{96}, []uint32{256 << 10}, []int64{4_000})
		ra.failAtOffset = ra.sampleOffs[60] // fails in fragment 2 after fragment 0 & 1 flushed!
		ra.failErr = ioErr
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"fail.mp4": {ra: ra, size: ra.fileSize}}}
		ring, err := segcache.NewRingStore(4<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()
		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:              signer,
			Segments:            ring,
			BlockCacheBlockSize: 2 << 20,
			BlockCacheMaxBytes:  8 << 20,
			IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"fail.mp4": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					506: {
						AssetID: 506, RelPath: "fail.mp4", Container: "mp4",
						FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
						Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		srv := httptest.NewServer(svc.Handler())
		defer srv.Close()
		tok := mintRemuxTestTicket(t, signer, 506, 0, 0)
		assertAbortedHTTP(t, srv.URL, "/media/v1/assets/506/remux/video/seg/0.m4s?ticket="+tok, ring)
	})

	t.Run("MP4_truncation_after_first_fragment", func(t *testing.T) {
		t.Parallel()
		ra, blob, durMS := buildVirtualMP4Asset(t, []int{96}, []uint32{256 << 10}, []int64{4_000})
		ra.truncateAt = ra.sampleOffs[60] + 1024
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"trunc.mp4": {ra: ra, size: ra.fileSize}}}
		ring, err := segcache.NewRingStore(4<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()
		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:       signer,
			Segments:     ring,
			IndexBuilder: &staticIndexBuilder{blobs: map[string][]byte{"trunc.mp4": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					507: {
						AssetID: 507, RelPath: "trunc.mp4", Container: "mp4",
						FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
						Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		srv := httptest.NewServer(svc.Handler())
		defer srv.Close()
		tok := mintRemuxTestTicket(t, signer, 507, 0, 0)
		assertAbortedHTTP(t, srv.URL, "/media/v1/assets/507/remux/video/seg/0.m4s?ticket="+tok, ring)
	})

	t.Run("MKV_io_error_after_first_fragment", func(t *testing.T) {
		t.Parallel()
		vSizes := make([]int, 96)
		for i := range vSizes {
			vSizes[i] = 256 << 10 // 24 MiB MKV cluster
		}
		ra, blob, durMS := buildVirtualMKVAsset(t, vSizes, 0, 40)
		// Arm failure once Pass 1 reaches the final element so Pass 1 completes,
		// fragments 0 & 1 flush over HTTP 200, and Pass 2 fails on frame 60.
		wrapped := &conditionalFailMKVRA{
			base:      ra,
			armAt:     ra.elements[len(ra.elements)-1].off,
			failAfter: ra.elements[62].off,
			failErr:   ioErr,
		}
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"fail.mkv": {ra: wrapped, size: ra.fileSize}}}
		ring, err := segcache.NewRingStore(4<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()
		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:              signer,
			Segments:            ring,
			BlockCacheBlockSize: 2 << 20,
			BlockCacheMaxBytes:  4 << 20, // small block cache so Pass 2 re-reads frame 60
			IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"fail.mkv": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					508: {
						AssetID: 508, RelPath: "fail.mkv", Container: "mkv",
						FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
						Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		srv := httptest.NewServer(svc.Handler())
		defer srv.Close()
		tok := mintRemuxTestTicket(t, signer, 508, 0, 0)
		assertAbortedHTTP(t, srv.URL, "/media/v1/assets/508/remux/video/seg/0.m4s?ticket="+tok, ring)
	})

	t.Run("MKV_large_raw_audio_io_error_after_header", func(t *testing.T) {
		t.Parallel()
		// Large GBRA AC-3 segment (> 6 MiB) on a 2 MiB cache -> streams in bounded chunks.
		vSizes := make([]int, 96)
		for i := range vSizes {
			vSizes[i] = 100 << 10
		}
		ra, blob, durMS := buildVirtualMKVAsset(t, vSizes, 64<<10, 40) // 96 * 64 KiB = 6 MiB AC-3
		wrapped := &conditionalFailMKVRA{
			base:      ra,
			armAt:     ra.elements[len(ra.elements)-1].off,
			failAfter: ra.elements[len(ra.elements)/2].off,
			failErr:   ioErr,
		}
		backend := &virtualFileBackend{files: map[string]virtualFileEntry{"fail_raw.mkv": {ra: wrapped, size: ra.fileSize}}}
		ring, err := segcache.NewRingStore(2<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()
		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:              signer,
			Segments:            ring,
			BlockCacheBlockSize: 2 << 20,
			BlockCacheMaxBytes:  2 << 20,
			IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"fail_raw.mkv": blob}},
			Assets: &mapAssetResolver{
				backend: backend,
				assets: map[int64]AssetMeta{
					511: {
						AssetID: 511, RelPath: "fail_raw.mkv", Container: "mkv",
						FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
						Video:       &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
						AudioTracks: []TrackMeta{{Index: 1, Codec: "ac3", Channels: 6, Language: "eng", IsDefault: true}},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()
		srv := httptest.NewServer(svc.Handler())
		defer srv.Close()
		tok := mintRemuxTestTicket(t, signer, 511, 0, 0)
		assertAbortedHTTP(t, srv.URL, "/media/v1/assets/511/remux/raw-audio-1/seg/0.gbra?ticket="+tok, ring)
	})
}

type conditionalFailMKVRA struct {
	base       *mpVirtualMKVRA
	armAt      int64
	failAfter  int64
	failErr    error
	reachedEnd atomic.Bool
	armed      atomic.Bool
}

func (c *conditionalFailMKVRA) ReadAt(p []byte, off int64) (int, error) {
	if c.armed.Load() && off >= c.failAfter {
		return 0, c.failErr
	}
	if c.reachedEnd.Load() && off < c.failAfter {
		c.armed.Store(true)
	}
	n, err := c.base.ReadAt(p, off)
	if off+int64(n) >= c.armAt {
		c.reachedEnd.Store(true)
	}
	return n, err
}

func TestRemuxBoundedDelivery_ProgressiveBackpressureAndWindowedTimeline(t *testing.T) {
	t.Parallel()

	// 3-segment MP4:
	//   seg 0: [0, 4000) ms, 128 KiB (normal)
	//   seg 1: [4000, 12000) ms, 24 MiB (large streaming segment > 4 MiB cache budget)
	//   seg 2: [12000, 16000) ms, 128 KiB (normal)
	ra, blob, durMS := buildVirtualMP4Asset(
		t,
		[]int{8, 96, 8},
		[]uint32{16 << 10, 256 << 10, 16 << 10},
		[]int64{4_000, 8_000, 4_000},
	)
	backend := &virtualFileBackend{files: map[string]virtualFileEntry{"win.mp4": {ra: ra, size: ra.fileSize}}}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:              signer,
		Segments:            ring,
		BlockCacheBlockSize: 2 << 20,
		BlockCacheMaxBytes:  8 << 20,
		IndexBuilder:        &staticIndexBuilder{blobs: map[string][]byte{"win.mp4": blob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				509: {
					AssetID: 509, RelPath: "win.mp4", Container: "mp4",
					FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
					Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// 1. Progressive flush check: first Flush() occurs before the backend has
	// read the tail of the 24 MiB segment.
	tailOff := ra.sampleOffs[8+90]
	var (
		flushedBeforeTail bool
		flushCount        int
	)
	pw := &probingFlushRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		onFlush: func(written int) {
			flushCount++
			if flushCount == 1 && written > 0 && ra.maxOffRead.Load() < tailOff {
				flushedBeforeTail = true
			}
		},
	}
	// Logical window [4000, 16000) ms -> seg 0 is physical seg 1 (24 MiB), segCount = 2, relEndMS = 8000.
	tokWin := mintRemuxTestTicket(t, signer, 509, 4_000, 16_000)
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/509/remux/video/seg/at.m4s?from_ms=1500&ticket="+tokWin, nil)
	svc.Handler().ServeHTTP(pw, req)
	if pw.Code != http.StatusOK {
		t.Fatalf("windowed seek status = %d, want 200", pw.Code)
	}
	if !flushedBeforeTail || flushCount < 3 {
		t.Fatalf("expected progressive flush before tail read (flushedBeforeTail=%v, flushCount=%d)", flushedBeforeTail, flushCount)
	}
	if got := pw.Header().Get(headerGobyCache); got != "MISS" {
		t.Fatalf("X-Goby-Cache = %q, want MISS", got)
	}
	if got := pw.Header().Get(headerGobySegIndex); got != "0" {
		t.Fatalf("X-Goby-Seg-Index = %q, want 0", got)
	}
	if got := pw.Header().Get(headerGobySegCount); got != "2" {
		t.Fatalf("X-Goby-Seg-Count = %q, want 2", got)
	}
	if got := pw.Header().Get(headerGobySegEndMS); got != "8000" {
		t.Fatalf("X-Goby-Seg-End-MS = %q, want 8000", got)
	}
	if got := pw.Header().Get("Cache-Control"); got != cacheControlNoStore {
		t.Fatalf("Cache-Control = %q, want %q", got, cacheControlNoStore)
	}
	if pw.Body.Len() < 24<<20 {
		t.Fatalf("windowed large seg body len = %d, want >= 24 MiB", pw.Body.Len())
	}
}

type probingFlushRecorder struct {
	*httptest.ResponseRecorder
	onFlush func(written int)
}

func (p *probingFlushRecorder) Flush() {
	p.ResponseRecorder.Flush()
	if p.onFlush != nil {
		p.onFlush(p.Body.Len())
	}
}

// statsCountingStore wraps a RingStore to verify zero Stats() calls on warm RAM
// hits and zero duplicate Get() calls on cold misses.
type statsCountingStore struct {
	*segcache.RingStore
	statsCalls        atomic.Int64
	getCalls          atomic.Int64
	getOrComputeCalls atomic.Int64
}

func (s *statsCountingStore) Stats() segcache.Stats {
	s.statsCalls.Add(1)
	return s.RingStore.Stats()
}

func (s *statsCountingStore) Get(ctx context.Context, key segcache.SegmentKey) ([]byte, error) {
	s.getCalls.Add(1)
	return s.RingStore.Get(ctx, key)
}

func (s *statsCountingStore) GetOrCompute(ctx context.Context, key segcache.SegmentKey, compute func(context.Context) ([]byte, error)) ([]byte, error) {
	s.getOrComputeCalls.Add(1)
	return s.RingStore.GetOrCompute(ctx, key, compute)
}

func TestRemuxBoundedDelivery_WarmHitHotPathNoStatsOrExtraGet(t *testing.T) {
	t.Parallel()

	ra, blob, durMS := buildVirtualMP4Asset(
		t,
		[]int{40, 8},
		[]uint32{256 << 10, 8 << 10}, // seg 0 = 10 MiB (> 4 MiB cache), seg 1 = 64 KiB (cacheable)
		[]int64{4_000, 4_000},
	)
	backend := &virtualFileBackend{files: map[string]virtualFileEntry{"hot.mp4": {ra: ra, size: ra.fileSize}}}
	ring, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = ring.Close() }()
	store := &statsCountingStore{RingStore: ring}

	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:       signer,
		Segments:     store,
		IndexBuilder: &staticIndexBuilder{blobs: map[string][]byte{"hot.mp4": blob}},
		Assets: &mapAssetResolver{
			backend: backend,
			assets: map[int64]AssetMeta{
				510: {
					AssetID: 510, RelPath: "hot.mp4", Container: "mp4",
					FileSize: ra.fileSize, DurationMS: durMS, MediaRevision: 1,
					Video: &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1920, Height: 1080},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()
	tok := mintRemuxTestTicket(t, signer, 510, 0, 0)

	// 1. Cold miss on cacheable seg 1: exactly 1 GetOrCompute call, 0 outer Get calls.
	recCold := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recCold, httptest.NewRequest(http.MethodGet, "/media/v1/assets/510/remux/video/seg/1.m4s?ticket="+tok, nil))
	if recCold.Code != http.StatusOK || recCold.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("cold seg 1 status=%d cache=%q", recCold.Code, recCold.Header().Get(headerGobyCache))
	}
	if store.getCalls.Load() != 0 || store.getOrComputeCalls.Load() != 1 {
		t.Fatalf("cold cacheable miss issued get=%d getOrCompute=%d, want 0 and 1", store.getCalls.Load(), store.getOrComputeCalls.Load())
	}

	// 2. 50 warm hits on seg 1: ZERO Stats() calls, ZERO origin reads!
	statsBefore := store.statsCalls.Load()
	readsBefore := backend.readCalls.Load()
	for i := 0; i < 50; i++ {
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/510/remux/video/seg/1.m4s?ticket="+tok, nil))
		if rec.Code != http.StatusOK || rec.Header().Get(headerGobyCache) != "HIT" {
			t.Fatalf("warm hit %d status=%d cache=%q", i, rec.Code, rec.Header().Get(headerGobyCache))
		}
	}
	if store.statsCalls.Load() != statsBefore {
		t.Fatalf("warm hits called Stats() %d times, want 0", store.statsCalls.Load()-statsBefore)
	}
	if backend.readCalls.Load() != readsBefore {
		t.Fatalf("warm hits read origin %d times, want 0", backend.readCalls.Load()-readsBefore)
	}

	// 3. Cold miss on uncacheable 10 MiB seg 0: ZERO outer Get() calls (no remote L2 GET amplification).
	getsBefore := store.getCalls.Load()
	recBig := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recBig, httptest.NewRequest(http.MethodGet, "/media/v1/assets/510/remux/video/seg/0.m4s?ticket="+tok, nil))
	if recBig.Code != http.StatusOK || recBig.Header().Get(headerGobyCache) != "MISS" {
		t.Fatalf("uncacheable seg 0 status=%d cache=%q", recBig.Code, recBig.Header().Get(headerGobyCache))
	}
	if store.getCalls.Load() != getsBefore {
		t.Fatalf("known-oversize uncacheable miss called Get() %d times, want 0", store.getCalls.Load()-getsBefore)
	}
}
