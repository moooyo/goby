package metadata

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultMetadataScrapeBatchSize     = 64
	defaultMetadataScrapeConcurrency   = 2
	defaultMetadataScrapeFallbackDelay = 30 * time.Second
	defaultMetadataScrapePressureDelay = 250 * time.Millisecond
	// maxMetadataScrapeAttempts must match the literal `< 5` predicate in
	// catalog_items_metadata_scrape_pending_idx (0001_baseline.sql) and
	// claimPendingMetadataScrapeItemsSQL so PostgreSQL generic plans use the partial index.
	maxMetadataScrapeAttempts = 5
)

// Compile-time check that maxMetadataScrapeAttempts stays locked to the partial index literal 5.
const _ = uint(5-maxMetadataScrapeAttempts) + uint(maxMetadataScrapeAttempts-5)

const claimPendingMetadataScrapeItemsSQL = `
	SELECT
		ci.id,
		ci.library_id,
		ci.kind,
		ci.title,
		COALESCE(ps.title, ''),
		COALESCE(ci.release_year, 0),
		COALESCE(co.group_num, 0),
		COALESCE(co.item_num, 0),
		ci.metadata_scrape_attempts
	FROM catalog_items ci
	LEFT JOIN LATERAL (
		SELECT series_id, group_num, item_num
		FROM catalog_orderings
		WHERE item_id = ci.id
		ORDER BY (scheme = 'aired') DESC, scheme ASC
		LIMIT 1
	) co ON ci.kind IN ('season', 'episode')
	LEFT JOIN catalog_items ps
	  ON ps.id = co.series_id
	 AND ps.deleted_at IS NULL
	WHERE ci.deleted_at IS NULL
	  AND ci.metadata_scrape_pending
	  AND ci.metadata_scrape_attempts < 5
	  AND (ci.metadata_scrape_next_retry_at IS NULL OR ci.metadata_scrape_next_retry_at <= now())
	  AND ci.id > $1
	ORDER BY ci.id ASC
	LIMIT $2`

var metadataScrapeRetryBackoffs = [...]time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

func metadataScrapeRetryDelay(attempt int) time.Duration {
	if attempt <= 0 || attempt >= maxMetadataScrapeAttempts {
		return 0
	}
	idx := attempt - 1
	if idx >= len(metadataScrapeRetryBackoffs) {
		idx = len(metadataScrapeRetryBackoffs) - 1
	}
	return metadataScrapeRetryBackoffs[idx]
}

// PendingMetadataScrapeItem describes one catalog_items row flagged with
// metadata_scrape_pending = true awaiting background online metadata scraping.
type PendingMetadataScrapeItem struct {
	ItemID        int64
	LibraryID     int64
	Kind          string
	Title         string
	SeriesTitle   string
	ReleaseYear   int
	SeasonNumber  int
	EpisodeNumber int
	Attempts      int
}

// BuildScrapeRequest constructs a ScrapeRequest from a claimed pending catalog item.
func BuildScrapeRequest(item PendingMetadataScrapeItem, language string) ScrapeRequest {
	kind := strings.ToLower(strings.TrimSpace(item.Kind))
	req := ScrapeRequest{
		ItemID:      item.ItemID,
		Kind:        kind,
		Title:       item.Title,
		ReleaseYear: item.ReleaseYear,
		Language:    language,
	}
	switch kind {
	case "season":
		if item.SeriesTitle != "" {
			req.Title = item.SeriesTitle
		}
		req.SeasonNumber = item.SeasonNumber
	case "episode":
		if item.SeriesTitle != "" {
			req.Title = item.SeriesTitle
		}
		req.SeasonNumber = item.SeasonNumber
		req.EpisodeNumber = item.EpisodeNumber
	}
	return req
}

// MetadataScrapeSweepRepository claims, completes, and backs off pending
// catalog_items rows using sparse metadata_scrape_pending columns instead of
// inserting per-item rows into the durable jobs table.
type MetadataScrapeSweepRepository interface {
	ClaimPendingMetadataScrapeItems(ctx context.Context, afterID int64, limit int) ([]PendingMetadataScrapeItem, error)
	MarkMetadataScrapeDone(ctx context.Context, itemID int64) error
	RecordMetadataScrapeFailure(ctx context.Context, itemID int64, retryAfter time.Duration) error
}

var _ MetadataScrapeSweepRepository = (*PGRepository)(nil)

// ClaimPendingMetadataScrapeItems returns the next keyset page of active
// catalog_items rows with metadata_scrape_pending = true whose retry backoff
// has elapsed, backed by catalog_items_metadata_scrape_pending_idx.
func (r *PGRepository) ClaimPendingMetadataScrapeItems(ctx context.Context, afterID int64, limit int) ([]PendingMetadataScrapeItem, error) {
	if err := r.ensurePool(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultMetadataScrapeBatchSize
	}
	rows, err := r.pool.Query(ctx, claimPendingMetadataScrapeItemsSQL, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []PendingMetadataScrapeItem
	for rows.Next() {
		var item PendingMetadataScrapeItem
		if err := rows.Scan(
			&item.ItemID,
			&item.LibraryID,
			&item.Kind,
			&item.Title,
			&item.SeriesTitle,
			&item.ReleaseYear,
			&item.SeasonNumber,
			&item.EpisodeNumber,
			&item.Attempts,
		); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

const markMetadataScrapeDoneSQL = `
	UPDATE catalog_items
	SET metadata_scrape_pending       = FALSE,
	    metadata_scrape_attempts      = 0,
	    metadata_scrape_next_retry_at = NULL,
	    updated_at                    = now()
	WHERE id = $1
	  AND metadata_scrape_pending`

// MarkMetadataScrapeDone clears metadata_scrape_pending so itemID leaves
// catalog_items_metadata_scrape_pending_idx.
func (r *PGRepository) MarkMetadataScrapeDone(ctx context.Context, itemID int64) error {
	if r == nil || r.pool == nil || itemID <= 0 {
		return nil
	}
	_, err := r.pool.Exec(ctx, markMetadataScrapeDoneSQL, itemID)
	return err
}

// RecordMetadataScrapeFailure increments metadata_scrape_attempts and schedules
// exponential backoff (stopping permanently at maxMetadataScrapeAttempts).
func (r *PGRepository) RecordMetadataScrapeFailure(ctx context.Context, itemID int64, retryAfter time.Duration) error {
	if r == nil || r.pool == nil || itemID <= 0 {
		return nil
	}
	delaySec := retryAfter.Seconds()
	if delaySec < 0 {
		delaySec = 0
	}
	_, err := r.pool.Exec(ctx, `
		UPDATE catalog_items
		SET metadata_scrape_attempts = metadata_scrape_attempts + 1,
		    metadata_scrape_next_retry_at = CASE
		        WHEN metadata_scrape_attempts + 1 >= $2::integer THEN NULL
		        ELSE now() + ($3::double precision * interval '1 second')
		    END,
		    updated_at = now()
		WHERE id = $1
		  AND metadata_scrape_pending`,
		itemID, maxMetadataScrapeAttempts, delaySec,
	)
	return err
}

// MetadataScrapeSweeperConfig configures the sparse-column metadata scrape sweeper.
type MetadataScrapeSweeperConfig struct {
	BatchSize        int
	Concurrency      int
	FallbackInterval time.Duration
	PlaybackPressure func() bool
	Process          func(ctx context.Context, item PendingMetadataScrapeItem) error
	Logger           *slog.Logger
}

// MetadataScrapeSweeper drains catalog_items rows marked metadata_scrape_pending
// in bounded keyset batches instead of flooding the durable jobs table with
// per-item KindMetadataScrape rows during initial library scans.
type MetadataScrapeSweeper struct {
	repo   MetadataScrapeSweepRepository
	cfg    MetadataScrapeSweeperConfig
	wakeCh chan struct{}

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

// NewMetadataScrapeSweeper constructs a MetadataScrapeSweeper.
func NewMetadataScrapeSweeper(repo MetadataScrapeSweepRepository, cfg MetadataScrapeSweeperConfig) *MetadataScrapeSweeper {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultMetadataScrapeBatchSize
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = defaultMetadataScrapeConcurrency
	}
	if cfg.FallbackInterval <= 0 {
		cfg.FallbackInterval = defaultMetadataScrapeFallbackDelay
	}
	return &MetadataScrapeSweeper{
		repo:   repo,
		cfg:    cfg,
		wakeCh: make(chan struct{}, 1),
	}
}

// Wake triggers an immediate keyset sweep pass.
func (s *MetadataScrapeSweeper) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the background metadata scrape sweeper goroutine.
func (s *MetadataScrapeSweeper) Start(ctx context.Context) {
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

// Stop stops the sweeper and waits for in-flight scrapes to finish.
func (s *MetadataScrapeSweeper) Stop() {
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

// metadataScrapeStage orders a keyset batch by container hierarchy so parent
// series/album external IDs are persisted before child seasons, and seasons
// before leaves (episodes/movies/tracks).
func metadataScrapeStage(kind string) int {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "series", "album":
		return 0
	case "season":
		return 1
	default:
		return 2
	}
}

// SweepOnce executes one bounded keyset batch sweep, staged by container
// hierarchy (series/album -> season -> leaves), and returns the number of
// items scraped, the safe next cursor ID, and whether more pending items remain.
func (s *MetadataScrapeSweeper) SweepOnce(ctx context.Context, afterID int64) (processed int, nextAfterID int64, more bool, err error) {
	if s == nil || s.repo == nil || s.cfg.Process == nil {
		return 0, 0, false, nil
	}
	if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
		return 0, afterID, true, nil
	}
	batch, err := s.repo.ClaimPendingMetadataScrapeItems(ctx, afterID, s.cfg.BatchSize)
	if err != nil {
		return 0, afterID, false, err
	}
	if len(batch) == 0 {
		return 0, 0, false, nil
	}
	more = len(batch) >= s.cfg.BatchSize

	var stages [3][]int
	for i := range batch {
		st := metadataScrapeStage(batch[i].Kind)
		stages[st] = append(stages[st], i)
	}

	attempted := make([]atomic.Bool, len(batch))
	var (
		processedCount atomic.Int64
		interrupted    atomic.Bool
		stopErr        atomic.Pointer[error]
	)
	recordStopErr := func(pErr error) {
		e := pErr
		stopErr.CompareAndSwap(nil, &e)
		interrupted.Store(true)
	}

	for _, stage := range stages {
		if len(stage) == 0 {
			continue
		}
		if interrupted.Load() || ctx.Err() != nil || (s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure()) {
			interrupted.Store(true)
			break
		}
		workers := min(s.cfg.Concurrency, len(stage))
		if workers <= 1 {
			for _, origIdx := range stage {
				if interrupted.Load() || ctx.Err() != nil || (s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure()) {
					interrupted.Store(true)
					break
				}
				pErr := s.processOne(ctx, batch[origIdx])
				if !errors.Is(pErr, ErrProviderCircuitOpen) {
					attempted[origIdx].Store(true)
				}
				if pErr == nil {
					processedCount.Add(1)
				} else if errors.Is(pErr, ErrProviderAuth) || errors.Is(pErr, ErrProviderCircuitOpen) {
					recordStopErr(pErr)
					break
				}
			}
			if interrupted.Load() {
				break
			}
			continue
		}

		var (
			nextIdx atomic.Int64
			wg      sync.WaitGroup
		)
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					if interrupted.Load() || ctx.Err() != nil {
						interrupted.Store(true)
						return
					}
					if s.cfg.PlaybackPressure != nil && s.cfg.PlaybackPressure() {
						interrupted.Store(true)
						return
					}
					si := int(nextIdx.Add(1) - 1)
					if si >= len(stage) {
						return
					}
					origIdx := stage[si]
					pErr := s.processOne(ctx, batch[origIdx])
					if !errors.Is(pErr, ErrProviderCircuitOpen) {
						attempted[origIdx].Store(true)
					}
					if pErr == nil {
						processedCount.Add(1)
					} else if errors.Is(pErr, ErrProviderAuth) || errors.Is(pErr, ErrProviderCircuitOpen) {
						recordStopErr(pErr)
						return
					}
				}
			}()
		}
		wg.Wait()
		if interrupted.Load() {
			break
		}
	}

	processed = int(processedCount.Load())
	nextAfterID = afterID
	allAttempted := true
	for i := range batch {
		if !attempted[i].Load() {
			allAttempted = false
			break
		}
		nextAfterID = batch[i].ItemID
	}
	if !allAttempted || interrupted.Load() {
		more = true
	}
	if ctx.Err() != nil {
		return processed, nextAfterID, true, ctx.Err()
	}
	if sp := stopErr.Load(); sp != nil {
		return processed, nextAfterID, true, *sp
	}
	return processed, nextAfterID, more, nil
}

func (s *MetadataScrapeSweeper) processOne(ctx context.Context, item PendingMetadataScrapeItem) error {
	err := s.cfg.Process(ctx, item)
	if err == nil {
		// Successful Process calls (Service.RunScraper -> UpdateFromProvider) already
		// clear metadata_scrape_pending in their single coalesced catalog_items UPDATE.
		return nil
	}
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidScrapeTarget) {
		return s.repo.MarkMetadataScrapeDone(ctx, item.ItemID)
	}
	if errors.Is(err, ErrProviderCircuitOpen) {
		return err
	}
	if ctx.Err() == nil {
		delay := metadataScrapeRetryDelay(item.Attempts + 1)
		if rErr := s.repo.RecordMetadataScrapeFailure(ctx, item.ItemID, delay); rErr != nil && s.cfg.Logger != nil {
			s.cfg.Logger.Warn("metadata scrape sweep record failure error",
				"item_id", item.ItemID,
				"err", rErr,
			)
		}
		if s.cfg.Logger != nil {
			s.cfg.Logger.Warn("metadata scrape sweep item failed",
				"item_id", item.ItemID,
				"kind", item.Kind,
				"attempt", item.Attempts+1,
				"retry_after", delay,
				"err", err,
			)
		}
	}
	return err
}

func (s *MetadataScrapeSweeper) run(ctx context.Context) {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.FallbackInterval)
	defer ticker.Stop()

	// Kick off an initial startup sweep so pending items from interrupted scans resume.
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
				timer := time.NewTimer(defaultMetadataScrapePressureDelay)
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
					s.cfg.Logger.Warn("metadata scrape sweep batch failed", "err", err)
				}
				break
			}
			if !more {
				afterID = 0
				if processed == 0 {
					break
				}
				if _, _, stillMore, _ := s.SweepOnce(ctx, 0); !stillMore {
					break
				}
				continue
			}
			afterID = nextID
		}
	}
}
