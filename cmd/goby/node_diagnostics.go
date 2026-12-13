package main

import (
	"context"
	"errors"
	"fmt"

	adminapi "github.com/moooyo/goby/internal/api/admin"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/pg"
)

const (
	priorityReprobeAsset   int16 = 60
	priorityReprobeLibrary int16 = 70
	priorityRescrapeItem   int16 = 60
)

type mediaDiagnosticsStore interface {
	QueryMediaDiagnostics(ctx context.Context, filter diagnostics.MediaDiagnosticsFilter) (diagnostics.MediaDiagnosticsReport, error)
	ResetAssetProbePending(ctx context.Context, assetID int64) (diagnostics.AssetReprobeTarget, error)
	ResetLibraryProbesPending(ctx context.Context, libraryID int64, scope string, limit int) ([]diagnostics.AssetReprobeTarget, error)
	GetItemRescrapeTarget(ctx context.Context, itemID int64) (diagnostics.ItemRescrapeTarget, error)
}

type nodeMediaDiagnosticsAdapter struct {
	store         mediaDiagnosticsStore
	jobsRunner    *jobs.Runner
	assetResolver mediaplane.AssetResolver
	eventBus      bus.Bus
}

func newNodeMediaDiagnosticsAdapter(
	pools *pg.Pools,
	jobsRunner *jobs.Runner,
	assetResolver mediaplane.AssetResolver,
	eventBus bus.Bus,
) adminapi.MediaDiagnosticsAdmin {
	if pools == nil {
		return nil
	}
	pool := pools.Background
	if pool == nil {
		pool = pools.Foreground
	}
	if pool == nil {
		return nil
	}
	return &nodeMediaDiagnosticsAdapter{
		store:         diagnostics.NewDiagnosticsStore(pool),
		jobsRunner:    jobsRunner,
		assetResolver: assetResolver,
		eventBus:      eventBus,
	}
}

func (a *nodeMediaDiagnosticsAdapter) QueryMediaDiagnostics(
	ctx context.Context,
	filter adminapi.MediaDiagnosticsFilter,
) (adminapi.MediaDiagnosticsReport, error) {
	rep, err := a.store.QueryMediaDiagnostics(ctx, diagnostics.MediaDiagnosticsFilter{
		LibraryID: filter.LibraryID,
		Category:  filter.Category,
		Kind:      filter.Kind,
		Query:     filter.Query,
		Limit:     filter.Limit,
		Offset:    filter.Offset,
	})
	if err != nil {
		return adminapi.MediaDiagnosticsReport{}, mapDiagnosticsError(err)
	}
	return convertDiagnosticsReport(rep), nil
}

func (a *nodeMediaDiagnosticsAdapter) ReprobeAsset(
	ctx context.Context,
	assetID int64,
) (adminapi.ReprobeAssetResponse, error) {
	if a.jobsRunner == nil {
		return adminapi.ReprobeAssetResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	target, err := a.store.ResetAssetProbePending(ctx, assetID)
	if err != nil {
		return adminapi.ReprobeAssetResponse{}, mapDiagnosticsError(err)
	}
	a.invalidateAsset(target.AssetID)
	if a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"asset_id":   target.AssetID,
			"library_id": target.LibraryID,
			"asset_only": true,
			"reason":     "reprobe",
		})
	}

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
		return adminapi.ReprobeAssetResponse{}, fmt.Errorf("diagnostics: enqueue reprobe for asset %d: %w", assetID, err)
	}

	return adminapi.ReprobeAssetResponse{
		AssetID:   target.AssetID,
		LibraryID: target.LibraryID,
		RelPath:   target.RelPath,
		JobID:     jobID,
		Kind:      jobs.KindBuildMediaIndex,
		Enqueued:  inserted,
	}, nil
}

func (a *nodeMediaDiagnosticsAdapter) ReprobeLibrary(
	ctx context.Context,
	libraryID int64,
	scope string,
	limit int,
) (adminapi.ReprobeLibraryResponse, error) {
	if a.jobsRunner == nil {
		return adminapi.ReprobeLibraryResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	targets, err := a.store.ResetLibraryProbesPending(ctx, libraryID, scope, limit)
	if err != nil {
		return adminapi.ReprobeLibraryResponse{}, mapDiagnosticsError(err)
	}

	enqueued := 0
	for _, target := range targets {
		a.invalidateAsset(target.AssetID)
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
			return adminapi.ReprobeLibraryResponse{}, fmt.Errorf("diagnostics: enqueue reprobe for asset %d: %w", target.AssetID, enqErr)
		}
		if inserted {
			enqueued++
		}
	}

	if len(targets) > 0 && a.eventBus != nil {
		_ = a.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
			"library_id": libraryID,
			"asset_only": true,
			"reason":     "reprobe_library",
		})
	}

	return adminapi.ReprobeLibraryResponse{
		LibraryID:     libraryID,
		Scope:         scope,
		MatchedAssets: len(targets),
		JobsEnqueued:  enqueued,
		Kind:          jobs.KindBuildMediaIndex,
	}, nil
}

func (a *nodeMediaDiagnosticsAdapter) RescrapeItem(
	ctx context.Context,
	itemID int64,
) (adminapi.RescrapeItemResponse, error) {
	if a.jobsRunner == nil {
		return adminapi.RescrapeItemResponse{}, errors.New("diagnostics: job runner unavailable")
	}
	target, err := a.store.GetItemRescrapeTarget(ctx, itemID)
	if err != nil {
		return adminapi.RescrapeItemResponse{}, mapDiagnosticsError(err)
	}

	payload := ingest.MetadataImportPayload{
		LibraryID:         target.LibraryID,
		ItemID:            target.ItemID,
		CanonicalKey:      target.CanonicalKey,
		Kind:              target.Kind,
		RelPath:           target.RelPath,
		SidecarHintsKnown: false,
		ReleaseYear:       target.ReleaseYear,
	}
	if target.Kind == ingest.ItemKindSeries {
		payload.SeriesTitle = target.Title
	}

	jobID, inserted, err := a.jobsRunner.Enqueue(ctx, jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataImport,
		ResourceKey: fmt.Sprintf("rescrape:item:%d", target.ItemID),
		Priority:    priorityRescrapeItem,
		Payload:     payload,
	})
	if err != nil {
		return adminapi.RescrapeItemResponse{}, fmt.Errorf("diagnostics: enqueue rescrape for item %d: %w", itemID, err)
	}

	return adminapi.RescrapeItemResponse{
		ItemID:    target.ItemID,
		LibraryID: target.LibraryID,
		RelPath:   target.RelPath,
		JobID:     jobID,
		Kind:      jobs.KindMetadataImport,
		Enqueued:  inserted,
	}, nil
}

func (a *nodeMediaDiagnosticsAdapter) invalidateAsset(assetID int64) {
	if a.assetResolver == nil || assetID <= 0 {
		return
	}
	if inv, ok := a.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
		inv.InvalidateAsset(assetID)
	}
}

func mapDiagnosticsError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, catalog.ErrNotFound) {
		return adminapi.ErrDiagnosticTargetNotFound
	}
	if errors.Is(err, diagnostics.ErrInvalidDiagnosticsFilter) {
		return fmt.Errorf("%w: %v", adminapi.ErrInvalidMediaDiagnosticsRequest, err)
	}
	return err
}

func convertDiagnosticsReport(in diagnostics.MediaDiagnosticsReport) adminapi.MediaDiagnosticsReport {
	items := make([]adminapi.MediaDiagnosticEntry, len(in.Items))
	for i, it := range in.Items {
		issues := it.Issues
		if issues == nil {
			issues = []string{}
		}
		items[i] = adminapi.MediaDiagnosticEntry{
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

	dups := make([]adminapi.MediaDuplicateGroup, len(in.Duplicates))
	for i, grp := range in.Duplicates {
		dupItems := make([]adminapi.MediaDuplicateItem, len(grp.Items))
		for j, di := range grp.Items {
			dupItems[j] = adminapi.MediaDuplicateItem{
				ItemID:       di.ItemID,
				Title:        di.Title,
				ReleaseYear:  di.ReleaseYear,
				VersionCount: di.VersionCount,
				AssetCount:   di.AssetCount,
				RelPath:      di.RelPath,
				HasPoster:    di.HasPoster,
			}
		}
		dups[i] = adminapi.MediaDuplicateGroup{
			MatchType:   grp.MatchType,
			MatchKey:    grp.MatchKey,
			LibraryID:   grp.LibraryID,
			LibraryName: grp.LibraryName,
			Kind:        grp.Kind,
			Items:       dupItems,
		}
	}

	return adminapi.MediaDiagnosticsReport{
		Summary: adminapi.MediaDiagnosticsSummary{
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
