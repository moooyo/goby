package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/storage"
)

type countingDirectIndexBuilder struct {
	inner MediaIndexBuilder
	calls atomic.Int32
}

func (c *countingDirectIndexBuilder) BuildDirectMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	videoIdx int,
	audioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, error) {
	c.calls.Add(1)
	return c.inner.BuildDirectMediaIndex(ctx, backend, relPath, videoIdx, audioIdxs)
}

func TestDirectOnDemandIndexCacheHitAndStaleFileSizeRejection(t *testing.T) {
	ctx := context.Background()
	mp4Bytes, origIdx := buildSyntheticAVMP4Fixture()

	wantVInit, err := origIdx.BuildVideoInitSegment()
	if err != nil {
		t.Fatalf("BuildVideoInitSegment: %v", err)
	}
	wantAInit, err := origIdx.BuildAudioInitSegment(0)
	if err != nil {
		t.Fatalf("BuildAudioInitSegment: %v", err)
	}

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
		DurationMS:    origIdx.DurationMS,
		MediaRevision: 1,
		Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 1280, Height: 720},
		AudioTracks:   []TrackMeta{{Index: 1, Codec: "aac", Language: "eng", Channels: 2, IsDefault: true}},
	}

	spy := &countingDirectIndexBuilder{inner: testGoMediaIndexBuilder{}}
	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{assetID: asset}},
		IndexBuilder: spy,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// First request builds the index in memory and caches prebuilt init segments.
	rec := httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/video/init.mp4", nil), assetID, "video"); err != nil {
		t.Fatalf("ServeRemuxInit(video): %v", err)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantVInit) {
		t.Fatal("served video init.mp4 does not match expected init bytes")
	}

	// Subsequent requests hit the in-memory index cache with zero extra builds.
	rec = httptest.NewRecorder()
	if err := svc.ServeRemuxInit(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/101/remux/audio-1/init.mp4", nil), assetID, "audio-1"); err != nil {
		t.Fatalf("ServeRemuxInit(audio-1): %v", err)
	}
	if !bytes.Equal(rec.Body.Bytes(), wantAInit) {
		t.Fatal("served audio init.mp4 does not match expected init bytes")
	}
	if got := spy.calls.Load(); got != 1 {
		t.Fatalf("BuildDirectMediaIndex calls = %d, want 1", got)
	}

	// Stale FileSize metadata must be rejected with cmaf.ErrInvalidIndex.
	staleAsset := asset
	staleAsset.AssetID = 102
	staleAsset.FileSize = int64(len(mp4Bytes)) + 123
	svcStale, err := NewService(Config{
		Signer:       newTestSigner(t),
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{102: staleAsset}},
		IndexBuilder: testGoMediaIndexBuilder{},
	})
	if err != nil {
		t.Fatalf("NewService(stale): %v", err)
	}
	if _, err := svcStale.getOrLoadIndex(ctx, staleAsset); !errors.Is(err, cmaf.ErrInvalidIndex) {
		t.Fatalf("stale FileSize err = %v, want cmaf.ErrInvalidIndex", err)
	}
}
