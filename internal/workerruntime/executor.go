package workerruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/workerproto"
)

const (
	// DefaultMaxSourceBytes caps downloaded source media size (8 GiB).
	DefaultMaxSourceBytes int64 = 8 << 30
	// DefaultMaxArtifactBytes caps generated artifact size per job (4 GiB).
	DefaultMaxArtifactBytes int64 = 4 << 30
	// MediaTicketQueryParam is the query parameter carrying signed Goby media tickets.
	MediaTicketQueryParam = "goby_ticket"

	// TranscodeOutputModeSingle writes a single container artifact (default).
	TranscodeOutputModeSingle = ""
	// TranscodeOutputModeHLSFMP4 writes an HLS v7 fragmented MP4 playlist
	// (main.m3u8), initialization segment (init.mp4), and media segments
	// (seg%05d.m4s) inside the lease artifact directory.
	TranscodeOutputModeHLSFMP4 = "hls_fmp4"

	defaultHLSSegmentSeconds = 3
	minHLSSegmentSeconds     = 1
	maxHLSSegmentSeconds     = 10

	maxArtifactNameLength  = 128
	maxStderrCaptureBytes  = 32 << 10
	maxAnalysisOutputBytes = 16 << 20
	maxPlanDurationSeconds = 7 * 24 * 3600 // 7 days
)

var (
	// ErrInvalidPlan is returned when a job's PlanJSON fails schema or allowlist validation.
	ErrInvalidPlan = errors.New("workerruntime: invalid execution plan")
	// ErrInvalidSourceURL is returned when a source URL fails scheme or SSRF checks.
	ErrInvalidSourceURL = errors.New("workerruntime: invalid source URL")
	// ErrSourceFetchFailed is returned when fetching source media over HTTP fails.
	ErrSourceFetchFailed = errors.New("workerruntime: failed to fetch source media")
	// ErrSourceTooLarge is returned when downloaded source media exceeds MaxSourceBytes.
	ErrSourceTooLarge = errors.New("workerruntime: source media exceeds size cap")
	// ErrInvalidArtifactName is returned when an artifact filename is unsafe or attempts traversal.
	ErrInvalidArtifactName = errors.New("workerruntime: invalid artifact filename")
	// ErrArtifactTooLarge is returned when a generated artifact exceeds MaxArtifactBytes.
	ErrArtifactTooLarge = errors.New("workerruntime: output artifact exceeds size cap")
	// ErrExecutionFailed is returned when the underlying media subprocess exits with an error.
	ErrExecutionFailed = errors.New("workerruntime: media subprocess failed")
)

// JobExecutor executes a single bounded transcode or media-analysis job and
// writes output artifacts strictly inside artifactDir.
type JobExecutor interface {
	Execute(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error
}

// TranscodePlan defines the strictly allowlisted JSON execution plan for
// JobKindTranscode leases. Arbitrary FFmpeg arguments are intentionally never
// accepted on the wire.
type TranscodePlan struct {
	Container       string  `json:"container,omitempty"`
	OutputMode      string  `json:"output_mode,omitempty"`
	SegmentSeconds  int     `json:"segment_seconds,omitempty"`
	VideoCodec      string  `json:"video_codec,omitempty"`
	VideoCodecAlt   string  `json:"VideoCodec,omitempty"`
	AudioCodec      string  `json:"audio_codec,omitempty"`
	AudioCodecAlt   string  `json:"AudioCodec,omitempty"`
	VideoBitrateK   int     `json:"video_bitrate_kbps,omitempty"`
	AudioBitrateK   int     `json:"audio_bitrate_kbps,omitempty"`
	Width           int     `json:"width,omitempty"`
	Height          int     `json:"height,omitempty"`
	StartSeconds    float64 `json:"start_seconds,omitempty"`
	DurationSeconds float64 `json:"duration_seconds,omitempty"`
	TotalDurationS  float64 `json:"total_duration_seconds,omitempty"`
	Preset          string  `json:"preset,omitempty"`
	CRF             int     `json:"crf,omitempty"`
	Backend         string  `json:"backend,omitempty"`
	Encoder         string  `json:"encoder,omitempty"`
	OutputFilename  string  `json:"output_filename,omitempty"`
	DirectHTTPInput bool    `json:"direct_http_input,omitempty"`
}

// AnalysisPlan defines the strictly allowlisted JSON execution plan for
// JobKindAnalysis leases.
type AnalysisPlan struct {
	Mode            string  `json:"mode,omitempty"`
	OutputFilename  string  `json:"output_filename,omitempty"`
	TimestampSec    float64 `json:"timestamp_seconds,omitempty"`
	Width           int     `json:"width,omitempty"`
	DirectHTTPInput bool    `json:"direct_http_input,omitempty"`
}

// FFmpegExecutorConfig configures an FFmpegExecutor.
type FFmpegExecutorConfig struct {
	FFmpegPath         string
	FFprobePath        string
	HTTPClient         *http.Client
	MaxSourceBytes     int64
	MaxArtifactBytes   int64
	AllowedSourceHosts []string
	VAAPIDevice        string
}

// FFmpegExecutor fetches authenticated source media over HTTP (or uses bounded
// direct HTTP input when requested), invokes FFmpeg/FFprobe via
// exec.CommandContext with allowlisted arguments, and writes verified output
// artifacts inside artifactDir.
type FFmpegExecutor struct {
	ffmpegPath         string
	ffprobePath        string
	httpClient         *http.Client
	maxSourceBytes     int64
	maxArtifactBytes   int64
	allowedSourceHosts []string
	vaapiDevice        string
}

// NewFFmpegExecutor creates a hardened FFmpegExecutor with safe defaults.
func NewFFmpegExecutor(cfg FFmpegExecutorConfig) *FFmpegExecutor {
	ffmpegPath := strings.TrimSpace(cfg.FFmpegPath)
	if ffmpegPath == "" {
		ffmpegPath = "ffmpeg"
	}
	ffprobePath := strings.TrimSpace(cfg.FFprobePath)
	if ffprobePath == "" {
		ffprobePath = "ffprobe"
	}
	maxSource := cfg.MaxSourceBytes
	if maxSource <= 0 {
		maxSource = DefaultMaxSourceBytes
	}
	maxArtifact := cfg.MaxArtifactBytes
	if maxArtifact <= 0 {
		maxArtifact = DefaultMaxArtifactBytes
	}
	vaapiDev := strings.TrimSpace(cfg.VAAPIDevice)
	if vaapiDev == "" {
		vaapiDev = "/dev/dri/renderD128"
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = newHardenedTransferHTTPClient()
	} else if httpClient.CheckRedirect == nil {
		copied := *httpClient
		copied.CheckRedirect = func(*http.Request, []*http.Request) error {
			return workerproto.ErrRedirectDisallowed
		}
		httpClient = &copied
	}

	var allowed []string
	for _, h := range cfg.AllowedSourceHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			allowed = append(allowed, h)
		}
	}

	return &FFmpegExecutor{
		ffmpegPath:         ffmpegPath,
		ffprobePath:        ffprobePath,
		httpClient:         httpClient,
		maxSourceBytes:     maxSource,
		maxArtifactBytes:   maxArtifact,
		allowedSourceHosts: allowed,
		vaapiDevice:        vaapiDev,
	}
}

func newHardenedTransferHTTPClient() *http.Client {
	baseDialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("%w: invalid dial address", ErrInvalidSourceURL)
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if isBlockedSSRFIP(ip) {
					return nil, fmt.Errorf("%w: blocked destination IP", ErrInvalidSourceURL)
				}
			}
			for _, ip := range ips {
				conn, dialErr := baseDialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				err = dialErr
			}
			if err == nil {
				err = fmt.Errorf("%w: no routable address", ErrInvalidSourceURL)
			}
			return nil, err
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return workerproto.ErrRedirectDisallowed
		},
	}
}

// Execute runs the dispatched transcode or analysis job inside artifactDir.
func (e *FFmpegExecutor) Execute(ctx context.Context, req workerproto.JobDispatchRequest, artifactDir string, progress func(pct float64)) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := req.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidPlan, err)
	}
	if artifactDir == "" {
		return fmt.Errorf("%w: artifact directory is required", ErrInvalidArtifactName)
	}
	if progress == nil {
		progress = func(float64) {}
	}

	sourceURL, err := buildAuthenticatedSourceURL(req.SourceURL, req.SourceTicket, e.allowedSourceHosts)
	if err != nil {
		return err
	}

	switch req.Kind {
	case workerproto.JobKindTranscode:
		return e.executeTranscode(ctx, req, sourceURL, artifactDir, progress)
	case workerproto.JobKindAnalysis:
		return e.executeAnalysis(ctx, req, sourceURL, artifactDir, progress)
	default:
		return fmt.Errorf("%w: unsupported job kind %q", ErrInvalidPlan, req.Kind)
	}
}

func (e *FFmpegExecutor) executeTranscode(ctx context.Context, req workerproto.JobDispatchRequest, sourceURL, artifactDir string, progress func(pct float64)) error {
	plan, err := parseTranscodePlan(req.PlanJSON, req.RequiredBackend, req.RequiredEncoder)
	if err != nil {
		return err
	}

	outputPath, err := safeArtifactPath(artifactDir, plan.OutputFilename)
	if err != nil {
		return err
	}

	inputTarget := sourceURL
	protocolWhitelist := "http,https,tcp,tls,file"
	if !plan.DirectHTTPInput {
		stageDir, err := os.MkdirTemp("", "goby-worker-src-*")
		if err != nil {
			return fmt.Errorf("%w: create staging dir: %v", ErrSourceFetchFailed, err)
		}
		defer os.RemoveAll(stageDir)

		localSource := filepath.Join(stageDir, "source.media")
		if err := e.downloadSource(ctx, sourceURL, localSource); err != nil {
			return err
		}
		inputTarget = localSource
		protocolWhitelist = "file"
	}

	args, err := e.buildTranscodeArgs(plan, inputTarget, protocolWhitelist, outputPath)
	if err != nil {
		return err
	}

	totalDuration := plan.TotalDurationS
	if totalDuration <= 0 && plan.DurationSeconds > 0 {
		totalDuration = plan.DurationSeconds
	}

	if err := runFFmpegWithProgress(ctx, e.ffmpegPath, args, totalDuration, progress); err != nil {
		if plan.OutputMode == TranscodeOutputModeHLSFMP4 {
			removeHLSArtifacts(artifactDir)
		} else {
			_ = os.Remove(outputPath)
		}
		return err
	}

	if plan.OutputMode == TranscodeOutputModeHLSFMP4 {
		if err := verifyHLSArtifactBounds(artifactDir, e.maxArtifactBytes); err != nil {
			removeHLSArtifacts(artifactDir)
			return err
		}
	} else if err := verifyArtifactBounds(artifactDir, plan.OutputFilename, e.maxArtifactBytes); err != nil {
		_ = os.Remove(outputPath)
		return err
	}

	progress(100)
	return nil
}

func (e *FFmpegExecutor) executeAnalysis(ctx context.Context, req workerproto.JobDispatchRequest, sourceURL, artifactDir string, progress func(pct float64)) error {
	plan, err := parseAnalysisPlan(req.PlanJSON)
	if err != nil {
		return err
	}

	inputTarget := sourceURL
	protocolWhitelist := "http,https,tcp,tls,file"
	if !plan.DirectHTTPInput {
		stageDir, err := os.MkdirTemp("", "goby-worker-src-*")
		if err != nil {
			return fmt.Errorf("%w: create staging dir: %v", ErrSourceFetchFailed, err)
		}
		defer os.RemoveAll(stageDir)

		localSource := filepath.Join(stageDir, "source.media")
		if err := e.downloadSource(ctx, sourceURL, localSource); err != nil {
			return err
		}
		inputTarget = localSource
		protocolWhitelist = "file"
	}

	switch plan.Mode {
	case "probe":
		if err := e.runProbeAnalysis(ctx, inputTarget, artifactDir, plan.OutputFilename); err != nil {
			return err
		}
	case "loudness":
		if err := e.runLoudnessAnalysis(ctx, inputTarget, protocolWhitelist, artifactDir, plan.OutputFilename); err != nil {
			return err
		}
	case "thumbnail":
		if err := e.runThumbnailAnalysis(ctx, inputTarget, protocolWhitelist, artifactDir, plan); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unsupported analysis mode %q", ErrInvalidPlan, plan.Mode)
	}

	progress(100)
	return nil
}

func (e *FFmpegExecutor) runProbeAnalysis(ctx context.Context, inputTarget, artifactDir, outputFilename string) error {
	args := []string{
		"-v", "quiet",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		inputTarget,
	}
	cmd := exec.CommandContext(ctx, e.ffprobePath, args...)
	var stdout, stderr bytes.Buffer
	capBytes := int(min(e.maxArtifactBytes, maxAnalysisOutputBytes))
	cmd.Stdout = &limitedBuffer{buf: &stdout, limit: capBytes + 1}
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: maxStderrCaptureBytes}

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: ffprobe failed", ErrExecutionFailed)
	}
	data := stdout.Bytes()
	if int64(len(data)) > int64(capBytes) || int64(len(data)) > e.maxArtifactBytes {
		return ErrArtifactTooLarge
	}
	if !json.Valid(data) {
		return fmt.Errorf("%w: ffprobe returned invalid JSON", ErrExecutionFailed)
	}
	return writeArtifactFile(artifactDir, outputFilename, data, e.maxArtifactBytes)
}

func (e *FFmpegExecutor) runLoudnessAnalysis(ctx context.Context, inputTarget, protocolWhitelist, artifactDir, outputFilename string) error {
	args := []string{
		"-hide_banner",
		"-nostats",
		"-protocol_whitelist", protocolWhitelist,
		"-i", inputTarget,
		"-vn", "-sn", "-dn",
		"-af", "ebur128=peak=true",
		"-f", "null",
		"-",
	}
	cmd := exec.CommandContext(ctx, e.ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: maxStderrCaptureBytes}
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: ffmpeg loudness analysis failed", ErrExecutionFailed)
	}
	result := parseEBUR128Summary(stderr.Bytes())
	payload, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("%w: marshal loudness result", ErrExecutionFailed)
	}
	return writeArtifactFile(artifactDir, outputFilename, payload, e.maxArtifactBytes)
}

func (e *FFmpegExecutor) runThumbnailAnalysis(ctx context.Context, inputTarget, protocolWhitelist, artifactDir string, plan AnalysisPlan) error {
	outputPath, err := safeArtifactPath(artifactDir, plan.OutputFilename)
	if err != nil {
		return err
	}
	args := []string{
		"-hide_banner",
		"-nostats",
		"-loglevel", "error",
		"-protocol_whitelist", protocolWhitelist,
	}
	if plan.TimestampSec > 0 {
		args = append(args, "-ss", strconv.FormatFloat(plan.TimestampSec, 'f', 3, 64))
	}
	args = append(args, "-i", inputTarget, "-frames:v", "1")
	if plan.Width > 0 {
		args = append(args, "-vf", fmt.Sprintf("scale=%d:-2", plan.Width))
	}
	args = append(args, "-y", outputPath)

	cmd := exec.CommandContext(ctx, e.ffmpegPath, args...)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: maxStderrCaptureBytes}
	if err := cmd.Run(); err != nil {
		_ = os.Remove(outputPath)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: ffmpeg thumbnail failed", ErrExecutionFailed)
	}
	if err := verifyArtifactBounds(artifactDir, plan.OutputFilename, e.maxArtifactBytes); err != nil {
		_ = os.Remove(outputPath)
		return err
	}
	return nil
}

func (e *FFmpegExecutor) downloadSource(ctx context.Context, sourceURL, destPath string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sourceURL, nil)
	if err != nil {
		return fmt.Errorf("%w: build request", ErrSourceFetchFailed)
	}
	req.Header.Set("User-Agent", "goby-worker/1")

	resp, err := e.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: request error", ErrSourceFetchFailed)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: upstream HTTP %d", ErrSourceFetchFailed, resp.StatusCode)
	}
	if resp.ContentLength > e.maxSourceBytes {
		return ErrSourceTooLarge
	}

	f, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return fmt.Errorf("%w: create temp file", ErrSourceFetchFailed)
	}

	written, copyErr := io.Copy(f, io.LimitReader(resp.Body, e.maxSourceBytes+1))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(destPath)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: read stream", ErrSourceFetchFailed)
	}
	if closeErr != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("%w: close temp file", ErrSourceFetchFailed)
	}
	if written > e.maxSourceBytes {
		_ = os.Remove(destPath)
		return ErrSourceTooLarge
	}
	return nil
}

func (e *FFmpegExecutor) buildTranscodeArgs(plan TranscodePlan, inputTarget, protocolWhitelist, outputPath string) ([]string, error) {
	args := []string{
		"-hide_banner",
		"-nostats",
		"-loglevel", "error",
		"-protocol_whitelist", protocolWhitelist,
	}

	if plan.Backend == workerproto.BackendVAAPI {
		args = append(args, "-vaapi_device", e.vaapiDevice)
	}
	if plan.StartSeconds > 0 {
		args = append(args, "-ss", strconv.FormatFloat(plan.StartSeconds, 'f', 3, 64))
	}
	args = append(args, "-i", inputTarget)
	if plan.DurationSeconds > 0 {
		args = append(args, "-t", strconv.FormatFloat(plan.DurationSeconds, 'f', 3, 64))
	}

	videoEncoder := resolveVideoEncoder(plan)
	if videoEncoder == "none" {
		args = append(args, "-vn")
	} else {
		args = append(args, "-c:v", videoEncoder)
		if videoEncoder != "copy" {
			if plan.VideoBitrateK > 0 {
				args = append(args, "-b:v", fmt.Sprintf("%dk", plan.VideoBitrateK))
			}
			if plan.CRF > 0 && isSoftwareEncoder(videoEncoder) {
				args = append(args, "-crf", strconv.Itoa(plan.CRF))
			}
			if plan.Preset != "" {
				args = append(args, "-preset", plan.Preset)
			}
			if vf := buildVideoFilter(plan, videoEncoder); vf != "" {
				args = append(args, "-vf", vf)
			}
		}
	}

	audioEncoder := resolveAudioEncoder(plan.AudioCodec)
	if audioEncoder == "none" {
		args = append(args, "-an")
	} else {
		args = append(args, "-c:a", audioEncoder)
		if audioEncoder != "copy" && plan.AudioBitrateK > 0 {
			args = append(args, "-b:a", fmt.Sprintf("%dk", plan.AudioBitrateK))
		}
	}

	switch plan.OutputMode {
	case TranscodeOutputModeSingle:
		switch plan.Container {
		case "fmp4":
			args = append(args, "-movflags", "frag_keyframe+empty_moov+default_base_moof", "-f", "mp4")
		case "mp4":
			args = append(args, "-movflags", "+faststart", "-f", "mp4")
		case "mkv", "matroska":
			args = append(args, "-f", "matroska")
		case "mpegts", "ts":
			args = append(args, "-f", "mpegts")
		case "webm":
			args = append(args, "-f", "webm")
		default:
			return nil, fmt.Errorf("%w: unsupported container %q", ErrInvalidPlan, plan.Container)
		}
		args = append(args, "-progress", "pipe:1", "-y", outputPath)
	case TranscodeOutputModeHLSFMP4:
		if filepath.Base(outputPath) != "main.m3u8" {
			return nil, fmt.Errorf("%w: hls_fmp4 output path must end with main.m3u8", ErrInvalidPlan)
		}
		segSeconds := clampHLSSegmentSeconds(plan.SegmentSeconds)
		segPattern := filepath.Join(filepath.Dir(outputPath), "seg%05d.m4s")
		args = append(args,
			"-progress", "pipe:1",
			"-y",
			"-f", "hls",
			"-hls_segment_type", "fmp4",
			"-hls_fmp4_init_filename", "init.mp4",
			"-hls_time", strconv.Itoa(segSeconds),
			"-hls_playlist_type", "vod",
			"-hls_segment_filename", segPattern,
			outputPath,
		)
	default:
		return nil, fmt.Errorf("%w: unsupported output_mode %q", ErrInvalidPlan, plan.OutputMode)
	}
	return args, nil
}

func runFFmpegWithProgress(ctx context.Context, ffmpegPath string, args []string, totalDurationSec float64, progress func(pct float64)) error {
	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%w: stdout pipe", ErrExecutionFailed)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedBuffer{buf: &stderr, limit: maxStderrCaptureBytes}

	if err := cmd.Start(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: start ffmpeg", ErrExecutionFailed)
	}

	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if key, val, ok := strings.Cut(line, "="); ok {
			switch key {
			case "out_time_us", "out_time_ms":
				if totalDurationSec > 0 {
					if micros, parseErr := strconv.ParseInt(strings.TrimSpace(val), 10, 64); parseErr == nil && micros >= 0 {
						pct := (float64(micros) / 1e6 / totalDurationSec) * 100.0
						if pct > 99.9 {
							pct = 99.9
						}
						if pct >= 0 {
							progress(pct)
						}
					}
				}
			case "progress":
				if strings.TrimSpace(val) == "end" {
					progress(100)
				}
			}
		}
	}

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: ffmpeg exited with error", ErrExecutionFailed)
	}
	return nil
}

func parseTranscodePlan(raw json.RawMessage, requiredBackend, requiredEncoder string) (TranscodePlan, error) {
	var plan TranscodePlan
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&plan); err != nil {
			return TranscodePlan{}, fmt.Errorf("%w: decode transcode plan", ErrInvalidPlan)
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return TranscodePlan{}, fmt.Errorf("%w: trailing JSON in transcode plan", ErrInvalidPlan)
		}
	}
	if plan.VideoCodec == "" && plan.VideoCodecAlt != "" {
		plan.VideoCodec = plan.VideoCodecAlt
	}
	if plan.AudioCodec == "" && plan.AudioCodecAlt != "" {
		plan.AudioCodec = plan.AudioCodecAlt
	}
	plan.OutputMode = strings.ToLower(strings.TrimSpace(plan.OutputMode))
	switch plan.OutputMode {
	case TranscodeOutputModeSingle, TranscodeOutputModeHLSFMP4:
	default:
		return TranscodePlan{}, fmt.Errorf("%w: unsupported output_mode %q", ErrInvalidPlan, plan.OutputMode)
	}

	if plan.SegmentSeconds < 0 {
		return TranscodePlan{}, fmt.Errorf("%w: segment_seconds out of bounds", ErrInvalidPlan)
	}
	if plan.OutputMode == TranscodeOutputModeHLSFMP4 {
		plan.SegmentSeconds = clampHLSSegmentSeconds(plan.SegmentSeconds)
	} else if plan.SegmentSeconds > maxHLSSegmentSeconds {
		plan.SegmentSeconds = maxHLSSegmentSeconds
	}

	plan.Container = strings.ToLower(strings.TrimSpace(plan.Container))
	if plan.Container == "" {
		if plan.OutputMode == TranscodeOutputModeHLSFMP4 {
			plan.Container = "fmp4"
		} else {
			plan.Container = "mp4"
		}
	}
	switch plan.Container {
	case "mp4", "fmp4", "mkv", "matroska", "mpegts", "ts", "webm":
	default:
		return TranscodePlan{}, fmt.Errorf("%w: unsupported container %q", ErrInvalidPlan, plan.Container)
	}

	plan.Backend = strings.ToLower(strings.TrimSpace(plan.Backend))
	if requiredBackend != "" {
		plan.Backend = requiredBackend
	}
	if plan.Backend != "" && !workerproto.ValidBackend(plan.Backend) {
		return TranscodePlan{}, fmt.Errorf("%w: unsupported backend %q", ErrInvalidPlan, plan.Backend)
	}

	plan.Encoder = strings.TrimSpace(plan.Encoder)
	if requiredEncoder != "" {
		plan.Encoder = requiredEncoder
	}
	if plan.Encoder != "" && !isAllowedVideoEncoder(plan.Encoder) {
		return TranscodePlan{}, fmt.Errorf("%w: disallowed encoder %q", ErrInvalidPlan, plan.Encoder)
	}

	plan.VideoCodec = strings.ToLower(strings.TrimSpace(plan.VideoCodec))
	if plan.VideoCodec != "" && !isAllowedVideoCodecOrEncoder(plan.VideoCodec) {
		return TranscodePlan{}, fmt.Errorf("%w: disallowed video codec %q", ErrInvalidPlan, plan.VideoCodec)
	}

	plan.AudioCodec = strings.ToLower(strings.TrimSpace(plan.AudioCodec))
	if plan.AudioCodec != "" && !isAllowedAudioCodec(plan.AudioCodec) {
		return TranscodePlan{}, fmt.Errorf("%w: disallowed audio codec %q", ErrInvalidPlan, plan.AudioCodec)
	}

	plan.Preset = strings.ToLower(strings.TrimSpace(plan.Preset))
	if plan.Preset != "" && !isAllowedPreset(plan.Preset) {
		return TranscodePlan{}, fmt.Errorf("%w: disallowed preset %q", ErrInvalidPlan, plan.Preset)
	}

	if plan.VideoBitrateK < 0 || plan.VideoBitrateK > 200000 {
		return TranscodePlan{}, fmt.Errorf("%w: video_bitrate_kbps out of bounds", ErrInvalidPlan)
	}
	if plan.AudioBitrateK < 0 || plan.AudioBitrateK > 2048 {
		return TranscodePlan{}, fmt.Errorf("%w: audio_bitrate_kbps out of bounds", ErrInvalidPlan)
	}
	if plan.Width < 0 || plan.Width > 7680 || (plan.Width > 0 && plan.Width < 16) {
		return TranscodePlan{}, fmt.Errorf("%w: width out of bounds", ErrInvalidPlan)
	}
	if plan.Height < 0 || plan.Height > 4320 || (plan.Height > 0 && plan.Height < 16) {
		return TranscodePlan{}, fmt.Errorf("%w: height out of bounds", ErrInvalidPlan)
	}
	if plan.CRF < 0 || plan.CRF > 51 {
		return TranscodePlan{}, fmt.Errorf("%w: crf out of bounds", ErrInvalidPlan)
	}
	for _, d := range []float64{plan.StartSeconds, plan.DurationSeconds, plan.TotalDurationS} {
		if math.IsNaN(d) || math.IsInf(d, 0) || d < 0 || d > maxPlanDurationSeconds {
			return TranscodePlan{}, fmt.Errorf("%w: timing value out of bounds", ErrInvalidPlan)
		}
	}

	if plan.OutputMode == TranscodeOutputModeHLSFMP4 {
		if plan.OutputFilename == "" {
			plan.OutputFilename = "main.m3u8"
		}
		if plan.OutputFilename != "main.m3u8" {
			return TranscodePlan{}, fmt.Errorf("%w: hls_fmp4 output_filename must be main.m3u8", ErrInvalidPlan)
		}
	} else if plan.OutputFilename == "" {
		plan.OutputFilename = defaultOutputFilename(plan.Container)
	}
	if err := ValidateArtifactName(plan.OutputFilename); err != nil {
		return TranscodePlan{}, fmt.Errorf("%w: %v", ErrInvalidPlan, err)
	}
	return plan, nil
}

func parseAnalysisPlan(raw json.RawMessage) (AnalysisPlan, error) {
	var plan AnalysisPlan
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		if err := dec.Decode(&plan); err != nil {
			return AnalysisPlan{}, fmt.Errorf("%w: decode analysis plan", ErrInvalidPlan)
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return AnalysisPlan{}, fmt.Errorf("%w: trailing JSON in analysis plan", ErrInvalidPlan)
		}
	}
	plan.Mode = strings.ToLower(strings.TrimSpace(plan.Mode))
	if plan.Mode == "" {
		plan.Mode = "probe"
	}
	switch plan.Mode {
	case "probe", "loudness", "thumbnail":
	default:
		return AnalysisPlan{}, fmt.Errorf("%w: unsupported analysis mode %q", ErrInvalidPlan, plan.Mode)
	}
	if math.IsNaN(plan.TimestampSec) || math.IsInf(plan.TimestampSec, 0) || plan.TimestampSec < 0 || plan.TimestampSec > maxPlanDurationSeconds {
		return AnalysisPlan{}, fmt.Errorf("%w: timestamp_seconds out of bounds", ErrInvalidPlan)
	}
	if plan.Width < 0 || plan.Width > 3840 || (plan.Width > 0 && plan.Width < 16) {
		return AnalysisPlan{}, fmt.Errorf("%w: width out of bounds", ErrInvalidPlan)
	}
	if plan.OutputFilename == "" {
		if plan.Mode == "thumbnail" {
			plan.OutputFilename = "thumbnail.jpg"
		} else {
			plan.OutputFilename = "analysis.json"
		}
	}
	if err := ValidateArtifactName(plan.OutputFilename); err != nil {
		return AnalysisPlan{}, fmt.Errorf("%w: %v", ErrInvalidPlan, err)
	}
	return plan, nil
}

func defaultOutputFilename(container string) string {
	switch container {
	case "mkv", "matroska":
		return "output.mkv"
	case "mpegts", "ts":
		return "output.ts"
	case "webm":
		return "output.webm"
	default:
		return "output.mp4"
	}
}

func resolveVideoEncoder(plan TranscodePlan) string {
	if plan.Encoder != "" {
		return plan.Encoder
	}
	switch plan.VideoCodec {
	case "none":
		return "none"
	case "copy":
		return "copy"
	case "h264", "":
		switch plan.Backend {
		case workerproto.BackendVAAPI:
			return "h264_vaapi"
		case workerproto.BackendNVENC:
			return "h264_nvenc"
		case workerproto.BackendQSV:
			return "h264_qsv"
		case workerproto.BackendVulkan:
			return "h264_vulkan"
		default:
			return "libx264"
		}
	case "hevc", "h265":
		switch plan.Backend {
		case workerproto.BackendVAAPI:
			return "hevc_vaapi"
		case workerproto.BackendNVENC:
			return "hevc_nvenc"
		case workerproto.BackendQSV:
			return "hevc_qsv"
		case workerproto.BackendVulkan:
			return "hevc_vulkan"
		default:
			return "libx265"
		}
	case "av1":
		switch plan.Backend {
		case workerproto.BackendVAAPI:
			return "av1_vaapi"
		case workerproto.BackendNVENC:
			return "av1_nvenc"
		case workerproto.BackendQSV:
			return "av1_qsv"
		default:
			return "libaom-av1"
		}
	case "vp9":
		switch plan.Backend {
		case workerproto.BackendVAAPI:
			return "vp9_vaapi"
		case workerproto.BackendQSV:
			return "vp9_qsv"
		default:
			return "libvpx-vp9"
		}
	default:
		return plan.VideoCodec
	}
}

func resolveAudioEncoder(codec string) string {
	switch codec {
	case "", "aac":
		return "aac"
	case "opus":
		return "libopus"
	case "mp3":
		return "libmp3lame"
	default:
		return codec
	}
}

func isAllowedVideoEncoder(name string) bool {
	switch name {
	case "libx264", "libx265", "libsvtav1", "libaom-av1", "libvpx-vp9",
		"h264_vaapi", "hevc_vaapi", "av1_vaapi", "vp9_vaapi",
		"h264_nvenc", "hevc_nvenc", "av1_nvenc",
		"h264_qsv", "hevc_qsv", "av1_qsv", "vp9_qsv",
		"h264_vulkan", "hevc_vulkan",
		"copy", "none":
		return true
	default:
		return false
	}
}

func isAllowedVideoCodecOrEncoder(name string) bool {
	switch name {
	case "h264", "hevc", "h265", "av1", "vp9":
		return true
	default:
		return isAllowedVideoEncoder(name)
	}
}

func isAllowedAudioCodec(name string) bool {
	switch name {
	case "aac", "opus", "libopus", "mp3", "libmp3lame", "ac3", "flac", "copy", "none":
		return true
	default:
		return false
	}
}

func isAllowedPreset(name string) bool {
	switch name {
	case "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow",
		"p1", "p2", "p3", "p4", "p5", "p6", "p7":
		return true
	default:
		return false
	}
}

func isSoftwareEncoder(enc string) bool {
	switch enc {
	case "libx264", "libx265", "libsvtav1", "libaom-av1", "libvpx-vp9":
		return true
	default:
		return false
	}
}

func buildVideoFilter(plan TranscodePlan, encoder string) string {
	var parts []string
	if strings.HasSuffix(encoder, "_vaapi") {
		parts = append(parts, "format=nv12", "hwupload")
		if plan.Width > 0 && plan.Height > 0 {
			parts = append(parts, fmt.Sprintf("scale_vaapi=w=%d:h=%d", plan.Width, plan.Height))
		} else if plan.Width > 0 {
			parts = append(parts, fmt.Sprintf("scale_vaapi=w=%d:h=-2", plan.Width))
		} else if plan.Height > 0 {
			parts = append(parts, fmt.Sprintf("scale_vaapi=w=-2:h=%d", plan.Height))
		}
		return strings.Join(parts, ",")
	}
	if plan.Width > 0 && plan.Height > 0 {
		parts = append(parts, fmt.Sprintf("scale=%d:%d", plan.Width, plan.Height))
	} else if plan.Width > 0 {
		parts = append(parts, fmt.Sprintf("scale=%d:-2", plan.Width))
	} else if plan.Height > 0 {
		parts = append(parts, fmt.Sprintf("scale=-2:%d", plan.Height))
	}
	return strings.Join(parts, ",")
}

// ValidateArtifactName enforces a strict single-component relative filename
// inside a lease's artifact directory, rejecting path traversal, separators,
// hidden dotfiles, and control characters.
func ValidateArtifactName(name string) error {
	if name == "" || len(name) > maxArtifactNameLength {
		return ErrInvalidArtifactName
	}
	if name == "." || name == ".." || strings.HasPrefix(name, ".") || strings.Contains(name, "..") {
		return ErrInvalidArtifactName
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.'
		if !ok {
			return ErrInvalidArtifactName
		}
	}
	return nil
}

func safeArtifactPath(artifactDir, name string) (string, error) {
	if err := ValidateArtifactName(name); err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(artifactDir)
	if err != nil {
		return "", fmt.Errorf("%w: resolve artifact dir", ErrInvalidArtifactName)
	}
	joined := filepath.Join(absDir, name)
	rel, err := filepath.Rel(absDir, joined)
	if err != nil || rel != name || strings.Contains(rel, "..") || filepath.IsAbs(rel) {
		return "", ErrInvalidArtifactName
	}
	return joined, nil
}

func verifyArtifactBounds(artifactDir, name string, maxBytes int64) error {
	if err := ValidateArtifactName(name); err != nil {
		return err
	}
	root, err := os.OpenRoot(artifactDir)
	if err != nil {
		return fmt.Errorf("%w: open artifact root", ErrExecutionFailed)
	}
	defer root.Close()

	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("%w: output artifact missing", ErrExecutionFailed)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: output artifact is not a regular file", ErrInvalidArtifactName)
	}
	if info.Size() > maxBytes {
		return ErrArtifactTooLarge
	}
	return nil
}

func clampHLSSegmentSeconds(segSeconds int) int {
	if segSeconds == 0 {
		return defaultHLSSegmentSeconds
	}
	if segSeconds < minHLSSegmentSeconds {
		return minHLSSegmentSeconds
	}
	if segSeconds > maxHLSSegmentSeconds {
		return maxHLSSegmentSeconds
	}
	return segSeconds
}

func verifyHLSArtifactBounds(artifactDir string, maxTotalBytes int64) error {
	root, err := os.OpenRoot(artifactDir)
	if err != nil {
		return fmt.Errorf("%w: open artifact root", ErrExecutionFailed)
	}
	defer root.Close()

	entries, err := os.ReadDir(artifactDir)
	if err != nil {
		return fmt.Errorf("%w: read artifact directory", ErrExecutionFailed)
	}
	var (
		hasPlaylist bool
		totalBytes  int64
	)
	for _, entry := range entries {
		name := entry.Name()
		if err := ValidateArtifactName(name); err != nil {
			return err
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("%w: stat output artifact", ErrExecutionFailed)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: output artifact is not a regular file", ErrInvalidArtifactName)
		}
		totalBytes += info.Size()
		if totalBytes > maxTotalBytes {
			return ErrArtifactTooLarge
		}
		if name == "main.m3u8" {
			hasPlaylist = true
		}
	}
	if !hasPlaylist {
		return fmt.Errorf("%w: main.m3u8 output artifact missing", ErrExecutionFailed)
	}
	return nil
}

func removeHLSArtifacts(artifactDir string) {
	entries, err := os.ReadDir(artifactDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if ValidateArtifactName(name) == nil {
			_ = os.Remove(filepath.Join(artifactDir, name))
		}
	}
}

func writeArtifactFile(artifactDir, name string, data []byte, maxBytes int64) error {
	if err := ValidateArtifactName(name); err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return ErrArtifactTooLarge
	}
	root, err := os.OpenRoot(artifactDir)
	if err != nil {
		return fmt.Errorf("%w: open artifact root", ErrExecutionFailed)
	}
	defer root.Close()

	f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("%w: create artifact", ErrExecutionFailed)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = root.Remove(name)
		return fmt.Errorf("%w: write artifact", ErrExecutionFailed)
	}
	return nil
}

// ValidateSourceURL validates an HTTP/HTTPS source URL and rejects SSRF targets
// such as non-HTTP schemes, embedded credentials, cloud metadata hosts/IPs,
// link-local addresses, and hosts outside allowedHosts (when non-empty).
func ValidateSourceURL(raw string, allowedHosts []string) (*url.URL, error) {
	if raw == "" || len(raw) > workerproto.MaxURLLength {
		return nil, ErrInvalidSourceURL
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return nil, ErrInvalidSourceURL
		}
	}
	if strings.Contains(raw, "#") {
		return nil, ErrInvalidSourceURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, ErrInvalidSourceURL
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, ErrInvalidSourceURL
	}
	if u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawFragment != "" {
		return nil, ErrInvalidSourceURL
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, ErrInvalidSourceURL
	}
	if portStr := u.Port(); portStr != "" {
		port, convErr := strconv.Atoi(portStr)
		if convErr != nil || port < 1 || port > 65535 {
			return nil, ErrInvalidSourceURL
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return nil, ErrInvalidSourceURL
	}

	if host == "metadata.google.internal" || host == "metadata.goog" {
		return nil, ErrInvalidSourceURL
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		if isBlockedSSRFIP(addr) {
			return nil, ErrInvalidSourceURL
		}
	}

	if len(allowedHosts) > 0 {
		matched := false
		for _, allowed := range allowedHosts {
			if host == strings.ToLower(strings.TrimSpace(allowed)) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, ErrInvalidSourceURL
		}
	}
	return u, nil
}

func isBlockedSSRFIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsUnspecified() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() {
		return true
	}
	// Block AWS/GCP/Azure metadata endpoints explicitly.
	if addr == netip.MustParseAddr("169.254.169.254") ||
		addr == netip.MustParseAddr("169.254.170.2") ||
		addr == netip.MustParseAddr("fd00:ec2::254") {
		return true
	}
	return false
}

func buildAuthenticatedSourceURL(sourceURL, sourceTicket string, allowedHosts []string) (string, error) {
	u, err := ValidateSourceURL(sourceURL, allowedHosts)
	if err != nil {
		return "", err
	}
	if sourceTicket != "" {
		if len(sourceTicket) > workerproto.MaxSourceTicketLength {
			return "", ErrInvalidSourceURL
		}
		for i := 0; i < len(sourceTicket); i++ {
			if sourceTicket[i] <= 0x20 || sourceTicket[i] == 0x7f {
				return "", ErrInvalidSourceURL
			}
		}
		q := u.Query()
		if !q.Has(MediaTicketQueryParam) {
			q.Set(MediaTicketQueryParam, sourceTicket)
			u.RawQuery = q.Encode()
		}
	}
	return u.String(), nil
}

type loudnessSummary struct {
	IntegratedLUFS *float64 `json:"integrated_lufs,omitempty"`
	TruePeakDBFS   *float64 `json:"true_peak_dbfs,omitempty"`
}

func parseEBUR128Summary(stderr []byte) loudnessSummary {
	var out loudnessSummary
	scanner := bufio.NewScanner(bytes.NewReader(stderr))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "I:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseFloat(fields[1], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
					val := v
					out.IntegratedLUFS = &val
				}
			}
		} else if strings.HasPrefix(line, "Peak:") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if v, err := strconv.ParseFloat(fields[1], 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
					val := v
					out.TruePeakDBFS = &val
				}
			}
		}
	}
	return out
}
