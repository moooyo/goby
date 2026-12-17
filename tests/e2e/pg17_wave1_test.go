//go:build e2e

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/testutil"
)

func TestWave1RealFFmpegMKVRustRemuxRawAudioAndSubtitles(t *testing.T) {
	if testutil.FindCPUWorkerBin() == "" {
		t.Skip("GOBY_CPU_WORKER_BIN not set; skipping real Rust remux MKV test")
	}
	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	remuxEng := testutil.StartRustRemuxEngine(t, ctx)

	dir := t.TempDir()
	srtPath := filepath.Join(dir, "subs.srt")
	srtContent := "1\n00:00:00,500 --> 00:00:02,500\nHello Wave 1\n\n2\n00:00:04,500 --> 00:00:06,500\nSecond Window Cue\n"
	if err := os.WriteFile(srtPath, []byte(srtContent), 0o644); err != nil {
		t.Fatalf("write srt: %v", err)
	}

	encListOut, _ := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-encoders").CombinedOutput()
	encList := string(encListOut)
	var vEnc string
	var extraEncArgs []string
	switch {
	case strings.Contains(encList, " libx264 "):
		vEnc = "libx264"
		extraEncArgs = []string{"-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-pix_fmt", "yuv420p"}
	case strings.Contains(encList, " libsvtav1 "):
		vEnc = "libsvtav1"
		extraEncArgs = []string{"-preset", "10", "-g", "48", "-pix_fmt", "yuv420p"}
	case strings.Contains(encList, " libaom-av1 "):
		vEnc = "libaom-av1"
		extraEncArgs = []string{"-cpu-used", "8", "-g", "48", "-pix_fmt", "yuv420p"}
	default:
		t.Skip("no supported CMAF video encoder (libx264/libsvtav1/libaom-av1) available in ffmpeg")
	}

	mkvPath := filepath.Join(dir, "sample_truehd_sub.mkv")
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
		"-c:a", "truehd", "-strict", "-2", "-ac", "2",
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

	idx, err := remuxEng.BuildIndex(ctx, media.RustRemuxInput{File: f}, 4000, 0, nil)
	if err != nil {
		t.Fatalf("BuildIndex: %v", err)
	}
	if len(idx.AudioTracks) != 1 || idx.AudioTracks[0].CMAFMuxable {
		t.Fatalf("expected 1 non-CMAF TrueHD audio track, got %+v", idx.AudioTracks)
	}
	if len(idx.SubtitleTracks) != 1 {
		t.Fatalf("expected 1 embedded subtitle track, got %+v", idx.SubtitleTracks)
	}

	// Verify GBRA raw-audio extraction into zero-copy ArenaFile.
	arena, err := segcache.NewArenaFile()
	if err != nil {
		t.Fatalf("NewArenaFile: %v", err)
	}
	defer func() { _ = arena.Release() }()
	gbraRes, err := remuxEng.RemuxRawAudioToArena(ctx, media.RustRemuxInput{File: f}, media.RemuxRawAudioRequest{
		StreamIndex: idx.AudioTracks[0].StreamIndex,
		StartMS:     0,
		EndMS:       4000,
	}, arena)
	if err != nil {
		t.Fatalf("RemuxRawAudioToArena: %v", err)
	}
	gbraBytes, err := arena.ReadRange(gbraRes.ArenaOffset, gbraRes.BytesWritten)
	if err != nil {
		t.Fatalf("arena.ReadRange: %v", err)
	}
	parsedGBRA, err := cmaf.UnmarshalRawAudioSegment(gbraBytes)
	if err != nil || parsedGBRA.CodecID != cmaf.RawAudioCodecTrueHD || len(parsedGBRA.Packets) == 0 {
		t.Fatalf("unexpected GBRA TrueHD output: err=%v parsed=%+v", err, parsedGBRA)
	}

	// Extract embedded SRT subtitles on the fly via RustRemuxEngine.
	subRes, err := remuxEng.ExtractTextSubtitles(ctx, media.RustRemuxInput{File: f}, idx.SubtitleTracks[0].StreamIndex, "vtt", 0, 0)
	if err != nil {
		t.Fatalf("ExtractTextSubtitles: %v", err)
	}
	vtt := string(subRes.Data)
	if !strings.Contains(vtt, "Hello Wave 1") || !strings.Contains(vtt, "Second Window Cue") {
		t.Fatalf("extracted WebVTT missing cues:\n%s", vtt)
	}
}
