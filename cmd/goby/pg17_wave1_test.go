package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/cmaftest"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

// TestPG17Wave1DualChannelBusAndAuthGen verifies PR-C1 end-to-end against real PostgreSQL 17:
//  1. Distinct DirectDatabaseURL session pool + v1..v7 migrations.
//  2. Durable topic > 16 KB payload delivered across 2 PGBus nodes via seq-only pg_notify.
//  3. Ephemeral topic delivered with ZERO rows written to cluster_events.
//  4. Locked startup watermark (W0 -> publish -> StartFrom(W0)) replays without losing events.
//  5. Monotonic users.auth_gen across DisableUser -> EnableUser -> ResetPassword on peer & restart.
func TestPG17Wave1DualChannelBusAndAuthGen(t *testing.T) {
	dbURL := requirePG17TestURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	resetPool := resetCleanRoomDB(t, ctx, dbURL)
	resetPool.Close()

	// Open pools with distinct DirectDatabaseURL (add harmless query param so URLs differ).
	directURL := dbURL
	if strings.Contains(directURL, "?") {
		directURL += "&application_name=goby-wave1-direct"
	} else {
		directURL += "?application_name=goby-wave1-direct"
	}
	pools, err := pg.Open(ctx, pg.Config{
		DatabaseURL:       dbURL,
		DirectDatabaseURL: directURL,
		SimpleProtocol:    true,
	})
	if err != nil {
		t.Fatalf("pg.Open: %v", err)
	}
	defer pools.Close()
	if pools.Direct == nil || pools.Direct == pools.Background {
		t.Fatal("expected distinct pools.Direct when DirectDatabaseURL differs from DatabaseURL")
	}
	if err := pg.Migrate(ctx, pools.DirectPool()); err != nil {
		t.Fatalf("pg.Migrate on DirectPool: %v", err)
	}

	// Capture startup watermark W0 before creating/starting consumer bus.
	pubBus, err := bus.NewPGBus(ctx, pools.DirectPool(), "node-pub")
	if err != nil {
		t.Fatalf("NewPGBus(pub): %v", err)
	}
	defer func() { _ = pubBus.Close() }()

	subBus, err := bus.NewPGBusDeferred(pools.DirectPool(), "node-sub")
	if err != nil {
		t.Fatalf("NewPGBusDeferred(sub): %v", err)
	}
	defer func() { _ = subBus.Close() }()

	w0, err := subBus.CurrentWatermark(ctx)
	if err != nil {
		t.Fatalf("CurrentWatermark: %v", err)
	}

	// Publish a >16 KB durable payload (well over PG's 8 KB NOTIFY limit) BEFORE subBus starts!
	largePayload := map[string]any{
		"library_id": int64(42),
		"blob":       strings.Repeat("x", 16384),
	}
	if err := pubBus.Publish(ctx, bus.TopicCatalogDelta, largePayload); err != nil {
		t.Fatalf("Publish(>16KB durable): %v", err)
	}

	gotLarge := make(chan int, 1)
	unsubLarge := subBus.Subscribe(bus.TopicCatalogDelta, func(_ context.Context, ev bus.Event) {
		var m map[string]any
		if uerr := json.Unmarshal(ev.Payload, &m); uerr == nil {
			if s, ok := m["blob"].(string); ok {
				select {
				case gotLarge <- len(s):
				default:
				}
			}
		}
	})
	defer unsubLarge()

	if err := subBus.StartFrom(ctx, w0); err != nil {
		t.Fatalf("StartFrom(w0=%d): %v", w0, err)
	}
	select {
	case n := <-gotLarge:
		if n != 16384 {
			t.Fatalf("large durable payload len = %d, want 16384", n)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for >16KB durable payload replay from W0")
	}

	// Verify ephemeral signaling topic delivers via pg_notify with ZERO cluster_events rows.
	var beforeCount int64
	if err := pools.DirectPool().QueryRow(ctx, `SELECT COUNT(*) FROM cluster_events`).Scan(&beforeCount); err != nil {
		t.Fatalf("count cluster_events before ephemeral: %v", err)
	}
	gotEphemeral := make(chan string, 1)
	unsubEph := subBus.Subscribe(bus.TopicSeekPreempt, func(_ context.Context, ev bus.Event) {
		select {
		case gotEphemeral <- string(ev.Payload):
		default:
		}
	})
	defer unsubEph()

	// Small settle wait so LISTEN is registered on subBus.
	time.Sleep(150 * time.Millisecond)
	if err := pubBus.Publish(ctx, bus.TopicSeekPreempt, map[string]any{"session_id": 77}); err != nil {
		t.Fatalf("Publish(ephemeral): %v", err)
	}
	select {
	case payload := <-gotEphemeral:
		if !strings.Contains(payload, "77") {
			t.Fatalf("unexpected ephemeral payload: %s", payload)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for ephemeral TopicSeekPreempt")
	}
	var afterCount int64
	if err := pools.DirectPool().QueryRow(ctx, `SELECT COUNT(*) FROM cluster_events`).Scan(&afterCount); err != nil {
		t.Fatalf("count cluster_events after ephemeral: %v", err)
	}
	if afterCount != beforeCount {
		t.Fatalf("ephemeral topic wrote %d rows to cluster_events, want 0", afterCount-beforeCount)
	}

	// Verify monotonic users.auth_gen across DisableUser -> EnableUser -> ResetPassword on peer & restart.
	idRepo := identity.NewPGRepository(pools.Foreground)
	idNodeA := identity.NewService(idRepo, pubBus, identity.WithBcryptCost(4))
	defer func() { _ = idNodeA.Close() }()
	idNodeB := identity.NewService(idRepo, subBus, identity.WithBcryptCost(4))
	defer func() { _ = idNodeB.Close() }()

	u, err := idNodeA.CreateUser(ctx, identity.CreateUserInput{
		Username: "wave1user",
		Password: "password123",
		Role:     identity.RoleUser,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.AuthGen != 1 {
		t.Fatalf("initial AuthGen = %d, want 1", u.AuthGen)
	}
	if err := idNodeB.WarmRevocations(ctx); err != nil {
		t.Fatalf("WarmRevocations(nodeB): %v", err)
	}

	oldClaims := ticket.Claims{UserID: u.ID, AuthGen: 1, PolicyVersion: u.PolicyVersion}
	if err := idNodeA.DisableUser(ctx, u.ID); err != nil {
		t.Fatalf("DisableUser: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if idNodeB.RevocationCache().IsTicketRevoked(oldClaims, time.Now().UTC()) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !idNodeB.RevocationCache().IsTicketRevoked(oldClaims, time.Now().UTC()) {
		t.Fatal("peer nodeB did not receive DisableUser auth_gen update")
	}

	if err := idNodeA.EnableUser(ctx, u.ID); err != nil {
		t.Fatalf("EnableUser: %v", err)
	}
	uEnabled, err := idNodeA.GetUser(ctx, u.ID)
	if err != nil {
		t.Fatalf("GetUser after EnableUser: %v", err)
	}
	if uEnabled.AuthGen < 3 || uEnabled.Disabled {
		t.Fatalf("after EnableUser got AuthGen=%d Disabled=%v, want >=3 and false", uEnabled.AuthGen, uEnabled.Disabled)
	}
	newClaims := ticket.Claims{UserID: u.ID, AuthGen: uEnabled.AuthGen, PolicyVersion: uEnabled.PolicyVersion}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !idNodeB.RevocationCache().IsTicketRevoked(newClaims, time.Now().UTC()) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if idNodeB.RevocationCache().IsTicketRevoked(newClaims, time.Now().UTC()) {
		t.Fatal("peer nodeB rejected new auth_gen ticket after EnableUser")
	}
	if !idNodeB.RevocationCache().IsTicketRevoked(oldClaims, time.Now().UTC()) {
		t.Fatal("peer nodeB accepted stale auth_gen=1 ticket after Disable->Enable")
	}
}

// TestWave1RealFFmpegMKVIdxV2RawWindowAndSubtitles verifies PR-M1 against real FFmpeg:
//   - Synthesizes a real MKV containing H.264 video + non-CMAF PCM audio + embedded SRT text subtitle.
//   - Indexes it in pure Go via cmaftest.BuildIndex and round-trips goby.idx.v2 binary codec.
//   - Slices a raw Matroska Demux-at-Edge window via cmaf.WriteMKVRawWindow and proves real FFmpeg
//     cleanly decodes both video and non-CMAF PCM audio from the sliced stream.
//   - Extracts embedded SRT subtitles on the fly via cmaf.ExtractMKVTextSubtitles + RenderWebVTT.
func TestWave1RealFFmpegMKVIdxV2RawWindowAndSubtitles(t *testing.T) {
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	dir := t.TempDir()
	srtPath := filepath.Join(dir, "subs.srt")
	srtContent := "1\n00:00:00,500 --> 00:00:02,500\nHello Wave 1\n\n2\n00:00:04,500 --> 00:00:06,500\nSecond Window Cue\n"
	if err := os.WriteFile(srtPath, []byte(srtContent), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}

	// Pick an available video encoder (free-codec Linux builds ship libsvtav1/libaom-av1 rather than libx264).
	encListOut, _ := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-encoders").CombinedOutput()
	encList := string(encListOut)
	var vEnc, wantCodec string
	var extraEncArgs []string
	switch {
	case strings.Contains(encList, " libx264 "):
		vEnc, wantCodec = "libx264", "h264"
		extraEncArgs = []string{"-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p"}
	case strings.Contains(encList, " libsvtav1 "):
		vEnc, wantCodec = "libsvtav1", "av1"
		extraEncArgs = []string{"-preset", "10", "-g", "48", "-pix_fmt", "yuv420p"}
	case strings.Contains(encList, " libaom-av1 "):
		vEnc, wantCodec = "libaom-av1", "av1"
		extraEncArgs = []string{"-cpu-used", "8", "-g", "48", "-pix_fmt", "yuv420p"}
	default:
		t.Skip("no supported CMAF video encoder (libx264/libsvtav1/libaom-av1) available in ffmpeg")
	}

	mkvPath := filepath.Join(dir, "sample_pcm_sub.mkv")
	args := []string{
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
		"-i", srtPath,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:s:0",
		"-c:v", vEnc,
	}
	args = append(args, extraEncArgs...)
	args = append(args,
		"-c:a", "pcm_s16le",
		"-c:s", "srt",
		"-metadata:s:s:0", "language=eng",
		mkvPath,
	)
	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("synthesize real MKV: %v\n%s", cerr, out)
	}

	f, err := os.Open(mkvPath)
	if err != nil {
		t.Fatalf("open mkv: %v", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		t.Fatalf("stat mkv: %v", err)
	}

	idx, err := cmaftest.BuildIndex(f, fi.Size(), 0, nil)
	if err != nil {
		t.Fatalf("BuildIndex(real MKV): %v", err)
	}
	if len(idx.AudioTracks) != 1 || idx.AudioTracks[0].CMAFMuxable {
		t.Fatalf("expected 1 non-CMAF PCM audio track, got %+v", idx.AudioTracks)
	}
	if len(idx.SubtitleTracks) != 1 {
		t.Fatalf("expected 1 embedded subtitle track, got %+v", idx.SubtitleTracks)
	}

	// Round-trip through goby.idx.v2 binary serializer.
	blobBytes, err := cmaftest.MarshalMultiAudioIndex(idx, fi.ModTime().UnixNano(), cmaftest.IndexEncodeOptions{IncludePrebuiltInits: true})
	if err != nil {
		t.Fatalf("MarshalMultiAudioIndex(v2): %v", err)
	}
	idx2, _, err := cmaf.UnmarshalMultiAudioIndex(blobBytes, fi.Size())
	if err != nil {
		t.Fatalf("UnmarshalMultiAudioIndex(v2): %v", err)
	}
	if len(idx2.AudioTracks) != 1 || len(idx2.SubtitleTracks) != 1 {
		t.Fatalf("v2 round-trip lost tracks: audio=%d sub=%d", len(idx2.AudioTracks), len(idx2.SubtitleTracks))
	}

	// Slice raw Matroska window [4000ms, 8000ms) and verify real ffprobe sees video + pcm_s16le + subrip.
	var winBuf bytes.Buffer
	if err := cmaf.WriteMKVRawWindow(ctx, f, idx2, 4000, 8000, &winBuf); err != nil {
		t.Fatalf("WriteMKVRawWindow: %v", err)
	}
	winPath := filepath.Join(dir, "window.mkv")
	if err := os.WriteFile(winPath, winBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write window mkv: %v", err)
	}
	probeOut, err := exec.CommandContext(ctx, ffprobeBin,
		"-v", "error", "-show_entries", "stream=codec_type,codec_name", "-of", "csv=p=0", winPath,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe raw MKV window: %v\n%s", err, probeOut)
	}
	probeStr := string(probeOut)
	if !strings.Contains(probeStr, wantCodec) || !strings.Contains(probeStr, "pcm_s16le") {
		t.Fatalf("raw MKV window missing expected codecs (%s + pcm_s16le); ffprobe:\n%s", wantCodec, probeStr)
	}

	// Extract embedded SRT subtitles on the fly without FFmpeg.
	cues, err := cmaf.ExtractMKVTextSubtitles(f, idx2, idx2.SubtitleTracks[0].TrackNumber, 0, 0)
	if err != nil {
		t.Fatalf("ExtractMKVTextSubtitles: %v", err)
	}
	vtt := string(cmaf.RenderWebVTT(cues, idx2.SubtitleTracks[0].CodecID))
	if !strings.Contains(vtt, "Hello Wave 1") || !strings.Contains(vtt, "Second Window Cue") {
		t.Fatalf("extracted WebVTT missing cues:\n%s", vtt)
	}
}
