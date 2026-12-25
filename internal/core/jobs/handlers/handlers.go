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
		return runOnlineScrapeWithDeps(ctx, deps, payload, libraryKindHint)
	}

	deps.Runner.Register(jobs.KindLibraryScan, func(ctx context.Context, job jobs.Job) error {
		var payload struct {
			LibraryID    int64    `json:"library_id"`
			Prefix       string   `json:"prefix,omitempty"`
			Force        bool     `json:"force,omitempty"`
			ChangedPaths []string `json:"changed_paths,omitempty"`
			DeletedPaths []string `json:"deleted_paths,omitempty"`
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

		var stats ingest.ScanStats
		if !payload.Force && (len(payload.ChangedPaths) > 0 || len(payload.DeletedPaths) > 0) {
			changed := make([]string, 0, len(payload.ChangedPaths))
			for _, raw := range payload.ChangedPaths {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					clean, cErr := storage.CleanRelPath(trimmed)
					if cErr != nil {
						return jobs.PermanentError(fmt.Errorf("jobs: invalid library_scan changed_path %q: %w", raw, cErr))
					}
					changed = append(changed, clean)
				}
			}
			deleted := make([]string, 0, len(payload.DeletedPaths))
			for _, raw := range payload.DeletedPaths {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					clean, cErr := storage.CleanRelPath(trimmed)
					if cErr != nil {
						return jobs.PermanentError(fmt.Errorf("jobs: invalid library_scan deleted_path %q: %w", raw, cErr))
					}
					deleted = append(deleted, clean)
				}
			}
			if len(changed) > 0 || len(deleted) > 0 {
				stats, err = deps.Scanner.ScanDelta(ctx, ingest.DeltaTarget{
					LibraryID:    target.LibraryID,
					Kind:         target.Kind,
					Backend:      target.Backend,
					ChangedPaths: changed,
					DeletedPaths: deleted,
				})
				if err != nil {
					return err
				}
			}
		} else {
			if rawPrefix := strings.TrimSpace(payload.Prefix); rawPrefix != "" {
				cleanPrefix, err := storage.CleanRelPath(rawPrefix)
				if err != nil {
					return jobs.PermanentError(fmt.Errorf("jobs: invalid library_scan prefix %q: %w", rawPrefix, err))
				}
				target.Prefix = cleanPrefix
			}
			stats, err = deps.Scanner.ScanLibrary(ctx, target)
			if err != nil {
				return err
			}
		}
		applyLibraryScanCatalogRefresh(ctx, deps, payload.LibraryID, payload.Force, stats)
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
		if payload.SidecarSubtitles == nil && len(payload.EmbeddedStreamIndices) == 0 {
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
		probeDeps := deps
		probeDeps.TargetResolver = nil
		return runAssetLocalIngest(ctx, probeDeps, ingest.AssetLocalIngestPayload{
			LibraryID:     payload.LibraryID,
			AssetID:       payload.AssetID,
			RelPath:       payload.RelPath,
			MediaRevision: payload.MediaRevision,
			NeedsProbe:    true,
		}, "probe_media")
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

// applyLibraryScanCatalogRefresh refreshes local catalog caches after a library
// scan completes. When deps.Notifier is wired, CatalogProjector already applies
// RefreshLibrary / RefreshItems from Scanner's OnCatalogDelta callback, so this
// avoids double-refreshing the library while still honoring explicit Force scans
// whose delta was absent or item-scoped.
func applyLibraryScanCatalogRefresh(ctx context.Context, deps Deps, libraryID int64, force bool, stats ingest.ScanStats) {
	if deps.Catalog == nil {
		return
	}
	if deps.Notifier != nil {
		if force && stats.MarkedMissing == 0 && (len(stats.ItemIDs) > 0 || (stats.Upserted == 0 && stats.Relocated == 0)) {
			_ = deps.Catalog.RefreshLibrary(ctx, libraryID)
		}
		return
	}
	smallDelta := !force && stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 && len(stats.ItemIDs) <= 32
	if force || stats.MarkedMissing > 0 || ((stats.Upserted > 0 || stats.Relocated > 0) && !smallDelta) {
		_ = deps.Catalog.RefreshLibrary(ctx, libraryID)
	} else if smallDelta {
		_ = deps.Catalog.RefreshItems(ctx, libraryID, stats.ItemIDs)
	}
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

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func isExtractableEmbeddedTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "srt", "subrip", "vtt", "webvtt", "ass", "ssa", "mov_text", "text",
		"s_text/utf8", "s_text/ascii", "s_text/webvtt", "s_text/ass", "s_text/ssa", "s_ass", "s_ssa":
		return true
	default:
		return false
	}
}

func deriveUnextractedEmbeddedSubIndices(asset media.AssetMeta) []int {
	var indices []int
	for _, st := range asset.Subtitles {
		if st.IsExternal || strings.TrimSpace(st.BlobKey) != "" || st.Index < 0 {
			continue
		}
		if !isExtractableEmbeddedTextSubtitleCodec(st.Codec) {
			continue
		}
		indices = append(indices, st.Index)
	}
	return indices
}

func loadExistingContainerChapters(ctx context.Context, cat *catalog.Service, itemID, assetID int64) []probe.ChapterFacts {
	if cat == nil || itemID <= 0 || assetID <= 0 {
		return nil
	}
	detail, err := cat.GetDetailStatic(ctx, catalog.UserAccess{AllLibraries: true}, itemID)
	if err != nil || detail == nil || len(detail.Markers) == 0 {
		return nil
	}
	var chapters []probe.ChapterFacts
	for _, m := range detail.Markers {
		if m.AssetID != assetID || m.Kind != "chapter" {
			continue
		}
		if m.Source != "" && m.Source != "container" {
			continue
		}
		chapters = append(chapters, probe.ChapterFacts{
			StartMS: m.StartMS,
			EndMS:   m.EndMS,
			Title:   m.Title,
		})
	}
	return chapters
}

func mergeUniqueInts(a, b []int) []int {
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	seen := make(map[int]struct{}, len(a)+len(b))
	out := make([]int, 0, len(a)+len(b))
	for _, v := range a {
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	for _, v := range b {
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}

func runOnlineScrapeWithDeps(ctx context.Context, deps Deps, payload ingest.MetadataImportPayload, libraryKindHint string) error {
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

// RunAssetLocalIngest executes the coalesced local-disk ingest pipeline
// (Rust probe, embedded/sidecar subtitle extraction, chapter/marker analysis,
// and local sidecar NFO/artwork import) invoked by ingest.AssetLocalIngestSweeper.
func RunAssetLocalIngest(ctx context.Context, deps Deps, payload ingest.AssetLocalIngestPayload) error {
	return runAssetLocalIngest(ctx, deps, payload, "asset_local_ingest")
}

func runAssetLocalIngest(ctx context.Context, deps Deps, payload ingest.AssetLocalIngestPayload, defaultReason string) error {
	const maxSubtitleBytes = 8 << 20
	if payload.AssetID <= 0 && len(payload.SidecarItems) == 0 {
		return nil
	}

	var (
		asset      media.AssetMeta
		backend    storage.Backend
		targetKind string
	)
	if payload.AssetID > 0 && deps.AssetResolver != nil {
		resolved, be, err := deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, media.ErrAssetNotFound) {
				return nil
			}
			return err
		}
		if payload.MediaRevision > 0 && resolved.MediaRevision < payload.MediaRevision {
			if inv, ok := deps.AssetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(payload.AssetID)
				resolved, be, err = deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
				if err != nil {
					if errors.Is(err, media.ErrAssetNotFound) {
						return nil
					}
					return err
				}
			}
		}
		asset = resolved
		backend = be
	}
	if backend == nil && payload.LibraryID > 0 && deps.TargetResolver != nil {
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		backend = target.Backend
		targetKind = target.Kind
	}
	if backend == nil {
		return nil
	}

	assetID := payload.AssetID
	if assetID <= 0 {
		assetID = asset.AssetID
	}
	libraryID := payload.LibraryID
	if libraryID <= 0 {
		libraryID = asset.LibraryID
	}
	relPath := payload.RelPath
	if relPath == "" {
		relPath = asset.RelPath
	}
	mediaRev := payload.MediaRevision
	if mediaRev <= 0 {
		mediaRev = asset.MediaRevision
	}

	// 1. Authoritative Rust media probe (if pending).
	var (
		probedChapters   []probe.ChapterFacts
		alreadyProbed    bool
		probeFailed      bool
		probeInvalidated bool
		inlineSubIndices []int
		inlineSubItemID  int64
	)
	if payload.NeedsProbe && deps.Analyzer != nil && asset.AssetID > 0 &&
		(asset.ProbeSource == probe.SourcePending || (asset.ProbeSource == "" && asset.Video == nil && len(asset.AudioTracks) == 0)) {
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
		if probeErr != nil {
			if !probeRes.Updated && !probeRes.ObservedNonPending {
				return probeErr
			}
			// The analyzer recorded or observed a terminal probe failure. Local sidecars still apply.
			asset.ProbeSource = probe.SourceFailed
			probeFailed = true
			probeInvalidated = len(probeRes.ItemIDs) > 0
			if deps.Logger != nil {
				deps.Logger.Warn("background rust media probe failed",
					"asset_id", asset.AssetID, "rel_path", asset.RelPath, "err", probeErr)
			}
		} else if probeRes.Updated {
			alreadyProbed = true
			probedChapters = probeRes.Facts.Chapters
			inlineSubIndices = probeRes.EmbeddedSubIndices
			inlineSubItemID = probeRes.PrimaryItemID
			if probeRes.Facts.DurationMS > 0 {
				asset.DurationMS = probeRes.Facts.DurationMS
			}
			if probeRes.PrimaryItemID > 0 && asset.ItemID <= 0 {
				asset.ItemID = probeRes.PrimaryItemID
			}
		}
	}

	// 2. Sidecar + embedded subtitle/font extraction within the same disk wake-up.
	var subChanged bool
	mergedEmbedded := mergeUniqueInts(payload.EmbeddedStreamIndices, inlineSubIndices)
	if len(mergedEmbedded) == 0 && asset.ProbeSource != probe.SourcePending && asset.ProbeSource != probe.SourceFailed {
		mergedEmbedded = deriveUnextractedEmbeddedSubIndices(asset)
	}
	if assetID > 0 && deps.Subtitles != nil && (payload.SidecarSubtitles != nil || len(mergedEmbedded) > 0) {
		subPayload := ingest.SubtitleExtractPayload{
			LibraryID:             libraryID,
			ItemID:                firstPositiveInt64(payload.ItemID, inlineSubItemID, asset.ItemID),
			AssetID:               assetID,
			RelPath:               relPath,
			MediaRevision:         mediaRev,
			EmbeddedStreamIndices: mergedEmbedded,
			SidecarSubtitles:      payload.SidecarSubtitles,
			SubtitleDigest:        payload.SubtitleDigest,
		}
		if subPayload.SidecarSubtitles != nil {
			sidecarUpdated, err := deps.Subtitles.IngestSidecarSubtitles(ctx, backend, subPayload, deps.ExternalSubtitleStore, maxSubtitleBytes)
			if err != nil {
				return err
			}
			if sidecarUpdated {
				subChanged = true
			}
		}
		if len(subPayload.EmbeddedStreamIndices) > 0 && deps.ExternalSubtitleStore != nil {
			embUpdated, embErr := deps.Subtitles.ExtractEmbeddedSubtitles(ctx, backend, subPayload, deps.ExternalSubtitleStore, maxSubtitleBytes)
			if embErr != nil {
				return embErr
			}
			if embUpdated {
				subChanged = true
			}
		}
	}

	// 3. Container chapter promotion and fast Intro/Credits marker analysis.
	var markersChanged bool
	if deps.Analyzer != nil && asset.AssetID > 0 && asset.ProbeSource != probe.SourceFailed {
		chapters := probedChapters
		if !alreadyProbed && len(chapters) == 0 {
			chapters = loadExistingContainerChapters(ctx, deps.Catalog, firstPositiveInt64(payload.ItemID, inlineSubItemID, asset.ItemID), asset.AssetID)
		}
		markersUpdated, mErr := deps.Analyzer.AnalyzeChaptersAndMarkers(
			ctx,
			asset.AssetID,
			backend,
			asset.RelPath,
			asset.DurationMS,
			chapters,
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
			markersChanged = true
		}
	}

	// 4. Local sidecar NFO metadata and artwork import.
	if len(payload.SidecarItems) > 0 && deps.Metadata != nil {
		for _, item := range payload.SidecarItems {
			if item.ItemID <= 0 || item.RelPath == "" {
				continue
			}
			hints := metadata.SidecarHints{
				Known:         item.SidecarHintsKnown,
				MetadataPaths: item.SidecarMetadata,
				PosterPaths:   item.SidecarPosters,
				BackdropPaths: item.SidecarBackdrops,
			}
			if _, err := deps.Metadata.ImportSidecarWithHints(ctx, item.ItemID, backend, item.RelPath, hints); err != nil {
				if !errors.Is(err, metadata.ErrNotFound) {
					return err
				}
				if !item.SidecarOnly {
					if scrapeErr := runOnlineScrapeWithDeps(ctx, deps, item, targetKind); scrapeErr != nil {
						return scrapeErr
					}
				}
			}
		}
	}

	// 5. Single consolidated CatalogDelta invalidation for probe/subtitles/markers.
	needFailInvalidation := probeFailed && !probeInvalidated
	if (subChanged || markersChanged || needFailInvalidation) && libraryID > 0 && assetID > 0 {
		itemID := firstPositiveInt64(payload.ItemID, inlineSubItemID, asset.ItemID)
		if itemID <= 0 {
			itemID = resolveAssetItemID(ctx, assetID, deps.ExternalSubtitleStore, deps.AssetItemIDResolver)
		}
		reason := defaultReason
		if reason == "" {
			reason = "asset_local_ingest"
		}
		if needFailInvalidation && !subChanged && !markersChanged {
			reason = "rust_probe_failed"
		} else if subChanged && !markersChanged && (!alreadyProbed || reason == "probe_media") {
			reason = "subtitle_extract"
		}
		if deps.AssetResolver != nil || deps.Catalog != nil {
			InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.Notifier, assetID, libraryID, itemID, reason)
		} else if deps.Notifier != nil {
			var itemIDs []int64
			if itemID > 0 {
				itemIDs = []int64{itemID}
			}
			deps.Notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
				LibraryID: libraryID,
				ItemIDs:   itemIDs,
				AssetIDs:  []int64{assetID},
				Reason:    reason,
			})
		}
	}
	return nil
}
