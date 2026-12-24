package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil/mediafmt"
)

func buildPGSTestDS(ptsMS int64, compState, objCount byte) []byte {
	var pcs bytes.Buffer
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1920))
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1080))
	pcs.WriteByte(0x10)
	_ = binary.Write(&pcs, binary.BigEndian, uint16(1))
	pcs.WriteByte(compState)
	pcs.WriteByte(0)
	pcs.WriteByte(0)
	pcs.WriteByte(objCount)

	writeSeg := func(buf *bytes.Buffer, segType byte, payload []byte) {
		buf.Write([]byte{'P', 'G'})
		_ = binary.Write(buf, binary.BigEndian, uint32(ptsMS*90))
		_ = binary.Write(buf, binary.BigEndian, uint32(0))
		buf.WriteByte(segType)
		_ = binary.Write(buf, binary.BigEndian, uint16(len(payload)))
		buf.Write(payload)
	}

	var out bytes.Buffer
	writeSeg(&out, 0x16, pcs.Bytes())
	writeSeg(&out, 0x80, nil)
	return out.Bytes()
}

func TestServePGSManifestAndChunkedWindows(t *testing.T) {
	ctx := context.Background()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	store := blob.NewMemoryStore()

	var sup bytes.Buffer
	sup.Write(buildPGSTestDS(2_000, 0x80, 1))
	sup.Write(buildPGSTestDS(8_000, 0x00, 0))
	offEpoch2 := sup.Len()
	sup.Write(buildPGSTestDS(58_000, 0x80, 1))
	sup.Write(buildPGSTestDS(64_000, 0x00, 1))
	sup.Write(buildPGSTestDS(69_000, 0x00, 0))
	endWin1 := sup.Len()

	supBytes := sup.Bytes()
	pgsKey, _, err := store.Put(ctx, bytes.NewReader(supBytes))
	if err != nil {
		t.Fatalf("put pgs: %v", err)
	}
	// Persist Rust-precomputed PGS window manifest sidecar (<pgsKey>.pgs-manifest.json).
	precomputed, err := mediafmt.BuildPGSWindowManifest(supBytes, subtitle.DefaultPGSWindowMS)
	if err != nil {
		t.Fatalf("BuildPGSWindowManifest: %v", err)
	}
	rawSidecar, err := json.Marshal(precomputed)
	if err != nil {
		t.Fatalf("marshal pgs sidecar: %v", err)
	}
	if err := blob.PutSidecar(ctx, store, pgsKey, blob.SidecarPGSManifest, rawSidecar); err != nil {
		t.Fatalf("PutSidecar pgs: %v", err)
	}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"bd/movie.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := AssetMeta{
		AssetID:       77,
		RelPath:       "bd/movie.mkv",
		MediaRevision: 1,
		Subtitles: []SubtitleMeta{
			{Index: 3, Codec: "pgs", Language: "en", BlobKey: pgsKey},
		},
	}
	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: store,
		Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{77: asset}, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       77,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/77/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	manifestURL := svc.PlanPGSManifestURL(asset, asset.Subtitles[0], tok)
	if !strings.Contains(manifestURL, "/media/v1/assets/77/sub/3/pgs/manifest.json?") {
		t.Fatalf("unexpected manifestURL: %q", manifestURL)
	}

	h := svc.Handler()
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, manifestURL, nil))
	if recM.Code != http.StatusOK {
		t.Fatalf("GET manifest status=%d body=%s", recM.Code, recM.Body.String())
	}
	var manifest PGSManifestResponse
	if err := json.Unmarshal(recM.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(manifest.Windows) != 2 {
		t.Fatalf("len(Windows) = %d, want 2", len(manifest.Windows))
	}
	if !strings.Contains(manifest.WindowURLTemplate, "/pgs/{window}.sup") {
		t.Fatalf("unexpected window_url_template: %q", manifest.WindowURLTemplate)
	}

	// Fetch window 1 and verify it starts at offEpoch2 (58s Epoch Start) through endWin1.
	win1URL := strings.Replace(manifest.WindowURLTemplate, "{window}", "1", 1)
	recW1 := httptest.NewRecorder()
	h.ServeHTTP(recW1, httptest.NewRequest(http.MethodGet, win1URL, nil))
	if recW1.Code != http.StatusOK {
		t.Fatalf("GET window 1 status=%d body=%s", recW1.Code, recW1.Body.String())
	}
	if !bytes.Equal(recW1.Body.Bytes(), supBytes[offEpoch2:endWin1]) {
		t.Fatalf("window 1 bytes mismatch: got %d bytes, want %d", recW1.Body.Len(), endWin1-offEpoch2)
	}
	etag := recW1.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag on window 1")
	}

	// Verify 304 Not Modified on ETag match.
	req304 := httptest.NewRequest(http.MethodGet, win1URL, nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("window 1 If-None-Match status=%d, want 304", rec304.Code)
	}

	// Missing/empty window returns 404.
	win99URL := strings.Replace(manifest.WindowURLTemplate, "{window}", "99", 1)
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, win99URL, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("window 99 status=%d, want 404", rec404.Code)
	}
}

type countingPGSBlobStore struct {
	*blob.LocalCAS
	fullGets  atomic.Int32
	rangeGets atomic.Int32
	sideGets  atomic.Int32
}

func (c *countingPGSBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	c.fullGets.Add(1)
	return c.LocalCAS.Get(ctx, key)
}

func (c *countingPGSBlobStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	c.rangeGets.Add(1)
	return c.LocalCAS.OpenRange(ctx, key, offset, length)
}

func (c *countingPGSBlobStore) GetSidecar(ctx context.Context, blobKey, suffix string) ([]byte, error) {
	c.sideGets.Add(1)
	return c.LocalCAS.GetSidecar(ctx, blobKey, suffix)
}

func TestPGSPrecomputedSidecarAndByteRangeRead(t *testing.T) {
	ctx := context.Background()
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}
	store := &countingPGSBlobStore{LocalCAS: cas}

	var sup bytes.Buffer
	sup.Write(buildPGSTestDS(2_000, 0x80, 1))
	sup.Write(buildPGSTestDS(8_000, 0x00, 0))
	offEpoch2 := sup.Len()
	sup.Write(buildPGSTestDS(58_000, 0x80, 1))
	sup.Write(buildPGSTestDS(64_000, 0x00, 1))
	sup.Write(buildPGSTestDS(69_000, 0x00, 0))
	endWin1 := sup.Len()
	supBytes := sup.Bytes()

	pgsKey, _, err := store.Put(ctx, bytes.NewReader(supBytes))
	if err != nil {
		t.Fatalf("put pgs: %v", err)
	}
	precomputed, err := mediafmt.BuildPGSWindowManifest(supBytes, subtitle.DefaultPGSWindowMS)
	if err != nil {
		t.Fatalf("BuildPGSWindowManifest: %v", err)
	}
	encoded, err := json.Marshal(precomputed)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := blob.PutSidecar(ctx, store, pgsKey, blob.SidecarPGSManifest, encoded); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"bd/movie.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := AssetMeta{
		AssetID:       79,
		RelPath:       "bd/movie.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 3, Codec: "pgs", Language: "en", BlobKey: pgsKey}},
	}
	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: store,
		Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{79: asset}, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       79,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/79/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	h := svc.Handler()
	manifestURL := svc.PlanPGSManifestURL(asset, asset.Subtitles[0], tok)
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, manifestURL, nil))
	if recM.Code != http.StatusOK {
		t.Fatalf("GET manifest status=%d body=%s", recM.Code, recM.Body.String())
	}
	if store.sideGets.Load() != 1 || store.fullGets.Load() != 0 {
		t.Fatalf("manifest read expected sideGets=1 fullGets=0, got sideGets=%d fullGets=%d",
			store.sideGets.Load(), store.fullGets.Load())
	}

	var resp PGSManifestResponse
	if err := json.Unmarshal(recM.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	win1URL := strings.Replace(resp.WindowURLTemplate, "{window}", "1", 1)
	recW1 := httptest.NewRecorder()
	h.ServeHTTP(recW1, httptest.NewRequest(http.MethodGet, win1URL, nil))
	if recW1.Code != http.StatusOK {
		t.Fatalf("GET window 1 status=%d body=%s", recW1.Code, recW1.Body.String())
	}
	if !bytes.Equal(recW1.Body.Bytes(), supBytes[offEpoch2:endWin1]) {
		t.Fatalf("window 1 bytes mismatch: got %d want %d", recW1.Body.Len(), endWin1-offEpoch2)
	}
	if store.rangeGets.Load() != 1 || store.fullGets.Load() != 0 {
		t.Fatalf("window read expected rangeGets=1 fullGets=0, got rangeGets=%d fullGets=%d",
			store.rangeGets.Load(), store.fullGets.Load())
	}

	// Missing precomputed sidecar must fail cleanly with 404 and zero full .sup blob reads.
	rawKey, _, err := cas.Put(ctx, bytes.NewReader([]byte("not-precomputed-pgs")))
	if err != nil {
		t.Fatalf("put raw pgs: %v", err)
	}
	if _, lErr := svc.loadPGSManifest(ctx, rawKey); !errors.Is(lErr, subtitle.ErrPrecomputedManifestRequired) {
		t.Fatalf("loadPGSManifest(missing sidecar) = %v, want ErrPrecomputedManifestRequired", lErr)
	}
	if store.fullGets.Load() != 0 {
		t.Fatalf("expected 0 full .sup blob reads when sidecar is missing, got %d", store.fullGets.Load())
	}
}

func TestServeLiveMKVPGSManifestAndWindowsWithoutBlob(t *testing.T) {
	mkvBytes := makeStubMediaBytes("STUB-PGS-MKV-", 4096)
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"BluRay/Movie.mkv": mkvBytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}

	pgsFixture := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       180_000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			SubtitleTracks: []RemuxSubtitleTrack{
				{StreamIndex: 1, Codec: "hdmv_pgs_subtitle", IsText: false, Language: "eng"},
			},
		},
		PGSWindows: map[int]map[int64][]byte{
			1: {
				0:      buildPGSTestDS(5_000, 0x80, 1),
				60_000: buildPGSTestDS(65_000, 0x80, 1),
			},
		},
	}

	blobs := blob.NewMemoryStore()

	// Note: Subtitles[0].BlobKey is intentionally EMPTY (not yet extracted!).
	asset := AssetMeta{
		AssetID:       88,
		RelPath:       "BluRay/Movie.mkv",
		Container:     "matroska",
		FileSize:      int64(len(mkvBytes)),
		MtimeNS:       1000,
		DurationMS:    180_000,
		MediaRevision: 2,
		Subtitles: []SubtitleMeta{
			{Index: 1, Codec: "hdmv_pgs_subtitle", Language: "eng"},
		},
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	svc, err := NewService(Config{
		Signer:       signer,
		Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{88: asset}, backend: memBackend},
		DerivedBlobs: blobs,
		RemuxEngine:  newFixedStubRemuxEngine(pgsFixture),
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       88,
		MediaRevision: 2,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/88/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// 1. PlanPGSManifestURL immediately returns a signed manifest URL even with BlobKey == "".
	manifestURL := svc.PlanPGSManifestURL(asset, asset.Subtitles[0], tok)
	if !strings.Contains(manifestURL, "/media/v1/assets/88/sub/1/pgs/manifest.json?") {
		t.Fatalf("expected live PGS manifest URL, got %q", manifestURL)
	}

	h := svc.Handler()
	recM := httptest.NewRecorder()
	h.ServeHTTP(recM, httptest.NewRequest(http.MethodGet, manifestURL, nil))
	if recM.Code != http.StatusOK {
		t.Fatalf("GET live PGS manifest status=%d body=%s", recM.Code, recM.Body.String())
	}
	var manifest PGSManifestResponse
	if err := json.Unmarshal(recM.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(manifest.Windows) != 3 {
		t.Fatalf("len(Windows) = %d, want 3 (180s / 60s)", len(manifest.Windows))
	}

	// 2. Fetch live window 0 -> returns valid PG-framed .sup bytes with X-Goby-PGS-Source: live-mkv.
	w0URL := strings.Replace(manifest.WindowURLTemplate, "{window}", "0", 1)
	rec0 := httptest.NewRecorder()
	h.ServeHTTP(rec0, httptest.NewRequest(http.MethodGet, w0URL, nil))
	if rec0.Code != http.StatusOK || rec0.Header().Get("X-Goby-PGS-Source") != "live-mkv" {
		t.Fatalf("GET live window 0 status=%d source=%q body=%q", rec0.Code, rec0.Header().Get("X-Goby-PGS-Source"), rec0.Body.String())
	}
	if got := rec0.Body.Bytes(); len(got) < 13 || got[0] != 'P' || got[1] != 'G' {
		t.Fatalf("window 0 missing PG header: len=%d", len(got))
	}
	etag0 := rec0.Header().Get("ETag")
	req304 := httptest.NewRequest(http.MethodGet, w0URL, nil)
	req304.Header.Set("If-None-Match", etag0)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("live window 0 If-None-Match status=%d, want 304", rec304.Code)
	}

	// 3. Fetch empty window 2 -> returns 200 OK with 0 bytes (cached in L2).
	w2URL := strings.Replace(manifest.WindowURLTemplate, "{window}", "2", 1)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, w2URL, nil))
	if rec2.Code != http.StatusOK || rec2.Body.Len() != 0 {
		t.Fatalf("GET empty live window 2 status=%d len=%d, want 200 / 0 bytes", rec2.Code, rec2.Body.Len())
	}

	// 4. Out-of-range window 3 returns 404.
	w3URL := strings.Replace(manifest.WindowURLTemplate, "{window}", "3", 1)
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, w3URL, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("out-of-range window 3 status=%d, want 404", rec404.Code)
	}
}

type failingGetBlobStore struct {
	blob.Store
	getErr error
}

func (s *failingGetBlobStore) Get(_ context.Context, _ string) (io.ReadCloser, int64, error) {
	return nil, 0, s.getErr
}

type epipeAfterHeaderWriter struct {
	*httptest.ResponseRecorder
	statusCalls int
}

func (w *epipeAfterHeaderWriter) WriteHeader(code int) {
	w.statusCalls++
	w.ResponseRecorder.WriteHeader(code)
}

func (w *epipeAfterHeaderWriter) Write(_ []byte) (int, error) {
	return 0, syscall.EPIPE
}

type nilLibraryBackendResolver struct {
	mapAssetResolver
}

func (*nilLibraryBackendResolver) BackendForLibrary(_ context.Context, _ int64) (storage.Backend, error) {
	return nil, nil
}

func TestMediaPlaneCachingHeadersClientDisconnectAndStagePreviewGuards(t *testing.T) {
	ctx := context.Background()
	signer := newTestSigner(t)

	t.Run("PGS_manifest_uses_trusted_X_Forwarded_Prefix_and_ignores_untrusted", func(t *testing.T) {
		store := blob.NewMemoryStore()
		supBytes := buildPGSTestDS(2_000, 0x80, 1)
		pgsKey, _, err := store.Put(ctx, bytes.NewReader(supBytes))
		if err != nil {
			t.Fatal(err)
		}
		precomputed, err := mediafmt.BuildPGSWindowManifest(supBytes, subtitle.DefaultPGSWindowMS)
		if err != nil {
			t.Fatal(err)
		}
		rawSidecar, _ := json.Marshal(precomputed)
		if err := blob.PutSidecar(ctx, store, pgsKey, blob.SidecarPGSManifest, rawSidecar); err != nil {
			t.Fatal(err)
		}
		memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"bd/m.mkv": []byte("mkv")})
		asset := AssetMeta{
			AssetID: 88, RelPath: "bd/m.mkv", MediaRevision: 1,
			Subtitles: []SubtitleMeta{{Index: 2, Codec: "pgs", BlobKey: pgsKey}},
		}
		tok, _, err := signer.Sign(ticket.Claims{
			UserID: 1, SessionID: 1, AssetID: 88, MediaRevision: 1, AllowedPrefix: "/media/v1/assets/88/",
		}, time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		manifestURL := "/media/v1/assets/88/sub/2/pgs/manifest.json?ticket=" + tok

		trustedSvc, err := NewService(Config{
			Signer:         signer,
			DerivedBlobs:   store,
			TrustedProxies: []string{"192.0.2.1/32"},
			Assets:         &mapAssetResolver{assets: map[int64]AssetMeta{88: asset}, backend: memBackend},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, manifestURL, nil)
		req.Header.Set("X-Forwarded-Prefix", "/edge")
		rec := httptest.NewRecorder()
		trustedSvc.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("trusted PGS manifest status=%d body=%s", rec.Code, rec.Body.String())
		}
		var m PGSManifestResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(m.WindowURLTemplate, "/edge/media/v1/assets/88/sub/2/pgs/{window}.sup?") {
			t.Fatalf("trusted WindowURLTemplate = %q, want /edge prefix", m.WindowURLTemplate)
		}

		// Untrusted service (empty TrustedProxies) MUST ignore spoofed X-Forwarded-Prefix.
		untrustedSvc, err := NewService(Config{
			Signer:       signer,
			DerivedBlobs: store,
			Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{88: asset}, backend: memBackend},
		})
		if err != nil {
			t.Fatal(err)
		}
		rec2 := httptest.NewRecorder()
		untrustedSvc.Handler().ServeHTTP(rec2, req)
		if rec2.Code != http.StatusOK {
			t.Fatalf("untrusted PGS manifest status=%d", rec2.Code)
		}
		var m2 PGSManifestResponse
		if err := json.Unmarshal(rec2.Body.Bytes(), &m2); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(m2.WindowURLTemplate, "/edge/") {
			t.Fatalf("untrusted WindowURLTemplate honored spoofed prefix: %q", m2.WindowURLTemplate)
		}
	})

	t.Run("errors_never_carry_immutable_Cache_Control_or_ETag", func(t *testing.T) {
		baseStore := blob.NewMemoryStore()
		blobKey, _, err := baseStore.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nhi\n")))
		if err != nil {
			t.Fatal(err)
		}
		failStore := &failingGetBlobStore{Store: baseStore, getErr: errors.New("disk read failure")}
		memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"bd/m.mkv": []byte("mkv")})
		asset := AssetMeta{
			AssetID: 89, RelPath: "bd/m.mkv", MediaRevision: 1,
			Subtitles:   []SubtitleMeta{{Index: 1, Codec: "pgs", BlobKey: blobKey}}, // missing .pgs-manifest.json sidecar -> 404
			Attachments: []AttachmentMeta{{Filename: TrickplayBIFFilename, BlobKey: blobKey}},
		}
		svc, err := NewService(Config{
			Signer:       signer,
			CustomBlobs:  failStore,
			DerivedBlobs: failStore,
			Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{89: asset}, backend: memBackend},
		})
		if err != nil {
			t.Fatal(err)
		}
		h := svc.Handler()

		assetTok, _, err := signer.Sign(ticket.Claims{
			UserID: 1, SessionID: 1, AssetID: 89, MediaRevision: 1, AllowedPrefix: "/media/v1/assets/89/",
		}, time.Now(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		blobURL, err := svc.SignedBlobURL(blobKey, ticket.BlobClaims{UserID: 1}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name   string
			url    string
			status int
		}{
			{"pgs_manifest_404", "/media/v1/assets/89/sub/1/pgs/manifest.json?ticket=" + assetTok, http.StatusNotFound},
			{"blob_get_500", blobURL, http.StatusInternalServerError},
			{"bif_get_500", "/media/v1/assets/89/trickplay.bif?ticket=" + assetTok, http.StatusInternalServerError},
		} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
			if rec.Code != tc.status {
				t.Fatalf("%s status = %d, want %d", tc.name, rec.Code, tc.status)
			}
			if cc := rec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") || cc != "" {
				t.Fatalf("%s leaked Cache-Control %q on error status %d", tc.name, cc, rec.Code)
			}
			if etag := rec.Header().Get("ETag"); etag != "" {
				t.Fatalf("%s leaked ETag %q on error status %d", tc.name, etag, rec.Code)
			}
		}
	})

	t.Run("client_EPIPE_after_200_never_writes_500", func(t *testing.T) {
		store := blob.NewMemoryStore()
		blobKey, _, err := store.Put(ctx, bytes.NewReader([]byte("WEBVTT\n\n00:00:01.000 --> 00:00:02.000\nhello\n")))
		if err != nil {
			t.Fatal(err)
		}
		svc, err := NewService(Config{Signer: signer, CustomBlobs: store})
		if err != nil {
			t.Fatal(err)
		}
		blobURL, err := svc.SignedBlobURL(blobKey, ticket.BlobClaims{UserID: 1}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}

		ew := &epipeAfterHeaderWriter{ResponseRecorder: httptest.NewRecorder()}
		svc.Handler().ServeHTTP(ew, httptest.NewRequest(http.MethodGet, blobURL, nil))
		if ew.Code != http.StatusOK || ew.statusCalls != 1 {
			t.Fatalf("EPIPE after 200 produced code=%d WriteHeader calls=%d, want 200 / 1", ew.Code, ew.statusCalls)
		}
		if strings.Contains(ew.Body.String(), "internal server error") {
			t.Fatalf("http.Error wrote body after 200 OK: %q", ew.Body.String())
		}
	})

	t.Run("stage_preview_nil_backend_returns_404_not_panic", func(t *testing.T) {
		svc, err := NewService(Config{
			Signer: signer,
			Assets: &nilLibraryBackendResolver{},
		})
		if err != nil {
			t.Fatal(err)
		}
		prefix := "/media/v1/stage-previews/55/trailer/"
		tok, _, err := svc.MintAssetTicket(ticket.Claims{
			UserID: 1, SessionID: 1, AssetID: 55, LibraryID: 9, AllowedPrefix: prefix, FileSize: 100,
		}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, prefix+"content?ticket="+tok, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("stage preview nil backend status = %d, want 404", rec.Code)
		}
	})
}

type blockingRangeBlobStore struct {
	*blob.MemoryStore
	targetKey string
	started   chan struct{}
	release   chan struct{}
	reads     atomic.Int32
}

func (s *blockingRangeBlobStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	if key == s.targetKey {
		if s.reads.Add(1) == 1 {
			close(s.started)
		}
		select {
		case <-s.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.MemoryStore.OpenRange(ctx, key, offset, length)
}

func TestServePGSWindowPreExtractedBlobCoalescesConcurrentReads(t *testing.T) {
	ctx := context.Background()
	signer := newTestSigner(t)
	baseStore := blob.NewMemoryStore()

	supBytes := append([]byte("PG"), bytes.Repeat([]byte{0x5A}, 2048)...)
	supKey, _, err := baseStore.Put(ctx, bytes.NewReader(supBytes))
	if err != nil {
		t.Fatalf("put sup: %v", err)
	}
	manifest := subtitle.PGSWindowManifest{
		Version:    1,
		WindowMS:   60_000,
		DurationMS: 60_000,
		Windows: []subtitle.PGSWindowEntry{
			{Index: 0, StartMS: 0, EndMS: 60_000, ByteOffset: 0, ByteLength: int64(len(supBytes))},
		},
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	if err := blob.PutSidecar(ctx, baseStore, supKey, blob.SidecarPGSManifest, rawManifest); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}

	bStore := &blockingRangeBlobStore{
		MemoryStore: baseStore,
		targetKey:   supKey,
		started:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"bd/coalesce.mkv": []byte("mkv")})
	asset := AssetMeta{
		AssetID:       91,
		RelPath:       "bd/coalesce.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 1, Codec: "pgs", BlobKey: supKey}},
	}
	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: bStore,
		Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{91: asset}, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	tok, _, err := signer.Sign(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 91, MediaRevision: 1, AllowedPrefix: "/media/v1/assets/91/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	h := svc.Handler()
	winURL := "/media/v1/assets/91/sub/1/pgs/0.sup?ticket=" + tok

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, winURL, nil))
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), supBytes) {
				errs <- errors.New("unexpected PGS window response")
			}
		}()
	}
	allDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(allDone)
	}()
	select {
	case <-bStore.started:
	case <-allDone:
		close(errs)
		for e := range errs {
			t.Fatal(e)
		}
		t.Fatal("all requests completed without invoking OpenRange")
	case <-time.After(5 * time.Second):
		close(bStore.release)
		t.Fatal("timed out waiting for OpenRange")
	}
	time.Sleep(20 * time.Millisecond)
	close(bStore.release)
	<-allDone
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
	if got := bStore.reads.Load(); got != 1 {
		t.Fatalf("pre-extracted BlobStore OpenRange reads = %d across 6 concurrent viewers, want 1", got)
	}
}
