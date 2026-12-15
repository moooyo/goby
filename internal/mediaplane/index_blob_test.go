package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestPrecomputedIndexBlobColdStartZeroStorageReads(t *testing.T) {
	ctx := context.Background()
	mp4Bytes, origIdx := buildSyntheticAVMP4Fixture()

	// Precompute goby.idx.v2 with embedded prebuilt init.mp4 segments.
	wantVInit, err := origIdx.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("BuildVideoInitSegment: %v", err)
	}
	wantAInit, err := origIdx.BuildAudioInitSegment(0)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment: %v", err)
	}
	idxBlobBytes, err := cmaftest.MarshalMultiAudioIndex(origIdx, 1735689600_000000000, cmaftest.IndexEncodeOptions{
		IncludePrebuiltInits: true,
	})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex: %v", err)
	}

	blobStore := blob.NewMemoryStore()
	idxBlobKey, _, err := blobStore.Put(ctx, bytes.NewReader(idxBlobBytes))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	memBackend := storage.NewMemoryBackend()
	if err := memBackend.Put("movies/demo.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}
	countingBackend := &countingReaderAtBackend{Backend: memBackend, opens: &atomic.Int64{}}

	const assetID int64 = 101
	resolver := &mapAssetResolver{
		backend: countingBackend,
		assets: map[int64]AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        501,
				LibraryID:     1,
				RelPath:       "movies/demo.mp4",
				FileSize:      int64(len(mp4Bytes)),
				MtimeNS:       1735689600_000000000,
				Container:     "mp4",
				DurationMS:    origIdx.DurationMS,
				MediaRevision: 1,
				IndexBlobKey:  idxBlobKey,
				IndexVersion:  int16(cmaf.IndexFormatVersion),
				Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
				AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
			},
		},
	}

	var missCalled atomic.Int32
	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: resolver,
		Blobs:  blobStore,
		OnIndexMiss: func(_ context.Context, _ AssetMeta, _ []byte) {
			missCalled.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// 1. master.m3u8 -> 0 OpenReaderAt calls
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxMaster(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/master.m3u8", nil), assetID, ""); err != nil {
		t.Fatalf("ServeRemuxMaster: %v", err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
		t.Fatalf("unexpected master.m3u8: status=%d body=%q", rec.Code, rec.Body.String())
	}

	// 2. video/main.m3u8 and audio-1/main.m3u8 -> 0 OpenReaderAt calls
	for _, track := range []string{"video", "audio-1"} {
		rec = httptest.NewRecorder()
		if err := svc.ServeRemuxPlaylist(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/"+track+"/main.m3u8", nil), assetID, track, ""); err != nil {
			t.Fatalf("ServeRemuxPlaylist(%s): %v", track, err)
		}
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "init.mp4") {
			t.Fatalf("unexpected %s main.m3u8: status=%d", track, rec.Code)
		}
	}

	// 3. video/init.mp4 and audio-1/init.mp4 served from PrebuiltInits -> 0 OpenReaderAt calls
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/init.mp4", nil), assetID, "video"); err != nil {
		t.Fatalf("ServeRemuxInit(video): %v", err)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantVInit) {
		t.Fatal("served video init.mp4 does not match prebuilt init bytes")
	}

	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/audio-1/init.mp4", nil), assetID, "audio-1"); err != nil {
		t.Fatalf("ServeRemuxInit(audio-1): %v", err)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantAInit) {
		t.Fatal("served audio-1 init.mp4 does not match prebuilt init bytes")
	}

	if gotOpens := countingBackend.opens.Load(); gotOpens != 0 {
		t.Fatalf("expected 0 source storage OpenReaderAt calls for master/playlist/init, got %d", gotOpens)
	}
	if missCalled.Load() != 0 {
		t.Fatalf("expected 0 OnIndexMiss callbacks on L2 hit, got %d", missCalled.Load())
	}
	stats := svc.IndexStats()
	if stats.BlobHits != 1 || stats.BlobMisses != 0 || stats.BlobCorrupt != 0 {
		t.Fatalf("IndexStats = %+v, want {BlobHits:1 BlobMisses:0 BlobCorrupt:0}", stats)
	}

	// 4. Subsequent segment fetch opens source storage to read media samples and returns valid moof+mdat.
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/seg/0.m4s", nil), assetID, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if !hasTopLevelMP4Box(rec.Body.Bytes(), "moof") || !hasTopLevelMP4Box(rec.Body.Bytes(), "mdat") {
		t.Fatal("remux video segment missing moof/mdat")
	}
	if gotOpens := countingBackend.opens.Load(); gotOpens != 1 {
		t.Fatalf("expected exactly 1 source storage OpenReaderAt for seg 0, got %d", gotOpens)
	}
}

func TestCorruptIndexBlobFallsBackToStorageAndSelfHeals(t *testing.T) {
	ctx := context.Background()
	mp4Bytes := buildSyntheticAVMP4()

	blobStore := blob.NewMemoryStore()
	corruptKey, _, err := blobStore.Put(ctx, bytes.NewReader([]byte("GBIX-corrupt-index-payload")))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	memBackend := storage.NewMemoryBackend()
	if err := memBackend.Put("movies/corrupt.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}
	countingBackend := &countingReaderAtBackend{Backend: memBackend, opens: &atomic.Int64{}}

	const assetID int64 = 202
	resolver := &mapAssetResolver{
		backend: countingBackend,
		assets: map[int64]AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        502,
				LibraryID:     1,
				RelPath:       "movies/corrupt.mp4",
				FileSize:      int64(len(mp4Bytes)),
				MtimeNS:       1735689600_000000000,
				Container:     "mp4",
				DurationMS:    4000,
				MediaRevision: 2,
				IndexBlobKey:  corruptKey,
				IndexVersion:  1,
				Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
				AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
			},
		},
	}

	missCh := make(chan AssetMeta, 1)
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       resolver,
		Blobs:        blobStore,
		IndexBuilder: testGoMediaIndexBuilder{},
		OnIndexMiss: func(_ context.Context, asset AssetMeta, raw []byte) {
			if _, _, err := cmaf.UnmarshalMultiAudioIndex(raw, asset.FileSize); err != nil {
				t.Errorf("invalid repair payload: %v", err)
			}
			select {
			case missCh <- asset:
			default:
			}
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxMaster(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/202/remux/master.m3u8", nil), assetID, ""); err != nil {
		t.Fatalf("ServeRemuxMaster should transparently fall back on corrupt blob: %v", err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "#EXTM3U") {
		t.Fatalf("unexpected fallback master.m3u8: status=%d", rec.Code)
	}

	if gotOpens := countingBackend.opens.Load(); gotOpens != 1 {
		t.Fatalf("expected 1 OpenReaderAt fallback call, got %d", gotOpens)
	}
	stats := svc.IndexStats()
	if stats.BlobHits != 0 || stats.BlobMisses != 1 || stats.BlobCorrupt != 1 {
		t.Fatalf("IndexStats = %+v, want {BlobHits:0 BlobMisses:1 BlobCorrupt:1}", stats)
	}

	select {
	case missed := <-missCh:
		if missed.AssetID != assetID {
			t.Fatalf("OnIndexMiss assetID = %d, want %d", missed.AssetID, assetID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected OnIndexMiss callback to fire for self-healing")
	}
}

type spyDirectIndexBuilder struct {
	inner       media.PureGoMediaIndexBuilder
	directCalls atomic.Int32
	blobCalls   atomic.Int32
	marshalCalls atomic.Int32
}

var _ DirectMediaIndexBuilder = (*spyDirectIndexBuilder)(nil)

func (s *spyDirectIndexBuilder) BuildMediaIndex(ctx context.Context, backend storage.Backend, relPath string, sourceMtimeNS int64, videoIdx int, audioIdxs []int) ([]byte, error) {
	s.blobCalls.Add(1)
	return s.inner.BuildMediaIndex(ctx, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
}

func (s *spyDirectIndexBuilder) BuildDirectMediaIndex(ctx context.Context, backend storage.Backend, relPath string, videoIdx int, audioIdxs []int) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	s.directCalls.Add(1)
	return s.inner.BuildDirectMediaIndex(ctx, backend, relPath, videoIdx, audioIdxs)
}

func (s *spyDirectIndexBuilder) MarshalMediaIndex(idx *cmaf.MultiAudioIndex, prebuilt *cmaf.PrebuiltInits, sourceMtimeNS int64) ([]byte, error) {
	s.marshalCalls.Add(1)
	return s.inner.MarshalMediaIndex(idx, prebuilt, sourceMtimeNS)
}

func buildMinimalParseableMP4ForDirectTest() []byte {
	box := func(typ string, payload []byte) []byte {
		out := make([]byte, 8+len(payload))
		binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
		copy(out[4:8], typ)
		copy(out[8:], payload)
		return out
	}
	fullBox := func(typ string, ver byte, flags uint32, payload []byte) []byte {
		b := make([]byte, 4+len(payload))
		b[0], b[1], b[2], b[3] = ver, byte(flags>>16), byte(flags>>8), byte(flags)
		copy(b[4:], payload)
		return box(typ, b)
	}

	ftyp := box("ftyp", []byte("isom\x00\x00\x02\x00isomavc1"))
	mdatDataStart := uint32(len(ftyp) + 8)
	var mdatPayload []byte

	// 25 H.264 frames (1s @ 25fps) + 4 AAC frames.
	vSizes := make([]uint32, 25)
	vOff := mdatDataStart
	for i := range vSizes {
		nal := []byte{0x41, byte(i), 1, 2, 3, 4}
		if i == 0 {
			nal[0] = 0x65
		}
		sample := append(binary.BigEndian.AppendUint32(nil, uint32(len(nal))), nal...)
		mdatPayload = append(mdatPayload, sample...)
		vSizes[i] = uint32(len(sample))
	}
	aOff := mdatDataStart + uint32(len(mdatPayload))
	for i := 0; i < 4; i++ {
		mdatPayload = append(mdatPayload, 0x21, byte(i), 0xAA, 0xBB)
	}
	mdat := box("mdat", mdatPayload)

	mvhdBody := make([]byte, 96)
	binary.BigEndian.PutUint32(mvhdBody[8:12], 1000)
	binary.BigEndian.PutUint32(mvhdBody[12:16], 1000)

	tkhd := func(id uint32, w, h uint16) []byte {
		b := make([]byte, 80)
		binary.BigEndian.PutUint32(b[8:12], id)
		binary.BigEndian.PutUint32(b[16:20], 1000)
		binary.BigEndian.PutUint32(b[36:40], 0x00010000)
		binary.BigEndian.PutUint32(b[52:56], 0x00010000)
		binary.BigEndian.PutUint32(b[68:72], 0x40000000)
		binary.BigEndian.PutUint32(b[72:76], uint32(w)<<16)
		binary.BigEndian.PutUint32(b[76:80], uint32(h)<<16)
		return fullBox("tkhd", 0, 3, b)
	}
	mdhd := func(ts, dur uint32) []byte {
		b := make([]byte, 20)
		binary.BigEndian.PutUint32(b[8:12], ts)
		binary.BigEndian.PutUint32(b[12:16], dur)
		binary.BigEndian.PutUint16(b[16:18], uint16('e'-0x60)<<10|uint16('n'-0x60)<<5|uint16('g'-0x60))
		return fullBox("mdhd", 0, 0, b)
	}
	hdlr := func(h string) []byte {
		b := make([]byte, 21)
		copy(b[4:8], h)
		return fullBox("hdlr", 0, 0, b)
	}

	sps := []byte{0x67, 0x64, 0x00, 0x1F, 0xAC, 0xD9, 0x40, 0x78}
	pps := []byte{0x68, 0xEB, 0xEC, 0xB2}
	avcc := append([]byte{1, sps[1], sps[2], sps[3], 0xFF, 0xE1, 0, byte(len(sps))}, sps...)
	avcc = append(avcc, 1, 0, byte(len(pps)))
	avcc = append(avcc, pps...)
	vEntry := make([]byte, 78)
	binary.BigEndian.PutUint16(vEntry[6:8], 1)
	binary.BigEndian.PutUint16(vEntry[24:26], 1280)
	binary.BigEndian.PutUint16(vEntry[26:28], 720)
	vEntry = append(vEntry, box("avcC", avcc)...)
	vSTSD := fullBox("stsd", 0, 0, append(binary.BigEndian.AppendUint32(nil, 1), box("avc1", vEntry)...))
	vSTSZ := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 0), 25)
	for _, sz := range vSizes {
		vSTSZ = binary.BigEndian.AppendUint32(vSTSZ, sz)
	}
	vTrak := box("trak", bytes.Join([][]byte{
		tkhd(1, 1280, 720),
		box("mdia", bytes.Join([][]byte{
			mdhd(25000, 25000),
			hdlr("vide"),
			box("minf", box("stbl", bytes.Join([][]byte{
				vSTSD,
				fullBox("stts", 0, 0, []byte{0, 0, 0, 1, 0, 0, 0, 25, 0, 0, 0x03, 0xE8}),
				fullBox("stss", 0, 0, []byte{0, 0, 0, 1, 0, 0, 0, 1}),
				fullBox("stsc", 0, 0, []byte{0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 25, 0, 0, 0, 1}),
				fullBox("stco", 0, 0, append([]byte{0, 0, 0, 1}, binary.BigEndian.AppendUint32(nil, vOff)...)),
				fullBox("stsz", 0, 0, vSTSZ),
			}, nil))),
		}, nil)),
	}, nil))

	asc := []byte{0x11, 0x90}
	decCfgBody := append(append([]byte{0x40, 0x15}, make([]byte, 11)...), 0x05, 2, asc[0], asc[1])
	esBody := append([]byte{0, 1, 0, 0x04, byte(len(decCfgBody))}, decCfgBody...)
	esBody = append(esBody, 0x06, 0x01, 0x02)
	esds := fullBox("esds", 0, 0, append([]byte{0x03, byte(len(esBody))}, esBody...))
	aEntry := make([]byte, 28)
	binary.BigEndian.PutUint16(aEntry[6:8], 1)
	binary.BigEndian.PutUint16(aEntry[16:18], 2)
	binary.BigEndian.PutUint16(aEntry[18:20], 16)
	binary.BigEndian.PutUint32(aEntry[24:28], 48000<<16)
	aEntry = append(aEntry, esds...)
	aSTSD := fullBox("stsd", 0, 0, append(binary.BigEndian.AppendUint32(nil, 1), box("mp4a", aEntry)...))
	aTrak := box("trak", bytes.Join([][]byte{
		tkhd(2, 0, 0),
		box("mdia", bytes.Join([][]byte{
			mdhd(48000, 48000),
			hdlr("soun"),
			box("minf", box("stbl", bytes.Join([][]byte{
				aSTSD,
				fullBox("stts", 0, 0, []byte{0, 0, 0, 1, 0, 0, 0, 4, 0, 0, 0x2E, 0xE0}),
				fullBox("stsc", 0, 0, []byte{0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 4, 0, 0, 0, 1}),
				fullBox("stco", 0, 0, append([]byte{0, 0, 0, 1}, binary.BigEndian.AppendUint32(nil, aOff)...)),
				fullBox("stsz", 0, 0, []byte{0, 0, 0, 4, 0, 0, 0, 4}),
			}, nil))),
		}, nil)),
	}, nil))

	moov := box("moov", bytes.Join([][]byte{fullBox("mvhd", 0, 0, mvhdBody), vTrak, aTrak}, nil))
	return bytes.Join([][]byte{ftyp, mdat, moov}, nil)
}

func TestDirectIndexBuilderColdL3MissAndAsyncPersist(t *testing.T) {
	ctx := context.Background()
	mp4Bytes := buildMinimalParseableMP4ForDirectTest()

	memBackend := storage.NewMemoryBackend()
	if err := memBackend.Put("movies/direct.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}

	const assetID int64 = 303
	baseAsset := AssetMeta{
		AssetID:       assetID,
		ItemID:        503,
		LibraryID:     1,
		RelPath:       "movies/direct.mp4",
		FileSize:      int64(len(mp4Bytes)),
		MtimeNS:       1735689600_000000000,
		Container:     "mp4",
		DurationMS:    1000,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
	}

	// 1. With OnIndexMiss set: hot path calls BuildDirectMediaIndex (never BuildMediaIndex),
	//    and async goroutine marshals a valid goby.idx.v2 blob via MarshalMediaIndex.
	spy := &spyDirectIndexBuilder{}
	persistedCh := make(chan []byte, 1)
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{assetID: baseAsset}},
		Blobs:        blob.NewMemoryStore(),
		IndexBuilder: spy,
		OnIndexMiss: func(_ context.Context, asset AssetMeta, raw []byte) {
			if _, _, err := cmaf.UnmarshalMultiAudioIndex(raw, asset.FileSize); err != nil {
				t.Errorf("async persisted blob failed UnmarshalMultiAudioIndex: %v", err)
			}
			persistedCh <- raw
		},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/remux/video/init.mp4", nil), assetID, "video"); err != nil {
		t.Fatalf("ServeRemuxInit(video): %v", err)
	}
	if !hasTopLevelMP4Box(rec.Body.Bytes(), "ftyp") || !hasTopLevelMP4Box(rec.Body.Bytes(), "moov") {
		t.Fatal("ServeRemuxInit(video) missing ftyp/moov")
	}

	segRec := httptest.NewRecorder()
	if err := svc.ServeRemuxSegment(ctx, segRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/remux/video/seg/0.m4s", nil), assetID, "video", 0); err != nil {
		t.Fatalf("ServeRemuxSegment(video, 0): %v", err)
	}
	if !hasTopLevelMP4Box(segRec.Body.Bytes(), "moof") || !hasTopLevelMP4Box(segRec.Body.Bytes(), "mdat") {
		t.Fatal("ServeRemuxSegment(video, 0) missing moof/mdat")
	}

	if spy.directCalls.Load() != 1 {
		t.Fatalf("BuildDirectMediaIndex calls = %d, want 1", spy.directCalls.Load())
	}
	if spy.blobCalls.Load() != 0 {
		t.Fatalf("BuildMediaIndex calls = %d, want 0 on direct hot path", spy.blobCalls.Load())
	}

	select {
	case raw := <-persistedCh:
		if len(raw) < 64 {
			t.Fatalf("persisted blob unexpectedly small: %d bytes", len(raw))
		}
		if spy.marshalCalls.Load() != 1 {
			t.Fatalf("MarshalMediaIndex calls = %d, want 1", spy.marshalCalls.Load())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async OnIndexMiss persistence")
	}

	// 2. With OnIndexMiss == nil: MarshalMediaIndex is never called at all.
	spyNoPersist := &spyDirectIndexBuilder{}
	svcNoPersist, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{assetID: baseAsset}},
		Blobs:        blob.NewMemoryStore(),
		IndexBuilder: spyNoPersist,
	})
	if err != nil {
		t.Fatalf("NewService(no persist): %v", err)
	}
	rec = httptest.NewRecorder()
	if err := svcNoPersist.ServeRemuxMaster(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/remux/master.m3u8", nil), assetID, ""); err != nil {
		t.Fatalf("ServeRemuxMaster(no persist): %v", err)
	}
	if spyNoPersist.directCalls.Load() != 1 || spyNoPersist.blobCalls.Load() != 0 || spyNoPersist.marshalCalls.Load() != 0 {
		t.Fatalf("unexpected calls without OnIndexMiss: direct=%d blob=%d marshal=%d",
			spyNoPersist.directCalls.Load(), spyNoPersist.blobCalls.Load(), spyNoPersist.marshalCalls.Load())
	}

	// 3. Stale AssetMeta.FileSize is still caught on the direct path.
	staleAsset := baseAsset
	staleAsset.FileSize = int64(len(mp4Bytes)) + 123
	svcStale, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{assetID: staleAsset}},
		Blobs:        blob.NewMemoryStore(),
		IndexBuilder: media.NewPureGoMediaIndexBuilder(),
	})
	if err != nil {
		t.Fatalf("NewService(stale): %v", err)
	}
	if _, err := svcStale.getOrLoadIndex(ctx, staleAsset); !errors.Is(err, cmaf.ErrInvalidIndexBlob) {
		t.Fatalf("stale FileSize err = %v, want cmaf.ErrInvalidIndexBlob", err)
	}
}
