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
	"net/http"
	"net/http/httptest"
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
		Blobs:    blobStore,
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

	// Verify L2 segcache was populated.
	if st := segStore.Stats(); st.Entries < 1 {
		t.Fatalf("expected L2 segcache to be populated, stats=%+v", st)
	}

	// Clear L1 cache to prove L2 serves subsequent request with zero re-decode!
	svc.imaging = newImageService(defaultImageCacheEntries, defaultImageCacheBytes)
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
		Blobs:       blobStore,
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

	// Allowed blob1 succeeds on both /images/ and /blobs/.
	tok1 := ticket.ExtractQueryParam(strings.SplitN(imgURL1, "?", 2)[1], ticket.QueryParam)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, imgURL1, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET allowed image status = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key1+"?ticket="+tok1, nil))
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
		Blobs:  blobStore,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	handler := svc.Handler()
	tok, _, err := svc.MintScopedBlobTicket(ticket.BlobClaims{UserID: 1, SessionID: 1, BlobKey: key}, time.Hour)
	if err != nil {
		t.Fatalf("MintScopedBlobTicket: %v", err)
	}

	// 1. No resize params -> original PNG bytes served via ServeBlob.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?ticket="+tok, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("no-params passthrough failed: status=%d", rec.Code)
	}

	// 2. Request larger than source (w=1080 on 400x300) -> never upscales, serves original PNG.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=1080&ticket="+tok, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), smallPNG) {
		t.Fatalf("non-upscale passthrough failed: status=%d", rec.Code)
	}

	// 3. Downscale with fmt=png -> outputs valid 240x180 PNG.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/media/v1/images/"+key+"?w=240&fmt=png&ticket="+tok, nil))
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
		0x08,                   // bit depth = 8
		0x02,                   // color type = RGB
		0x00, 0x00, 0x00,       // compression, filter, interlace
		0x00, 0x00, 0x00, 0x00, // CRC32 filled below
	}
	binary.BigEndian.PutUint32(ihdr[len(ihdr)-4:], crc32.ChecksumIEEE(ihdr[12:len(ihdr)-4]))
	bombKey, _, err := blobs.Put(context.Background(), bytes.NewReader(ihdr))
	if err != nil {
		t.Fatalf("blobs.Put: %v", err)
	}

	svc, err := NewService(Config{
		Signer: newTestSigner(t),
		Blobs:  blobs,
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
