package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/kernel/cmaf"
)

func TestWave1RealFFmpegMKVIdxV2RawWindowAndSubtitles(t *testing.T) {
	if resolveTestCPUHelperBin() == "" {
		t.Skip("goby-cpu-helper not available (set GOBY_CPU_HELPER_BIN/GOBY_HELPER_BIN or put on PATH)")
	}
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

	_, idx2, _ := buildIndexViaRealRustHelper(t, ctx, mkvPath, 0, nil)
	if len(idx2.AudioTracks) != 1 || idx2.AudioTracks[0].CMAFMuxable {
		t.Fatalf("expected 1 non-CMAF PCM audio track, got %+v", idx2.AudioTracks)
	}
	if len(idx2.SubtitleTracks) != 1 {
		t.Fatalf("expected 1 embedded subtitle track, got %+v", idx2.SubtitleTracks)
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
