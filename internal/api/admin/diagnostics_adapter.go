package adminapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
)

const (
	priorityReprobeAsset   int16 = 60
	priorityReprobeLibrary int16 = 70
	priorityRescrapeItem   int16 = 60
)

// DiagnosticsStore abstracts catalog diagnostics queries and reprobe/rescrape
// mutations. Satisfied by *diagnostics.DiagnosticsStore.
type DiagnosticsStore interface {
	QueryMediaDiagnostics(ctx context.Context, filter diagnostics.MediaDiagnosticsFilter) (diagnostics.MediaDiagnosticsReport, error)
	GetAssetAnalysisTarget(ctx context.Context, assetID int64) (diagnostics.AssetReprobeTarget, error)
	ResetAssetProbePending(ctx context.Context, assetID int64) (diagnostics.AssetReprobeTarget, error)
	ResetLibraryProbesPending(ctx context.Context, libraryID int64, scope string, limit int) ([]diagnostics.AssetReprobeTarget, error)
	GetItemRescrapeTarget(ctx context.Context, itemID int64) (diagnostics.ItemRescrapeTarget, error)
}

// CursorResetDiagnosticsStore is an optional extension of DiagnosticsStore
// supporting keyset cursor pagination via afterAssetID. Satisfied by
// *diagnostics.DiagnosticsStore.
type CursorResetDiagnosticsStore interface {
	ResetLibraryProbesPendingAfter(ctx context.Context, libraryID int64, scope string, afterAssetID int64, limit int) ([]diagnostics.AssetReprobeTarget, error)
}

type mediaDiagnosticsAdminAdapter struct {
	store           DiagnosticsStore
	jobsRunner      *jobs.Runner
	invalidateAsset func(int64)
	notifier        catalog.CatalogNotifier
}

var (
	_ MediaDiagnosticsAdmin         = (*mediaDiagnosticsAdminAdapter)(nil)
	_ CursorReprobeDiagnosticsAdmin = (*mediaDiagnosticsAdminAdapter)(nil)
	_ CursorResetDiagnosticsStore   = (*diagnostics.DiagnosticsStore)(nil)
)

// NewMediaDiagnosticsAdmin constructs a MediaDiagnosticsAdmin backed by store,
// job runner, an optional asset cache invalidation callback, and catalog notifier.
// Returns nil when store is nil.
func NewMediaDiagnosticsAdmin(
	store DiagnosticsStore,
	jobsRunner *jobs.Runner,
	invalidateAsset func(int64),
	notifier catalog.CatalogNotifier,
) MediaDiagnosticsAdmin {
	if store == nil {
		return nil
	}
	return &mediaDiagnosticsAdminAdapter{
		store:           store,
		jobsRunner:      jobsRunner,
		invalidateAsset: invalidateAsset,
		notifier:        notifier,
	}
}

func (a *mediaDiagnosticsAdminAdapter) QueryMediaDiagnostics(
	ctx context.Context,
	filter MediaDiagnosticsFilter,
) (MediaDiagnosticsReport, error) {
	rep, err := a.store.QueryMediaDiagnostics(ctx, filter)
	if err != nil {
		return MediaDiagnosticsReport{}, mapDiagnosticsError(err)
	}
	if rep.Items == nil {
		rep.Items = []MediaDiagnosticEntry{}
	}
	for i := range rep.Items {
		if rep.Items[i].Issues == nil {
			rep.Items[i].Issues = []string{}
		}
	}
	if rep.Duplicates == nil {
		rep.Duplicates = []MediaDuplicateGroup{}
	}
	for i := range rep.Duplicates {
		if rep.Duplicates[i].Items == nil {
			rep.Duplicates[i].Items = []MediaDuplicateItem{}
		}
	}
	return rep, nil
}

func (a *mediaDiagnosticsAdminAdapter) AnalyzeAsset(ctx context.Context, assetID int64) (AssetJobEnqueueResponse, error) {
	if a.jobsRunner == nil {
		return AssetJobEnqueueResponse{}, httpedge.ServiceUnavailable("media analysis unavailable")
	}
	target, err := a.store.GetAssetAnalysisTarget(ctx, assetID)
	if err != nil {
		return AssetJobEnqueueResponse{}, mapDiagnosticsError(err)
	}
	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMediaAnalysis,
		ResourceKey: fmt.Sprintf("asset:%d:revision:%d", target.AssetID, target.MediaRevision),
		Payload:     media.AnalysisPayload{AssetID: target.AssetID, MediaRevision: target.MediaRevision},
	})
	if err != nil {
		return AssetJobEnqueueResponse{}, fmt.Errorf("diagnostics: enqueue analysis for asset %d: %w", assetID, err)
	}
	return AssetJobEnqueueResponse{
		AssetID: target.AssetID, LibraryID: target.LibraryID, RelPath: target.RelPath,
		JobID: jobID, Kind: jobs.KindMediaAnalysis, Enqueued: inserted,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) ReprobeAsset(
	ctx context.Context,
	assetID int64,
) (ReprobeAssetResponse, error) {
	if a.jobsRunner == nil {
		return ReprobeAssetResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	target, err := a.store.ResetAssetProbePending(ctx, assetID)
	if err != nil {
		return ReprobeAssetResponse{}, mapDiagnosticsError(err)
	}
	a.invalidate(target.AssetID)
	if a.notifier != nil {
		a.notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
			LibraryID: target.LibraryID,
			AssetIDs:  []int64{target.AssetID},
			AssetOnly: true,
			Reason:    "reprobe",
		})
	}

	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindProbeMedia,
		ResourceKey: fmt.Sprintf("reprobe:asset:%d", target.AssetID),
		Priority:    priorityReprobeAsset,
		Payload: ingest.ProbeMediaPayload{
			LibraryID:     target.LibraryID,
			AssetID:       target.AssetID,
			RelPath:       target.RelPath,
			MediaRevision: target.MediaRevision,
		},
	})
	if err != nil {
		return ReprobeAssetResponse{}, fmt.Errorf("diagnostics: enqueue reprobe for asset %d: %w", assetID, err)
	}

	return ReprobeAssetResponse{
		AssetID:   target.AssetID,
		LibraryID: target.LibraryID,
		RelPath:   target.RelPath,
		JobID:     jobID,
		Kind:      jobs.KindProbeMedia,
		Enqueued:  inserted,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) ReprobeLibrary(
	ctx context.Context,
	libraryID int64,
	scope string,
	limit int,
) (ReprobeLibraryResponse, error) {
	return a.ReprobeLibraryAfter(ctx, libraryID, scope, 0, limit)
}

func (a *mediaDiagnosticsAdminAdapter) ReprobeLibraryAfter(
	ctx context.Context,
	libraryID int64,
	scope string,
	afterAssetID int64,
	limit int,
) (ReprobeLibraryResponse, error) {
	if a.jobsRunner == nil {
		return ReprobeLibraryResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	if afterAssetID < 0 {
		return ReprobeLibraryResponse{}, fmt.Errorf("%w: after_asset_id must be non-negative", ErrInvalidMediaDiagnosticsRequest)
	}
	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = defaultReprobeLibraryLimit
	} else if effectiveLimit > maxReprobeLibraryLimit {
		effectiveLimit = maxReprobeLibraryLimit
	}

	var (
		targets []diagnostics.AssetReprobeTarget
		err     error
	)
	if cursorStore, ok := a.store.(CursorResetDiagnosticsStore); ok {
		targets, err = cursorStore.ResetLibraryProbesPendingAfter(ctx, libraryID, scope, afterAssetID, effectiveLimit)
	} else {
		if afterAssetID > 0 {
			return ReprobeLibraryResponse{}, fmt.Errorf("%w: after_asset_id cursor not supported by diagnostics store", ErrInvalidMediaDiagnosticsRequest)
		}
		targets, err = a.store.ResetLibraryProbesPending(ctx, libraryID, scope, effectiveLimit)
	}
	if err != nil {
		return ReprobeLibraryResponse{}, mapDiagnosticsError(err)
	}

	reqs := make([]jobs.EnqueueRequest, 0, len(targets))
	var maxAssetID int64
	for _, target := range targets {
		if target.AssetID > maxAssetID {
			maxAssetID = target.AssetID
		}
		a.invalidate(target.AssetID)
		reqs = append(reqs, jobs.EnqueueRequest{
			Kind:        jobs.KindProbeMedia,
			ResourceKey: fmt.Sprintf("reprobe:asset:%d", target.AssetID),
			Priority:    priorityReprobeLibrary,
			Payload: ingest.ProbeMediaPayload{
				LibraryID:     target.LibraryID,
				AssetID:       target.AssetID,
				RelPath:       target.RelPath,
				MediaRevision: target.MediaRevision,
			},
		})
	}
	enqueued, err := a.jobsRunner.EnqueueBatch(ctx, reqs)
	if err != nil {
		return ReprobeLibraryResponse{}, fmt.Errorf("diagnostics: enqueue reprobe batch for library %d: %w", libraryID, err)
	}

	if len(targets) > 0 && a.notifier != nil {
		a.notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
			LibraryID: libraryID,
			AssetOnly: true,
			Reason:    "reprobe_library",
		})
	}

	var nextAfterAssetID int64
	if len(targets) >= effectiveLimit {
		nextAfterAssetID = maxAssetID
	}

	return ReprobeLibraryResponse{
		LibraryID:        libraryID,
		Scope:            scope,
		MatchedAssets:    len(targets),
		JobsEnqueued:     enqueued,
		Kind:             jobs.KindProbeMedia,
		NextAfterAssetID: nextAfterAssetID,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) RescrapeItem(
	ctx context.Context,
	itemID int64,
) (RescrapeItemResponse, error) {
	if a.jobsRunner == nil {
		return RescrapeItemResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	target, err := a.store.GetItemRescrapeTarget(ctx, itemID)
	if err != nil {
		return RescrapeItemResponse{}, mapDiagnosticsError(err)
	}

	payload := ingest.MetadataImportPayload{
		LibraryID:         target.LibraryID,
		ItemID:            target.ItemID,
		CanonicalKey:      target.CanonicalKey,
		Kind:              target.Kind,
		RelPath:           target.RelPath,
		SidecarHintsKnown: true,
		ReleaseYear:       target.ReleaseYear,
	}
	if target.Kind == ingest.ItemKindSeries {
		payload.SeriesTitle = target.Title
	}

	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataScrape,
		ResourceKey: fmt.Sprintf("rescrape:item:%d", target.ItemID),
		Priority:    priorityRescrapeItem,
		Payload:     payload,
	})
	if err != nil {
		return RescrapeItemResponse{}, fmt.Errorf("diagnostics: enqueue rescrape for item %d: %w", itemID, err)
	}

	return RescrapeItemResponse{
		ItemID:    target.ItemID,
		LibraryID: target.LibraryID,
		RelPath:   target.RelPath,
		JobID:     jobID,
		Kind:      jobs.KindMetadataScrape,
		Enqueued:  inserted,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) ReimportItemSidecars(
	ctx context.Context,
	itemID int64,
) (ReimportSidecarsResponse, error) {
	if a.jobsRunner == nil {
		return ReimportSidecarsResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	target, err := a.store.GetItemRescrapeTarget(ctx, itemID)
	if err != nil {
		return ReimportSidecarsResponse{}, mapDiagnosticsError(err)
	}
	if strings.TrimSpace(target.RelPath) == "" {
		return ReimportSidecarsResponse{}, fmt.Errorf("%w: item %d has no media file path for local sidecar import", ErrInvalidMediaDiagnosticsRequest, itemID)
	}

	payload := ingest.MetadataImportPayload{
		LibraryID:         target.LibraryID,
		ItemID:            target.ItemID,
		CanonicalKey:      target.CanonicalKey,
		Kind:              target.Kind,
		RelPath:           target.RelPath,
		SidecarHintsKnown: false,
		SidecarOnly:       true,
		ReleaseYear:       target.ReleaseYear,
	}
	if target.Kind == ingest.ItemKindSeries {
		payload.SeriesTitle = target.Title
	}

	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindSidecarImport,
		ResourceKey: fmt.Sprintf("sidecar:item:%d", target.ItemID),
		Priority:    priorityRescrapeItem,
		Payload:     payload,
	})
	if err != nil {
		return ReimportSidecarsResponse{}, fmt.Errorf("diagnostics: enqueue sidecar re-import for item %d: %w", itemID, err)
	}

	return ReimportSidecarsResponse{
		ItemID:    target.ItemID,
		LibraryID: target.LibraryID,
		RelPath:   target.RelPath,
		JobID:     jobID,
		Kind:      jobs.KindSidecarImport,
		Enqueued:  inserted,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) invalidate(assetID int64) {
	if a.invalidateAsset == nil || assetID <= 0 {
		return
	}
	a.invalidateAsset(assetID)
}

func mapDiagnosticsError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, catalog.ErrNotFound) {
		return ErrDiagnosticTargetNotFound
	}
	if errors.Is(err, diagnostics.ErrInvalidDiagnosticsFilter) {
		return fmt.Errorf("%w: %v", ErrInvalidMediaDiagnosticsRequest, err)
	}
	return err
}
