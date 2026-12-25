package mediaplane

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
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

func TestMapRemuxErrorMapsBusyJobErrorToErrPoolExhausted(t *testing.T) {
	err := mapRemuxError(gpupool.JobError{Code: "busy", Message: "all slots occupied"})
	if !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("mapRemuxError(busy) = %v, want ErrPoolExhausted", err)
	}
}

func TestBlobEndpointsPreventStoredXSSAndSetSecurityHeaders(t *testing.T) {
	ctx := context.Background()
	customStore := blob.NewMemoryStore()
	derivedStore := blob.NewMemoryStore()

	put := func(st blob.Store, data []byte) string {
		t.Helper()
		k, _, err := st.Put(ctx, bytes.NewReader(data))
		if err != nil {
			t.Fatalf("blob.Put: %v", err)
		}
		return k
	}

	assertSecHeaders := func(t *testing.T, label string, hdr http.Header) {
		t.Helper()
		if got := hdr.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s: X-Content-Type-Options = %q, want nosniff", label, got)
		}
		if got := hdr.Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
			t.Fatalf("%s: Content-Security-Policy = %q, want \"default-src 'none'; sandbox\"", label, got)
		}
	}

	// Build a valid 64x64 PNG so ServeImage actually renders a resized derivative.
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: 128, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	pngKey := put(customStore, pngBuf.Bytes())

	// Shared font dir for testing ServeSubtitleFont shared passthrough security headers.
	fontDir := t.TempDir()
	sharedTTF := append([]byte{0x00, 0x01, 0x00, 0x00}, bytes.Repeat([]byte{0x22}, 128)...)
	if err := os.WriteFile(filepath.Join(fontDir, "SharedTest.ttf"), sharedTTF, 0o600); err != nil {
		t.Fatalf("write shared font: %v", err)
	}
	sharedLib, err := OpenSharedFontLibrary(fontDir)
	if err != nil {
		t.Fatalf("OpenSharedFontLibrary: %v", err)
	}
	defer func() { _ = sharedLib.Close() }()
	var sharedFontKey string
	for _, m := range sharedLib.MatchReferencedFonts([]string{"SharedTest"}) {
		sharedFontKey = m.Key
	}
	if sharedFontKey == "" {
		t.Fatal("expected shared font key for SharedTest.ttf")
	}

	assKey := put(derivedStore, []byte("[Script Info]\nTitle: XSS\n[Events]\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Hi\n"))
	embeddedFont := append([]byte{0x00, 0x01, 0x00, 0x00}, bytes.Repeat([]byte{0x33}, 512)...)
	embeddedFontKey := put(derivedStore, embeddedFont)

	memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/xss.mkv": []byte("mkv")})
	asset := AssetMeta{
		AssetID:       303,
		RelPath:       "movies/xss.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 1, Codec: "ass", Language: "en", BlobKey: assKey}},
		Attachments: []AttachmentMeta{
			{Filename: "Embedded.ttf", MimeType: "font/ttf", BlobKey: embeddedFontKey},
		},
	}

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		CustomBlobs:  customStore,
		DerivedBlobs: derivedStore,
		SharedFonts:  sharedLib,
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{303: asset}},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// Active payloads MUST be neutralized to application/octet-stream + nosniff + sandbox CSP.
	activeCases := []struct {
		name    string
		payload string
	}{
		{name: "html_script", payload: "<html><script>alert(1)</script></html>"},
		{name: "xml_svg", payload: `<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`},
		{name: "raw_svg", payload: `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`},
	}
	for _, tc := range activeCases {
		t.Run(tc.name, func(t *testing.T) {
			key := put(customStore, []byte(tc.payload))
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key, nil)
			if err := svc.ServeBlob(ctx, rec, req, key); err != nil {
				t.Fatalf("ServeBlob(%s): %v", tc.name, err)
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			if got := rec.Header().Get("Content-Type"); got != "application/octet-stream" {
				t.Fatalf("%s Content-Type = %q, want application/octet-stream", tc.name, got)
			}
			assertSecHeaders(t, tc.name+" 200", rec.Header())

			// Conditional 304 must also carry security headers.
			rec304 := httptest.NewRecorder()
			req304 := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+key, nil)
			req304.Header.Set("If-None-Match", `"`+key+`"`)
			if err := svc.ServeBlob(ctx, rec304, req304, key); err != nil {
				t.Fatalf("ServeBlob(%s 304): %v", tc.name, err)
			}
			if rec304.Code != http.StatusNotModified {
				t.Fatalf("304 status = %d, want 304", rec304.Code)
			}
			assertSecHeaders(t, tc.name+" 304", rec304.Header())
		})
	}

	// Safe non-active types retain their MIME types and receive security headers.
	safeCases := []struct {
		name    string
		payload []byte
		wantCT  string
	}{
		{name: "png", payload: pngBuf.Bytes(), wantCT: "image/png"},
		{name: "vtt", payload: []byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"), wantCT: "text/vtt; charset=utf-8"},
		{name: "ass", payload: []byte("[Script Info]\nTitle: Safe\n"), wantCT: "text/x-ssa; charset=utf-8"},
		{name: "srt_plain", payload: []byte("1\n00:00:01,000 --> 00:00:02,000\nHello\n"), wantCT: "text/plain; charset=utf-8"},
		{name: "woff2", payload: append([]byte("wOF2"), bytes.Repeat([]byte{0x01}, 32)...), wantCT: "font/woff2"},
	}
	for _, tc := range safeCases {
		if got := detectBlobContentType(tc.payload); got != tc.wantCT {
			t.Fatalf("detectBlobContentType(%s) = %q, want %q", tc.name, got, tc.wantCT)
		}
	}

	// ServeImage 200 and 304 must both carry security headers.
	imgRec := httptest.NewRecorder()
	imgReq := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+pngKey+"?w=240&fmt=jpeg", nil)
	if err := svc.ServeImage(ctx, imgRec, imgReq, ImageRequest{BlobKey: pngKey, MaxWidth: 240, Format: "jpeg"}); err != nil {
		t.Fatalf("ServeImage(200): %v", err)
	}
	if imgRec.Code != http.StatusOK {
		t.Fatalf("ServeImage status = %d, want 200", imgRec.Code)
	}
	assertSecHeaders(t, "ServeImage 200", imgRec.Header())

	imgRec304 := httptest.NewRecorder()
	imgReq304 := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+pngKey+"?w=240&fmt=jpeg", nil)
	imgReq304.Header.Set("If-None-Match", imgRec.Header().Get("ETag"))
	if err := svc.ServeImage(ctx, imgRec304, imgReq304, ImageRequest{BlobKey: pngKey, MaxWidth: 240, Format: "jpeg"}); err != nil {
		t.Fatalf("ServeImage(304): %v", err)
	}
	if imgRec304.Code != http.StatusNotModified {
		t.Fatalf("ServeImage 304 status = %d, want 304", imgRec304.Code)
	}
	assertSecHeaders(t, "ServeImage 304", imgRec304.Header())

	// ServeSubtitleFont (subset 200, subset 304, and shared passthrough) must carry security headers.
	svc.SetExternalFontSubsetter(func(_ context.Context, _ []byte, _ uint32, _ []uint32, _ string) ([]byte, string, error) {
		return append([]byte("wOF2"), bytes.Repeat([]byte{0x55}, 32)...), "font/woff2", nil
	})
	fontRec := httptest.NewRecorder()
	if err := svc.ServeSubtitleFont(ctx, fontRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/sub/1/fonts/"+embeddedFontKey, nil), 303, "1", embeddedFontKey, 0); err != nil {
		t.Fatalf("ServeSubtitleFont(subset 200): %v", err)
	}
	if fontRec.Code != http.StatusOK {
		t.Fatalf("ServeSubtitleFont status = %d, want 200", fontRec.Code)
	}
	assertSecHeaders(t, "ServeSubtitleFont subset 200", fontRec.Header())

	fontRec304 := httptest.NewRecorder()
	fontReq304 := httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/sub/1/fonts/"+embeddedFontKey, nil)
	fontReq304.Header.Set("If-None-Match", fontRec.Header().Get("ETag"))
	if err := svc.ServeSubtitleFont(ctx, fontRec304, fontReq304, 303, "1", embeddedFontKey, 0); err != nil {
		t.Fatalf("ServeSubtitleFont(subset 304): %v", err)
	}
	if fontRec304.Code != http.StatusNotModified {
		t.Fatalf("ServeSubtitleFont 304 status = %d, want 304", fontRec304.Code)
	}
	assertSecHeaders(t, "ServeSubtitleFont subset 304", fontRec304.Header())

	// Shared font passthrough (clear subsetter) must also carry security headers.
	svc.SetExternalFontSubsetter(nil)
	sharedRec := httptest.NewRecorder()
	if err := svc.ServeSubtitleFont(ctx, sharedRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/303/sub/1/fonts/"+sharedFontKey, nil), 303, "1", sharedFontKey, 0); err != nil {
		t.Fatalf("ServeSubtitleFont(shared passthrough): %v", err)
	}
	if sharedRec.Code != http.StatusOK {
		t.Fatalf("ServeSubtitleFont shared status = %d, want 200", sharedRec.Code)
	}
	assertSecHeaders(t, "ServeSubtitleFont shared passthrough", sharedRec.Header())
}

func TestServiceCloseClosesOwnedRingStoresOnly(t *testing.T) {
	ctx := context.Background()

	// 1. Default Service owns both segments and imageL2 RingStores and must close both.
	svcOwned, err := NewService(Config{Signer: newTestSigner(t)})
	if err != nil {
		t.Fatalf("NewService(owned): %v", err)
	}
	if svcOwned.ownedSegments == nil || svcOwned.ownedImageL2 == nil {
		t.Fatal("expected Service to track privately owned segments and imageL2 RingStores")
	}
	k := segcache.SegmentKey{AssetID: 1, MediaRevision: 1, ProfileHash: "p", Track: "video", Index: 0}
	if err := svcOwned.segments.Put(ctx, k, []byte("seg-data")); err != nil {
		t.Fatalf("segments.Put: %v", err)
	}
	if err := svcOwned.imageL2.Put(ctx, k, []byte("img-data")); err != nil {
		t.Fatalf("imageL2.Put: %v", err)
	}
	if err := svcOwned.Close(); err != nil {
		t.Fatalf("svcOwned.Close: %v", err)
	}
	if svcOwned.segments.Stats().Entries != 0 || svcOwned.imageL2.Stats().Entries != 0 {
		t.Fatalf("owned stores not cleared/closed on Service.Close: seg=%+v img=%+v", svcOwned.segments.Stats(), svcOwned.imageL2.Stats())
	}
	// Closed RingStore ignores subsequent Puts.
	_ = svcOwned.segments.Put(ctx, k, []byte("after-close"))
	_ = svcOwned.imageL2.Put(ctx, k, []byte("after-close"))
	if svcOwned.segments.Stats().Entries != 0 || svcOwned.imageL2.Stats().Entries != 0 {
		t.Fatal("expected closed owned RingStores to reject post-Close Puts")
	}

	// 2. Caller-supplied stores MUST NOT be closed by Service.Close().
	extSeg, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore(extSeg): %v", err)
	}
	defer extSeg.Close()
	extImg, err := segcache.NewRingStore(4<<20, "")
	if err != nil {
		t.Fatalf("NewRingStore(extImg): %v", err)
	}
	defer extImg.Close()
	if err := extSeg.Put(ctx, k, []byte("ext-seg")); err != nil {
		t.Fatalf("extSeg.Put: %v", err)
	}
	if err := extImg.Put(ctx, k, []byte("ext-img")); err != nil {
		t.Fatalf("extImg.Put: %v", err)
	}

	svcExt, err := NewService(Config{
		Signer:       newTestSigner(t),
		Segments:     extSeg,
		ImageL2Cache: extImg,
	})
	if err != nil {
		t.Fatalf("NewService(ext): %v", err)
	}
	if svcExt.ownedSegments != nil || svcExt.ownedImageL2 != nil {
		t.Fatal("caller-supplied stores must not be marked owned")
	}
	if err := svcExt.Close(); err != nil {
		t.Fatalf("svcExt.Close: %v", err)
	}
	if extSeg.Stats().Entries != 1 || extImg.Stats().Entries != 1 {
		t.Fatal("Service.Close closed caller-supplied RingStores")
	}
}

type countingStatGetBlobStore struct {
	blob.Store
	stats atomic.Int32
	gets  atomic.Int32
}

func (c *countingStatGetBlobStore) Stat(ctx context.Context, key string) (blob.BlobInfo, error) {
	c.stats.Add(1)
	return c.Store.Stat(ctx, key)
}

func (c *countingStatGetBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.gets.Add(1)
	return c.Store.Get(ctx, key)
}

func TestServeBlobAndTrickplayBIFSkipStatOnNonConditionalGET(t *testing.T) {
	ctx := context.Background()

	// Use LocalCAS on disk so Get returns *os.File and populates Last-Modified via f.Stat()!
	localCustom, err := blob.NewLocalCAS(filepath.Join(t.TempDir(), "custom"))
	if err != nil {
		t.Fatalf("NewLocalCAS(custom): %v", err)
	}
	localDerived, err := blob.NewLocalCAS(filepath.Join(t.TempDir(), "derived"))
	if err != nil {
		t.Fatalf("NewLocalCAS(derived): %v", err)
	}
	customStore := &countingStatGetBlobStore{Store: localCustom}
	derivedStore := &countingStatGetBlobStore{Store: localDerived}

	blobKey, _, err := customStore.Put(ctx, strings.NewReader("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nHi\n"))
	if err != nil {
		t.Fatalf("put custom blob: %v", err)
	}
	bifPayload := append([]byte("\x89BIF\r\n\x1a\n"), bytes.Repeat([]byte{0x00}, 64)...)
	bifKey, _, err := derivedStore.Put(ctx, bytes.NewReader(bifPayload))
	if err != nil {
		t.Fatalf("put bif blob: %v", err)
	}

	memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"movies/bif.mkv": []byte("mkv")})
	asset := AssetMeta{
		AssetID:       404,
		RelPath:       "movies/bif.mkv",
		MediaRevision: 1,
		Attachments: []AttachmentMeta{
			{Filename: TrickplayBIFFilename, MimeType: ContentTypeBIF, BlobKey: bifKey},
		},
	}

	svc, err := NewService(Config{
		Signer:       newTestSigner(t),
		CustomBlobs:  customStore,
		DerivedBlobs: derivedStore,
		Assets:       &mapAssetResolver{backend: memBackend, assets: map[int64]AssetMeta{404: asset}},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	// 1. Non-conditional ServeBlob GET: 0 Stat calls, 1 Get call, Last-Modified preserved from *os.File.Stat().
	rec := httptest.NewRecorder()
	if err := svc.ServeBlob(ctx, rec, httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+blobKey, nil), blobKey); err != nil {
		t.Fatalf("ServeBlob(GET): %v", err)
	}
	if rec.Code != http.StatusOK || customStore.stats.Load() != 0 || customStore.gets.Load() != 1 {
		t.Fatalf("non-conditional ServeBlob: code=%d stats=%d gets=%d, want 200/0/1",
			rec.Code, customStore.stats.Load(), customStore.gets.Load())
	}
	if rec.Header().Get("Last-Modified") == "" {
		t.Fatal("expected Last-Modified populated from *os.File.Stat() on LocalCAS blob GET")
	}

	// 2. Conditional If-None-Match ServeBlob GET: 1 Stat call, still 1 Get call, returns 304.
	rec304 := httptest.NewRecorder()
	req304 := httptest.NewRequest(http.MethodGet, "/media/v1/blobs/"+blobKey, nil)
	req304.Header.Set("If-None-Match", `"`+blobKey+`"`)
	if err := svc.ServeBlob(ctx, rec304, req304, blobKey); err != nil {
		t.Fatalf("ServeBlob(304): %v", err)
	}
	if rec304.Code != http.StatusNotModified || customStore.stats.Load() != 1 || customStore.gets.Load() != 1 {
		t.Fatalf("conditional ServeBlob: code=%d stats=%d gets=%d, want 304/1/1",
			rec304.Code, customStore.stats.Load(), customStore.gets.Load())
	}

	// 3. Non-conditional ServeTrickplayBIF GET: 0 Stat calls, 1 Get call, Last-Modified set.
	bifRec := httptest.NewRecorder()
	if err := svc.ServeTrickplayBIF(ctx, bifRec, httptest.NewRequest(http.MethodGet, "/media/v1/assets/404/trickplay.bif", nil), 404); err != nil {
		t.Fatalf("ServeTrickplayBIF(GET): %v", err)
	}
	if bifRec.Code != http.StatusOK || derivedStore.stats.Load() != 0 || derivedStore.gets.Load() != 1 {
		t.Fatalf("non-conditional ServeTrickplayBIF: code=%d stats=%d gets=%d, want 200/0/1",
			bifRec.Code, derivedStore.stats.Load(), derivedStore.gets.Load())
	}
	if bifRec.Header().Get("Last-Modified") == "" {
		t.Fatal("expected Last-Modified populated from *os.File.Stat() on LocalCAS BIF GET")
	}

	// 4. Conditional If-None-Match ServeTrickplayBIF GET: 1 Stat call, still 1 Get call, returns 304.
	bifRec304 := httptest.NewRecorder()
	bifReq304 := httptest.NewRequest(http.MethodGet, "/media/v1/assets/404/trickplay.bif", nil)
	bifReq304.Header.Set("If-None-Match", `"`+bifKey+`"`)
	if err := svc.ServeTrickplayBIF(ctx, bifRec304, bifReq304, 404); err != nil {
		t.Fatalf("ServeTrickplayBIF(304): %v", err)
	}
	if bifRec304.Code != http.StatusNotModified || derivedStore.stats.Load() != 1 || derivedStore.gets.Load() != 1 {
		t.Fatalf("conditional ServeTrickplayBIF: code=%d stats=%d gets=%d, want 304/1/1",
			bifRec304.Code, derivedStore.stats.Load(), derivedStore.gets.Load())
	}
}
