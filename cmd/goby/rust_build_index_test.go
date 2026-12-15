package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func buildIndexPureGo(
	t *testing.T,
	ctx context.Context,
	filePath string,
	videoIdx int,
	audioIdxs []int,
) ([]byte, *cmaf.MultiAudioIndex, *cmaf.PrebuiltInits) {
	t.Helper()
	fi, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat %s: %v", filePath, err)
	}
	backend, err := storage.NewPOSIXBackend(filepath.Dir(filePath))
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	blobBytes, err := media.BuildMediaIndexPureGo(ctx, backend, filepath.Base(filePath), fi.ModTime().UnixNano(), videoIdx, audioIdxs)
	if err != nil {
		t.Fatalf("media.BuildMediaIndexPureGo(%s): %v", filepath.Base(filePath), err)
	}
	idx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(blobBytes, fi.Size())
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(%s): %v", filepath.Base(filePath), err)
	}
	return blobBytes, idx, prebuilt
}

func TestPureGoBuildMediaIndex_CorruptAndL3MissRemux(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	rootDir := t.TempDir()
	corruptPath := filepath.Join(rootDir, "corrupt.mkv")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-container-payload"), 0o600); err != nil {
		t.Fatalf("write corrupt fixture: %v", err)
	}
	backend, err := storage.NewPOSIXBackend(rootDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = backend.Close() }()

	if _, err := media.BuildMediaIndexPureGo(ctx, backend, "corrupt.mkv", 0, 0, nil); !errors.Is(err, cmaf.ErrUnsupported) {
		t.Fatalf("corrupt container err = %v, want cmaf.ErrUnsupported", err)
	}

	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH; skipping real L3 remux check")
	}
	mp4Path := filepath.Join(rootDir, "sample.mp4")
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
		"-c:v", "libx264", "-g", "24", "-keyint_min", "24", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart",
		mp4Path,
	)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Skipf("ffmpeg x264 fixture unavailable: %v (%s)", cerr, string(out))
	}

	fi, err := os.Stat(mp4Path)
	if err != nil {
		t.Fatalf("stat sample.mp4: %v", err)
	}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("ticket.NewSigner: %v", err)
	}
	segStore, err := segcache.NewRingStore(16<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}
	defer func() { _ = segStore.Close() }()

	assetMeta := mediaplane.AssetMeta{
		AssetID:       77,
		LibraryID:     1,
		RelPath:       "sample.mp4",
		Container:     "mp4",
		FileSize:      fi.Size(),
		MtimeNS:       fi.ModTime().UnixNano(),
		DurationMS:    2000,
		MediaRevision: 1,
		Video:         &mediaplane.VideoTrackMeta{Index: 0, Codec: "h264", Width: 160, Height: 90},
		AudioTracks: []mediaplane.TrackMeta{
			{Index: 1, Codec: "aac", Channels: 1, Language: "eng"},
		},
	}
	resolver := &staticAssetResolver{
		assets:  map[int64]mediaplane.AssetMeta{77: assetMeta},
		backend: backend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:   signer,
		Assets:   resolver,
		Segments: segStore,
		Blobs:    blob.NewMemoryStore(),
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	mpSvc.SetMediaIndexBuilder(media.NewPureGoMediaIndexBuilder())

	tok, _, err := signer.Sign(ticket.Claims{
		SessionID:      1,
		UserID:         1,
		AssetID:        77,
		MediaRevision:  1,
		AllowedPrefix:  "/media/v1/assets/77/",
		AllowDirect:    true,
		AllowTranscode: true,
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("sign ticket: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/init.mp4?ticket="+tok, nil)
	rec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.Len() < 64 {
		t.Fatalf("remux video/init.mp4 via pure-Go L3 index: status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("remux video/init.mp4 missing ftyp/moov boxes")
	}

	segReq := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/seg/0.m4s?ticket="+tok, nil)
	segRec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(segRec, segReq)
	if segRec.Code != http.StatusOK || segRec.Body.Len() < 64 {
		t.Fatalf("remux video/seg/0.m4s via pure-Go L3 index: status=%d len=%d", segRec.Code, segRec.Body.Len())
	}
	if !bytes.Contains(segRec.Body.Bytes(), []byte("moof")) || !bytes.Contains(segRec.Body.Bytes(), []byte("mdat")) {
		t.Fatal("remux video/seg/0.m4s missing moof/mdat boxes")
	}
}

// testGoMediaIndexBuilder implements mediaplane.MediaIndexBuilder using the
// production pure-Go CMAF indexer for cmd/goby unit tests.
type testGoMediaIndexBuilder struct{}

var _ mediaplane.MediaIndexBuilder = testGoMediaIndexBuilder{}

func (testGoMediaIndexBuilder) BuildMediaIndex(
	ctx context.Context,
	backend storage.Backend,
	relPath string,
	sourceMtimeNS int64,
	videoIdx int,
	audioIdxs []int,
) ([]byte, error) {
	ra, size, err := backend.OpenReaderAt(ctx, relPath)
	if err != nil {
		return nil, err
	}
	blob, regErr := cmaftest.BuildRegisteredIndexBlob(ra, size, videoIdx, audioIdxs, sourceMtimeNS, cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	_ = ra.Close()
	if regErr == nil {
		return blob, nil
	}
	return media.BuildMediaIndexPureGo(ctx, backend, relPath, sourceMtimeNS, videoIdx, audioIdxs)
}
