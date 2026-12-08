// Package workerruntime implements the stateless remote transcode and
// media-analysis worker runtime, hardware capability discovery, bounded
// FFmpeg/FFprobe job execution, mutually authenticated HTTP job server, and
// control-plane registration/heartbeat agent for Goby.
//
// This package depends only on the Go standard library and internal/workerproto,
// with zero database, library, identity, or control-plane server coupling.
package workerruntime

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const (
	defaultProbeTimeout    = 10 * time.Second
	maxProbeOutputBytes    = 2 << 20   // 2 MiB cap for ffmpeg -encoders/-decoders output
	maxFFmpegBinaryBytes   = 512 << 20 // 512 MiB cap when hashing the ffmpeg binary
	intelPCIVendorID       = "0x8086"
)

// probeEnv abstracts OS and subprocess access for deterministic testing of
// hardware capability discovery without requiring live GPUs or FFmpeg binaries.
type probeEnv struct {
	lookPath    func(file string) (string, error)
	glob        func(pattern string) ([]string, error)
	stat        func(name string) (os.FileInfo, error)
	readFile    func(name string) ([]byte, error)
	runCommand  func(ctx context.Context, name string, args ...string) ([]byte, error)
	hashBinary  func(path string) (string, error)
}

func defaultProbeEnv() probeEnv {
	return probeEnv{
		lookPath:   exec.LookPath,
		glob:       filepath.Glob,
		stat:       os.Stat,
		readFile:   os.ReadFile,
		runCommand: runBoundedCommand,
		hashBinary: sha256FileHex,
	}
}

// ProbeCapabilities inspects local GPU render nodes, NVIDIA device files, and
// FFmpeg encoder/decoder support, returning a validated HardwareCapabilities
// descriptor. If FFmpeg or hardware acceleration devices are absent or fail to
// probe, it falls back safely to workerproto.BackendSoftware.
func ProbeCapabilities(ctx context.Context, ffmpegPath string, encodeSlots, analysisSlots int) workerproto.HardwareCapabilities {
	return probeCapabilitiesWith(ctx, ffmpegPath, encodeSlots, analysisSlots, defaultProbeEnv())
}

func probeCapabilitiesWith(ctx context.Context, ffmpegPath string, encodeSlots, analysisSlots int, env probeEnv) workerproto.HardwareCapabilities {
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()

	caps := workerproto.HardwareCapabilities{
		MaxEncodeSlots:   clampSlots(encodeSlots),
		MaxAnalysisSlots: clampSlots(analysisSlots),
	}

	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}

	resolvedFFmpeg := ""
	if env.lookPath != nil {
		if p, err := env.lookPath(ffmpegPath); err == nil && p != "" {
			resolvedFFmpeg = p
		}
	}

	if resolvedFFmpeg != "" && env.hashBinary != nil {
		if sum, err := env.hashBinary(resolvedFFmpeg); err == nil && len(sum) == 64 {
			caps.FFmpegSHA256 = sum
		}
	}

	var rawEncoders, rawDecoders []string
	if resolvedFFmpeg != "" && env.runCommand != nil {
		if out, err := env.runCommand(probeCtx, resolvedFFmpeg, "-hide_banner", "-encoders"); err == nil {
			rawEncoders = parseFFmpegCodecList(out)
		}
		if out, err := env.runCommand(probeCtx, resolvedFFmpeg, "-hide_banner", "-decoders"); err == nil {
			rawDecoders = parseFFmpegCodecList(out)
		}
	}

	caps.Encoders = selectCappedCodecs(rawEncoders, workerproto.MaxCodecListCount)
	caps.Decoders = selectCappedCodecs(rawDecoders, workerproto.MaxCodecListCount)

	hasDRMRender := hasMatchingDevice(env, "/dev/dri/renderD*")
	hasNvidia := hasExistingDevice(env, "/dev/nvidia0") || hasExistingDevice(env, "/dev/nvidiactl")
	hasIntelDRM := hasIntelRenderDevice(env)

	var backends []string
	if hasNvidia && hasCodecWithSuffix(rawEncoders, "_nvenc") {
		backends = append(backends, workerproto.BackendNVENC)
	}
	if hasDRMRender && hasCodecWithSuffix(rawEncoders, "_vaapi") {
		backends = append(backends, workerproto.BackendVAAPI)
	}
	if hasDRMRender && hasIntelDRM && hasCodecWithSuffix(rawEncoders, "_qsv") {
		backends = append(backends, workerproto.BackendQSV)
	}
	if (hasDRMRender || hasNvidia) && hasCodecWithSuffix(rawEncoders, "_vulkan") {
		backends = append(backends, workerproto.BackendVulkan)
	}
	backends = append(backends, workerproto.BackendSoftware)
	caps.Backends = backends

	return caps
}

func clampSlots(n int) int {
	if n < 0 {
		return 0
	}
	if n > workerproto.MaxSlotCount {
		return workerproto.MaxSlotCount
	}
	return n
}

func runBoundedCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stdout bytes.Buffer
	lw := &limitedBuffer{buf: &stdout, limit: maxProbeOutputBytes}
	cmd.Stdout = lw
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	return stdout.Bytes(), nil
}

type limitedBuffer struct {
	buf   *bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() >= l.limit {
		return len(p), nil
	}
	remaining := l.limit - l.buf.Len()
	if len(p) > remaining {
		_, _ = l.buf.Write(p[:remaining])
		return len(p), nil
	}
	return l.buf.Write(p)
}

func sha256FileHex(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("workerruntime: ffmpeg path is not a regular file")
	}
	if info.Size() > maxFFmpegBinaryBytes {
		return "", errors.New("workerruntime: ffmpeg binary exceeds hash size limit")
	}

	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxFFmpegBinaryBytes)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hasMatchingDevice(env probeEnv, pattern string) bool {
	if env.glob == nil {
		return false
	}
	matches, err := env.glob(pattern)
	if err != nil || len(matches) == 0 {
		return false
	}
	for _, m := range matches {
		if hasExistingDevice(env, m) {
			return true
		}
	}
	return false
}

func hasExistingDevice(env probeEnv, path string) bool {
	if env.stat == nil {
		return false
	}
	_, err := env.stat(path)
	return err == nil
}

// hasIntelRenderDevice inspects sysfs PCI vendor IDs for DRM render nodes when
// accessible. If sysfs is unreadable (for example, inside minimal containers
// without /sys mounted), it falls back to true so renderD* + *_qsv remains usable.
func hasIntelRenderDevice(env probeEnv) bool {
	if env.glob == nil || env.readFile == nil {
		return true
	}
	vendors, err := env.glob("/sys/class/drm/renderD*/device/vendor")
	if err != nil || len(vendors) == 0 {
		return true
	}
	readAny := false
	for _, vendorFile := range vendors {
		raw, err := env.readFile(vendorFile)
		if err != nil {
			continue
		}
		readAny = true
		if strings.EqualFold(strings.TrimSpace(string(raw)), intelPCIVendorID) {
			return true
		}
	}
	return !readAny
}

func hasCodecWithSuffix(codecs []string, suffix string) bool {
	for _, c := range codecs {
		if strings.HasSuffix(c, suffix) {
			return true
		}
	}
	return false
}

// parseFFmpegCodecList extracts valid codec names from `ffmpeg -hide_banner -encoders`
// or `ffmpeg -hide_banner -decoders` output.
func parseFFmpegCodecList(output []byte) []string {
	scanner := bufio.NewScanner(bytes.NewReader(output))
	seen := make(map[string]struct{})
	var codecs []string
	pastHeader := false

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !pastHeader {
			if strings.HasPrefix(line, "------") {
				pastHeader = true
			}
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		flags := fields[0]
		if len(flags) != 6 {
			continue
		}
		switch flags[0] {
		case 'V', 'A', 'S':
		default:
			continue
		}
		name := fields[1]
		if !isValidWireCodecName(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		codecs = append(codecs, name)
	}
	return codecs
}

func isValidWireCodecName(value string) bool {
	if value == "" || len(value) > workerproto.MaxCodecNameLength {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// selectCappedCodecs deduplicates, prioritizes hardware and core media codecs,
// and caps the returned slice to limit so HardwareCapabilities.Validate always passes.
func selectCappedCodecs(codecs []string, limit int) []string {
	if len(codecs) == 0 || limit <= 0 {
		return nil
	}
	var priority, rest []string
	seen := make(map[string]struct{}, len(codecs))
	for _, c := range codecs {
		if !isValidWireCodecName(c) {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		if isPriorityCodec(c) {
			priority = append(priority, c)
		} else {
			rest = append(rest, c)
		}
	}
	sort.Strings(priority)
	sort.Strings(rest)

	out := make([]string, 0, min(len(priority)+len(rest), limit))
	for _, c := range priority {
		if len(out) >= limit {
			break
		}
		out = append(out, c)
	}
	for _, c := range rest {
		if len(out) >= limit {
			break
		}
		out = append(out, c)
	}
	return out
}

func isPriorityCodec(name string) bool {
	for _, suffix := range []string{"_vaapi", "_nvenc", "_qsv", "_vulkan", "_cuvid", "_amf", "_videotoolbox"} {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	switch name {
	case "libx264", "libx265", "libsvtav1", "libaom-av1", "libvpx", "libvpx-vp9",
		"h264", "hevc", "av1", "vp9", "vp8", "mpeg2video", "mpeg4", "vc1", "mjpeg",
		"aac", "libopus", "opus", "libmp3lame", "mp3", "ac3", "eac3", "flac",
		"vorbis", "libvorbis", "dts", "dca", "truehd", "pcm_s16le",
		"subrip", "ass", "ssa", "webvtt", "mov_text", "dvdsub", "pgssub":
		return true
	default:
		return false
	}
}

// SystemLoadAverage reads the 1-minute system load average from /proc/loadavg
// when available, returning 0 on non-Linux hosts or if unreadable.
func SystemLoadAverage() float64 {
	return parseLoadAvgFile("/proc/loadavg")
}

func parseLoadAvgFile(path string) float64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > workerproto.MaxLoadAverage {
		return workerproto.MaxLoadAverage
	}
	return v
}
