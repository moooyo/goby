package mediaplane

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/helperwire"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

func findMediaplaneCPUWorkerBin() string {
	for _, key := range []string{"GOBY_CPU_WORKER_BIN", "GOBY_TEST_CPU_WORKER_BIN"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// TestMediaPlaneService_LiveRustRemuxEndToEnd exercises every Tier-1 HTTP route
// on mediaplane.Service end-to-end through the real compiled Rust goby-cpu-worker
// (media.RustRemuxEngine) and zero-copy segcache ArenaFile (sendfile(2)) across
// both local POSIX (*os.File FD) and remote (loopback RangeURL + BlockReadAheadCache)
// storage backends.
func TestMediaPlaneService_LiveRustRemuxEndToEnd(t *testing.T) {
	workerBin := findMediaplaneCPUWorkerBin()
	if workerBin == "" {
		t.Skip("GOBY_CPU_WORKER_BIN not set; skipping real Rust goby-cpu-worker E2E test")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not found on PATH; skipping fixture synthesis")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	srtPath := filepath.Join(tmpDir, "subs.srt")
	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,500 --> 00:00:02,500\nHello Live Rust Remux\n\n2\n00:00:04,000 --> 00:00:05,500\nSecond Live Cue\n"), 0o600); err != nil {
		t.Fatalf("write srt: %v", err)
	}
	supPath := filepath.Join(tmpDir, "pgs.sup")
	var supBuf bytes.Buffer
	supBuf.Write(buildPGSTestDS(1_000, 0x80, 1))
	supBuf.Write(buildPGSTestDS(3_000, 0x80, 0))
	if err := os.WriteFile(supPath, supBuf.Bytes(), 0o600); err != nil {
		t.Fatalf("write pgs.sup: %v", err)
	}

	mkvPath := filepath.Join(tmpDir, "live_remux.mkv")
	cmd := exec.CommandContext(ctx, ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=6:size=320x240:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6:sample_rate=48000",
		"-f", "lavfi", "-i", "sine=frequency=880:duration=6:sample_rate=48000",
		"-i", srtPath,
		"-i", supPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:a:0", "-map", "3:s:0", "-map", "4:s:0",
		"-c:v", "libx264", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-b:a:0", "128k",
		"-c:a:1", "ac3", "-b:a:1", "192k",
		"-c:s:0", "srt",
		"-c:s:1", "copy",
		mkvPath,
	)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("synthesize live MKV fixture: %v\n%s", cerr, string(out))
	}

	mkvBytes, err := os.ReadFile(mkvPath)
	if err != nil {
		t.Fatalf("read live_remux.mkv: %v", err)
	}

	pool := gpupool.New(gpupool.Config{
		HelperBin:        workerBin,
		Lane:             helperwire.LaneInteractive,
		PoolSize:         2,
		MaxJobsPerHelper: 256,
		AcquireWait:      5 * time.Second,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("pool.Start: %v", err)
	}
	defer func() { _ = pool.Close(context.Background()) }()

	remuxEng := media.NewRustRemuxEngine(pool)

	runSuite := func(t *testing.T, mode string, backend storage.Backend, assetID int64, expectBlockCache bool) {
		t.Helper()
		ring, err := segcache.NewRingStore(32<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}
		defer func() { _ = ring.Close() }()

		asset := AssetMeta{
			AssetID:       assetID,
			LibraryID:     1,
			RelPath:       "live_remux.mkv",
			Container:     "mkv",
			FileSize:      int64(len(mkvBytes)),
			DurationMS:    6_000,
			MediaRevision: 1,
			Video:         &VideoTrackMeta{Index: 0, Codec: "h264", Width: 320, Height: 240},
			AudioTracks: []TrackMeta{
				{Index: 1, Codec: "aac", Channels: 1, Language: "eng", IsDefault: true},
				{Index: 2, Codec: "ac3", Channels: 1, Language: "eng"},
			},
			Subtitles: []SubtitleMeta{
				{Index: 3, Codec: "srt", Language: "eng"},
				{Index: 4, Codec: "hdmv_pgs_subtitle", Language: "eng"},
			},
		}

		signer := newTestSigner(t)
		svc, err := NewService(Config{
			Signer:              signer,
			Segments:            ring,
			RemuxEngine:         remuxEng,
			BlockCacheBlockSize: 256 << 10,
			BlockCacheMaxBytes:  8 << 20,
			Assets:              &mapAssetResolver{backend: backend, assets: map[int64]AssetMeta{assetID: asset}},
		})
		if err != nil {
			t.Fatalf("NewService(%s): %v", mode, err)
		}
		defer func() { _ = svc.Close() }()

		srv := httptest.NewServer(svc.Handler())
		defer srv.Close()

		tok, _, err := signer.Sign(ticket.Claims{
			UserID:        1,
			SessionID:     1,
			AssetID:       assetID,
			MediaRevision: 1,
			AllowDirect:   true,
			AllowedPrefix: "/media/v1/assets/" + strconv.FormatInt(assetID, 10) + "/",
		}, time.Now(), time.Hour)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		base := srv.URL + "/media/v1/assets/" + strconv.FormatInt(assetID, 10)

		httpGet := func(path string) (*http.Response, []byte) {
			t.Helper()
			resp, gerr := http.Get(base + path + "?ticket=" + tok)
			if gerr != nil {
				t.Fatalf("GET %s: %v", path, gerr)
			}
			body, rerr := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if rerr != nil {
				t.Fatalf("read %s: %v", path, rerr)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status=%d body=%q", path, resp.StatusCode, string(body))
			}
			return resp, body
		}

		// 1. Master + video playlist
		_, master := httpGet("/remux/master.m3u8")
		if !strings.Contains(string(master), "video/main.m3u8") || !strings.Contains(string(master), "audio-1/main.m3u8") {
			t.Fatalf("unexpected master.m3u8:\n%s", string(master))
		}
		_, pl := httpGet("/remux/video/main.m3u8")
		if !strings.Contains(string(pl), "#EXTINF:") || !strings.Contains(string(pl), "seg/0.m4s") {
			t.Fatalf("unexpected video/main.m3u8:\n%s", string(pl))
		}

		// 2. Video init.mp4 + seg/0.m4s (cold MISS -> Arena-backed in RingStore -> warm HIT via sendfile!)
		_, vInit := httpGet("/remux/video/init.mp4")
		assertBoxTypes(t, vInit, []string{"ftyp", "moov"})

		respV0Miss, vSeg0Miss := httpGet("/remux/video/seg/0.m4s")
		if got := respV0Miss.Header.Get(headerGobyCache); got != "MISS" {
			t.Fatalf("video seg 0 cold cache=%q, want MISS", got)
		}
		assertBoxTypes(t, vSeg0Miss, []string{"styp", "moof", "mdat"})

		segKey := segcache.SegmentKey{
			Timeline:      segcache.Timeline{GridMS: svc.gridMS, Natural: true},
			AssetID:       assetID,
			MediaRevision: 1,
			ProfileHash:   "cmaf-remux",
			Track:         "video",
			Index:         0,
		}
		handle, err := segcache.OpenSegment(ctx, ring, segKey)
		if err != nil {
			t.Fatalf("OpenSegment(video seg 0): %v", err)
		}
		if !handle.IsArenaBacked() {
			_ = handle.Close()
			t.Fatal("expected real Rust Tier-1 video segment in RingStore to be backed by zero-copy ArenaFile")
		}
		_ = handle.Close()

		respV0Hit, vSeg0Hit := httpGet("/remux/video/seg/0.m4s")
		if got := respV0Hit.Header.Get(headerGobyCache); got != "HIT" {
			t.Fatalf("video seg 0 warm cache=%q, want HIT", got)
		}
		if !bytes.Equal(vSeg0Miss, vSeg0Hit) {
			t.Fatal("video seg 0 warm HIT bytes differ from cold MISS")
		}

		// 3. AAC audio init.mp4 + seg/0.m4s
		_, aInit := httpGet("/remux/audio-1/init.mp4")
		assertBoxTypes(t, aInit, []string{"ftyp", "moov"})
		_, aSeg0 := httpGet("/remux/audio-1/seg/0.m4s")
		assertBoxTypes(t, aSeg0, []string{"styp", "moof", "mdat"})

		// 4. AC-3 raw-audio GBRA v1 segment verified with cmaf.UnmarshalRawAudioSegment
		respGBRA, gbraBytes := httpGet("/remux/raw-audio-2/seg/0.gbra")
		if ct := respGBRA.Header.Get("Content-Type"); ct != contentTypeRawAudio {
			t.Fatalf("GBRA Content-Type = %q, want %q", ct, contentTypeRawAudio)
		}
		parsedGBRA, err := cmaf.UnmarshalRawAudioSegment(gbraBytes)
		if err != nil {
			t.Fatalf("UnmarshalRawAudioSegment: %v", err)
		}
		if parsedGBRA.Version != cmaf.RawAudioFormatVersion || parsedGBRA.CodecID != cmaf.RawAudioCodecAC3 || len(parsedGBRA.Packets) == 0 {
			t.Fatalf("unexpected GBRA payload: %+v", parsedGBRA)
		}

		// 5. Embedded SRT subtitle extracted on the fly to WebVTT via Rust
		_, vttBytes := httpGet("/sub/3/sub.vtt")
		if !strings.HasPrefix(string(vttBytes), "WEBVTT") || !strings.Contains(string(vttBytes), "Hello Live Rust Remux") {
			t.Fatalf("unexpected live extracted WebVTT:\n%s", string(vttBytes))
		}

		// 6. Live MKV PGS manifest + window 0 extracted via Rust
		_, pgsManifestRaw := httpGet("/sub/4/pgs/manifest.json")
		var pgsManifest PGSManifestResponse
		if err := json.Unmarshal(pgsManifestRaw, &pgsManifest); err != nil || len(pgsManifest.Windows) == 0 {
			t.Fatalf("invalid live PGS manifest: err=%v raw=%s", err, string(pgsManifestRaw))
		}
		_, pgsWin0 := httpGet("/sub/4/pgs/0.sup")
		if len(pgsWin0) < 13 || pgsWin0[0] != 'P' || pgsWin0[1] != 'G' {
			t.Fatalf("live PGS window 0 missing PG header: len=%d", len(pgsWin0))
		}

		// 7. Verify storage path invariants (POSIX bypasses BlockCache/RangeProxy; remote populates BlockCache & cleans leases)
		if expectBlockCache {
			if stats := svc.BlockCache().Stats(); stats.Entries == 0 {
				t.Fatalf("remote backend expected BlockReadAheadCache entries > 0, got %+v", stats)
			}
			if rp := svc.rangeProxyPtr.Load(); rp == nil || rp.ActiveLeases() != 0 {
				t.Fatalf("remote backend expected loopbackRangeProxy with 0 active leases after requests, got %v", rp)
			}
		} else {
			if svc.blockCachePtr.Load() != nil {
				t.Fatal("local POSIX backend must not allocate BlockReadAheadCache")
			}
			if svc.rangeProxyPtr.Load() != nil {
				t.Fatal("local POSIX backend must not start loopbackRangeProxy")
			}
		}
	}

	t.Run("POSIX_LocalFD", func(t *testing.T) {
		posix, err := storage.NewPOSIXBackend(tmpDir)
		if err != nil {
			t.Fatalf("NewPOSIXBackend: %v", err)
		}
		defer func() { _ = posix.Close() }()
		runSuite(t, "posix", posix, 9801, false)
	})

	t.Run("Remote_LoopbackRangeProxy", func(t *testing.T) {
		mem, err := storage.NewMemoryBackendFromMap(map[string][]byte{"live_remux.mkv": mkvBytes})
		if err != nil {
			t.Fatalf("NewMemoryBackendFromMap: %v", err)
		}
		defer func() { _ = mem.Close() }()
		runSuite(t, "remote", mem, 9802, true)
	})
}

func assertBoxTypes(t *testing.T, data []byte, want []string) {
	t.Helper()
	seen := make(map[string]int)
	if err := cmaftest.WalkMP4Boxes(data, func(b cmaftest.MP4Box) error {
		seen[b.Type]++
		return nil
	}); err != nil {
		t.Fatalf("WalkMP4Boxes failed (len=%d): %v", len(data), err)
	}
	for _, w := range want {
		if seen[w] == 0 {
			t.Fatalf("missing ISO-BMFF box %q (seen=%v, len=%d)", w, seen, len(data))
		}
	}
}
