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
	"sync/atomic"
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
		Signer: signer,
		DerivedBlobs: store,
		Assets: &mapAssetResolver{assets: map[int64]AssetMeta{77: asset}, backend: memBackend},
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
