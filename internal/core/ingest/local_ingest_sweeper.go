package ingest

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	defaultLocalIngestSweepBatchSize     = 128
	defaultLocalIngestSweepConcurrency   = 2
	defaultLocalIngestSweepFallbackDelay = 30 * time.Second
	defaultLocalIngestPressureBackoff    = 250 * time.Millisecond
)

// PendingLocalIngestAsset describes one active media_assets row whose
// local_ingest_revision lags behind media_revision and needs background
// probe / embedded-subtitle / chapter-marker ingest.
type PendingLocalIngestAsset struct {
	AssetID       int64
	LibraryID     int64
	ItemID        int64
	RelPath       string
	MediaRevision int32
	ProbeSource   string
}

// LocalIngestSweepRepository claims and marks media_assets rows for revision-based
// background local ingest sweeps without inserting per-asset rows into jobs.
type LocalIngestSweepRepository interface {
	ClaimPendingLocalIngestAssets(ctx context.Context, afterID int64, limit int) ([]PendingLocalIngestAsset, error)
	MarkLocalIngestRevision(ctx context.Context, assetID int64, mediaRevision int32) error
}

var _ LocalIngestSweepRepository = (*PGRepository)(nil)

// ClaimPendingLocalIngestAssets returns the next keyset page of active
// media_assets rows where local_ingest_revision < media_revision, backed by
// the sparse partial index media_assets_local_ingest_pending_idx.
func (r *PGRepository) ClaimPendingLocalIngestAssets(ctx context.Context, afterID int64, limit int) ([]PendingLocalIngestAsset, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultLocalIngestSweepBatchSize
	}
	rows, err := r.pool.Query(ctx, `
		SELECT
			ma.id,
			ma.library_id,
			COALESCE(v.item_id, 0),
			ma.rel_path,
			ma.media_revision,
			ma.probe_source
		FROM media_assets ma
		LEFT JOIN LATERAL (
			SELECT mv.item_id
			FROM playable_segments ps
			JOIN media_versions mv ON mv.id = ps.version_id
			WHERE ps.asset_id = ma.id
			ORDER BY mv.is_default DESC, ps.part_index ASC, mv.id ASC
			LIMIT 1
		) v ON TRUE
		WHERE ma.status = 'active'
		  AND ma.local_ingest_revision < ma.media_revision
		  AND ma.id > $1
		ORDER BY ma.id ASC
		LIMIT $2`,
		afterID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingLocalIngestAsset
	for rows.Next() {
		var a PendingLocalIngestAsset
		if err := rows.Scan(&a.AssetID, &a.LibraryID, &a.ItemID, &a.RelPath, &a.MediaRevision, &a.ProbeSource); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// MarkLocalIngestRevision advances media_assets.local_ingest_revision to at
// least mediaRevision so the asset leaves media_assets_local_ingest_pending_idx.
func (r *PGRepository) MarkLocalIngestRevision(ctx context.Context, assetID int64, mediaRevision int32) error {
	if r == nil || r.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE media_assets
		SET local_ingest_revision = GREATEST(local_ingest_revision, $2::bigint),
		    updated_at            = now()
		WHERE id = $1
		  AND local_ingest_revision < $2::bigint`,
		assetID, mediaRevision,
	)
	return err
}

// LocalIngestSweeperConfig configures the background media_assets revision sweeper.
type LocalIngestSweeperConfig struct {
	BatchSize        int
	Concurrency      int
	FallbackInterval time.Duration
	PlaybackPressure func() bool
	Process          func(ctx context.Context, asset PendingLocalIngestAsset) error
	Logger           *slog.Logger
}

// AssetLocalIngestSweeper drains un-ingested media_assets in keyset batches
// using media_assets.(local_ingest_revision < media_revision) instead of
// flooding the durable jobs table with 100k per-asset rows during initial scans.
type AssetLocalIngestSweeper struct {
	repo   LocalIngestSweepRepository
	cfg    LocalIngestSweeperConfig
	wakeCh chan struct{}

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

// NewAssetLocalIngestSweeper constructs an AssetLocalIngestSweeper.
func NewAssetLocalIngestSweeper(repo LocalIngestSweepRepository, cfg LocalIngestSweeperConfig) *AssetLocalIngestSweeper {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultLocalIngestSweepBatchSize
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultLocalIngestSweepConcurrency
	}
	if cfg.FallbackInterval <= 0 {
		cfg.FallbackInterval = defaultLocalIngestSweepFallbackDelay
	}
	return &AssetLocalIngestSweeper{
		repo:   repo,
		cfg:    cfg,
		wakeCh: make(chan struct{}, 1),
	}
}

// Wake triggers an immediate keyset sweep pass.
func (s *AssetLocalIngestSweeper) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the background revision-sweep goroutine.
func (s *AssetLocalIngestSweeper) Start(ctx context.Context) {
	if s == nil || s.repo == nil || s.cfg.Process == nil {
		return
	}
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.started = true
	s.wg.Add(1)
	s.mu.Unlock()

	go s.run(runCtx)
}

// Stop stops the sweeper and waits for in-flight assets to finish.
func (s *AssetLocalIngestSweeper) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.started = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// SweepOnce executes one bounded keyset batch sweep and returns the number of
// assets processed and whether more pending assets may remain.
func (s *AssetLocalIngestSweeper) SweepOnce(ctx context.Context, afterID int64) (processed int, nextAfterID int64, more bool, err error) {
	if s == nil || s.repo == nil || s.cfg.Process == nil {
		return 0, 0, false, nil
	}
	if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
		return 0, afterID, true, nil
	}
	batch, err := s.repo.ClaimPendingLocalIngestAssets(ctx, afterID, s.cfg.BatchSize)
	if err != nil {
		return 0, afterID, false, err
	}
	if len(batch) == 0 {
		return 0, 0, false, nil
	}
	nextAfterID = batch[len(batch)-1].AssetID
	more = len(batch) >= s.cfg.BatchSize

	workers := min(s.cfg.Concurrency, len(batch))
	if workers <= 1 {
		for _, a := range batch {
			if ctx.Err() != nil {
				return processed, nextAfterID, true, ctx.Err()
			}
			if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
				return processed, a.AssetID - 1, true, nil
			}
			if err := s.processOne(ctx, a); err == nil {
				processed++
			}
		}
		return processed, nextAfterID, more, nil
	}

	var (
		mu   sync.Mutex
		work = make(chan PendingLocalIngestAsset, len(batch))
		wg   sync.WaitGroup
	)
	for _, a := range batch {
		work <- a
	}
	close(work)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range work {
				if ctx.Err() != nil {
					return
				}
				if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
					return
				}
				if err := s.processOne(ctx, a); err == nil {
					mu.Lock()
					processed++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	return processed, nextAfterID, more, nil
}

func (s *AssetLocalIngestSweeper) processOne(ctx context.Context, asset PendingLocalIngestAsset) error {
	if err := s.cfg.Process(ctx, asset); err != nil {
		if s.cfg.Logger != nil && ctx.Err() == nil {
			s.cfg.Logger.Warn("local ingest sweep asset failed",
				"asset_id", asset.AssetID,
				"rel_path", asset.RelPath,
				"err", err,
			)
		}
		return err
	}
	return s.repo.MarkLocalIngestRevision(ctx, asset.AssetID, asset.MediaRevision)
}

func (s *AssetLocalIngestSweeper) run(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.FallbackInterval)
	defer ticker.Stop()

	// Kick off an initial startup sweep so interrupted scans resume cleanly.
	s.Wake()

	var afterID int64
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakeCh:
		case <-ticker.C:
		}

		for {
			if ctx.Err() != nil {
				return
			}
			if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
				timer := time.NewTimer(defaultLocalIngestPressureBackoff)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				continue
			}
			processed, nextID, more, err := s.SweepOnce(ctx, afterID)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if s.cfg.Logger != nil {
					s.cfg.Logger.Warn("local ingest sweep batch failed", "err", err)
				}
				break
			}
			if !more {
				afterID = 0
				if processed == 0 {
					break
				}
				// Re-check from 0 once in case lower-ID assets arrived mid-sweep.
				if _, _, stillMore, _ := s.SweepOnce(ctx, 0); !stillMore {
					break
				}
				continue
			}
			afterID = nextID
		}
	}
}
