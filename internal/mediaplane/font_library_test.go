package mediaplane

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

func TestSharedFontLibraryPlanServeSubsetAndMaterialize(t *testing.T) {
	ctx := context.Background()
	fontDir := t.TempDir()

	// Create two valid SFNT fonts in the shared directory (including a nested subdir + CJK family name).
	notoBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK SC"},
		{platformID: 3, encodingID: 1, langID: 0x0804, nameID: 1, text: "思源黑体"},
	}, 1024)
	fangzhengBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "FZLanTingHei"},
		{platformID: 3, encodingID: 1, langID: 0x0804, nameID: 1, text: "方正兰亭黑"},
	}, 1024)
	embeddedNotoBytes := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Noto Sans CJK SC"},
	}, 2048)

	if err := os.MkdirAll(filepath.Join(fontDir, "cjk"), 0o755); err != nil {
		t.Fatalf("mkdir cjk: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fontDir, "cjk", "NotoSansCJK.ttf"), notoBytes, 0o644); err != nil {
		t.Fatalf("write NotoSansCJK.ttf: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fontDir, "FZLanTingHei.otf"), fangzhengBytes, 0o644); err != nil {
		t.Fatalf("write FZLanTingHei.otf: %v", err)
	}
	// Non-font file must be ignored.
	if err := os.WriteFile(filepath.Join(fontDir, "README.txt"), []byte("ignore me"), 0o644); err != nil {
		t.Fatalf("write README.txt: %v", err)
	}

	stubScanner := func(_ context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		raw := data
		if inFile != nil {
			var rErr error
			raw, rErr = io.ReadAll(inFile)
			if rErr != nil {
				return nil, false, rErr
			}
		}
		switch {
		case bytes.Equal(raw, notoBytes):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"noto sans cjk sc", "思源黑体"}}}, true, nil
		case bytes.Equal(raw, fangzhengBytes):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"fzlantinghei", "方正兰亭黑"}}}, true, nil
		case bytes.Equal(raw, embeddedNotoBytes):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"noto sans cjk sc"}}}, true, nil
		default:
			return nil, false, nil
		}
	}

	sharedLib, err := OpenSharedFontLibraryWithScanner(ctx, fontDir, stubScanner)
	if err != nil {
		t.Fatalf("OpenSharedFontLibraryWithScanner: %v", err)
	}
	defer func() { _ = sharedLib.Close() }()

	if sharedLib.Count() != 2 {
		t.Fatalf("sharedLib.Count() = %d, want 2", sharedLib.Count())
	}

	blobs := blob.NewMemoryStore()
	assScript := `[Script Info]
Title: Test Anime
[V4+ Styles]
Format: Name, Fontname, Fontsize
Style: Default,Noto Sans CJK SC,48
Style: Sign,方正兰亭黑,60
[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,你好世界
Dialogue: 0,0:00:04.00,0:00:06.00,Sign,,0,0,0,,测试字幕
`
	assBlobKey, _, err := blobs.Put(ctx, bytes.NewReader([]byte(assScript)))
	if err != nil {
		t.Fatalf("put ass blob: %v", err)
	}
	assSidecar, err := json.Marshal(subtitle.ASSFontAnalysis{
		ReferencedFonts: []string{"noto sans cjk sc", "方正兰亭黑"},
		Codepoints:      subtitle.CollectScriptCodepoints([]byte(assScript)),
	})
	if err != nil {
		t.Fatalf("marshal ass sidecar: %v", err)
	}
	if err := blob.PutSidecar(ctx, blobs, assBlobKey, blob.SidecarASSFonts, assSidecar); err != nil {
		t.Fatalf("PutSidecar ass: %v", err)
	}
	embFontKey, _, err := blobs.Put(ctx, bytes.NewReader(embeddedNotoBytes))
	if err != nil {
		t.Fatalf("put embedded font blob: %v", err)
	}

	// Asset 10: external ASS with ZERO embedded attachments -> both fonts must come from SharedFontLibrary.
	assetExternal := AssetMeta{
		AssetID:       10,
		RelPath:       "anime/ep01.mkv",
		MediaRevision: 1,
		Subtitles: []SubtitleMeta{
			{Index: 100, Codec: "ass", IsExternal: true, BlobKey: assBlobKey},
		},
	}
	// Asset 11: MKV with embedded Noto Sans CJK SC -> embedded Noto MUST take priority,
	// while 方正兰亭黑 falls back to SharedFontLibrary!
	assetMixed := AssetMeta{
		AssetID:       11,
		RelPath:       "anime/ep01.mkv",
		MediaRevision: 1,
		Subtitles: []SubtitleMeta{
			{Index: 2, Codec: "ass", BlobKey: assBlobKey},
		},
		Attachments: []AttachmentMeta{
			{Filename: "EmbeddedNoto.ttf", MimeType: "font/ttf", BlobKey: embFontKey},
		},
	}

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep01.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	resolver := &mapAssetResolver{
		assets: map[int64]AssetMeta{
			10: assetExternal,
			11: assetMixed,
		},
		backend: memBackend,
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
		Assets:       resolver,
		DerivedBlobs: blobs,
		SharedFonts:  sharedLib,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	svc.SetExternalFontNameScanner(stubScanner)

	var subsetCalls atomic.Int32
	svc.SetExternalFontSubsetter(func(_ context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
		subsetCalls.Add(1)
		if outputFormat != "woff2" || len(codepoints) == 0 || len(src) == 0 {
			t.Errorf("unexpected subsetter args: fmt=%q cps=%d src=%d", outputFormat, len(codepoints), len(src))
		}
		return []byte("wOF2-mini-subset"), "font/woff2", nil
	})

	tok10, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       10,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/10/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign asset 10: %v", err)
	}
	tok11, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       11,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/11/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign asset 11: %v", err)
	}

	// 1. External ASS gets both fonts from SharedFontLibrary.
	urls10 := svc.PlanSubtitleFontURLs(ctx, assetExternal, assetExternal.Subtitles[0], tok10)
	if len(urls10) != 2 {
		t.Fatalf("external ASS font URLs = %v, want 2 shared fonts", urls10)
	}
	for _, u := range urls10 {
		if !strings.Contains(u, "/fonts/"+SharedFontKeyPrefix) {
			t.Fatalf("expected shared font URL, got %q", u)
		}
	}

	// 2. Mixed MKV gets embedded Noto FIRST, then shared 方正兰亭黑 (NOT duplicate shared Noto).
	urls11 := svc.PlanSubtitleFontURLs(ctx, assetMixed, assetMixed.Subtitles[0], tok11)
	if len(urls11) != 2 {
		t.Fatalf("mixed ASS font URLs = %v, want 2 (1 embedded + 1 shared)", urls11)
	}
	if !strings.Contains(urls11[0], "/fonts/"+embFontKey) {
		t.Fatalf("urls11[0] = %q, want embedded font %s first", urls11[0], embFontKey)
	}
	if !strings.Contains(urls11[1], "/fonts/"+SharedFontKeyPrefix) {
		t.Fatalf("urls11[1] = %q, want shared fallback font second", urls11[1])
	}

	// 3. Serve shared font via HTTP: first request misses & subsets; second on ANOTHER asset
	//    with identical ASS codepoints hits L1/L2 cache with ZERO extra subsetter call!
	h := svc.Handler()
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, urls11[1], nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get("Content-Type") != "font/woff2" || rec1.Header().Get("X-Goby-Font-Subset") != "miss" {
		t.Fatalf("first shared font GET: status=%d ct=%q hdr=%q body=%q",
			rec1.Code, rec1.Header().Get("Content-Type"), rec1.Header().Get("X-Goby-Font-Subset"), rec1.Body.String())
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected strong ETag on subsetted shared font")
	}

	// Cross-asset cache hit on asset 10 for the exact same shared 方正兰亭黑 + codepoints!
	var asset10FZURL string
	sharedFZKey := strings.Split(strings.Split(urls11[1], "/fonts/")[1], "?")[0]
	for _, u := range urls10 {
		if strings.Contains(u, sharedFZKey) {
			asset10FZURL = u
			break
		}
	}
	if asset10FZURL == "" {
		t.Fatalf("asset 10 missing shared key %s in %v", sharedFZKey, urls10)
	}
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, asset10FZURL, nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Goby-Font-Subset") != "hit" {
		t.Fatalf("cross-asset shared font GET: status=%d hdr=%q", rec2.Code, rec2.Header().Get("X-Goby-Font-Subset"))
	}
	if subsetCalls.Load() != 1 {
		t.Fatalf("expected 1 subsetter call across cross-asset reuse, got %d", subsetCalls.Load())
	}

	// 4. 304 Not Modified on ETag match.
	req304 := httptest.NewRequest(http.MethodGet, asset10FZURL, nil)
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("shared font If-None-Match status = %d, want 304", rec304.Code)
	}

	// 5. Unknown shared key returns 404.
	badKey := SharedFontKeyPrefix + strings.Repeat("0", 64)
	badURL := buildSubtitleFontURL(10, 100, badKey, 0, tok10)
	rec404 := httptest.NewRecorder()
	h.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, badURL, nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unknown shared font key status = %d, want 404", rec404.Code)
	}

	// 6. MaterializeMatchedFonts for server-side burn-in copies only referenced fonts.
	burnDir := filepath.Join(t.TempDir(), "burn-fonts")
	n, err := sharedLib.MaterializeMatchedFonts(burnDir, []string{"方正兰亭黑"}, 0)
	if err != nil || n != 1 {
		t.Fatalf("MaterializeMatchedFonts = (%d, %v), want (1, nil)", n, err)
	}
	entries, err := os.ReadDir(burnDir)
	if err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".otf") {
		t.Fatalf("unexpected materialized burn fonts: %+v err=%v", entries, err)
	}

	// 7. Passthrough mode (no subsetter configured) serves raw shared font bytes with ETag + 304.
	svcPass, err := NewService(Config{
		Signer:      signer,
		Assets:      resolver,
		DerivedBlobs: blobs,
		SharedFonts: sharedLib,
	})
	if err != nil {
		t.Fatalf("NewService passthrough: %v", err)
	}
	hPass := svcPass.Handler()
	recP := httptest.NewRecorder()
	hPass.ServeHTTP(recP, httptest.NewRequest(http.MethodGet, asset10FZURL, nil))
	if recP.Code != http.StatusOK || recP.Header().Get("X-Goby-Font-Subset") != "passthrough" || !bytes.Equal(recP.Body.Bytes(), fangzhengBytes) {
		t.Fatalf("passthrough GET: status=%d hdr=%q len=%d want=%d",
			recP.Code, recP.Header().Get("X-Goby-Font-Subset"), recP.Body.Len(), len(fangzhengBytes))
	}
	reqP304 := httptest.NewRequest(http.MethodGet, asset10FZURL, nil)
	reqP304.Header.Set("If-None-Match", recP.Header().Get("ETag"))
	recP304 := httptest.NewRecorder()
	hPass.ServeHTTP(recP304, reqP304)
	if recP304.Code != http.StatusNotModified {
		t.Fatalf("passthrough 304 status = %d, want 304", recP304.Code)
	}
}

func TestSharedFontLibraryWithExternalHarfBuzzScanner(t *testing.T) {
	ctx := context.Background()
	fontDir := t.TempDir()
	// Write a non-Go-parseable dummy payload with .ttf extension to prove
	// OpenSharedFontLibraryWithScanner trusts the HarfBuzz scanner over Go SFNT.
	if err := os.WriteFile(filepath.Join(fontDir, "ExternalScanned.ttf"), []byte("FAKE-HARFBUZZ-FONT-DATA"), 0o600); err != nil {
		t.Fatalf("write dummy font: %v", err)
	}

	var calls atomic.Int32
	lib, err := OpenSharedFontLibraryWithScanner(ctx, fontDir, func(_ context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		if inFile == nil || data != nil {
			t.Errorf("expected zero-copy *os.File in shared font scan, got inFile=%v dataLen=%d", inFile, len(data))
		}
		if pos, serr := inFile.Seek(0, io.SeekCurrent); serr != nil || pos != 0 {
			t.Errorf("expected file descriptor rewound to offset 0, got pos=%d err=%v", pos, serr)
		}
		calls.Add(1)
		return []subtitle.FontFaceNames{
			{FaceIndex: 0, Names: []string{"harfbuzz family sc"}},
			{FaceIndex: 1, Names: []string{"harfbuzz family tc"}},
		}, true, nil
	})
	if err != nil {
		t.Fatalf("OpenSharedFontLibraryWithScanner: %v", err)
	}
	defer func() { _ = lib.Close() }()

	if calls.Load() != 1 {
		t.Fatalf("expected 1 external scanner call, got %d", calls.Load())
	}
	matches := lib.MatchReferencedFonts([]string{"@HarfBuzz Family TC"})
	if len(matches) != 1 || matches[0].FaceIndex != 1 {
		t.Fatalf("MatchReferencedFonts = %+v, want face 1", matches)
	}
	f, ent, err := lib.OpenFontFile(matches[0].Key)
	if err != nil {
		t.Fatalf("OpenFontFile: %v", err)
	}
	_ = f.Close()
	if ent.Filename != "ExternalScanned.ttf" {
		t.Fatalf("OpenFontFile entry filename = %q, want ExternalScanned.ttf", ent.Filename)
	}

	// Verify MatchedFontFilenames matches MaterializeMatchedFonts and hardlinks on same FS.
	expectedNames := lib.MatchedFontFilenames([]string{"HarfBuzz Family TC"}, 0)
	if len(expectedNames) != 1 || expectedNames[0] != matches[0].Key+".ttf" {
		t.Fatalf("MatchedFontFilenames = %v, want [%s.ttf]", expectedNames, matches[0].Key)
	}
	dstDir := filepath.Join(t.TempDir(), "hardlink-fonts")
	n, err := lib.MaterializeMatchedFonts(dstDir, []string{"HarfBuzz Family TC"}, 0)
	if err != nil || n != 1 {
		t.Fatalf("MaterializeMatchedFonts = (%d, %v), want (1, nil)", n, err)
	}
	srcInfo, err := os.Stat(filepath.Join(fontDir, "ExternalScanned.ttf"))
	if err != nil {
		t.Fatalf("stat src: %v", err)
	}
	dstInfo, err := os.Stat(filepath.Join(dstDir, expectedNames[0]))
	if err != nil {
		t.Fatalf("stat dst: %v", err)
	}
	if !os.SameFile(srcInfo, dstInfo) {
		t.Fatal("expected MaterializeMatchedFonts on same filesystem to create a zero-copy hardlink")
	}
}
