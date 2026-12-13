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
	"github.com/moooyo/goby/internal/kernel/mpegts"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestRemuxTSRoutesColdIndexBlobAndSegCache(t *testing.T) {
	ctx := context.Background()
	mp4Bytes := buildSyntheticAVMP4()

	// Precompute goby.idx.v2 index blob for cold-start zero-seek verification.
	origIdx, err := cmaftest.BuildIndex(bytes.NewReader(mp4Bytes), int64(len(mp4Bytes)), 0, []int{1})
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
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
	if err := memBackend.Put("movies/ts-demo.mp4", mp4Bytes, 1735689600_000000000, "video/mp4"); err != nil {
		t.Fatalf("memBackend.Put: %v", err)
	}
	countingBackend := &countingReaderAtBackend{Backend: memBackend, opens: &atomic.Int64{}}

	const assetID int64 = 701
	resolver := &mapAssetResolver{
		backend: countingBackend,
		assets: map[int64]AssetMeta{
			assetID: {
				AssetID:       assetID,
				ItemID:        901,
				LibraryID:     1,
				RelPath:       "movies/ts-demo.mp4",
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

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Assets: resolver,
		Blobs:  blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, _, err := svc.MintAssetTicket(ticket.Claims{
		UserID:        10,
		SessionID:     20,
		AssetID:       assetID,
		MediaRevision: 1,
		PolicyVersion: 1,
	}, 10*time.Minute)
	if err != nil {
		t.Fatalf("MintAssetTicket: %v", err)
	}

	// 1. Master playlist via HTTP route (0 storage reads because of goby.idx.v1 L2 hit).
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/remux-ts/master.m3u8?ticket="+tok, nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("master.m3u8 status=%d body=%q", rec.Code, rec.Body.String())
	}
	masterBody := rec.Body.String()
	if !strings.Contains(masterBody, "#EXT-X-VERSION:3\n") {
		t.Fatalf("master missing HLS v3 tag:\n%s", masterBody)
	}
	if !strings.Contains(masterBody, "audio-1/main.m3u8?ticket="+tok) {
		t.Fatalf("master missing audio-1/main.m3u8 variant:\n%s", masterBody)
	}

	// 2. Track VOD media playlist (still 0 storage reads).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/remux-ts/audio-1/main.m3u8?ticket="+tok, nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("main.m3u8 status=%d body=%q", rec.Code, rec.Body.String())
	}
	plBody := rec.Body.String()
	if !strings.Contains(plBody, "#EXT-X-VERSION:3\n") || !strings.Contains(plBody, "seg/0.ts?ticket="+tok) {
		t.Fatalf("unexpected TS media playlist:\n%s", plBody)
	}
	if strings.Contains(plBody, "#EXT-X-MAP") {
		t.Fatalf("TS media playlist must not include EXT-X-MAP:\n%s", plBody)
	}
	if opens := countingBackend.opens.Load(); opens != 0 {
		t.Fatalf("expected 0 storage opens for master + playlist on L2 index hit, got %d", opens)
	}

	// 3. First fetch of seg/0.ts computes MPEG-TS segment (1 storage open).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/remux-ts/audio-1/seg/0.ts?ticket="+tok, nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("seg/0.ts status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "video/mp2t" {
		t.Fatalf("Content-Type = %q, want video/mp2t", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != cacheControlImmutable {
		t.Fatalf("Cache-Control = %q, want %q", cc, cacheControlImmutable)
	}
	tsBody := rec.Body.Bytes()
	if len(tsBody) == 0 || len(tsBody)%mpegts.PacketSize != 0 {
		t.Fatalf("invalid TS segment size: %d", len(tsBody))
	}
	var sawVideo, sawAudio bool
	for off := 0; off < len(tsBody); off += mpegts.PacketSize {
		if tsBody[off] != mpegts.SyncByte {
			t.Fatalf("packet %d missing 0x47 sync byte", off/mpegts.PacketSize)
		}
		pid := uint16(tsBody[off+1]&0x1F)<<8 | uint16(tsBody[off+2])
		if pid == mpegts.PIDVideo {
			sawVideo = true
		}
		if pid == mpegts.PIDAudio {
			sawAudio = true
		}
	}
	if !sawVideo || !sawAudio {
		t.Fatalf("expected both video and audio PIDs in muxed TS segment: sawVideo=%v sawAudio=%v", sawVideo, sawAudio)
	}
	if opens := countingBackend.opens.Load(); opens != 1 {
		t.Fatalf("expected 1 storage open for first seg/0.ts fetch, got %d", opens)
	}

	// 4. Second fetch of seg/0.ts hits segcache (0 additional storage opens).
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/remux-ts/audio-1/seg/0.ts?ticket="+tok, nil)
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !bytes.Equal(rec2.Body.Bytes(), tsBody) {
		t.Fatalf("cached seg/0.ts mismatch: status=%d", rec2.Code)
	}
	if opens := countingBackend.opens.Load(); opens != 1 {
		t.Fatalf("expected segcache hit with 0 extra storage opens, got %d total", opens)
	}

	// 5. Video-only "none" track works cleanly without audio PID.
	recNone := httptest.NewRecorder()
	reqNone := httptest.NewRequest(http.MethodGet, "/media/v1/assets/701/remux-ts/none/seg/0.ts?ticket="+tok, nil)
	handler.ServeHTTP(recNone, reqNone)
	if recNone.Code != http.StatusOK || len(recNone.Body.Bytes()) == 0 || len(recNone.Body.Bytes())%mpegts.PacketSize != 0 {
		t.Fatalf("none/seg/0.ts failed: status=%d len=%d", recNone.Code, recNone.Body.Len())
	}
	noneBody := recNone.Body.Bytes()
	for off := 0; off < len(noneBody); off += mpegts.PacketSize {
		pid := uint16(noneBody[off+1]&0x1F)<<8 | uint16(noneBody[off+2])
		if pid == mpegts.PIDAudio {
			t.Fatal("video-only none track must not emit audio PID packets")
		}
	}

	// 6. Error handling: wrong extension, out-of-range segment, unknown track, missing ticket.
	for _, tc := range []struct {
		url  string
		want int
	}{
		{"/media/v1/assets/701/remux-ts/audio-1/seg/0.m4s?ticket=" + tok, http.StatusNotFound},
		{"/media/v1/assets/701/remux-ts/audio-1/seg/99.ts?ticket=" + tok, http.StatusNotFound},
		{"/media/v1/assets/701/remux-ts/audio-99/main.m3u8?ticket=" + tok, http.StatusNotFound},
		{"/media/v1/assets/701/remux-ts/master.m3u8", http.StatusUnauthorized},
	} {
		rErr := httptest.NewRecorder()
		handler.ServeHTTP(rErr, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rErr.Code != tc.want {
			t.Errorf("GET %s -> status %d, want %d", tc.url, rErr.Code, tc.want)
		}
	}
}
