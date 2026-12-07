package subtitlecache

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/moooyo/goby/internal/media"
)

// Span records one measured timing phase. A zero span is absent, not a measured
// zero. Two time marks let a caller delimit a phase with the same instant that
// it uses to start the next one.
type Span struct {
	Start time.Time
	End   time.Time
}

// Begin marks the start of the span at the current time.
func (span *Span) Begin() { span.Start = time.Now() }

// EndNow marks the end of the span at the current time.
func (span *Span) EndNow() { span.End = time.Now() }

// EndIfOpen closes the span if it was started and not yet ended.
func (span *Span) EndIfOpen() {
	if !span.Start.IsZero() && span.End.IsZero() {
		span.EndNow()
	}
}

// Append emits the span's duration in milliseconds when both endpoints are set.
func (span Span) Append(attrs []slog.Attr, key string) []slog.Attr {
	if !span.Start.IsZero() && !span.End.IsZero() {
		attrs = append(attrs, slog.Int64(key, span.End.Sub(span.Start).Milliseconds()))
	}
	return attrs
}

// ExtractionTiming records per-phase timings for one subtitle extraction attempt.
type ExtractionTiming struct {
	Source        Span
	ReadSetup     Span
	ReadAdmission Span
	ReadCleanup   Span
	Validate      Span
	Revalidate    Span
	Media         media.SubtitleExtractionTiming
}

// AppendRead appends read setup, admission, subprocess, and cleanup timings.
func (timing ExtractionTiming) AppendRead(attrs []slog.Attr) []slog.Attr {
	attrs = timing.ReadSetup.Append(attrs, "read_setup_ms")
	attrs = timing.ReadAdmission.Append(attrs, "read_admission_ms")
	for _, phase := range []struct {
		key   string
		value media.SubtitlePhaseTime
	}{
		{"subtitle_slot_ms", timing.Media.Slot},
		{"process_admission_ms", timing.Media.ProcessAdmission},
		{"ffmpeg_wall_ms", timing.Media.Process},
		{"descriptor_stat_ms", timing.Media.DescriptorStat},
	} {
		if phase.value.Measured {
			attrs = append(attrs, slog.Int64(phase.key, phase.value.Elapsed.Milliseconds()))
		}
	}
	return timing.ReadCleanup.Append(attrs, "read_cleanup_ms")
}

// RunRead measures read admission separately from the admitted extraction work
// and injects the media timing sink into the execution context.
func (timing *ExtractionTiming) RunRead(ctx context.Context, run func(context.Context, func(context.Context) error) error, work func(context.Context) error) error {
	if timing == nil {
		return run(ctx, work)
	}
	timing.ReadAdmission.Begin()
	defer timing.ReadAdmission.EndIfOpen()
	return run(ctx, func(ctx context.Context) error {
		timing.ReadAdmission.EndNow()
		return work(media.WithSubtitleExtractionTiming(ctx, &timing.Media))
	})
}

// CleanupStarted marks the start of descriptor and lease cleanup. On a
// pre-extraction failure, start at the actual descriptor cleanup; on success,
// include the lease unwind after the last operation inside Run.
func (timing *ExtractionTiming) CleanupStarted() {
	if timing != nil && timing.ReadCleanup.Start.IsZero() {
		timing.ReadCleanup.Begin()
	}
}

// CleanupFinished marks the end of descriptor and lease cleanup if started.
func (timing *ExtractionTiming) CleanupFinished() {
	if timing != nil {
		timing.ReadCleanup.EndIfOpen()
	}
}

// PreparationSettlement captures the terminal outcome and phase timings of one
// background subtitle preparation task.
type PreparationSettlement struct {
	ID             string
	Outcome        string
	Queued         time.Time
	Dequeued       time.Time
	Publishing     time.Time
	At             time.Time
	Tracks         int
	FallbackSingle bool
	Timing         ExtractionTiming
}

// Attrs formats the settlement into structured diagnostic log attributes.
func (record PreparationSettlement) Attrs() []slog.Attr {
	attrs := make([]slog.Attr, 0, 17)
	attrs = append(attrs,
		slog.String("request_id", record.ID),
		slog.String("subtitle_outcome", record.Outcome),
		slog.Int64("duration_ms", record.At.Sub(record.Queued).Milliseconds()),
	)
	if record.Tracks > 0 {
		attrs = append(attrs, slog.Int("subtitle_tracks", record.Tracks))
	}
	if record.FallbackSingle {
		attrs = append(attrs, slog.Bool("subtitle_fallback_single", true))
	}
	queueEnd := record.Dequeued
	if queueEnd.IsZero() {
		queueEnd = record.At
	}
	attrs = (Span{Start: record.Queued, End: queueEnd}).Append(attrs, "queue_ms")
	attrs = (Span{Start: record.Publishing, End: record.At}).Append(attrs, "publish_ms")
	attrs = record.Timing.Source.Append(attrs, "source_ms")
	attrs = record.Timing.AppendRead(attrs)
	attrs = record.Timing.Validate.Append(attrs, "validate_ms")
	attrs = record.Timing.Revalidate.Append(attrs, "revalidate_ms")
	return attrs
}

// CacheObservation records how a request interacted with the extraction cache.
type CacheObservation struct {
	ID      string
	Lookup  string
	ReadyAt time.Time
}

// RequestTiming tracks per-request subtitle preparation, cache, parse, and
// render durations without coupling to HTTP transport types.
type RequestTiming struct {
	Source           Span
	Precheck         Span
	Window           Span
	Cache            Span
	Parse            Span
	Render           Span
	Revalidate       Span
	CacheObservation CacheObservation
	ReadResult       string
	Embedded         bool
	Inline           ExtractionTiming
}

// NoteCache records the cache lookup observation and mapped read outcome.
func (timing *RequestTiming) NoteCache(observation CacheObservation, err error) {
	if timing == nil {
		return
	}
	timing.CacheObservation = observation
	switch {
	case err == nil:
		timing.ReadResult = "ready"
	case errors.Is(err, ErrPreparing):
		timing.ReadResult = "preparing"
	case errors.Is(err, ErrBusy):
		timing.ReadResult = "busy"
	case errors.Is(err, context.Canceled):
		timing.ReadResult = "cancelled"
	default:
		timing.ReadResult = "failed"
	}
}

// Append appends structured subtitle timing attributes for a completed request.
func (timing *RequestTiming) Append(attrs []slog.Attr, started time.Time) []slog.Attr {
	if timing == nil || !timing.Embedded && timing.Precheck.End.IsZero() && timing.Window.End.IsZero() {
		return attrs
	}
	obs := timing.CacheObservation
	if obs.Lookup != "" {
		attrs = append(attrs, slog.String("subtitle_lookup", obs.Lookup), slog.String("subtitle_read", timing.ReadResult))
	}
	if obs.ID != "" {
		attrs = append(attrs, slog.String("subtitle_attempt_id", obs.ID))
	}
	if !obs.ReadyAt.IsZero() {
		if obs.ReadyAt.After(started) {
			attrs = append(attrs, slog.Int64("subtitle_ready_after_ms", obs.ReadyAt.Sub(started).Milliseconds()))
		} else {
			attrs = append(attrs, slog.Int64("subtitle_ready_before_ms", started.Sub(obs.ReadyAt).Milliseconds()))
		}
	}
	if timing.Embedded {
		attrs = timing.Source.Append(attrs, "subtitle_source_ms")
	}
	attrs = timing.Precheck.Append(attrs, "subtitle_precheck_ms")
	attrs = timing.Window.Append(attrs, "subtitle_window_ms")
	attrs = timing.Cache.Append(attrs, "subtitle_cache_ms")
	attrs = timing.Parse.Append(attrs, "subtitle_parse_ms")
	attrs = timing.Render.Append(attrs, "subtitle_render_ms")
	attrs = timing.Revalidate.Append(attrs, "subtitle_revalidate_ms")
	return timing.Inline.AppendRead(attrs)
}
