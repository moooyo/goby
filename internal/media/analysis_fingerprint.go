package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type AnalysisAvailability struct {
	IntroSkipperAvailable bool
	IntroFFmpegPath       string
	IntroFFmpegSHA256     string
	IntroSkipperReason    string
	PreviewAvailable      bool
	FFmpegPath            string
	FFmpegSHA256          string
	FFprobePath           string
	FFprobeSHA256         string
	VideoReason           string
}

type analysisTool struct {
	path   string
	file   *os.File
	before os.FileInfo
	sha    string
}

func analysisOpenTool(ctx context.Context, path string) (*analysisTool, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\x00\r\n") {
		return nil, ErrAnalysisUnavailable
	}
	resolved, err := exec.LookPath(path)
	if err != nil {
		return nil, ErrAnalysisUnavailable
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return nil, err
	}
	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil {
		return nil, ErrAnalysisUnavailable
	}
	file, err := openLocalMedia(resolved)
	if err != nil {
		return nil, ErrAnalysisUnavailable
	}
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > 256<<20 || before.Mode().Perm()&0111 == 0 {
		file.Close()
		return nil, ErrAnalysisUnavailable
	}
	digest, err := cachedToolFileDigest(ctx, file, before)
	if err != nil {
		file.Close()
		return nil, err
	}
	tool := &analysisTool{path: resolved, file: file, before: before, sha: digest}
	if err := tool.check(); err != nil {
		file.Close()
		return nil, err
	}
	return tool, nil
}

func analysisValidSHA256(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func analysisOpenToolExpected(ctx context.Context, path, expected string) (*analysisTool, error) {
	if expected != "" && !analysisValidSHA256(expected) {
		return nil, fmt.Errorf("%w: malformed admitted executable digest", ErrAnalysisUnavailable)
	}
	tool, err := analysisOpenTool(ctx, path)
	if err != nil {
		return nil, err
	}
	if expected != "" && tool.sha != expected {
		tool.file.Close()
		return nil, fmt.Errorf("%w: executable differs from admitted bytes", ErrAnalysisUnavailable)
	}
	return tool, nil
}

func (tool *analysisTool) check() error {
	pathInfo, err := os.Stat(tool.path)
	if err != nil || !os.SameFile(tool.before, pathInfo) || mediaEditCheckUnchanged(tool.file, tool.before) != nil {
		return fmt.Errorf("%w: analysis executable changed", ErrAnalysisUnavailable)
	}
	return nil
}

func (e AnalysisExtractor) Availability(ctx context.Context) (AnalysisAvailability, error) {
	var result AnalysisAvailability
	if ctx == nil {
		return result, ErrAnalysisUnavailable
	}
	bounded, release, err := analysisAcquire(ctx, 20*time.Second)
	if err != nil {
		return result, err
	}
	defer release()
	if err := e.introSkipperAvailability(bounded, &result); err != nil {
		return result, err
	}
	ffmpeg, err := analysisOpenToolExpected(bounded, e.FFmpegPath, e.ExpectedFFmpegSHA256)
	if err != nil {
		result.VideoReason = "ffmpeg_unavailable"
		return result, nil
	}
	defer ffmpeg.file.Close()
	result.FFmpegPath, result.FFmpegSHA256 = ffmpeg.path, ffmpeg.sha
	query := func(args ...string) (string, error) {
		var data []byte
		sink := &analysisDiscardStderr{}
		err := runAnalysisProcess(bounded, "/proc/self/fd/3", nil, nil, args, 5*time.Second, 128<<10, sink,
			func(reader io.Reader) error { var err error; data, err = io.ReadAll(reader); return err }, ffmpeg.file)
		if err == nil {
			err = sink.failure()
		}
		return string(data), err
	}
	version, versionErr := query("-version")
	filters, filterErr := query("-hide_banner", "-filters")
	encoders, encoderErr := query("-hide_banner", "-encoders")
	if versionErr != nil || filterErr != nil || encoderErr != nil || !analysisFFmpegVersion(version) || ffmpeg.check() != nil {
		if err := bounded.Err(); err != nil {
			return result, err
		}
		result.VideoReason = "ffmpeg_profile_unavailable"
		return result, nil
	}
	has := func(document, name string) bool {
		for _, line := range strings.Split(document, "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[1] == name {
				return true
			}
		}
		return false
	}
	videoReady := true
	for _, name := range []string{"select", "showinfo", "scale", "format", "trim", "sidedata", "transpose", "hflip", "vflip", "setsar"} {
		videoReady = videoReady && has(filters, name)
	}
	visualReady := videoReady && has(encoders, "rawvideo")
	result.PreviewAvailable = visualReady && has(encoders, "wrapped_avframe")
	if !visualReady {
		result.VideoReason = "video_filters_unavailable"
	} else if !result.PreviewAvailable {
		result.VideoReason = "preview_encoder_unavailable"
	}
	probe, probeErr := analysisOpenToolExpected(bounded, e.FFprobePath, e.ExpectedFFprobeSHA256)
	if probeErr == nil {
		defer probe.file.Close()
		probeErr = analysisValidateFFprobe(bounded, probe)
		if probeErr == nil {
			result.FFprobePath, result.FFprobeSHA256 = probe.path, probe.sha
		}
	}
	if probeErr != nil {
		result.PreviewAvailable = false
		result.VideoReason = "geometry_probe_unavailable"
	}
	return result, nil
}

func analysisFFmpegVersion(output string) bool {
	fields := strings.Fields(output)
	return len(fields) >= 3 && fields[0] == "ffmpeg" && fields[1] == "version" && (fields[2] == "9.0.1" || strings.HasPrefix(fields[2], "9.0.1-"))
}

func analysisValidateFFmpeg(ctx context.Context, tool *analysisTool) error {
	var data []byte
	sink := &analysisDiscardStderr{}
	err := runAnalysisProcess(ctx, "/proc/self/fd/3", nil, nil, []string{"-version"}, 5*time.Second, 128<<10, sink,
		func(reader io.Reader) error { var err error; data, err = io.ReadAll(reader); return err }, tool.file)
	if err != nil {
		return err
	}
	if err := sink.failure(); err != nil {
		return err
	}
	if !analysisFFmpegVersion(string(data)) {
		return fmt.Errorf("%w: FFmpeg 9.0.1 is required by the timestamp evidence parser", ErrAnalysisUnavailable)
	}
	return tool.check()
}

func analysisValidateFFprobe(ctx context.Context, tool *analysisTool) error {
	var data []byte
	sink := &analysisDiscardStderr{}
	err := runAnalysisProcess(ctx, "/proc/self/fd/3", nil, nil, []string{"-version"}, 5*time.Second, 128<<10, sink,
		func(reader io.Reader) error { var err error; data, err = io.ReadAll(reader); return err }, tool.file)
	if err != nil {
		return err
	}
	if err := sink.failure(); err != nil {
		return err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 || fields[0] != "ffprobe" || fields[1] != "version" || fields[2] != "9.0.1" && !strings.HasPrefix(fields[2], "9.0.1-") {
		return fmt.Errorf("%w: FFprobe 9.0.1 is required by the geometry evidence parser", ErrAnalysisUnavailable)
	}
	return tool.check()
}
