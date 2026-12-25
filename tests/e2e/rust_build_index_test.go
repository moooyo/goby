//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

func TestRustRemuxEngine_CorruptAndL3MissRemux(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	remuxEng := testutil.StartRustRemuxEngine(t, ctx)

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

	corruptFile, err := os.Open(corruptPath)
	if err != nil {
		t.Fatalf("open corrupt.mkv: %v", err)
	}
	_, corruptErr := remuxEng.BuildIndex(ctx, media.RustRemuxInput{File: corruptFile}, 4000, 0, nil)
	_ = corruptFile.Close()
	if corruptErr == nil {
		t.Fatal("expected error building index for corrupt.mkv")
	}

	mp4Path := filepath.Join(rootDir, "sample.mp4")
	vCodec := "libx264"
	if mqEnv := probeMQEnv(t); mqEnv.ffmpegBin != "" {
		if enc, _, ok := mqEnv.selectSDRFixtureVideoEncoder(); ok {
			vCodec = enc
		}
	}
	testutil.GenerateMediaFixture(t, ctx, mp4Path, testutil.VideoFixtureSpec{
		DurationSec: 2,
		Width:       160,
		Height:      90,
		FPS:         24,
		GOP:         24,
		VideoCodec:  vCodec,
		FastStart:   true,
	})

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
			{Index: 1, Codec: "aac", Channels: 2, Language: "eng"},
		},
	}
	resolver := &testutil.StaticAssetResolver{
		Assets:  map[int64]mediaplane.AssetMeta{77: assetMeta},
		Backend: backend,
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		Assets:       resolver,
		Segments:     segStore,
		DerivedBlobs: blob.NewMemoryStore(),
		RemuxEngine:  remuxEng,
	})
	if err != nil {
		t.Fatalf("mediaplane.NewService: %v", err)
	}
	defer func() { _ = mpSvc.Close() }()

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
		t.Fatalf("remux video/init.mp4 via RustRemuxEngine: status=%d len=%d body=%q", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("ftyp")) || !bytes.Contains(rec.Body.Bytes(), []byte("moov")) {
		t.Fatal("remux video/init.mp4 missing ftyp/moov boxes")
	}

	segReq := httptest.NewRequest(http.MethodGet, "/media/v1/assets/77/remux/video/seg/0.m4s?ticket="+tok, nil)
	segRec := httptest.NewRecorder()
	mpSvc.Handler().ServeHTTP(segRec, segReq)
	if segRec.Code != http.StatusOK || segRec.Body.Len() < 64 {
		t.Fatalf("remux video/seg/0.m4s via RustRemuxEngine: status=%d len=%d body=%q", segRec.Code, segRec.Body.Len(), segRec.Body.String())
	}
	if !bytes.Contains(segRec.Body.Bytes(), []byte("moof")) || !bytes.Contains(segRec.Body.Bytes(), []byte("mdat")) {
		t.Fatal("remux video/seg/0.m4s missing moof/mdat boxes")
	}
}
