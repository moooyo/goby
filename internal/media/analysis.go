package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	MaxAnalysisDurationTicks int64 = 12 * 60 * 60 * TicksPerSecond
	maxAnalysisPCMBytes      int64 = 13_230_000
)

var (
	ErrAnalysisUnavailable = errors.New("media analysis dependency is unavailable")
	ErrAnalysisUnproven    = errors.New("media analysis cannot prove its source timeline")
	ErrAnalysisBudget      = errors.New("media analysis exceeded its resource budget")
	analysisSlots          = make(chan struct{}, 1)
)

// AnalysisExtractor consumes only descriptors opened by an authorized caller.
// Its results are unpublished evidence. The caller owns source/authority CAS,
// cache publication, retention and application of any detected boundaries.
type AnalysisExtractor struct {
	FFmpegPath                string
	IntroFFmpegPath           string
	FFprobePath               string
	FingerprintPath           string
	ExpectedFFmpegSHA256      string
	ExpectedIntroFFmpegSHA256 string
	ExpectedFFprobeSHA256     string
	ExpectedFingerprintSHA256 string
	Limits                    AnalysisLimits
	ImageExtractionThreads    ImageExtractionThreads
}

type AnalysisLimits struct {
	Timeout          time.Duration
	MaxPCMBytes      int64
	MaxAudioFrames   int
	MaxVisualSamples int
	MaxPreviewFrames int
	MaxSourceFrames  int
	MaxSourcePixels  int64
	MaxFramePixels   int64
	MaxJPEGBytes     int64
	MaxOutputBytes   int64
	MaxRawBytes      int64
	MaxStderrBytes   int64
}

func DefaultAnalysisLimits() AnalysisLimits {
	return AnalysisLimits{Timeout: 10 * time.Minute, MaxPCMBytes: maxAnalysisPCMBytes, MaxAudioFrames: 65_536,
		MaxVisualSamples: 2400, MaxPreviewFrames: 8192, MaxSourceFrames: 2_000_000, MaxSourcePixels: 16 << 20,
		MaxFramePixels: 1 << 20, MaxJPEGBytes: 2 << 20, MaxOutputBytes: 512 << 20, MaxRawBytes: 4 << 30, MaxStderrBytes: 512 << 20}
}

func (e AnalysisExtractor) analysisLimits() (AnalysisLimits, error) {
	value, defaults := e.Limits, DefaultAnalysisLimits()
	if value.Timeout == 0 {
		value.Timeout = defaults.Timeout
	}
	if value.MaxPCMBytes == 0 {
		value.MaxPCMBytes = defaults.MaxPCMBytes
	}
	if value.MaxAudioFrames == 0 {
		value.MaxAudioFrames = defaults.MaxAudioFrames
	}
	if value.MaxVisualSamples == 0 {
		value.MaxVisualSamples = defaults.MaxVisualSamples
	}
	if value.MaxPreviewFrames == 0 {
		value.MaxPreviewFrames = defaults.MaxPreviewFrames
	}
	if value.MaxSourceFrames == 0 {
		value.MaxSourceFrames = defaults.MaxSourceFrames
	}
	if value.MaxSourcePixels == 0 {
		value.MaxSourcePixels = defaults.MaxSourcePixels
	}
	if value.MaxFramePixels == 0 {
		value.MaxFramePixels = defaults.MaxFramePixels
	}
	if value.MaxJPEGBytes == 0 {
		value.MaxJPEGBytes = defaults.MaxJPEGBytes
	}
	if value.MaxOutputBytes == 0 {
		value.MaxOutputBytes = defaults.MaxOutputBytes
	}
	if value.MaxRawBytes == 0 {
		value.MaxRawBytes = defaults.MaxRawBytes
	}
	if value.MaxStderrBytes == 0 {
		value.MaxStderrBytes = defaults.MaxStderrBytes
	}
	if value.Timeout < time.Second || value.Timeout > 2*time.Hour ||
		value.MaxPCMBytes < 2 || value.MaxPCMBytes > maxAnalysisPCMBytes || value.MaxAudioFrames < 1 || value.MaxAudioFrames > 131_072 ||
		value.MaxVisualSamples < 1 || value.MaxVisualSamples > 10_000 || value.MaxPreviewFrames < 1 || value.MaxPreviewFrames > 8192 ||
		value.MaxSourceFrames < 1 || value.MaxSourceFrames > 4_000_000 || value.MaxSourcePixels < 1 || value.MaxSourcePixels > 32<<20 ||
		value.MaxFramePixels < 1 || value.MaxFramePixels > 4<<20 || value.MaxJPEGBytes < 1 || value.MaxJPEGBytes > 8<<20 ||
		value.MaxOutputBytes < 1 || value.MaxOutputBytes > 2<<30 || value.MaxRawBytes < 1 || value.MaxRawBytes > 8<<30 ||
		value.MaxStderrBytes < 1 || value.MaxStderrBytes > 512<<20 {
		return AnalysisLimits{}, ErrAnalysisBudget
	}
	return value, nil
}

func analysisAcquire(ctx context.Context, timeout time.Duration) (context.Context, func(), error) {
	if timeout <= 0 || timeout > 2*time.Hour {
		return nil, nil, ErrAnalysisBudget
	}
	bounded, cancel := context.WithTimeout(WithBackgroundProcess(ctx), timeout)
	select {
	case analysisSlots <- struct{}{}:
		return bounded, func() { cancel(); <-analysisSlots }, nil
	case <-bounded.Done():
		cancel()
		return nil, nil, bounded.Err()
	}
}

func analysisCheckSource(file *os.File, info Info) (os.FileInfo, error) {
	if file == nil || !info.FormatStartKnown || info.DurationTicks <= 0 || info.DurationTicks > MaxAnalysisDurationTicks ||
		info.FormatStartTicks < -MaxAnalysisDurationTicks || info.FormatStartTicks > MaxAnalysisDurationTicks {
		return nil, ErrAnalysisUnproven
	}
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || before.Size() <= 0 || before.Size() > MaxSubtitleRemovalInputBytes {
		return nil, ErrAnalysisUnproven
	}
	if info.Size > 0 && info.Size != before.Size() || info.FileChangeTimeNs != 0 && info.FileChangeTimeNs != FileChangeTime(before) {
		return nil, fmt.Errorf("%w: indexed source identity changed", ErrAnalysisUnproven)
	}
	return before, nil
}

func analysisSelectedStream(info Info, index int, kind string) (Stream, error) {
	var selected *Stream
	for _, stream := range info.Streams {
		if stream.Index != index {
			continue
		}
		if selected != nil || stream.Index < 0 || stream.Index > 4095 || stream.CodecType != kind || stream.IsExternal || stream.IsAttachedPicture {
			return Stream{}, fmt.Errorf("%w: selected %s stream is ambiguous or unsupported", ErrAnalysisUnproven, kind)
		}
		copyStream := stream
		selected = &copyStream
	}
	if selected != nil {
		return *selected, nil
	}
	return Stream{}, fmt.Errorf("%w: selected %s stream is absent", ErrAnalysisUnproven, kind)
}
