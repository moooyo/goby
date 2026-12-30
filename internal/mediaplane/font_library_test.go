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

func TestSharedFontLibraryIndexCacheWarmAndIncremental(t *testing.T) {
	ctx := context.Background()
	fontDir := t.TempDir()
	cachePath := filepath.Join(t.TempDir(), "cache", "shared-fonts.json")

	fontA := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Alpha Sans"},
	}, 512)
	fontB := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Beta Serif"},
	}, 512)
	fontBUpdated := makeTestSFNT([]fontTestNameRec{
		{platformID: 3, encodingID: 1, langID: 0x0409, nameID: 1, text: "Beta Serif Pro"},
	}, 768)

	pathA := filepath.Join(fontDir, "Alpha.ttf")
	pathB := filepath.Join(fontDir, "Beta.otf")
	if err := os.WriteFile(pathA, fontA, 0o644); err != nil {
		t.Fatalf("write Alpha.ttf: %v", err)
	}
	if err := os.WriteFile(pathB, fontB, 0o644); err != nil {
		t.Fatalf("write Beta.otf: %v", err)
	}

	var scanCalls atomic.Int32
	scanner := func(_ context.Context, inFile *os.File, _ []byte) ([]subtitle.FontFaceNames, bool, error) {
		scanCalls.Add(1)
		raw, err := io.ReadAll(inFile)
		if err != nil {
			return nil, false, err
		}
		switch {
		case bytes.Equal(raw, fontA):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"alpha sans"}}}, true, nil
		case bytes.Equal(raw, fontB):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"beta serif"}}}, true, nil
		case bytes.Equal(raw, fontBUpdated):
			return []subtitle.FontFaceNames{{FaceIndex: 0, Names: []string{"beta serif pro"}}}, true, nil
		default:
			return nil, false, nil
		}
	}

	// 1. Cold scan populates the persistent index cache.
	lib1, err := OpenSharedFontLibraryDeferred(fontDir)
	if err != nil {
		t.Fatalf("OpenSharedFontLibraryDeferred(1): %v", err)
	}
	defer func() { _ = lib1.Close() }()
	lib1.SetIndexCachePath(cachePath)
	if err := lib1.Scan(ctx, scanner); err != nil {
		t.Fatalf("Scan(1): %v", err)
	}
	if scanCalls.Load() != 2 || lib1.Count() != 2 {
		t.Fatalf("cold scan: calls=%d count=%d, want 2/2", scanCalls.Load(), lib1.Count())
	}
	cacheInfo1, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("expected index cache file at %s: %v", cachePath, err)
	}

	// 2. Warm restart Scan performs ZERO HarfBuzz scanner calls and does not rewrite clean cache.
	lib2, err := OpenSharedFontLibraryDeferred(fontDir)
	if err != nil {
		t.Fatalf("OpenSharedFontLibraryDeferred(2): %v", err)
	}
	defer func() { _ = lib2.Close() }()
	lib2.SetIndexCachePath(cachePath)
	if err := lib2.Scan(ctx, scanner); err != nil {
		t.Fatalf("Scan(2): %v", err)
	}
	if scanCalls.Load() != 2 || lib2.Count() != 2 {
		t.Fatalf("warm scan triggered extra scanner calls: calls=%d count=%d, want 2/2", scanCalls.Load(), lib2.Count())
	}
	if matches := lib2.MatchReferencedFonts([]string{"Alpha Sans", "Beta Serif"}); len(matches) != 2 {
		t.Fatalf("warm scan MatchReferencedFonts = %+v, want 2 matches", matches)
	}
	cacheInfo2, err := os.Stat(cachePath)
	if err != nil || !cacheInfo2.ModTime().Equal(cacheInfo1.ModTime()) {
		t.Fatalf("expected clean warm scan not to rewrite cache file: err=%v mtime1=%v mtime2=%v", err, cacheInfo1.ModTime(), cacheInfo2.ModTime())
	}

	// 3. Modifying ONLY Beta.otf re-scans strictly that 1 file.
	if err := os.WriteFile(pathB, fontBUpdated, 0o644); err != nil {
		t.Fatalf("update Beta.otf: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(pathB, future, future); err != nil {
		t.Fatalf("chtimes Beta.otf: %v", err)
	}
	if err := lib2.Scan(ctx, scanner); err != nil {
		t.Fatalf("Scan(3): %v", err)
	}
	if scanCalls.Load() != 3 {
		t.Fatalf("incremental scan calls = %d, want 3 (only modified Beta.otf)", scanCalls.Load())
	}
	if matches := lib2.MatchReferencedFonts([]string{"Beta Serif Pro"}); len(matches) != 1 {
		t.Fatalf("updated font MatchReferencedFonts = %+v, want 1 match", matches)
	}

	// 4. Removing Alpha.ttf prunes its cache entry with 0 scanner calls.
	if err := os.Remove(pathA); err != nil {
		t.Fatalf("remove Alpha.ttf: %v", err)
	}
	if err := lib2.Scan(ctx, scanner); err != nil {
		t.Fatalf("Scan(4): %v", err)
	}
	if scanCalls.Load() != 3 || lib2.Count() != 1 {
		t.Fatalf("prune scan: calls=%d count=%d, want 3/1", scanCalls.Load(), lib2.Count())
	}
	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read pruned cache: %v", err)
	}
	var disk sharedFontDiskCache
	if err := json.Unmarshal(rawCache, &disk); err != nil || len(disk.Entries) != 1 {
		t.Fatalf("expected pruned disk cache with 1 entry, got %+v err=%v", disk, err)
	}

	// 5. Corrupt cache file is ignored cleanly and rebuilt.
	if err := os.WriteFile(cachePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("write corrupt cache: %v", err)
	}
	if err := lib2.Scan(ctx, scanner); err != nil {
		t.Fatalf("Scan(5): %v", err)
	}
	if scanCalls.Load() != 4 || lib2.Count() != 1 {
		t.Fatalf("corrupt recovery scan: calls=%d count=%d, want 4/1", scanCalls.Load(), lib2.Count())
	}
}

func TestServeSubtitleFontSharedPassthrough304ZeroIOAndHead(t *testing.T) {
	fontDir := t.TempDir()
	otfBytes := append([]byte("OTTO"), bytes.Repeat([]byte{0x55}, 2048)...)
	fontPath := filepath.Join(fontDir, "PassFont.otf")
	if err := os.WriteFile(fontPath, otfBytes, 0o644); err != nil {
		t.Fatalf("write PassFont.otf: %v", err)
	}

	lib, err := OpenSharedFontLibrary(fontDir)
	if err != nil {
		t.Fatalf("OpenSharedFontLibrary: %v", err)
	}
	defer func() { _ = lib.Close() }()

	matches := lib.MatchReferencedFonts([]string{"PassFont"})
	if len(matches) != 1 {
		t.Fatalf("MatchReferencedFonts = %+v, want 1 match", matches)
	}
	sharedKey := matches[0].Key

	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"a.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := AssetMeta{
		AssetID:       90,
		RelPath:       "a.mkv",
		MediaRevision: 1,
		Subtitles:     []SubtitleMeta{{Index: 2, Codec: "ass"}},
	}
	signer := newTestSigner(t)
	svc, err := NewService(Config{
		Signer:      signer,
		Assets:      &mapAssetResolver{assets: map[int64]AssetMeta{90: asset}, backend: memBackend},
		SharedFonts: lib,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	defer func() { _ = svc.Close() }()

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       90,
		MediaRevision: 1,
		AllowedPrefix: "/media/v1/assets/90/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	fontURL := buildSubtitleFontURL(90, 2, sharedKey, 0, tok)
	h := svc.Handler()

	// 1. HEAD returns metadata and empty body via open *os.File sniff.
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, httptest.NewRequest(http.MethodHead, fontURL, nil))
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 {
		t.Fatalf("HEAD shared passthrough: code=%d bodyLen=%d", recHead.Code, recHead.Body.Len())
	}
	if recHead.Header().Get("Content-Type") != "font/otf" ||
		recHead.Header().Get("X-Goby-Font-Subset") != "passthrough" ||
		recHead.Header().Get("Cache-Control") != cacheControlImmutable ||
		recHead.Header().Get("ETag") != `"`+sharedKey+`"` {
		t.Fatalf("unexpected HEAD headers: %+v", recHead.Header())
	}

	// 2. GET streams full file via serveOpenBlobFile with Last-Modified set.
	recGet := httptest.NewRecorder()
	h.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, fontURL, nil))
	if recGet.Code != http.StatusOK || !bytes.Equal(recGet.Body.Bytes(), otfBytes) || recGet.Header().Get("Last-Modified") == "" {
		t.Fatalf("GET shared passthrough: code=%d len=%d lastMod=%q", recGet.Code, recGet.Body.Len(), recGet.Header().Get("Last-Modified"))
	}

	// 3. Remove underlying file on disk: If-None-Match MUST still return 304 without opening disk!
	if err := os.Remove(fontPath); err != nil {
		t.Fatalf("remove font file: %v", err)
	}
	req304 := httptest.NewRequest(http.MethodGet, fontURL, nil)
	req304.Header.Set("If-None-Match", `"`+sharedKey+`"`)
	rec304 := httptest.NewRecorder()
	h.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified ||
		rec304.Header().Get("ETag") != `"`+sharedKey+`"` ||
		rec304.Header().Get("Cache-Control") != cacheControlImmutable ||
		rec304.Header().Get("X-Goby-Font-Subset") != "passthrough" ||
		rec304.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("304 zero-I/O shared passthrough mismatch: code=%d headers=%+v", rec304.Code, rec304.Header())
	}
}
