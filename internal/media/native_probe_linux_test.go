//go:build linux

package media

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func requireFFmpegTools(t *testing.T) (string, string) {
	t.Helper()
	ffmpeg := os.Getenv("GOBY_FFMPEG")
	if ffmpeg == "" {
		var err error
		ffmpeg, err = exec.LookPath("ffmpeg")
		if err != nil {
			t.Skip("ffmpeg not installed (set GOBY_FFMPEG or add ffmpeg to PATH)")
		}
	}
	ffprobe := os.Getenv("GOBY_FFPROBE")
	if ffprobe == "" {
		var err error
		ffprobe, err = exec.LookPath("ffprobe")
		if err != nil {
			t.Skip("ffprobe not installed (set GOBY_FFPROBE or add ffprobe to PATH)")
		}
	}
	return ffmpeg, ffprobe
}

func runFFmpegTest(t *testing.T, ffmpeg string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v failed: %v\n%s", args, err, out)
	}
}

func assertNativeParity(t *testing.T, name string, native, ref Info) {
	t.Helper()
	if native.ProbeVersion != ref.ProbeVersion {
		t.Errorf("%s: ProbeVersion native=%d ref=%d", name, native.ProbeVersion, ref.ProbeVersion)
	}
	if native.Container != ref.Container {
		t.Errorf("%s: Container native=%q ref=%q", name, native.Container, ref.Container)
	}
	if native.Size != ref.Size {
		t.Errorf("%s: Size native=%d ref=%d", name, native.Size, ref.Size)
	}
	if native.AudioDurationReason != ref.AudioDurationReason {
		t.Errorf("%s: AudioDurationReason native=%q ref=%q", name, native.AudioDurationReason, ref.AudioDurationReason)
	}
	if !reflect.DeepEqual(native.EmbeddedMusic, ref.EmbeddedMusic) {
		t.Errorf("%s: EmbeddedMusic native=%+v ref=%+v", name, native.EmbeddedMusic, ref.EmbeddedMusic)
	}
	if native.FormatStartKnown != ref.FormatStartKnown {
		t.Errorf("%s: FormatStartKnown native=%v ref=%v", name, native.FormatStartKnown, ref.FormatStartKnown)
	}
	// FFmpeg 7 vs FFmpeg 9 differ by AAC priming CodecDelay (~21 ms) on MKV format.start_time.
	startDiff := native.FormatStartTicks - ref.FormatStartTicks
	if startDiff < 0 {
		startDiff = -startDiff
	}
	if native.Container == "matroska,webm" {
		if startDiff > 250000 {
			t.Errorf("%s: FormatStartTicks native=%d ref=%d", name, native.FormatStartTicks, ref.FormatStartTicks)
		}
	} else if startDiff != 0 {
		t.Errorf("%s: FormatStartTicks native=%d ref=%d", name, native.FormatStartTicks, ref.FormatStartTicks)
	}
	// Allow <= 5 ms tolerance for container vs demuxer rounding on duration.
	diffTicks := native.DurationTicks - ref.DurationTicks
	if diffTicks < 0 {
		diffTicks = -diffTicks
	}
	if diffTicks > TicksPerSecond/200 {
		t.Errorf("%s: DurationTicks native=%d ref=%d (diff=%d)", name, native.DurationTicks, ref.DurationTicks, diffTicks)
	}
	if ref.Bitrate > 0 {
		rel := math.Abs(float64(native.Bitrate-ref.Bitrate)) / float64(ref.Bitrate)
		if rel > 0.02 {
			t.Errorf("%s: Bitrate native=%d ref=%d (rel=%.4f)", name, native.Bitrate, ref.Bitrate, rel)
		}
	}
	if len(native.Streams) != len(ref.Streams) {
		t.Fatalf("%s: Streams len native=%d ref=%d", name, len(native.Streams), len(ref.Streams))
	}
	for i := range ref.Streams {
		ns, rs := native.Streams[i], ref.Streams[i]
		if ns.Index != rs.Index {
			t.Errorf("%s stream[%d]: Index native=%d ref=%d", name, i, ns.Index, rs.Index)
		}
		if ns.Codec != rs.Codec {
			t.Errorf("%s stream[%d]: Codec native=%q ref=%q", name, i, ns.Codec, rs.Codec)
		}
		if ns.CodecType != rs.CodecType {
			t.Errorf("%s stream[%d]: CodecType native=%q ref=%q", name, i, ns.CodecType, rs.CodecType)
		}
		if ns.CodecTag != rs.CodecTag || ns.CodecTagString != rs.CodecTagString {
			t.Errorf("%s stream[%d]: CodecTag native=(%q,%q) ref=(%q,%q)", name, i,
				ns.CodecTag, ns.CodecTagString, rs.CodecTag, rs.CodecTagString)
		}
		if ns.Profile != rs.Profile {
			t.Errorf("%s stream[%d]: Profile native=%q ref=%q", name, i, ns.Profile, rs.Profile)
		}
		if ns.Level != rs.Level {
			t.Errorf("%s stream[%d]: Level native=%d ref=%d", name, i, ns.Level, rs.Level)
		}
		if ns.BitDepth != rs.BitDepth {
			t.Errorf("%s stream[%d]: BitDepth native=%d ref=%d", name, i, ns.BitDepth, rs.BitDepth)
		}
		if ns.PixelFormat != rs.PixelFormat {
			t.Errorf("%s stream[%d]: PixelFormat native=%q ref=%q", name, i, ns.PixelFormat, rs.PixelFormat)
		}
		if ns.Width != rs.Width || ns.Height != rs.Height {
			t.Errorf("%s stream[%d]: Size native=%dx%d ref=%dx%d", name, i, ns.Width, ns.Height, rs.Width, rs.Height)
		}
		if ns.Channels != rs.Channels || ns.SampleRate != rs.SampleRate || ns.ChannelLayout != rs.ChannelLayout {
			t.Errorf("%s stream[%d]: Audio native=(%d,%d,%q) ref=(%d,%d,%q)", name, i,
				ns.Channels, ns.SampleRate, ns.ChannelLayout, rs.Channels, rs.SampleRate, rs.ChannelLayout)
		}
		if rs.Bitrate > 0 && ns.Bitrate > 0 {
			rel := math.Abs(float64(ns.Bitrate-rs.Bitrate)) / float64(rs.Bitrate)
			if rel > 0.03 {
				t.Errorf("%s stream[%d]: Bitrate native=%d ref=%d (rel=%.4f)", name, i, ns.Bitrate, rs.Bitrate, rel)
			}
		} else if (rs.Bitrate > 0) != (ns.Bitrate > 0) && rs.CodecType == "audio" {
			t.Errorf("%s stream[%d]: Bitrate presence mismatch native=%d ref=%d", name, i, ns.Bitrate, rs.Bitrate)
		}
		if ns.TimeBase != rs.TimeBase {
			t.Errorf("%s stream[%d]: TimeBase native=%q ref=%q", name, i, ns.TimeBase, rs.TimeBase)
		}
		if ns.AverageFrameRate != rs.AverageFrameRate || ns.RealFrameRate != rs.RealFrameRate {
			t.Errorf("%s stream[%d]: FrameRate native=(%q,%q) ref=(%q,%q)", name, i,
				ns.AverageFrameRate, ns.RealFrameRate, rs.AverageFrameRate, rs.RealFrameRate)
		}
		if ns.FieldOrder != rs.FieldOrder || ns.IsInterlaced != rs.IsInterlaced || ns.InterlaceKnown != rs.InterlaceKnown {
			t.Errorf("%s stream[%d]: Interlace native=(%q,%v,%v) ref=(%q,%v,%v)", name, i,
				ns.FieldOrder, ns.IsInterlaced, ns.InterlaceKnown, rs.FieldOrder, rs.IsInterlaced, rs.InterlaceKnown)
		}
		if ns.IsAVC != rs.IsAVC || ns.IsAVCKnown != rs.IsAVCKnown {
			t.Errorf("%s stream[%d]: IsAVC native=(%v,%v) ref=(%v,%v)", name, i,
				ns.IsAVC, ns.IsAVCKnown, rs.IsAVC, rs.IsAVCKnown)
		}
		if ns.ColorRange != rs.ColorRange || ns.ColorSpace != rs.ColorSpace ||
			ns.ColorTransfer != rs.ColorTransfer || ns.ColorPrimaries != rs.ColorPrimaries {
			t.Errorf("%s stream[%d]: Color native=(%q,%q,%q,%q) ref=(%q,%q,%q,%q)", name, i,
				ns.ColorRange, ns.ColorSpace, ns.ColorTransfer, ns.ColorPrimaries,
				rs.ColorRange, rs.ColorSpace, rs.ColorTransfer, rs.ColorPrimaries)
		}
		if ns.IsDefault != rs.IsDefault || ns.IsForced != rs.IsForced || ns.IsHearingImpaired != rs.IsHearingImpaired {
			t.Errorf("%s stream[%d]: Disposition native=(%v,%v,%v) ref=(%v,%v,%v)", name, i,
				ns.IsDefault, ns.IsForced, ns.IsHearingImpaired, rs.IsDefault, rs.IsForced, rs.IsHearingImpaired)
		}
		if ns.Language != rs.Language || ns.Title != rs.Title {
			t.Errorf("%s stream[%d]: Tags native=(%q,%q) ref=(%q,%q)", name, i,
				ns.Language, ns.Title, rs.Language, rs.Title)
		}
		if ns.IsTextSubtitleStream != rs.IsTextSubtitleStream {
			t.Errorf("%s stream[%d]: IsTextSubtitleStream native=%v ref=%v", name, i,
				ns.IsTextSubtitleStream, rs.IsTextSubtitleStream)
		}
	}
}

func TestNativeContainerProbeParityWithFFprobe(t *testing.T) {
	ffmpeg, ffprobe := requireFFmpegTools(t)
	dir := t.TempDir()

	srtPath := filepath.Join(dir, "sub.srt")
	if err := os.WriteFile(srtPath, []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mp4H264 := filepath.Join(dir, "h264_faststart.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "64k",
		"-movflags", "+faststart", mp4H264)

	mp4TrailingMoov := filepath.Join(dir, "h264_trailing.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=blue:s=640x360:d=1:r=24000/1001",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-b:a", "128k",
		mp4TrailingMoov)

	mkvH264 := filepath.Join(dir, "h264_sub.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-i", srtPath,
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k", "-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:s:0", "language=zho",
		mkvH264)

	mp4HEVC := filepath.Join(dir, "hevc.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k", mp4HEVC)

	mkvHEVC := filepath.Join(dir, "hevc.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=30",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx265", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "64k", mkvHEVC)

	mp4AV1AC3 := filepath.Join(dir, "av1_ac3.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libaom-av1", "-cpu-used", "8", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-b:a", "384k", mp4AV1AC3)

	mkvAV1AC3 := filepath.Join(dir, "av1_ac3.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libaom-av1", "-cpu-used", "8", "-pix_fmt", "yuv420p",
		"-c:a", "ac3", "-b:a", "384k", mkvAV1AC3)

	mp4EAC3 := filepath.Join(dir, "h264_eac3.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "eac3", "-b:a", "448k", mp4EAC3)

	mkvEAC3 := filepath.Join(dir, "h264_eac3.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=25",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "eac3", "-b:a", "448k", mkvEAC3)

	mkvDTS := filepath.Join(dir, "h264_dts.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "dca", "-strict", "-2", "-b:a", "768k", mkvDTS)

	mkvFLAC := filepath.Join(dir, "h264_flac.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "flac", mkvFLAC)

	mp4FLAC := filepath.Join(dir, "h264_flac.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "flac", mp4FLAC)

	mkvMP3 := filepath.Join(dir, "h264_mp3.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "libmp3lame", "-b:a", "192k", mkvMP3)

	mp4MP3 := filepath.Join(dir, "h264_mp3.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "libmp3lame", "-b:a", "192k", mp4MP3)

	mkvOpus := filepath.Join(dir, "h264_opus.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=5.1",
		"-t", "1", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-c:a", "libopus", "-b:a", "256k", mkvOpus)

	mp4HEVC10SDR := filepath.Join(dir, "hevc_10bit_sdr.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le",
		"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", "-color_range", "tv",
		"-x265-params", "colorprim=bt709:transfer=bt709:colormatrix=bt709",
		"-c:a", "aac", "-b:a", "64k", mp4HEVC10SDR)

	mkvHEVC10SDR := filepath.Join(dir, "hevc_10bit_sdr.mkv")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-t", "1", "-c:v", "libx265", "-pix_fmt", "yuv420p10le",
		"-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", "-color_range", "tv",
		"-x265-params", "colorprim=bt709:transfer=bt709:colormatrix=bt709",
		"-c:a", "aac", "-b:a", "64k", mkvHEVC10SDR)

	rawFLAC := filepath.Join(dir, "audio.flac")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:a", "flac", rawFLAC)

	oggOpus := filepath.Join(dir, "audio.opus")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:a", "libopus", "-b:a", "64k", "-f", "ogg", oggOpus)

	oggVorbis := filepath.Join(dir, "audio_vorbis.ogg")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "1", "-c:a", "libvorbis", "-q:a", "2", "-f", "ogg", oggVorbis)

	audioOnlyM4A := filepath.Join(dir, "audio.m4a")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "1", "-c:a", "aac", "-b:a", "64k", audioOnlyM4A)

	audioOnlyALAC := filepath.Join(dir, "audio_alac.m4a")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:a", "alac", audioOnlyALAC)

	audioOnlyMKVOpus := filepath.Join(dir, "audio_opus.mkv")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:a", "libopus", "-b:a", "64k", audioOnlyMKVOpus)

	audioOnlyMKVFLAC := filepath.Join(dir, "audio_flac.mkv")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo", "-t", "1", "-c:a", "flac", audioOnlyMKVFLAC)

	cases := []struct {
		name string
		path string
	}{
		{"mp4_h264_faststart", mp4H264},
		{"mp4_h264_trailing_moov", mp4TrailingMoov},
		{"mkv_h264_aac_srt", mkvH264},
		{"mp4_hevc_aac", mp4HEVC},
		{"mkv_hevc_aac", mkvHEVC},
		{"mp4_hevc_10bit_sdr_aac", mp4HEVC10SDR},
		{"mkv_hevc_10bit_sdr_aac", mkvHEVC10SDR},
		{"mp4_av1_ac3_51", mp4AV1AC3},
		{"mkv_av1_ac3_51", mkvAV1AC3},
		{"mp4_h264_eac3_51", mp4EAC3},
		{"mkv_h264_eac3_51", mkvEAC3},
		{"mkv_h264_dts_51", mkvDTS},
		{"mkv_h264_flac_stereo", mkvFLAC},
		{"mp4_h264_flac_stereo", mp4FLAC},
		{"mkv_h264_mp3_stereo", mkvMP3},
		{"mp4_h264_mp3_stereo", mp4MP3},
		{"mkv_h264_opus_51", mkvOpus},
		{"flac_stereo", rawFLAC},
		{"ogg_opus_stereo", oggOpus},
		{"ogg_vorbis_stereo", oggVorbis},
		{"audio_only_m4a_aac", audioOnlyM4A},
		{"audio_only_m4a_alac", audioOnlyALAC},
		{"audio_only_mkv_opus", audioOnlyMKVOpus},
		{"audio_only_mkv_flac", audioOnlyMKVFLAC},
	}

	ctx := context.Background()
	refProber := Prober{FFprobePath: ffprobe, Timeout: 30 * time.Second, SkipDolbyVisionRPU: true, SkipAudioTiming: true}
	// Use a deliberately invalid FFprobePath to prove no subprocess is spawned on hits!
	nativeProber := Prober{FFprobePath: "/nonexistent/ffprobe", Timeout: 30 * time.Second, SkipDolbyVisionRPU: true, SkipAudioTiming: true, NativeContainerProbe: true}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := refProber.Probe(ctx, tc.path)
			if err != nil {
				t.Fatalf("ffprobe reference failed: %v", err)
			}
			native, err := nativeProber.Probe(ctx, tc.path)
			if err != nil {
				t.Fatalf("native prober failed (or fell back to invalid ffprobe): %v", err)
			}
			assertNativeParity(t, tc.name, native, ref)
		})
	}

	// Verify clean fallback to ffprobe on HDR10 PQ, untagged 10-bit HEVC, 10-bit AV1,
	// cover-art FLAC, and tagged M4A streams.
	hdrMP4 := filepath.Join(dir, "hdr10.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-t", "1", "-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le",
		"-x265-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
		hdrMP4)

	hevc10Untagged := filepath.Join(dir, "hevc_10bit_untagged.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-t", "1", "-c:v", "libx265", "-tag:v", "hvc1", "-pix_fmt", "yuv420p10le",
		hevc10Untagged)

	av1HDR := filepath.Join(dir, "av1_10bit.mp4")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "color=c=black:s=320x240:d=1:r=24",
		"-t", "1", "-c:v", "libaom-av1", "-cpu-used", "8", "-pix_fmt", "yuv420p10le",
		av1HDR)

	coverPNG := filepath.Join(dir, "cover.png")
	runFFmpegTest(t, ffmpeg, "-f", "lavfi", "-i", "color=c=red:s=16x16:d=0.04", "-frames:v", "1", coverPNG)
	flacWithCover := filepath.Join(dir, "cover.flac")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
		"-i", coverPNG,
		"-t", "1", "-map", "0:a", "-map", "1:v",
		"-c:a", "flac", "-c:v", "png", "-disposition:v:0", "attached_pic",
		flacWithCover)

	m4aWithTags := filepath.Join(dir, "tagged.m4a")
	runFFmpegTest(t, ffmpeg,
		"-f", "lavfi", "-i", "anullsrc=r=44100:cl=stereo", "-t", "1",
		"-c:a", "aac", "-metadata", "title=Tagged Track", m4aWithTags)

	for _, fb := range []struct {
		name string
		path string
	}{
		{"hdr10_pq_mp4", hdrMP4},
		{"hevc_10bit_untagged_mp4", hevc10Untagged},
		{"av1_10bit_mp4", av1HDR},
		{"flac_with_picture", flacWithCover},
		{"m4a_with_tags", m4aWithTags},
	} {
		t.Run("fallback_"+fb.name, func(t *testing.T) {
			f, err := os.Open(fb.path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			st, err := f.Stat()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := tryNativeContainerProbe(f, st.Size()); ok {
				t.Fatalf("%s: expected native prober to fall back to ffprobe", fb.name)
			}
			// End-to-end Probe with real ffprobe must still succeed transparently.
			p := refProber
			p.NativeContainerProbe = true
			if _, err := p.Probe(ctx, fb.path); err != nil {
				t.Fatalf("%s: fallback probe failed: %v", fb.name, err)
			}
		})
	}
}
