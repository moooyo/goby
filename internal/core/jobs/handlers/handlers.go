package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	DefaultBlobGCInterval  = 24 * time.Hour
	BlobGCResourceKey      = "global"
	MaxMetadataExportBytes = blob.DefaultMaxBlobBytes
)

// MediaAnalysisPayload is the JSON payload for jobs.KindMediaAnalysis.
type MediaAnalysisPayload = media.AnalysisPayload

// MetadataExportPayload is the JSON payload for jobs.KindMetadataExport. Upon
// completion, BlobKey, SizeBytes, and ExportedAt are written back to the job
// payload so administrators can retrieve the export from GET /admin/v1/jobs.
type MetadataExportPayload struct {
	LibraryID  int64  `json:"library_id"`
	Codec      string `json:"codec"`
	BlobKey    string `json:"blob_key,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
	ExportedAt string `json:"exported_at,omitempty"`
}

// Deps supplies the clean-room core and platform dependencies required to
// register all homogeneous background job handlers on a jobs.Runner.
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
	EventBus bus.Bus

	AssetResolver         media.AssetResolver
	IndexBuilder          media.MediaIndexBuilder
	TargetResolver        media.LibraryTargetResolver
	LiveBlobLister        media.LiveBlobKeyLister
	RunBlobGC             func(context.Context, time.Time, time.Duration) error
	ExternalSubtitleStore media.ExternalSubtitleStore
	MediaIndexStore       media.MediaIndexStore
	AssetItemIDResolver   media.AssetItemIDResolver
	Analyzer              *media.Analyzer
	Subtitles             *media.SubtitlePipeline
}

// BoundedFileWriter wraps an io.Writer and aborts writes once Limit bytes have
// been exceeded.
type BoundedFileWriter struct {
	W       io.Writer
	Limit   int64
	Written int64
}

func (b *BoundedFileWriter) Write(p []byte) (int, error) {
	if b.Limit > 0 && b.Written+int64(len(p)) > b.Limit {
		return 0, fmt.Errorf("metadata export exceeds %d byte limit", b.Limit)
	}
	n, err := b.W.Write(p)
	b.Written += int64(n)
	return n, err
}

// InvalidateAssetAndItems performs targeted local and cross-node DetailCache +
// AssetResolver invalidation for all catalog items referencing assetID.
func InvalidateAssetAndItems(
	ctx context.Context,
	assetResolver media.AssetResolver,
	cat *catalog.Service,
	eventBus bus.Bus,
	assetID, libraryID, fallbackItemID int64,
	reason string,
) {
	media.InvalidateAssetAndItems(ctx, assetResolver, cat, eventBus, assetID, libraryID, fallbackItemID, reason)
}

// OnIndexMiss publishes the already validated foreground index, then schedules
// chapter/subtitle work independently. On publication failure the job repairs it.
func OnIndexMiss(deps Deps) func(context.Context, media.AssetMeta, []byte) {
	return func(missCtx context.Context, asset media.AssetMeta, raw []byte) {
		if deps.Runner == nil || asset.AssetID <= 0 {
			return
		}
		if deps.Blobs != nil && deps.MediaIndexStore != nil && len(raw) > 0 {
			ctx, cancel := context.WithTimeout(missCtx, 10*time.Second)
			key, _, err := deps.Blobs.Put(ctx, bytes.NewReader(raw))
			if err == nil {
				err = deps.MediaIndexStore.SetMediaIndexBlob(ctx, asset.AssetID, asset.MediaRevision, key, int16(cmaf.IndexFormatVersion))
			}
			if err == nil {
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.EventBus, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
			} else if deps.Logger != nil {
				deps.Logger.Warn("publish foreground index failed", "asset_id", asset.AssetID, "err", err)
			}
			cancel()
		}
		enqCtx, cancel := context.WithTimeout(missCtx, 5*time.Second)
		defer cancel()
		_, _, enqErr := deps.Runner.Enqueue(enqCtx, jobs.EnqueueRequest{
			Kind:        jobs.KindBuildMediaIndex,
			ResourceKey: fmt.Sprintf("asset:%d:rev:%d", asset.AssetID, asset.MediaRevision),
			Priority:    130,
			Payload: ingest.BuildMediaIndexPayload{
				LibraryID:     asset.LibraryID,
				AssetID:       asset.AssetID,
				RelPath:       asset.RelPath,
				MediaRevision: asset.MediaRevision,
			},
		})
		if enqErr != nil && !errors.Is(enqErr, context.Canceled) && deps.Logger != nil {
			deps.Logger.Warn("enqueue build_media_index on miss failed",
				"node_id", deps.NodeID,
				"asset_id", asset.AssetID,
				"err", enqErr,
			)
		}
	}
}

// RunPeriodicBlobGC enqueues a global blob_gc job on interval until ctx is canceled.
func RunPeriodicBlobGC(ctx context.Context, runner *jobs.Runner, interval time.Duration, logger *slog.Logger, nodeID string) {
	if runner == nil {
		return
	}
	if interval <= 0 {
		interval = DefaultBlobGCInterval
	}
	tk := time.NewTicker(interval)
	defer tk.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tk.C:
			enqCtx, enqCancel := context.WithTimeout(ctx, 10*time.Second)
			_, _, err := runner.Enqueue(enqCtx, jobs.EnqueueRequest{
				Kind:        jobs.KindBlobGC,
				ResourceKey: BlobGCResourceKey,
				Priority:    200,
			})
			enqCancel()
			if err != nil && !errors.Is(err, context.Canceled) && logger != nil {
				logger.Warn("periodic blob_gc enqueue failed", "node_id", nodeID, "err", err)
			}
		}
	}
}

// RegisterAll registers all homogeneous background job handlers on deps.Runner.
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
		target.ResetCursor = payload.Force
		stats, err := deps.Scanner.ScanLibrary(ctx, target)
		if err != nil {
			return err
		}
		if deps.Catalog != nil {
			smallDelta := !payload.Force && stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 && len(stats.ItemIDs) <= 32
			if payload.Force || stats.MarkedMissing > 0 || (stats.Upserted > 0 && !smallDelta) {
				_ = deps.Catalog.RefreshLibrary(ctx, payload.LibraryID)
			} else if smallDelta && deps.EventBus == nil {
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

	// Restored jobs refer to an immutable revision, never a replacement at
	// the same path. Missing execution dependencies must not report success.
	checkRestoredAsset := func(ctx context.Context, id int64, revision int32, path string) error {
		if deps.AssetResolver == nil {
			return errors.New("restore: no asset resolver")
		}
		asset, _, err := deps.AssetResolver.ResolveAsset(ctx, id)
		if err != nil {
			return err
		}
		if asset.MediaRevision != revision || asset.RelPath != path {
			return jobs.PermanentError(fmt.Errorf("restore: asset %d changed before rebuild", id))
		}
		return nil
	}

	deps.Runner.Register(jobs.KindSubtitleExtract, func(ctx context.Context, job jobs.Job) error {
		const maxSubtitleBytes = 8 << 20
		var payload ingest.SubtitleExtractPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode subtitle_extract payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || deps.TargetResolver == nil || deps.Blobs == nil || deps.Subtitles == nil {
			if payload.RestoreRequired {
				return errors.New("jobs: restored subtitle extraction unavailable")
			}
			return nil
		}
		if len(payload.SidecarSubtitles) == 0 && len(payload.EmbeddedStreamIndices) == 0 && len(payload.RequiredAttachments) == 0 {
			return nil
		}
		if payload.RestoreRequired {
			if err := checkRestoredAsset(ctx, payload.AssetID, payload.MediaRevision, payload.RelPath); err != nil {
				return err
			}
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

		if payload.RestoreRequired && !embeddedUpdated {
			return errors.New("jobs: restored extraction produced no assets")
		}
		if (sidecarUpdated || embeddedUpdated) && deps.EventBus != nil && payload.LibraryID > 0 {
			itemID := payload.ItemID
			if itemID <= 0 {
				itemID = resolveAssetItemID(ctx, payload.AssetID, deps.ExternalSubtitleStore, deps.AssetItemIDResolver)
			}
			ev := map[string]any{
				"library_id": payload.LibraryID,
				"asset_id":   payload.AssetID,
				"reason":     "subtitle_extract",
			}
			if itemID > 0 {
				ev["item_id"] = itemID
			}
			_ = bus.PublishCatalogWakeup(ctx, deps.EventBus, ev)
		}
		return nil
	})

	deps.Runner.Register(jobs.KindBlobGC, func(ctx context.Context, job jobs.Job) error {
		if deps.Blobs == nil || (deps.RunBlobGC == nil && deps.LiveBlobLister == nil) {
			return nil
		}
		var payload struct {
			GracePeriodSeconds int64 `json:"grace_period_seconds,omitempty"`
		}
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode blob_gc payload: %w", err)
			}
		}
		grace := blob.DefaultGCGracePeriod
		if payload.GracePeriodSeconds > 0 {
			grace = time.Duration(payload.GracePeriodSeconds) * time.Second
		}
		if deps.RunBlobGC != nil {
			return deps.RunBlobGC(ctx, nowFn().UTC(), grace)
		}
		liveKeys, err := deps.LiveBlobLister(ctx)
		if err != nil {
			return err
		}
		_, err = blob.MarkAndSweep(ctx, deps.Blobs, liveKeys, nowFn().UTC(), grace)
		return err
	})

	deps.Runner.Register(jobs.KindBuildMediaIndex, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.BuildMediaIndexPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode build_media_index payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || deps.Blobs == nil || deps.AssetResolver == nil {
			if payload.RestoreRequired {
				return errors.New("restore: no media index dependencies")
			}
			return nil
		}

		asset, backend, err := deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if !payload.RestoreRequired && errors.Is(err, media.ErrAssetNotFound) {
				return nil
			}
			return err
		}
		if payload.RestoreRequired && (asset.MediaRevision != payload.MediaRevision || asset.RelPath != payload.RelPath || backend == nil || deps.MediaIndexStore == nil) {
			return fmt.Errorf("restore: media index target %d changed or unavailable", payload.AssetID)
		}
		if payload.MediaRevision > 0 && asset.MediaRevision < payload.MediaRevision {
			if inv, ok := deps.AssetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(payload.AssetID)
				asset, backend, err = deps.AssetResolver.ResolveAsset(ctx, payload.AssetID)
				if err != nil {
					if !payload.RestoreRequired && errors.Is(err, media.ErrAssetNotFound) {
						return nil
					}
					return err
				}
			}
		}
		if backend == nil {
			return nil
		}

		// Phase 2 authoritative Rust media probe (+ fused goby.idx.v2 build in
		// one helper IPC round-trip when backed by the warm Rust pool), followed
		// immediately by inline embedded subtitle/font extraction so all origin
		// reads for this asset complete within a single disk wake-up window.
		var (
			probedChapters        []probe.ChapterFacts
			alreadyProbed         bool
			fusedIndexBlob        []byte
			fusedIndexUnsupported bool
			inlineSubIndices      []int
			inlineSubItemID       int64
		)
		if deps.Analyzer != nil && (asset.ProbeSource == probe.SourcePending || (asset.ProbeSource == "" && asset.Video == nil && len(asset.AudioTracks) == 0)) {
			probeRes, probeErr := deps.Analyzer.EnsureAssetProbedEx(
				ctx,
				asset.AssetID,
				asset.LibraryID,
				asset.RelPath,
				asset.MtimeNS,
				asset.MediaRevision,
				backend,
				media.DefaultRustProbeLimit,
				true,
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
				fusedIndexBlob = probeRes.IndexBlob
				fusedIndexUnsupported = probeRes.IndexUnsupported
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
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.EventBus, asset.AssetID, asset.LibraryID, inlineSubItemID, "subtitle_extract")
			}
		}

		// Extract/promote container chapters and run fast background Intro/Credits
		// detection for full-length videos (>= 3 minutes) regardless of whether the
		// container/codec supports Tier 1 CMAF remux indexing.
		markersUpdated := false
		if deps.Analyzer != nil {
			var mErr error
			markersUpdated, mErr = deps.Analyzer.AnalyzeChaptersAndMarkers(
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
		}

		if !media.IsCMAFIndexableContainer(asset.Container, asset.RelPath) {
			if payload.RestoreRequired {
				return cmaf.ErrUnsupported
			}
			if markersUpdated {
				InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.EventBus, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
			}
			return nil
		}

		publishMarkersIfUpdated := func() {
			if !markersUpdated {
				return
			}
			InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.EventBus, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
		}

		// A foreground miss may have completed before this job acquired its lease.
		// Do not skip marker analysis or reuse an invalid or missing CAS reference.
		if !alreadyProbed && asset.IndexBlobKey != "" && asset.IndexVersion == int16(cmaf.IndexFormatVersion) {
			video, audios := media.ResolveIndexTrackSelection(asset)
			if _, _, ok := media.LoadIndexBlob(ctx, deps.Blobs, asset, video, audios); ok {
				publishMarkersIfUpdated()
				return nil
			}
		}
		var raw []byte
		switch {
		case len(fusedIndexBlob) > 0:
			raw = fusedIndexBlob
		case fusedIndexUnsupported:
			if payload.RestoreRequired {
				return cmaf.ErrUnsupported
			}
			publishMarkersIfUpdated()
			return nil
		default:
			if deps.IndexBuilder == nil {
				if payload.RestoreRequired {
					return media.ErrIndexBuilderUnavailable
				}
				publishMarkersIfUpdated()
				return nil
			}
			videoIdx, audioIdxs := media.ResolveIndexTrackSelection(asset)
			var buildErr error
			raw, buildErr = deps.IndexBuilder.BuildMediaIndex(
				ctx,
				backend,
				asset.RelPath,
				asset.MtimeNS,
				videoIdx,
				audioIdxs,
			)
			if buildErr != nil {
				if payload.RestoreRequired {
					return buildErr
				}
				if errors.Is(buildErr, storage.ErrNotFound) {
					return nil
				}
				if errors.Is(buildErr, cmaf.ErrUnsupported) || errors.Is(buildErr, media.ErrIndexBuilderUnavailable) {
					publishMarkersIfUpdated()
					return nil
				}
				return buildErr
			}
		}

		if payload.RestoreRequired && len(raw) == 0 {
			return fmt.Errorf("restore: empty index for asset %d", asset.AssetID)
		}
		blobKey, _, err := deps.Blobs.Put(ctx, bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("jobs: store media index blob for asset %d: %w", asset.AssetID, err)
		}

		if deps.MediaIndexStore != nil {
			if err := deps.MediaIndexStore.SetMediaIndexBlob(ctx, asset.AssetID, asset.MediaRevision, blobKey, int16(cmaf.IndexFormatVersion)); err != nil {
				return fmt.Errorf("jobs: persist media index blob key for asset %d: %w", asset.AssetID, err)
			}
		}

		InvalidateAssetAndItems(ctx, deps.AssetResolver, deps.Catalog, deps.EventBus, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
		return nil
	})

	deps.Runner.Register(jobs.KindMediaAnalysis, func(ctx context.Context, job jobs.Job) error {
		var payload MediaAnalysisPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode media_analysis payload: %w", err)
			}
		}
		if payload.RestoreRequired {
			if deps.Blobs == nil || deps.Analyzer == nil {
				return errors.New("restore: trickplay dependencies unavailable")
			}
			if err := checkRestoredAsset(ctx, payload.AssetID, payload.MediaRevision, payload.RelPath); err != nil {
				return err
			}
		}
		if payload.AssetID <= 0 || deps.Blobs == nil || deps.Analyzer == nil {
			return nil
		}
		return deps.Analyzer.RunMediaAnalysis(ctx, payload, deps.TargetResolver, deps.ExternalSubtitleStore)
	})

	deps.Runner.RegisterResult(jobs.KindMetadataExport, func(ctx context.Context, job jobs.Job) (json.RawMessage, error) {
		var payload MetadataExportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return nil, fmt.Errorf("jobs: decode metadata_export payload: %w", err)
			}
		}
		if payload.LibraryID <= 0 {
			return nil, errors.New("jobs: metadata_export requires positive library_id")
		}
		if deps.Metadata == nil || deps.Blobs == nil {
			return nil, errors.New("jobs: metadata export dependencies unavailable")
		}
		codec := strings.ToLower(strings.TrimSpace(payload.Codec))
		if codec == "" {
			codec = "goby"
		}
		if _, ok := deps.Metadata.Registry().Get(codec); !ok {
			return nil, fmt.Errorf("jobs: %w: %q", metacodec.ErrUnknownCodec, codec)
		}

		tmpFile, err := os.CreateTemp("", "goby-meta-export-*.tar.gz")
		if err != nil {
			return nil, fmt.Errorf("jobs: create metadata export temp file: %w", err)
		}
		tmpPath := tmpFile.Name()
		defer func() {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}()

		bw := &BoundedFileWriter{W: tmpFile, Limit: MaxMetadataExportBytes}
		if err := deps.Metadata.ExportLibraryArchive(ctx, payload.LibraryID, codec, bw); err != nil {
			return nil, fmt.Errorf("jobs: export metadata archive for library %d: %w", payload.LibraryID, err)
		}
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return nil, fmt.Errorf("jobs: rewind metadata export temp file: %w", err)
		}

		blobKey, sizeBytes, err := deps.Blobs.Put(ctx, tmpFile)
		if err != nil {
			return nil, fmt.Errorf("jobs: store metadata export blob for library %d: %w", payload.LibraryID, err)
		}

		resultPayload := MetadataExportPayload{
			LibraryID:  payload.LibraryID,
			Codec:      codec,
			BlobKey:    blobKey,
			SizeBytes:  sizeBytes,
			ExportedAt: nowFn().UTC().Format(time.RFC3339),
		}
		return json.Marshal(resultPayload)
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
