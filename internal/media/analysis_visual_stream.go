package media

import (
	"fmt"
	"regexp"
)

const maxAnalysisVisualLogLine = 16 * 1024

var (
	analysisShowInfoConfig = regexp.MustCompile(`config in time_base: ([0-9]+/[0-9]+), frame_rate: [0-9]+/[0-9]+(?:\s|$)`)
	analysisShowInfoFrame  = regexp.MustCompile(`(?:^|\s)n:\s*([0-9]+) pts:\s*(\S+) pts_time:\S+.*?fmt:(\S+) .*?sar:([0-9]+)/([0-9]+) s:([0-9]+)x([0-9]+) i:\S+ iskey:\S+ type:\S+`)
	analysisShowInfoStart  = regexp.MustCompile(`(?:^|\s)n:`)
)

type analysisVisualPlan struct {
	end, interval int64
	frames        int
	width, height int
	pixelFormat   string
	channels      int
	geometry      analysisDisplayGeometry
}

func analysisVisualStream(info Info, index int, limits AnalysisLimits) (Stream, error) {
	if index < 0 || index > 4095 || !info.FormatStartKnown || info.DurationTicks <= 0 || info.DurationTicks > MaxAnalysisDurationTicks {
		return Stream{}, fmt.Errorf("%w: unknown source origin or unsupported duration", ErrAnalysisUnproven)
	}
	var selected *Stream
	for _, stream := range info.Streams {
		if stream.Index != index {
			continue
		}
		if selected != nil || stream.CodecType != "video" || stream.IsAttachedPicture || stream.IsExternal ||
			stream.Width <= 0 || stream.Height <= 0 || int64(stream.Width) > limits.MaxSourcePixels/int64(stream.Height) {
			return Stream{}, fmt.Errorf("%w: unsupported analysis video stream", ErrAnalysisUnproven)
		}
		copyStream := stream
		selected = &copyStream
	}
	if selected == nil {
		return Stream{}, fmt.Errorf("%w: missing analysis video stream", ErrAnalysisUnproven)
	}
	if _, err := analysisTimeBase(selected.TimeBase); err != nil {
		return Stream{}, fmt.Errorf("%w: %v", ErrAnalysisUnproven, err)
	}
	return *selected, nil
}
