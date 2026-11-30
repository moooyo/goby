package media

import (
	"context"
	"time"
)

// SubtitleExtractionTiming observes one synchronous text extraction. A phase
// that was not reached is not measured. Subprocess goroutines never mutate it.
type SubtitleExtractionTiming struct {
	Slot             SubtitlePhaseTime
	ProcessAdmission SubtitlePhaseTime
	Process          SubtitlePhaseTime // Launch through Wait/Close, including I/O.
	DescriptorStat   SubtitlePhaseTime // The sum of the actual before/after Stat calls.
	launch           time.Time
}

type SubtitlePhaseTime struct {
	Measured bool
	Elapsed  time.Duration
}

func (phase *SubtitlePhaseTime) add(start time.Time) {
	phase.Measured = true
	phase.Elapsed += time.Since(start)
}

type subtitleExtractionTimingKey struct{}

// WithSubtitleExtractionTiming attaches numbers to this extraction only. It
// grants no subprocess or source-read capacity and is not a logging callback.
func WithSubtitleExtractionTiming(ctx context.Context, timing *SubtitleExtractionTiming) context.Context {
	if timing == nil {
		return ctx
	}
	return context.WithValue(ctx, subtitleExtractionTimingKey{}, timing)
}

func subtitleExtractionTiming(ctx context.Context) *SubtitleExtractionTiming {
	if ctx == nil {
		return nil
	}
	timing, _ := ctx.Value(subtitleExtractionTimingKey{}).(*SubtitleExtractionTiming)
	return timing
}

type subtitleProcessLaunchKey struct{}

func subtitleProcessTiming(ctx context.Context) *SubtitleExtractionTiming {
	if ctx == nil {
		return nil
	}
	timing, _ := ctx.Value(subtitleProcessLaunchKey{}).(*SubtitleExtractionTiming)
	return timing
}

func acquireSubtitleTimedMediaProcess(ctx context.Context, governor *mediaProcessGovernor) (func(), error) {
	if timing := subtitleProcessTiming(ctx); timing != nil {
		started := time.Now()
		release, err := governor.acquire(ctx)
		timing.ProcessAdmission.add(started)
		return release, err
	}
	return governor.acquire(ctx)
}
