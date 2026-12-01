package media

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestExtractBackgroundSubtitlesValidationAndLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX pipe helper test")
	}
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "input.mkv")
	if err := os.WriteFile(srcPath, []byte("synthetic-source"), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()

	t.Run("rejects empty and >31 targets", func(t *testing.T) {
		if _, err := ExtractBackgroundSubtitles(context.Background(), "/bin/true", src, nil); !errors.Is(err, ErrSubtitleExtraction) {
			t.Fatalf("expected ErrSubtitleExtraction for empty targets, got %v", err)
		}
		tooMany := make([]SubtitleExtractTarget, MaxMultiTrackSubtitleExtractionTracks+1)
		for i := range tooMany {
			tooMany[i] = SubtitleExtractTarget{Stream: Stream{Index: i, CodecType: "subtitle", Codec: "ass"}, Format: "ass"}
		}
		if _, err := ExtractBackgroundSubtitles(context.Background(), "/bin/true", src, tooMany); !errors.Is(err, ErrSubtitleExtraction) {
			t.Fatalf("expected ErrSubtitleExtraction for >31 targets, got %v", err)
		}
	})

	t.Run("concurrent multi-pipe draining above 64KiB pipe buffer", func(t *testing.T) {
		// Fake ffmpeg that writes 192 KiB to each pipe:4..pipe:6 concurrently.
		// If pipes were drained sequentially, the OS 64 KiB pipe buffer would deadlock.
		helper := filepath.Join(dir, "fake-ffmpeg-multi.sh")
		script := `#!/bin/sh
set -eu
for arg in "$@"; do
  case "$arg" in
    pipe:*)
      fd="${arg#pipe:}"
      python3 -c "import os, sys; fd=int(sys.argv[1]); os.write(fd, (f'FD{fd}:' * 40000).encode())" "$fd"
      ;;
  esac
done
`
		if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("python3 required for fake multi-pipe helper")
		}
		targets := []SubtitleExtractTarget{
			{Stream: Stream{Index: 5, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
			{Stream: Stream{Index: 6, CodecType: "subtitle", Codec: "srt"}, Format: "srt"},
			{Stream: Stream{Index: 7, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
		}
		tracks, err := ExtractBackgroundSubtitles(context.Background(), helper, src, targets)
		if err != nil {
			t.Fatalf("ExtractBackgroundSubtitles: %v", err)
		}
		if len(tracks) != 3 {
			t.Fatalf("expected 3 tracks, got %d", len(tracks))
		}
		for i, tr := range tracks {
			want := bytes.Repeat([]byte("FD"+strconv.Itoa(4+i)+":"), 40000)
			if tr.Index != targets[i].Stream.Index || !bytes.Equal(tr.Data, want) {
				t.Fatalf("track %d mismatch: index=%d len=%d wantLen=%d", i, tr.Index, len(tr.Data), len(want))
			}
		}
	})

	t.Run("enforces per-pipe byte limit without deadlock", func(t *testing.T) {
		if _, err := exec.LookPath("python3"); err != nil {
			t.Skip("python3 required for fake limit helper")
		}
		helper := filepath.Join(dir, "fake-ffmpeg-oversize.sh")
		script := `#!/bin/sh
exec python3 -c "import os, sys
chunk = b'X' * 65536
for _ in range(200):
    os.write(4, chunk)
"
`
		if err := os.WriteFile(helper, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		targets := []SubtitleExtractTarget{
			{Stream: Stream{Index: 5, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
			{Stream: Stream{Index: 6, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
		}
		_, err := ExtractBackgroundSubtitles(context.Background(), helper, src, targets)
		if !errors.Is(err, ErrOutputLimit) {
			t.Fatalf("expected ErrOutputLimit, got %v", err)
		}
	})
}

func TestExtractBackgroundSubtitlesRealFFmpegParity(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed in PATH")
	}
	dir := t.TempDir()
	s1 := filepath.Join(dir, "t1.srt")
	s2 := filepath.Join(dir, "t2.srt")
	s3 := filepath.Join(dir, "t3.srt")
	if err := os.WriteFile(s1, []byte("1\n00:00:00,500 --> 00:00:02,000\nTrack One Chinese\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte("1\n00:00:01,000 --> 00:00:03,000\nTrack Two Japanese\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s3, []byte("1\n00:00:01,500 --> 00:00:03,500\nTrack Three SRT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mkv := filepath.Join(dir, "multi.mkv")
	cmd := exec.Command(ffmpeg, "-hide_banner", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-t", "4", "-i", "color=c=black:s=320x240:r=10",
		"-f", "lavfi", "-t", "4", "-i", "anullsrc=r=48000:cl=stereo",
		"-i", s1, "-i", s2, "-i", s3,
		"-map", "0:v:0", "-map", "1:a:0", "-map", "2:0", "-map", "3:0", "-map", "4:0",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-c:s:0", "ass", "-c:s:1", "ass", "-c:s:2", "srt",
		"-t", "4", mkv,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build synthetic multi-track mkv: %v: %s", err, strings.TrimSpace(string(out)))
	}

	targets := []SubtitleExtractTarget{
		{Stream: Stream{Index: 2, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
		{Stream: Stream{Index: 3, CodecType: "subtitle", Codec: "ass"}, Format: "ass"},
		{Stream: Stream{Index: 4, CodecType: "subtitle", Codec: "subrip"}, Format: "srt"},
	}

	f, err := os.Open(mkv)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	multi, err := ExtractBackgroundSubtitles(context.Background(), ffmpeg, f, targets)
	if err != nil {
		t.Fatalf("ExtractBackgroundSubtitles: %v", err)
	}
	if len(multi) != 3 {
		t.Fatalf("expected 3 tracks, got %d", len(multi))
	}

	for i, target := range targets {
		singleFile, err := os.Open(mkv)
		if err != nil {
			t.Fatal(err)
		}
		single, err := ExtractBackgroundSubtitle(context.Background(), ffmpeg, singleFile, target.Stream, target.Format)
		_ = singleFile.Close()
		if err != nil {
			t.Fatalf("single track %d: %v", target.Stream.Index, err)
		}
		if !bytes.Equal(multi[i].Data, single) {
			t.Fatalf("track %d bytes differed between single-pass multi and single-track extraction (multi=%d single=%d)",
				target.Stream.Index, len(multi[i].Data), len(single))
		}
	}
}
