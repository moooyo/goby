package playstate

import (
	"context"
	"log/slog"
	"time"
)

const (
	// DefaultRetentionDays is the default retention window for append-only
	// playback_events and audit_logs rows.
	DefaultRetentionDays = 90

	retentionBatchSize = 1024
	retentionInterval  = 24 * time.Hour
)

type retentionPruner interface {
	PruneRetention(ctx context.Context, cutoff time.Time) (int64, error)
}

// PrunePlaybackEvents removes one bounded batch of playback_events older than cutoff.
func (p *PGStore) PrunePlaybackEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	if p == nil || p.maintenance == nil {
		return 0, nil
	}
	tag, err := p.maintenance.Exec(ctx, `WITH expired AS (
		SELECT id FROM playback_events
		WHERE created_at < $1
		ORDER BY created_at ASC
		LIMIT $2
	) DELETE FROM playback_events e USING expired x WHERE e.id = x.id`, cutoff.UTC(), retentionBatchSize)
	return tag.RowsAffected(), err
}

// PruneAuditLogs removes one bounded batch of audit_logs older than cutoff.
func (p *PGStore) PruneAuditLogs(ctx context.Context, cutoff time.Time) (int64, error) {
	if p == nil || p.maintenance == nil {
		return 0, nil
	}
	tag, err := p.maintenance.Exec(ctx, `WITH expired AS (
		SELECT id FROM audit_logs
		WHERE created_at < $1
		ORDER BY created_at ASC
		LIMIT $2
	) DELETE FROM audit_logs a USING expired x WHERE a.id = x.id`, cutoff.UTC(), retentionBatchSize)
	return tag.RowsAffected(), err
}

// PruneRetention deletes bounded batches of aged playback_events and audit_logs
// older than cutoff, returning the total number of rows removed in this step.
func (p *PGStore) PruneRetention(ctx context.Context, cutoff time.Time) (int64, error) {
	evRemoved, err := p.PrunePlaybackEvents(ctx, cutoff)
	if err != nil {
		return evRemoved, err
	}
	auditRemoved, err := p.PruneAuditLogs(ctx, cutoff)
	return evRemoved + auditRemoved, err
}

func (s *Service) retentionWindow() time.Duration {
	days := s.cfg.RetentionDays
	if days <= 0 {
		days = DefaultRetentionDays
	}
	return time.Duration(days) * 24 * time.Hour
}

func (s *Service) runRetentionLoop(ctx context.Context) {
	defer s.wg.Done()
	pruner, ok := s.store.(retentionPruner)
	if !ok {
		return
	}

	// Run an initial sweep shortly after startup, then daily.
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-timer.C:
			cutoff := now.UTC().Add(-s.retentionWindow())
			jobCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			removed, err := pruner.PruneRetention(jobCtx, cutoff)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("retention cleanup failed", "err", err)
			}
			if removed >= retentionBatchSize {
				timer.Reset(time.Second)
			} else {
				timer.Reset(retentionInterval)
			}
		}
	}
}
