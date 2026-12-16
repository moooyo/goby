package testutil

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// VideoFixtureSpec describes a synthetic local media file synthesized via CLI ffmpeg.
type VideoFixtureSpec struct {
	DurationSec int
	Width       int
	Height      int
	FPS         int
	GOP         int
	VideoCodec  string // defaults to "libx264"
	AudioCodec  string // defaults to "aac"; set to "none" to omit audio
	SampleRate  int    // defaults to 48000
	Channels    int    // defaults to 2
	FastStart   bool   // adds -movflags +faststart for MP4
	ExtraArgs   []string
}

// FindFFmpeg locates a local CLI ffmpeg binary via GOBY_FFMPEG_BIN or PATH.
func FindFFmpeg() string {
	if p := strings.TrimSpace(os.Getenv("GOBY_FFMPEG_BIN")); p != "" {
		return p
	}
	if p, err := exec.LookPath("ffmpeg"); err == nil {
		return p
	}
	return ""
}

// RequireFFmpeg returns a local ffmpeg path or skips the test when unavailable.
func RequireFFmpeg(t testing.TB) string {
	t.Helper()
	bin := FindFFmpeg()
	if bin == "" {
		t.Skip("ffmpeg not found in PATH or GOBY_FFMPEG_BIN")
	}
	return bin
}

// GenerateMediaFixture synthesizes a deterministic local media fixture at outPath
// using CLI ffmpeg with zero external network or NAS access.
func GenerateMediaFixture(t testing.TB, ctx context.Context, outPath string, spec VideoFixtureSpec) {
	t.Helper()
	ffmpegBin := RequireFFmpeg(t)
	if spec.DurationSec <= 0 {
		spec.DurationSec = 6
	}
	if spec.Width <= 0 {
		spec.Width = 320
	}
	if spec.Height <= 0 {
		spec.Height = 180
	}
	if spec.FPS <= 0 {
		spec.FPS = 24
	}
	if spec.GOP <= 0 {
		spec.GOP = spec.FPS * 2
	}
	if spec.VideoCodec == "" {
		spec.VideoCodec = "libx264"
	}
	if spec.AudioCodec == "" {
		spec.AudioCodec = "aac"
	}
	if spec.SampleRate <= 0 {
		spec.SampleRate = 48000
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		t.Fatalf("mkdir fixture dir: %v", err)
	}

	dur := strconv.Itoa(spec.DurationSec)
	args := []string{
		"-y", "-nostdin", "-loglevel", "error", "-xerror",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%dx%d:rate=%d:duration=%s", spec.Width, spec.Height, spec.FPS, dur),
	}
	if spec.AudioCodec != "none" {
		args = append(args,
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=%d:duration=%s", spec.SampleRate, dur),
		)
	}
	args = append(args,
		"-c:v", spec.VideoCodec,
		"-pix_fmt", "yuv420p",
		"-g", strconv.Itoa(spec.GOP),
		"-keyint_min", strconv.Itoa(spec.GOP),
	)
	if spec.VideoCodec == "libx264" {
		args = append(args, "-preset", "ultrafast", "-sc_threshold", "0")
	}
	if spec.AudioCodec != "none" {
		args = append(args, "-c:a", spec.AudioCodec)
		if spec.Channels > 0 {
			args = append(args, "-ac", strconv.Itoa(spec.Channels))
		}
		if spec.AudioCodec == "aac" {
			args = append(args, "-b:a", "96k")
		}
	}
	if spec.FastStart {
		args = append(args, "-movflags", "+faststart")
	}
	args = append(args, spec.ExtraArgs...)
	args = append(args, outPath)

	cmd := exec.CommandContext(ctx, ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s: %v\n%s", filepath.Base(outPath), err, string(out))
	}
}

// GenerateH264MP4 synthesizes a standard H.264 + AAC faststart MP4 fixture.
func GenerateH264MP4(t testing.TB, ctx context.Context, outPath string, durationSec int) {
	t.Helper()
	GenerateMediaFixture(t, ctx, outPath, VideoFixtureSpec{
		DurationSec: durationSec,
		FastStart:   true,
	})
}

// GenerateH264MKV synthesizes a standard H.264 + AAC Matroska (.mkv) fixture.
func GenerateH264MKV(t testing.TB, ctx context.Context, outPath string, durationSec int) {
	t.Helper()
	GenerateMediaFixture(t, ctx, outPath, VideoFixtureSpec{
		DurationSec: durationSec,
	})
}

// BuildSyntheticAVMP4 returns minimal valid-header synthetic MP4 bytes without invoking ffmpeg.
func BuildSyntheticAVMP4() []byte {
	return append([]byte{
		0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p',
		'i', 's', 'o', 'm', 0x00, 0x00, 0x00, 0x00, 'i', 's', 'o', 'm',
	}, bytes.Repeat([]byte{0x42}, 128)...)
}

// BuildSyntheticMP4 synthesizes a compact 8s AV1+AAC MP4 via ffmpeg when available,
// falling back to BuildSyntheticAVMP4 otherwise.
func BuildSyntheticMP4(t testing.TB) []byte {
	t.Helper()
	if ffmpegBin := FindFFmpeg(); ffmpegBin != "" {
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
	return BuildSyntheticAVMP4()
}
