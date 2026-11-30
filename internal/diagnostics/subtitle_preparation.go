package diagnostics

import (
	"context"
	"log/slog"
	"time"
)

const subtitlePreparationEvent = "subtitle.preparation.settled"

// TrySubtitlePreparation submits one safe settlement to the existing writer.
// A true result means only that the queue accepted it, not that it is durable.
// It never waits for the writer or calls the synchronous fallback handler.
func (s *Store) TrySubtitlePreparation(at time.Time, attrs ...slog.Attr) bool {
	if s == nil {
		return false
	}
	record := slog.NewRecord(at, slog.LevelInfo, subtitlePreparationEvent, 0)
	record.AddAttrs(attrs...)
	_, line, err := (&diagnosticHandler{}).encode(context.Background(), record)
	return err == nil && s.tryAppendRecord(line)
}
