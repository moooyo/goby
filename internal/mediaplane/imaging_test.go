package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

func makeTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(c.R) + x) % 256),
				G: uint8((int(c.G) + y) % 256),
				B: c.B,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

type fakeRevocationChecker struct {
	mu              sync.RWMutex
	revokedSessions map[int64]bool
}

func (f *fakeRevocationChecker) IsTicketRevoked(c ticket.Claims, _ time.Time) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.revokedSessions[c.SessionID]
}

func (f *fakeRevocationChecker) RevokeSession(sessionID int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revokedSessions == nil {
		f.revokedSessions = make(map[int64]bool)
	}
	f.revokedSessions[sessionID] = true
}

func TestImageQuantizationSingleflightAndTwoTierCache(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	segStore, err := segcache.NewRingStore(32<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore: %v", err)
	}

	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	posterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer:   newTestSigner(t),
		CustomBlobs: blobStore,
		Segments: segStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	tok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    10,
		SessionID: 20,
		BlobKey:   posterKey,
		Scope:     ticket.ImageBlobScope(480, 0, 85, ""),
	}, 2*time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}

	// 50 concurrent requests with w=450 and w=470 must both snap to w=480,
	// coalesce via singleflight so decode/resize runs exactly ONCE, and populate L1 + L2.
	const concurrency = 50
	start := make(chan struct{})
	var wg sync.WaitGroup
	var failures atomic.Int32
	results := make([][]byte, concurrency)
	etags := make([]string, concurrency)

	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			wParam := "450"
			if idx%2 == 1 {
				wParam = "470"
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w="+wParam+"&q=80&ticket="+tok, nil)
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				failures.Add(1)
				return
			}
			if rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Cache-Control") != cacheControlImmutable {
				failures.Add(1)
				return
			}
			results[idx] = rec.Body.Bytes()
			etags[idx] = rec.Header().Get("ETag")
		}(i)
	}
	close(start)
	wg.Wait()

	if failures.Load() != 0 {
		t.Fatalf("%d concurrent image requests failed", failures.Load())
	}
	if got := svc.imaging.decodeCount.Load(); got != 1 {
		t.Fatalf("decodeCount = %d, want exactly 1 (singleflight + quantization)", got)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(results[0]))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	// 1200x900 downscaled to quantized bucket w=480 -> 480x360.
	if decoded.Bounds().Dx() != 480 || decoded.Bounds().Dy() != 360 {
		t.Fatalf("resized bounds = %dx%d, want 480x360", decoded.Bounds().Dx(), decoded.Bounds().Dy())
	}
	for i := 1; i < concurrency; i++ {
		if !bytes.Equal(results[i], results[0]) || etags[i] != etags[0] {
			t.Fatalf("concurrent response %d differed from response 0", i)
		}
	}

	// Verify dedicated artwork L2 cache was populated with zero redundant RAM double-caching,
	// while ephemeral imageL2 (fonts/subtitles/PGS) and video segStore remained untouched.
	if st := svc.artworkL2.Stats(); st.Entries < 1 {
		t.Fatalf("expected dedicated artworkL2 cache to be populated, stats=%+v", st)
	}
	if st := svc.imageL2.Stats(); st.Entries != 0 {
		t.Fatalf("expected ephemeral imageL2 cache to remain isolated from artwork, stats=%+v", st)
	}
	if st := segStore.Stats(); st.Entries != 0 {
		t.Fatalf("expected video segStore to remain untouched by image resizing, stats=%+v", st)
	}

	// Reset imaging service to prove imageL2 serves subsequent request with zero re-decode!
	svc.imaging = newImageService(defaultImageCacheEntries)
	recL2 := httptest.NewRecorder()
	handler.ServeHTTP(recL2, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=460&q=82&ticket="+tok, nil))
	if recL2.Code != http.StatusOK || !bytes.Equal(recL2.Body.Bytes(), results[0]) {
		t.Fatalf("L2 cache hit mismatch: status=%d len=%d", recL2.Code, recL2.Body.Len())
	}
	if got := svc.imaging.decodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 decodes on L2 hit, got %d", got)
	}

	// Verify If-None-Match -> 304 Not Modified.
	condReq := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&q=85&ticket="+tok, nil)
	condReq.Header.Set("If-None-Match", etags[0])
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, condReq)
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("expected 304 Not Modified, got status=%d bodyLen=%d", rec304.Code, rec304.Body.Len())
	}
}

func TestScopedBlobTicketCrossObjectForbiddenAndRevocation(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	revocations := &fakeRevocationChecker{}
	now := time.Date(2026, 6, 1, 10, 15, 0, 0, time.UTC)

	poster1 := makeTestPNG(t, 600, 400, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	poster2 := makeTestPNG(t, 600, 400, color.RGBA{R: 0, G: 0, B: 255, A: 255})
	key1, _, err := blobStore.Put(context.Background(), bytes.NewReader(poster1))
	if err != nil {
		t.Fatalf("Put(poster1): %v", err)
	}
	key2, _, err := blobStore.Put(context.Background(), bytes.NewReader(poster2))
	if err != nil {
		t.Fatalf("Put(poster2): %v", err)
	}

	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		Revocations: revocations,
		CustomBlobs: blobStore,
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()

	claims := ticket.BlobClaims{UserID: 7, SessionID: 700, PolicyVersion: 1}
	imgURL1, err := svc.SignedImageURL(key1, 450, 0, 80, claims, 2*time.Hour)
	if err != nil {
		t.Fatalf("SignedImageURL: %v", err)
	}
	if !strings.HasPrefix(imgURL1, "/media/v1/images/"+key1+"?w=480&q=85&ticket=b1.") {
		t.Fatalf("unexpected SignedImageURL: %q", imgURL1)
	}

	// Same user 20 minutes later within the same 1-hour bucket gets the EXACT same signed URL!
	now = now.Add(20 * time.Minute)
	imgURL1Repeat, err := svc.SignedImageURL(key1, 450, 0, 80, claims, 2*time.Hour)
	if err != nil {
		t.Fatalf("SignedImageURL(repeat): %v", err)
	}
	if imgURL1Repeat != imgURL1 {
		t.Fatalf("expected identical bucketed signed URL:\n got:  %s\n want: %s", imgURL1Repeat, imgURL1)
	}

	// Allowed blob1 succeeds on its signed /images/ URL, while replaying the
	// thumbnail ticket on /blobs/ or with tampered dimensions MUST fail (401).
	tok1 := ticket.ExtractQueryParam(strings.SplitN(imgURL1, "?", 2)[1], ticket.QueryParam)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, imgURL1, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET allowed image status = %d, want 200", rec.Code)
	}
	recReplayBlob := httptest.NewRecorder()
	handler.ServeHTTP(recReplayBlob, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key1+"?ticket="+tok1, nil))
	if recReplayBlob.Code != http.StatusUnauthorized {
		t.Fatalf("replaying image ticket on /media/v1/blobs/ status = %d, want 401", recReplayBlob.Code)
	}
	recTamperDim := httptest.NewRecorder()
	handler.ServeHTTP(recTamperDim, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key1+"?w=1920&q=95&ticket="+tok1, nil))
	if recTamperDim.Code != http.StatusUnauthorized {
		t.Fatalf("tampered image dimensions status = %d, want 401", recTamperDim.Code)
	}

	// Dedicated raw blob URL succeeds on /blobs/ and fails if replayed on /images/.
	blobURL1, err := svc.SignedBlobURL(key1, claims, 2*time.Hour)
	if err != nil {
		t.Fatalf("SignedBlobURL: %v", err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, blobURL1, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET allowed blob status = %d, want 200", rec.Code)
	}

	// Swapping key1 -> key2 MUST return 403 Forbidden on BOTH /blobs/ and /images/!
	recSwapBlob := httptest.NewRecorder()
	handler.ServeHTTP(recSwapBlob, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key2+"?ticket="+tok1, nil))
	if recSwapBlob.Code != http.StatusForbidden {
		t.Fatalf("cross-blob /media/v1/blobs/ status = %d, want 403", recSwapBlob.Code)
	}
	recSwapImg := httptest.NewRecorder()
	handler.ServeHTTP(recSwapImg, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key2+"?w=480&q=85&ticket="+tok1, nil))
	if recSwapImg.Code != http.StatusForbidden {
		t.Fatalf("cross-blob /media/v1/images/ status = %d, want 403", recSwapImg.Code)
	}

	// Revoking user session invalidates the scoped b1 ticket immediately -> 401 Unauthorized.
	revocations.RevokeSession(700)
	recRevBlob := httptest.NewRecorder()
	handler.ServeHTTP(recRevBlob, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key1+"?ticket="+tok1, nil))
	if recRevBlob.Code != http.StatusUnauthorized {
		t.Fatalf("revoked /media/v1/blobs/ status = %d, want 401", recRevBlob.Code)
	}
	recRevImg := httptest.NewRecorder()
	handler.ServeHTTP(recRevImg, httptest.NewRequest(http.MethodGet, imgURL1, nil))
	if recRevImg.Code != http.StatusUnauthorized {
		t.Fatalf("revoked /media/v1/images/ status = %d, want 401", recRevImg.Code)
	}
}

func TestImagePassthroughAndPNGFormat(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	smallPNG := makeTestPNG(t, 400, 300, color.RGBA{R: 10, G: 200, B: 50, A: 255})
	key, _, err := blobStore.Put(context.Background(), bytes.NewReader(smallPNG))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		CustomBlobs: blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()
	tokPassthrough, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID: 1, SessionID: 1, BlobKey: key, Scope: ticket.ImageBlobScope(0, 0, 0, ""),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(passthrough): %v", err)
	}
	tok1080, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID: 1, SessionID: 1, BlobKey: key, Scope: ticket.ImageBlobScope(1080, 0, 85, ""),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(1080): %v", err)
	}
	tok240PNG, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID: 1, SessionID: 1, BlobKey: key, Scope: ticket.ImageBlobScope(240, 0, 85, "png"),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket(240png): %v", err)
	}

	// 1. No resize params -> original PNG bytes served via ServeBlob.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?ticket="+tokPassthrough, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("no-params passthrough failed: status=%d", rec.Code)
	}

	// 2. Request larger than source (w=1080 on 400x300) -> never upscales, serves original PNG.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=1080&ticket="+tok1080, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("non-upscale passthrough failed: status=%d", rec.Code)
	}

	// 3. Downscale with fmt=png -> outputs valid 240x180 PNG.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=240&fmt=png&ticket="+tok240PNG, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("png resize failed: status=%d ct=%q", rec.Code, rec.Header().Get("Content-Type"))
	}
	img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("png.Decode: %v", err)
	}
	if img.Bounds().Dx() != 240 || img.Bounds().Dy() != 180 {
		t.Fatalf("png bounds = %dx%d, want 240x180", img.Bounds().Dx(), img.Bounds().Dy())
	}
}

func TestServeImageRejectsPNGPixelBomb(t *testing.T) {
	blobs := blob.NewMemoryStore()
	// Minimal valid PNG signature + IHDR chunk claiming 10000x10000 (100 MP > 64 MP cap).
	// image.DecodeConfig reads IHDR only without allocating the 400 MB RGBA buffer.
	ihdr := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, // IHDR length = 13
		'I', 'H', 'D', 'R',
		0x00, 0x00, 0x27, 0x10, // width = 10000
		0x00, 0x00, 0x27, 0x10, // height = 10000
		0x08,             // bit depth = 8
		0x02,             // color type = RGB
		0x00, 0x00, 0x00, // compression, filter, interlace
		0x00, 0x00, 0x00, 0x00, // CRC32 filled below
	}
	binary.BigEndian.PutUint32(ihdr[len(ihdr)-4:], crc32.ChecksumIEEE(ihdr[12:len(ihdr)-4]))
	bombKey, _, err := blobs.Put(context.Background(), bytes.NewReader(ihdr))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		CustomBlobs: blobs,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+bombKey+"?w=480", nil)
	err = svc.ServeImage(context.Background(), rec, req, ImageRequest{BlobKey: bombKey, MaxWidth: 480})
	if !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("ServeImage(PNG pixel bomb) = %v, want ErrInvalidRequest", err)
	}
	if got := svc.imaging.decodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 image.Decode calls for PNG pixel bomb, got %d", got)
	}

	// Via HTTP handler, must return 400 Bad Request.
	signedURL, err := svc.SignedImageURL(bombKey, 480, 0, 85, ticket.BlobClaims{UserID: 1, SessionID: 1}, time.Hour)
	if err != nil {
		t.Fatalf("SignedImageURL: %v", err)
	}
	httpRec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(httpRec, httptest.NewRequest(http.MethodGet, signedURL, nil))
	if httpRec.Code != http.StatusBadRequest {
		t.Fatalf("HTTP GET PNG pixel bomb status = %d, want 400", httpRec.Code)
	}
}

func TestImagingL2IsolationNeverEvictsVideoSegments(t *testing.T) {
	ctx := context.Background()
	blobStore := blob.NewMemoryStore()

	// Tightly bounded video segment cache holding 4 x 2 KiB video segments (8 KiB total).
	videoSegCache, err := segcache.NewRingStore(8<<10, "")
	if err != nil {
		t.Fatalf("NewRingStore video: %v", err)
	}
	var videoKeys []segcache.SegmentKey
	for i := 0; i < 4; i++ {
		k := segcache.SegmentKey{AssetID: 100, MediaRevision: 1, ProfileHash: "1080p-h264", Track: "video", Index: i}
		videoKeys = append(videoKeys, k)
		if err := videoSegCache.Put(ctx, k, bytes.Repeat([]byte{byte(0xA0 + i)}, 2048)); err != nil {
			t.Fatalf("videoSegCache.Put %d: %v", i, err)
		}
	}

	svc, err := NewService(Config{
		Signer:               newTestSigner(t),
		CustomBlobs:          blobStore,
		Segments:             videoSegCache,
		ImageL2MaxBytes:      16 << 10,
		ArtworkCacheMaxBytes: 16 << 10, // intentionally small artwork L2 to force heavy artwork evictions
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Seed ephemeral imageL2 (PGS/fonts/subtitles) to prove heavy artwork churn never evicts it.
	ephemeralKey := segcache.SegmentKey{AssetID: 100, MediaRevision: 1, ProfileHash: "pgs-1", Track: "pgs", Index: 0}
	if err := svc.imageL2.Put(ctx, ephemeralKey, bytes.Repeat([]byte{0x77}, 4096)); err != nil {
		t.Fatalf("imageL2.Put: %v", err)
	}

	// Resize 12 distinct posters across multiple bucket widths, far exceeding both
	// videoSegCache (8 KiB) and ArtworkCacheMaxBytes (16 KiB).
	for i := 0; i < 12; i++ {
		poster := makeTestPNG(t, 800, 600, color.RGBA{R: uint8(10 + i*15), G: uint8(50 + i*10), B: uint8(100 + i*8), A: 255})
		key, _, err := blobStore.Put(ctx, bytes.NewReader(poster))
		if err != nil {
			t.Fatalf("blobStore.Put poster %d: %v", i, err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=480", nil)
		if err := svc.ServeImage(ctx, rec, req, ImageRequest{BlobKey: key, MaxWidth: 480}); err != nil {
			t.Fatalf("ServeImage %d: %v", i, err)
		}
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("ServeImage %d status=%d len=%d", i, rec.Code, rec.Body.Len())
		}
	}

	// Ephemeral PGS/fonts/subtitles cache must remain completely untouched by artwork churn.
	if st := svc.imageL2.Stats(); st.Entries != 1 || st.UsedBytes != 4096 {
		t.Fatalf("ephemeral imageL2 was perturbed by poster resizing: %+v", st)
	}
	if got, err := svc.imageL2.Get(ctx, ephemeralKey); err != nil || len(got) != 4096 || got[0] != 0x77 {
		t.Fatalf("ephemeral imageL2 entry evicted or corrupted: len=%d err=%v", len(got), err)
	}

	// Every single video segment must still be resident in videoSegCache with 0 evictions.
	if st := videoSegCache.Stats(); st.Entries != 4 || st.UsedBytes != 8192 {
		t.Fatalf("videoSegCache was perturbed by poster resizing: %+v", st)
	}
	for i, k := range videoKeys {
		got, err := videoSegCache.Get(ctx, k)
		if err != nil || len(got) != 2048 || got[0] != byte(0xA0+i) {
			t.Fatalf("video segment %d evicted or corrupted: len=%d err=%v", i, len(got), err)
		}
	}
}

func TestDownscaleAreaRowMajorFloat32Accuracy(t *testing.T) {
	// 1. Solid color preservation on non-power-of-two odd aspect ratio.
	solid := image.NewRGBA(image.Rect(0, 0, 503, 317))
	wantColor := color.RGBA{R: 123, G: 77, B: 211, A: 255}
	for y := 0; y < 317; y++ {
		for x := 0; x < 503; x++ {
			solid.SetRGBA(x, y, wantColor)
		}
	}
	outSolid := downscaleArea(solid, 137, 89)
	if outSolid.Bounds().Dx() != 137 || outSolid.Bounds().Dy() != 89 {
		t.Fatalf("solid bounds = %v, want 137x89", outSolid.Bounds())
	}
	for y := 0; y < 89; y++ {
		for x := 0; x < 137; x++ {
			got := outSolid.RGBAAt(x, y)
			if got != wantColor {
				t.Fatalf("solid pixel (%d,%d) = %+v, want %+v", x, y, got, wantColor)
			}
		}
	}

	// 2. Exact 2x2 area averaging on a 4-quadrant block image (tests box integration).
	blocks := image.NewRGBA(image.Rect(0, 0, 4, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 4; x++ {
			if (x+y)%2 == 0 {
				blocks.SetRGBA(x, y, color.RGBA{R: 200, G: 100, B: 40, A: 255})
			} else {
				blocks.SetRGBA(x, y, color.RGBA{R: 40, G: 200, B: 120, A: 255})
			}
		}
	}
	outBlocks := downscaleArea(blocks, 2, 2)
	if outBlocks.Bounds().Dx() != 2 || outBlocks.Bounds().Dy() != 2 {
		t.Fatalf("blocks bounds = %v, want 2x2", outBlocks.Bounds())
	}
	wantAvg := color.RGBA{R: 120, G: 150, B: 80, A: 255}
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			got := outBlocks.RGBAAt(x, y)
			if got != wantAvg {
				t.Fatalf("block avg (%d,%d) = %+v, want %+v", x, y, got, wantAvg)
			}
		}
	}

	// 3. Non-zero-origin sub-image gradient downscale accuracy.
	big := image.NewRGBA(image.Rect(0, 0, 300, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 300; x++ {
			big.SetRGBA(x, y, color.RGBA{
				R: uint8(x * 255 / 299),
				G: uint8(y * 255 / 199),
				B: 128,
				A: 255,
			})
		}
	}
	sub := big.SubImage(image.Rect(20, 10, 260, 170))
	outSub := downscaleArea(sub, 60, 40)
	if outSub.Bounds().Dx() != 60 || outSub.Bounds().Dy() != 40 {
		t.Fatalf("sub bounds = %v, want 60x40", outSub.Bounds())
	}
	// Verify monotonic horizontal R ramp and vertical G ramp with constant B=128.
	prevR := outSub.RGBAAt(0, 20).R
	for x := 1; x < 60; x++ {
		c := outSub.RGBAAt(x, 20)
		if c.R < prevR || c.B != 128 || c.A != 255 {
			t.Fatalf("sub gradient horizontal anomaly at x=%d: prevR=%d got=%+v", x, prevR, c)
		}
		prevR = c.R
	}
	prevG := outSub.RGBAAt(30, 0).G
	for y := 1; y < 40; y++ {
		c := outSub.RGBAAt(30, y)
		if c.G < prevG || c.B != 128 || c.A != 255 {
			t.Fatalf("sub gradient vertical anomaly at y=%d: prevG=%d got=%+v", y, prevG, c)
		}
		prevG = c.G
	}
}

func TestExternalImageResizerCacheMissWebPAndL1L2Hits(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 30, G: 140, B: 210, A: 255})
	posterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		CustomBlobs: blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	fakeWebP := []byte("RIFF\x14\x00\x00\x00WEBPVP8 \x08\x00\x00\x00testwebp")
	var extCalls atomic.Int32
	var gotW, gotH, gotQ int
	var gotFmt string
	resizer := func(_ context.Context, src []byte, width, height, quality int, format string) ([]byte, string, error) {
		extCalls.Add(1)
		if !bytes.Equal(src, posterBytes) {
			return nil, "", errors.New("unexpected src bytes")
		}
		gotW, gotH, gotQ, gotFmt = width, height, quality, format
		return fakeWebP, "image/webp", nil
	}
	svc.SetExternalResizer(resizer)

	handler := svc.Handler()
	tok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    1,
		SessionID: 1,
		BlobKey:   posterKey,
		Scope:     ticket.ImageBlobScope(480, 0, 85, "webp"),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}

	urlPath := "/media/v1/images/" + posterKey + "?w=480&q=85&fmt=webp&ticket=" + tok

	// 1. Cold cache miss invokes ExternalImageResizer once with format="webp".
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, urlPath, nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec1.Code)
	}
	if ct := rec1.Header().Get("Content-Type"); ct != "image/webp" {
		t.Fatalf("first request Content-Type = %q, want image/webp", ct)
	}
	if !bytes.Equal(rec1.Body.Bytes(), fakeWebP) {
		t.Fatalf("first request body mismatch")
	}
	if got := extCalls.Load(); got != 1 {
		t.Fatalf("extCalls = %d, want 1", got)
	}
	if gotW != 480 || gotH != 360 || gotQ != 85 || gotFmt != "webp" {
		t.Fatalf("extResizer args = (%d,%d,%d,%q), want (480,360,85,\"webp\")", gotW, gotH, gotQ, gotFmt)
	}
	if got := svc.imaging.decodeCount.Load(); got != 0 {
		t.Fatalf("expected 0 pure-Go decodes when ExternalImageResizer succeeds, got %d", got)
	}

	// 2. Subsequent identical request hits L1 cache with 0 ExternalImageResizer calls.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, urlPath, nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(rec2.Body.Bytes(), fakeWebP) {
		t.Fatalf("L1 hit mismatch: status=%d ct=%q", rec2.Code, rec2.Header().Get("Content-Type"))
	}
	if got := extCalls.Load(); got != 1 {
		t.Fatalf("expected 0 external calls on L1 hit, total extCalls = %d", got)
	}

	// 3. Clearing L1 proves L2 cache hit also serves with 0 ExternalImageResizer calls.
	svc.imaging = newImageService(defaultImageCacheEntries)
	svc.SetExternalResizer(resizer)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, urlPath, nil))
	if rec3.Code != http.StatusOK || rec3.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(rec3.Body.Bytes(), fakeWebP) {
		t.Fatalf("L2 hit mismatch: status=%d ct=%q", rec3.Code, rec3.Header().Get("Content-Type"))
	}
	if got := extCalls.Load(); got != 1 {
		t.Fatalf("expected 0 external calls on L2 hit, total extCalls = %d", got)
	}
}

func TestExternalImageResizerErrorFallsBackToPureGo(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 200, G: 80, B: 40, A: 255})
	posterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		CustomBlobs: blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	var extCalls atomic.Int32
	svc.SetExternalResizer(func(_ context.Context, _ []byte, _, _, _ int, _ string) ([]byte, string, error) {
		extCalls.Add(1)
		return nil, "", errors.New("webp_unavailable")
	})

	handler := svc.Handler()
	tok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{
		UserID:    2,
		SessionID: 2,
		BlobKey:   posterKey,
		Scope:     ticket.ImageBlobScope(480, 0, 85, "webp"),
	}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&fmt=webp&ticket="+tok, nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("fallback status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("fallback Content-Type = %q, want image/jpeg", ct)
	}
	if got := extCalls.Load(); got != 1 {
		t.Fatalf("extCalls = %d, want 1", got)
	}
	if got := svc.imaging.decodeCount.Load(); got != 1 {
		t.Fatalf("pure-Go decodeCount = %d, want 1", got)
	}
	img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("fallback jpeg.Decode: %v", err)
	}
	if img.Bounds().Dx() != 480 || img.Bounds().Dy() != 360 {
		t.Fatalf("fallback bounds = %dx%d, want 480x360", img.Bounds().Dx(), img.Bounds().Dy())
	}
}

func TestServeImageShortCircuits304BeforeDecodingOnCacheMiss(t *testing.T) {
	blobStore := blob.NewMemoryStore()
	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 50, G: 120, B: 200, A: 255})
	posterKey, _, err := blobStore.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		CustomBlobs: blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	var extCalls atomic.Int32
	svc.SetExternalResizer(func(_ context.Context, _ []byte, _, _, _ int, _ string) ([]byte, string, error) {
		extCalls.Add(1)
		return nil, "", errors.New("should not run on 304")
	})

	qReq := QuantizeImageRequest(ImageRequest{BlobKey: posterKey, MaxWidth: 480, Quality: 85, Format: "webp"})
	etag := `"img-` + deriveImageCacheHex(imgCacheKey{
		blobKey:        qReq.BlobKey,
		maxW:           qReq.MaxWidth,
		maxH:           qReq.MaxHeight,
		quality:        qReq.Quality,
		outFormat:      "webp",
		explicitFormat: true,
	})[:24] + `"`

	// Cold cache miss with matching If-None-Match must return 304 with ZERO decodes or external calls!
	req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&q=85&fmt=webp", nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	if err := svc.ServeImage(context.Background(), rec, req, ImageRequest{
		BlobKey: posterKey, MaxWidth: 480, Quality: 85, Format: "webp",
	}); err != nil {
		t.Fatalf("ServeImage(304): %v", err)
	}
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("status=%d bodyLen=%d, want 304 / 0", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("ETag") != etag {
		t.Fatalf("ETag = %q, want %q", rec.Header().Get("ETag"), etag)
	}
	if extCalls.Load() != 0 || svc.imaging.decodeCount.Load() != 0 {
		t.Fatalf("304 triggered decode/resize: extCalls=%d decodeCount=%d, want 0/0", extCalls.Load(), svc.imaging.decodeCount.Load())
	}
}

func TestServeImageZeroCopyFileResizerUsesRewoundOSFile(t *testing.T) {
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 20, G: 180, B: 90, A: 255})
	posterKey, _, err := cas.Put(context.Background(), bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("cas.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		CustomBlobs: cas,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	fakeWebP := append([]byte("RIFF\x10\x00\x00\x00WEBP"), bytes.Repeat([]byte{0x42}, 16)...)
	var (
		fileCalls atomic.Int32
		memCalls  atomic.Int32
	)
	svc.SetExternalResizer(func(_ context.Context, _ []byte, _, _, _ int, _ string) ([]byte, string, error) {
		memCalls.Add(1)
		return nil, "", errors.New("in-memory resizer must not run when *os.File resizer succeeds")
	})
	svc.SetExternalImageFileResizer(func(_ context.Context, inFile *os.File, w, h, q int, format string) ([]byte, string, error) {
		fileCalls.Add(1)
		if inFile == nil {
			return nil, "", errors.New("nil inFile")
		}
		if pos, serr := inFile.Seek(0, io.SeekCurrent); serr != nil || pos != 0 {
			t.Errorf("inFile seek offset = %d (err=%v), want 0", pos, serr)
		}
		if w != 480 || h != 360 || q != 85 || format != "webp" {
			t.Errorf("unexpected resize args: %dx%d q=%d fmt=%q", w, h, q, format)
		}
		return fakeWebP, "image/webp", nil
	})

	req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&q=85&fmt=webp", nil)
	rec := httptest.NewRecorder()
	if err := svc.ServeImage(context.Background(), rec, req, ImageRequest{
		BlobKey: posterKey, MaxWidth: 480, Quality: 85, Format: "webp",
	}); err != nil {
		t.Fatalf("ServeImage: %v", err)
	}
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), fakeWebP) {
		t.Fatalf("status=%d bodyLen=%d, want 200 / %d", rec.Code, rec.Body.Len(), len(fakeWebP))
	}
	if fileCalls.Load() != 1 || memCalls.Load() != 0 {
		t.Fatalf("fileCalls=%d memCalls=%d, want 1/0", fileCalls.Load(), memCalls.Load())
	}
}

func TestTextSubtitlesCachedInImageL2IsolatedFromVideoSegments(t *testing.T) {
	ctx := context.Background()
	blobStore := blob.NewMemoryStore()
	srt := []byte("1\n00:00:01,000 --> 00:00:03,000\nHello isolated L2\n")
	subKey, _, err := blobStore.Put(ctx, bytes.NewReader(srt))
	if err != nil {
		t.Fatalf("blobStore.Put: %v", err)
	}

	videoSegCache, err := segcache.NewRingStore(8<<10, "")
	if err != nil {
		t.Fatalf("NewRingStore(video): %v", err)
	}
	defer videoSegCache.Close()

	imageL2, err := segcache.NewRingStore(64<<10, "")
	if err != nil {
		t.Fatalf("NewRingStore(imageL2): %v", err)
	}
	defer imageL2.Close()

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		DerivedBlobs: blobStore,
		Segments:     videoSegCache,
		ImageL2Cache: imageL2,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer svc.Close()

	req := SubtitleDeliveryRequest{
		AssetID:     901,
		StreamIndex: 2,
		Codec:       "srt",
		BlobKey:     subKey,
		Format:      "vtt",
	}
	rec1 := httptest.NewRecorder()
	if err := svc.ServeSubtitle(ctx, rec1, httptest.NewRequest(http.MethodGet, "/sub.vtt", nil), req); err != nil {
		t.Fatalf("ServeSubtitle(1): %v", err)
	}
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "Hello isolated L2") {
		t.Fatalf("unexpected subtitle response: status=%d body=%q", rec1.Code, rec1.Body.String())
	}
	if st := videoSegCache.Stats(); st.Entries != 0 {
		t.Fatalf("expected 0 subtitle entries in videoSegCache, got %+v", st)
	}
	if st := imageL2.Stats(); st.Entries != 1 {
		t.Fatalf("expected 1 subtitle entry in imageL2, got %+v", st)
	}

	// Churn videoSegCache heavily: subtitle in imageL2 must remain warm (hit).
	for i := range 8 {
		k := segcache.SegmentKey{AssetID: 901, MediaRevision: 1, ProfileHash: "4k", Track: "video", Index: i}
		if err := videoSegCache.Put(ctx, k, bytes.Repeat([]byte{byte(i + 1)}, 4<<10)); err != nil {
			t.Fatalf("videoSegCache.Put(%d): %v", i, err)
		}
	}
	rec2 := httptest.NewRecorder()
	if err := svc.ServeSubtitle(ctx, rec2, httptest.NewRequest(http.MethodGet, "/sub.vtt", nil), req); err != nil {
		t.Fatalf("ServeSubtitle(2): %v", err)
	}
	if !bytes.Equal(rec2.Body.Bytes(), rec1.Body.Bytes()) {
		t.Fatalf("warm subtitle mismatch after video churn")
	}
	if st := imageL2.Stats(); st.Hits < 1 {
		t.Fatalf("expected warm imageL2 cache hit for subtitle, got %+v", st)
	}
}

func makeSyntheticWebPVP8(w, h int) []byte {
	buf := make([]byte, 32)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(buf)-8))
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8 ")
	binary.LittleEndian.PutUint32(buf[16:20], 12)
	buf[23], buf[24], buf[25] = 0x9d, 0x01, 0x2a
	// Set upper scale bits to confirm 14-bit width/height masking.
	binary.LittleEndian.PutUint16(buf[26:28], uint16(w&0x3fff)|0x8000)
	binary.LittleEndian.PutUint16(buf[28:30], uint16(h&0x3fff)|0x4000)
	return buf
}

func makeSyntheticWebPVP8L(w, h int) []byte {
	buf := make([]byte, 25)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(buf)-8))
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8L")
	binary.LittleEndian.PutUint32(buf[16:20], 5)
	buf[20] = 0x2f
	bits := uint32((w-1)&0x3fff) | (uint32((h-1)&0x3fff) << 14) | (1 << 28)
	binary.LittleEndian.PutUint32(buf[21:25], bits)
	return buf
}

func makeSyntheticWebPVP8X(w, h int) []byte {
	buf := make([]byte, 30)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(len(buf)-8))
	copy(buf[8:12], "WEBP")
	copy(buf[12:16], "VP8X")
	binary.LittleEndian.PutUint32(buf[16:20], 10)
	wm1 := w - 1
	hm1 := h - 1
	buf[24], buf[25], buf[26] = byte(wm1), byte(wm1>>8), byte(wm1>>16)
	buf[27], buf[28], buf[29] = byte(hm1), byte(hm1>>8), byte(hm1>>16)
	return buf
}

func TestServeImagePassthrough304ZeroBlobIO(t *testing.T) {
	ctx := context.Background()
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	store := &countingStatGetBlobStore{Store: cas}

	smallPNG := makeTestPNG(t, 400, 300, color.RGBA{R: 15, G: 110, B: 220, A: 255})
	key, _, err := store.Put(ctx, bytes.NewReader(smallPNG))
	if err != nil {
		t.Fatalf("store.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer:      newTestSigner(t),
		CustomBlobs: store,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// 1. Cold passthrough request returns 200 OK with ETag = "<blobKey>" and only 1 Get / 0 Stat.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=1080", nil)
	if err := svc.ServeImage(ctx, rec, req, ImageRequest{BlobKey: key, MaxWidth: 1080}); err != nil {
		t.Fatalf("ServeImage(200): %v", err)
	}
	wantBlobETag := `"` + key + `"`
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != wantBlobETag || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("cold passthrough mismatch: code=%d etag=%q bodyLen=%d", rec.Code, rec.Header().Get("ETag"), rec.Body.Len())
	}
	if store.gets.Load() != 1 || store.stats.Load() != 0 {
		t.Fatalf("cold passthrough blob calls: gets=%d stats=%d, want 1/0", store.gets.Load(), store.stats.Load())
	}

	// 2. Evict passthrough cache completely, then revalidate with If-None-Match: "<blobKey>".
	// Must return 304 Not Modified with 0 Stat and 0 additional Get calls.
	svc.imaging = newImageService(defaultImageCacheEntries)

	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=1080", nil)
	req304.Header.Set("If-None-Match", wantBlobETag)
	if err := svc.ServeImage(ctx, rec304, req304, ImageRequest{BlobKey: key, MaxWidth: 1080}); err != nil {
		t.Fatalf("ServeImage(304 resized-route): %v", err)
	}
	if rec304.Code != http.StatusNotModified || rec304.Body.Len() != 0 {
		t.Fatalf("passthrough 304 mismatch: code=%d bodyLen=%d, want 304/0", rec304.Code, rec304.Body.Len())
	}
	if rec304.Header().Get("ETag") != wantBlobETag || rec304.Header().Get("Cache-Control") != cacheControlImmutable {
		t.Fatalf("passthrough 304 headers: etag=%q cc=%q", rec304.Header().Get("ETag"), rec304.Header().Get("Cache-Control"))
	}
	if rec304.Header().Get("X-Content-Type-Options") != "nosniff" || rec304.Header().Get("Content-Security-Policy") != blobSandboxCSP {
		t.Fatalf("missing security headers on passthrough 304: %v", rec304.Header())
	}
	if store.gets.Load() != 1 || store.stats.Load() != 0 {
		t.Fatalf("passthrough 304 touched blob store: gets=%d stats=%d, want 1/0", store.gets.Load(), store.stats.Load())
	}

	// 3. No-resize-params conditional GET with If-None-Match: "<blobKey>" also returns 304 at 0 I/O.
	recNoParam := httptest.NewRecorder()
	reqNoParam := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key, nil)
	reqNoParam.Header.Set("If-None-Match", wantBlobETag)
	if err := svc.ServeImage(ctx, recNoParam, reqNoParam, ImageRequest{BlobKey: key}); err != nil {
		t.Fatalf("ServeImage(304 no-params): %v", err)
	}
	if recNoParam.Code != http.StatusNotModified || recNoParam.Header().Get("ETag") != wantBlobETag {
		t.Fatalf("no-params 304 mismatch: code=%d etag=%q", recNoParam.Code, recNoParam.Header().Get("ETag"))
	}
	if store.gets.Load() != 1 || store.stats.Load() != 0 {
		t.Fatalf("no-params 304 touched blob store: gets=%d stats=%d, want 1/0", store.gets.Load(), store.stats.Load())
	}
}

func TestDecodeWebPConfigAndExternalResize(t *testing.T) {
	ctx := context.Background()

	// 1. Unit check decodeImageConfig across VP8, VP8L, VP8X, and invalid WebP payloads.
	cases := []struct {
		name  string
		data  []byte
		wantW int
		wantH int
	}{
		{name: "VP8", data: makeSyntheticWebPVP8(2000, 3000), wantW: 2000, wantH: 3000},
		{name: "VP8L", data: makeSyntheticWebPVP8L(1600, 900), wantW: 1600, wantH: 900},
		{name: "VP8X", data: makeSyntheticWebPVP8X(3840, 2160), wantW: 3840, wantH: 2160},
	}
	for _, tc := range cases {
		cfg, fmtName, err := decodeImageConfig(bytes.NewReader(tc.data))
		if err != nil || fmtName != "webp" || cfg.Width != tc.wantW || cfg.Height != tc.wantH {
			t.Fatalf("decodeImageConfig(%s) = (%dx%d, %q, %v), want (%dx%d, \"webp\", nil)",
				tc.name, cfg.Width, cfg.Height, fmtName, err, tc.wantW, tc.wantH)
		}
	}

	badVP8 := makeSyntheticWebPVP8(100, 100)
	badVP8[23] = 0x00
	badVP8L := makeSyntheticWebPVP8L(100, 100)
	badVP8L[20] = 0x00
	for _, bad := range [][]byte{badVP8, badVP8L, []byte("RIFF\x10\x00\x00\x00WEBPVP8Xshort")} {
		if _, _, err := decodeImageConfig(bytes.NewReader(bad)); err == nil {
			t.Fatalf("expected decodeImageConfig error for malformed WebP %x", bad)
		}
	}

	// 2. WebP pixel bomb (VP8X 10000x10000) must be rejected with ErrInvalidRequest.
	memBlobs := blob.NewMemoryStore()
	bombKey, _, err := memBlobs.Put(ctx, bytes.NewReader(makeSyntheticWebPVP8X(10000, 10000)))
	if err != nil {
		t.Fatalf("Put(webp bomb): %v", err)
	}
	svcBomb, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: memBlobs})
	if err != nil {
		t.Fatalf("NewService(bomb): %v", err)
	}
	defer func() { _ = svcBomb.Close() }()
	if err := svcBomb.ServeImage(ctx, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/img", nil), ImageRequest{BlobKey: bombKey, MaxWidth: 480}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("ServeImage(WebP pixel bomb) = %v, want ErrInvalidRequest", err)
	}

	// 3. Large WebP (VP8 / VP8L / VP8X) invokes ExternalImageFileResizer on LocalCAS *os.File.
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	svcFile, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: cas})
	if err != nil {
		t.Fatalf("NewService(file): %v", err)
	}
	defer func() { _ = svcFile.Close() }()

	resizedOut := makeSyntheticWebPVP8L(480, 270)
	var fileCalls atomic.Int32
	var lastW, lastH int
	svcFile.SetExternalImageFileResizer(func(_ context.Context, inFile *os.File, w, h, q int, format string) ([]byte, string, error) {
		fileCalls.Add(1)
		if pos, serr := inFile.Seek(0, io.SeekCurrent); serr != nil || pos != 0 {
			t.Errorf("WebP inFile seek offset = %d (err=%v), want 0", pos, serr)
		}
		lastW, lastH = w, h
		return resizedOut, "image/webp", nil
	})

	for i, tc := range cases {
		key, _, err := cas.Put(ctx, bytes.NewReader(tc.data))
		if err != nil {
			t.Fatalf("cas.Put(%s): %v", tc.name, err)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=480&fmt=webp", nil)
		if err := svcFile.ServeImage(ctx, rec, req, ImageRequest{BlobKey: key, MaxWidth: 480, Format: "webp"}); err != nil {
			t.Fatalf("ServeImage(%s): %v", tc.name, err)
		}
		wantW, wantH, _ := computeImageDownscaleDims(tc.wantW, tc.wantH, 480, 0)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(rec.Body.Bytes(), resizedOut) {
			t.Fatalf("ServeImage(%s) mismatch: code=%d ct=%q len=%d", tc.name, rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
		}
		if lastW != wantW || lastH != wantH {
			t.Fatalf("ServeImage(%s) resized dims = %dx%d, want %dx%d", tc.name, lastW, lastH, wantW, wantH)
		}
		if int(fileCalls.Load()) != i+1 {
			t.Fatalf("ServeImage(%s) fileCalls = %d, want %d", tc.name, fileCalls.Load(), i+1)
		}
	}

	// 4. Large WebP via in-memory store invokes ExternalImageResizer, and falls back to
	// single-Get passthrough cleanly when no external resizer is configured.
	countingMem := &countingStatGetBlobStore{Store: memBlobs}
	webpData := makeSyntheticWebPVP8X(1920, 1080)
	webpKey, _, err := countingMem.Put(ctx, bytes.NewReader(webpData))
	if err != nil {
		t.Fatalf("Put(webp): %v", err)
	}
	svcMem, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: countingMem})
	if err != nil {
		t.Fatalf("NewService(mem): %v", err)
	}
	defer func() { _ = svcMem.Close() }()

	// Without external resizer: passthrough original WebP in 1 Get with 0 pure-Go decodes.
	recPT := httptest.NewRecorder()
	if err := svcMem.ServeImage(ctx, recPT, httptest.NewRequest(http.MethodGet, "/img", nil), ImageRequest{BlobKey: webpKey, MaxWidth: 480}); err != nil {
		t.Fatalf("ServeImage(webp no-resizer): %v", err)
	}
	if recPT.Code != http.StatusOK || !bytes.Equal(recPT.Body.Bytes(), webpData) || countingMem.gets.Load() != 1 || svcMem.imaging.decodeCount.Load() != 0 {
		t.Fatalf("webp no-resizer passthrough: code=%d gets=%d decodes=%d", recPT.Code, countingMem.gets.Load(), svcMem.imaging.decodeCount.Load())
	}

	// With external resizer: resizes WebP cleanly on a fresh width bucket.
	var extCalls atomic.Int32
	svcMem.SetExternalResizer(func(_ context.Context, src []byte, w, h, q int, format string) ([]byte, string, error) {
		extCalls.Add(1)
		if !bytes.Equal(src, webpData) || w != 720 || h != 405 {
			return nil, "", errors.New("unexpected extResizer input")
		}
		return resizedOut, "image/webp", nil
	})
	recExt := httptest.NewRecorder()
	if err := svcMem.ServeImage(ctx, recExt, httptest.NewRequest(http.MethodGet, "/img", nil), ImageRequest{BlobKey: webpKey, MaxWidth: 720, Format: "webp"}); err != nil {
		t.Fatalf("ServeImage(webp extResizer): %v", err)
	}
	if recExt.Code != http.StatusOK || extCalls.Load() != 1 || !bytes.Equal(recExt.Body.Bytes(), resizedOut) {
		t.Fatalf("webp extResizer failed: code=%d extCalls=%d", recExt.Code, extCalls.Load())
	}
}

func TestServeImageColdPassthroughSingleGetAndRaceClean(t *testing.T) {
	ctx := context.Background()
	smallPNG := makeTestPNG(t, 400, 300, color.RGBA{R: 90, G: 180, B: 60, A: 255})

	t.Run("OSFile_LocalCAS", func(t *testing.T) {
		cas, err := blob.NewLocalCAS(t.TempDir())
		if err != nil {
			t.Fatalf("NewLocalCAS: %v", err)
		}
		store := &countingStatGetBlobStore{Store: cas}
		key, _, err := store.Put(ctx, bytes.NewReader(smallPNG))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		svc, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: store})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()

		// Single cold passthrough must call imageBlobs.Get exactly ONCE.
		rec := httptest.NewRecorder()
		if err := svc.ServeImage(ctx, rec, httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: key, MaxWidth: 1080}); err != nil {
			t.Fatalf("ServeImage: %v", err)
		}
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
			t.Fatalf("body/code mismatch: code=%d len=%d", rec.Code, rec.Body.Len())
		}
		if rec.Header().Get("ETag") != `"`+key+`"` || rec.Header().Get("Last-Modified") == "" || rec.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("unexpected headers: etag=%q lm=%q ct=%q", rec.Header().Get("ETag"), rec.Header().Get("Last-Modified"), rec.Header().Get("Content-Type"))
		}
		if store.gets.Load() != 1 || store.stats.Load() != 0 {
			t.Fatalf("cold *os.File passthrough blob calls: gets=%d stats=%d, want 1/0", store.gets.Load(), store.stats.Load())
		}

		// Concurrent cold passthrough burst on a distinct bucket must be 100% -race clean.
		const workers = 24
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errs atomic.Int32
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r := httptest.NewRecorder()
				err := svc.ServeImage(ctx, r, httptest.NewRequest(http.MethodGet, "/img?w=720", nil), ImageRequest{BlobKey: key, MaxWidth: 720})
				if err != nil || r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), smallPNG) {
					errs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("%d concurrent *os.File passthrough requests failed", errs.Load())
		}
	})

	t.Run("InMemory_ReadCloser", func(t *testing.T) {
		store := &countingStatGetBlobStore{Store: blob.NewMemoryStore()}
		key, _, err := store.Put(ctx, bytes.NewReader(smallPNG))
		if err != nil {
			t.Fatalf("Put: %v", err)
		}
		svc, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: store})
		if err != nil {
			t.Fatalf("NewService: %v", err)
		}
		defer func() { _ = svc.Close() }()

		// Single cold passthrough calls Get exactly once.
		rec := httptest.NewRecorder()
		if err := svc.ServeImage(ctx, rec, httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: key, MaxWidth: 1080}); err != nil {
			t.Fatalf("ServeImage: %v", err)
		}
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
			t.Fatalf("body/code mismatch: code=%d len=%d", rec.Code, rec.Body.Len())
		}
		if store.gets.Load() != 1 || store.stats.Load() != 0 {
			t.Fatalf("cold in-memory passthrough blob calls: gets=%d stats=%d, want 1/0", store.gets.Load(), store.stats.Load())
		}

		// Concurrent cold passthrough burst coalesces via singleflight and serves immutable raw bytes.
		beforeGets := store.gets.Load()
		const workers = 24
		start := make(chan struct{})
		var wg sync.WaitGroup
		var errs atomic.Int32
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				r := httptest.NewRecorder()
				err := svc.ServeImage(ctx, r, httptest.NewRequest(http.MethodGet, "/img?w=720", nil), ImageRequest{BlobKey: key, MaxWidth: 720})
				if err != nil || r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), smallPNG) {
					errs.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if errs.Load() != 0 {
			t.Fatalf("%d concurrent in-memory passthrough requests failed", errs.Load())
		}
		// At least one flight ran; none of the coalesced waiters caused double Get per flight.
		if gotDelta := store.gets.Load() - beforeGets; gotDelta > workers {
			t.Fatalf("unexpected excess Gets during concurrent burst: %d", gotDelta)
		}
	})
}

func TestArtworkDiskCacheSurvivesServiceRestartAndBoundsSize(t *testing.T) {
	ctx := context.Background()
	artworkDir := t.TempDir()

	memStore := blob.NewMemoryStore()
	posterBytes := makeTestPNG(t, 1200, 900, color.RGBA{R: 70, G: 130, B: 220, A: 255})
	posterKey, _, err := memStore.Put(ctx, bytes.NewReader(posterBytes))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	store := &countingStatGetBlobStore{Store: memStore}
	signer := newTestSigner(t)

	// 1. Cold start on Service #1 populates both artworkL2 (RAM) and artworkDisk (disk).
	svc1, err := NewService(Config{
		Signer:          signer,
		CustomBlobs:     store,
		ArtworkCacheDir: artworkDir,
	})
	if err != nil {
		t.Fatalf("NewService(1): %v", err)
	}
	fakeWebP := makeSyntheticWebPVP8L(480, 360)
	var extCalls atomic.Int32
	extResizer := func(_ context.Context, _ []byte, _, _, _ int, _ string) ([]byte, string, error) {
		extCalls.Add(1)
		return fakeWebP, "image/webp", nil
	}
	svc1.SetExternalResizer(extResizer)

	rec1 := httptest.NewRecorder()
	req1 := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&fmt=webp", nil)
	if err := svc1.ServeImage(ctx, rec1, req1, ImageRequest{BlobKey: posterKey, MaxWidth: 480, Format: "webp"}); err != nil {
		t.Fatalf("svc1.ServeImage: %v", err)
	}
	if rec1.Code != http.StatusOK || !bytes.Equal(rec1.Body.Bytes(), fakeWebP) || store.gets.Load() != 1 || extCalls.Load() != 1 {
		t.Fatalf("svc1 cold miss mismatch: code=%d gets=%d extCalls=%d", rec1.Code, store.gets.Load(), extCalls.Load())
	}
	if err := svc1.Close(); err != nil {
		t.Fatalf("svc1.Close: %v", err)
	}

	// 2. Restart: brand-new Service #2 pointing at the same ArtworkCacheDir must serve
	// from disk with ZERO blobStore.Get calls and ZERO external/pure-Go resizer calls.
	svc2, err := NewService(Config{
		Signer:          signer,
		CustomBlobs:     store,
		ArtworkCacheDir: artworkDir,
	})
	if err != nil {
		t.Fatalf("NewService(2): %v", err)
	}
	defer func() { _ = svc2.Close() }()
	svc2.SetExternalResizer(extResizer)

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodGet, "/media/v1/images/"+posterKey+"?w=480&fmt=webp", nil)
	if err := svc2.ServeImage(ctx, rec2, req2, ImageRequest{BlobKey: posterKey, MaxWidth: 480, Format: "webp"}); err != nil {
		t.Fatalf("svc2.ServeImage: %v", err)
	}
	if rec2.Code != http.StatusOK || rec2.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(rec2.Body.Bytes(), fakeWebP) {
		t.Fatalf("svc2 warm restart mismatch: code=%d ct=%q len=%d", rec2.Code, rec2.Header().Get("Content-Type"), rec2.Body.Len())
	}
	if rec2.Header().Get("ETag") != rec1.Header().Get("ETag") {
		t.Fatalf("ETag changed across restart: got %q, want %q", rec2.Header().Get("ETag"), rec1.Header().Get("ETag"))
	}
	if store.gets.Load() != 1 || extCalls.Load() != 1 || svc2.imaging.decodeCount.Load() != 0 {
		t.Fatalf("warm restart triggered origin I/O or resize: gets=%d extCalls=%d decodes=%d, want 1/1/0",
			store.gets.Load(), extCalls.Load(), svc2.imaging.decodeCount.Load())
	}
	if st := svc2.artworkL2.Stats(); st.Entries != 1 {
		t.Fatalf("expected warm disk hit to promote into svc2.artworkL2, stats=%+v", st)
	}

	// 3. Verify artworkDiskCache enforces maxBytes budget with async oldest-entry eviction.
	boundedDir := t.TempDir()
	dc, err := newArtworkDiskCache(boundedDir, 2048)
	if err != nil {
		t.Fatalf("newArtworkDiskCache: %v", err)
	}
	defer dc.close()
	k1 := deriveImageCacheHex(imgCacheKey{blobKey: posterKey, maxW: 240, quality: 85, outFormat: "webp"})
	k2 := deriveImageCacheHex(imgCacheKey{blobKey: posterKey, maxW: 360, quality: 85, outFormat: "webp"})
	k3 := deriveImageCacheHex(imgCacheKey{blobKey: posterKey, maxW: 480, quality: 85, outFormat: "webp"})
	dc.put(k1, bytes.Repeat([]byte{0x11}, 1024))
	time.Sleep(2 * time.Millisecond)
	dc.put(k2, bytes.Repeat([]byte{0x22}, 1024))
	time.Sleep(2 * time.Millisecond)
	dc.put(k3, bytes.Repeat([]byte{0x33}, 1024)) // exceeds 2048 -> async worker evicts oldest (k1) down to <= 1638

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, ok := dc.get(k1); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expected oldest entry k1 to be evicted asynchronously when exceeding maxBytes")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got, ok := dc.get(k3); !ok || len(got) != 1024 || got[0] != 0x33 {
		t.Fatalf("expected newest entry k3 to survive eviction, ok=%v len=%d", ok, len(got))
	}
}

func TestArtworkDiskCacheAsyncLoadZeroOpenMissAndClose(t *testing.T) {
	dir := t.TempDir()
	kPre := strings.Repeat("a", 64)
	prePath := filepath.Join(dir, kPre[0:2], kPre[2:4], kPre+".img")
	if err := os.MkdirAll(filepath.Dir(prePath), 0o750); err != nil {
		t.Fatalf("mkdir pre: %v", err)
	}
	preBytes := []byte("pre-populated-artwork-derivative")
	if err := os.WriteFile(prePath, preBytes, 0o640); err != nil {
		t.Fatalf("write pre: %v", err)
	}

	dc, err := newArtworkDiskCache(dir, 1<<20)
	if err != nil {
		t.Fatalf("newArtworkDiskCache: %v", err)
	}
	defer dc.close()

	// Warm hit works immediately even before/during background loadExisting.
	if got, ok := dc.get(kPre); !ok || !bytes.Equal(got, preBytes) {
		t.Fatalf("immediate warm get = (%q, %v), want hit", string(got), ok)
	}

	// Wait for background indexing to finish.
	deadline := time.Now().Add(2 * time.Second)
	for !dc.loaded.Load() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for artworkDiskCache background loadExisting")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Once loaded, get() checks in-memory entries FIRST and never opens disk on miss:
	// placing an untracked file directly on disk must still miss with 0 open() calls.
	kUntracked := strings.Repeat("b", 64)
	untrackedPath := filepath.Join(dir, kUntracked[0:2], kUntracked[2:4], kUntracked+".img")
	if err := os.MkdirAll(filepath.Dir(untrackedPath), 0o750); err != nil {
		t.Fatalf("mkdir untracked: %v", err)
	}
	if err := os.WriteFile(untrackedPath, []byte("untracked"), 0o640); err != nil {
		t.Fatalf("write untracked: %v", err)
	}
	if _, ok := dc.get(kUntracked); ok {
		t.Fatal("expected loaded artworkDiskCache.get to miss untracked key without opening disk")
	}

	// Stale entry on disk (externally removed) cleans up map entry and totalBytes cleanly.
	kLive := strings.Repeat("c", 64)
	dc.put(kLive, []byte("live-entry"))
	if err := os.Remove(dc.filePath(kLive)); err != nil {
		t.Fatalf("remove live file: %v", err)
	}
	if _, ok := dc.get(kLive); ok {
		t.Fatal("expected externally removed artwork file to miss")
	}
	dc.mu.Lock()
	_, stillPresent := dc.entries[kLive]
	totalAfter := dc.totalBytes
	dc.mu.Unlock()
	if stillPresent || totalAfter != int64(len(preBytes)) {
		t.Fatalf("stale entry cleanup failed: stillPresent=%v totalBytes=%d want=%d", stillPresent, totalAfter, len(preBytes))
	}

	// close() is idempotent.
	dc.close()
	dc.close()
}

type gatedBlobStore struct {
	blob.Store
	gets    atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (g *gatedBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if g.gets.Add(1) == 1 && g.entered != nil {
		close(g.entered)
		if g.release != nil {
			<-g.release
		}
	}
	return g.Store.Get(ctx, key)
}

func TestServeImagePassthroughCoalescingAndCancelNoFDLeak(t *testing.T) {
	ctx := context.Background()
	smallPNG := makeTestPNG(t, 400, 300, color.RGBA{R: 120, G: 60, B: 200, A: 255})

	// 1. In-memory store: 16 coalesced waiters on a gated cold passthrough flight must
	// share immutable raw bytes with exactly 1 imageBlobs.Get call total.
	memBase := blob.NewMemoryStore()
	memKey, _, err := memBase.Put(ctx, bytes.NewReader(smallPNG))
	if err != nil {
		t.Fatalf("Put(mem): %v", err)
	}
	gatedMem := &gatedBlobStore{
		Store:   memBase,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	svcMem, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: gatedMem})
	if err != nil {
		t.Fatalf("NewService(mem): %v", err)
	}
	defer func() { _ = svcMem.Close() }()

	const waiters = 16
	var wg sync.WaitGroup
	var failed atomic.Int32
	wg.Add(1)
	go func() {
		defer wg.Done()
		r := httptest.NewRecorder()
		if err := svcMem.ServeImage(ctx, r, httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: memKey, MaxWidth: 1080}); err != nil || r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), smallPNG) {
			failed.Add(1)
		}
	}()
	<-gatedMem.entered
	for range waiters - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			if err := svcMem.ServeImage(ctx, r, httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: memKey, MaxWidth: 1080}); err != nil || r.Code != http.StatusOK || !bytes.Equal(r.Body.Bytes(), smallPNG) {
				failed.Add(1)
			}
		}()
	}
	// Give waiters a moment to join the in-flight singleflight before releasing Get.
	time.Sleep(15 * time.Millisecond)
	close(gatedMem.release)
	wg.Wait()
	if failed.Load() != 0 {
		t.Fatalf("%d coalesced in-memory passthrough waiters failed", failed.Load())
	}
	if got := gatedMem.gets.Load(); got != 1 {
		t.Fatalf("coalesced in-memory passthrough gets = %d, want exactly 1", got)
	}

	// 2. LocalCAS *os.File store: owner caller cancels mid-flight while secondary waiter
	// remains; owner cleans up passthroughFileBox without leaking FD and waiter succeeds.
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	fileKey, _, err := cas.Put(ctx, bytes.NewReader(smallPNG))
	if err != nil {
		t.Fatalf("Put(cas): %v", err)
	}
	gatedFile := &gatedBlobStore{
		Store:   cas,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	svcFile, err := NewService(Config{Signer: newTestSigner(t), CustomBlobs: gatedFile})
	if err != nil {
		t.Fatalf("NewService(file): %v", err)
	}
	defer func() { _ = svcFile.Close() }()

	ownerCtx, cancelOwner := context.WithCancel(ctx)
	ownerDone := make(chan error, 1)
	go func() {
		ownerDone <- svcFile.ServeImage(ownerCtx, httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: fileKey, MaxWidth: 1080})
	}()
	<-gatedFile.entered

	waiterRec := httptest.NewRecorder()
	waiterDone := make(chan error, 1)
	go func() {
		waiterDone <- svcFile.ServeImage(ctx, waiterRec, httptest.NewRequest(http.MethodGet, "/img?w=1080", nil), ImageRequest{BlobKey: fileKey, MaxWidth: 1080})
	}()
	time.Sleep(15 * time.Millisecond)

	// Cancel flight starter before releasing Get; starter exits with context.Canceled,
	// its passthroughFileBox is marked closed, and waiter still receives valid original PNG.
	cancelOwner()
	if err := <-ownerDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled owner err = %v, want context.Canceled", err)
	}
	close(gatedFile.release)
	if err := <-waiterDone; err != nil {
		t.Fatalf("secondary waiter err = %v", err)
	}
	if waiterRec.Code != http.StatusOK || !bytes.Equal(waiterRec.Body.Bytes(), smallPNG) {
		t.Fatalf("secondary waiter mismatch: code=%d len=%d", waiterRec.Code, waiterRec.Body.Len())
	}
}
