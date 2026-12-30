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
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

type fontTestNameRec struct {
	platformID uint16
	encodingID uint16
	langID     uint16
	nameID     uint16
	text       string
}

func makeTestSFNT(recs []fontTestNameRec, padBytes int) []byte {
	var strBuf bytes.Buffer
	type encRec struct {
		p, e, l, n, ln, off uint16
	}
	var enc []encRec
	for _, r := range recs {
		off := uint16(strBuf.Len())
		u16 := utf16.Encode([]rune(r.text))
		raw := make([]byte, len(u16)*2)
		for i, v := range u16 {
			binary.BigEndian.PutUint16(raw[i*2:i*2+2], v)
		}
		strBuf.Write(raw)
		enc = append(enc, encRec{r.platformID, r.encodingID, r.langID, r.nameID, uint16(len(raw)), off})
	}
	var nameTbl bytes.Buffer
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(0))
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(len(enc)))
	_ = binary.Write(&nameTbl, binary.BigEndian, uint16(6+len(enc)*12))
	for _, r := range enc {
		_ = binary.Write(&nameTbl, binary.BigEndian, r.p)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.e)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.l)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.n)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.ln)
		_ = binary.Write(&nameTbl, binary.BigEndian, r.off)
	}
	nameTbl.Write(strBuf.Bytes())

	var sfnt bytes.Buffer
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(0x00010000))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(1))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(16))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(0))
	_ = binary.Write(&sfnt, binary.BigEndian, uint16(0))
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(0x6E616D65)) // "name"
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(0))
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(28))
	_ = binary.Write(&sfnt, binary.BigEndian, uint32(nameTbl.Len()))
	sfnt.Write(nameTbl.Bytes())
	if padBytes > 0 {
		sfnt.Write(make([]byte, padBytes))
	}
	return sfnt.Bytes()
}

func makeTestTTC(faces [][]fontTestNameRec, padBytes int) []byte {
	n := uint32(len(faces))
	var out bytes.Buffer
	out.Write(make([]byte, 12+int(n)*4))
	offsets := make([]uint32, n)
	for i, recs := range faces {
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
		faceOff := uint32(out.Len())
		offsets[i] = faceOff
		sfnt := makeTestSFNT(recs, 0)
		rel := binary.BigEndian.Uint32(sfnt[20:24])
		binary.BigEndian.PutUint32(sfnt[20:24], faceOff+rel)
		out.Write(sfnt)
	}
	if padBytes > 0 {
		out.Write(make([]byte, padBytes))
	}
	buf := out.Bytes()
	binary.BigEndian.PutUint32(buf[0:4], 0x74746366) // "ttcf"
	binary.BigEndian.PutUint32(buf[4:8], 0x00010000)
	binary.BigEndian.PutUint32(buf[8:12], n)
	for i, off := range offsets {
		binary.BigEndian.PutUint32(buf[12+i*4:16+i*4], off)
	}
	return buf
}

func TestPlanAndServeSubtitleFontSubsetCachingAndFallback(t *testing.T) {
	ctx := context.Background()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	store := blob.NewMemoryStore()

	assCHS := `[V4+ Styles]
Format: Name, Fontname
Style: Default,方正兰亭黑_GBK
Style: Sign,Noto Sans CJK SC
[Events]
Format: Style, Text
Dialogue: Default,简体中文字幕
Dialogue: Sign,看板文字
`
	assBlobKey, _, err := store.Put(ctx, strings.NewReader(assCHS))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	// Precomputed Rust extract_subs .ass-fonts.json sidecar.
	assSidecar, err := json.Marshal(subtitle.ASSFontAnalysis{
		ReferencedFonts: []string{"noto sans cjk sc", "方正兰亭黑_gbk"},
		Codepoints:      subtitle.CollectScriptCodepoints([]byte(assCHS)),
	})
	if err != nil {
		t.Fatalf("marshal ass sidecar: %v", err)
	}
	if err := blob.PutSidecar(ctx, store, assBlobKey, blob.SidecarASSFonts, assSidecar); err != nil {
		t.Fatalf("PutSidecar ass: %v", err)
	}

	fontSCBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0804, nameID: 1, text: "方正兰亭黑_GBK"},
	}, 4096)
	fontSCKey, _, err := store.Put(ctx, bytes.NewReader(fontSCBytes))
	if err != nil {
		t.Fatalf("put fontSC: %v", err)
	}

	fontJPBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0411, nameID: 1, text: "小塚ゴシック Pr6N"},
	}, 4096)
	fontJPKey, _, err := store.Put(ctx, bytes.NewReader(fontJPBytes))
	if err != nil {
		t.Fatalf("put fontJP: %v", err)
	}

	fontTTCBytes := makeTestTTC([][]fontTestNameRec{
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK JP"}},
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK TC"}},
		{{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK SC"}},
	}, 4096)
	fontTTCKey, _, err := store.Put(ctx, bytes.NewReader(fontTTCBytes))
	if err != nil {
		t.Fatalf("put fontTTC: %v", err)
	}

	unrelatedKey, _, err := store.Put(ctx, strings.NewReader("not-attached-to-asset"))
	if err != nil {
		t.Fatalf("put unrelated: %v", err)
	}

	asset := AssetMeta{
		AssetID:       42,
		RelPath:       "anime/ep01.mkv",
		MediaRevision: 1,
		Subtitles: []SubtitleMeta{
			{Index: 2, Codec: "ass", Language: "zh", BlobKey: assBlobKey},
			{Index: 3, Codec: "srt", Language: "en"},
		},
		Attachments: []AttachmentMeta{
			{Filename: "FZLTHJW.TTF", MimeType: "font/ttf", BlobKey: fontSCKey},
			{Filename: "KozGoPr6N.otf", MimeType: "font/otf", BlobKey: fontJPKey},
			{Filename: "NotoSansCJK.ttc", MimeType: "application/x-truetype-font", BlobKey: fontTTCKey},
		},
	}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{
		"anime/ep01.mkv": []byte("stub"),
	})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	resolver := &mapAssetResolver{
		assets:  map[int64]AssetMeta{42: asset},
		backend: memBackend,
	}
	svc, err := NewService(Config{
		Signer:       signer,
		Assets:       resolver,
		DerivedBlobs: store,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetExternalFontNameScanner(func(_ context.Context, _ *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		switch {
		case bytes.Equal(data, fontSCBytes):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"方正兰亭黑_gbk"}}}, true, nil
		case bytes.Equal(data, fontJPBytes):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"小塚ゴシック pr6n"}}}, true, nil
		case bytes.Equal(data, fontTTCBytes):
			return []subtitle.FontFaceNames{
				{FaceIndex: 0, Names: []string{"noto sans cjk jp"}},
				{FaceIndex: 1, Names: []string{"noto sans cjk tc"}},
				{FaceIndex: 2, Names: []string{"noto sans cjk sc"}},
			}, true, nil
		default:
			return nil, false, nil
		}
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       42,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/42/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	// 1. PlanSubtitleFontURLs selects ONLY fontSC (face 0) + fontTTC (face=2), dropping unreferenced fontJP.
	planned := svc.PlanSubtitleFontURLs(ctx, asset, asset.Subtitles[0], tok)
	if len(planned) != 2 {
		t.Fatalf("planned font URLs = %#v, want 2 (SC + TTC face 2)", planned)
	}
	if !strings.Contains(planned[0], "/sub/2/fonts/"+fontSCKey+"?") {
		t.Fatalf("planned[0] = %q, want fontSC subset URL", planned[0])
	}
	if !strings.Contains(planned[1], "/sub/2/fonts/"+fontTTCKey+"?face=2&") {
		t.Fatalf("planned[1] = %q, want fontTTC face=2 subset URL", planned[1])
	}
	// Non-ASS tracks return nil.
	if srtURLs := svc.PlanSubtitleFontURLs(ctx, asset, asset.Subtitles[1], tok); len(srtURLs) != 0 {
		t.Fatalf("expected no font URLs for SRT track, got %v", srtURLs)
	}

	// 2. Wire stub subsetter and verify cold miss -> L1 hit -> 304 -> L2 hit -> singleflight.
	var calls atomic.Int32
	fakeWOFF2 := append([]byte("wOF2"), bytes.Repeat([]byte{0x42}, 128)...)
	svc.SetExternalFontSubsetter(func(_ context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
		calls.Add(1)
		if outputFormat != "woff2" {
			t.Errorf("outputFormat = %q, want woff2", outputFormat)
		}
		if !slices.Contains(codepoints, uint32('简')) || !slices.Contains(codepoints, uint32('看')) {
			t.Errorf("expected CJK dialogue codepoints in subset request")
		}
		if len(src) < 100 {
			t.Errorf("unexpectedly small input font len=%d", len(src))
		}
		// Encode faceIndex into payload byte so we can assert TTC face forwarding.
		out := append([]byte(nil), fakeWOFF2...)
		out[4] = byte(faceIndex)
		return out, "font/woff2", nil
	})

	handler := svc.Handler()

	// Cold miss on TTC face=2.
	rec1 := httptest.NewRecorder()
	handler.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, planned[1], nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("GET cold subset status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if got := rec1.Header().Get("Content-Type"); got != "font/woff2" {
		t.Fatalf("Content-Type = %q, want font/woff2", got)
	}
	if got := rec1.Header().Get("X-Goby-Font-Subset"); got != "miss" {
		t.Fatalf("X-Goby-Font-Subset = %q, want miss", got)
	}
	if rec1.Body.Bytes()[4] != 2 {
		t.Fatalf("expected faceIndex=2 forwarded to subsetter, got %d", rec1.Body.Bytes()[4])
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatalf("missing ETag header")
	}
	if calls.Load() != 1 {
		t.Fatalf("subsetter calls = %d, want 1", calls.Load())
	}

	// L1 cache hit.
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, planned[1], nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Goby-Font-Subset") != "hit" {
		t.Fatalf("L1 hit status=%d header=%q", rec2.Code, rec2.Header().Get("X-Goby-Font-Subset"))
	}
	if calls.Load() != 1 {
		t.Fatalf("expected L1 hit with 0 new subsetter calls, got %d", calls.Load())
	}

	// Conditional 304.
	req304 := httptest.NewRequest(http.MethodGet, planned[1], nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	handler.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status = %d, want 304", rec304.Code)
	}

	// Unified cache check: subset bytes live solely in imageL2 (no redundant fallback RAM copy).
	if st := svc.imageL2.Stats(); st.Entries < 1 {
		t.Fatalf("expected unified imageL2 cache to hold font subset, stats=%+v", st)
	}

	// Subsequent request hits unified cache with 0 new subsetter calls.
	recL2 := httptest.NewRecorder()
	handler.ServeHTTP(recL2, httptest.NewRequest(http.MethodGet, planned[1], nil))
	if recL2.Code != http.StatusOK || recL2.Header().Get("X-Goby-Font-Subset") != "hit" {
		t.Fatalf("unified cache hit status=%d header=%q", recL2.Code, recL2.Header().Get("X-Goby-Font-Subset"))
	}
	if calls.Load() != 1 {
		t.Fatalf("expected unified cache hit with 0 new subsetter calls, got %d", calls.Load())
	}

	// 3. Singleflight coalescing under concurrent cold requests on fontSC.
	gate := make(chan struct{})
	var scCalls atomic.Int32
	svc.SetExternalFontSubsetter(func(_ context.Context, _ []byte, _ uint32, _ []uint32, _ string) ([]byte, string, error) {
		scCalls.Add(1)
		<-gate
		return fakeWOFF2, "font/woff2", nil
	})
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRecorder()
			handler.ServeHTTP(r, httptest.NewRequest(http.MethodGet, planned[0], nil))
			if r.Code != http.StatusOK {
				t.Errorf("concurrent GET status=%d", r.Code)
			}
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	if scCalls.Load() != 1 {
		t.Fatalf("expected singleflight to coalesce 6 concurrent requests into 1 call, got %d", scCalls.Load())
	}

	// 4. Transparent passthrough when subsetter errors.
	svc.SetExternalFontSubsetter(func(_ context.Context, _ []byte, _ uint32, _ []uint32, _ string) ([]byte, string, error) {
		return nil, "", errors.New("corrupt font table")
	})
	jpURL := buildSubtitleFontURL(42, 2, fontJPKey, 0, tok)
	recFallback := httptest.NewRecorder()
	handler.ServeHTTP(recFallback, httptest.NewRequest(http.MethodGet, jpURL, nil))
	if recFallback.Code != http.StatusOK {
		t.Fatalf("fallback status=%d, want 200", recFallback.Code)
	}
	if recFallback.Header().Get("X-Goby-Font-Subset") != "passthrough" {
		t.Fatalf("fallback header=%q, want passthrough", recFallback.Header().Get("X-Goby-Font-Subset"))
	}
	if !bytes.Equal(recFallback.Body.Bytes(), fontJPBytes) {
		t.Fatalf("fallback body len=%d, want exact original font bytes len=%d", recFallback.Body.Len(), len(fontJPBytes))
	}

	// 5. Security invariant: unrelated blobKey not attached to asset returns 404.
	badURL := buildSubtitleFontURL(42, 2, unrelatedKey, 0, tok)
	rec404 := httptest.NewRecorder()
	handler.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, badURL, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unrelated blob status=%d, want 404", rec404.Code)
	}
}

type trackingFontBlobStore struct {
	*blob.LocalCAS
	assKey  string
	assGets atomic.Int32
}

func (s *trackingFontBlobStore) Get(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	if key == s.assKey {
		s.assGets.Add(1)
	}
	return s.LocalCAS.Get(ctx, key)
}

func TestASSPrecomputedSidecarAndZeroCopyFileHooks(t *testing.T) {
	ctx := context.Background()
	cas, err := blob.NewLocalCAS(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocalCAS: %v", err)
	}

	assScript := "[V4+ Styles]\nFormat: Name, Fontname\nStyle: Default,MyCustomFont\n[Events]\nFormat: Style, Text\nDialogue: Default,预计算字幕\n"
	assKey, _, err := cas.Put(ctx, strings.NewReader(assScript))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	precomputed := subtitle.ASSFontAnalysis{
		ReferencedFonts: []string{"mycustomfont"},
		Codepoints:      subtitle.CollectScriptCodepoints([]byte(assScript)),
	}
	// Omit CodepointsHash to verify mediaplane backfills it deterministically.
	precomputed.CodepointsHash = ""
	rawSidecar, err := json.Marshal(precomputed)
	if err != nil {
		t.Fatalf("marshal ass sidecar: %v", err)
	}
	if err := blob.PutSidecar(ctx, cas, assKey, blob.SidecarASSFonts, rawSidecar); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}

	fontBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "MyCustomFont"},
	}, 4096)
	fontKey, _, err := cas.Put(ctx, bytes.NewReader(fontBytes))
	if err != nil {
		t.Fatalf("put font: %v", err)
	}

	store := &trackingFontBlobStore{LocalCAS: cas, assKey: assKey}
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep2.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := AssetMeta{
		AssetID:       55,
		RelPath:       "anime/ep2.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 2, Codec: "ass", Language: "zh", BlobKey: assKey}},
		Attachments:   []AttachmentMeta{{Filename: "custom.ttf", MimeType: "font/ttf", BlobKey: fontKey}},
	}
	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: store,
		Assets:       &mapAssetResolver{assets: map[int64]AssetMeta{55: asset}, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	var scannerFileCalls atomic.Int32
	svc.SetExternalFontNameScanner(func(_ context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		if inFile == nil || data != nil {
			t.Errorf("expected zero-copy *os.File scanner invocation, got inFile=%v dataLen=%d", inFile, len(data))
		}
		scannerFileCalls.Add(1)
		return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"mycustomfont"}}}, true, nil
	})

	var subsetFileCalls atomic.Int32
	fakeWOFF2 := append([]byte("wOF2"), bytes.Repeat([]byte{0x42}, 64)...)
	svc.SetExternalFontFileSubsetter(func(_ context.Context, inFile *os.File, faceIdx uint32, cps []uint32, fmtStr string) ([]byte, string, error) {
		if inFile == nil {
			t.Errorf("expected non-nil *os.File for zero-copy file subsetter")
		}
		if !slices.Contains(cps, uint32('预')) {
			t.Errorf("expected precomputed CJK codepoint '预' in codepoints")
		}
		subsetFileCalls.Add(1)
		return fakeWOFF2, "font/woff2", nil
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       55,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/55/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	urls := svc.PlanSubtitleFontURLs(ctx, asset, asset.Subtitles[0], tok)
	if len(urls) != 1 {
		t.Fatalf("PlanSubtitleFontURLs = %v, want 1", urls)
	}
	if store.assGets.Load() != 0 {
		t.Fatalf("expected 0 full .ass blob reads when sidecar is present, got %d", store.assGets.Load())
	}
	if scannerFileCalls.Load() != 1 {
		t.Fatalf("expected 1 zero-copy *os.File name scanner call, got %d", scannerFileCalls.Load())
	}

	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if rec.Code != http.StatusOK || rec.Header().Get("X-Goby-Font-Subset") != "miss" {
		t.Fatalf("ServeSubtitleFont status=%d hdr=%q", rec.Code, rec.Header().Get("X-Goby-Font-Subset"))
	}
	if subsetFileCalls.Load() != 1 {
		t.Fatalf("expected 1 zero-copy *os.File subsetter call, got %d", subsetFileCalls.Load())
	}
	if store.assGets.Load() != 0 {
		t.Fatalf("expected 0 full .ass reads even after ServeSubtitleFont, got %d", store.assGets.Load())
	}
}

func TestServeSubtitleFontCachesDeterministicPassthroughs(t *testing.T) {
	ctx := context.Background()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	store := blob.NewMemoryStore()

	assScript := "[Events]\nDialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,,Hello\n"
	assKey, _, err := store.Put(ctx, strings.NewReader(assScript))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}

	woff2Orig := append([]byte("wOF2"), bytes.Repeat([]byte{0x11}, 512)...)
	woff2Key, _, err := store.Put(ctx, bytes.NewReader(woff2Orig))
	if err != nil {
		t.Fatalf("put woff2: %v", err)
	}

	smallTTF := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "TinyFont"},
	}, 64)
	smallTTFKey, _, err := store.Put(ctx, bytes.NewReader(smallTTF))
	if err != nil {
		t.Fatalf("put smallTTF: %v", err)
	}

	memBackend, _ := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep3.mkv": []byte("mkv")})
	asset := AssetMeta{
		AssetID:       77,
		RelPath:       "anime/ep3.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 2, Codec: "ass", Language: "en", BlobKey: assKey}},
		Attachments: []AttachmentMeta{
			{Filename: "Already.woff2", MimeType: "font/woff2", BlobKey: woff2Key},
			{Filename: "Tiny.ttf", MimeType: "font/ttf", BlobKey: smallTTFKey},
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

	var subsetCalls atomic.Int32
	svc.SetExternalFontSubsetter(func(_ context.Context, src []byte, _ uint32, _ []uint32, _ string) ([]byte, string, error) {
		subsetCalls.Add(1)
		// Return a subset larger than or equal to original to trigger deterministic passthrough caching.
		return append([]byte("wOF2"), make([]byte, len(src)+16)...), "font/woff2", nil
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID: 1, SessionID: 1, AssetID: 77, MediaRevision: 1, AllowedPrefix: "/media/v1/assets/77/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	h := svc.Handler()

	// 1. Already-WOFF2 font: never invokes subsetter and caches passthrough decision.
	woff2URL := buildSubtitleFontURL(77, 2, woff2Key, 0, tok)
	for range 3 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, woff2URL, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Goby-Font-Subset") != "passthrough" || !bytes.Equal(rec.Body.Bytes(), woff2Orig) {
			t.Fatalf("woff2 passthrough status=%d hdr=%q len=%d", rec.Code, rec.Header().Get("X-Goby-Font-Subset"), rec.Body.Len())
		}
	}
	if subsetCalls.Load() != 0 {
		t.Fatalf("already-WOFF2 invoked subsetter %d times, want 0", subsetCalls.Load())
	}

	// 2. subset >= orig: invokes subsetter ONCE, then caches passthrough for subsequent requests.
	tinyURL := buildSubtitleFontURL(77, 2, smallTTFKey, 0, tok)
	for range 4 {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tinyURL, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Goby-Font-Subset") != "passthrough" || !bytes.Equal(rec.Body.Bytes(), smallTTF) {
			t.Fatalf("tiny passthrough status=%d hdr=%q len=%d", rec.Code, rec.Header().Get("X-Goby-Font-Subset"), rec.Body.Len())
		}
	}
	if subsetCalls.Load() != 1 {
		t.Fatalf("subset>=orig invoked subsetter %d times across 4 requests, want 1", subsetCalls.Load())
	}
}

func TestPlanSubtitleFontURLsParallelColdScanBoundedConcurrencyAndOrder(t *testing.T) {
	ctx := context.Background()
	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	store := blob.NewMemoryStore()

	assKey, _, err := store.Put(ctx, strings.NewReader("[Script Info]\nTitle: ParallelFonts\n"))
	if err != nil {
		t.Fatalf("put ass: %v", err)
	}
	referenced := []string{"Font0", "Font1", "Font2", "Font3", "Font4", "Font5"}
	sidecar, _ := json.Marshal(subtitle.ASSFontAnalysis{
		ReferencedFonts: referenced,
		Codepoints:      []uint32{'A', 'B'},
	})
	if err := blob.PutSidecar(ctx, store, assKey, blob.SidecarASSFonts, sidecar); err != nil {
		t.Fatalf("PutSidecar: %v", err)
	}

	attachments := make([]AttachmentMeta, len(referenced))
	keys := make([]string, len(referenced))
	for i, name := range referenced {
		// Encode the font name inside the raw bytes so our mock scanner returns the matching face.
		raw := append([]byte{0x00, 0x01, 0x00, 0x00}, []byte(name)...)
		k, _, perr := store.Put(ctx, bytes.NewReader(raw))
		if perr != nil {
			t.Fatalf("put font %d: %v", i, perr)
		}
		keys[i] = k
		attachments[i] = AttachmentMeta{
			Filename: name + ".ttf",
			MimeType: "font/ttf",
			BlobKey:  k,
		}
	}

	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: store,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	var (
		inFlight atomic.Int32
		maxConc  atomic.Int32
	)
	reachedParallel := make(chan struct{})
	var parallelOnce sync.Once
	svc.SetExternalFontNameScanner(func(_ context.Context, _ *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			prev := maxConc.Load()
			if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= 2 {
			parallelOnce.Do(func() { close(reachedParallel) })
		}
		select {
		case <-reachedParallel:
		case <-time.After(25 * time.Millisecond):
		}
		name := string(data[4:])
		return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{name}}}, true, nil
	})

	asset := AssetMeta{
		AssetID:       88,
		MediaRevision: 1,
		Attachments:   attachments,
	}
	sub := SubtitleMeta{Index: 3, Codec: "ass", BlobKey: assKey}
	urls := svc.PlanSubtitleFontURLs(ctx, asset, sub, "test-ticket")

	if len(urls) != len(keys) {
		t.Fatalf("PlanSubtitleFontURLs returned %d URLs, want %d: %v", len(urls), len(keys), urls)
	}
	for i, k := range keys {
		wantPrefix := "/media/v1/assets/88/sub/3/fonts/" + k + "?"
		if !strings.HasPrefix(urls[i], wantPrefix) {
			t.Fatalf("url[%d] = %q, want prefix %q (original attachment order must be preserved)", i, urls[i], wantPrefix)
		}
	}
	if peak := maxConc.Load(); peak < 2 || peak > 4 {
		t.Fatalf("cold font name scan peak concurrency = %d, want in [2, 4]", peak)
	}
}

func TestServeSubtitleFontCachesLiveMKVASSAnalysis(t *testing.T) {
	ctx := context.Background()
	mkvBytes := makeStubMediaBytes("LIVE-ASS-CACHE-", 2048)
	mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep05.mkv": mkvBytes})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	defer mem.Close()

	store := blob.NewMemoryStore()
	var fontKeys []string
	var attachments []AttachmentMeta
	for i := range 4 {
		raw := makeTestSFNT([]fontTestNameRec{
			{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "LiveFont" + string(rune('A'+i))},
		}, 4096)
		k, _, perr := store.Put(ctx, bytes.NewReader(raw))
		if perr != nil {
			t.Fatalf("put font %d: %v", i, perr)
		}
		fontKeys = append(fontKeys, k)
		attachments = append(attachments, AttachmentMeta{
			Filename: "LiveFont" + string(rune('A'+i)) + ".ttf",
			MimeType: "font/ttf",
			BlobKey:  k,
		})
	}

	assBody := "[Script Info]\nScriptType: v4.00+\n[Events]\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,缓存实时字幕\n"
	fixture := &stubRemuxFixture{
		Index: &RemuxIndex{
			Container:        "mkv",
			DurationMS:       8000,
			GridMS:           4000,
			VideoStreamIndex: 0,
			VideoTrack:       &RemuxVideoTrack{StreamIndex: 0, Codec: "h264", Width: 1280, Height: 720},
			SubtitleTracks:   []RemuxSubtitleTrack{{StreamIndex: 2, Codec: "ass", IsText: true, Language: "chi"}},
			Segments:         []RemuxSegmentEntry{{Index: 0, StartMS: 0, EndMS: 4000}},
		},
		TextSubs: map[int]map[string][]byte{
			2: {"ass": []byte(assBody)},
		},
	}
	counting := &countingSubExtractRemuxEngine{RemuxEngine: newFixedStubRemuxEngine(fixture)}
	asset := AssetMeta{
		AssetID:       708,
		LibraryID:     1,
		RelPath:       "anime/ep05.mkv",
		Container:     "mkv",
		FileSize:      int64(len(mkvBytes)),
		DurationMS:    8000,
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 2, Codec: "ass", Language: "chi"}}, // BlobKey intentionally empty (live MKV ASS)
		Attachments:   attachments,
	}
	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:       signer,
		DerivedBlobs: store,
		RemuxEngine:  counting,
		Assets:       &mapAssetResolver{backend: mem, assets: map[int64]AssetMeta{708: asset}},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	fakeWOFF2 := append([]byte("wOF2"), bytes.Repeat([]byte{0x33}, 64)...)
	svc.SetExternalFontSubsetter(func(_ context.Context, _ []byte, _ uint32, cps []uint32, _ string) ([]byte, string, error) {
		if !slices.Contains(cps, uint32('缓')) {
			t.Errorf("expected CJK codepoint from live MKV ASS")
		}
		return fakeWOFF2, "font/woff2", nil
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       708,
		MediaRevision: 1,
		AllowedPrefix: "/media/v1/assets/708/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	h := svc.Handler()
	// Request first 2 fonts concurrently and remaining 2 sequentially; live ASS must be analyzed once.
	var wg sync.WaitGroup
	for _, fk := range fontKeys[:2] {
		wg.Add(1)
		go func(k string) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, buildSubtitleFontURL(708, 2, k, 0, tok), nil))
			if rec.Code != http.StatusOK || rec.Header().Get("X-Goby-Font-Subset") != "miss" {
				t.Errorf("font %s status=%d hdr=%q", k, rec.Code, rec.Header().Get("X-Goby-Font-Subset"))
			}
		}(fk)
	}
	wg.Wait()

	if _, ok := svc.fonts.getASS("live:708:1:2"); !ok {
		t.Fatal("expected live MKV ASS analysis cached under key live:708:1:2")
	}
	// Evict raw subtitle from segcache/imageL2 to prove subsequent fonts hit assCache directly with 0 re-extracts.
	_ = svc.segments.DeletePrefix(ctx, 708, 1)
	_ = svc.imageL2.DeletePrefix(ctx, 708, 1)

	for _, fk := range fontKeys[2:] {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, buildSubtitleFontURL(708, 2, fk, 0, tok), nil))
		if rec.Code != http.StatusOK || rec.Header().Get("X-Goby-Font-Subset") != "miss" {
			t.Fatalf("font %s after segcache eviction: status=%d hdr=%q", fk, rec.Code, rec.Header().Get("X-Goby-Font-Subset"))
		}
	}
	if counting.calls != 1 {
		t.Fatalf("ExtractTextSubtitles calls across 4 live-ASS font requests = %d, want 1", counting.calls)
	}
}
