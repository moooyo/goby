package adminapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/platform/bus"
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
	ResetAssetProbePending(ctx context.Context, assetID int64) (diagnostics.AssetReprobeTarget, error)
	ResetLibraryProbesPending(ctx context.Context, libraryID int64, scope string, limit int) ([]diagnostics.AssetReprobeTarget, error)
	GetItemRescrapeTarget(ctx context.Context, itemID int64) (diagnostics.ItemRescrapeTarget, error)
}

type mediaDiagnosticsAdminAdapter struct {
	store           DiagnosticsStore
	jobsRunner      *jobs.Runner
	invalidateAsset func(int64)
	eventBus        bus.Bus
}

var _ MediaDiagnosticsAdmin = (*mediaDiagnosticsAdminAdapter)(nil)

// NewMediaDiagnosticsAdmin constructs a MediaDiagnosticsAdmin backed by store,
// job runner, an optional asset cache invalidation callback, and event bus.
// Returns nil when store is nil.
func NewMediaDiagnosticsAdmin(
	store DiagnosticsStore,
	jobsRunner *jobs.Runner,
	invalidateAsset func(int64),
	eventBus bus.Bus,
) MediaDiagnosticsAdmin {
	if store == nil {
		return nil
	}
	return &mediaDiagnosticsAdminAdapter{
		store:           store,
		jobsRunner:      jobsRunner,
		invalidateAsset: invalidateAsset,
		eventBus:        eventBus,
	}
}

func (a *mediaDiagnosticsAdminAdapter) QueryMediaDiagnostics(
	ctx context.Context,
	filter MediaDiagnosticsFilter,
) (MediaDiagnosticsReport, error) {
	rep, err := a.store.QueryMediaDiagnostics(ctx, diagnostics.MediaDiagnosticsFilter{
		LibraryID: filter.LibraryID,
		Category:  filter.Category,
		Kind:      filter.Kind,
		Query:     filter.Query,
		Limit:     filter.Limit,
		Offset:    filter.Offset,
	})
	if err != nil {
		return MediaDiagnosticsReport{}, mapDiagnosticsError(err)
	}
	return convertDiagnosticsReport(rep), nil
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
	_ = bus.PublishCatalogWakeup(ctx, a.eventBus, map[string]any{
		"asset_id":   target.AssetID,
		"library_id": target.LibraryID,
		"asset_only": true,
		"reason":     "reprobe",
	})

	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindBuildMediaIndex,
		ResourceKey: fmt.Sprintf("reprobe:asset:%d", target.AssetID),
		Priority:    priorityReprobeAsset,
		Payload: ingest.BuildMediaIndexPayload{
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
		Kind:      jobs.KindBuildMediaIndex,
		Enqueued:  inserted,
	}, nil
}

func (a *mediaDiagnosticsAdminAdapter) ReprobeLibrary(
	ctx context.Context,
	libraryID int64,
	scope string,
	limit int,
) (ReprobeLibraryResponse, error) {
	if a.jobsRunner == nil {
		return ReprobeLibraryResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	targets, err := a.store.ResetLibraryProbesPending(ctx, libraryID, scope, limit)
	if err != nil {
		return ReprobeLibraryResponse{}, mapDiagnosticsError(err)
	}

	enqueued := 0
	for _, target := range targets {
		a.invalidate(target.AssetID)
		_, inserted, enqErr := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
			Kind:        jobs.KindBuildMediaIndex,
			ResourceKey: fmt.Sprintf("reprobe:asset:%d", target.AssetID),
			Priority:    priorityReprobeLibrary,
			Payload: ingest.BuildMediaIndexPayload{
				LibraryID:     target.LibraryID,
				AssetID:       target.AssetID,
				RelPath:       target.RelPath,
				MediaRevision: target.MediaRevision,
			},
		})
		if enqErr != nil {
			return ReprobeLibraryResponse{}, fmt.Errorf("diagnostics: enqueue reprobe for asset %d: %w", target.AssetID, enqErr)
		}
		if inserted {
			enqueued++
		}
	}

	if len(targets) > 0 {
		_ = bus.PublishCatalogWakeup(ctx, a.eventBus, map[string]any{
			"library_id": libraryID,
			"asset_only": true,
			"reason":     "reprobe_library",
		})
	}

	return ReprobeLibraryResponse{
		LibraryID:     libraryID,
		Scope:         scope,
		MatchedAssets: len(targets),
		JobsEnqueued:  enqueued,
		Kind:          jobs.KindBuildMediaIndex,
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

func convertDiagnosticsReport(in diagnostics.MediaDiagnosticsReport) MediaDiagnosticsReport {
	items := make([]MediaDiagnosticEntry, len(in.Items))
	for i, it := range in.Items {
		issues := it.Issues
		if issues == nil {
			issues = []string{}
		}
		items[i] = MediaDiagnosticEntry{
			ItemID:          it.ItemID,
			LibraryID:       it.LibraryID,
			LibraryName:     it.LibraryName,
			Kind:            it.Kind,
			Title:           it.Title,
			ReleaseYear:     it.ReleaseYear,
			AssetID:         it.AssetID,
			VersionID:       it.VersionID,
			RelPath:         it.RelPath,
			Status:          it.Status,
			ProbeSource:     it.ProbeSource,
			DurationMS:      it.DurationMS,
			FileSize:        it.FileSize,
			HasPoster:       it.HasPoster,
			HasOverview:     it.HasOverview,
			ExternalIDCount: it.ExternalIDCount,
			Issues:          issues,
			UpdatedAt:       it.UpdatedAt,
		}
	}

	dups := make([]MediaDuplicateGroup, len(in.Duplicates))
	for i, grp := range in.Duplicates {
		dupItems := make([]MediaDuplicateItem, len(grp.Items))
		for j, di := range grp.Items {
			dupItems[j] = MediaDuplicateItem{
				ItemID:       di.ItemID,
				Title:        di.Title,
				ReleaseYear:  di.ReleaseYear,
				VersionCount: di.VersionCount,
				AssetCount:   di.AssetCount,
				RelPath:      di.RelPath,
				HasPoster:    di.HasPoster,
			}
		}
		dups[i] = MediaDuplicateGroup{
			MatchType:   grp.MatchType,
			MatchKey:    grp.MatchKey,
			LibraryID:   grp.LibraryID,
			LibraryName: grp.LibraryName,
			Kind:        grp.Kind,
			Items:       dupItems,
		}
	}

	return MediaDiagnosticsReport{
		Summary: MediaDiagnosticsSummary{
			UnmatchedItems:      in.Summary.UnmatchedItems,
			MissingArtworkItems: in.Summary.MissingArtworkItems,
			ProbeFailedAssets:   in.Summary.ProbeFailedAssets,
			ProbePendingAssets:  in.Summary.ProbePendingAssets,
			MissingAssets:       in.Summary.MissingAssets,
			OrphanAssets:        in.Summary.OrphanAssets,
			DuplicateGroups:     in.Summary.DuplicateGroups,
		},
		Category:   in.Category,
		Total:      in.Total,
		Limit:      in.Limit,
		Offset:     in.Offset,
		Items:      items,
		Duplicates: dups,
	}
}
