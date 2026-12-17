//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
	"github.com/moooyo/goby/internal/testutil"
)

func TestRealRustHelperFontSubsetEndToEnd(t *testing.T) {
	_, helperBin := compute.ResolveWorkerBins("")
	if helperBin == "" {
		t.Skip("goby-cpu-worker not found; skipping real Rust font subset E2E")
	}
	if _, err := os.Stat(helperBin); err != nil {
		t.Skipf("helper binary %q unavailable: %v", helperBin, err)
	}

	fontCandidates := []string{
		strings.TrimSpace(os.Getenv("GOBY_TEST_TTF")),
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
	}
	var fontPath string
	for _, p := range fontCandidates {
		if _, err := os.Stat(p); err == nil {
			fontPath = p
			break
		}
	}
	if fontPath == "" {
		t.Skip("no system TTF font available for real HarfBuzz subset E2E")
	}
	rawFont, err := os.ReadFile(fontPath)
	if err != nil {
		t.Fatalf("read system font %q: %v", fontPath, err)
	}

	ctx := context.Background()
	bgPool := gpupool.New(gpupool.Config{
		HelperBin:                  helperBin,
		Lane:                       helperwire.LaneInteractive,
		PoolSize:                   1,
		MaxConcurrentJobsPerHelper: 2,
		EnableSlabIPC:              true,
		StartupTimeout:             10 * time.Second,
	})
	if err := bgPool.Start(ctx); err != nil {
		t.Fatalf("bgPool.Start: %v", err)
	}
	defer func() { _ = bgPool.Close(ctx) }()

	store := blob.NewMemoryStore()
	fontKey, _, err := store.Put(ctx, bytes.NewReader(rawFont))
	if err != nil {
		t.Fatalf("store font: %v", err)
	}
	assScript := "[V4+ Styles]\nFormat: Name, Fontname\nStyle: Default,DejaVu Sans\n[Events]\nFormat: Style, Text\nDialogue: Default,Hello Goby ASS Subsetting 2026!\n"
	assKey, _, err := store.Put(ctx, strings.NewReader(assScript))
	if err != nil {
		t.Fatalf("store ass: %v", err)
	}

	signer, err := ticket.NewSigner(ticket.KeyRing{
		ActiveEpoch: 1,
		Keys:        map[uint32][]byte{1: []byte("0123456789abcdef0123456789abcdef")},
	})
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	memBackend, err := storage.NewMemoryBackendFromMap(map[string][]byte{"anime/ep1.mkv": []byte("mkv")})
	if err != nil {
		t.Fatalf("NewMemoryBackendFromMap: %v", err)
	}
	asset := mediaplane.AssetMeta{
		AssetID:       99,
		RelPath:       "anime/ep1.mkv",
		MediaRevision: 1,
		Subtitles:     []mediaplane.SubtitleMeta{{Index: 2, Codec: "ass", Language: "en", BlobKey: assKey}},
		Attachments:   []mediaplane.AttachmentMeta{{Filename: "DejaVuSans.ttf", MimeType: "font/ttf", BlobKey: fontKey}},
	}
	mpSvc, err := mediaplane.NewService(mediaplane.Config{
		Signer:       signer,
		DerivedBlobs: store,
		Assets:       &staticFontE2EAssetResolver{asset: asset, backend: memBackend},
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	mpSvc.SetExternalFontSubsetter(func(rctx context.Context, src []byte, faceIndex uint32, codepoints []uint32, outputFormat string) ([]byte, string, error) {
		var out bytes.Buffer
		rawRes, rerr := bgPool.RunJobWithFDs(rctx, helperwire.JobKindSubsetFont, map[string]any{
			"job_id":        "e2e-font-subset",
			"face_index":    faceIndex,
			"codepoints":    codepoints,
			"output_format": outputFormat,
		}, nil, bytes.NewReader(src), true, func(r io.Reader) (bool, error) {
			_, cerr := io.Copy(&out, r)
			return false, cerr
		})
		if rerr != nil {
			return nil, "", rerr
		}
		var meta struct {
			ContentType string `json:"content_type"`
		}
		_ = json.Unmarshal(rawRes, &meta)
		return out.Bytes(), meta.ContentType, nil
	})

	tok, _, err := signer.Sign(ticket.Claims{
		UserID:        1,
		SessionID:     1,
		AssetID:       99,
		MediaRevision: 1,
		AuthGen:       1,
		AllowedPrefix: "/media/v1/assets/99/",
	}, time.Now(), time.Hour)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}

	urls := mpSvc.PlanSubtitleFontURLs(ctx, asset, asset.Subtitles[0], tok)
	if len(urls) != 1 {
		t.Fatalf("PlanSubtitleFontURLs = %v, want 1", urls)
	}

	h := mpSvc.Handler()
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold GET status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Goby-Font-Subset") != "miss" {
		t.Fatalf("X-Goby-Font-Subset = %q, want miss", rec1.Header().Get("X-Goby-Font-Subset"))
	}
	if rec1.Header().Get("Content-Type") != "font/woff2" {
		t.Fatalf("Content-Type = %q, want font/woff2", rec1.Header().Get("Content-Type"))
	}
	subBytes := rec1.Body.Bytes()
	if len(subBytes) < 4 || !bytes.Equal(subBytes[:4], []byte("wOF2")) {
		t.Fatalf("expected WOFF2 magic header, got %x", subBytes[:min(len(subBytes), 8)])
	}
	if len(subBytes)*4 >= len(rawFont) {
		t.Fatalf("expected >75%% font reduction: raw=%d subset=%d", len(rawFont), len(subBytes))
	}
	t.Logf("Real HarfBuzz + WOFF2 subset: %s %d bytes -> %d bytes (%.1f%% smaller)",
		fontPath, len(rawFont), len(subBytes), 100.0*(1.0-float64(len(subBytes))/float64(len(rawFont))))

	// Second request hits L1 cache immediately.
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, urls[0], nil))
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Goby-Font-Subset") != "hit" || !bytes.Equal(rec2.Body.Bytes(), subBytes) {
		t.Fatalf("warm GET failed: code=%d header=%q len=%d", rec2.Code, rec2.Header().Get("X-Goby-Font-Subset"), rec2.Body.Len())
	}
}

type staticFontE2EAssetResolver struct {
	asset   mediaplane.AssetMeta
	backend storage.Backend
}

func (r *staticFontE2EAssetResolver) ResolveAsset(_ context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if assetID != r.asset.AssetID {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	return r.asset, r.backend, nil
}

func buildRealE2EPGSDisplaySet(ptsMS int64, compState, objCount byte) []byte {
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

func TestRealRustHelperScanFontNamesMmapSubsetAndPrecomputedManifests(t *testing.T) {
	_, helperBin := compute.ResolveWorkerBins("")
	if helperBin == "" {
		t.Skip("goby-cpu-worker not found; skipping real Rust Wave 3-A2 E2E")
	}
	if _, err := os.Stat(helperBin); err != nil {
		t.Skipf("helper binary %q unavailable: %v", helperBin, err)
	}

	fontCandidates := []string{
		strings.TrimSpace(os.Getenv("GOBY_TEST_TTF")),
		"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
		"/usr/share/fonts/truetype/liberation/LiberationSans-Regular.ttf",
		"/usr/share/fonts/truetype/noto/NotoSans-Regular.ttf",
	}
	var fontPath string
	for _, p := range fontCandidates {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				fontPath = p
				break
			}
		}
	}
	if fontPath == "" {
		t.Skip("no system TTF font available for real HarfBuzz E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cpuPool := gpupool.New(gpupool.Config{
		HelperBin:                  helperBin,
		Lane:                       helperwire.LaneInteractive,
		PoolSize:                   1,
		MaxConcurrentJobsPerHelper: 2,
		BackgroundMaxConcurrent:    1,
		EnableSlabIPC:              true,
		StartupTimeout:             10 * time.Second,
	})
	if err := cpuPool.Start(ctx); err != nil {
		t.Fatalf("cpuPool.Start: %v", err)
	}
	defer func() { _ = cpuPool.Close(context.Background()) }()

	// 1. Verify HarfBuzz ScanFontNamesFile (zero-copy SCM_RIGHTS + mmap) and ScanFontNames (slab).
	fontFile, err := os.Open(fontPath)
	if err != nil {
		t.Fatalf("open font %q: %v", fontPath, err)
	}
	fileScan, err := media.ScanFontNamesFile(ctx, cpuPool, fontFile)
	_ = fontFile.Close()
	if err != nil {
		t.Fatalf("ScanFontNamesFile: %v", err)
	}
	if !fileScan.Valid || fileScan.FaceCount < 1 || len(fileScan.Faces) < 1 || len(fileScan.Faces[0].Names) == 0 {
		t.Fatalf("unexpected ScanFontNamesFile output: %+v", fileScan)
	}

	rawFont, err := os.ReadFile(fontPath)
	if err != nil {
		t.Fatalf("read font: %v", err)
	}
	slabScan, err := media.ScanFontNames(ctx, cpuPool, rawFont)
	if err != nil {
		t.Fatalf("ScanFontNames (slab): %v", err)
	}
	if !slabScan.Valid || slabScan.FaceCount != fileScan.FaceCount || len(slabScan.Faces[0].Names) != len(fileScan.Faces[0].Names) {
		t.Fatalf("ScanFontNames mismatch: file=%+v slab=%+v", fileScan, slabScan)
	}

	// Non-SFNT payload returns Valid=false cleanly.
	nonSFNT, err := media.ScanFontNames(ctx, cpuPool, []byte("wOF200010000garbage"))
	if err != nil || nonSFNT.Valid {
		t.Fatalf("non-SFNT scan = (%+v, %v), want valid=false, err=nil", nonSFNT, err)
	}

	// 2. Verify SharedFontLibrary scanning backed by real HarfBuzz ScanFontNamesFile.
	fontDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fontDir, filepath.Base(fontPath)), rawFont, 0o600); err != nil {
		t.Fatalf("copy font into shared dir: %v", err)
	}
	sharedLib, err := mediaplane.OpenSharedFontLibraryWithScanner(ctx, fontDir, func(sctx context.Context, inFile *os.File, data []byte) ([]subtitle.FontFaceNames, bool, error) {
		if inFile != nil {
			out, serr := media.ScanFontNamesFileInLane(sctx, cpuPool, helperwire.LaneBackground, inFile)
			if serr != nil {
				return nil, false, serr
			}
			return out.SubtitleFaces(), out.Valid, nil
		}
		out, serr := media.ScanFontNamesInLane(sctx, cpuPool, helperwire.LaneBackground, data)
		if serr != nil {
			return nil, false, serr
		}
		return out.SubtitleFaces(), out.Valid, nil
	})
	if err != nil {
		t.Fatalf("OpenSharedFontLibraryWithScanner: %v", err)
	}
	defer func() { _ = sharedLib.Close() }()
	if sharedLib.Count() != 1 {
		t.Fatalf("sharedLib.Count() = %d, want 1", sharedLib.Count())
	}
	familyName := fileScan.Faces[0].FamilyNames[0]
	if matches := sharedLib.MatchReferencedFonts([]string{familyName}); len(matches) != 1 {
		t.Fatalf("sharedLib.MatchReferencedFonts(%q) = %+v, want 1", familyName, matches)
	}

	// 3. Verify zero-copy SubsetFontFile (SCM_RIGHTS + Rust mmap + RAII hb_blob_t).
	fontFile2, err := os.Open(fontPath)
	if err != nil {
		t.Fatalf("reopen font: %v", err)
	}
	var cps []uint32
	for cp := uint32(0x20); cp <= 0x7E; cp++ {
		cps = append(cps, cp)
	}
	subBytes, ct, err := media.SubsetFontFile(ctx, cpuPool, fontFile2, 0, cps, "woff2")
	_ = fontFile2.Close()
	if err != nil {
		t.Fatalf("SubsetFontFile: %v", err)
	}
	if ct != "font/woff2" || len(subBytes) < 4 || !bytes.Equal(subBytes[:4], []byte("wOF2")) || len(subBytes)*4 >= len(rawFont) {
		t.Fatalf("unexpected SubsetFontFile output: ct=%q len=%d rawLen=%d", ct, len(subBytes), len(rawFont))
	}

	// 4. Verify real extract_subs emits precomputed ASS + PGS manifests when ffmpeg is present.
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Log("ffmpeg not on PATH; skipping MKV extract_subs manifest sub-check")
		return
	}
	workDir := t.TempDir()
	assPath := filepath.Join(workDir, "sample.ass")
	assText := "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize\nStyle: Default," + familyName + ",48\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Hello Precomputed ASS Manifest!\n"
	if err := os.WriteFile(assPath, []byte(assText), 0o600); err != nil {
		t.Fatalf("write ass: %v", err)
	}
	supPath := filepath.Join(workDir, "sample.sup")
	var supBuf bytes.Buffer
	supBuf.Write(buildRealE2EPGSDisplaySet(2_000, 0x80, 1))
	supBuf.Write(buildRealE2EPGSDisplaySet(58_000, 0x80, 1))
	supBuf.Write(buildRealE2EPGSDisplaySet(64_000, 0x00, 1))
	supBuf.Write(buildRealE2EPGSDisplaySet(69_000, 0x00, 0))
	if err := os.WriteFile(supPath, supBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write sup: %v", err)
	}
	mkvPath := filepath.Join(workDir, "subs.mkv")
	cmd := exec.CommandContext(ctx, "ffmpeg",
		"-nostdin", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:s=64x64:d=2",
		"-i", assPath,
		"-i", supPath,
		"-map", "0:v", "-map", "1:s", "-map", "2:s",
		"-c:v", "mpeg4", "-c:s", "copy",
		"-attach", fontPath, "-metadata:s:t", "mimetype=font/ttf",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg build mkv: %v: %s", err, out)
	}

	posixBE, err := storage.NewPOSIXBackend(workDir)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer func() { _ = posixBE.Close() }()

	subs, fonts, err := media.RunExtractSubtitles(ctx, cpuPool, nil, posixBE, "subs.mkv", []int{1, 2}, true)
	if err != nil {
		t.Fatalf("RunExtractSubtitles: %v", err)
	}
	if len(fonts) != 1 {
		t.Fatalf("expected 1 extracted font attachment, got %d", len(fonts))
	}
	if len(subs) != 2 {
		t.Fatalf("expected 2 extracted subtitle tracks, got %d", len(subs))
	}

	var gotASS, gotPGS *media.ExtractedSub
	for i := range subs {
		switch subs[i].Codec {
		case "ass", "ssa":
			gotASS = &subs[i]
		case "pgs":
			gotPGS = &subs[i]
		}
	}
	if gotASS == nil || len(gotASS.ASSFontsJSON) == 0 {
		t.Fatalf("expected precomputed ASSFontsJSON from extract_subs, got %+v", gotASS)
	}
	var assAnalysis subtitle.ASSFontAnalysis
	if err := json.Unmarshal(gotASS.ASSFontsJSON, &assAnalysis); err != nil {
		t.Fatalf("unmarshal ASSFontsJSON: %v", err)
	}
	wantFont := subtitle.NormalizeASSFontName(familyName)
	foundFont := false
	for _, f := range assAnalysis.ReferencedFonts {
		if f == wantFont {
			foundFont = true
			break
		}
	}
	if !foundFont {
		t.Fatalf("ASSFontsJSON referenced_fonts=%v missing %q", assAnalysis.ReferencedFonts, wantFont)
	}

	if gotPGS == nil || len(gotPGS.PGSManifestJSON) == 0 {
		t.Fatalf("expected precomputed PGSManifestJSON from extract_subs, got %+v", gotPGS)
	}
	var pgsManifest subtitle.PGSWindowManifest
	if err := json.Unmarshal(gotPGS.PGSManifestJSON, &pgsManifest); err != nil {
		t.Fatalf("unmarshal PGSManifestJSON: %v", err)
	}
	if pgsManifest.Version != 1 || pgsManifest.WindowMS != subtitle.DefaultPGSWindowMS || len(pgsManifest.Windows) != 2 {
		t.Fatalf("unexpected precomputed PGSWindowManifest: %+v", pgsManifest)
	}
	// Verify Rust precomputed manifest matches Go BuildPGSWindowManifest identically.
	goManifest, err := testutil.BuildPGSWindowManifest(gotPGS.Data, subtitle.DefaultPGSWindowMS)
	if err != nil {
		t.Fatalf("BuildPGSWindowManifest: %v", err)
	}
	if len(goManifest.Windows) != len(pgsManifest.Windows) ||
		goManifest.Windows[1].ByteOffset != pgsManifest.Windows[1].ByteOffset ||
		goManifest.Windows[1].ByteLength != pgsManifest.Windows[1].ByteLength {
		t.Fatalf("Rust vs Go PGS manifest mismatch: rust=%+v go=%+v", pgsManifest, goManifest)
	}
}
