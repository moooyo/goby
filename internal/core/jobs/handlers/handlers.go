package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// MediaAnalysisPayload is the JSON payload for jobs.KindMediaAnalysis.
type MediaAnalysisPayload = media.AnalysisPayload

// Deps supplies the clean-room core and platform dependencies required to
// register all single-instance background job handlers on a jobs.Runner.
type Deps struct {
	NodeID       string
	Logger       *slog.Logger
	Now          func() time.Time
	TMDBAPIKey   string
	TMDBLanguage string

	Runner   *jobs.Runner
	Scanner  *ingest.Scanner
	Catalog  *catalog.Service
	Metadata *metadata.Service
	Blobs    blob.Store
	Notifier catalog.CatalogNotifier

	AssetResolver         media.AssetResolver
	TargetResolver        media.LibraryTargetResolver
	ExternalSubtitleStore media.ExternalSubtitleStore
	AssetItemIDResolver   media.AssetItemIDResolver
	Analyzer              *media.Analyzer
	Subtitles             *media.SubtitlePipeline
}

// InvalidateAssetAndItems performs targeted DetailCache + AssetResolver
// invalidation for all catalog items referencing assetID.
func InvalidateAssetAndItems(
	ctx context.Context,
	assetResolver media.AssetResolver,
	cat *catalog.Service,
	notifier catalog.CatalogNotifier,
	assetID, libraryID, fallbackItemID int64,
	reason string,
) {
	media.InvalidateAssetAndItems(ctx, assetResolver, cat, notifier, assetID, libraryID, fallbackItemID, reason)
}

// RegisterAll registers all single-instance background job handlers on deps.Runner.
func RegisterAll(deps Deps) {
	if deps.Runner == nil {
		return
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}

	runOnlineScrape := func(ctx context.Context, payload ingest.MetadataImportPayload, libraryKindHint string) error {
		if strings.TrimSpace(deps.TMDBAPIKey) == "" || deps.Metadata == nil {
			return nil
		}
		hintKind := strings.TrimSpace(libraryKindHint)
		if hintKind == "" {
			hintKind = libraryKindFromItemKind(payload.Kind)
		}
		parsed := ingest.ParsePath(hintKind, payload.RelPath)
		req := BuildTMDBScrapeRequest(payload, parsed, deps.TMDBLanguage)
		if existing, getErr := deps.Metadata.Get(ctx, payload.ItemID); getErr == nil {
			if req.Title == "" {
				req.Title = existing.Canonical.Title
			}
			if req.ReleaseYear == 0 {
				req.ReleaseYear = existing.Canonical.ReleaseYear
			}
			if len(existing.Canonical.ExternalIDs) > 0 {
				if req.ExternalIDs == nil {
					req.ExternalIDs = make(map[string]string, len(existing.Canonical.ExternalIDs))
				}
				for k, v := range existing.Canonical.ExternalIDs {
					if _, exists := req.ExternalIDs[k]; !exists && v != "" {
						req.ExternalIDs[k] = v
					}
				}
			}
		}
		if _, scrapeErr := deps.Metadata.RunScraper(ctx, payload.ItemID, "tmdb", req); scrapeErr != nil {
			if errors.Is(scrapeErr, metadata.ErrNotFound) {
				return nil
			}
			return scrapeErr
		}
		return nil
	}

	deps.Runner.Register(jobs.KindLibraryScan, func(ctx context.Context, job jobs.Job) error {
		var payload struct {
			LibraryID int64  `json:"library_id"`
			Prefix    string `json:"prefix,omitempty"`
			Force     bool   `json:"force,omitempty"`
		}
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return jobs.PermanentError(fmt.Errorf("jobs: decode library_scan payload: %w", err))
			}
		}
		if payload.LibraryID <= 0 {
			return jobs.PermanentError(errors.New("jobs: library_scan requires positive library_id"))
		}
		if deps.TargetResolver == nil {
			return errors.New("jobs: library target resolver not configured")
		}
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		if rawPrefix := strings.TrimSpace(payload.Prefix); rawPrefix != "" {
			cleanPrefix, err := storage.CleanRelPath(rawPrefix)
			if err != nil {
				return jobs.PermanentError(fmt.Errorf("jobs: invalid library_scan prefix %q: %w", rawPrefix, err))
			}
			target.Prefix = cleanPrefix
		}
		stats, err := deps.Scanner.ScanLibrary(ctx, target)
		if err != nil {
			return err
		}
		if deps.Catalog != nil {
			smallDelta := !payload.Force && stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 && len(stats.ItemIDs) <= 32
			if payload.Force || stats.MarkedMissing > 0 || (stats.Upserted > 0 && !smallDelta) {
				_ = deps.Catalog.RefreshLibrary(ctx, payload.LibraryID)
			} else if smallDelta && deps.Notifier == nil {
				_ = deps.Catalog.RefreshItems(ctx, payload.LibraryID, stats.ItemIDs)
			}
		}
		return nil
	})

	deps.Runner.Register(jobs.KindSidecarImport, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.MetadataImportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return jobs.PermanentError(fmt.Errorf("jobs: decode sidecar_import payload: %w", err))
			}
		}
		if payload.ItemID <= 0 || payload.RelPath == "" || deps.TargetResolver == nil {
			return nil
		}
		hints := metadata.SidecarHints{
			Known:         payload.SidecarHintsKnown,
			MetadataPaths: payload.SidecarMetadata,
			PosterPaths:   payload.SidecarPosters,
			BackdropPaths: payload.SidecarBackdrops,
		}
		// Fast path: when scanner confirmed zero adjacent sidecars exist, skip
		// storage entirely and delegate directly to pure online scraping.
		if hints.Known && len(hints.MetadataPaths) == 0 && len(hints.PosterPaths) == 0 && len(hints.BackdropPaths) == 0 {
			return runOnlineScrape(ctx, payload, "")
		}
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		if _, err := deps.Metadata.ImportSidecarWithHints(ctx, payload.ItemID, target.Backend, payload.RelPath, hints); err != nil {
			if !errors.Is(err, metadata.ErrNotFound) {
				return err
			}
			if payload.SidecarOnly {
				return nil
			}
			return runOnlineScrape(ctx, payload, target.Kind)
		}
		return nil
	})

	deps.Runner.Register(jobs.KindMetadataScrape, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.MetadataImportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return jobs.PermanentError(fmt.Errorf("jobs: decode metadata_scrape payload: %w", err))
			}
		}
		if payload.ItemID <= 0 {
			return nil
		}
		return runOnlineScrape(ctx, payload, "")
	})

	deps.Runner.Register(jobs.KindSubtitleExtract, func(ctx context.Context, job jobs.Job) error {
		const maxSubtitleBytes = 8 << 20
		var payload ingest.SubtitleExtractPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode subtitle_extract payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || deps.TargetResolver == nil || deps.Blobs == nil || deps.Subtitles == nil {
			return nil
		}
		if len(payload.SidecarSubtitles) == 0 && len(payload.EmbeddedStreamIndices) == 0 {
			return nil
		}
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}

		sidecarUpdated, err := deps.Subtitles.IngestSidecarSubtitles(ctx, target.Backend, payload, deps.ExternalSubtitleStore, maxSubtitleBytes)
		if err != nil {
			return err
		}
		embeddedUpdated, err := deps.Subtitles.ExtractEmbeddedSubtitles(ctx, target.Backend, payload, deps.ExternalSubtitleStore, maxSubtitleBytes)
		if err != nil {
			return err
		}

		if (sidecarUpdated || embeddedUpdated) && deps.Notifier != nil && payload.LibraryID > 0 {
			itemID := payload.ItemID
			if itemID <= 0 {
				itemID = resolveAssetItemID(ctx, payload.AssetID, deps.ExternalSubtitleStore, deps.AssetItemIDResolver)
			}
			var itemIDs []int64
			if itemID > 0 {
				itemIDs = []int64{itemID}
			}
			deps.Notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
				LibraryID: payload.LibraryID,
				ItemIDs:   itemIDs,
				AssetIDs:  []int64{payload.AssetID},
				Reason:    "subtitle_extract",
			})
		}
		return nil
	})

	deps.Runner.Register(jobs.KindProbeMedia, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.ProbeMediaPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode probe_media payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || deps.AssetResolver == nil {
			return nil
		}

		asset, backend, err := deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, media.ErrAssetNotFound) {
				return nil
			}
			return err
		}
		if payload.MediaRevision > 0 && asset.MediaRevision < payload.MediaRevision {
			if inv, ok := deps.AssetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(payload.AssetID)
				asset, backend, err = deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
				if err != nil {
					if errors.Is(err, media.ErrAssetNotFound) {
						return nil
					}
					return err
				}
			}
		}
		if backend == nil {
			return nil
		}

		// Phase 2 authoritative Rust media probe, followed immediately by inline
		// embedded subtitle/font extraction and chapter/marker detection so all
		// origin reads for this asset complete within a single disk wake-up window.
		var (
			probedChapters   []probe.ChapterFacts
			alreadyProbed    bool
			inlineSubIndices []int
			inlineSubItemID  int64
		)
		if deps.Analyzer != nil && (asset.ProbeSource == probe.SourcePending || (asset.ProbeSource == "" && asset.Video == nil && len(asset.AudioTracks) == 0)) {
			probeRes, probeErr := deps.Analyzer.EnsureAssetProbedEx(
				ctx,
				asset.AssetID,
				asset.LibraryID,
				asset.RelPath,
				asset.MediaRevision,
				backend,
				media.DefaultRustProbeLimit,
				false,
			)
			if probeErr != nil && deps.Logger != nil {
				deps.Logger.Warn("background rust media probe failed",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"err", probeErr,
				)
			}
			if probeRes.Updated {
				alreadyProbed = true
				probedChapters = probeRes.Facts.Chapters
				inlineSubIndices = probeRes.EmbeddedSubIndices
				inlineSubItemID = probeRes.PrimaryItemID
				if refreshed, refreshedBE, rerr := deps.AssetResolver.ResolveAsset(ctx, payload.AssetID); rerr == nil {
					asset = refreshed
					if refreshedBE != nil {
						backend = refreshedBE
					}
				}
			}
		}

		if len(inlineSubIndices) > 0 && deps.Subtitles != nil && deps.ExternalSubtitleStore != nil {
			const maxSubtitleBytes = 8 << 20
			subPayload := ingest.SubtitleExtractPayload{
				LibraryID:             asset.LibraryID,
				ItemID:                inlineSubItemID,
				AssetID:               asset.AssetID,
				RelPath:               asset.RelPath,
				MediaRevision:         asset.MediaRevision,
				EmbeddedStreamIndices: inlineSubIndices,
			}
			if embUpdated, embErr := deps.Subtitles.ExtractEmbeddedSubtitles(ctx, backend, subPayload, deps.ExternalSubtitleStore, maxSubtitleBytes); embErr != nil && deps.Logger != nil {
				deps.Logger.Warn("inline embedded subtitle extraction failed",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"err", embErr,
				)
			} else if embUpdated {
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.Notifier, asset.AssetID, asset.LibraryID, inlineSubItemID, "subtitle_extract")
			}
		}

		// Extract/promote container chapters and run fast background Intro/Credits
		// detection for full-length videos (>= 3 minutes).
		if deps.Analyzer != nil {
			markersUpdated, mErr := deps.Analyzer.AnalyzeChaptersAndMarkers(
				ctx,
				asset.AssetID,
				backend,
				asset.RelPath,
				asset.DurationMS,
				probedChapters,
				alreadyProbed,
				deps.ExternalSubtitleStore,
			)
			if mErr != nil && deps.Logger != nil {
				deps.Logger.Debug("background chapter/marker analysis skipped",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"err", mErr,
				)
			}
			if markersUpdated {
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.Notifier, asset.AssetID, asset.LibraryID, asset.ItemID, "probe_media")
			}
		}
		return nil
	})

	deps.Runner.Register(jobs.KindMediaAnalysis, func(ctx context.Context, job jobs.Job) error {
		var payload MediaAnalysisPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode media_analysis payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || deps.Blobs == nil || deps.Analyzer == nil {
			return nil
		}
		return deps.Analyzer.RunMediaAnalysis(ctx, payload, deps.TargetResolver, deps.ExternalSubtitleStore)
	})

}

// BuildTMDBScrapeRequest builds a metadata.ScrapeRequest by combining explicit
// MetadataImportPayload fields with path-parsed hints and external IDs.
func BuildTMDBScrapeRequest(payload ingest.MetadataImportPayload, parsed ingest.ParsedMedia, lang string) metadata.ScrapeRequest {
	kind := strings.ToLower(strings.TrimSpace(payload.Kind))
	if kind == "" {
		kind = parsed.Kind
	}

	req := metadata.ScrapeRequest{
		ItemID:      payload.ItemID,
		Kind:        kind,
		Title:       parsed.Title,
		ReleaseYear: payload.ReleaseYear,
		Language:    lang,
	}
	if req.ReleaseYear == 0 {
		req.ReleaseYear = int(parsed.ReleaseYear)
	}

	switch kind {
	case ingest.ItemKindSeries:
		if payload.SeriesTitle != "" {
			req.Title = payload.SeriesTitle
		} else if parsed.SeriesTitle != "" {
			req.Title = parsed.SeriesTitle
		}
	case ingest.ItemKindSeason:
		if payload.SeriesTitle != "" {
			req.Title = payload.SeriesTitle
		} else if parsed.SeriesTitle != "" {
			req.Title = parsed.SeriesTitle
		}
		if payload.SeasonNumber > 0 {
			req.SeasonNumber = payload.SeasonNumber
		} else {
			req.SeasonNumber = parsed.SeasonNumber
		}
	case ingest.ItemKindEpisode:
		if payload.SeriesTitle != "" {
			req.Title = payload.SeriesTitle
		} else if parsed.SeriesTitle != "" {
			req.Title = parsed.SeriesTitle
		}
		if payload.SeasonNumber > 0 {
			req.SeasonNumber = payload.SeasonNumber
		} else {
			req.SeasonNumber = parsed.SeasonNumber
		}
		if payload.EpisodeNumber > 0 {
			req.EpisodeNumber = payload.EpisodeNumber
		} else {
			req.EpisodeNumber = parsed.EpisodeNumber
		}
	}

	if len(parsed.ExternalIDs) > 0 || len(payload.ExternalIDs) > 0 {
		ext := make(map[string]string, len(parsed.ExternalIDs)+len(payload.ExternalIDs))
		for k, v := range parsed.ExternalIDs {
			if v != "" {
				ext[k] = v
			}
		}
		for k, v := range payload.ExternalIDs {
			if v != "" {
				ext[k] = v
			}
		}
		if len(ext) > 0 {
			req.ExternalIDs = ext
		}
	}

	return req
}

func libraryKindFromItemKind(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case ingest.ItemKindSeries, ingest.ItemKindSeason, ingest.ItemKindEpisode:
		return ingest.LibraryKindTV
	case ingest.ItemKindAlbum, ingest.ItemKindTrack:
		return ingest.LibraryKindMusic
	default:
		return ingest.LibraryKindMovie
	}
}

func resolveAssetItemID(
	ctx context.Context,
	assetID int64,
	subStore media.ExternalSubtitleStore,
	fallback media.AssetItemIDResolver,
) int64 {
	if assetID <= 0 {
		return 0
	}
	if resolver, ok := subStore.(media.AssetItemIDResolver); ok {
		if id, err := resolver.ResolveAssetItemID(ctx, assetID); err == nil && id > 0 {
			return id
		}
	}
	if fallback != nil {
		if id, err := fallback.ResolveAssetItemID(ctx, assetID); err == nil && id > 0 {
			return id
		}
	}
	return 0
}
