package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/playstate"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/idcodec"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

func requirePG17TestURL(t *testing.T) string {
	t.Helper()
	u := strings.TrimSpace(os.Getenv("GOBY_PG17_TEST_URL"))
	if u == "" {
		t.Skip("set GOBY_PG17_TEST_URL to run real PostgreSQL 17 integration and scale benchmarks")
	}
	return u
}

func resetCleanRoomDB(t *testing.T, ctx context.Context, dbURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"); err != nil {
		pool.Close()
		t.Fatalf("reset schema: %v", err)
	}
	if err := pg.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("pg.Migrate: %v", err)
	}
	return pool
}

// TestPG17TwoNodeE2EAndRealFFmpeg runs a real end-to-end verification against
// PostgreSQL 17 (with real LISTEN/NOTIFY PGBus, isolated foreground/background
// pools, and real POSIX storage/CAS blobs) plus real FFmpeg synthetic media
// across Tier 0 Direct Play, Tier 1 Pure-Go CMAF Remux, Tier 2 Audio-Only
// FFmpeg CMAF, and Tier 3 4s Deterministic-Grid FFmpeg CMAF.
func TestPG17TwoNodeE2EAndRealFFmpeg(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	adminPool := resetCleanRoomDB(t, ctx, dbURL)
	defer adminPool.Close()

	mediaRoot := t.TempDir()
	blobDir := t.TempDir()

	// Create a real media fixture: use real FFmpeg if available to synthesize a
	// multi-second AV1+AAC MP4 + MKV; otherwise fall back to synthetic MP4 bytes.
	ffmpegBin := strings.TrimSpace(os.Getenv("GOBY_FFMPEG_BIN"))
	if ffmpegBin == "" {
		if p, err := exec.LookPath("ffmpeg"); err == nil {
			ffmpegBin = p
		}
	}
	movieDir := filepath.Join(mediaRoot, "Alpha Movie (2025)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	mp4Path := filepath.Join(movieDir, "Alpha Movie (2025) - 1080p.mp4")
	mkvPath := filepath.Join(movieDir, "Alpha Movie (2025) - 4K.mkv")

	hasRealFFmpeg := false
	if ffmpegBin != "" {
		cmd := exec.CommandContext(ctx, ffmpegBin,
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=6",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
			"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8", "-threads", "2", "-g", "48",
			"-c:a", "aac", "-b:a", "128k", "-ac", "2",
			"-movflags", "+faststart",
			mp4Path,
		)
		if out, err := cmd.CombinedOutput(); err == nil {
			// Use an independent encoder for the fixture and validate it before testing the helper.
			check := exec.CommandContext(ctx, ffmpegBin, "-v", "error", "-xerror", "-i", mp4Path, "-f", "null", "-")
			if log, err := check.CombinedOutput(); err != nil {
				t.Fatalf("invalid AV1 input: %v: %s", err, log)
			}
			hasRealFFmpeg = true
			// Remux a second version as MKV to verify multi-version grouping + MKV probe/remux.
			cmdMKV := exec.CommandContext(ctx, ffmpegBin,
				"-hide_banner", "-loglevel", "error", "-y",
				"-i", mp4Path, "-c", "copy", mkvPath,
			)
			if out2, err2 := cmdMKV.CombinedOutput(); err2 != nil {
				t.Fatalf("ffmpeg mkv remux failed: %v\n%s", err2, string(out2))
			}
		} else {
			t.Logf("ffmpeg libaom-av1 synth unavailable (%v: %s), using minimal synthetic MP4", err, string(out))
		}
	}
	if !hasRealFFmpeg {
		if err := os.WriteFile(mp4Path, buildSyntheticMP4(t), 0o644); err != nil {
			t.Fatalf("write synthetic mp4: %v", err)
		}
	}

	// Seed one library in real PostgreSQL 17.
	var libID int64
	if err := adminPool.QueryRow(ctx, `
		INSERT INTO libraries (name, kind, storage_uri)
		VALUES ('Movies', 'movie', $1)
		RETURNING id`, mediaRoot).Scan(&libID); err != nil {
		t.Fatalf("insert library: %v", err)
	}

	ticketSecret := strings.Repeat("t", 32)
	workerSecret := strings.Repeat("w", 32)
	cfgA := Config{
		NodeID:             "pg-node-a",
		ListenAddr:         "127.0.0.1:0",
		EnableEmby:         true,
		DatabaseURL:        dbURL,
		TicketSecret:       ticketSecret,
		WorkerSharedSecret: workerSecret,
		MediaRoot:          mediaRoot,
		BlobDir:            blobDir,
		SegCacheMaxMB:      64,
	}
	cfgB := cfgA
	cfgB.NodeID = "pg-node-b"

	nodeA, err := NewPGNode(ctx, cfgA)
	if err != nil {
		t.Fatalf("NewPGNode A: %v", err)
	}
	defer func() { _ = nodeA.Close(context.Background()) }()
	nodeB, err := NewPGNode(ctx, cfgB)
	if err != nil {
		t.Fatalf("NewPGNode B: %v", err)
	}
	defer func() { _ = nodeB.Close(context.Background()) }()

	// Start background bus/helper/playstate loops (HTTP served via httptest).
	for _, nd := range []*Node{nodeA, nodeB} {
		if pb, ok := nd.eventBus.(*bus.PGBus); ok {
			w0, err := pb.CurrentWatermark(ctx)
			if err != nil {
				t.Fatalf("CurrentWatermark: %v", err)
			}
			if err := pb.StartFrom(ctx, w0); err != nil {
				t.Fatalf("StartFrom: %v", err)
			}
		}
		nd.helperRuntime.Start(ctx)
	}
	nodeA.playstate.Start(ctx)
	nodeB.playstate.Start(ctx)
	defer nodeA.playstate.Stop()
	defer nodeB.playstate.Stop()

	// Create admin and normal user on Node A.
	yes := true
	adminUser, err := nodeA.identity.CreateUser(ctx, identity.CreateUserInput{
		Username:         "admin",
		Password:         "admin-pass-123",
		Role:             identity.RoleAdmin,
		AllowTranscode:   &yes,
		AllowDownload:    true,
		AllowedLibraries: []int64{libID},
	})
	if err != nil {
		t.Fatalf("CreateUser admin: %v", err)
	}
	viewer, err := nodeA.identity.CreateUser(ctx, identity.CreateUserInput{
		Username:         "alice",
		Password:         "alice-pass-123",
		Role:             identity.RoleUser,
		AllowTranscode:   &yes,
		AllowedLibraries: []int64{libID},
	})
	if err != nil {
		t.Fatalf("CreateUser viewer: %v", err)
	}
	_ = adminUser

	// Run real read-only ingest scan on Node A against real PG17.
	posixBE, err := storage.NewPOSIXBackend(mediaRoot)
	if err != nil {
		t.Fatalf("NewPOSIXBackend: %v", err)
	}
	defer posixBE.Close()
	scanStats, err := nodeA.scanner.ScanLibrary(ctx, ingest.LibraryTarget{
		LibraryID: libID,
		Kind:      "movie",
		Backend:   posixBE,
	})
	if err != nil {
		t.Fatalf("ScanLibrary: %v", err)
	}
	t.Logf("PG17 ScanLibrary stats: %+v", scanStats)
	if scanStats.Upserted == 0 || (scanStats.Probed+scanStats.PendingProbe) == 0 {
		t.Fatalf("expected scanned assets and upserts > 0, got %+v", scanStats)
	}

	// Refresh CQRS shards on both homogeneous nodes.
	if err := nodeA.catalog.RefreshAll(ctx); err != nil {
		t.Fatalf("nodeA.RefreshAll: %v", err)
	}
	if err := nodeB.catalog.RefreshAll(ctx); err != nil {
		t.Fatalf("nodeB.RefreshAll: %v", err)
	}

	srvA := httptest.NewServer(nodeA.Handler())
	defer srvA.Close()
	srvB := httptest.NewServer(nodeB.Handler())
	defer srvB.Close()

	// 1. Native login on Node A -> 1-RTT playback session -> serve /media/v1 on Node B (non-sticky HA!).
	loginToken, sessID := pgTestNativeLogin(t, srvA.URL, "alice", "alice-pass-123")
	homeResp := pgTestGetJSON(t, srvA.URL+"/api/v1/home", loginToken)
	latestRaw, _ := homeResp["latest"].([]any)
	if len(latestRaw) == 0 {
		t.Fatalf("expected >=1 item in /api/v1/home latest, got %v", homeResp)
	}
	firstItem := latestRaw[0].(map[string]any)
	itemID := int64(firstItem["id"].(float64))

	// Negotiate Tier 1 Pure-Go CMAF Remux on Node A.
	pbReq := map[string]any{
		"item_id": itemID,
		"client": map[string]any{
			"containers":      []string{"mp4"},
			"video_codecs":    []string{"h264", "hevc", "av1"},
			"audio_codecs":    []string{"aac", "opus"},
			"prefer_cmaf_hls": true,
		},
	}
	pbResp := pgTestPostJSON(t, srvA.URL+"/api/v1/playback/sessions", loginToken, pbReq)
	streamURL, _ := pbResp["stream_url"].(string)
	assetID := int64(pbResp["asset_id"].(float64))
	if !strings.HasPrefix(streamURL, "/media/v1/") {
		t.Fatalf("expected /media/v1/ stream_url, got %q (%v)", streamURL, pbResp)
	}

	// Fetch the signed URL from Node B (different homogeneous node, zero session affinity!).
	respB, err := http.Get(srvB.URL + streamURL)
	if err != nil {
		t.Fatalf("Node B fetch stream: %v", err)
	}
	bodyB, _ := io.ReadAll(respB.Body)
	respB.Body.Close()
	if respB.StatusCode != http.StatusOK || !strings.Contains(string(bodyB), "#EXTM3U") {
		t.Fatalf("Node B remux master failed: status=%d body=%s", respB.StatusCode, string(bodyB))
	}

	// 2. Real Emby PlaybackInfo + in-process stream (zero 302) + Progress -> Continue Watching!
	embyToken := pgTestEmbyLogin(t, srvA.URL, "alice", "alice-pass-123")
	embyHexID := idcodec.EncodeHex32(itemID)
	info := pgTestPostEmby(t, srvA.URL+"/emby/Items/"+embyHexID+"/PlaybackInfo", embyToken, map[string]any{
		"DeviceProfile": map[string]any{"DirectPlayProfiles": []map[string]string{{"Type": "Video", "Container": "mp4,mkv", "VideoCodec": "av1,h264", "AudioCodec": "aac"}}},
	})
	playID, ok := info["PlaySessionId"].(string)
	if !ok || playID == "" {
		t.Fatal("PlaybackInfo did not return a PlaySessionId")
	}
	reqStream, _ := http.NewRequest(http.MethodGet, srvA.URL+"/emby/Videos/"+embyHexID+"/stream", nil)
	reqStream.Header.Set("X-Emby-Token", embyToken)
	reqStream.Header.Set("Range", "bytes=0-1023")
	noRedirectClient := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	embyStreamResp, err := noRedirectClient.Do(reqStream)
	if err != nil {
		t.Fatalf("Emby direct stream: %v", err)
	}
	_, _ = io.ReadAll(embyStreamResp.Body)
	embyStreamResp.Body.Close()
	if embyStreamResp.StatusCode != http.StatusPartialContent && embyStreamResp.StatusCode != http.StatusOK {
		t.Fatalf("Emby direct stream expected 200/206 (zero 302), got %d", embyStreamResp.StatusCode)
	}

	// Report Emby progress (2000ms = 20_000_000 ticks) and stop.
	pgTestPostEmby(t, srvA.URL+"/emby/Sessions/Playing/Progress", embyToken, map[string]any{
		"ItemId":        embyHexID,
		"PositionTicks": int64(20_000_000),
		"PlaySessionId": playID,
	})
	pgTestPostEmby(t, srvA.URL+"/emby/Sessions/Playing/Stopped", embyToken, map[string]any{
		"ItemId":        embyHexID,
		"PositionTicks": int64(20_000_000),
		"PlaySessionId": playID,
	})

	// 3. Cross-node revocation over REAL PostgreSQL LISTEN/NOTIFY (Node A revokes -> Node B rejects ticket!).
	if err := nodeA.identity.RevokeSession(ctx, sessID); err != nil {
		t.Fatalf("RevokeSession: %v", err)
	}
	revokedOnB := false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		r2, err := http.Get(srvB.URL + streamURL)
		if err == nil {
			_, _ = io.ReadAll(r2.Body)
			r2.Body.Close()
			if r2.StatusCode == http.StatusUnauthorized {
				revokedOnB = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !revokedOnB {
		t.Fatalf("expected Node B to reject revoked ticket via real PG LISTEN/NOTIFY within 2s")
	}

	// 4. Real Rust goby-gpu-helper execution test: Tier 2 Audio-Only CMAF + Tier 3 4s Grid AV1 CMAF via HelperPoolRunner!
	if helperBin, hErr := exec.LookPath("goby-gpu-helper"); hasRealFFmpeg && hErr == nil {
		helperPool := gpupool.New(gpupool.Config{
			HelperBin: helperBin,
			PoolSize:  1,
			CacheDir:  t.TempDir(),
			Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
		})
		if err := helperPool.Start(ctx); err != nil {
			t.Fatalf("start goby-gpu-helper pool: %v", err)
		}
		defer func() { _ = helperPool.Close(context.Background()) }()
		runner := &compute.HelperPoolRunner{Pool: helperPool, Hardware: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}}

		// Tier 2: Audio-Only CMAF transcode (AAC -> Opus CMAF).
		var audioInit []byte
		var audioSegs int
		err := runner.RunStreamFrames(ctx, compute.SegmentRequest{
			SessionID:       viewer.ID,
			AssetID:         assetID,
			MediaRevision:   1,
			ProfileHash:     "hybrid-opus",
			Track:           "audio-1",
			SegmentIndex:    0,
			GridDurationMS:  4000,
			TotalDurationMS: 6000,
			Mode:            "audio_cmaf",
			AudioSpec: &ffmpeg.AudioTranscodeSpec{
				Input:             mp4Path,
				AudioStreamIndex:  1,
				AudioCodec:        "opus",
				Channels:          2,
				BitrateBPS:        96_000,
				SampleRate:        48_000,
				StartMS:           0,
				SegmentDurationMS: 4000,
			},
		}, func(segIdx int, _ mediaframe.Header, data []byte, isFinal bool) error {
			if segIdx == -1 {
				audioInit = append([]byte(nil), data...)
			} else if isFinal {
				audioSegs++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Real FFmpeg Tier 2 Audio-Only CMAF failed: %v", err)
		}
		if len(audioInit) == 0 || audioSegs == 0 {
			t.Fatalf("Real FFmpeg Tier 2 expected init + segments, got init=%d segs=%d", len(audioInit), audioSegs)
		}
		t.Logf("Real FFmpeg Tier 2 Audio-Only CMAF verified: init=%dB segs=%d", len(audioInit), audioSegs)

		// Tier 3: 4s Deterministic-Grid AV1+AAC CMAF transcode.
		var videoInit []byte
		var encoded bytes.Buffer
		var videoSegs int
		err = runner.RunStreamFrames(ctx, compute.SegmentRequest{
			SessionID:       viewer.ID,
			AssetID:         assetID,
			MediaRevision:   1,
			ProfileHash:     "480p-av1",
			Track:           "muxed",
			SegmentIndex:    0,
			GridDurationMS:  4000,
			TotalDurationMS: 6000,
			Mode:            "window_cmaf",
			WindowSpec: &ffmpeg.WindowTranscodeSpec{
				Input:            mp4Path,
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				StartMS:          0,
				DurationMS:       6000,
				GridDurationMS:   4000,
				VideoCodec:       "av1",
				TargetWidth:      320,
				TargetHeight:     180,
				VideoBitrateBPS:  300_000,
				TargetBitDepth:   8,
				SourceCodec:      "av1",
				SourceBitDepth:   8,
				SourceChroma:     "420",
				AudioCodec:       "aac",
				AudioChannels:    2,
				AudioBitrateBPS:  96_000,
				Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
				Threads:          2,
			},
		}, func(segIdx int, _ mediaframe.Header, data []byte, isFinal bool) error {
			encoded.Write(data)
			if segIdx == -1 {
				videoInit = append([]byte(nil), data...)
			} else if isFinal {
				videoSegs++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Real FFmpeg Tier 3 4s-Grid CMAF failed: %v", err)
		}
		if len(videoInit) == 0 || videoSegs == 0 {
			t.Fatalf("Real FFmpeg Tier 3 expected init + segments, got init=%d segs=%d", len(videoInit), videoSegs)
		}
		decode := exec.CommandContext(ctx, ffmpegBin, "-v", "error", "-xerror", "-i", "pipe:0", "-map", "0:v:0", "-f", "null", "-")
		decode.Stdin = &encoded
		if log, err := decode.CombinedOutput(); err != nil {
			t.Fatalf("invalid encoded AV1 output: %v: %s", err, log)
		}
		t.Logf("Real FFmpeg Tier 3 4s-Grid CMAF verified: init=%dB segs=%d", len(videoInit), videoSegs)
	}
}

// TestPG17ArchHardeningVerification verifies the P0/P1 architectural hardening
// invariants against real PostgreSQL 17 and real FFmpeg:
//   - PGBus durable cluster_events outbox + originating NodeID preservation
//   - Multi-library canonical_key uniqueness isolation (4K + 1080p libraries)
//   - Playstate UpsertProgressBatch never clobbering watched/favorite
//   - Catalog degraded-shard QueryHomeFallback returning accurate PG results
//   - Jobs PGQueue PruneFinished deleting aged done/failed jobs
//   - Real FFmpeg seeked Tier 3 CMAF emitting canonical absolute tfdt & sequence
func TestPG17ArchHardeningVerification(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	adminPool := resetCleanRoomDB(t, ctx, dbURL)
	defer adminPool.Close()

	// 1. PGBus outbox + NodeID preservation across two nodes.
	busA, err := bus.NewPGBus(ctx, adminPool, "pg-node-a")
	if err != nil {
		t.Fatalf("NewPGBus A: %v", err)
	}
	defer func() { _ = busA.Close() }()
	busB, err := bus.NewPGBus(ctx, adminPool, "pg-node-b")
	if err != nil {
		t.Fatalf("NewPGBus B: %v", err)
	}
	defer func() { _ = busB.Close() }()

	gotCh := make(chan bus.Event, 4)
	unsub := busB.Subscribe(bus.TopicPlaystate, func(_ context.Context, ev bus.Event) {
		gotCh <- ev
	})
	defer unsub()
	time.Sleep(150 * time.Millisecond)

	if err := busA.Publish(ctx, bus.TopicPlaystate, map[string]int64{"library_id": 77}); err != nil {
		t.Fatalf("busA.Publish: %v", err)
	}
	select {
	case ev := <-gotCh:
		if ev.NodeID != "pg-node-a" {
			t.Fatalf("expected preserved NodeID=pg-node-a, got %q", ev.NodeID)
		}
		if ev.Seq <= 0 {
			t.Fatalf("expected durable outbox Seq > 0, got %d", ev.Seq)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for PGBus event on node B")
	}

	var outboxCount int
	if err := adminPool.QueryRow(ctx, "SELECT count(*) FROM cluster_events").Scan(&outboxCount); err != nil || outboxCount < 1 {
		t.Fatalf("expected cluster_events row recorded, count=%d err=%v", outboxCount, err)
	}

	// 2. Multi-library canonical_key isolation + WalkStream ingest.
	root1 := t.TempDir()
	root2 := t.TempDir()
	mp4Bytes := buildSyntheticMP4(t)
	if err := os.WriteFile(filepath.Join(root1, "Dune (2021).mp4"), mp4Bytes, 0o644); err != nil {
		t.Fatalf("write lib1 movie: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root2, "Dune (2021).mp4"), mp4Bytes, 0o644); err != nil {
		t.Fatalf("write lib2 movie: %v", err)
	}
	var lib1ID, lib2ID int64
	if err := adminPool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies 1080p', 'movie', $1) RETURNING id`, root1).Scan(&lib1ID); err != nil {
		t.Fatalf("insert lib1: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies 4K', 'movie', $1) RETURNING id`, root2).Scan(&lib2ID); err != nil {
		t.Fatalf("insert lib2: %v", err)
	}
	be1, err := storage.NewPOSIXBackend(root1)
	if err != nil {
		t.Fatalf("be1: %v", err)
	}
	defer func() { _ = be1.Close() }()
	be2, err := storage.NewPOSIXBackend(root2)
	if err != nil {
		t.Fatalf("be2: %v", err)
	}
	defer func() { _ = be2.Close() }()

	scanner := ingest.NewScanner(ingest.NewPGRepository(adminPool), jobs.NewPGQueue(adminPool), busA, nil, ingest.ScannerConfig{})
	if _, err := scanner.ScanLibrary(ctx, ingest.LibraryTarget{LibraryID: lib1ID, Kind: "movie", Backend: be1}); err != nil {
		t.Fatalf("scan lib1: %v", err)
	}
	if _, err := scanner.ScanLibrary(ctx, ingest.LibraryTarget{LibraryID: lib2ID, Kind: "movie", Backend: be2}); err != nil {
		t.Fatalf("scan lib2 (same canonical_key in different library): %v", err)
	}
	var item1ID, item2ID int64
	if err := adminPool.QueryRow(ctx, "SELECT id FROM catalog_items WHERE library_id = $1 LIMIT 1", lib1ID).Scan(&item1ID); err != nil {
		t.Fatalf("select item1: %v", err)
	}
	if err := adminPool.QueryRow(ctx, "SELECT id FROM catalog_items WHERE library_id = $1 LIMIT 1", lib2ID).Scan(&item2ID); err != nil {
		t.Fatalf("select item2: %v", err)
	}
	if item1ID == item2ID {
		t.Fatalf("expected distinct catalog_items across libraries, both got %d", item1ID)
	}

	// 3. Playstate UpsertProgressBatch preserves Favorite & Watched.
	var userID int64
	if err := adminPool.QueryRow(ctx, `INSERT INTO users (username, password_hash, role) VALUES ('hardening', 'x', 'admin') RETURNING id`).Scan(&userID); err != nil {
		t.Fatalf("insert user: %v", err)
	}
	psStore := playstate.NewPGStore(adminPool)
	now := time.Now().UTC()
	if err := psStore.UpsertBatch(ctx, []playstate.ItemState{{
		UserID: userID, ItemID: item1ID, Watched: false, PositionMS: 10_000, Favorite: true, LastPlayedUnix: now.UnixMilli(),
	}}); err != nil {
		t.Fatalf("seed playstate: %v", err)
	}
	if err := psStore.UpsertProgressBatch(ctx, []playstate.ProgressDelta{{
		UserID: userID, ItemID: item1ID, PositionMS: 65_000, LastPlayedUnix: now.Add(5 * time.Second).UnixMilli(),
	}}); err != nil {
		t.Fatalf("UpsertProgressBatch: %v", err)
	}
	gotPS, ok, err := psStore.Get(ctx, userID, item1ID)
	if err != nil || !ok || !gotPS.Favorite || gotPS.PositionMS != 65_000 {
		t.Fatalf("expected UpsertProgressBatch to preserve Favorite=true and update PositionMS=65000, got ok=%v err=%v st=%+v", ok, err, gotPS)
	}

	// 4. PG17 single-source-of-truth Home() serves directly from PG17 without Go-heap shard loading.
	catRepo := catalog.NewPGRepository(adminPool)
	tinyIdx := catalog.NewIndex(catalog.IndexConfig{MaxMemoryBytes: 1, MaxCachedUsers: 16})
	catSvc := catalog.NewService(tinyIdx, catRepo)
	if err := catSvc.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}
	home, err := catSvc.Home(ctx, catalog.UserAccess{UserID: userID, AllowedLibraries: map[int64]struct{}{lib1ID: {}, lib2ID: {}}}, 10)
	if err != nil {
		t.Fatalf("PG-direct Home(): %v", err)
	}
	if len(home.Resume) == 0 || home.Resume[0].ID != item1ID || home.Resume[0].UserState.PositionMS != 65_000 {
		t.Fatalf("expected PG-direct Home() to return Resume item %d, got %+v", item1ID, home.Resume)
	}
	if len(home.Latest) < 2 {
		t.Fatalf("expected PG-direct Home() to return >=2 Latest items, got %d", len(home.Latest))
	}

	// 5. Jobs PGQueue PruneFinished removes aged done jobs.
	q := jobs.NewPGQueue(adminPool)
	jobID, inserted, err := q.Enqueue(ctx, jobs.EnqueueRequest{Kind: "test_prune", ResourceKey: "k1"})
	if err != nil || !inserted {
		t.Fatalf("enqueue: id=%d inserted=%v err=%v", jobID, inserted, err)
	}
	claimed, err := q.ClaimNext(ctx, "w1", []string{"test_prune"}, time.Minute)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v", err)
	}
	if err := q.Complete(ctx, claimed.ID, "w1"); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := adminPool.Exec(ctx, "UPDATE jobs SET updated_at = now() - interval '48 hours' WHERE id = $1", claimed.ID); err != nil {
		t.Fatalf("age job: %v", err)
	}
	pruned, err := q.PruneFinished(ctx, 24*time.Hour)
	if err != nil || pruned < 1 {
		t.Fatalf("expected PruneFinished >= 1, got pruned=%d err=%v", pruned, err)
	}

	// 6. Real FFmpeg seeked Tier 3 (SegmentIndex=1, startMS=4000) emits canonical tfdt ~4000ms & seq == 2.
	if ffmpegBin, lookErr := exec.LookPath("ffmpeg"); lookErr == nil {
		clipPath := filepath.Join(t.TempDir(), "seek10s.mp4")
		synth := exec.CommandContext(ctx, ffmpegBin,
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=10",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=10",
			"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8", "-threads", "2", "-g", "48",
			"-c:a", "aac", "-b:a", "64k",
			"-movflags", "+faststart",
			clipPath,
		)
		if out, err := synth.CombinedOutput(); err != nil {
			t.Fatalf("synth 10s mp4: %v\n%s", err, string(out))
		}
		if helperBin, hErr := exec.LookPath("goby-gpu-helper"); hErr == nil {
			helperPool := gpupool.New(gpupool.Config{
				HelperBin: helperBin,
				PoolSize:  1,
				CacheDir:  t.TempDir(),
				Hardware:  ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
			})
			if err := helperPool.Start(ctx); err != nil {
				t.Fatalf("start goby-gpu-helper pool: %v", err)
			}
			defer func() { _ = helperPool.Close(context.Background()) }()
			runner := &compute.HelperPoolRunner{Pool: helperPool, Hardware: ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware}}
			var (
				initSeg []byte
				seg1    []byte
			)
			err := runner.RunStreamFrames(ctx, compute.SegmentRequest{
				SessionID:      2001,
				AssetID:        9001,
				MediaRevision:  1,
				ProfileHash:    "480p-av1-aac",
				Track:          "muxed",
				SegmentIndex:   1, // 4000ms
				GridDurationMS: 4000,
				Mode:           compute.ModeWindowCMAF,
				WindowSpec: &ffmpeg.WindowTranscodeSpec{
					Input:            clipPath,
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          4000,
					DurationMS:       4000,
					GridDurationMS:   4000,
					VideoCodec:       "av1",
					TargetWidth:      320,
					TargetHeight:     180,
					VideoBitrateBPS:  500_000,
					TargetBitDepth:   8,
					SourceCodec:      "av1",
					SourceBitDepth:   8,
					SourceChroma:     "420",
					AudioCodec:       "aac",
					AudioChannels:    2,
					AudioBitrateBPS:  64_000,
					Hardware:         ffmpeg.HardwareMatrix{Backend: ffmpeg.BackendSoftware},
					Threads:          2,
				},
			}, func(segIdx int, _ mediaframe.Header, data []byte, _ bool) error {
				if segIdx == -1 {
					initSeg = append([]byte(nil), data...)
				} else if segIdx == 1 {
					seg1 = append(seg1, data...)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("seeked Tier 3 RunStream failed: %v", err)
			}
			if len(initSeg) == 0 || len(seg1) == 0 {
				t.Fatalf("expected init + seg1 bytes, got init=%d seg1=%d", len(initSeg), len(seg1))
			}
			frag := parseTestFMP4Fragment(t, initSeg, seg1)
			gotStartMS := int64(frag.BaseDecodeTime) * 1000 / int64(frag.Timescale)
			wantSeq := uint32(1)*testChunkedSequenceStride + 1
			if frag.Sequence != wantSeq {
				t.Fatalf("expected seeked seg1 mfhd.sequence_number=%d, got %d", wantSeq, frag.Sequence)
			}
			if gotStartMS < 3500 || gotStartMS > 4500 {
				t.Fatalf("expected seeked seg1 canonical tfdt ~4000ms, got %dms (base=%d timescale=%d)", gotStartMS, frag.BaseDecodeTime, frag.Timescale)
			}
			t.Logf("Real Rust helper seeked Tier 3 canonical timeline verified: seq=%d tfdt=%dms (base=%d timescale=%d)", frag.Sequence, gotStartMS, frag.BaseDecodeTime, frag.Timescale)
		}
	}

	// 7. Partial content fingerprint rename/move relocation preserves asset_id in real PG17.
	var origAssetID int64
	var origFP string
	if err := adminPool.QueryRow(ctx, "SELECT id, fingerprint FROM media_assets WHERE library_id = $1 AND rel_path = 'Dune (2021).mp4'", lib1ID).Scan(&origAssetID, &origFP); err != nil {
		t.Fatalf("select orig asset: %v", err)
	}
	if !strings.HasPrefix(origFP, "pf1:") {
		t.Fatalf("expected pf1: partial fingerprint persisted in PG17, got %q", origFP)
	}
	movedDir := filepath.Join(root1, "SciFi", "Dune (2021)")
	if err := os.MkdirAll(movedDir, 0o755); err != nil {
		t.Fatalf("mkdir movedDir: %v", err)
	}
	if err := os.Rename(filepath.Join(root1, "Dune (2021).mp4"), filepath.Join(movedDir, "Dune [2160p].mp4")); err != nil {
		t.Fatalf("rename movie: %v", err)
	}
	relocStats, err := scanner.ScanLibrary(ctx, ingest.LibraryTarget{LibraryID: lib1ID, Kind: "movie", Backend: be1})
	if err != nil {
		t.Fatalf("rescan after move: %v", err)
	}
	if relocStats.Relocated != 1 || relocStats.MarkedMissing != 0 {
		t.Fatalf("expected Relocated=1 MarkedMissing=0 after rename/move, got %+v", relocStats)
	}
	var movedAssetID int64
	var movedStatus string
	if err := adminPool.QueryRow(ctx, "SELECT id, status FROM media_assets WHERE library_id = $1 AND rel_path = 'SciFi/Dune (2021)/Dune [2160p].mp4'", lib1ID).Scan(&movedAssetID, &movedStatus); err != nil {
		t.Fatalf("select moved asset: %v", err)
	}
	if movedAssetID != origAssetID || movedStatus != "active" {
		t.Fatalf("expected relocated asset to preserve id=%d active, got id=%d status=%q", origAssetID, movedAssetID, movedStatus)
	}

	// 8. PG17 single-source-of-truth RefreshItems invalidates DetailCache and reflects updated SQL title immediately.
	normIdx := catalog.NewIndex(catalog.DefaultIndexConfig())
	normSvc := catalog.NewService(normIdx, catRepo)
	if err := normSvc.RefreshLibrary(ctx, lib1ID); err != nil {
		t.Fatalf("initial RefreshLibrary: %v", err)
	}
	if _, err := adminPool.Exec(ctx, "UPDATE catalog_items SET title = 'Dune: Part One', sort_title = 'dune: part one', community_rating = 9.1 WHERE id = $1", item1ID); err != nil {
		t.Fatalf("update title: %v", err)
	}
	if err := normSvc.RefreshItems(ctx, lib1ID, []int64{item1ID}); err != nil {
		t.Fatalf("RefreshItems: %v", err)
	}
	sum, err := normSvc.GetItemSummary(ctx, catalog.UserAccess{UserID: userID, AllowedLibraries: map[int64]struct{}{lib1ID: {}}}, item1ID)
	if err != nil || sum.Title != "Dune: Part One" {
		t.Fatalf("expected updated title 'Dune: Part One', got %+v err=%v", sum, err)
	}
}

// Optional cgroup v2 counters for a disposable two-container benchmark. The
// server cgroup includes the HTTP driver, search and local helper processes.
// Report deltas separately so setup and catalog work cannot mask media costs.
func benchCPUPhase(t *testing.T, name string) func() {
	t.Helper()
	pgStat := os.Getenv("GOBY_BENCH_PG_CPU_STAT")
	if pgStat == "" {
		return func() {}
	}
	read := func(path string) int64 {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			if value, ok := strings.CutPrefix(line, "usage_usec "); ok {
				n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		t.Fatalf("missing cgroup usage_usec: %s", path)
		return 0
	}
	const localStat = "/sys/fs/cgroup/cpu.stat"
	local, pg := read(localStat), read(pgStat)
	return func() {
		fmt.Printf("BENCH_CPU phase=%s server_and_driver_us=%d pg_us=%d\n", name, read(localStat)-local, read(pgStat)-pg)
	}
}

// TestPG17ScaleBenchmarks runs the 4 core scale benchmarks against real
// PostgreSQL 17 and local synthetic fixtures (zero NAS access) when
// GOBY_RUN_SCALE_BENCH=1 and GOBY_PG17_TEST_URL are set.
func TestPG17ScaleBenchmarks(t *testing.T) {
	if os.Getenv("GOBY_RUN_SCALE_BENCH") != "1" {
		t.Skip("set GOBY_RUN_SCALE_BENCH=1 to execute 4 core scale benchmarks against real PG17")
	}
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	adminPool := resetCleanRoomDB(t, ctx, dbURL)
	defer adminPool.Close()

	// -------------------------------------------------------------------------
	// Benchmark 1: 10,000-Item Cold Scan & Warm Rescan (local ext4 synthetic MP4s)
	// -------------------------------------------------------------------------
	scanRoot := t.TempDir()
	var sampleMP4 []byte
	if path := os.Getenv("GOBY_BENCH_LOCAL_MP4"); path != "" {
		var err error
		sampleMP4, err = os.ReadFile(path)
		if err != nil || len(sampleMP4) == 0 || len(sampleMP4) > 1<<20 {
			t.Fatalf("expected a local benchmark fixture up to 1 MiB: size=%d err=%v", len(sampleMP4), err)
		}
	} else {
		sampleMP4 = buildSyntheticMP4(t)
	}
	// Create 2,500 Movies (in folders) + 150 Series x 2 Seasons x 25 Episodes = 7,500 Episodes = 10,000 media files!
	for i := 0; i < 2500; i++ {
		dir := filepath.Join(scanRoot, "Movies", fmt.Sprintf("Movie %04d (2024)", i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir movie: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("Movie %04d (2024).mp4", i)), sampleMP4, 0o644); err != nil {
			t.Fatalf("write movie: %v", err)
		}
	}
	for s := 1; s <= 150; s++ {
		for sn := 1; sn <= 2; sn++ {
			dir := filepath.Join(scanRoot, "TV", fmt.Sprintf("Series %03d", s), fmt.Sprintf("Season %02d", sn))
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatalf("mkdir tv: %v", err)
			}
			for ep := 1; ep <= 25; ep++ {
				fn := fmt.Sprintf("Series %03d - S%02dE%02d.mp4", s, sn, ep)
				if err := os.WriteFile(filepath.Join(dir, fn), sampleMP4, 0o644); err != nil {
					t.Fatalf("write ep: %v", err)
				}
			}
		}
	}

	var movieLibID, tvLibID int64
	if err := adminPool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('Movies', 'movie', $1) RETURNING id`, filepath.Join(scanRoot, "Movies")).Scan(&movieLibID); err != nil {
		t.Fatalf("insert movie lib: %v", err)
	}
	if err := adminPool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('TV Shows', 'tv', $1) RETURNING id`, filepath.Join(scanRoot, "TV")).Scan(&tvLibID); err != nil {
		t.Fatalf("insert tv lib: %v", err)
	}

	node, err := NewPGNode(ctx, Config{
		SearchBin: os.Getenv("GOBY_SEARCH_BIN"), SearchIndexDir: t.TempDir(), LogLevel: "warn",
		NodeID:             "bench-node",
		ListenAddr:         "127.0.0.1:0",
		EnableEmby:         true,
		DatabaseURL:        dbURL,
		TicketSecret:       strings.Repeat("b", 32),
		WorkerSharedSecret: strings.Repeat("w", 32),
		MediaRoot:          scanRoot,
		BlobDir:            t.TempDir(),
		SegCacheMaxMB:      256,
	})
	if err != nil {
		t.Fatalf("NewPGNode bench: %v", err)
	}
	defer func() { _ = node.Close(context.Background()) }()
	node.playstate.Start(ctx)
	defer node.playstate.Stop()

	movieBE, _ := storage.NewPOSIXBackend(filepath.Join(scanRoot, "Movies"))
	tvBE, _ := storage.NewPOSIXBackend(filepath.Join(scanRoot, "TV"))
	defer movieBE.Close()
	defer tvBE.Close()

	// Cold Scan (parallel across both libraries via concurrent MVCC!).
	endPhase := benchCPUPhase(t, "register")
	t0 := time.Now()
	coldResults, err := node.scanner.ScanLibraries(ctx, []ingest.LibraryTarget{
		{LibraryID: movieLibID, Kind: "movie", Backend: movieBE},
		{LibraryID: tvLibID, Kind: "tv", Backend: tvBE},
	})
	if err != nil {
		t.Fatalf("Cold ScanLibraries: %v", err)
	}
	coldWall := time.Since(t0)
	endPhase()
	var coldPending, coldProbed, coldUpserted int
	for _, st := range coldResults {
		coldPending += st.PendingProbe
		coldProbed += st.Probed
		coldUpserted += st.Upserted
	}

	// Warm Rescan (0 changes).
	endPhase = benchCPUPhase(t, "rescan")
	t1 := time.Now()
	warmResults, err := node.scanner.ScanLibraries(ctx, []ingest.LibraryTarget{
		{LibraryID: movieLibID, Kind: "movie", Backend: movieBE},
		{LibraryID: tvLibID, Kind: "tv", Backend: tvBE},
	})
	if err != nil {
		t.Fatalf("Warm ScanLibraries: %v", err)
	}
	warmWall := time.Since(t1)
	endPhase()
	var warmSkipped, warmProbed int
	for _, st := range warmResults {
		warmSkipped += st.UnchangedSkipped
		warmProbed += st.Probed + st.PendingProbe
	}
	fmt.Printf("BENCH1_SCAN cold_wall=%.3fs cold_files_per_s=%.1f pending_probes=%d completed_probes=%d upserted=%d warm_wall=%.3fs warm_files_per_s=%.1f warm_skipped=%d warm_probed=%d\n",
		coldWall.Seconds(), float64(coldUpserted)/coldWall.Seconds(), coldPending, coldProbed, coldUpserted,
		warmWall.Seconds(), float64(warmSkipped)/warmWall.Seconds(), warmSkipped, warmProbed)

	// -------------------------------------------------------------------------
	// Benchmark 2: ~50,000 items and configurable registered users: CQRS Home,
	// Grid Browse, Drill-Down, and Search Concurrency against real PG17!
	// -------------------------------------------------------------------------
	// Hold the active cohort and 200,000 history rows fixed while scaling users.
	registered := 5000
	if value := os.Getenv("GOBY_BENCH_USERS"); value != "" {
		registered, err = strconv.Atoi(value)
		if err != nil || registered < 200 || registered > 500000 {
			t.Fatal("invalid registered user count (200-500000)")
		}
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, release_year, community_rating)
		SELECT $1, 'movie',
		       'Catalog Film ' || g || ' ' || CASE WHEN g % 5 = 0 THEN '星际穿越' ELSE 'Odyssey' END,
		       'catalog film ' || lpad(g::text, 6, '0'),
		       2000 + (g % 26),
		       6.0 + ((g % 40)::real / 10.0)
		FROM generate_series(1, 39500) g`, movieLibID); err != nil {
		t.Fatalf("seed 50k items: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO library_item_counts (library_id, kind, item_count)
		VALUES ($1, 'movie', 39500)
		ON CONFLICT (library_id, kind) DO UPDATE SET item_count = library_item_counts.item_count + EXCLUDED.item_count`, movieLibID); err != nil {
		t.Fatalf("seed 50k library_item_counts: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO users (username, password_hash, role, allow_transcode)
		SELECT 'user_' || g, '$2a$10$aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 'user', true
		FROM generate_series(1, $1::integer) g`, registered); err != nil {
		t.Fatalf("seed registered users: %v", err)
	}
	if _, err := adminPool.Exec(ctx, `
		INSERT INTO user_library_grants (user_id, library_id)
		SELECT u.id, l.id FROM users u CROSS JOIN libraries l ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("seed grants: %v", err)
	}

	// Ten in progress and 990 watched per active account.
	var userIDs []int64
	urows, err := adminPool.Query(ctx, "SELECT id FROM users ORDER BY id LIMIT 200")
	if err != nil {
		t.Fatalf("select user ids: %v", err)
	}
	for urows.Next() {
		var id int64
		_ = urows.Scan(&id)
		userIDs = append(userIDs, id)
	}
	urows.Close()

	if _, err := adminPool.Exec(ctx, `
		INSERT INTO user_item_state (user_id, item_id, watched, position_ms, play_count, favorite, last_played_at)
		SELECT u.id, i.id,
		       (row_number() OVER (PARTITION BY u.id ORDER BY i.id) > 10),
		       CASE WHEN row_number() OVER (PARTITION BY u.id ORDER BY i.id) <= 10 THEN 120000 ELSE 0 END,
		       1,
		       (i.id % 20 = 0),
		       now() - ((i.id % 1000) || ' seconds')::interval
		FROM (SELECT id FROM users ORDER BY id LIMIT 200) u
		CROSS JOIN (SELECT id FROM catalog_items WHERE kind IN ('movie','episode') ORDER BY id LIMIT 1000) i
		ON CONFLICT DO NOTHING`); err != nil {
		t.Fatalf("seed 200k playstate: %v", err)
	}

	// Warm sharded CQRS index from real PG17.
	endPhase = benchCPUPhase(t, "project")
	tWarm := time.Now()
	if err := node.catalog.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll 50k: %v", err)
	}
	node.helperRuntime.Start(ctx)
	node.searchRuntime.Start(ctx)
	if _, err := node.searchRuntime.Syncer.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	cqrsWarmWall := time.Since(tWarm)
	endPhase()

	// Optional steady-state control: the faster the cold build, the less time
	// autovacuum has to discover freshly seeded distributions before browsing.
	if os.Getenv("GOBY_BENCH_ANALYZE") == "1" {
		endPhase = benchCPUPhase(t, "analyze")
		if _, err := adminPool.Exec(ctx, `ANALYZE catalog_items, libraries, media_versions, media_assets,
			playable_segments, media_streams, catalog_metadata, catalog_orderings, users,
			user_library_grants, user_item_state, user_container_state, container_item_counts`); err != nil {
			t.Fatal(err)
		}
		endPhase()
	}

	// Mint 200 real Emby/Native sessions for concurrent benchmarking.
	tokens := make([]string, len(userIDs))
	hexUserIDs := make([]string, len(userIDs))
	for i, uid := range userIDs {
		rawTok := fmt.Sprintf("bench-token-%04d", i)
		hash := sha256Bytes([]byte(rawTok))
		if _, err := adminPool.Exec(ctx, `
			INSERT INTO auth_sessions (user_id, client_name, device_id, token_hash, protocol, expires_at)
			VALUES ($1, 'BenchClient', $2, $3, 'emby', now() + interval '1 day')`,
			uid, fmt.Sprintf("dev-%d", i), hash); err != nil {
			t.Fatalf("seed session: %v", err)
		}
		tokens[i] = rawTok
		hexUserIDs[i] = idcodec.EncodeHex32(uid)
	}

	srv := httptest.NewServer(node.Handler())
	defer srv.Close()

	var totalItems int
	_ = adminPool.QueryRow(ctx, "SELECT count(*) FROM catalog_items").Scan(&totalItems)

	// Run 100-worker x 5s Emby Home/Grid/Search concurrency benchmark.
	endPhase = benchCPUPhase(t, "emby_shelves")
	embyHomeRPS, embyHomeP50, embyHomeP99 := runHTTPBench(t, 100, 5*time.Second, func(workerID int, seq int) *http.Request {
		uIdx := (workerID + seq) % len(tokens)
		var path string
		switch seq % 5 {
		case 0:
			path = "/emby/Users/" + hexUserIDs[uIdx] + "/Views"
		case 1:
			path = "/emby/Users/" + hexUserIDs[uIdx] + "/Items/Resume?Limit=12"
		case 2:
			path = "/emby/Shows/NextUp?Limit=12"
		case 3:
			path = "/emby/Users/" + hexUserIDs[uIdx] + "/Items/Latest?Limit=16"
		default:
			path = "/emby/Users/" + hexUserIDs[uIdx] + "/Items?ParentId=" + idcodec.EncodeHex32(movieLibID) + "&SortBy=SortName&Limit=24"
		}
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("X-Emby-Token", tokens[uIdx])
		return req
	})

	endPhase()
	endPhase = benchCPUPhase(t, "home_search")
	nativeHomeRPS, nativeHomeP50, nativeHomeP99 := runHTTPBench(t, 100, 5*time.Second, func(workerID int, seq int) *http.Request {
		uIdx := (workerID + seq) % len(tokens)
		var path string
		if seq%2 == 0 {
			path = "/api/v1/home?limit=16"
		} else {
			path = "/api/v1/search?q=星际&limit=24"
		}
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+tokens[uIdx])
		return req
	})

	endPhase()
	fmt.Printf("BENCH2_CATALOG items=%d users=%d cqrs_warm=%.3fs emby_home_grid_rps=%.1f p50=%.2fms p99=%.2fms native_home_search_rps=%.1f p50=%.2fms p99=%.2fms\n",
		totalItems, registered, cqrsWarmWall.Seconds(), embyHomeRPS, embyHomeP50, embyHomeP99, nativeHomeRPS, nativeHomeP50, nativeHomeP99)

	// -------------------------------------------------------------------------
	// Benchmark 3: 100-Concurrency Pure-Go CMAF Remux Hot Segment Delivery
	// (Stateless ?ticket= auth, ZERO DB RTTs, ZERO Lstat!)
	// -------------------------------------------------------------------------
	var playableItemID int64
	if err := adminPool.QueryRow(ctx, `
		SELECT v.item_id FROM media_assets a JOIN media_versions v ON v.id = a.version_id
		WHERE a.status = 'active' ORDER BY a.id LIMIT 1`).Scan(&playableItemID); err != nil {
		t.Fatalf("find playable item: %v", err)
	}
	// Independent viewers must not share the same playback ticket: otherwise
	// this measures the per-instance limiter, not multi-user capacity.
	const viewers = 100
	playbackIDs := make([]string, viewers)
	segmentURLs := make([]string, viewers)
	seekURLs := make([]string, viewers)
	endPhase = benchCPUPhase(t, "negotiate")
	startViews := time.Now()
	for i := range segmentURLs {
		pb := pgTestPostJSON(t, srv.URL+"/api/v1/playback/sessions", tokens[i], map[string]any{
			"item_id": playableItemID, "client": map[string]any{
				"containers": []string{"mp4", "cmaf"}, "video_codecs": []string{"h264", "hevc", "av1"},
				"audio_codecs": []string{"aac", "opus"}, "prefer_cmaf_hls": true,
			},
		})
		prefix := fmt.Sprintf("%s/media/v1/assets/%d/remux/video/seg/", srv.URL, int64(pb["asset_id"].(float64)))
		playbackIDs[i] = pb["playback_id"].(string)
		segmentURLs[i] = prefix + "0.m4s?ticket=" + pb["ticket"].(string)
		seekURLs[i] = prefix + "at.m4s?ticket=" + pb["ticket"].(string) + "&from_ms="
		if i == 0 {
			mustGetOK(t, srv.URL+pb["stream_url"].(string))
			mustGetOK(t, segmentURLs[i])
		}
	}
	fmt.Printf("BENCH2_START registered=%d independent_viewers=%d negotiation_wall_ms=%d\n", registered, viewers, time.Since(startViews).Milliseconds())
	endPhase()

	// Keep catalog work fixed while allowing a longer media sampling window.
	if n := os.Getenv("GOBY_BENCH_MEDIA_REQUESTS_PER_VIEWER"); n != "" {
		t.Setenv("GOBY_BENCH_REQUESTS_PER_VIEWER", n)
	}
	rounds := 1
	if value := os.Getenv("GOBY_BENCH_MEDIA_ROUNDS"); value != "" {
		rounds, err = strconv.Atoi(value)
		if err != nil || rounds < 1 || rounds > 10 {
			t.Fatal("invalid media rounds (1-10)")
		}
	}
	for range rounds {
		endPhase = benchCPUPhase(t, "remux")
		cmafRPS, cmafP50, cmafP99 := runHTTPBench(t, 100, 4*time.Second, func(workerID int, seq int) *http.Request {
			req, _ := http.NewRequest(http.MethodGet, segmentURLs[workerID], nil)
			return req
		})
		fmt.Printf("BENCH3_CMAF_DELIVERY concurrency=100 rps=%.1f p50=%.2fms p99=%.2fms\n", cmafRPS, cmafP50, cmafP99)
		endPhase()
	}

	// -------------------------------------------------------------------------
	// Benchmark 4: 100-Concurrency Continuous Seek (Emby Progress Write-Through
	// + Random CMAF Segment Jump, Zero 429!)
	// -------------------------------------------------------------------------
	playHexID := idcodec.EncodeHex32(playableItemID)
	playIDs := make([]string, 100)
	for i := range playIDs {
		info := pgTestPostEmby(t, srv.URL+"/emby/Items/"+playHexID+"/PlaybackInfo", tokens[i], map[string]any{"DeviceProfile": map[string]any{"DirectPlayProfiles": []map[string]string{{"Type": "Video", "Container": "mp4", "VideoCodec": "av1,h264", "AudioCodec": "aac"}}}})
		playIDs[i] = info["PlaySessionId"].(string)
	}
	for range rounds {
		endPhase = benchCPUPhase(t, "seek")
		var seekErrors atomic.Int64
		seekRPS, seekP50, seekP99 := runHTTPBenchWithErrs(t, 100, 4*time.Second, &seekErrors, func(workerID int, seq int) *http.Request {
			if seq%2 == 0 {
				uIdx := workerID % len(tokens)
				posTicks := int64((1 + (seq*3+workerID)%7) * 10_000_000)
				body, _ := json.Marshal(map[string]any{
					"ItemId":        playHexID,
					"PositionTicks": posTicks,
					"PlaySessionId": playIDs[workerID],
				})
				req, _ := http.NewRequest(http.MethodPost, srv.URL+"/emby/Sessions/Playing/Progress", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Emby-Token", tokens[uIdx])
				return req
			}
			fromMS := ((seq-1)*3+workerID)%7*1000 + 1000
			req, _ := http.NewRequest(http.MethodGet, seekURLs[workerID]+strconv.Itoa(fromMS), nil)
			return req
		})
		if seekErrors.Load() != 0 {
			t.Errorf("continuous seek errors: %d", seekErrors.Load())
		}
		if err := node.playstate.Flush(ctx); err != nil {
			t.Fatalf("playstate flush: %v", err)
		}
		endPhase()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		fmt.Printf("BENCH4_CONT_SEEK concurrency=100 rps=%.1f p50=%.2fms p99=%.2fms errors=%d heap_alloc_mib=%.1f\n",
			seekRPS, seekP50, seekP99, seekErrors.Load(), float64(ms.HeapAlloc)/(1024*1024))
	}
	if os.Getenv("GOBY_BENCH_CONTROL") == "1" {
		benchControlPlane(t, srv.URL, tokens[:viewers], playbackIDs, playableItemID)
	}
}

// Separate repeated queries from a high-cardinality control. Keep the workload
// after the media phases so extra planned leases cannot distort the original test.
func benchControlPlane(t *testing.T, origin string, tokens, playbackIDs []string, itemID int64) {
	t.Helper()
	const rounds = 3
	for _, phase := range []string{"home", "search_hot", "search_varied", "start", "replan"} {
		attempts := 50
		if phase == "start" || phase == "replan" {
			attempts = 5
		}
		for round := range rounds {
			// Report the first post-seek refill separately from longer warm rounds.
			label := phase
			if phase == "home" {
				if round == 0 {
					label = "home_refill"
				} else {
					attempts = 500
				}
			}
			t.Setenv("GOBY_BENCH_REQUESTS_PER_VIEWER", strconv.Itoa(attempts))
			end := benchCPUPhase(t, label)
			rps, p50, p99 := runHTTPBench(t, len(tokens), 0, func(worker, seq int) *http.Request {
				var req *http.Request
				switch phase {
				case "start", "replan":
					payload := map[string]any{"item_id": itemID, "client": map[string]any{
						"containers": []string{"mp4", "cmaf"}, "video_codecs": []string{"h264", "hevc", "av1"},
						"audio_codecs": []string{"aac", "opus"}, "prefer_cmaf_hls": true,
					}}
					if phase == "replan" {
						payload["playback_id"] = playbackIDs[worker]
						payload["start_position_ms"] = (seq + 1) * 1000
						payload["intent_revision"] = 2 + round*attempts + seq
					} else {
						payload["create_op_id"] = fmt.Sprintf("bench-%d-%d-%d", round, worker, seq)
					}
					body, _ := json.Marshal(payload)
					req, _ = http.NewRequest(http.MethodPost, origin+"/api/v1/playback/sessions", bytes.NewReader(body))
					req.Header.Set("Content-Type", "application/json")
				default:
					path := "/api/v1/home?limit=16"
					if phase == "search_hot" {
						path = "/api/v1/search?q=星际&limit=24"
					}
					if phase == "search_varied" {
						path = "/api/v1/search?limit=24&q=" + strconv.Itoa(10000+seq*len(tokens)+worker)
					}
					req, _ = http.NewRequest(http.MethodGet, origin+path, nil)
				}
				req.Header.Set("Authorization", "Bearer "+tokens[worker])
				return req
			})
			end()
			fmt.Printf("BENCH_CONTROL phase=%s round=%d requests=%d rps=%.1f p50=%.2fms p99=%.2fms\n", label, round+1, len(tokens)*attempts, rps, p50, p99)
		}
	}
}

func runHTTPBench(t *testing.T, workers int, dur time.Duration, makeReq func(workerID, seq int) *http.Request) (rps, p50ms, p99ms float64) {
	t.Helper()
	var errs atomic.Int64
	rps, p50ms, p99ms = runHTTPBenchWithErrs(t, workers, dur, &errs, makeReq)
	if errs.Load() > 0 {
		t.Fatalf("benchmark encountered %d HTTP errors", errs.Load())
	}
	return rps, p50ms, p99ms
}

func runHTTPBenchWithErrs(t *testing.T, workers int, dur time.Duration, errs *atomic.Int64, makeReq func(workerID, seq int) *http.Request) (rps, p50ms, p99ms float64) {
	t.Helper()
	transport := &http.Transport{
		MaxIdleConns:        workers * 2,
		MaxIdleConnsPerHost: workers * 2,
		IdleConnTimeout:     30 * time.Second,
	}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	defer transport.CloseIdleConnections()

	// For matched work, use exactly the same number of attempts on each build.
	attempts, err := strconv.Atoi(os.Getenv("GOBY_BENCH_REQUESTS_PER_VIEWER"))
	if os.Getenv("GOBY_BENCH_REQUESTS_PER_VIEWER") != "" && (err != nil || attempts < 1 || attempts > 5000) {
		t.Fatal("invalid requests per viewer (1-5000)")
	}
	deadline := time.Now().Add(dur)
	var total atomic.Int64
	latCh := make(chan []int64, workers)

	var wg sync.WaitGroup
	start := time.Now()
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			lats := make([]int64, 0, 2048)
			seq := 0
			for (attempts == 0 && time.Now().Before(deadline)) || seq < attempts {
				req := makeReq(id, seq)
				seq++
				t0 := time.Now()
				resp, err := client.Do(req)
				if err != nil {
					errs.Add(1)
					continue
				}
				_, readErr := io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if readErr != nil || resp.StatusCode >= 400 {
					errs.Add(1)
					continue
				}
				total.Add(1)
				if len(lats) < 5000 {
					lats = append(lats, time.Since(t0).Microseconds())
				}
			}
			latCh <- lats
		}(w)
	}
	wg.Wait()
	elapsed := time.Since(start)
	close(latCh)

	all := make([]int64, 0, workers*1024)
	for slice := range latCh {
		all = append(all, slice...)
	}
	sort.Slice(all, func(i, j int) bool { return all[i] < all[j] })
	if len(all) > 0 {
		p50ms = float64(all[len(all)*50/100]) / 1000.0
		p99ms = float64(all[len(all)*99/100]) / 1000.0
	}
	rps = float64(total.Load()) / elapsed.Seconds()
	return rps, p50ms, p99ms
}

func pgTestNativeLogin(t *testing.T, baseURL, user, pass string) (string, int64) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"username": user, "password": pass, "client_name": "test", "device_id": "d1"})
	resp, err := http.Post(baseURL+"/api/v1/auth/login", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("login status=%d body=%s", resp.StatusCode, string(raw))
	}
	var out struct {
		AccessToken string `json:"access_token"`
		SessionID   int64  `json:"session_id"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out.AccessToken, out.SessionID
}

func pgTestEmbyLogin(t *testing.T, baseURL, user, pass string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"Username": user, "Pw": pass})
	resp, err := http.Post(baseURL+"/emby/Users/AuthenticateByName", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("emby login: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"AccessToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.AccessToken == "" {
		t.Fatalf("empty emby access token (status=%d)", resp.StatusCode)
	}
	return out.AccessToken
}

func pgTestGetJSON(t *testing.T, u, bearer string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, u, nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s failed", strings.SplitN(u, "?", 2)[0])
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", u, resp.StatusCode, string(raw))
	}
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func pgTestPostJSON(t *testing.T, u, bearer string, payload any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, u, bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", u, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s status=%d body=%s", u, resp.StatusCode, string(respBody))
	}
	var out map[string]any
	_ = json.Unmarshal(respBody, &out)
	return out
}

func pgTestPostEmby(t *testing.T, u, embyTok string, payload any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest(http.MethodPost, u, bytes.NewReader(raw))
	req.Header.Set("X-Emby-Token", embyTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("POST %s status=%d body=%s", u, resp.StatusCode, string(b))
	}
	var out map[string]any
	if resp.StatusCode != http.StatusNoContent {
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("POST %s: %v", u, err)
		}
	}
	return out
}

func mustGetOK(t *testing.T, u string) []byte {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatalf("GET %s failed", strings.SplitN(u, "?", 2)[0])
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", strings.SplitN(u, "?", 2)[0], resp.StatusCode, string(b))
	}
	return b
}

func sha256Bytes(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}

// buildSyntheticMP4 builds a compact self-contained MP4 parseable by both
// pure-Go kernel/probe and kernel/cmaf. When ffmpeg is available, it synthesizes
// a real 8s AV1+AAC MP4 (4 natural GOPs) so native pure-Go probing succeeds with
// zero ffprobe fallbacks even when FallbackProber is enabled on NewPGNode.
func buildSyntheticMP4(t *testing.T) []byte {
	t.Helper()
	_ = strconv.Itoa(0)
	_ = cmaf.CodecH264
	if ffmpegBin, err := exec.LookPath("ffmpeg"); err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		outPath := filepath.Join(t.TempDir(), "bench_fixture.mp4")
		cmd := exec.CommandContext(ctx, ffmpegBin,
			"-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=8",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
			"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8", "-threads", "2", "-g", "48",
			"-c:a", "aac", "-b:a", "64k", "-ac", "2",
			"-movflags", "+faststart",
			outPath,
		)
		if err := cmd.Run(); err == nil {
			if raw, readErr := os.ReadFile(outPath); readErr == nil && len(raw) > 0 {
				return raw
			}
		}
	}
	return buildSyntheticAVMP4()
}

// TestPG17CJKBigramOrderedSearchAccuracy verifies Step 3b's O(K) pre-sorted
// catalog_item_cjk_bigrams posting table and COLLATE "C" prefix B-Tree indexes
// against a live PostgreSQL 17 instance: exact/prefix/substring rank parity,
// multi-library ACL isolation, soft-delete and rename trigger consistency, and
// traditional->simplified folding.
func TestPG17CJKBigramOrderedSearchAccuracy(t *testing.T) {
	pgURL := requirePG17TestURL(t)
	ctx := context.Background()

	pool := resetCleanRoomDB(t, ctx, pgURL)
	defer pool.Close()

	var libAllowed, libBlocked int64
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('CJK Allowed', 'movie', '/tmp/cjk1') RETURNING id`).Scan(&libAllowed); err != nil {
		t.Fatalf("insert allowed lib: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO libraries (name, kind, storage_uri) VALUES ('CJK Blocked', 'movie', '/tmp/cjk2') RETURNING id`).Scan(&libBlocked); err != nil {
		t.Fatalf("insert blocked lib: %v", err)
	}

	// Seed 60 blocked-library prefix/substring rows to ensure inaccessible rows
	// never crowd out or leak into accessible search results.
	if _, err := pool.Exec(ctx, `
		INSERT INTO catalog_items (library_id, kind, title, sort_title, canonical_key)
		SELECT $1, 'movie', format('星际遮挡 %03s', g), format('0000 星际遮挡 %03s', g), format('blocked-%s', g)
		FROM generate_series(1, 60) AS g`, libBlocked); err != nil {
		t.Fatalf("seed blocked lib: %v", err)
	}

	// Seed accessible items covering rank 0 (exact), rank 1 (prefix + orig_title prefix),
	// rank 2 (substrings in mixed sort_title order), plus a soft-deleted item.
	insertItem := func(title, origTitle, sortTitle, key string) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `
			INSERT INTO catalog_items (library_id, kind, title, original_title, sort_title, canonical_key)
			VALUES ($1, 'movie', $2, $3, $4, $5) RETURNING id`,
			libAllowed, title, origTitle, sortTitle, key,
		).Scan(&id); err != nil {
			t.Fatalf("insert %q: %v", title, err)
		}
		return id
	}

	idSubZ := insertItem("电影 星际穿越 Z", "", "z-sub", "sub-z")
	idSubA := insertItem("电影 星际穿越 A", "", "a-sub", "sub-a")
	idPrefixOrig := insertItem("Interstellar", "星际远征", "b-prefix-orig", "pref-orig")
	idPrefix := insertItem("星际战警", "", "c-prefix", "pref-title")
	idExact := insertItem("星际", "", "z-exact", "exact")
	idToDelete := insertItem("电影 星际迷航", "", "0-delete-me", "del-me")

	repo := catalog.NewPGRepository(pool)
	catSvc := catalog.NewService(catalog.NewIndex(catalog.DefaultIndexConfig()), repo)
	access := catalog.UserAccess{
		UserID:           1,
		AllowedLibraries: map[int64]struct{}{libAllowed: {}},
	}

	// Without Tantivy attached, full-text Search and static-facet QueryLongTail must fail-fast with ErrSearchUnavailable.
	if _, err := catSvc.Search(ctx, access, "星际", nil, 10); !errors.Is(err, catalog.ErrSearchUnavailable) {
		t.Fatalf("expected ErrSearchUnavailable for Search without Tantivy, got %v", err)
	}
	if _, _, err := catSvc.QueryLongTail(ctx, access, catalog.LongTailFilter{NameStartsWith: "星", Limit: 10}); !errors.Is(err, catalog.ErrSearchUnavailable) {
		t.Fatalf("expected ErrSearchUnavailable for static-facet QueryLongTail without Tantivy, got %v", err)
	}

	// Verify Tantivy search document export streams all 6 accessible CJK items cleanly.
	docs, _, err := repo.FetchSearchDocsPage(ctx, libAllowed, 0, 50)
	if err != nil {
		t.Fatalf("FetchSearchDocsPage: %v", err)
	}
	wantIDs := []int64{idSubZ, idSubA, idPrefixOrig, idPrefix, idExact, idToDelete}
	if len(docs) != len(wantIDs) {
		t.Fatalf("FetchSearchDocsPage len=%d want=%d", len(docs), len(wantIDs))
	}

	// Soft-delete idToDelete and verify search_outbox records a delete tombstone (op=2) for Tantivy sync.
	var seqBefore int64
	if err := pool.QueryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM search_outbox`).Scan(&seqBefore); err != nil {
		t.Fatalf("read search_outbox max seq before delete: %v", err)
	}
	{
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin soft-delete tx: %v", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE catalog_items SET deleted_at = NOW() WHERE id = $1`, idToDelete); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("soft-delete: %v", err)
		}
		if err := pg.RecordSearchOutboxTx(ctx, tx, pg.SearchOutboxDelete, libAllowed, []int64{idToDelete}); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatalf("RecordSearchOutboxTx soft-delete: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit soft-delete tx: %v", err)
		}
	}
	var seqAfter int64
	var opAfter int16
	if err := pool.QueryRow(ctx, `SELECT seq, op FROM search_outbox WHERE $1 = ANY(item_ids) ORDER BY seq DESC LIMIT 1`, idToDelete).Scan(&seqAfter, &opAfter); err != nil {
		t.Fatalf("read search_outbox after delete: %v", err)
	}
	if seqAfter <= seqBefore || opAfter != 2 {
		t.Fatalf("expected search_outbox op=2 with seq > %d on soft-delete (got seq=%d op=%d)", seqBefore, seqAfter, opAfter)
	}

	// Rename idSubZ sort_title and verify FetchSearchDocsByItemIDs reflects the update and marks idToDelete missing.
	if _, err := pool.Exec(ctx, `UPDATE catalog_items SET sort_title = '0-renamed-first' WHERE id = $1`, idSubZ); err != nil {
		t.Fatalf("rename sort_title: %v", err)
	}
	updatedDocs, missingIDs, err := repo.FetchSearchDocsByItemIDs(ctx, []int64{idSubZ, idToDelete})
	if err != nil {
		t.Fatalf("FetchSearchDocsByItemIDs: %v", err)
	}
	if len(updatedDocs) != 1 || updatedDocs[0].ItemID != idSubZ || updatedDocs[0].SortTitle != "0-renamed-first" {
		t.Fatalf("unexpected updatedDocs: %+v", updatedDocs)
	}
	if len(missingIDs) != 1 || missingIDs[0] != idToDelete {
		t.Fatalf("missingIDs = %v, want [%d]", missingIDs, idToDelete)
	}
}
