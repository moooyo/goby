package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestDirectOnDemandIndexCacheHitAndStaleFileSizeRejection(t *testing.T) {
	ctx := context.Background()
	mp4Bytes, fix := buildStandardMP4StubFixture("direct", 2, 1024, 256)

	memBackend := storage.NewMemoryBackend()
	if err := memBackend.Put("movies/direct.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}

	const assetID int64 = 101
	asset := AssetMeta{
		AssetID:       assetID,
		ItemID:        501,
		LibraryID:     1,
		RelPath:       "movies/direct.mp4",
		FileSize:      int64(len(mp4Bytes)),
		MtimeNS:       1735689600_000000000,
		Container:     "mp4",
		DurationMS:    fix.Index.DurationMS,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
	}

	spy := newTestRemuxEngine()
	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		Assets:      &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{assetID: asset}},
		RemuxEngine: spy,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// First request builds the index in memory and serves video init.mp4.
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/init.mp4", nil), assetID, "video"); err != nil {
		t.Fatalf("ServeRemuxInit(video): %v", err)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("served video init.mp4 missing ftyp/moov boxes")
	}

	// Subsequent requests hit the in-memory index cache with zero extra BuildIndex calls.
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/audio-1/init.mp4", nil), assetID, "audio-1"); err != nil {
		t.Fatalf("ServeRemuxInit(audio-1): %v", err)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("served audio init.mp4 missing ftyp/moov boxes")
	}
	if got := spy.buildCalls.Load(); got != 1 {
		t.Fatalf("BuildIndex calls = %d, want 1", got)
	}

	// Stale FileSize metadata must be rejected with cmaf.ErrInvalidIndex.
	staleAsset := asset
	staleAsset.AssetID = 102
	staleAsset.FileSize = int64(len(mp4Bytes)) + 123
	svcStale, err := NewService(Config{
		Signer:      newTestSigner(t),
		Assets:      &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{102: staleAsset}},
		RemuxEngine: newTestRemuxEngine(),
	})
	if err != nil {
		t.Fatalf("NewService(stale): %v", err)
	}
	defer func() { _ = svcStale.Close() }()
	if _, err := svcStale.getOrLoadIndex(ctx, staleAsset); !errors.Is(err, cmaf.ErrInvalidIndex) {
		t.Fatalf("stale FileSize err = %v, want cmaf.ErrInvalidIndex", err)
	}
}
