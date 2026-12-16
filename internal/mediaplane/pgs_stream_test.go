package mediaplane

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/subtitle"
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
	precomputed, err := subtitle.BuildPGSWindowManifest(supBytes, subtitle.DefaultPGSWindowMS)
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
}

func TestServeLiveMKVPGSManifestAndWindowsWithoutBlob(t *testing.T) {
	mkvBytes, builtIdx := buildSyntheticLivePGSMKVForService(t)
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"BluRay/Movie.mkv": mkvBytes,
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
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
		IndexBuilder: &staticIndexBuilder{blobs: map[string]*cmaftest.BuiltIndex{"BluRay/Movie.mkv": builtIdx}},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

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

func buildSyntheticLivePGSMKVForService(t *testing.T) ([]byte, *cmaftest.BuiltIndex) {
	t.Helper()
	ebmlVINT := func(v uint64) []byte {
		switch {
		case v < 0x7F:
			return []byte{byte(0x80 | v)}
		case v < 0x3FFF:
			return []byte{byte(0x40 | (v >> 8)), byte(v)}
		default:
			return []byte{byte(0x20 | (v >> 16)), byte(v >> 8), byte(v)}
		}
	}
	ebmlID := func(id uint32) []byte {
		switch {
		case id <= 0xFF:
			return []byte{byte(id)}
		case id <= 0xFFFF:
			return []byte{byte(id >> 8), byte(id)}
		case id <= 0xFFFFFF:
			return []byte{byte(id >> 16), byte(id >> 8), byte(id)}
		default:
			return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
		}
	}
	ebmlElem := func(id uint32, body []byte) []byte {
		var b bytes.Buffer
		b.Write(ebmlID(id))
		b.Write(ebmlVINT(uint64(len(body))))
		b.Write(body)
		return b.Bytes()
	}
	ebmlUint := func(id uint32, v uint64) []byte {
		var tmp [8]byte
		binary.BigEndian.PutUint64(tmp[:], v)
		start := 7
		for start > 0 && tmp[start-1] != 0 {
			start--
		}
		for i := 0; i < 8; i++ {
			if tmp[i] != 0 {
				start = i
				break
			}
		}
		return ebmlElem(id, tmp[start:])
	}
	simpleBlock := func(trackNum uint64, relTS int16, payload []byte) []byte {
		var b bytes.Buffer
		b.Write(ebmlVINT(trackNum))
		var hdr [3]byte
		binary.BigEndian.PutUint16(hdr[0:2], uint16(relTS))
		hdr[2] = 0x80
		b.Write(hdr[:])
		b.Write(payload)
		return ebmlElem(0xA3, b.Bytes())
	}
	pgsPCS := func(state, objs byte) []byte {
		p := make([]byte, 14)
		p[0] = 0x16
		binary.BigEndian.PutUint16(p[1:3], 11)
		binary.BigEndian.PutUint16(p[3:5], 1920)
		binary.BigEndian.PutUint16(p[5:7], 1080)
		p[10] = state
		p[13] = objs
		return append(p, 0x80, 0x00, 0x00)
	}

	info := ebmlElem(0x1549A966, ebmlUint(0x2AD7B1, 1_000_000))
	vTrack := ebmlElem(0xAE, bytes.Join([][]byte{ebmlUint(0xD7, 1), ebmlUint(0x83, 1), ebmlElem(0x86, []byte("V_MPEG4/ISO/AVC"))}, nil))
	sTrack := ebmlElem(0xAE, bytes.Join([][]byte{ebmlUint(0xD7, 3), ebmlUint(0x83, 17), ebmlElem(0x86, []byte("S_HDMV/PGS"))}, nil))
	tracks := ebmlElem(0x1654AE6B, append(vTrack, sTrack...))

	ebmlHdr := ebmlElem(0x1A45DFA3, ebmlElem(0x4282, []byte("matroska")))
	segUnk := []byte{0x18, 0x53, 0x80, 0x67, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	rawHeader := bytes.Join([][]byte{ebmlHdr, segUnk, info, tracks}, nil)

	c0 := ebmlElem(0x1F43B675, bytes.Join([][]byte{
		ebmlUint(0xE7, 0),
		simpleBlock(1, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x65}),
		simpleBlock(3, 5000, pgsPCS(0x80, 1)),
		simpleBlock(3, 10000, pgsPCS(0x80, 0)),
	}, nil))
	c1 := ebmlElem(0x1F43B675, bytes.Join([][]byte{
		ebmlUint(0xE7, 120_000),
		simpleBlock(1, 0, []byte{0x00, 0x00, 0x00, 0x01, 0x65}),
	}, nil))

	var fileBuf bytes.Buffer
	fileBuf.Write(rawHeader)
	segDataOff := int64(len(ebmlHdr) + len(segUnk))
	off0 := int64(fileBuf.Len())
	fileBuf.Write(c0)
	off1 := int64(fileBuf.Len())
	fileBuf.Write(c1)
	segEnd := int64(fileBuf.Len())

	cues := []cmaftest.MKVCueEntry{
		{CueTime: 0, TimeMS: 0, ClusterOffset: off0},
		{CueTime: 120_000, TimeMS: 120_000, ClusterOffset: off1},
	}
	vCfg := cmaf.TrackConfig{
		TrackID:       1,
		Codec:         cmaf.CodecH264,
		Timescale:     1000,
		Duration:      180_000,
		Language:      "und",
		Width:         1920,
		Height:        1080,
		CodecConfig:   []byte{0x01, 0x64, 0x00, 0x28, 0xFF, 0xE1, 0x00, 0x04, 0x67, 0x64, 0x00, 0x28, 0x01, 0x00, 0x02, 0x68, 0xEE},
		NALLengthSize: 4,
	}
	built := &cmaftest.BuiltIndex{
		Container:     "mkv",
		DurationMS:    180_000,
		VideoTrack:    &vCfg,
		VideoTrackIdx: 0,
		SubtitleTracks: []cmaf.SubtitleTrack{
			{ContainerTrackIndex: 1, TrackNumber: 3, CodecID: "S_HDMV/PGS"},
		},
		Keyframes: cmaftest.BuildMKVKeyframes(1000, 1_000_000, cues),
		MKV: &cmaftest.MKVIndexData{
			FileSize:       segEnd,
			SegDataOffset:  segDataOff,
			SegEndOffset:   segEnd,
			TimestampScale: 1_000_000,
			Video:          &cmaftest.MKVTrackInfo{TrackNumber: 1},
			RawHeader:      cmaftest.BuildMKVRawHeader(ebmlHdr, info, tracks),
			Cues:           cues,
		},
	}
	return fileBuf.Bytes(), built
}
