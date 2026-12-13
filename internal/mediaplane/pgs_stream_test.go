package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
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
		Blobs:  store,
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

	manifestURL := svc.PlanPGSManifestURL(77, asset.Subtitles[0], tok)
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
