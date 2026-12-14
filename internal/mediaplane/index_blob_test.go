package mediaplane

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
