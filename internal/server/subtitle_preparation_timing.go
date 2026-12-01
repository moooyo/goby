package server

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/moooyo/goby/internal/media"
)

// A zero span is absent, not a measured zero. Two time marks let a caller
// delimit a phase with the same instant that it uses to start the next one.
type subtitleSpan struct{ start, end time.Time }

func (span *subtitleSpan) begin() { span.start = time.Now() }

func (span *subtitleSpan) endNow() { span.end = time.Now() }

func (span *subtitleSpan) endIfOpen() {
	if !span.start.IsZero() && span.end.IsZero() {
		span.endNow()
	}
}

func (span subtitleSpan) append(attrs []slog.Attr, key string) []slog.Attr {
	if !span.start.IsZero() && !span.end.IsZero() {
		attrs = append(attrs, slog.Int64(key, span.end.Sub(span.start).Milliseconds()))
	}
	return attrs
}

type subtitleExtractionTiming struct {
	source, readSetup, readAdmission, readCleanup, validate, revalidate subtitleSpan
	media                                                               media.SubtitleExtractionTiming
}

func (timing subtitleExtractionTiming) appendRead(attrs []slog.Attr) []slog.Attr {
	attrs = timing.readSetup.append(attrs, "read_setup_ms")
	attrs = timing.readAdmission.append(attrs, "read_admission_ms")
	for _, phase := range []struct {
		key   string
		value media.SubtitlePhaseTime
	}{
		{"subtitle_slot_ms", timing.media.Slot},
		{"process_admission_ms", timing.media.ProcessAdmission},
		{"ffmpeg_wall_ms", timing.media.Process},
		{"descriptor_stat_ms", timing.media.DescriptorStat},
	} {
		if phase.value.Measured {
			attrs = append(attrs, slog.Int64(phase.key, phase.value.Elapsed.Milliseconds()))
		}
	}
	return timing.readCleanup.append(attrs, "read_cleanup_ms")
}

func (timing *subtitleExtractionTiming) runRead(ctx context.Context, run func(context.Context, func(context.Context) error) error, work func(context.Context) error) error {
	if timing == nil {
		return run(ctx, work)
	}
	timing.readAdmission.begin()
	defer timing.readAdmission.endIfOpen()
	return run(ctx, func(ctx context.Context) error {
		timing.readAdmission.endNow()
		return work(media.WithSubtitleExtractionTiming(ctx, &timing.media))
	})
}

// On a pre-extraction failure, start at the actual descriptor cleanup. On
// success, include the lease unwind after the last operation inside Run.
func (timing *subtitleExtractionTiming) cleanupStarted() {
	if timing != nil && timing.readCleanup.start.IsZero() {
		timing.readCleanup.begin()
	}
}

func (timing *subtitleExtractionTiming) cleanupFinished() {
	if timing != nil {
		timing.readCleanup.endIfOpen()
	}
}

type subtitlePreparationSettlement struct {
	id, outcome      string
	queued, dequeued time.Time
	publishing, at   time.Time
	tracks           int
	fallbackSingle   bool
	timing           subtitleExtractionTiming
}

func (s *Server) observeSubtitlePreparation(record subtitlePreparationSettlement) {
	if s.diagnostics == nil {
		return
	}
	attrs := make([]slog.Attr, 0, 17)
	attrs = append(attrs, slog.String("request_id", record.id), slog.String("subtitle_outcome", record.outcome),
		slog.Int64("duration_ms", record.at.Sub(record.queued).Milliseconds()))
	if record.tracks > 0 {
		attrs = append(attrs, slog.Int("subtitle_tracks", record.tracks))
	}
	if record.fallbackSingle {
		attrs = append(attrs, slog.Bool("subtitle_fallback_single", true))
	}
	queueEnd := record.dequeued
	if queueEnd.IsZero() {
		queueEnd = record.at
	}
	attrs = (subtitleSpan{record.queued, queueEnd}).append(attrs, "queue_ms")
	attrs = (subtitleSpan{record.publishing, record.at}).append(attrs, "publish_ms")
	attrs = record.timing.source.append(attrs, "source_ms")
	attrs = record.timing.appendRead(attrs)
	attrs = record.timing.validate.append(attrs, "validate_ms")
	attrs = record.timing.revalidate.append(attrs, "revalidate_ms")
	s.diagnostics.TrySubtitlePreparation(record.at, attrs...)
}

type subtitleCacheObservation struct {
	id, lookup string
	readyAt    time.Time
}

type subtitleRequestTiming struct {
	source, precheck, window, cache, parse, render, revalidate subtitleSpan
	cacheObservation                                           subtitleCacheObservation
	readResult                                                 string
	embedded                                                   bool
	inline                                                     subtitleExtractionTiming
}

// Log only on the middleware's own request. Do not copy its writer, timing,
// or cancellation lifetime into an extraction entry.
func beginSubtitleRequest(w http.ResponseWriter, r *http.Request) *subtitleRequestTiming {
	if w, ok := w.(*requestLogWriter); ok && r.Method == http.MethodGet && w.subtitle == nil {
		w.subtitle = &subtitleRequestTiming{}
		return w.subtitle
	}
	return nil
}

func (timing *subtitleRequestTiming) noteCache(observation subtitleCacheObservation, err error) {
	if timing == nil {
		return
	}
	timing.cacheObservation = observation
	switch {
	case err == nil:
		timing.readResult = "ready"
	case errors.Is(err, errSubtitlePreparing):
		timing.readResult = "preparing"
	case errors.Is(err, errSubtitleExtractionBusy):
		timing.readResult = "busy"
	case errors.Is(err, context.Canceled):
		timing.readResult = "cancelled"
	default:
		timing.readResult = "failed"
	}
}

func (timing *subtitleRequestTiming) append(attrs []slog.Attr, started time.Time) []slog.Attr {
	if timing == nil || !timing.embedded && timing.precheck.end.IsZero() && timing.window.end.IsZero() {
		return attrs
	}
	obs := timing.cacheObservation
	if obs.lookup != "" {
		attrs = append(attrs, slog.String("subtitle_lookup", obs.lookup), slog.String("subtitle_read", timing.readResult))
	}
	if obs.id != "" {
		attrs = append(attrs, slog.String("subtitle_attempt_id", obs.id))
	}
	if !obs.readyAt.IsZero() {
		if obs.readyAt.After(started) {
			attrs = append(attrs, slog.Int64("subtitle_ready_after_ms", obs.readyAt.Sub(started).Milliseconds()))
		} else {
			attrs = append(attrs, slog.Int64("subtitle_ready_before_ms", started.Sub(obs.readyAt).Milliseconds()))
		}
	}
	if timing.embedded {
		attrs = timing.source.append(attrs, "subtitle_source_ms")
	}
	attrs = timing.precheck.append(attrs, "subtitle_precheck_ms")
	attrs = timing.window.append(attrs, "subtitle_window_ms")
	attrs = timing.cache.append(attrs, "subtitle_cache_ms")
	attrs = timing.parse.append(attrs, "subtitle_parse_ms")
	attrs = timing.render.append(attrs, "subtitle_render_ms")
	attrs = timing.revalidate.append(attrs, "subtitle_revalidate_ms")
	return timing.inline.appendRead(attrs)
}
