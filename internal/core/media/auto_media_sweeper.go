package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultAutoMediaBatchSize       = 64
	defaultAutoPosterConcurrency    = 2
	defaultAutoPreviewConcurrency   = 1
	defaultAutoMediaFallbackDelay   = 30 * time.Second
	defaultAutoMediaPressureBackoff = 500 * time.Millisecond
	defaultAutoPosterJobTimeout     = 30 * time.Second
	defaultAutoPreviewJobTimeout    = 2 * time.Minute
)

var autoMediaRetryBackoffs = [...]time.Duration{
	1 * time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	60 * time.Minute,
}

func autoMediaRetryDelay(attempt int) time.Duration {
	if attempt <= 0 || attempt >= maxAutoMediaAttempts {
		return 0
	}
	idx := attempt - 1
	if idx >= len(autoMediaRetryBackoffs) {
		idx = len(autoMediaRetryBackoffs) - 1
	}
	return autoMediaRetryBackoffs[idx]
}

// GeneratedArtworkWriter abstracts metadata.Service's non-locking fallback
// artwork persistence so internal/core/media stays decoupled from core/metadata.
type GeneratedArtworkWriter interface {
	StoreGeneratedArtwork(ctx context.Context, data []byte) (string, error)
	NeedsGeneratedArtwork(ctx context.Context, itemID int64, allowReplaceAuto bool) (bool, error)
	BindGeneratedArtworkBlob(ctx context.Context, itemID int64, blobKey string, allowReplaceAuto bool) (bool, error)
}

// AutoMediaSweeperConfig configures background fallback frame-poster capture
// and multi-segment hover preview clip generation.
type AutoMediaSweeperConfig struct {
	BatchSize          int
	PosterConcurrency  int
	PreviewConcurrency int
	FallbackInterval   time.Duration
	WaitForScrape      bool
	PlaybackPressure   func() bool
	BGPool             *gpupool.Pool
	RangeProxy         *LoopbackRangeProxy
	DerivedBlobs       blob.Store
	Artwork            GeneratedArtworkWriter
	TargetResolver     LibraryTargetResolver
	Catalog            *catalog.Service
	Notifier           catalog.CatalogNotifier
	Logger             *slog.Logger

	// Optional test hooks overriding Rust worker calls in unit tests.
	CapturePosterFn    func(ctx context.Context, backend storage.Backend, asset PendingAutoMediaAsset) ([]byte, error)
	BuildPreviewClipFn func(ctx context.Context, backend storage.Backend, asset PendingAutoMediaAsset) ([]byte, error)
}

// AutoMediaSweeper drains probed video assets in libraries with
// auto_poster_enabled or auto_preview_enabled. Fast single-frame posters run
// ahead of heavier H.264 preview clips, and both yield immediately whenever
// live playback pressure is active.
type AutoMediaSweeper struct {
	repo   AutoMediaSweepRepository
	cfg    AutoMediaSweeperConfig
	wakeCh chan struct{}

	mu      sync.Mutex
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

// NewAutoMediaSweeper constructs an AutoMediaSweeper.
func NewAutoMediaSweeper(repo AutoMediaSweepRepository, cfg AutoMediaSweeperConfig) *AutoMediaSweeper {
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultAutoMediaBatchSize
	}
	if cfg.PosterConcurrency <= 0 {
		cfg.PosterConcurrency = defaultAutoPosterConcurrency
	}
	if cfg.PreviewConcurrency <= 0 {
		cfg.PreviewConcurrency = defaultAutoPreviewConcurrency
	}
	if cfg.FallbackInterval <= 0 {
		cfg.FallbackInterval = defaultAutoMediaFallbackDelay
	}
	return &AutoMediaSweeper{
		repo:   repo,
		cfg:    cfg,
		wakeCh: make(chan struct{}, 1),
	}
}

// Wake schedules an immediate sweep pass.
func (s *AutoMediaSweeper) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Start launches the background sweep goroutine until ctx is canceled or Stop is called.
func (s *AutoMediaSweeper) Start(ctx context.Context) {
	if s == nil || s.repo == nil {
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

	go func() {
		defer s.wg.Done()
		s.loop(runCtx)
	}()
}

// Stop halts the sweeper and waits for in-flight background work to unwind.
func (s *AutoMediaSweeper) Stop() {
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

// BackfillLibrary resets auto-poster and/or auto-preview state for libraryID
// and wakes the sweeper immediately.
func (s *AutoMediaSweeper) BackfillLibrary(ctx context.Context, libraryID int64, posters, previews, force bool) (int, int, error) {
	if s == nil || s.repo == nil {
		return 0, 0, errors.New("media: auto media sweeper unavailable")
	}
	pReset, vReset, err := s.repo.ResetLibraryAutoMedia(ctx, libraryID, posters, previews, force)
	if err != nil {
		return 0, 0, err
	}
	if pReset > 0 || vReset > 0 {
		s.Wake()
	}
	return pReset, vReset, nil
}

func (s *AutoMediaSweeper) loop(ctx context.Context) {
	timer := time.NewTimer(s.cfg.FallbackInterval)
	defer timer.Stop()

	// Run one initial pass shortly after startup so persisted pending work drains.
	s.drainOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wakeCh:
			s.drainOnce(ctx)
			resetSweepTimer(timer, s.cfg.FallbackInterval)
		case <-timer.C:
			s.drainOnce(ctx)
			timer.Reset(s.cfg.FallbackInterval)
		}
	}
}

func resetSweepTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

func (s *AutoMediaSweeper) waitForPlaybackIdle(ctx context.Context) bool {
	if s.cfg.PlaybackPressure == nil {
		return ctx.Err() == nil
	}
	for s.cfg.PlaybackPressure() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(defaultAutoMediaPressureBackoff):
		}
	}
	return ctx.Err() == nil
}

// drainOnce runs fast fallback posters first, then background preview clips.
func (s *AutoMediaSweeper) drainOnce(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	if s.cfg.Artwork != nil && (s.cfg.CapturePosterFn != nil || (s.cfg.BGPool != nil && s.cfg.BGPool.Enabled())) {
		s.drainPosters(ctx)
	}
	if s.cfg.DerivedBlobs != nil && (s.cfg.BuildPreviewClipFn != nil || (s.cfg.BGPool != nil && s.cfg.BGPool.Enabled())) {
		s.drainPreviews(ctx)
	}
}

func (s *AutoMediaSweeper) drainPosters(ctx context.Context) {
	var afterID int64
	for {
		if !s.waitForPlaybackIdle(ctx) {
			return
		}
		batch, err := s.repo.ClaimPendingAutoPosterAssets(ctx, afterID, s.cfg.BatchSize, s.cfg.WaitForScrape)
		if err != nil {
			if ctx.Err() == nil && s.cfg.Logger != nil {
				s.cfg.Logger.Warn("auto poster sweep claim failed", "err", err)
			}
			return
		}
		if len(batch) == 0 {
			return
		}
		afterID = batch[len(batch)-1].AssetID
		s.runBatch(ctx, batch, s.cfg.PosterConcurrency, s.processPosterAsset)
	}
}

func (s *AutoMediaSweeper) drainPreviews(ctx context.Context) {
	var afterID int64
	for {
		if !s.waitForPlaybackIdle(ctx) {
			return
		}
		batch, err := s.repo.ClaimPendingAutoPreviewAssets(ctx, afterID, s.cfg.BatchSize)
		if err != nil {
			if ctx.Err() == nil && s.cfg.Logger != nil {
				s.cfg.Logger.Warn("auto preview sweep claim failed", "err", err)
			}
			return
		}
		if len(batch) == 0 {
			return
		}
		afterID = batch[len(batch)-1].AssetID
		s.runBatch(ctx, batch, s.cfg.PreviewConcurrency, func(itemCtx context.Context, asset PendingAutoMediaAsset) {
			// If new media arrived while encoding previews, drain fast posters first.
			if s.cfg.Artwork != nil {
				select {
				case <-s.wakeCh:
					s.drainPosters(itemCtx)
				default:
				}
			}
			s.processPreviewAsset(itemCtx, asset)
		})
	}
}

func (s *AutoMediaSweeper) runBatch(
	ctx context.Context,
	batch []PendingAutoMediaAsset,
	concurrency int,
	fn func(context.Context, PendingAutoMediaAsset),
) {
	if concurrency <= 1 || len(batch) == 1 {
		for _, asset := range batch {
			if !s.waitForPlaybackIdle(ctx) {
				return
			}
			fn(ctx, asset)
		}
		return
	}
	var idx atomic.Int64
	var wg sync.WaitGroup
	workers := min(concurrency, len(batch))
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if !s.waitForPlaybackIdle(ctx) {
					return
				}
				i := int(idx.Add(1) - 1)
				if i >= len(batch) {
					return
				}
				fn(ctx, batch[i])
			}
		}()
	}
	wg.Wait()
}

func isPermanentAutoMediaError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, jobs.ErrPermanent) {
		return true
	}
	var jobErr gpupool.JobError
	if errors.As(err, &jobErr) {
		switch jobErr.Code {
		case "invalid_stream", "unsupported", "output_too_large":
			return true
		}
	}
	return false
}

func (s *AutoMediaSweeper) processPosterAsset(ctx context.Context, asset PendingAutoMediaAsset) {
	if !asset.HasVideoStream || asset.ItemID <= 0 || s.cfg.Artwork == nil {
		_ = s.repo.MarkAutoPosterRevision(ctx, asset.AssetID, asset.MediaRevision)
		return
	}

	itemNeeds, err := s.cfg.Artwork.NeedsGeneratedArtwork(ctx, asset.ItemID, true)
	if err != nil {
		s.recordPosterErr(ctx, asset, err)
		return
	}
	parentNeeds := false
	seriesNeeds := false
	if asset.ItemKind == string(catalog.KindEpisode) {
		if asset.ParentID > 0 {
			if n, nerr := s.cfg.Artwork.NeedsGeneratedArtwork(ctx, asset.ParentID, false); nerr == nil && n {
				parentNeeds = true
			}
		}
		if asset.SeriesID > 0 && asset.SeriesID != asset.ParentID {
			if n, nerr := s.cfg.Artwork.NeedsGeneratedArtwork(ctx, asset.SeriesID, false); nerr == nil && n {
				seriesNeeds = true
			}
		}
	}
	if !itemNeeds && !parentNeeds && !seriesNeeds {
		_ = s.repo.MarkAutoPosterRevision(ctx, asset.AssetID, asset.MediaRevision)
		return
	}

	backend, err := s.resolveBackend(ctx, asset.LibraryID)
	if err != nil {
		s.recordPosterErr(ctx, asset, err)
		return
	}

	jobCtx, cancel := context.WithTimeout(ctx, defaultAutoPosterJobTimeout)
	if asset.FileSize > 0 {
		jobCtx = storage.WithKnownSize(jobCtx, asset.FileSize)
	}
	var jpegBytes []byte
	if s.cfg.CapturePosterFn != nil {
		jpegBytes, err = s.cfg.CapturePosterFn(jobCtx, backend, asset)
	} else {
		jpegBytes, _, err = RunCapturePoster(
			jobCtx,
			s.cfg.BGPool,
			s.cfg.RangeProxy,
			backend,
			asset.RelPath,
			asset.DurationMS,
			DefaultRustPosterMaxWidth,
			DefaultRustPosterQuality,
		)
	}
	cancel()
	if err != nil {
		s.recordPosterErr(ctx, asset, err)
		return
	}
	if len(jpegBytes) == 0 {
		s.recordPosterErr(ctx, asset, jobs.PermanentError(errors.New("auto poster: empty jpeg output")))
		return
	}

	blobKey, err := s.cfg.Artwork.StoreGeneratedArtwork(ctx, jpegBytes)
	if err != nil {
		s.recordPosterErr(ctx, asset, err)
		return
	}
	if itemNeeds {
		if _, err := s.cfg.Artwork.BindGeneratedArtworkBlob(ctx, asset.ItemID, blobKey, true); err != nil {
			s.recordPosterErr(ctx, asset, err)
			return
		}
	}
	if parentNeeds {
		_, _ = s.cfg.Artwork.BindGeneratedArtworkBlob(ctx, asset.ParentID, blobKey, false)
	}
	if seriesNeeds {
		_, _ = s.cfg.Artwork.BindGeneratedArtworkBlob(ctx, asset.SeriesID, blobKey, false)
	}
	_ = s.repo.MarkAutoPosterRevision(ctx, asset.AssetID, asset.MediaRevision)
}

func (s *AutoMediaSweeper) processPreviewAsset(ctx context.Context, asset PendingAutoMediaAsset) {
	if !asset.HasVideoStream || asset.ItemID <= 0 || s.cfg.DerivedBlobs == nil {
		_ = s.repo.MarkAutoPreviewRevision(ctx, asset.AssetID, asset.MediaRevision)
		return
	}

	hasCurated, _, _, err := s.repo.ItemBackgroundPreviewState(ctx, asset.ItemID)
	if err != nil {
		s.recordPreviewErr(ctx, asset, err)
		return
	}
	itemNeeds := !hasCurated
	seriesNeeds := false
	if asset.ItemKind == string(catalog.KindEpisode) && asset.SeriesID > 0 {
		sCurated, sGen, _, serr := s.repo.ItemBackgroundPreviewState(ctx, asset.SeriesID)
		if serr == nil && !sCurated && !sGen {
			seriesNeeds = true
		}
	}
	if !itemNeeds && !seriesNeeds {
		_ = s.repo.MarkAutoPreviewRevision(ctx, asset.AssetID, asset.MediaRevision)
		return
	}

	backend, err := s.resolveBackend(ctx, asset.LibraryID)
	if err != nil {
		s.recordPreviewErr(ctx, asset, err)
		return
	}

	jobCtx, cancel := context.WithTimeout(ctx, defaultAutoPreviewJobTimeout)
	if asset.FileSize > 0 {
		jobCtx = storage.WithKnownSize(jobCtx, asset.FileSize)
	}
	var mp4Bytes []byte
	if s.cfg.BuildPreviewClipFn != nil {
		mp4Bytes, err = s.cfg.BuildPreviewClipFn(jobCtx, backend, asset)
	} else {
		mp4Bytes, _, err = RunBuildPreviewClip(
			jobCtx,
			s.cfg.BGPool,
			s.cfg.RangeProxy,
			backend,
			asset.RelPath,
			asset.DurationMS,
			DefaultRustPreviewMaxWidth,
			DefaultRustPreviewFPS,
			DefaultRustPreviewCRF,
			DefaultRustPreviewMaxBytes,
		)
	}
	cancel()
	if err != nil {
		s.recordPreviewErr(ctx, asset, err)
		return
	}
	if len(mp4Bytes) == 0 {
		s.recordPreviewErr(ctx, asset, jobs.PermanentError(errors.New("auto preview: empty mp4 output")))
		return
	}

	blobKey, _, err := s.cfg.DerivedBlobs.Put(ctx, bytes.NewReader(mp4Bytes))
	if err != nil {
		s.recordPreviewErr(ctx, asset, err)
		return
	}

	var changedItems []int64
	if itemNeeds {
		updated, uerr := s.repo.UpsertGeneratedStagePreview(
			ctx, asset.LibraryID, asset.ItemID, blobKey, int64(len(mp4Bytes)), asset.MediaRevision, false,
		)
		if uerr != nil {
			s.recordPreviewErr(ctx, asset, uerr)
			return
		}
		if updated {
			changedItems = append(changedItems, asset.ItemID)
		}
	}
	if seriesNeeds {
		if updated, uerr := s.repo.UpsertGeneratedStagePreview(
			ctx, asset.LibraryID, asset.SeriesID, blobKey, int64(len(mp4Bytes)), asset.MediaRevision, true,
		); uerr == nil && updated {
			changedItems = append(changedItems, asset.SeriesID)
		}
	}
	if len(changedItems) > 0 {
		if s.cfg.Notifier != nil {
			s.cfg.Notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
				LibraryID: asset.LibraryID,
				ItemIDs:   changedItems,
				AssetOnly: true,
				Reason:    "stage_previews",
			})
		} else if s.cfg.Catalog != nil {
			s.cfg.Catalog.RefreshAssetItems(asset.LibraryID, changedItems)
		}
	}
	_ = s.repo.MarkAutoPreviewRevision(ctx, asset.AssetID, asset.MediaRevision)
}

func (s *AutoMediaSweeper) resolveBackend(ctx context.Context, libraryID int64) (storage.Backend, error) {
	if s.cfg.TargetResolver == nil {
		return nil, errors.New("media: nil target resolver")
	}
	target, err := s.cfg.TargetResolver(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if target.Backend == nil {
		return nil, fmt.Errorf("media: nil storage backend for library %d", libraryID)
	}
	return target.Backend, nil
}

func (s *AutoMediaSweeper) recordPosterErr(ctx context.Context, asset PendingAutoMediaAsset, err error) {
	if ctx.Err() != nil {
		return
	}
	if s.cfg.Logger != nil {
		s.cfg.Logger.Warn("auto poster capture failed",
			"asset_id", asset.AssetID,
			"item_id", asset.ItemID,
			"rel_path", asset.RelPath,
			"attempt", asset.Attempts+1,
			"err", err,
		)
	}
	delay := autoMediaRetryDelay(asset.Attempts + 1)
	if isPermanentAutoMediaError(err) {
		delay = jobs.NoRetry
	}
	_ = s.repo.RecordAutoPosterFailure(ctx, asset.AssetID, asset.MediaRevision, delay)
}

func (s *AutoMediaSweeper) recordPreviewErr(ctx context.Context, asset PendingAutoMediaAsset, err error) {
	if ctx.Err() != nil {
		return
	}
	if s.cfg.Logger != nil {
		s.cfg.Logger.Warn("auto preview clip build failed",
			"asset_id", asset.AssetID,
			"item_id", asset.ItemID,
			"rel_path", asset.RelPath,
			"attempt", asset.Attempts+1,
			"err", err,
		)
	}
	delay := autoMediaRetryDelay(asset.Attempts + 1)
	if isPermanentAutoMediaError(err) {
		delay = jobs.NoRetry
	}
	_ = s.repo.RecordAutoPreviewFailure(ctx, asset.AssetID, asset.MediaRevision, delay)
}
