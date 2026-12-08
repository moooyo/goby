package server

import (
	"strings"
	"sync/atomic"
	"time"
)

type httpSurface uint8

const (
	surfaceEmby httpSurface = iota
	surfaceAdmin
	surfaceHLS
	surfaceStream
	surfaceSubtitles
	surfaceImages
	surfaceHealth
	surfaceOther
	httpSurfaceCount
)

var httpSurfaceNames = [httpSurfaceCount]string{
	surfaceEmby:      "emby",
	surfaceAdmin:     "admin",
	surfaceHLS:       "hls",
	surfaceStream:    "stream",
	surfaceSubtitles: "subtitles",
	surfaceImages:    "images",
	surfaceHealth:    "health",
	surfaceOther:     "other",
}

type httpStatusClass uint8

const (
	status2xx httpStatusClass = iota
	status3xx
	status4xx
	status5xx
	statusOther
	httpStatusClassCount
)

var httpStatusClassNames = [httpStatusClassCount]string{
	status2xx:   "2xx",
	status3xx:   "3xx",
	status4xx:   "4xx",
	status5xx:   "5xx",
	statusOther: "other",
}

// Fixed latency upper bounds in seconds matching Prometheus/OpenMetrics conventions.
var httpLatencyBucketsSec = [...]float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0,
}

var httpLatencyBucketLabels = [...]string{
	"0.005", "0.01", "0.025", "0.05", "0.1", "0.25", "0.5", "1", "2.5", "5", "10",
}

const httpLatencyBucketCount = len(httpLatencyBucketsSec) + 1 // +Inf

// observabilityRuntime holds zero-allocation in-process HTTP metrics and
// single-flight state for on-demand administrator CPU profiling.
type observabilityRuntime struct {
	startedAt        time.Time
	cpuProfileActive atomic.Bool

	inFlight      [httpSurfaceCount]atomic.Int64
	requests      [httpSurfaceCount][httpStatusClassCount]atomic.Uint64
	responseBytes [httpSurfaceCount]atomic.Uint64
	durationNanos [httpSurfaceCount]atomic.Uint64
	durationCount [httpSurfaceCount]atomic.Uint64
	buckets       [httpSurfaceCount][httpLatencyBucketCount]atomic.Uint64
}

func newObservabilityRuntime() *observabilityRuntime {
	return &observabilityRuntime{startedAt: time.Now()}
}

func classifyHTTPSurface(path string) httpSurface {
	switch {
	case path == "/healthz" || path == "/readyz":
		return surfaceHealth
	case strings.HasPrefix(path, "/admin/v1/"):
		return surfaceAdmin
	case strings.HasPrefix(path, "/emby/"):
		switch {
		case strings.Contains(path, "/Subtitles/"):
			return surfaceSubtitles
		case strings.Contains(path, "/Images/"):
			return surfaceImages
		case strings.Contains(path, "/hls1/") ||
			strings.Contains(path, "/hls/") ||
			strings.HasSuffix(path, "/master.m3u8") ||
			strings.HasSuffix(path, "/main.m3u8") ||
			strings.HasSuffix(path, "/live.m3u8"):
			return surfaceHLS
		case strings.Contains(path, "/stream") ||
			strings.HasSuffix(path, "/Download"):
			return surfaceStream
		default:
			return surfaceEmby
		}
	case path == "/embywebsocket" || path == "/emby":
		return surfaceEmby
	default:
		return surfaceOther
	}
}

func classifyHTTPStatus(status int) httpStatusClass {
	switch {
	case status >= 200 && status < 300:
		return status2xx
	case status >= 300 && status < 400:
		return status3xx
	case status >= 400 && status < 500:
		return status4xx
	case status >= 500 && status < 600:
		return status5xx
	default:
		return statusOther
	}
}

func (o *observabilityRuntime) beginRequest(path string) httpSurface {
	surface := classifyHTTPSurface(path)
	if o != nil {
		o.inFlight[surface].Add(1)
	}
	return surface
}

func (o *observabilityRuntime) finishRequest(surface httpSurface, status int, bytes int64, dur time.Duration) {
	if o == nil {
		return
	}
	o.inFlight[surface].Add(-1)
	o.requests[surface][classifyHTTPStatus(status)].Add(1)
	if bytes > 0 {
		o.responseBytes[surface].Add(uint64(bytes))
	}
	if dur < 0 {
		dur = 0
	}
	o.durationNanos[surface].Add(uint64(dur.Nanoseconds()))
	o.durationCount[surface].Add(1)
	secs := dur.Seconds()
	bucketIdx := len(httpLatencyBucketsSec)
	for i, bound := range httpLatencyBucketsSec {
		if secs <= bound {
			bucketIdx = i
			break
		}
	}
	o.buckets[surface][bucketIdx].Add(1)
}
