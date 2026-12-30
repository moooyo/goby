package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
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
	StagePreviews         ingest.StagePreviewStore
	Analyzer              *media.Analyzer
	Subtitles             *media.SubtitlePipeline
	HeadCache             *storage.HeadWindowCache
	BlobGC                func(ctx context.Context) (blob.GCStats, error)
}

// classifyStorageErr marks deterministic path confinement and invalid-path
// errors permanent so neither jobs.Runner nor AssetLocalIngestSweeper wakes
// sleeping media storage with doomed retries.
func classifyStorageErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, storage.ErrOutsideRoot) || errors.Is(err, storage.ErrInvalidPath) {
		return jobs.PermanentError(err)
	}
	return err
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
			return classifyStorageErr(err)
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
					return classifyStorageErr(err)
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
				return classifyStorageErr(err)
			}
			if spErr := reconcileStagePreviews(ctx, deps, target, stats); spErr != nil && deps.Logger != nil {
				deps.Logger.Warn("stage preview reconciliation skipped", "library_id", payload.LibraryID, "err", spErr)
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
			FileStamps:    convertSidecarStamps(payload.SidecarStamps),
		}
		// Fast path: when scanner confirmed zero adjacent sidecars exist, skip
		// storage entirely and delegate directly to pure online scraping.
		if hints.Known && len(hints.MetadataPaths) == 0 && len(hints.PosterPaths) == 0 && len(hints.BackdropPaths) == 0 {
			return runOnlineScrape(ctx, payload, "")
		}
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return classifyStorageErr(err)
		}
		if _, err := deps.Metadata.ImportSidecarWithHints(ctx, payload.ItemID, target.Backend, payload.RelPath, hints); err != nil {
			if !errors.Is(err, metadata.ErrNotFound) {
				return classifyStorageErr(err)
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
				return jobs.PermanentError(fmt.Errorf("jobs: decode subtitle_extract payload: %w", err))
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
			return classifyStorageErr(err)
		}

		sidecarUpdated, err := deps.Subtitles.IngestSidecarSubtitles(ctx, target.Backend, payload, deps.ExternalSubtitleStore, maxSubtitleBytes)
		if err != nil {
			return classifyStorageErr(err)
		}
		embeddedUpdated, err := deps.Subtitles.ExtractEmbeddedSubtitles(ctx, target.Backend, payload, deps.ExternalSubtitleStore, maxSubtitleBytes)
		if err != nil {
			return classifyStorageErr(err)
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
				AssetOnly: true,
				Reason:    "subtitle_extract",
			})
		}
		return nil
	})

	deps.Runner.Register(jobs.KindProbeMedia, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.ProbeMediaPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return jobs.PermanentError(fmt.Errorf("jobs: decode probe_media payload: %w", err))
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
				return jobs.PermanentError(fmt.Errorf("jobs: decode media_analysis payload: %w", err))
			}
		}
		if payload.AssetID <= 0 || deps.Blobs == nil || deps.Analyzer == nil {
			return nil
		}
		return classifyStorageErr(deps.Analyzer.RunMediaAnalysis(ctx, payload, deps.TargetResolver, deps.ExternalSubtitleStore))
	})

	deps.Runner.Register(jobs.KindBlobGC, func(ctx context.Context, _ jobs.Job) error {
		if deps.BlobGC == nil {
			return nil
		}
		stats, err := deps.BlobGC(ctx)
		if err != nil {
			return err
		}
		if deps.Logger != nil {
			deps.Logger.Info("blob gc completed",
				"live_keys", stats.LiveKeyCount,
				"deleted", stats.Deleted,
				"reclaimed_bytes", stats.ReclaimedBytes,
				"duration_ms", stats.Duration.Milliseconds(),
			)
		}
		return nil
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

func isMKVContainerHint(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mkv", "matroska", "webm", "mka", "mks":
		return true
	default:
		return false
	}
}

func isASSSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "ass", "ssa", "s_text/ass", "s_text/ssa", "s_ass", "s_ssa":
		return true
	default:
		return false
	}
}

func hasEmbeddedASSTrack(asset media.AssetMeta, probed []probe.StreamFacts) bool {
	for _, st := range probed {
		if st.Kind == probe.KindSubtitle && isASSSubtitleCodec(st.Codec) {
			return true
		}
	}
	for _, st := range asset.Subtitles {
		if !st.IsExternal && isASSSubtitleCodec(st.Codec) {
			return true
		}
	}
	return false
}

func hasFontAttachmentMeta(asset media.AssetMeta) bool {
	for _, att := range asset.Attachments {
		if strings.TrimSpace(att.BlobKey) == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(att.Filename), media.TrickplayBIFFilename) {
			continue
		}
		return true
	}
	return false
}

func stagePreviewRecordsEqual(a, b []ingest.StagePreviewRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// reconcileStagePreviews indexes .goby-previews/<itemId>/ clips discovered
// during a library scan into catalog_items.stage_previews and caches their
// bytes in DerivedBlobs so Home/Detail stage previews stay strictly hot-plane.
func reconcileStagePreviews(ctx context.Context, deps Deps, target ingest.LibraryTarget, stats ingest.ScanStats) error {
	if deps.StagePreviews == nil || deps.Blobs == nil || target.Backend == nil || target.LibraryID <= 0 {
		return nil
	}
	fullPreviewWalk := stats.CompleteEnumeration && (target.Prefix == "" || target.Prefix == storage.StagePreviewDir)
	if len(stats.StagePreviews) == 0 && !fullPreviewWalk {
		return nil
	}

	existingByItem, err := deps.StagePreviews.ListLibraryStagePreviews(ctx, target.LibraryID)
	if err != nil {
		return err
	}
	if len(stats.StagePreviews) == 0 && len(existingByItem) == 0 {
		return nil
	}

	discoveredByItem := make(map[int64][]ingest.DiscoveredStagePreview)
	for _, dp := range stats.StagePreviews {
		discoveredByItem[dp.ItemID] = append(discoveredByItem[dp.ItemID], dp)
	}

	var changedItems []int64
	for itemID, files := range discoveredByItem {
		slices.SortFunc(files, func(a, b ingest.DiscoveredStagePreview) int {
			return strings.Compare(a.Slug, b.Slug)
		})
		prevBySlug := make(map[string]ingest.StagePreviewRecord, len(existingByItem[itemID]))
		for _, rec := range existingByItem[itemID] {
			prevBySlug[rec.Slug] = rec
		}

		next := make([]ingest.StagePreviewRecord, 0, len(files))
		seenSlug := make(map[string]struct{}, len(files))
		for _, dp := range files {
			if _, dup := seenSlug[dp.Slug]; dup {
				continue
			}
			seenSlug[dp.Slug] = struct{}{}

			if prev, ok := prevBySlug[dp.Slug]; ok &&
				!prev.IsGenerated() &&
				prev.Size == dp.Size &&
				prev.MtimeNS == dp.MtimeNS &&
				prev.ETag == dp.ETag &&
				blob.IsValidKey(prev.BlobKey) {
				if _, statErr := deps.Blobs.Stat(ctx, prev.BlobKey); statErr == nil {
					next = append(next, prev)
					continue
				}
			}

			rc, openErr := target.Backend.OpenRange(ctx, dp.RelPath, 0, dp.MaxBytes+1)
			if openErr != nil {
				if errors.Is(openErr, storage.ErrNotFound) {
					continue
				}
				return classifyStorageErr(openErr)
			}
			raw, readErr := io.ReadAll(io.LimitReader(rc, dp.MaxBytes+1))
			_ = rc.Close()
			if readErr != nil {
				return readErr
			}
			if len(raw) == 0 || int64(len(raw)) > dp.MaxBytes {
				continue
			}
			key, _, putErr := deps.Blobs.Put(ctx, bytes.NewReader(raw))
			if putErr != nil {
				return putErr
			}
			next = append(next, ingest.StagePreviewRecord{
				Slug:    dp.Slug,
				BlobKey: key,
				Size:    int64(len(raw)),
				MtimeNS: dp.MtimeNS,
				ETag:    dp.ETag,
			})
		}

		keepUntouchedCurated := !fullPreviewWalk && target.Prefix != fmt.Sprintf("%s/%d", storage.StagePreviewDir, itemID)
		for _, prev := range existingByItem[itemID] {
			if _, replaced := seenSlug[prev.Slug]; replaced {
				continue
			}
			if prev.IsGenerated() || keepUntouchedCurated {
				next = append(next, prev)
			}
		}
		slices.SortFunc(next, func(a, b ingest.StagePreviewRecord) int {
			return strings.Compare(a.Slug, b.Slug)
		})

		if stagePreviewRecordsEqual(existingByItem[itemID], next) {
			continue
		}
		updated, uErr := deps.StagePreviews.UpdateItemStagePreviews(ctx, target.LibraryID, itemID, next)
		if uErr != nil {
			return uErr
		}
		if updated {
			changedItems = append(changedItems, itemID)
		}
	}

	if fullPreviewWalk {
		for itemID, existing := range existingByItem {
			if _, stillPresent := discoveredByItem[itemID]; stillPresent {
				continue
			}
			var kept []ingest.StagePreviewRecord
			for _, rec := range existing {
				if rec.IsGenerated() {
					kept = append(kept, rec)
				}
			}
			if stagePreviewRecordsEqual(existing, kept) {
				continue
			}
			updated, uErr := deps.StagePreviews.UpdateItemStagePreviews(ctx, target.LibraryID, itemID, kept)
			if uErr != nil {
				return uErr
			}
			if updated {
				changedItems = append(changedItems, itemID)
			}
		}
	}

	if len(changedItems) > 0 {
		slices.Sort(changedItems)
		if deps.Notifier != nil {
			deps.Notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
				LibraryID: target.LibraryID,
				ItemIDs:   changedItems,
				AssetOnly: true,
				Reason:    "stage_previews",
			})
		} else if deps.Catalog != nil {
			deps.Catalog.RefreshAssetItems(target.LibraryID, changedItems)
		}
	}
	return nil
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

func convertSidecarStamps(in map[string]ingest.SidecarFileStamp) map[string]metadata.SidecarFileStamp {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]metadata.SidecarFileStamp, len(in))
	for k, v := range in {
		out[k] = metadata.SidecarFileStamp{Size: v.Size, MtimeNS: v.MtimeNS}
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
	if _, scrapeErr := deps.Metadata.RunScraper(ctx, payload.ItemID, "tmdb", req); scrapeErr != nil {
		if errors.Is(scrapeErr, metadata.ErrNotFound) {
			return nil
		}
		return scrapeErr
	}
	return nil
}

// RunAssetLocalIngest executes the coalesced header-only local-disk ingest
// pipeline (Rust container probe, external sidecar subtitle ingestion, MKV
// header font attachment extraction, container chapter promotion, and local
// sidecar NFO/artwork import) invoked by ingest.AssetLocalIngestSweeper.
// Heavy full-file embedded subtitle demuxing and keyframe luma marker decoding
// are deferred to actual playback and explicit KindMediaAnalysis respectively.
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
	canSkipResolve := payload.AssetID > 0 &&
		payload.LibraryID > 0 &&
		payload.RelPath != "" &&
		payload.MediaRevision > 0 &&
		payload.ProbeSource != "" &&
		deps.TargetResolver != nil
	if canSkipResolve {
		asset = media.AssetMeta{
			AssetID:       payload.AssetID,
			LibraryID:     payload.LibraryID,
			ItemID:        payload.ItemID,
			RelPath:       payload.RelPath,
			FileSize:      payload.FileSize,
			MediaRevision: payload.MediaRevision,
			ProbeSource:   payload.ProbeSource,
		}
	} else if payload.AssetID > 0 && deps.AssetResolver != nil {
		resolved, be, err := deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, media.ErrAssetNotFound) {
				return nil
			}
			return classifyStorageErr(err)
		}
		if payload.MediaRevision > 0 && resolved.MediaRevision < payload.MediaRevision {
			if inv, ok := deps.AssetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(payload.AssetID)
				resolved, be, err = deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
				if err != nil {
					if errors.Is(err, media.ErrAssetNotFound) {
						return nil
					}
					return classifyStorageErr(err)
				}
			}
		}
		asset = resolved
		backend = be
	}
	if backend == nil && payload.LibraryID > 0 && deps.TargetResolver != nil {
		target, err := deps.TargetResolver(ctx, payload.LibraryID)
		if err != nil {
			return classifyStorageErr(err)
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
	fileSize := asset.FileSize
	if fileSize <= 0 && payload.FileSize > 0 {
		fileSize = payload.FileSize
	}
	sizedCtx := ctx
	if fileSize > 0 {
		sizedCtx = storage.WithKnownSize(sizedCtx, fileSize)
	}
	if deps.HeadCache != nil && fileSize > 0 && payload.MtimeNS > 0 {
		if head, ok := deps.HeadCache.Take(storage.HeadWindowKey{
			LibraryID: libraryID,
			RelPath:   relPath,
			Size:      fileSize,
			MtimeNS:   payload.MtimeNS,
		}); ok {
			sizedCtx = storage.WithKnownHead(sizedCtx, head)
		}
	}

	// 1. Authoritative Rust container header probe (if pending).
	previouslyProbed := asset.ProbeSource != "" && asset.ProbeSource != probe.SourcePending
	var (
		probedChapters            []probe.ChapterFacts
		probedStreams             []probe.StreamFacts
		probedAttachments         int
		probeExtractedFonts       []media.ExtractedFont
		probeFontsHandled         bool
		probeFontsPersisted       bool
		alreadyProbed             bool
		probeFailed               bool
		probeInvalidated          bool
		probeDeferredInvalidation bool
		inlineSubItemID           int64
		probedItemIDs             []int64
	)
	if payload.NeedsProbe && deps.Analyzer != nil && asset.AssetID > 0 &&
		(asset.ProbeSource == probe.SourcePending || (asset.ProbeSource == "" && asset.Video == nil && len(asset.AudioTracks) == 0)) {
		// When Step 2 will also write sidecar subtitles for this asset, defer the
		// probe's cache/projector invalidation so Step 5 emits one consolidated event.
		deferProbeInvalidate := assetID > 0 && deps.Subtitles != nil && payload.SidecarSubtitles != nil
		probeCtx := sizedCtx
		// For pure media assets (no sidecar subtitles or sidecar NFO/artwork items),
		// request atomic local_ingest_revision completion inside the same probe TX.
		if payload.SidecarSubtitles == nil && len(payload.SidecarItems) == 0 {
			probeCtx = media.WithAtomicMarkLocalIngest(probeCtx)
		}
		probeRes, probeErr := deps.Analyzer.EnsureAssetProbedDeferredInvalidate(
			probeCtx,
			asset.AssetID,
			asset.LibraryID,
			asset.RelPath,
			asset.MediaRevision,
			backend,
			media.DefaultRustProbeLimit,
			false,
			deferProbeInvalidate,
		)
		if probeErr != nil {
			if !probeRes.Updated && !probeRes.ObservedNonPending {
				return classifyStorageErr(probeErr)
			}
			// The analyzer recorded or observed a terminal probe failure. Local sidecars still apply.
			asset.ProbeSource = probe.SourceFailed
			probeFailed = true
			probedItemIDs = probeRes.ItemIDs
			probeInvalidated = !probeRes.DeferredInvalidate && len(probeRes.ItemIDs) > 0
			if deps.Logger != nil {
				deps.Logger.Warn("background rust media probe failed",
					"asset_id", asset.AssetID, "rel_path", asset.RelPath, "err", probeErr)
			}
		} else if probeRes.Updated {
			alreadyProbed = true
			probeDeferredInvalidation = probeRes.DeferredInvalidate
			probedChapters = probeRes.Facts.Chapters
			probedStreams = probeRes.Facts.Streams
			probedAttachments = probeRes.Facts.AttachmentCount
			probeExtractedFonts = probeRes.ExtractedFonts
			probeFontsHandled = probeRes.FontsHandled
			probeFontsPersisted = probeRes.FontsPersisted
			inlineSubItemID = probeRes.PrimaryItemID
			probedItemIDs = probeRes.ItemIDs
			if probeRes.Facts.Container != "" && asset.Container == "" {
				asset.Container = probeRes.Facts.Container
			}
			if probeRes.Facts.DurationMS > 0 {
				asset.DurationMS = probeRes.Facts.DurationMS
			}
			if probeRes.PrimaryItemID > 0 && asset.ItemID <= 0 {
				asset.ItemID = probeRes.PrimaryItemID
			}
		} else if probeRes.ObservedNonPending {
			alreadyProbed = true
			probeDeferredInvalidation = probeRes.DeferredInvalidate
			probeFontsHandled = probeRes.FontsHandled
			probedItemIDs = probeRes.ItemIDs
		}
	}

	// 2. External sidecar subtitles + header-only MKV font attachment extraction.
	// Full-file embedded subtitle demuxing is deferred to actual playback so
	// scanning a NAS/remote library never reads complete 50 GB media files.
	var subChanged bool
	if assetID > 0 && deps.Subtitles != nil {
		if payload.SidecarSubtitles != nil {
			subPayload := ingest.SubtitleExtractPayload{
				LibraryID:          libraryID,
				ItemID:             firstPositiveInt64(payload.ItemID, inlineSubItemID, asset.ItemID),
				AssetID:            assetID,
				RelPath:            relPath,
				MediaRevision:      mediaRev,
				SidecarSubtitles:   payload.SidecarSubtitles,
				SidecarStamps:      payload.SidecarStamps,
				SubtitleDigest:     payload.SubtitleDigest,
				SkipExistingLookup: mediaRev == 1 && alreadyProbed && !previouslyProbed,
			}
			sidecarUpdated, err := deps.Subtitles.IngestSidecarSubtitles(ctx, backend, subPayload, deps.ExternalSubtitleStore, maxSubtitleBytes)
			if err != nil {
				return classifyStorageErr(err)
			}
			if sidecarUpdated {
				subChanged = true
			}
		}
		if len(probeExtractedFonts) > 0 && !probeFontsPersisted && deps.ExternalSubtitleStore != nil {
			fontsUpdated, fontErr := deps.Subtitles.PersistExtractedFonts(ctx, assetID, probeExtractedFonts, deps.ExternalSubtitleStore)
			if fontErr != nil {
				return classifyStorageErr(fontErr)
			}
			if fontsUpdated {
				subChanged = true
			}
		} else if deps.ExternalSubtitleStore != nil &&
			asset.ProbeSource != probe.SourceFailed &&
			!probeFontsHandled &&
			!previouslyProbed &&
			isMKVContainerHint(asset.Container, relPath) &&
			hasEmbeddedASSTrack(asset, probedStreams) &&
			!hasFontAttachmentMeta(asset) &&
			(!alreadyProbed || probedAttachments > 0) {
			fontsUpdated, fontErr := deps.Subtitles.ExtractEmbeddedAttachments(sizedCtx, backend, assetID, relPath, deps.ExternalSubtitleStore)
			if fontErr != nil {
				return classifyStorageErr(fontErr)
			}
			if fontsUpdated {
				subChanged = true
			}
		}
	}

	// 3. Container chapter promotion (header-only; visual keyframe marker
	// detection runs only via explicit KindMediaAnalysis).
	// Assets that were already probed (either earlier or in Step 1) already had
	// their container chapters promoted and persisted by UpdateAssetProbeFacts /
	// bulkUpsertMediaAssets, so skip redundant catalog reads and marker rewrites.
	var markersChanged bool
	if deps.Analyzer != nil && asset.AssetID > 0 && asset.ProbeSource != probe.SourceFailed && !alreadyProbed && !previouslyProbed {
		chapters := probedChapters
		if len(chapters) == 0 {
			chapters = loadExistingContainerChapters(ctx, deps.Catalog, firstPositiveInt64(payload.ItemID, inlineSubItemID, asset.ItemID), asset.AssetID)
		}
		if len(chapters) > 0 || !previouslyProbed {
			markersUpdated, mErr := deps.Analyzer.PersistContainerChapters(
				sizedCtx,
				asset.AssetID,
				backend,
				asset.RelPath,
				chapters,
				alreadyProbed,
				deps.ExternalSubtitleStore,
			)
			if mErr != nil && deps.Logger != nil {
				deps.Logger.Debug("background container chapter promotion skipped",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"err", mErr,
				)
			}
			if markersUpdated {
				markersChanged = true
			}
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
				FileStamps:    convertSidecarStamps(item.SidecarStamps),
			}
			if _, err := deps.Metadata.ImportSidecarWithHints(ctx, item.ItemID, backend, item.RelPath, hints); err != nil {
				if !errors.Is(err, metadata.ErrNotFound) {
					return classifyStorageErr(err)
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
	if (subChanged || markersChanged || needFailInvalidation || probeDeferredInvalidation) && libraryID > 0 && assetID > 0 {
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
			if len(probedItemIDs) > 0 {
				media.InvalidateAssetWithKnownItems(ctx, deps.AssetResolver, deps.Catalog, deps.Notifier, assetID, libraryID, probedItemIDs, reason)
			} else {
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.Notifier, assetID, libraryID, itemID, reason)
			}
		} else if deps.Notifier != nil {
			var itemIDs []int64
			if itemID > 0 {
				itemIDs = []int64{itemID}
			}
			deps.Notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
				LibraryID: libraryID,
				ItemIDs:   itemIDs,
				AssetIDs:  []int64{assetID},
				AssetOnly: true,
				Reason:    reason,
			})
		}
	}
	return nil
}
