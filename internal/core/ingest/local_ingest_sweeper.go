package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/probe"
)

const (
	defaultLocalIngestSweepBatchSize     = 128
	defaultLocalIngestSweepConcurrency   = 2
	defaultLocalIngestSweepFallbackDelay = 30 * time.Second
	defaultLocalIngestPressureBackoff    = 250 * time.Millisecond
	// maxLocalIngestAttempts must match the literal `< 5` predicate in
	// media_assets_local_ingest_pending_idx (0001_baseline.sql) and
	// claimPendingLocalIngestAssetsSQL so PostgreSQL generic plans use the partial index.
	maxLocalIngestAttempts = 5
)

// Compile-time check that maxLocalIngestAttempts stays locked to the partial index literal 5.
const _ = uint(5-maxLocalIngestAttempts) + uint(maxLocalIngestAttempts-5)

const claimPendingLocalIngestAssetsSQL = `
	SELECT
		ma.id,
		ma.library_id,
		COALESCE(v.item_id, 0),
		ma.rel_path,
		ma.file_size,
		ma.mtime_ns,
		ma.media_revision,
		ma.probe_source,
		ma.local_ingest_attempts,
		ma.local_ingest_hints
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
	  AND ma.local_ingest_attempts < 5
	  AND (ma.local_ingest_next_retry_at IS NULL OR ma.local_ingest_next_retry_at <= now())
	  AND ma.id > $1
	ORDER BY ma.id ASC
	LIMIT $2`

var localIngestRetryBackoffs = [...]time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

func localIngestRetryDelay(attempt int) time.Duration {
	if attempt <= 0 || attempt >= maxLocalIngestAttempts {
		return 0
	}
	idx := attempt - 1
	if idx >= len(localIngestRetryBackoffs) {
		idx = len(localIngestRetryBackoffs) - 1
	}
	return localIngestRetryBackoffs[idx]
}

// PendingLocalIngestAsset describes one active media_assets row whose
// local_ingest_revision lags behind media_revision and needs background
// probe / embedded-subtitle / chapter-marker / local sidecar ingest.
type PendingLocalIngestAsset struct {
	AssetID       int64
	LibraryID     int64
	ItemID        int64
	RelPath       string
	FileSize      int64
	MtimeNS       int64
	MediaRevision int32
	ProbeSource   string
	Attempts      int
	Hints         AssetLocalIngestHints
}

// ToPayload builds the coalesced AssetLocalIngestPayload consumed by RunAssetLocalIngest.
func (a PendingLocalIngestAsset) ToPayload() AssetLocalIngestPayload {
	return AssetLocalIngestPayload{
		LibraryID:             a.LibraryID,
		AssetID:               a.AssetID,
		ItemID:                a.ItemID,
		RelPath:               a.RelPath,
		FileSize:              a.FileSize,
		MtimeNS:               a.MtimeNS,
		MediaRevision:         a.MediaRevision,
		ProbeSource:           a.ProbeSource,
		NeedsProbe:            a.ProbeSource == "" || a.ProbeSource == probe.SourcePending,
		EmbeddedStreamIndices: a.Hints.EmbeddedStreamIndices,
		SidecarSubtitles:      a.Hints.SidecarSubtitles,
		SidecarStamps:         a.Hints.SidecarStamps,
		SubtitleDigest:        a.Hints.SubtitleDigest,
		SidecarItems:          a.Hints.SidecarItems,
	}
}

type localIngestMarkedFlagKey struct{}

// WithLocalIngestMarkedFlag attaches a boolean pointer to ctx so a Process
// handler that atomically advanced local_ingest_revision inside its probe
// persistence transaction can tell AssetLocalIngestSweeper to skip a redundant
// second MarkLocalIngestRevision UPDATE.
func WithLocalIngestMarkedFlag(ctx context.Context, flag *bool) context.Context {
	if flag == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, localIngestMarkedFlagKey{}, flag)
}

// CanAtomicMarkLocalIngest reports whether ctx carries a sweeper marked flag.
func CanAtomicMarkLocalIngest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	flag, ok := ctx.Value(localIngestMarkedFlagKey{}).(*bool)
	return ok && flag != nil
}

// NotifyLocalIngestMarked signals to AssetLocalIngestSweeper that
// local_ingest_revision has already been advanced atomically for this asset.
func NotifyLocalIngestMarked(ctx context.Context) {
	if ctx == nil {
		return
	}
	if flag, ok := ctx.Value(localIngestMarkedFlagKey{}).(*bool); ok && flag != nil {
		*flag = true
	}
}

// LocalIngestSweepRepository claims and marks media_assets rows for revision-based
// background local ingest sweeps without inserting per-asset rows into jobs.
type LocalIngestSweepRepository interface {
	ClaimPendingLocalIngestAssets(ctx context.Context, afterID int64, limit int) ([]PendingLocalIngestAsset, error)
	MarkLocalIngestRevision(ctx context.Context, assetID int64, mediaRevision int32) error
	RecordLocalIngestFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error
}

var _ LocalIngestSweepRepository = (*PGRepository)(nil)

// ClaimPendingLocalIngestAssets returns the next keyset page of active
// media_assets rows where local_ingest_revision < media_revision and retry
// backoff has elapsed, backed by the sparse partial index
// media_assets_local_ingest_pending_idx.
func (r *PGRepository) ClaimPendingLocalIngestAssets(ctx context.Context, afterID int64, limit int) ([]PendingLocalIngestAsset, error) {
	if r == nil || r.pool == nil {
		return nil, errors.New("ingest: nil pg pool")
	}
	if limit <= 0 {
		limit = defaultLocalIngestSweepBatchSize
	}
	rows, err := r.pool.Query(ctx, claimPendingLocalIngestAssetsSQL, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingLocalIngestAsset
	for rows.Next() {
		var (
			a        PendingLocalIngestAsset
			hintsRaw []byte
		)
		if err := rows.Scan(&a.AssetID, &a.LibraryID, &a.ItemID, &a.RelPath, &a.FileSize, &a.MtimeNS, &a.MediaRevision, &a.ProbeSource, &a.Attempts, &hintsRaw); err != nil {
			return nil, err
		}
		if len(hintsRaw) > 0 {
			if err := json.Unmarshal(hintsRaw, &a.Hints); err != nil {
				return nil, fmt.Errorf("ingest: decode local_ingest_hints for asset %d: %w", a.AssetID, err)
			}
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const markLocalIngestRevisionSQL = `
	UPDATE media_assets
	SET local_ingest_revision      = media_revision,
	    local_ingest_attempts      = 0,
	    local_ingest_next_retry_at = NULL,
	    local_ingest_hints         = NULL,
	    updated_at                 = now()
	WHERE id = $1
	  AND media_revision = $2::integer
	  AND local_ingest_revision < media_revision`

// MarkLocalIngestRevision completes local ingest for the current media revision
// and clears transient local_ingest_hints.
func (r *PGRepository) MarkLocalIngestRevision(ctx context.Context, assetID int64, mediaRevision int32) error {
	if r == nil || r.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, markLocalIngestRevisionSQL, assetID, mediaRevision)
	return err
}

// RecordLocalIngestFailure increments media_assets.local_ingest_attempts and
// schedules exponential retry backoff (stopping permanently at maxLocalIngestAttempts
// until a rescan bumps media_revision). Passing retryAfter == jobs.NoRetry (< 0)
// marks the revision permanently failed immediately without scheduling retries.
func (r *PGRepository) RecordLocalIngestFailure(ctx context.Context, assetID int64, mediaRevision int32, retryAfter time.Duration) error {
	if r == nil || r.pool == nil || assetID <= 0 || mediaRevision <= 0 {
		return nil
	}
	if retryAfter < 0 {
		_, err := r.pool.Exec(ctx, `
			UPDATE media_assets
			SET local_ingest_attempts      = $3::integer,
			    local_ingest_next_retry_at = NULL,
			    updated_at                 = now()
			WHERE id = $1
			  AND media_revision = $2::integer
			  AND local_ingest_revision < media_revision`,
			assetID, mediaRevision, maxLocalIngestAttempts,
		)
		return err
	}
	delaySec := retryAfter.Seconds()
	_, err := r.pool.Exec(ctx, `
		UPDATE media_assets
		SET local_ingest_attempts = local_ingest_attempts + 1,
		    local_ingest_next_retry_at = CASE
		        WHEN local_ingest_attempts + 1 >= $3::integer THEN NULL
		        ELSE now() + ($4::double precision * interval '1 second')
		    END,
		    updated_at = now()
		WHERE id = $1
		  AND media_revision = $2::integer
		  AND local_ingest_revision < media_revision`,
		assetID, mediaRevision, maxLocalIngestAttempts, delaySec,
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
	more = len(batch) >= s.cfg.BatchSize

	workers := min(s.cfg.Concurrency, len(batch))
	if workers <= 1 {
		nextAfterID = afterID
		for _, a := range batch {
			if ctx.Err() != nil {
				return processed, nextAfterID, true, ctx.Err()
			}
			if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
				return processed, nextAfterID, true, nil
			}
			if pErr := s.processOne(ctx, a); pErr == nil {
				processed++
			}
			nextAfterID = a.AssetID
		}
		return processed, nextAfterID, more, nil
	}

	attempted := make([]atomic.Bool, len(batch))
	var (
		nextIdx        atomic.Int64
		processedCount atomic.Int64
		interrupted    atomic.Bool
		wg             sync.WaitGroup
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					interrupted.Store(true)
					return
				}
				if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
					interrupted.Store(true)
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(batch) {
					return
				}
				attempted[idx].Store(true)
				if pErr := s.processOne(ctx, batch[idx]); pErr == nil {
					processedCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	processed = int(processedCount.Load())
	nextAfterID = afterID
	allAttempted := true
	for i := range batch {
		if !attempted[i].Load() {
			allAttempted = false
			break
		}
		nextAfterID = batch[i].AssetID
	}
	if !allAttempted || interrupted.Load() {
		more = true
	}
	if ctx.Err() != nil {
		return processed, nextAfterID, true, ctx.Err()
	}
	return processed, nextAfterID, more, nil
}

func (s *AssetLocalIngestSweeper) processOne(ctx context.Context, asset PendingLocalIngestAsset) error {
	var alreadyMarked bool
	procCtx := WithLocalIngestMarkedFlag(ctx, &alreadyMarked)
	if err := s.cfg.Process(procCtx, asset); err != nil {
		if ctx.Err() == nil {
			delay := localIngestRetryDelay(asset.Attempts + 1)
			if errors.Is(err, jobs.ErrPermanent) {
				delay = jobs.NoRetry
			}
			if rErr := s.repo.RecordLocalIngestFailure(ctx, asset.AssetID, asset.MediaRevision, delay); rErr != nil && s.cfg.Logger != nil {
				s.cfg.Logger.Warn("local ingest sweep record failure error",
					"asset_id", asset.AssetID,
					"err", rErr,
				)
			}
			if s.cfg.Logger != nil {
				s.cfg.Logger.Warn("local ingest sweep asset failed",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"attempt", asset.Attempts+1,
					"retry_after", delay,
					"err", err,
				)
			}
		}
		return err
	}
	if alreadyMarked {
		return nil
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
