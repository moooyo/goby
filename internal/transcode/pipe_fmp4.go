package transcode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/fmp4"
)

const (
	defaultPipeFMP4SegmentSeconds = 2
	defaultPipeFMP4Threads        = 2
	maxPipeFMP4SegmentSeconds     = 10
	maxPipeFMP4FragDurationMicros = 30_000_000
	maxPipeFMP4DurationSeconds    = 30 * 24 * 60 * 60
	maxPipeFMP4Inputs             = 4
	maxPipeStderrTailBytes        = 64 * 1024
	pipeFMP4WaitDelay             = 2 * time.Second
)

// PipeFMP4Sink receives initialization bytes, media fragments, and terminal
// stream status from a PipeFMP4Session. *hlsruntime.LiveSegmentRing implements
// this interface directly so callers can pass a LiveSegmentRing straight to
// StartPipeFMP4 without introducing a package import cycle.
type PipeFMP4Sink interface {
	PublishInit(data []byte) error
	PublishFragment(frag fmp4.StreamFragment) error
	Finish(err error)
}

// PipeFMP4Input describes one FFmpeg input source for PipeFMP4Spec.
// Format is optional and, when set, must belong to a strict demuxer allowlist.
type PipeFMP4Input struct {
	Format string
	Source string
}

// PipeFMP4Spec configures zero-disk fragmented MP4 transcoding streamed directly
// from FFmpeg stdout (pipe:1) into an in-memory CMAF segment sink.
type PipeFMP4Spec struct {
	// InputPath specifies a single media source path (or pipe:0). Mutually exclusive with Inputs.
	InputPath string
	// Inputs specifies one or more explicit FFmpeg inputs (for example lavfi video+audio sources).
	// Mutually exclusive with InputPath.
	Inputs []PipeFMP4Input

	// StartSeconds applies a fast pre-input seek (-ss) when > 0.
	StartSeconds float64
	// DurationSeconds limits output duration (-t) when > 0.
	DurationSeconds float64

	// VideoInputIndex selects which input supplies the video stream (0-based).
	VideoInputIndex int
	// VideoStreamIndex selects the video stream index within VideoInputIndex, or -1 to disable video.
	VideoStreamIndex int

	// AudioInputIndex selects which input supplies the audio stream (0-based).
	AudioInputIndex int
	// AudioStreamIndex selects the audio stream index within AudioInputIndex, or -1 to disable audio.
	AudioStreamIndex int

	// VideoCodec: "", "copy", "h264", "hevc", or "av1".
	VideoCodec string
	// VideoPreset: optional software encoder preset (defaults to "veryfast").
	VideoPreset string
	// VideoBitrate: target/max video bitrate in bps (defaults to 4_000_000 when encoding).
	VideoBitrate int64
	// Width and Height optionally scale encoded video to exact even dimensions.
	Width  int
	Height int
	// FrameRate optionally pins encoded video frame rate (1..240 fps).
	FrameRate float64

	// AudioCodec: "", "copy", or "aac".
	AudioCodec string
	// AudioBitrate: target audio bitrate in bps (defaults to 128_000 when encoding).
	AudioBitrate int64
	// AudioChannels: output channel count (defaults to 2 when encoding, 1..8).
	AudioChannels int
	// AudioSampleRate: output sample rate in Hz (defaults to 48000 when encoding).
	AudioSampleRate int

	// SegmentSeconds controls keyframe / fragment cadence (1..10, defaults to 2).
	SegmentSeconds int
	// FragDurationMicros optionally passes -frag_duration (microseconds) to FFmpeg.
	// For audio-only streams where FragDurationMicros is 0, SegmentSeconds*1e6 is used.
	FragDurationMicros int64
	// Threads bounds FFmpeg worker threads (1..64, defaults to 2).
	Threads int

	// StreamSplit configures optional init/fragment size caps for fmp4.StreamSplitter.
	StreamSplit fmp4.StreamSplitOptions
}

// ValidatePipeFMP4Spec strictly validates all fields of spec before constructing
// FFmpeg argv.
func ValidatePipeFMP4Spec(spec PipeFMP4Spec) error {
	invalid := func(field string) error { return fmt.Errorf("%w: pipe fmp4 %s", ErrInvalidPlan, field) }

	hasInputPath := spec.InputPath != ""
	hasInputs := len(spec.Inputs) > 0
	if hasInputPath == hasInputs {
		return invalid("input source")
	}

	numInputs := 1
	if hasInputPath {
		if !validPipeSourceString(spec.InputPath) {
			return invalid("input path")
		}
	} else {
		if len(spec.Inputs) > maxPipeFMP4Inputs {
			return invalid("input count")
		}
		numInputs = len(spec.Inputs)
		for _, in := range spec.Inputs {
			if !validPipeSourceString(in.Source) {
				return invalid("input source")
			}
			if !validPipeInputFormat(in.Format) {
				return invalid("input format")
			}
		}
	}

	if math.IsNaN(spec.StartSeconds) || math.IsInf(spec.StartSeconds, 0) || spec.StartSeconds < 0 || spec.StartSeconds > maxPipeFMP4DurationSeconds {
		return invalid("start seconds")
	}
	if math.IsNaN(spec.DurationSeconds) || math.IsInf(spec.DurationSeconds, 0) || spec.DurationSeconds < 0 || spec.DurationSeconds > maxPipeFMP4DurationSeconds {
		return invalid("duration seconds")
	}

	if spec.VideoStreamIndex < -1 || spec.VideoStreamIndex > maxStreamIndex ||
		spec.AudioStreamIndex < -1 || spec.AudioStreamIndex > maxStreamIndex ||
		(spec.VideoStreamIndex < 0 && spec.AudioStreamIndex < 0) {
		return invalid("stream indexes")
	}

	if spec.VideoStreamIndex < 0 {
		if spec.VideoInputIndex != 0 || spec.VideoCodec != "" {
			return invalid("disabled video options")
		}
	} else {
		if spec.VideoInputIndex < 0 || spec.VideoInputIndex >= numInputs {
			return invalid("video input index")
		}
		if spec.VideoCodec != "copy" && !VideoEncodingSupported(spec.VideoCodec) {
			return invalid("video codec")
		}
	}

	if spec.AudioStreamIndex < 0 {
		if spec.AudioInputIndex != 0 || spec.AudioCodec != "" {
			return invalid("disabled audio options")
		}
	} else {
		if spec.AudioInputIndex < 0 || spec.AudioInputIndex >= numInputs {
			return invalid("audio input index")
		}
		if spec.AudioCodec != "copy" && spec.AudioCodec != "aac" {
			return invalid("audio codec")
		}
	}

	if spec.VideoStreamIndex >= 0 && spec.AudioStreamIndex >= 0 &&
		spec.VideoInputIndex == spec.AudioInputIndex &&
		spec.VideoStreamIndex == spec.AudioStreamIndex {
		return invalid("duplicate stream mapping")
	}

	if spec.Width < 0 || spec.Width > 8192 || spec.Width%2 != 0 ||
		spec.Height < 0 || spec.Height > 8192 || spec.Height%2 != 0 ||
		(spec.Width == 0) != (spec.Height == 0) {
		return invalid("dimensions")
	}
	if math.IsNaN(spec.FrameRate) || math.IsInf(spec.FrameRate, 0) || spec.FrameRate < 0 || spec.FrameRate > 240 || (spec.FrameRate > 0 && spec.FrameRate < 1) {
		return invalid("frame rate")
	}
	if spec.VideoBitrate < 0 || spec.VideoBitrate > 200_000_000 || (spec.VideoBitrate > 0 && spec.VideoBitrate < 64_000) {
		return invalid("video bitrate")
	}
	if !validPipeVideoPreset(spec.VideoPreset) {
		return invalid("video preset")
	}
	if !VideoEncodingSupported(spec.VideoCodec) &&
		(spec.Width != 0 || spec.Height != 0 || spec.FrameRate != 0 || spec.VideoBitrate != 0 || spec.VideoPreset != "") {
		return invalid("video options require encoding")
	}

	if spec.AudioBitrate < 0 || spec.AudioBitrate > 768_000 || (spec.AudioBitrate > 0 && spec.AudioBitrate < 8_000) {
		return invalid("audio bitrate")
	}
	if spec.AudioChannels < 0 || spec.AudioChannels > 8 {
		return invalid("audio channels")
	}
	if spec.AudioSampleRate != 0 {
		switch spec.AudioSampleRate {
		case 8000, 11025, 12000, 16000, 22050, 24000, 32000, 44100, 48000, 64000, 88200, 96000:
		default:
			return invalid("audio sample rate")
		}
	}
	if spec.AudioCodec != "aac" && (spec.AudioBitrate != 0 || spec.AudioChannels != 0 || spec.AudioSampleRate != 0) {
		return invalid("audio options require encoding")
	}

	if spec.SegmentSeconds < 0 || spec.SegmentSeconds > maxPipeFMP4SegmentSeconds {
		return invalid("segment seconds")
	}
	if spec.FragDurationMicros < 0 || spec.FragDurationMicros > maxPipeFMP4FragDurationMicros {
		return invalid("fragment duration")
	}
	if spec.Threads < 0 || spec.Threads > maxThreads {
		return invalid("threads")
	}
	if spec.StreamSplit.MaxInitBytes < 0 || spec.StreamSplit.MaxFragmentBytes < 0 {
		return invalid("stream split caps")
	}

	return nil
}

func validPipeSourceString(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, "\x00\r\n")
}

func validPipeInputFormat(format string) bool {
	switch format {
	case "", "lavfi", "mp4", "mov", "matroska", "webm", "mpegts", "flv", "ogg", "mp3", "aac", "flac", "wav":
		return true
	default:
		return false
	}
}

func validPipeVideoPreset(preset string) bool {
	switch preset {
	case "", "ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow":
		return true
	default:
		return false
	}
}

// BuildPipeFMP4Args validates spec and constructs direct FFmpeg argv (never a
// shell command) to stream fragmented MP4 directly to pipe:1 with zero disk I/O.
func BuildPipeFMP4Args(spec PipeFMP4Spec) ([]string, error) {
	if err := ValidatePipeFMP4Spec(spec); err != nil {
		return nil, err
	}

	threads := spec.Threads
	if threads == 0 {
		threads = defaultPipeFMP4Threads
	}
	threadCount := strconv.Itoa(threads)

	segSec := spec.SegmentSeconds
	if segSec == 0 {
		segSec = defaultPipeFMP4SegmentSeconds
	}

	formatWhitelist := inputFormats
	for _, in := range spec.Inputs {
		if in.Format == "lavfi" {
			formatWhitelist = inputFormats + ",lavfi"
			break
		}
	}

	args := []string{
		"-hide_banner", "-nostdin", "-nostats", "-loglevel", "level+warning",
		"-filter_threads", threadCount, "-filter_complex_threads", threadCount,
		"-threads", threadCount,
		"-protocol_whitelist", "file,pipe",
		"-format_whitelist", formatWhitelist,
	}

	if spec.StartSeconds > 0 {
		args = append(args, "-ss", strconv.FormatFloat(spec.StartSeconds, 'f', 3, 64))
	}

	if spec.InputPath != "" {
		args = append(args, "-i", spec.InputPath)
	} else {
		for _, in := range spec.Inputs {
			if in.Format != "" {
				args = append(args, "-f", in.Format)
			}
			args = append(args, "-i", in.Source)
		}
	}

	if spec.DurationSeconds > 0 {
		args = append(args, "-t", strconv.FormatFloat(spec.DurationSeconds, 'f', 3, 64))
	}

	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn")

	if spec.VideoStreamIndex >= 0 {
		args = append(args, "-map", strconv.Itoa(spec.VideoInputIndex)+":"+strconv.Itoa(spec.VideoStreamIndex))
	} else {
		args = append(args, "-vn")
	}

	if spec.AudioStreamIndex >= 0 {
		args = append(args, "-map", strconv.Itoa(spec.AudioInputIndex)+":"+strconv.Itoa(spec.AudioStreamIndex))
	} else {
		args = append(args, "-an")
	}

	if spec.VideoCodec == "copy" {
		args = append(args, "-c:v", "copy")
	} else if VideoEncodingSupported(spec.VideoCodec) {
		encoder := VideoEncoder(spec.VideoCodec, "software")
		preset := spec.VideoPreset
		if preset == "" {
			preset = "veryfast"
		}
		keyframes := "expr:gte(t,n_forced*" + strconv.Itoa(segSec) + ")"
		args = append(args,
			"-c:v", encoder,
			"-threads:v", threadCount,
			"-bf", "0",
			"-force_key_frames", keyframes,
			"-pix_fmt", "yuv420p",
		)
		if spec.Width > 0 {
			args = append(args, "-vf", fmt.Sprintf("scale=w=%d:h=%d,format=yuv420p", spec.Width, spec.Height))
		}
		if spec.FrameRate > 0 {
			gop := int(math.Ceil(spec.FrameRate * float64(segSec)))
			if gop < 1 {
				gop = 1
			}
			args = append(args, "-r", strconv.FormatFloat(spec.FrameRate, 'f', -1, 64), "-g", strconv.Itoa(gop))
		}

		switch spec.VideoCodec {
		case "h264":
			args = append(args, "-preset", preset, "-profile:v", "high", "-sc_threshold", "0", "-flags", "+cgop", "-tag:v", "avc1")
		case "hevc":
			x265Params := fmt.Sprintf("pools=none:frame-threads=%d:wpp=0:open-gop=0:scenecut=0:repeat-headers=0", min(threads, 16))
			args = append(args, "-preset", preset, "-profile:v", "main", "-forced-idr", "1", "-flags", "+cgop", "-x265-params", x265Params, "-tag:v", "hvc1")
		case "av1":
			args = append(args, "-usage", "realtime", "-cpu-used", "8", "-row-mt", "1", "-lag-in-frames", "0", "-tag:v", "av01")
		}

		bitrate := spec.VideoBitrate
		if bitrate == 0 {
			bitrate = 4_000_000
		}
		args = append(args,
			"-b:v", strconv.FormatInt(bitrate, 10),
			"-maxrate", strconv.FormatInt(bitrate, 10),
			"-bufsize", strconv.FormatInt(bitrate*2, 10),
		)
	}

	if spec.AudioCodec == "copy" {
		args = append(args, "-c:a", "copy")
	} else if spec.AudioCodec == "aac" {
		bitrate := spec.AudioBitrate
		if bitrate == 0 {
			bitrate = 128_000
		}
		channels := spec.AudioChannels
		if channels == 0 {
			channels = 2
		}
		sampleRate := spec.AudioSampleRate
		if sampleRate == 0 {
			sampleRate = 48000
		}
		args = append(args,
			"-c:a", "aac",
			"-threads:a", threadCount,
			"-b:a", strconv.FormatInt(bitrate, 10),
			"-ac", strconv.Itoa(channels),
			"-ar", strconv.Itoa(sampleRate),
			"-profile:a", "aac_low",
		)
	}

	args = append(args,
		"-avoid_negative_ts", "make_zero",
		"-max_muxing_queue_size", "1024",
		"-use_editlist", "0",
		"-movflags", "frag_keyframe+empty_moov+default_base_moof+omit_tfhd_offset",
	)
	if spec.FragDurationMicros > 0 {
		args = append(args, "-frag_duration", strconv.FormatInt(spec.FragDurationMicros, 10))
	} else if spec.VideoStreamIndex < 0 {
		args = append(args, "-frag_duration", strconv.FormatInt(int64(segSec)*1_000_000, 10))
	}
	args = append(args, "-flush_packets", "1", "-f", "mp4", "pipe:1")

	return args, nil
}

// PipeFMP4Session manages a running FFmpeg process streaming fragmented MP4
// directly from stdout into a PipeFMP4Sink (such as *hlsruntime.LiveSegmentRing).
type PipeFMP4Session struct {
	cancel context.CancelFunc
	closed atomic.Bool
	done   chan struct{}
	stderr *pipeStderrTail

	mu  sync.Mutex
	err error
}

// StartPipeFMP4 validates spec, spawns FFmpeg via exec.CommandContext, and
// streams fragmented MP4 boxes from stdout through fmp4.StreamSplitter into sink.
// Pass a *hlsruntime.LiveSegmentRing directly as sink. Call Close or cancel ctx
// to terminate and reap the subprocess cleanly.
func StartPipeFMP4(ctx context.Context, ffmpegPath string, spec PipeFMP4Spec, sink PipeFMP4Sink) (*PipeFMP4Session, error) {
	if ffmpegPath == "" || strings.ContainsAny(ffmpegPath, "\x00\r\n") {
		return nil, fmt.Errorf("%w: invalid executable path", ErrStart)
	}
	if sink == nil {
		return nil, fmt.Errorf("%w: nil pipe fmp4 sink", ErrInvalidPlan)
	}
	args, err := BuildPipeFMP4Args(spec)
	if err != nil {
		return nil, err
	}
	return startPipeFMP4Process(ctx, ffmpegPath, args, spec.StreamSplit, sink)
}

func startPipeFMP4Process(
	ctx context.Context,
	executable string,
	args []string,
	splitOpts fmp4.StreamSplitOptions,
	sink PipeFMP4Sink,
) (*PipeFMP4Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if executable == "" || strings.ContainsAny(executable, "\x00\r\n") {
		return nil, fmt.Errorf("%w: invalid executable path", ErrStart)
	}
	if sink == nil {
		return nil, fmt.Errorf("%w: nil pipe fmp4 sink", ErrInvalidPlan)
	}

	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, executable, args...)
	cmd.WaitDelay = pipeFMP4WaitDelay

	stderr := newPipeStderrTail(maxPipeStderrTailBytes)
	cmd.Stderr = stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("%w: stdout pipe: %v", ErrStart, err)
	}

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("%w: %v", ErrStart, err)
	}

	sess := &PipeFMP4Session{
		cancel: cancel,
		done:   make(chan struct{}),
		stderr: stderr,
	}

	go func() {
		defer close(sess.done)
		defer cancel()

		streamErr := pumpPipeFMP4Stream(stdout, splitOpts, sink)
		if streamErr != nil {
			cancel()
			_ = stdout.Close()
		}

		// cmd.Wait is invoked strictly after all reads on stdout have completed.
		waitErr := cmd.Wait()
		finalErr := resolvePipeFMP4Error(ctx, sess.closed.Load(), streamErr, waitErr, stderr.String())

		sess.mu.Lock()
		sess.err = finalErr
		sess.mu.Unlock()

		sink.Finish(finalErr)
	}()

	return sess, nil
}

// Close terminates the subprocess (if still running), waits until stdout pumping,
// process reaping, and sink.Finish have completed, and returns nil.
// It is safe to call Close multiple times concurrently.
func (s *PipeFMP4Session) Close() error {
	if s == nil {
		return nil
	}
	s.closed.Store(true)
	s.cancel()
	<-s.done
	return nil
}

// Wait blocks until the subprocess exits, is reaped, and sink.Finish has been called,
// returning the terminal error (nil on clean EOF + exit status 0).
func (s *PipeFMP4Session) Wait() error {
	if s == nil {
		return nil
	}
	<-s.done
	return s.Err()
}

// Done returns a channel that closes once the subprocess has been reaped and
// sink.Finish has completed.
func (s *PipeFMP4Session) Done() <-chan struct{} {
	if s == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.done
}

// Err returns the terminal error after Done closes, or nil while running or on clean exit.
func (s *PipeFMP4Session) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Stderr returns the bounded diagnostic stderr tail captured from the subprocess.
func (s *PipeFMP4Session) Stderr() string {
	if s == nil || s.stderr == nil {
		return ""
	}
	return s.stderr.String()
}

func pumpPipeFMP4Stream(r io.Reader, opts fmp4.StreamSplitOptions, sink PipeFMP4Sink) error {
	splitter := fmp4.NewStreamSplitter(r, opts)
	initBytes, err := splitter.ReadInit()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: empty stream before init segment", fmp4.ErrStreamMalformed)
		}
		return err
	}
	if err := sink.PublishInit(initBytes); err != nil {
		return err
	}
	for {
		frag, err := splitter.NextFragment()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if err := sink.PublishFragment(frag); err != nil {
			return err
		}
	}
}

func resolvePipeFMP4Error(parentCtx context.Context, closedByCaller bool, streamErr, waitErr error, stderrTail string) error {
	if err := parentCtx.Err(); err != nil {
		return err
	}
	if closedByCaller {
		return context.Canceled
	}
	if streamErr != nil {
		if errors.Is(streamErr, fmp4.ErrStreamInitTooLarge) || errors.Is(streamErr, fmp4.ErrStreamFragmentTooLarge) {
			return streamErr
		}
		var exitErr *exec.ExitError
		if waitErr != nil && errors.As(waitErr, &exitErr) && exitErr.ExitCode() > 0 {
			return formatPipeProcessError(waitErr, stderrTail)
		}
		return streamErr
	}
	if waitErr != nil {
		return formatPipeProcessError(waitErr, stderrTail)
	}
	return nil
}

func formatPipeProcessError(waitErr error, stderrTail string) error {
	tail := strings.TrimSpace(stderrTail)
	if len(tail) > 512 {
		tail = tail[len(tail)-512:]
	}
	if tail == "" {
		return fmt.Errorf("%w: %v", ErrProcess, waitErr)
	}
	return fmt.Errorf("%w: %v: %s", ErrProcess, waitErr, tail)
}

type pipeStderrTail struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func newPipeStderrTail(maxBytes int) *pipeStderrTail {
	if maxBytes <= 0 {
		maxBytes = maxPipeStderrTailBytes
	}
	return &pipeStderrTail{max: maxBytes}
}

func (w *pipeStderrTail) Write(p []byte) (int, error) {
	n := len(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	if n >= w.max {
		w.buf = append(w.buf[:0], p[n-w.max:]...)
		return n, nil
	}
	if len(w.buf)+n > w.max {
		keep := w.max - n
		copy(w.buf, w.buf[len(w.buf)-keep:])
		w.buf = w.buf[:keep]
	}
	w.buf = append(w.buf, p...)
	return n, nil
}

func (w *pipeStderrTail) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}
