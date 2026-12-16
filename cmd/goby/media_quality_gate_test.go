package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moooyo/goby/internal/core/compute"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/kernel/hwspec"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
	"github.com/moooyo/goby/internal/platform/segcache"
)

type mqEnv struct {
	ffmpegBin  string
	ffprobeBin string
	encoders   map[string]bool
}

var mqEncoderLineRe = regexp.MustCompile(`^\s*[VAS\.][F\.][S\.][X\.][B\.][D\.]\s+(\S+)`)
var mqSSIMAllRe = regexp.MustCompile(`All:([0-9]+(?:\.[0-9]+)?)`)
var mqPSNRAvgRe = regexp.MustCompile(`average:([0-9]+(?:\.[0-9]+)?|inf)`)

func probeMQEnv(t *testing.T) mqEnv {
	t.Helper()

	ffmpegBin, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skipf("ffmpeg not found in PATH; skipping real-FFmpeg Media Quality Regression Gate: %v", err)
	}
	ffprobeBin, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skipf("ffprobe not found in PATH; skipping real-FFmpeg Media Quality Regression Gate: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, ffmpegBin, "-hide_banner", "-encoders")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ffmpeg -encoders failed: %v\n%s", err, string(out))
	}

	encoders := make(map[string]bool)
	for _, line := range strings.Split(string(out), "\n") {
		if m := mqEncoderLineRe.FindStringSubmatch(line); len(m) == 2 {
			encoders[m[1]] = true
		}
	}

	return mqEnv{
		ffmpegBin:  ffmpegBin,
		ffprobeBin: ffprobeBin,
		encoders:   encoders,
	}
}

func (e mqEnv) selectSDRFixtureVideoEncoder() (ffEnc string, codec string, ok bool) {
	switch {
	case e.encoders["libx264"]:
		return "libx264", "h264", true
	case e.encoders["libsvtav1"]:
		return "libsvtav1", "av1", true
	case e.encoders["libaom-av1"]:
		return "libaom-av1", "av1", true
	default:
		return "", "", false
	}
}

// selectRunnerVideoCodec returns the software video codec supported by
// compute.LocalFFmpegRunner (which maps h264->libx264, av1->libaom-av1, hevc->libx265).
func (e mqEnv) selectRunnerVideoCodec() (string, bool) {
	switch {
	case e.encoders["libx264"]:
		return "h264", true
	case e.encoders["libaom-av1"]:
		return "av1", true
	case e.encoders["libx265"]:
		return "hevc", true
	default:
		return "", false
	}
}

func (e mqEnv) selectAudioEncoder() (ffEnc string, codec string, ok bool) {
	switch {
	case e.encoders["aac"]:
		return "aac", "aac", true
	case e.encoders["libopus"]:
		return "libopus", "opus", true
	default:
		return "", "", false
	}
}

func (e mqEnv) selectHDR10Encoder() (string, bool) {
	switch {
	case e.encoders["libx265"]:
		return "libx265", true
	case e.encoders["libsvtav1"]:
		return "libsvtav1", true
	case e.encoders["libaom-av1"]:
		return "libaom-av1", true
	default:
		return "", false
	}
}

func (e mqEnv) synthesizeSDRFixtureMP4(t *testing.T, ctx context.Context, outPath string, durationSec int) (videoCodec, audioCodec string) {
	t.Helper()

	vEnc, vCodec, ok := e.selectSDRFixtureVideoEncoder()
	if !ok {
		t.Skip("no supported video encoder (libx264/libsvtav1/libaom-av1) available in ffmpeg")
	}
	aEnc, aCodec, ok := e.selectAudioEncoder()
	if !ok {
		t.Skip("no supported audio encoder (aac/libopus) available in ffmpeg")
	}

	args := []string{
		"-hide_banner", "-nostdin", "-y", "-v", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=640x360:rate=24:duration=%d", durationSec),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", durationSec),
		"-map", "0:v:0", "-map", "1:a:0",
	}

	switch vEnc {
	case "libx264":
		args = append(args,
			"-c:v", "libx264", "-preset", "veryfast", "-crf", "18",
			"-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
			"-pix_fmt", "yuv420p",
		)
	case "libsvtav1":
		args = append(args,
			"-c:v", "libsvtav1", "-preset", "10", "-crf", "24",
			"-g", "48", "-pix_fmt", "yuv420p",
		)
	case "libaom-av1":
		args = append(args,
			"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8",
			"-row-mt", "1", "-g", "48", "-b:v", "2000000", "-pix_fmt", "yuv420p",
		)
	}

	switch aEnc {
	case "aac":
		args = append(args, "-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "48000")
	case "libopus":
		args = append(args, "-c:a", "libopus", "-b:a", "128k", "-ac", "2", "-ar", "48000", "-strict", "-2")
	}

	args = append(args, "-movflags", "+faststart", "-shortest", outPath)

	cmd := exec.CommandContext(ctx, e.ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthesize SDR MP4 (%s/%s) failed: %v\n%s", vEnc, aEnc, err, string(out))
	}
	return vCodec, aCodec
}

func (e mqEnv) synthesizeHDR10FixtureMP4(t *testing.T, ctx context.Context, outPath string) string {
	t.Helper()

	enc, ok := e.selectHDR10Encoder()
	if !ok {
		t.Skip("no supported 10-bit HDR10 encoder (libx265/libsvtav1/libaom-av1) available in ffmpeg")
	}

	args := []string{
		"-hide_banner", "-nostdin", "-y", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=4",
		"-pix_fmt", "yuv420p10le",
		"-color_primaries", "bt2020",
		"-color_trc", "smpte2084",
		"-colorspace", "bt2020nc",
		"-color_range", "tv",
	}

	switch enc {
	case "libx265":
		args = append(args,
			"-c:v", "libx265", "-preset", "ultrafast", "-crf", "24",
			"-g", "48", "-tag:v", "hvc1",
			"-x265-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
		)
	case "libsvtav1":
		args = append(args,
			"-c:v", "libsvtav1", "-preset", "10", "-crf", "28", "-g", "48",
			"-svtav1-params", "color-primaries=9:transfer-characteristics=16:matrix-coefficients=9",
			"-bsf:v", "av1_metadata=color_primaries=9:transfer_characteristics=16:matrix_coefficients=9",
		)
	case "libaom-av1":
		args = append(args,
			"-c:v", "libaom-av1", "-usage", "realtime", "-cpu-used", "8",
			"-row-mt", "1", "-g", "48", "-b:v", "1000000",
		)
	}

	args = append(args, "-movflags", "+faststart+write_colr", outPath)

	cmd := exec.CommandContext(ctx, e.ffmpegBin, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("synthesize HDR10 MP4 (%s) failed: %v\n%s", enc, err, string(out))
	}
	return enc
}

func (e mqEnv) assertFFmpegCleanDecode(t *testing.T, ctx context.Context, inputFormat, path string) {
	t.Helper()

	args := []string{"-hide_banner", "-nostdin", "-v", "error"}
	if inputFormat != "" {
		args = append(args, "-f", inputFormat)
	}
	args = append(args, "-i", path, "-f", "null", "-")

	cmd := exec.CommandContext(ctx, e.ffmpegBin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg decode of %s failed: %v\nstderr: %s", path, err, strings.TrimSpace(stderr.String()))
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		t.Fatalf("ffmpeg decode of %s emitted errors/warnings:\n%s", path, msg)
	}
}

type mqProbeOutput struct {
	Format struct {
		Duration  string `json:"duration"`
		StartTime string `json:"start_time"`
	} `json:"format"`
	Streams []mqProbeStream `json:"streams"`
	Packets []mqProbePacket `json:"packets"`
}

type mqProbeStream struct {
	Index          int    `json:"index"`
	CodecType      string `json:"codec_type"`
	CodecName      string `json:"codec_name"`
	StartTime      string `json:"start_time"`
	Duration       string `json:"duration"`
	ColorPrimaries string `json:"color_primaries"`
	ColorTransfer  string `json:"color_transfer"`
	ColorSpace     string `json:"color_space"`
	PixFmt         string `json:"pix_fmt"`
}

type mqProbePacket struct {
	CodecType string `json:"codec_type"`
	StreamIdx int    `json:"stream_index"`
	PTS       *int64 `json:"pts"`
	PTSTime   string `json:"pts_time"`
	DTS       *int64 `json:"dts"`
	DTSTime   string `json:"dts_time"`
}

func (e mqEnv) ffprobeJSON(t *testing.T, ctx context.Context, inputFormat, path string, showFlags ...string) mqProbeOutput {
	t.Helper()

	args := []string{"-hide_banner", "-v", "error", "-print_format", "json"}
	if inputFormat != "" {
		args = append(args, "-f", inputFormat)
	}
	args = append(args, showFlags...)
	args = append(args, path)

	cmd := exec.CommandContext(ctx, e.ffprobeBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffprobe %s failed: %v\nstderr: %s", path, err, strings.TrimSpace(stderr.String()))
	}

	var parsed mqProbeOutput
	if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal ffprobe JSON for %s: %v\nraw: %s", path, err, stdout.String())
	}
	return parsed
}

func parsePacketTimestamp(timeStr string, rawTicks *int64) (float64, bool) {
	s := strings.TrimSpace(timeStr)
	if s != "" && s != "N/A" {
		if v, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
			return v, true
		}
	}
	if rawTicks != nil {
		return float64(*rawTicks), true
	}
	return 0, false
}

func assertMonotonicDTS(t *testing.T, label string, packets []mqProbePacket, codecType string) (minPTS float64, count int) {
	t.Helper()

	haveDTS := false
	var prevDTS float64
	havePTS := false
	minPTS = math.Inf(1)

	for i, pkt := range packets {
		if pkt.CodecType != codecType {
			continue
		}
		count++
		if dts, ok := parsePacketTimestamp(pkt.DTSTime, pkt.DTS); ok {
			if haveDTS && dts <= prevDTS {
				t.Fatalf("%s (%s) packet %d non-monotonic DTS: prev=%.6f curr=%.6f", label, codecType, i, prevDTS, dts)
			}
			prevDTS = dts
			haveDTS = true
		}
		if pts, ok := parsePacketTimestamp(pkt.PTSTime, pkt.PTS); ok {
			if !havePTS || pts < minPTS {
				minPTS = pts
				havePTS = true
			}
		}
	}
	if count == 0 {
		t.Fatalf("%s (%s): expected >0 packets, got 0", label, codecType)
	}
	if !havePTS {
		t.Fatalf("%s (%s): no packet carried a valid PTS", label, codecType)
	}
	return minPTS, count
}

// testChunkedSequenceStride matches the canonical mfhd.sequence_number stride
// per deterministic segment stamped by the Rust helper mediaframe pipeline.
const testChunkedSequenceStride uint32 = 64

type testFMP4Fragment struct {
	Sequence       uint32
	Timescale      uint32
	BaseDecodeTime uint64
	DurationUnits  uint64
}

func testWalkMP4Boxes(data []byte, fn func(typ string, payload []byte) error) error {
	pos := 0
	for pos < len(data) {
		if pos+8 > len(data) {
			return fmt.Errorf("truncated mp4 box header at %d", pos)
		}
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := 8
		switch {
		case size == 1:
			if pos+16 > len(data) {
				return fmt.Errorf("truncated extended mp4 box %q at %d", typ, pos)
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		case size == 0:
			size = int64(len(data) - pos)
		}
		if size < int64(hdrLen) || pos+int(size) > len(data) {
			return fmt.Errorf("invalid mp4 box %q size %d at %d", typ, size, pos)
		}
		if err := fn(typ, data[pos+hdrLen:pos+int(size)]); err != nil {
			return err
		}
		pos += int(size)
	}
	return nil
}

func parseTestFMP4Fragment(t *testing.T, initSeg, fragBytes []byte) testFMP4Fragment {
	t.Helper()
	type trackInfo struct {
		timescale  uint32
		handler    string
		defaultDur uint32
	}
	tracks := make(map[uint32]*trackInfo)
	getTrack := func(id uint32) *trackInfo {
		if tracks[id] == nil {
			tracks[id] = &trackInfo{}
		}
		return tracks[id]
	}

	if err := testWalkMP4Boxes(initSeg, func(typ string, payload []byte) error {
		if typ != "moov" {
			return nil
		}
		return testWalkMP4Boxes(payload, func(ctyp string, cpay []byte) error {
			switch ctyp {
			case "trak":
				var trackID, ts uint32
				var handler string
				if err := testWalkMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
					switch ttyp {
					case "tkhd":
						if len(tpay) >= 16 && tpay[0] == 0 {
							trackID = binary.BigEndian.Uint32(tpay[12:16])
						} else if len(tpay) >= 24 && tpay[0] == 1 {
							trackID = binary.BigEndian.Uint32(tpay[20:24])
						}
					case "mdia":
						return testWalkMP4Boxes(tpay, func(mtyp string, mpay []byte) error {
							switch mtyp {
							case "mdhd":
								if len(mpay) >= 16 && mpay[0] == 0 {
									ts = binary.BigEndian.Uint32(mpay[12:16])
								} else if len(mpay) >= 24 && mpay[0] == 1 {
									ts = binary.BigEndian.Uint32(mpay[20:24])
								}
							case "hdlr":
								if len(mpay) >= 12 {
									handler = string(mpay[8:12])
								}
							}
							return nil
						})
					}
					return nil
				}); err != nil {
					return err
				}
				if trackID != 0 {
					ti := getTrack(trackID)
					if ts > 0 {
						ti.timescale = ts
					}
					if handler != "" {
						ti.handler = handler
					}
				}
			case "mvex":
				return testWalkMP4Boxes(cpay, func(mtyp string, mpay []byte) error {
					if mtyp == "trex" && len(mpay) >= 24 {
						if id := binary.BigEndian.Uint32(mpay[4:8]); id != 0 {
							getTrack(id).defaultDur = binary.BigEndian.Uint32(mpay[12:16])
						}
					}
					return nil
				})
			}
			return nil
		})
	}); err != nil {
		t.Fatalf("parseTestFMP4Fragment init: %v", err)
	}

	var (
		hasFrag bool
		frag    testFMP4Fragment
	)
	if err := testWalkMP4Boxes(fragBytes, func(typ string, payload []byte) error {
		if typ != "moof" || hasFrag {
			return nil
		}
		var seq uint32
		type parsedTraf struct {
			trackID     uint32
			bdt         uint64
			dur         uint64
			sampleCount uint64
			isVideo     bool
			timescale   uint32
		}
		var trafs []parsedTraf
		if err := testWalkMP4Boxes(payload, func(ctyp string, cpay []byte) error {
			switch ctyp {
			case "mfhd":
				if len(cpay) >= 8 {
					seq = binary.BigEndian.Uint32(cpay[4:8])
				}
			case "traf":
				var tr parsedTraf
				var tfhdDefaultDur uint32
				var hasTFHDDefaultDur bool
				var trunDurSum, defaultDurSamples uint64
				if err := testWalkMP4Boxes(cpay, func(ttyp string, tpay []byte) error {
					switch ttyp {
					case "tfhd":
						if len(tpay) < 8 {
							return fmt.Errorf("truncated tfhd")
						}
						flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
						tr.trackID = binary.BigEndian.Uint32(tpay[4:8])
						off := 8
						if flags&0x000001 != 0 {
							off += 8
						}
						if flags&0x000002 != 0 {
							off += 4
						}
						if flags&0x000008 != 0 && off+4 <= len(tpay) {
							tfhdDefaultDur = binary.BigEndian.Uint32(tpay[off : off+4])
							hasTFHDDefaultDur = true
						}
					case "tfdt":
						if len(tpay) >= 8 && tpay[0] == 0 {
							tr.bdt = uint64(binary.BigEndian.Uint32(tpay[4:8]))
						} else if len(tpay) >= 12 && tpay[0] == 1 {
							tr.bdt = binary.BigEndian.Uint64(tpay[4:12])
						}
					case "trun":
						if len(tpay) < 8 {
							return fmt.Errorf("truncated trun")
						}
						flags := uint32(tpay[1])<<16 | uint32(tpay[2])<<8 | uint32(tpay[3])
						sc := binary.BigEndian.Uint32(tpay[4:8])
						off := 8
						if flags&0x000001 != 0 {
							off += 4
						}
						if flags&0x000004 != 0 {
							off += 4
						}
						stride := 0
						if flags&0x000100 != 0 {
							stride += 4
						}
						if flags&0x000200 != 0 {
							stride += 4
						}
						if flags&0x000400 != 0 {
							stride += 4
						}
						if flags&0x000800 != 0 {
							stride += 4
						}
						tr.sampleCount += uint64(sc)
						if flags&0x000100 != 0 {
							for i := uint32(0); i < sc && off+4 <= len(tpay); i++ {
								trunDurSum += uint64(binary.BigEndian.Uint32(tpay[off : off+4]))
								off += stride
							}
						} else {
							defaultDurSamples += uint64(sc)
						}
					}
					return nil
				}); err != nil {
					return err
				}
				ti := tracks[tr.trackID]
				defDur := tfhdDefaultDur
				if !hasTFHDDefaultDur && ti != nil {
					defDur = ti.defaultDur
				}
				tr.dur = trunDurSum + defaultDurSamples*uint64(defDur)
				if ti != nil {
					tr.timescale = ti.timescale
					tr.isVideo = ti.handler == "vide"
				}
				trafs = append(trafs, tr)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(trafs) == 0 {
			return fmt.Errorf("moof has no traf")
		}
		primary := trafs[0]
		if !(primary.isVideo && primary.sampleCount > 0) {
			for _, cand := range trafs[1:] {
				if cand.isVideo && cand.sampleCount > 0 {
					primary = cand
					break
				}
			}
		}
		frag = testFMP4Fragment{
			Sequence:       seq,
			Timescale:      primary.timescale,
			BaseDecodeTime: primary.bdt,
			DurationUnits:  primary.dur,
		}
		hasFrag = true
		return nil
	}); err != nil {
		t.Fatalf("parseTestFMP4Fragment frag: %v", err)
	}
	if !hasFrag {
		t.Fatal("parseTestFMP4Fragment: no moof found")
	}
	return frag
}

// mqExtractMFHDSequences walks top-level ISO BMFF boxes in data and returns every
// moof -> mfhd.sequence_number found in byte order.
func mqExtractMFHDSequences(data []byte) ([]uint32, error) {
	var seqs []uint32
	pos := 0
	for pos < len(data) {
		if pos+8 > len(data) {
			return nil, fmt.Errorf("truncated top-level box header at %d", pos)
		}
		size := int64(binary.BigEndian.Uint32(data[pos : pos+4]))
		typ := string(data[pos+4 : pos+8])
		hdrLen := int64(8)
		if size == 1 {
			if pos+16 > len(data) {
				return nil, fmt.Errorf("truncated extended box header at %d", pos)
			}
			size = int64(binary.BigEndian.Uint64(data[pos+8 : pos+16]))
			hdrLen = 16
		} else if size == 0 {
			size = int64(len(data) - pos)
		}
		if size < hdrLen || int64(pos)+size > int64(len(data)) {
			return nil, fmt.Errorf("invalid box %q size=%d at %d (len=%d)", typ, size, pos, len(data))
		}
		if typ == "moof" {
			cpos := pos + int(hdrLen)
			end := pos + int(size)
			for cpos+8 <= end {
				csize := int(binary.BigEndian.Uint32(data[cpos : cpos+4]))
				ctyp := string(data[cpos+4 : cpos+8])
				if csize < 8 || cpos+csize > end {
					return nil, fmt.Errorf("invalid moof child box %q size=%d", ctyp, csize)
				}
				if ctyp == "mfhd" {
					if csize < 16 {
						return nil, fmt.Errorf("truncated mfhd size=%d", csize)
					}
					seqs = append(seqs, binary.BigEndian.Uint32(data[cpos+12:cpos+16]))
				}
				cpos += csize
			}
		}
		pos += int(size)
	}
	return seqs, nil
}

// mqGatedLocalRunner wraps a real LocalFFmpegRunner so ContinuousSeek can
// deterministically observe chunk 1 of segment 0 mid-flight and wait for the
// seek preemption before forwarding chunk 2, eliminating CPU-speed timing flakes.
type mqGatedLocalRunner struct {
	inner         *compute.HelperPoolRunner
	gateSegIndex  int
	firstChunkCh  chan struct{}
	firstChunkOne sync.Once
	allowRestCh   <-chan struct{}
}

func newMQHelperRunner(t *testing.T, ctx context.Context) *compute.HelperPoolRunner {
	t.Helper()
	helperBin := compute.ResolveLocalHelperBin(strings.TrimSpace(os.Getenv("GOBY_MEDIA_WORKER_BIN")))
	if helperBin == "" {
		t.Skip("goby-media-worker not found on PATH; skipping Rust transcode quality gate")
	}
	pool := gpupool.New(gpupool.Config{
		HelperBin:  helperBin,
		HelperArgs: []string{"--profile", "gpu"},
		PoolSize:   2,
		CacheDir:   t.TempDir(),
		Hardware:   hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware},
	})
	if err := pool.Start(ctx); err != nil {
		t.Fatalf("start goby-media-worker pool: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close(context.Background()) })
	return &compute.HelperPoolRunner{Pool: pool, Hardware: hwspec.HardwareMatrix{Backend: hwspec.BackendSoftware}}
}

func (g *mqGatedLocalRunner) RunStreamFrames(ctx context.Context, req compute.SegmentRequest, emitFrame func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error) error {
	seenInGateSeg := 0
	return g.inner.RunStreamFrames(ctx, req, func(segIndex int, hdr mediaframe.Header, payload []byte, isFinal bool) error {
		if segIndex == g.gateSegIndex && len(payload) > 0 && !isFinal {
			seenInGateSeg++
			if seenInGateSeg == 1 {
				if err := emitFrame(segIndex, hdr, payload, isFinal); err != nil {
					return err
				}
				g.firstChunkOne.Do(func() { close(g.firstChunkCh) })
				// Hold after chunk 1 until either the stream is preempted (ctx.Done)
				// or explicitly released.
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-g.allowRestCh:
					return nil
				}
			}
		}
		return emitFrame(segIndex, hdr, payload, isFinal)
	})
}

func runMQProgressive(
	ctx context.Context,
	runner compute.BackendRunner,
	req compute.SegmentRequest,
	emitChunk func(segIndex int, chunk []byte, isFinal bool) error,
) error {
	return runner.RunStreamFrames(ctx, req, func(segIndex int, _ mediaframe.Header, payload []byte, isFinal bool) error {
		return emitChunk(segIndex, payload, isFinal)
	})
}

func TestMediaQualityRegressionGate(t *testing.T) {
	env := probeMQEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Share a single synthesized 8s 640x360 24fps SDR fixture across subtests 1, 2, and 4
	// strictly inside t.TempDir().
	fixtureDir := t.TempDir()
	sdrFixturePath := filepath.Join(fixtureDir, "sdr_8s_640x360_24fps.mp4")
	fixtureVideoCodec, _ := env.synthesizeSDRFixtureMP4(t, ctx, sdrFixturePath, 8)

	t.Run("PerceptualSSIMAndPSNR_Chunked4sCMAF", func(t *testing.T) {
		runnerVCodec, ok := env.selectRunnerVideoCodec()
		if !ok {
			t.Skip("no software video encoder supported by LocalFFmpegRunner (libx264/libaom-av1/libx265)")
		}
		_, runnerACodec, ok := env.selectAudioEncoder()
		if !ok {
			t.Skip("no supported audio encoder (aac/libopus)")
		}

		runner := newMQHelperRunner(t, ctx)
		var (
			initSeg     []byte
			segBytes    = make(map[int][]byte)
			chunkCounts = make(map[int]int)
			chunkSeqs   = make(map[int][]uint32)
			finalized   = make(map[int]bool)
		)

		err := runMQProgressive(ctx, runner, compute.SegmentRequest{
			SessionID:      1001,
			AssetID:        9001,
			MediaRevision:  1,
			ProfileHash:    "mq-ssim-psnr-4s",
			Track:          "muxed",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           compute.ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:            sdrFixturePath,
				VideoStreamIndex: 0,
				AudioStreamIndex: 1,
				GridDurationMS:   4000,
				ChunkDurationMS:  500,
				VideoCodec:       runnerVCodec,
				VideoBitrateBPS:  2_000_000,
				AudioCodec:       runnerACodec,
				AudioBitrateBPS:  128_000,
				Threads:          2,
			},
		}, func(segIndex int, chunk []byte, isFinal bool) error {
			if segIndex == -1 {
				initSeg = append(initSeg[:0], chunk...)
				return nil
			}
			if len(chunk) > 0 {
				chunkCounts[segIndex]++
				segBytes[segIndex] = append(segBytes[segIndex], chunk...)
				seqs, serr := mqExtractMFHDSequences(chunk)
				if serr != nil {
					return fmt.Errorf("seg %d chunk %d invalid moof/mfhd: %w", segIndex, chunkCounts[segIndex], serr)
				}
				chunkSeqs[segIndex] = append(chunkSeqs[segIndex], seqs...)
			}
			if isFinal {
				finalized[segIndex] = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("LocalFFmpegRunner.RunStreamProgressive failed: %v", err)
		}

		if len(initSeg) == 0 {
			t.Fatal("expected non-empty init.mp4")
		}
		for _, segIdx := range []int{0, 1} {
			if !finalized[segIdx] || len(segBytes[segIdx]) == 0 {
				t.Fatalf("segment %d missing or not finalized (bytes=%d finalized=%v)", segIdx, len(segBytes[segIdx]), finalized[segIdx])
			}
			if chunkCounts[segIdx] < 2 {
				t.Fatalf("segment %d expected multiple 500ms progressive chunks, got %d", segIdx, chunkCounts[segIdx])
			}
			seqs := chunkSeqs[segIdx]
			if len(seqs) < 2 {
				t.Fatalf("segment %d expected >=2 mfhd sequence numbers, got %v", segIdx, seqs)
			}
			wantBase := uint32(segIdx)*testChunkedSequenceStride + 1
			for i, gotSeq := range seqs {
				wantSeq := wantBase + uint32(i)
				if gotSeq != wantSeq {
					t.Fatalf("segment %d chunk %d mfhd.sequence_number = %d, want %d (stride=%d, all=%v)",
						segIdx, i, gotSeq, wantSeq, testChunkedSequenceStride, seqs)
				}
			}
		}

		workDir := t.TempDir()
		reassembledPath := filepath.Join(workDir, "reassembled_chunked_4s.mp4")
		var combined bytes.Buffer
		combined.Write(initSeg)
		combined.Write(segBytes[0])
		combined.Write(segBytes[1])
		if err := os.WriteFile(reassembledPath, combined.Bytes(), 0o600); err != nil {
			t.Fatalf("write reassembled fMP4: %v", err)
		}

		env.assertFFmpegCleanDecode(t, ctx, "", reassembledPath)

		cmd := exec.CommandContext(ctx, env.ffmpegBin,
			"-hide_banner", "-nostdin",
			"-i", reassembledPath,
			"-i", sdrFixturePath,
			"-lavfi", "[0:v][1:v]ssim;[0:v][1:v]psnr",
			"-f", "null", "-",
		)
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg ssim/psnr evaluation failed: %v\n%s", err, string(outBytes))
		}
		stderrStr := string(outBytes)

		ssimMatch := mqSSIMAllRe.FindStringSubmatch(stderrStr)
		if len(ssimMatch) != 2 {
			t.Fatalf("could not parse SSIM All: from ffmpeg output:\n%s", stderrStr)
		}
		ssimVal, err := strconv.ParseFloat(ssimMatch[1], 64)
		if err != nil {
			t.Fatalf("parse SSIM %q: %v", ssimMatch[1], err)
		}

		psnrMatch := mqPSNRAvgRe.FindStringSubmatch(stderrStr)
		if len(psnrMatch) != 2 {
			t.Fatalf("could not parse PSNR average: from ffmpeg output:\n%s", stderrStr)
		}
		var psnrVal float64
		if strings.EqualFold(psnrMatch[1], "inf") {
			psnrVal = 100.0
		} else {
			psnrVal, err = strconv.ParseFloat(psnrMatch[1], 64)
			if err != nil {
				t.Fatalf("parse PSNR %q: %v", psnrMatch[1], err)
			}
		}

		t.Logf("Perceptual quality (src=%s, transcode=%s, seg0_chunks=%d, seg1_chunks=%d): SSIM=%.4f PSNR=%.2f dB",
			fixtureVideoCodec, runnerVCodec, chunkCounts[0], chunkCounts[1], ssimVal, psnrVal)

		if ssimVal < 0.88 {
			t.Fatalf("SSIM regression: got %.4f, want >= 0.88", ssimVal)
		}
		if psnrVal < 28.0 {
			t.Fatalf("PSNR regression: got %.2f dB, want >= 28.0 dB", psnrVal)
		}
	})

	t.Run("AVSyncAndPTSMonotonicity_AcrossTiersAndRandomSeek", func(t *testing.T) {
		workDir := t.TempDir()
		remuxEng := startTestRustRemuxEngine(t, ctx)

		// --- Tier 1: Rust CMAF Indexing + Remux ---
		f, err := os.Open(sdrFixturePath)
		if err != nil {
			t.Fatalf("open SDR fixture: %v", err)
		}
		defer func() { _ = f.Close() }()

		in := media.RustRemuxInput{File: f}
		rtIdx, err := remuxEng.BuildIndex(ctx, in, 4000, 0, []int{1})
		if err != nil {
			t.Fatalf("BuildIndex: %v", err)
		}
		videoInit, err := remuxEng.BuildInit(ctx, in, rtIdx.VideoStreamIndex)
		if err != nil {
			t.Fatalf("BuildInit(video): %v", err)
		}
		audioInit, err := remuxEng.BuildInit(ctx, in, rtIdx.AudioTracks[0].StreamIndex)
		if err != nil {
			t.Fatalf("BuildInit(audio): %v", err)
		}

		segs := rtIdx.SegmentSpecs()
		if len(segs) < 2 {
			t.Fatalf("expected >=2 Tier 1 segments for 8s fixture, got %d", len(segs))
		}

		var tier1Vid, tier1Aud bytes.Buffer
		tier1Vid.Write(videoInit)
		tier1Aud.Write(audioInit)
		for i, seg := range segs {
			vSeg, _, verr := remuxEng.RemuxSegment(ctx, in, media.RemuxSegmentRequest{
				StreamIndex:    rtIdx.VideoStreamIndex,
				TrackID:        1,
				StartMS:        seg.StartMS,
				EndMS:          seg.EndMS,
				SequenceNumber: uint32(i + 1),
				IsLastSegment:  i == len(segs)-1,
			})
			if verr != nil {
				t.Fatalf("RemuxSegment(video, %d): %v", i, verr)
			}
			aSeg, _, aerr := remuxEng.RemuxSegment(ctx, in, media.RemuxSegmentRequest{
				StreamIndex:    rtIdx.AudioTracks[0].StreamIndex,
				TrackID:        1,
				StartMS:        seg.StartMS,
				EndMS:          seg.EndMS,
				SequenceNumber: uint32(i + 1),
				IsLastSegment:  i == len(segs)-1,
			})
			if aerr != nil {
				t.Fatalf("RemuxSegment(audio, %d): %v", i, aerr)
			}
			tier1Vid.Write(vSeg)
			tier1Aud.Write(aSeg)
		}

		t1VidPath := filepath.Join(workDir, "tier1_video.mp4")
		t1AudPath := filepath.Join(workDir, "tier1_audio.mp4")
		if err := os.WriteFile(t1VidPath, tier1Vid.Bytes(), 0o600); err != nil {
			t.Fatalf("write tier1_video.mp4: %v", err)
		}
		if err := os.WriteFile(t1AudPath, tier1Aud.Bytes(), 0o600); err != nil {
			t.Fatalf("write tier1_audio.mp4: %v", err)
		}

		env.assertFFmpegCleanDecode(t, ctx, "", t1VidPath)
		env.assertFFmpegCleanDecode(t, ctx, "", t1AudPath)

		t1VidProbe := env.ffprobeJSON(t, ctx, "", t1VidPath, "-show_packets")
		t1AudProbe := env.ffprobeJSON(t, ctx, "", t1AudPath, "-show_packets")
		t1VidStart, t1VidCount := assertMonotonicDTS(t, "Tier1-CMAF-Video", t1VidProbe.Packets, "video")
		t1AudStart, t1AudCount := assertMonotonicDTS(t, "Tier1-CMAF-Audio", t1AudProbe.Packets, "audio")
		t1DriftMS := math.Abs(t1VidStart-t1AudStart) * 1000.0
		t.Logf("Tier 1 Pure-Go CMAF: video_pkts=%d audio_pkts=%d av_drift=%.2fms", t1VidCount, t1AudCount, t1DriftMS)
		if t1DriftMS >= 45.0 {
			t.Fatalf("Tier 1 A/V start drift %.2fms exceeds ITU-R BT.1359 45ms bound (video=%.4fs audio=%.4fs)",
				t1DriftMS, t1VidStart, t1AudStart)
		}

		// --- Tier 2: Hybrid Audio-Only CMAF ---
		tier2AudioCodec := "aac"
		if env.encoders["libopus"] {
			tier2AudioCodec = "opus"
		} else if !env.encoders["aac"] {
			t.Skip("neither libopus nor aac encoder available for Tier 2 audio test")
		}

		runner := newMQHelperRunner(t, ctx)
		var t2Init []byte
		var t2Body bytes.Buffer
		t2SegCount := 0
		err = runMQProgressive(ctx, runner, compute.SegmentRequest{
			SessionID:      2001,
			AssetID:        9002,
			MediaRevision:  1,
			ProfileHash:    "mq-tier2-audio",
			Track:          "audio-1",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           compute.ModeAudioCMAF,
			AudioSpec: &hwspec.AudioTranscodeSpec{
				Input:             sdrFixturePath,
				AudioStreamIndex:  1,
				AudioCodec:        tier2AudioCodec,
				Channels:          2,
				SampleRate:        48000,
				SegmentDurationMS: 4000,
				Threads:           2,
			},
		}, func(segIndex int, chunk []byte, isFinal bool) error {
			if segIndex == -1 {
				t2Init = append(t2Init[:0], chunk...)
				return nil
			}
			if len(chunk) > 0 {
				t2Body.Write(chunk)
			}
			if isFinal {
				t2SegCount++
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Tier 2 ModeAudioCMAF failed: %v", err)
		}
		if len(t2Init) == 0 || t2Body.Len() == 0 || t2SegCount == 0 {
			t.Fatalf("Tier 2 audio output empty: init=%d body=%d segs=%d", len(t2Init), t2Body.Len(), t2SegCount)
		}

		t2AudPath := filepath.Join(workDir, "tier2_audio.mp4")
		var t2Full bytes.Buffer
		t2Full.Write(t2Init)
		t2Full.Write(t2Body.Bytes())
		if err := os.WriteFile(t2AudPath, t2Full.Bytes(), 0o600); err != nil {
			t.Fatalf("write tier2_audio.mp4: %v", err)
		}
		env.assertFFmpegCleanDecode(t, ctx, "", t2AudPath)
		t2Probe := env.ffprobeJSON(t, ctx, "", t2AudPath, "-show_format", "-show_streams")
		t2Dur, err := strconv.ParseFloat(strings.TrimSpace(t2Probe.Format.Duration), 64)
		if err != nil || t2Dur < 6.5 || t2Dur > 9.5 {
			t.Fatalf("Tier 2 audio CMAF unexpected duration=%q (parsed=%.3f, err=%v)", t2Probe.Format.Duration, t2Dur, err)
		}
		t.Logf("Tier 2 Hybrid Audio CMAF (codec=%s): segs=%d duration=%.3fs", tier2AudioCodec, t2SegCount, t2Dur)

		// --- Tier 3: Random-Seek Chunked CMAF (fetch seg/1 FIRST, then seg/0) ---
		runnerVCodec, ok := env.selectRunnerVideoCodec()
		if !ok {
			t.Skip("no software video encoder supported by LocalFFmpegRunner for Tier 3")
		}
		_, runnerACodec, ok := env.selectAudioEncoder()
		if !ok {
			t.Skip("no supported audio encoder for Tier 3")
		}

		fetchSingleTier3Seg := func(targetSeg int) (initBytes, segBytes []byte) {
			t.Helper()
			runCtx, runCancel := context.WithCancel(ctx)
			defer runCancel()

			errStop := errors.New("mq-target-segment-complete")
			rerr := runMQProgressive(runCtx, runner, compute.SegmentRequest{
				SessionID:      2002 + int64(targetSeg),
				AssetID:        9003,
				MediaRevision:  1,
				ProfileHash:    "mq-tier3-random-seek",
				Track:          "muxed",
				SegmentIndex:   targetSeg,
				GridDurationMS: 4000,
				Mode:           compute.ModeWindowCMAF,
				WindowSpec: &hwspec.WindowTranscodeSpec{
					Input:            sdrFixturePath,
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          int64(targetSeg) * 4000,
					DurationMS:       4000,
					GridDurationMS:   4000,
					ChunkDurationMS:  500,
					VideoCodec:       runnerVCodec,
					VideoBitrateBPS:  2_000_000,
					AudioCodec:       runnerACodec,
					AudioBitrateBPS:  128_000,
					Threads:          2,
				},
			}, func(segIndex int, chunk []byte, isFinal bool) error {
				if segIndex == -1 {
					initBytes = append(initBytes[:0], chunk...)
					return nil
				}
				if segIndex == targetSeg {
					if len(chunk) > 0 {
						segBytes = append(segBytes, chunk...)
					}
					if isFinal {
						return errStop
					}
				} else if segIndex > targetSeg {
					return errStop
				}
				return nil
			})
			if rerr != nil && !errors.Is(rerr, errStop) {
				t.Fatalf("Tier 3 random seek seg/%d failed: %v", targetSeg, rerr)
			}
			if len(initBytes) == 0 || len(segBytes) == 0 {
				t.Fatalf("Tier 3 seg/%d produced empty bytes: init=%d seg=%d", targetSeg, len(initBytes), len(segBytes))
			}
			return initBytes, segBytes
		}

		// Fetch seg/1 (t=4000ms) FIRST, then seg/0 (t=0ms).
		t3Init1, t3Seg1 := fetchSingleTier3Seg(1)
		t3Init0, t3Seg0 := fetchSingleTier3Seg(0)

		t3Seg1Path := filepath.Join(workDir, "tier3_seg1_only.mp4")
		if err := os.WriteFile(t3Seg1Path, append(append([]byte(nil), t3Init1...), t3Seg1...), 0o600); err != nil {
			t.Fatalf("write tier3_seg1_only.mp4: %v", err)
		}
		t3Seg0Path := filepath.Join(workDir, "tier3_seg0_only.mp4")
		if err := os.WriteFile(t3Seg0Path, append(append([]byte(nil), t3Init0...), t3Seg0...), 0o600); err != nil {
			t.Fatalf("write tier3_seg0_only.mp4: %v", err)
		}

		seg1Probe := env.ffprobeJSON(t, ctx, "", t3Seg1Path, "-show_packets")
		seg1Start, _ := assertMonotonicDTS(t, "Tier3-RandomSeek-Seg1-Video", seg1Probe.Packets, "video")
		seg1AudStart, _ := assertMonotonicDTS(t, "Tier3-RandomSeek-Seg1-Audio", seg1Probe.Packets, "audio")
		if seg1Start < 3.70 || seg1Start > 4.30 {
			t.Fatalf("Tier 3 seg/1 canonical start time = %.4fs, want ~4.0s (not 0.0s)", seg1Start)
		}
		if seg1DriftMS := math.Abs(seg1Start-seg1AudStart) * 1000.0; seg1DriftMS >= 45.0 {
			t.Fatalf("Tier 3 seg/1 A/V sync offset %.2fms exceeds 45ms bound (video=%.4fs audio=%.4fs)",
				seg1DriftMS, seg1Start, seg1AudStart)
		}

		seg0Probe := env.ffprobeJSON(t, ctx, "", t3Seg0Path, "-show_packets")
		seg0Start, _ := assertMonotonicDTS(t, "Tier3-RandomSeek-Seg0-Video", seg0Probe.Packets, "video")
		seg0AudStart, _ := assertMonotonicDTS(t, "Tier3-RandomSeek-Seg0-Audio", seg0Probe.Packets, "audio")
		if seg0Start < -0.10 || seg0Start > 0.30 {
			t.Fatalf("Tier 3 seg/0 canonical start time = %.4fs, want ~0.0s", seg0Start)
		}
		if seg0DriftMS := math.Abs(seg0Start-seg0AudStart) * 1000.0; seg0DriftMS >= 45.0 {
			t.Fatalf("Tier 3 seg/0 A/V sync offset %.2fms exceeds 45ms bound (video=%.4fs audio=%.4fs)",
				seg0DriftMS, seg0Start, seg0AudStart)
		}

		t3ReassembledPath := filepath.Join(workDir, "tier3_random_seek_reassembled.mp4")
		var t3Combined bytes.Buffer
		t3Combined.Write(t3Init0)
		t3Combined.Write(t3Seg0)
		t3Combined.Write(t3Seg1)
		if err := os.WriteFile(t3ReassembledPath, t3Combined.Bytes(), 0o600); err != nil {
			t.Fatalf("write tier3_random_seek_reassembled.mp4: %v", err)
		}

		env.assertFFmpegCleanDecode(t, ctx, "", t3ReassembledPath)
		t3CombinedProbe := env.ffprobeJSON(t, ctx, "", t3ReassembledPath, "-show_packets")
		t3VidStart, t3VidCount := assertMonotonicDTS(t, "Tier3-Reassembled-Video", t3CombinedProbe.Packets, "video")
		t3DriftMS := math.Abs(t3VidStart-seg0AudStart) * 1000.0
		t.Logf("Tier 3 Random-Seek CMAF: seg1_start=%.3fs seg0_start=%.3fs combined_video_pkts=%d av_drift=%.2fms",
			seg1Start, seg0Start, t3VidCount, t3DriftMS)
		if t3DriftMS >= 45.0 {
			t.Fatalf("Tier 3 reassembled A/V sync offset %.2fms exceeds 45ms bound (video=%.4fs audio=%.4fs)",
				t3DriftMS, t3VidStart, seg0AudStart)
		}
	})

	t.Run("HDR10MetadataPreservation_PureGoCMAF", func(t *testing.T) {
		workDir := t.TempDir()
		hdrSrcPath := filepath.Join(workDir, "hdr10_4s_10bit.mp4")
		hdrEnc := env.synthesizeHDR10FixtureMP4(t, ctx, hdrSrcPath)

		srcProbe := env.ffprobeJSON(t, ctx, "", hdrSrcPath, "-show_streams")
		if len(srcProbe.Streams) == 0 {
			t.Fatal("HDR10 source probe returned 0 streams")
		}
		srcV := srcProbe.Streams[0]
		if srcV.ColorPrimaries != "bt2020" || srcV.ColorTransfer != "smpte2084" || srcV.ColorSpace != "bt2020nc" {
			t.Fatalf("synthesized HDR10 fixture (%s) did not carry BT.2020 PQ metadata: primaries=%q transfer=%q space=%q",
				hdrEnc, srcV.ColorPrimaries, srcV.ColorTransfer, srcV.ColorSpace)
		}

		remuxEng := startTestRustRemuxEngine(t, ctx)
		f, err := os.Open(hdrSrcPath)
		if err != nil {
			t.Fatalf("open HDR10 fixture: %v", err)
		}
		defer func() { _ = f.Close() }()

		in := media.RustRemuxInput{File: f}
		rtIdx, err := remuxEng.BuildIndex(ctx, in, 4000, 0, nil)
		if err != nil {
			t.Fatalf("BuildIndex(HDR10): %v", err)
		}
		if rtIdx.VideoTrack == nil || rtIdx.VideoTrack.ColorInfo == nil {
			t.Fatalf("expected non-nil VideoTrack.ColorInfo after indexing HDR10 MP4")
		}
		hdrVideoInit, err := remuxEng.BuildInit(ctx, in, rtIdx.VideoStreamIndex)
		if err != nil {
			t.Fatalf("BuildInit(HDR10): %v", err)
		}

		segs := rtIdx.SegmentSpecs()
		if len(segs) == 0 {
			t.Fatal("expected at least 1 segment from HDR10 index")
		}
		seg0, _, err := remuxEng.RemuxSegment(ctx, in, media.RemuxSegmentRequest{
			StreamIndex:    rtIdx.VideoStreamIndex,
			TrackID:        1,
			StartMS:        segs[0].StartMS,
			EndMS:          segs[0].EndMS,
			SequenceNumber: 1,
			IsLastSegment:  len(segs) == 1,
		})
		if err != nil {
			t.Fatalf("RemuxSegment(HDR10, 0): %v", err)
		}

		hdrRemuxPath := filepath.Join(workDir, "hdr10_remux.mp4")
		var remuxBuf bytes.Buffer
		remuxBuf.Write(hdrVideoInit)
		remuxBuf.Write(seg0)
		if err := os.WriteFile(hdrRemuxPath, remuxBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write hdr10_remux.mp4: %v", err)
		}

		env.assertFFmpegCleanDecode(t, ctx, "", hdrRemuxPath)
		remuxProbe := env.ffprobeJSON(t, ctx, "", hdrRemuxPath, "-show_streams")
		if len(remuxProbe.Streams) == 0 {
			t.Fatal("HDR10 remux probe returned 0 streams")
		}
		outV := remuxProbe.Streams[0]
		t.Logf("HDR10 Pure-Go CMAF + goby.idx.v1 (encoder=%s): codec=%s pix_fmt=%s primaries=%s transfer=%s space=%s",
			hdrEnc, outV.CodecName, outV.PixFmt, outV.ColorPrimaries, outV.ColorTransfer, outV.ColorSpace)

		if outV.ColorPrimaries != "bt2020" {
			t.Fatalf("HDR10 color_primaries lost: got %q, want %q", outV.ColorPrimaries, "bt2020")
		}
		if outV.ColorTransfer != "smpte2084" {
			t.Fatalf("HDR10 color_transfer lost: got %q, want %q", outV.ColorTransfer, "smpte2084")
		}
		if outV.ColorSpace != "bt2020nc" {
			t.Fatalf("HDR10 color_space lost: got %q, want %q", outV.ColorSpace, "bt2020nc")
		}
	})

	t.Run("ContinuousSeekChunkedBoundaries_NoTruncatedCache", func(t *testing.T) {
		runnerVCodec, ok := env.selectRunnerVideoCodec()
		if !ok {
			t.Skip("no software video encoder supported by LocalFFmpegRunner")
		}
		_, runnerACodec, ok := env.selectAudioEncoder()
		if !ok {
			t.Skip("no supported audio encoder")
		}

		segStore, err := segcache.NewRingStore(32<<20, "")
		if err != nil {
			t.Fatalf("NewRingStore: %v", err)
		}

		allowRestCh := make(chan struct{})
		gatedRunner := &mqGatedLocalRunner{
			inner:        newMQHelperRunner(t, ctx),
			gateSegIndex: 1,
			firstChunkCh: make(chan struct{}),
			allowRestCh:  allowRestCh,
		}
		defer close(allowRestCh)

		sched, err := compute.NewScheduler(gatedRunner, segStore, compute.SchedulerConfig{
			MaxPoolSlots:      2,
			QueueTimeout:      5 * time.Second,
			LookaheadSegments: 2,
			IdleTimeout:       15 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewScheduler: %v", err)
		}
		defer func() { _ = sched.Close() }()

		const (
			sessID  int64 = 4040
			assetID int64 = 9004
			prof          = "mq-seek-chunked"
		)

		makeReq := func(segIdx int) compute.SegmentRequest {
			startMS := int64(0)
			if segIdx > 0 {
				startMS = int64(segIdx) * 4000
			}
			return compute.SegmentRequest{
				SessionID:      sessID,
				AssetID:        assetID,
				MediaRevision:  1,
				ProfileHash:    prof,
				Track:          "muxed",
				SegmentIndex:   segIdx,
				GridDurationMS: 4000,
				Mode:           compute.ModeWindowCMAF,
				WindowSpec: &hwspec.WindowTranscodeSpec{
					Input:            sdrFixturePath,
					VideoStreamIndex: 0,
					AudioStreamIndex: 1,
					StartMS:          startMS,
					GridDurationMS:   4000,
					ChunkDurationMS:  500,
					VideoCodec:       runnerVCodec,
					VideoBitrateBPS:  2_000_000,
					AudioCodec:       runnerACodec,
					AudioBitrateBPS:  128_000,
					Threads:          2,
				},
			}
		}

		// Start seg/1 first and gate it mid-segment after chunk 1, then seek backward to seg/0
		// so Scheduler MUST preempt the forward seg/1 stream (which can never cover seg/0).
		req1 := makeReq(1)
		seg1Ctx, seg1Cancel := context.WithCancel(ctx)
		defer seg1Cancel()

		var seg1PartialBytes int
		seg1Done := make(chan error, 1)
		go func() {
			_, _, serr := sched.StreamSegmentHandles(seg1Ctx, req1, func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
				seg1PartialBytes += int(part.Len())
				return nil
			})
			seg1Done <- serr
		}()

		// Wait until segment 1 is genuinely mid-flight after emitting chunk 1.
		select {
		case <-gatedRunner.firstChunkCh:
		case serr := <-seg1Done:
			t.Fatalf("seg/1 exited before emitting mid-segment chunk 1: %v", serr)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for seg/1 mid-segment chunk 1: %v", ctx.Err())
		}

		// Cancel in-flight seg/1 client and immediately land a backward seek on seg/0 for the same session.
		seg1Cancel()
		req0 := makeReq(0)
		var seg0Streamed bytes.Buffer
		_, _, err = sched.StreamSegmentHandles(ctx, req0, func(_ mediaframe.Header, part *segcache.SegmentHandle) error {
			_, werr := part.WriteTo(&seg0Streamed)
			return werr
		})
		if err != nil {
			t.Fatalf("landed seek StreamSegmentHandles(seg/0) failed: %v", err)
		}

		select {
		case seg1Err := <-seg1Done:
			if seg1Err == nil {
				t.Fatal("expected mid-segment cancelled/preempted seg/1 to return non-nil error")
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for cancelled seg/1 goroutine: %v", ctx.Err())
		}

		// Invariant 1: Cancelled/preempted partial seg/1 MUST NOT be committed to segcache.
		if truncated, getErr := segStore.Get(ctx, req1.CacheKey(1)); getErr == nil {
			t.Fatalf("truncated mid-seek seg/1 was illegally committed to segcache (%d bytes)", len(truncated))
		}

		// Invariant 2: Final landed seek seg/0 MUST be committed in full to segcache and decode cleanly.
		cachedSeg0, err := segStore.Get(ctx, req0.CacheKey(0))
		if err != nil {
			t.Fatalf("landed seg/0 missing from segcache: %v", err)
		}
		if !bytes.Equal(cachedSeg0, seg0Streamed.Bytes()) {
			t.Fatalf("cached seg/0 (%d bytes) differs from streamed bytes (%d bytes)", len(cachedSeg0), seg0Streamed.Len())
		}
		cachedInit, err := segStore.Get(ctx, req0.CacheKey(-1))
		if err != nil {
			t.Fatalf("init.mp4 missing from segcache: %v", err)
		}

		workDir := t.TempDir()
		landedPath := filepath.Join(workDir, "landed_seek_seg0.mp4")
		var landedBuf bytes.Buffer
		landedBuf.Write(cachedInit)
		landedBuf.Write(cachedSeg0)
		if err := os.WriteFile(landedPath, landedBuf.Bytes(), 0o600); err != nil {
			t.Fatalf("write landed_seek_seg0.mp4: %v", err)
		}

		env.assertFFmpegCleanDecode(t, ctx, "", landedPath)
		landedProbe := env.ffprobeJSON(t, ctx, "", landedPath, "-show_format", "-show_packets")
		landedStart, landedPkts := assertMonotonicDTS(t, "LandedSeek-Seg0", landedProbe.Packets, "video")
		if landedStart < -0.10 || landedStart > 0.30 {
			t.Fatalf("landed seg/0 start time = %.4fs, want ~0.0s", landedStart)
		}
		if landedPkts < 72 {
			t.Fatalf("landed seg/0 appears truncated: got only %d video packets for 4.0s @ 24fps (want >= 72)", landedPkts)
		}
		t.Logf("Continuous seek verified: aborted seg/1 (partial=%dB) NOT cached; landed seg/0 (%dB, pkts=%d, start=%.3fs) clean decode",
			seg1PartialBytes, len(cachedSeg0), landedPkts, landedStart)

		sched.ReleaseSession(sessID)
		waitUntil(t, 5*time.Second, func() bool {
			st := sched.Stats()
			return st.UsedSlots == 0 && st.ActiveStreams == 0
		})
	})
}

func makeSyntheticPGSBoxSUP(canvasW, canvasH, boxX, boxY, boxW, boxH uint16) []byte {
	var out bytes.Buffer
	appendSeg := func(pts90k uint32, segType byte, payload []byte) {
		var hdr [13]byte
		hdr[0], hdr[1] = 'P', 'G'
		binary.BigEndian.PutUint32(hdr[2:6], pts90k)
		binary.BigEndian.PutUint32(hdr[6:10], 0)
		hdr[10] = segType
		binary.BigEndian.PutUint16(hdr[11:13], uint16(len(payload)))
		out.Write(hdr[:])
		out.Write(payload)
	}

	// Display set 1 at t = 0.5s (45000 ticks @ 90kHz): Epoch Start with a solid bright-white box.
	ptsShow := uint32(45_000)
	var pcs []byte
	pcs = binary.BigEndian.AppendUint16(pcs, canvasW)
	pcs = binary.BigEndian.AppendUint16(pcs, canvasH)
	pcs = append(pcs, 0x10) // framerate byte
	pcs = binary.BigEndian.AppendUint16(pcs, 1)
	pcs = append(pcs, 0x80, 0x00, 0x00, 1) // epoch start, palette_update=0, palette_id=0, num_objects=1
	pcs = binary.BigEndian.AppendUint16(pcs, 0)
	pcs = append(pcs, 0, 0) // window_id=0, cropped=0
	pcs = binary.BigEndian.AppendUint16(pcs, boxX)
	pcs = binary.BigEndian.AppendUint16(pcs, boxY)
	appendSeg(ptsShow, 0x16, pcs)

	var wds []byte
	wds = append(wds, 1, 0) // 1 window, id=0
	wds = binary.BigEndian.AppendUint16(wds, boxX)
	wds = binary.BigEndian.AppendUint16(wds, boxY)
	wds = binary.BigEndian.AppendUint16(wds, boxW)
	wds = binary.BigEndian.AppendUint16(wds, boxH)
	appendSeg(ptsShow, 0x17, wds)

	// PDS: palette_id=0, version=0, entry 1 = bright white (Y=235, Cr=128, Cb=128, Alpha=255)
	pds := []byte{0, 0, 1, 235, 128, 128, 255}
	appendSeg(ptsShow, 0x14, pds)

	// ODS: RLE solid box of palette index 1 (boxW <= 63 per run or 2-byte run)
	var rle []byte
	for row := uint16(0); row < boxH; row++ {
		rem := boxW
		for rem > 0 {
			run := rem
			if run > 63 {
				run = 63
			}
			// 0x00, 0x80|run, color_idx (color run of 3..63 pixels)
			rle = append(rle, 0x00, byte(0x80|run), 1)
			rem -= run
		}
		rle = append(rle, 0x00, 0x00) // end of line
	}
	var ods []byte
	ods = binary.BigEndian.AppendUint16(ods, 0) // object_id=0
	ods = append(ods, 0, 0xC0)                  // version=0, first+last in sequence
	dataLen := uint32(4 + len(rle))
	ods = append(ods, byte(dataLen>>16), byte(dataLen>>8), byte(dataLen))
	ods = binary.BigEndian.AppendUint16(ods, boxW)
	ods = binary.BigEndian.AppendUint16(ods, boxH)
	ods = append(ods, rle...)
	appendSeg(ptsShow, 0x15, ods)
	appendSeg(ptsShow, 0x80, nil)

	// Display set 2 at t = 3.0s (270000 ticks @ 90kHz): empty PCS clears screen.
	ptsClear := uint32(270_000)
	var clearPCS []byte
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, canvasW)
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, canvasH)
	clearPCS = append(clearPCS, 0x10)
	clearPCS = binary.BigEndian.AppendUint16(clearPCS, 2)
	clearPCS = append(clearPCS, 0x00, 0x00, 0x00, 0) // normal, 0 objects
	appendSeg(ptsClear, 0x16, clearPCS)
	appendSeg(ptsClear, 0x80, nil)

	return out.Bytes()
}

// TestRustPGSBitmapSubtitleBurnIn_EndToEnd verifies real libavcodec PGS bitmap
// subtitle decoding + YUV alpha compositing inside goby-media-worker end-to-end.
func TestRustPGSBitmapSubtitleBurnIn_EndToEnd(t *testing.T) {
	env := probeMQEnv(t)
	if !env.encoders["libx264"] {
		t.Skip("libx264 not available; skipping PGS bitmap burn-in E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	supPath := filepath.Join(dir, "box.sup")
	if err := os.WriteFile(supPath, makeSyntheticPGSBoxSUP(320, 180, 100, 60, 120, 60), 0o600); err != nil {
		t.Fatalf("write box.sup: %v", err)
	}
	mkvPath := filepath.Join(dir, "black_with_pgs.mkv")
	cmd := exec.CommandContext(ctx, env.ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d=4",
		"-f", "sup", "-i", supPath,
		"-map", "0:v:0", "-map", "1:s:0",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		"-c:s", "copy",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mux black_with_pgs.mkv failed: %v\n%s", err, string(out))
	}

	runner := newMQHelperRunner(t, ctx)
	var initSeg, seg0 []byte
	err := runMQProgressive(ctx, runner, compute.SegmentRequest{
		SessionID:      2001,
		AssetID:        9201,
		MediaRevision:  1,
		ProfileHash:    "pgs-burn-e2e",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           compute.ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:                   mkvPath,
			VideoStreamIndex:        0,
			AudioStreamIndex:        -1,
			GridDurationMS:          4000,
			ChunkDurationMS:         500,
			VideoCodec:              "h264",
			TargetWidth:             320,
			TargetHeight:            180,
			VideoBitrateBPS:         1_500_000,
			BurnSubtitleCodec:       "pgs",
			BurnSubtitleStreamIndex: 1,
			Threads:                 2,
		},
	}, func(segIdx int, chunk []byte, _ bool) error {
		if segIdx == -1 {
			initSeg = append(initSeg, chunk...)
		} else if segIdx == 0 {
			seg0 = append(seg0, chunk...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("PGS burn-in RunStreamProgressive failed: %v", err)
	}
	if len(initSeg) == 0 || len(seg0) == 0 {
		t.Fatalf("empty output: init=%d seg0=%d", len(initSeg), len(seg0))
	}

	outMP4 := filepath.Join(dir, "burned_seg0.mp4")
	if err := os.WriteFile(outMP4, append(append([]byte(nil), initSeg...), seg0...), 0o600); err != nil {
		t.Fatalf("write burned_seg0.mp4: %v", err)
	}

	// Sample frame at t=1.5s (inside [0.5s, 3.0s] active PGS cue) -> must contain bright white box (YMAX >= 200).
	probeYMax := func(atSec string) float64 {
		c := exec.CommandContext(ctx, env.ffmpegBin,
			"-hide_banner", "-loglevel", "info",
			"-ss", atSec, "-i", outMP4, "-frames:v", "1",
			"-vf", "signalstats,metadata=print:file=-",
			"-f", "null", "-",
		)
		raw, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("signalstats at %s failed: %v\n%s", atSec, err, string(raw))
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if idx := strings.Index(line, "lavfi.signalstats.YMAX="); idx >= 0 {
				vStr := strings.TrimSpace(line[idx+len("lavfi.signalstats.YMAX="):])
				var v float64
				if _, err := fmt.Sscanf(vStr, "%f", &v); err == nil {
					return v
				}
			}
		}
		t.Fatalf("YMAX not found in signalstats at %s:\n%s", atSec, string(raw))
		return 0
	}

	ymaxActive := probeYMax("1.5")
	ymaxCleared := probeYMax("3.5")
	t.Logf("PGS bitmap burn-in verified: active(1.5s) YMAX=%.1f, cleared(3.5s) YMAX=%.1f", ymaxActive, ymaxCleared)
	if ymaxActive < 200 {
		t.Fatalf("expected burned-in bright white PGS box at 1.5s (YMAX >= 200), got %.1f", ymaxActive)
	}
	if ymaxCleared > 40 {
		t.Fatalf("expected PGS clear-screen black frame at 3.5s (YMAX <= 40), got %.1f", ymaxCleared)
	}
}

func TestRustTextSubtitleBurnIn_EndToEnd(t *testing.T) {
	env := probeMQEnv(t)
	if !env.encoders["libx264"] {
		t.Skip("libx264 not available; skipping ASS text subtitle burn-in E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "black_for_ass.mkv")
	cmd := exec.CommandContext(ctx, env.ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mux black_for_ass.mkv failed: %v\n%s", err, string(out))
	}

	// Use an ASS vector drawing (\p1) white box active on [0.5s, 3.0s] so libass
	// renders deterministic R8 glyph bitmaps without depending on installed fonts.
	assPath := filepath.Join(dir, "overlay.ass")
	assContent := `[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 180

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Sans,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,7,0,0,0,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.50,0:00:03.00,Default,,0,0,0,,{\p1\c&HFFFFFF&\bord0\shad0\an7\pos(80,50)}m 0 0 l 160 0 l 160 80 l 0 80
`
	if err := os.WriteFile(assPath, []byte(assContent), 0o600); err != nil {
		t.Fatalf("write overlay.ass: %v", err)
	}

	runner := newMQHelperRunner(t, ctx)
	var initSeg, seg0 []byte
	err := runMQProgressive(ctx, runner, compute.SegmentRequest{
		SessionID:      2002,
		AssetID:        9202,
		MediaRevision:  1,
		ProfileHash:    "ass-burn-e2e",
		Track:          "video",
		SegmentIndex:   0,
		GridDurationMS: 4000,
		Mode:           compute.ModeWindowCMAF,
		WindowSpec: &hwspec.WindowTranscodeSpec{
			Input:            mkvPath,
			VideoStreamIndex: 0,
			AudioStreamIndex: -1,
			GridDurationMS:   4000,
			ChunkDurationMS:  500,
			VideoCodec:       "h264",
			TargetWidth:      320,
			TargetHeight:     180,
			VideoBitrateBPS:  1_500_000,
			BurnSubtitlePath: assPath,
			Threads:          2,
		},
	}, func(segIdx int, chunk []byte, _ bool) error {
		if segIdx == -1 {
			initSeg = append(initSeg, chunk...)
		} else if segIdx == 0 {
			seg0 = append(seg0, chunk...)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("ASS burn-in RunStreamProgressive failed: %v", err)
	}
	if len(initSeg) == 0 || len(seg0) == 0 {
		t.Fatalf("empty output: init=%d seg0=%d", len(initSeg), len(seg0))
	}

	outMP4 := filepath.Join(dir, "burned_ass_seg0.mp4")
	if err := os.WriteFile(outMP4, append(append([]byte(nil), initSeg...), seg0...), 0o600); err != nil {
		t.Fatalf("write burned_ass_seg0.mp4: %v", err)
	}

	probeYMax := func(atSec string) float64 {
		c := exec.CommandContext(ctx, env.ffmpegBin,
			"-hide_banner", "-loglevel", "info",
			"-ss", atSec, "-i", outMP4, "-frames:v", "1",
			"-vf", "signalstats,metadata=print:file=-",
			"-f", "null", "-",
		)
		raw, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("signalstats at %s failed: %v\n%s", atSec, err, string(raw))
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if idx := strings.Index(line, "lavfi.signalstats.YMAX="); idx >= 0 {
				vStr := strings.TrimSpace(line[idx+len("lavfi.signalstats.YMAX="):])
				var v float64
				if _, err := fmt.Sscanf(vStr, "%f", &v); err == nil {
					return v
				}
			}
		}
		t.Fatalf("YMAX not found in signalstats at %s:\n%s", atSec, string(raw))
		return 0
	}

	ymaxActive := probeYMax("1.5")
	ymaxCleared := probeYMax("3.5")
	t.Logf("ASS text subtitle burn-in verified: active(1.5s) YMAX=%.1f, cleared(3.5s) YMAX=%.1f", ymaxActive, ymaxCleared)
	if ymaxActive < 200 {
		t.Fatalf("expected burned-in bright white ASS overlay at 1.5s (YMAX >= 200), got %.1f", ymaxActive)
	}
	if ymaxCleared > 40 {
		t.Fatalf("expected cleared black frame after ASS cue at 3.5s (YMAX <= 40), got %.1f", ymaxCleared)
	}
}

func probeFrameYMax(t *testing.T, ctx context.Context, ffmpegBin, mp4Path, atSec string) float64 {
	t.Helper()
	c := exec.CommandContext(ctx, ffmpegBin,
		"-hide_banner", "-loglevel", "info",
		"-ss", atSec, "-i", mp4Path, "-frames:v", "1",
		"-vf", "signalstats,metadata=print:file=-",
		"-f", "null", "-",
	)
	raw, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("signalstats at %s failed: %v\n%s", atSec, err, string(raw))
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if idx := strings.Index(line, "lavfi.signalstats.YMAX="); idx >= 0 {
			vStr := strings.TrimSpace(line[idx+len("lavfi.signalstats.YMAX="):])
			var v float64
			if _, err := fmt.Sscanf(vStr, "%f", &v); err == nil {
				return v
			}
		}
	}
	t.Fatalf("YMAX not found in signalstats at %s:\n%s", atSec, string(raw))
	return 0
}

func findSystemTrueTypeFontsDir() string {
	candidates := []string{
		"/usr/share/fonts/truetype/dejavu",
		"/usr/share/fonts/truetype/liberation",
		"/usr/share/fonts/truetype",
		"/usr/share/fonts",
		"/Library/Fonts",
		"/System/Library/Fonts",
	}
	for _, dir := range candidates {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			lower := strings.ToLower(e.Name())
			if strings.HasSuffix(lower, ".ttf") || strings.HasSuffix(lower, ".otf") {
				return dir
			}
		}
	}
	return ""
}

func TestRustSRTAndWebVTTSubtitleBurnIn_EndToEnd(t *testing.T) {
	env := probeMQEnv(t)
	if !env.encoders["libx264"] {
		t.Skip("libx264 not available; skipping SRT/WebVTT subtitle burn-in E2E")
	}
	fontsDir := findSystemTrueTypeFontsDir()
	if fontsDir == "" {
		t.Skip("no system TrueType/OpenType fonts directory found; skipping SRT/WebVTT glyph burn-in E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	dir := t.TempDir()
	mkvPath := filepath.Join(dir, "black_for_srt_vtt.mkv")
	cmd := exec.CommandContext(ctx, env.ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=640x360:r=24:d=4",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		mkvPath,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mux black_for_srt_vtt.mkv failed: %v\n%s", err, string(out))
	}

	srtPath := filepath.Join(dir, "sample.srt")
	srtContent := "1\r\n00:00:00,500 --> 00:00:03,000\r\n<b>GOBY SRT SUBTITLE</b>\r\n<i>Direct libplacebo GPU overlay</i>\r\n"
	if err := os.WriteFile(srtPath, []byte(srtContent), 0o600); err != nil {
		t.Fatalf("write sample.srt: %v", err)
	}

	vttPath := filepath.Join(dir, "sample.vtt")
	vttContent := "WEBVTT\n\nNOTE synthetic WebVTT test\n\n00:00.500 --> 00:03.000\nGOBY WEBVTT SUBTITLE\nDirect libass R8 atlas\n"
	if err := os.WriteFile(vttPath, []byte(vttContent), 0o600); err != nil {
		t.Fatalf("write sample.vtt: %v", err)
	}

	runner := newMQHelperRunner(t, ctx)

	for _, tc := range []struct {
		name    string
		subPath string
		assetID int64
	}{
		{name: "SRT", subPath: srtPath, assetID: 9210},
		{name: "WebVTT", subPath: vttPath, assetID: 9211},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var initSeg, seg0 []byte
			err := runMQProgressive(ctx, runner, compute.SegmentRequest{
				SessionID:      tc.assetID,
				AssetID:        tc.assetID,
				MediaRevision:  1,
				ProfileHash:    "text-burn-" + strings.ToLower(tc.name),
				Track:          "video",
				SegmentIndex:   0,
				GridDurationMS: 4000,
				Mode:           compute.ModeWindowCMAF,
				WindowSpec: &hwspec.WindowTranscodeSpec{
					Input:                mkvPath,
					VideoStreamIndex:     0,
					AudioStreamIndex:     -1,
					GridDurationMS:       4000,
					ChunkDurationMS:      500,
					VideoCodec:           "h264",
					TargetWidth:          640,
					TargetHeight:         360,
					VideoBitrateBPS:      2_000_000,
					BurnSubtitlePath:     tc.subPath,
					BurnSubtitleFontsDir: fontsDir,
					Threads:              2,
				},
			}, func(segIdx int, chunk []byte, _ bool) error {
				if segIdx == -1 {
					initSeg = append(initSeg, chunk...)
				} else if segIdx == 0 {
					seg0 = append(seg0, chunk...)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("%s burn-in RunStreamProgressive failed: %v", tc.name, err)
			}
			if len(initSeg) == 0 || len(seg0) == 0 {
				t.Fatalf("%s empty output: init=%d seg0=%d", tc.name, len(initSeg), len(seg0))
			}

			outMP4 := filepath.Join(dir, "burned_"+strings.ToLower(tc.name)+".mp4")
			if err := os.WriteFile(outMP4, append(append([]byte(nil), initSeg...), seg0...), 0o600); err != nil {
				t.Fatalf("write %s: %v", outMP4, err)
			}

			ymaxActive := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "1.5")
			ymaxCleared := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "3.5")
			t.Logf("%s GPU subtitle burn-in verified (fontsDir=%s): active(1.5s) YMAX=%.1f, cleared(3.5s) YMAX=%.1f",
				tc.name, fontsDir, ymaxActive, ymaxCleared)
			if ymaxActive < 150 {
				t.Fatalf("%s expected bright burned-in text glyphs at 1.5s (YMAX >= 150), got %.1f", tc.name, ymaxActive)
			}
			if ymaxCleared > 40 {
				t.Fatalf("%s expected cleared black frame at 3.5s (YMAX <= 40), got %.1f", tc.name, ymaxCleared)
			}
		})
	}
}

func TestRustHDR10SubtitleBurnIn_EndToEnd(t *testing.T) {
	env := probeMQEnv(t)
	if !env.encoders["libx264"] || !env.encoders["libx265"] {
		t.Skip("libx264/libx265 not available; skipping HDR10 subtitle burn-in E2E")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	dir := t.TempDir()
	supPath := filepath.Join(dir, "hdr_box.sup")
	if err := os.WriteFile(supPath, makeSyntheticPGSBoxSUP(320, 180, 100, 60, 120, 60), 0o600); err != nil {
		t.Fatalf("write hdr_box.sup: %v", err)
	}

	// Synthesize a 4-second 10-bit HDR10 (BT.2020 + PQ SMPTE2084) dark video with PGS subtitle stream.
	hdrPgsMKV := filepath.Join(dir, "hdr10_with_pgs.mkv")
	cmd := exec.CommandContext(ctx, env.ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d=4",
		"-f", "sup", "-i", supPath,
		"-map", "0:v:0", "-map", "1:s:0",
		"-c:v", "libx265", "-pix_fmt", "yuv420p10le", "-preset", "ultrafast",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc",
		"-x265-params", "hdr-opt=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc",
		"-c:s", "copy",
		hdrPgsMKV,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mux hdr10_with_pgs.mkv failed: %v\n%s", err, string(out))
	}

	// Also synthesize an 8-second black video + two-cue ASS file for consecutive seek session reuse.
	seekMKV := filepath.Join(dir, "black_8s_seek.mkv")
	cmd8 := exec.CommandContext(ctx, env.ffmpegBin,
		"-y", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=320x180:r=24:d=8",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "ultrafast",
		seekMKV,
	)
	if out, err := cmd8.CombinedOutput(); err != nil {
		t.Fatalf("mux black_8s_seek.mkv failed: %v\n%s", err, string(out))
	}

	assPath := filepath.Join(dir, "hdr_overlay.ass")
	assContent := `[Script Info]
ScriptType: v4.00+
PlayResX: 320
PlayResY: 180

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Sans,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,0,0,7,0,0,0,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:00.50,0:00:03.00,Default,,0,0,0,,{\p1\c&HFFFFFF&\bord0\shad0\an7\pos(80,50)}m 0 0 l 160 0 l 160 80 l 0 80
Dialogue: 0,0:00:04.50,0:00:07.00,Default,,0,0,0,,{\p1\c&HFFFFFF&\bord0\shad0\an7\pos(80,50)}m 0 0 l 160 0 l 160 80 l 0 80
`
	if err := os.WriteFile(assPath, []byte(assContent), 0o600); err != nil {
		t.Fatalf("write hdr_overlay.ass: %v", err)
	}

	runner := newMQHelperRunner(t, ctx)

	t.Run("HDR10ToSDR_PGSBitmapBurnIn", func(t *testing.T) {
		var initSeg, seg0 []byte
		err := runMQProgressive(ctx, runner, compute.SegmentRequest{
			SessionID:      2020,
			AssetID:        9220,
			MediaRevision:  1,
			ProfileHash:    "hdr10-sdr-pgs-e2e",
			Track:          "video",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           compute.ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:                   hdrPgsMKV,
				VideoStreamIndex:        0,
				AudioStreamIndex:        -1,
				GridDurationMS:          4000,
				ChunkDurationMS:         500,
				VideoCodec:              "h264",
				SourceCodec:             "hevc",
				SourceBitDepth:          10,
				SourceHDR:               "hdr10",
				PreserveHDR:             false,
				TargetWidth:             320,
				TargetHeight:            180,
				TargetBitDepth:          8,
				VideoBitrateBPS:         1_500_000,
				BurnSubtitleCodec:       "pgs",
				BurnSubtitleStreamIndex: 1,
				Threads:                 2,
			},
		}, func(segIdx int, chunk []byte, _ bool) error {
			if segIdx == -1 {
				initSeg = append(initSeg, chunk...)
			} else if segIdx == 0 {
				seg0 = append(seg0, chunk...)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("HDR10->SDR PGS burn-in failed: %v", err)
		}
		outMP4 := filepath.Join(dir, "hdr10_to_sdr_pgs.mp4")
		if err := os.WriteFile(outMP4, append(append([]byte(nil), initSeg...), seg0...), 0o600); err != nil {
			t.Fatalf("write %s: %v", outMP4, err)
		}

		// Verify SDR BT.709 color tagging and crisp PGS white box composited in single GPU pass.
		probeOut, err := exec.CommandContext(ctx, env.ffprobeBin,
			"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,pix_fmt,color_primaries,color_transfer,color_space",
			"-of", "default=noprint_wrappers=1",
			outMP4,
		).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe hdr10_to_sdr_pgs.mp4 failed: %v\n%s", err, string(probeOut))
		}
		probeStr := string(probeOut)
		if !strings.Contains(probeStr, "pix_fmt=yuv420p") || strings.Contains(probeStr, "smpte2084") {
			t.Fatalf("expected 8-bit SDR output after HDR10->SDR tone-map, got:\n%s", probeStr)
		}

		ymaxActive := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "1.5")
		ymaxCleared := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "3.5")
		t.Logf("HDR10->SDR PGS burn-in samples: active(1.5s) YMAX=%.1f, cleared(3.5s) YMAX=%.1f", ymaxActive, ymaxCleared)
		if ymaxActive < 200 {
			t.Fatalf("expected bright SDR PGS white box at 1.5s (YMAX >= 200), got %.1f", ymaxActive)
		}
		if ymaxCleared > 40 {
			t.Fatalf("expected black cleared frame at 3.5s (YMAX <= 40), got %.1f", ymaxCleared)
		}
	})

	t.Run("PreserveHDR_10BitHEVC_ASSBurnIn", func(t *testing.T) {
		var initSeg, seg0 []byte
		err := runMQProgressive(ctx, runner, compute.SegmentRequest{
			SessionID:      2021,
			AssetID:        9221,
			MediaRevision:  1,
			ProfileHash:    "preserve-hdr-ass-e2e",
			Track:          "video",
			SegmentIndex:   0,
			GridDurationMS: 4000,
			Mode:           compute.ModeWindowCMAF,
			WindowSpec: &hwspec.WindowTranscodeSpec{
				Input:            hdrPgsMKV,
				VideoStreamIndex: 0,
				AudioStreamIndex: -1,
				GridDurationMS:   4000,
				ChunkDurationMS:  500,
				VideoCodec:       "hevc",
				SourceCodec:      "hevc",
				SourceBitDepth:   10,
				SourceHDR:        "hdr10",
				PreserveHDR:      true,
				TargetWidth:      320,
				TargetHeight:     180,
				TargetBitDepth:   10,
				VideoBitrateBPS:  2_500_000,
				BurnSubtitlePath: assPath,
				Threads:          2,
			},
		}, func(segIdx int, chunk []byte, _ bool) error {
			if segIdx == -1 {
				initSeg = append(initSeg, chunk...)
			} else if segIdx == 0 {
				seg0 = append(seg0, chunk...)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("PreserveHDR 10-bit HEVC + ASS burn-in failed: %v", err)
		}
		outMP4 := filepath.Join(dir, "preserve_hdr_ass.mp4")
		if err := os.WriteFile(outMP4, append(append([]byte(nil), initSeg...), seg0...), 0o600); err != nil {
			t.Fatalf("write %s: %v", outMP4, err)
		}

		probeOut, err := exec.CommandContext(ctx, env.ffprobeBin,
			"-v", "error", "-select_streams", "v:0",
			"-show_entries", "stream=codec_name,pix_fmt,color_primaries,color_transfer,color_space",
			"-of", "default=noprint_wrappers=1",
			outMP4,
		).CombinedOutput()
		if err != nil {
			t.Fatalf("ffprobe preserve_hdr_ass.mp4 failed: %v\n%s", err, string(probeOut))
		}
		probeStr := string(probeOut)
		for _, want := range []string{
			"codec_name=hevc",
			"pix_fmt=yuv420p10le",
			"color_primaries=bt2020",
			"color_transfer=smpte2084",
			"color_space=bt2020nc",
		} {
			if !strings.Contains(probeStr, want) {
				t.Fatalf("PreserveHDR output missing %q:\n%s", want, probeStr)
			}
		}

		// In 10-bit PQ limited-range Y ([64..940]), sRGB 203-nit reference white maps near 573
		// (never blinding 10,000-nit max ~940 and never blank ~64).
		ymaxActive := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "1.5")
		ymaxCleared := probeFrameYMax(t, ctx, env.ffmpegBin, outMP4, "3.5")
		t.Logf("PreserveHDR 10-bit PQ + ASS burn-in samples: active(1.5s) YMAX10=%.1f, cleared(3.5s) YMAX10=%.1f", ymaxActive, ymaxCleared)
		if ymaxActive < 380 || ymaxActive > 760 {
			t.Fatalf("expected 203-nit PQ-mapped ASS white box in [380, 760] (10-bit Y), got %.1f", ymaxActive)
		}
		if ymaxCleared > 120 {
			t.Fatalf("expected PQ black frame after ASS cue at 3.5s (10-bit YMAX <= 120), got %.1f", ymaxCleared)
		}
	})

	t.Run("ConsecutiveSeek_SessionReuse_ASSBurnIn", func(t *testing.T) {
		errStop := errors.New("ass-seek-seg-complete")
		runSeg := func(segIdx int, startMS int64, stopOnFinal bool, tag string) string {
			var initSeg, segBytes []byte
			rerr := runMQProgressive(ctx, runner, compute.SegmentRequest{
				SessionID:      2022,
				AssetID:        9222,
				MediaRevision:  1,
				ProfileHash:    "ass-seek-reuse",
				Track:          "video",
				SegmentIndex:   segIdx,
				GridDurationMS: 4000,
				Mode:           compute.ModeWindowCMAF,
				WindowSpec: &hwspec.WindowTranscodeSpec{
					Input:            seekMKV,
					VideoStreamIndex: 0,
					AudioStreamIndex: -1,
					StartMS:          startMS,
					DurationMS:       4000,
					GridDurationMS:   4000,
					ChunkDurationMS:  500,
					VideoCodec:       "h264",
					TargetWidth:      320,
					TargetHeight:     180,
					VideoBitrateBPS:  1_500_000,
					BurnSubtitlePath: assPath,
					Threads:          2,
				},
			}, func(s int, chunk []byte, isFinal bool) error {
				if s == -1 {
					initSeg = append(initSeg, chunk...)
				} else if s == segIdx {
					segBytes = append(segBytes, chunk...)
					if stopOnFinal && isFinal {
						return errStop
					}
				}
				return nil
			})
			if rerr != nil && !errors.Is(rerr, errStop) {
				t.Fatalf("seek %s seg %d (startMS=%d) failed: %v", tag, segIdx, startMS, rerr)
			}
			if len(initSeg) == 0 || len(segBytes) == 0 {
				t.Fatalf("seek %s seg %d empty output: init=%d seg=%d", tag, segIdx, len(initSeg), len(segBytes))
			}
			p := filepath.Join(dir, fmt.Sprintf("ass_seek_%s_seg%d.mp4", tag, segIdx))
			if err := os.WriteFile(p, append(append([]byte(nil), initSeg...), segBytes...), 0o600); err != nil {
				t.Fatalf("write %s: %v", p, err)
			}
			return p
		}

		// 1. Mid-window cancel/seek: seg1 stops on final chunk before EOF drain so
		//    CachedStreamSession stays warm (reusing demuxer, decoder, encoder, and AssOverlayRenderer),
		//    then seek backwards to seg0 in-place.
		seg1Warm := runSeg(1, 4000, true, "warm")
		seg0Warm := runSeg(0, 0, false, "warm")
		// 2. Post-EOF natural completion followed by another seek back to seg1.
		seg1AfterEOF := runSeg(1, 4000, false, "after_eof")

		for _, tc := range []struct {
			name string
			path string
		}{
			{"seg1_warm", seg1Warm},
			{"seg0_warm_reused", seg0Warm},
			{"seg1_after_eof", seg1AfterEOF},
		} {
			yActive := probeFrameYMax(t, ctx, env.ffmpegBin, tc.path, "1.5")
			yCleared := probeFrameYMax(t, ctx, env.ffmpegBin, tc.path, "3.5")
			t.Logf("ASS seek %s verified: active(1.5s)=%.1f, cleared(3.5s)=%.1f", tc.name, yActive, yCleared)
			if yActive < 200 || yCleared > 40 {
				t.Fatalf("unexpected ASS seek luma for %s: active=%.1f cleared=%.1f", tc.name, yActive, yCleared)
			}
		}
	})
}
