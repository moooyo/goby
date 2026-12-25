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

	// Verify dedicated unified image cache was populated with zero redundant RAM double-caching,
	// while video segStore remained untouched.
	if st := svc.imageL2.Stats(); st.Entries < 1 {
		t.Fatalf("expected dedicated imageL2 cache to be populated, stats=%+v", st)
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
		Signer:          newTestSigner(t),
		CustomBlobs:     blobStore,
		Segments:        videoSegCache,
		ImageL2MaxBytes: 16 << 10, // intentionally small image L2 to force heavy image evictions
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Resize 12 distinct posters across multiple bucket widths, far exceeding both
	// videoSegCache (8 KiB) and ImageL2MaxBytes (16 KiB).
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
