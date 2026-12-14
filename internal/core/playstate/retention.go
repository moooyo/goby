package playstate

import (
	"context"
	"log/slog"
	"time"
)

// Keep retries replayable well beyond the maximum media ticket and lease TTL.
// Once the receipt is gone, the absent lease still rejects progress and stops.
const TerminalReceiptRetention = 7 * 24 * time.Hour
const receiptBatch = 1024

type receiptPruner interface {
	PruneTerminalReceipts(context.Context, time.Time) (int64, error)
}

// PruneTerminalReceipts removes one indexed batch. Replicas skip one another's
// locks; a backlog never requires a single long-running delete transaction.
func (p *PGStore) PruneTerminalReceipts(ctx context.Context, now time.Time) (int64, error) {
	tag, err := p.maintenance.Exec(ctx, `WITH expired AS (
		SELECT playback_id FROM playback_terminal_receipts
		WHERE committed_at < $1 ORDER BY committed_at LIMIT $2 FOR UPDATE SKIP LOCKED
	) DELETE FROM playback_terminal_receipts r USING expired e WHERE r.playback_id = e.playback_id`, now.Add(-TerminalReceiptRetention), receiptBatch)
	return tag.RowsAffected(), err
}

// PruneAbandonedLeases reclaims crashed or disconnected viewers even if the
// user never comes back. Leave a grace period for delayed flushes. This is
// storage reclamation, not a stop: never synthesize history or completion.
func (p *PGStore) PruneAbandonedLeases(ctx context.Context) (int64, error) {
	tag, err := p.maintenance.Exec(ctx, `WITH abandoned AS (
		SELECT playback_id FROM playback_active_leases
		WHERE expires_at < now() - interval '5 minutes'
		ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED
	) DELETE FROM playback_active_leases l USING abandoned a WHERE l.playback_id=a.playback_id`, receiptBatch)
	return tag.RowsAffected(), err
}

func pruneReceipts(receipts map[int64]TerminalReceipt, ops map[userOpKey]int64, now time.Time) int64 {
	cutoff := now.Add(-TerminalReceiptRetention).UnixMilli()
	var removed int64
	for id, receipt := range receipts {
		if receipt.CommittedAtUnixMS >= cutoff {
			continue
		}
		delete(receipts, id)
		if receipt.TerminalOpID != "" {
			delete(ops, userOpKey{userID: receipt.UserID, opID: receipt.TerminalOpID})
		}
		removed++
		if removed == receiptBatch {
			break
		}
	}
	return removed
}

func (m *MemoryStore) PruneTerminalReceipts(_ context.Context, now time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return pruneReceipts(m.receipts, m.terminalOps, now), nil
}

func (s *Service) runReceiptRetention(ctx context.Context) {
	defer s.wg.Done()
	timer := time.NewTimer(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-timer.C:
			var n int64
			if store, ok := s.store.(receiptPruner); ok {
				job, cancel := context.WithTimeout(ctx, 5*time.Second)
				var err error
				n, err = store.PruneTerminalReceipts(job, now.UTC())
				cancel()
				if err != nil && ctx.Err() == nil {
					slog.Warn("terminal receipt cleanup failed", "err", err)
				}
			} else {
				s.pendingMu.Lock()
				n = pruneReceipts(s.localReceipts, nil, now)
				s.pendingMu.Unlock()
			}
			if store, ok := s.store.(interface {
				PruneAbandonedLeases(context.Context) (int64, error)
			}); ok && ctx.Err() == nil {
				job, cancel := context.WithTimeout(ctx, 5*time.Second)
				removed, err := store.PruneAbandonedLeases(job)
				cancel()
				if err != nil && ctx.Err() == nil {
					slog.Warn("abandoned playback lease cleanup failed", "err", err)
				}
				n = max(n, removed)
			}
			if n == receiptBatch {
				timer.Reset(time.Second)
			} else {
				timer.Reset(time.Minute)
			}
		}
	}
}
