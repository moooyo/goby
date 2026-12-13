package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultBlobGCInterval = 24 * time.Hour
	blobGCResourceKey     = "global"
	maxAttachmentBytes    = 32 << 20 // 32 MiB per embedded font attachment

	defaultTrickplayIntervalMS uint32 = 10_000
	minTrickplayIntervalMS     uint32 = 1_000
	maxTrickplayIntervalMS     uint32 = 600_000
	maxTrickplayFrames                = 1440
	maxTrickplayFrameBytes            = 512 << 10 // 512 KiB per 320px JPEG frame
	maxTrickplayBIFBytes              = 32 << 20  // 32 MiB per BIF archive
	maxMetadataExportBytes            = blob.DefaultMaxBlobBytes
)

// MediaAttachmentStore optionally persists extracted embedded asset attachments
// (such as ASS font files or trickplay.bif archives) into media_attachments.
type MediaAttachmentStore interface {
	UpsertMediaAttachments(ctx context.Context, assetID int64, attachments []catalog.MediaAttachment) error
}

// MediaMarkerStore optionally persists extracted container chapter markers into
// media_markers.
type MediaMarkerStore interface {
	ReplaceContainerChapters(ctx context.Context, assetID int64, chapters []probe.ChapterFacts) error
}

// MediaAnalysisPayload is the JSON payload for jobs.KindMediaAnalysis.
type MediaAnalysisPayload struct {
	AssetID    int64  `json:"asset_id"`
	LibraryID  int64  `json:"library_id,omitempty"`
	RelPath    string `json:"rel_path,omitempty"`
	IntervalMS uint32 `json:"interval_ms,omitempty"`
}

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

// EmbeddedSubtitleCodecUpdater optionally persists both the extracted blob key
// and updated codec on an embedded subtitle stream when conversion occurs
// (for example mov_text or subrip -> webvtt).
type EmbeddedSubtitleCodecUpdater interface {
	SetEmbeddedSubtitleBlobAndCodec(ctx context.Context, assetID int64, streamIndex int, blobKey, codec string) error
}

// AssetItemIDResolver optionally resolves a media_assets.id to its owning catalog item_id.
type AssetItemIDResolver interface {
	ResolveAssetItemID(ctx context.Context, assetID int64) (int64, error)
}

const defaultKeyRingSyncInterval = 60 * time.Second

// invalidateAssetAndItems performs targeted local & cross-node DetailCache +
// AssetResolver invalidation for all catalog items referencing assetID (across
// both media_versions and playable_segments) without triggering a full-library
// RefreshLibrary wipe or leaving peer DetailCaches stale.
func (n *Node) invalidateAssetAndItems(ctx context.Context, assetID, libraryID int64, fallbackItemID int64, reason string) {
	if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok && assetID > 0 {
		inv.InvalidateAsset(assetID)
	}
	var itemIDs []int64
	if r, ok := n.assetResolver.(interface {
		ResolveAssetItemIDs(context.Context, int64) ([]int64, error)
	}); ok && assetID > 0 {
		if resolved, err := r.ResolveAssetItemIDs(ctx, assetID); err == nil && len(resolved) > 0 {
			itemIDs = resolved
		}
	}
	if len(itemIDs) == 0 && fallbackItemID > 0 {
		itemIDs = []int64{fallbackItemID}
	}
	if n.catalog != nil {
		for _, id := range itemIDs {
			if id > 0 {
				n.catalog.InvalidateDetail(id)
			}
		}
	}
	if n.eventBus != nil {
		payload := map[string]any{
			"asset_id":   assetID,
			"library_id": libraryID,
			"asset_only": true,
			"reason":     reason,
		}
		if len(itemIDs) > 0 {
			payload["item_ids"] = itemIDs
		}
		_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, payload)
	}
}

func (n *Node) startPeriodicJobs(ctx context.Context) {
	runBlobGC := n.blobs != nil && n.liveBlobLister != nil && n.jobsRunner != nil
	runKeySync := n.keyStore != nil
	if !runBlobGC && !runKeySync {
		return
	}

	bgCtx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	n.bgCancel = cancel
	n.mu.Unlock()

	if runBlobGC {
		interval := n.blobGCInterval
		if interval <= 0 {
			interval = defaultBlobGCInterval
		}
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			tk := time.NewTicker(interval)
			defer tk.Stop()
			for {
				select {
				case <-bgCtx.Done():
					return
				case <-tk.C:
					enqCtx, enqCancel := context.WithTimeout(bgCtx, 10*time.Second)
					_, _, err := n.jobsRunner.Enqueue(enqCtx, jobs.EnqueueRequest{
						Kind:        jobs.KindBlobGC,
						ResourceKey: blobGCResourceKey,
						Priority:    200,
					})
					enqCancel()
					if err != nil && !errors.Is(err, context.Canceled) {
						n.logger.Warn("periodic blob_gc enqueue failed", "node_id", n.cfg.NodeID, "err", err)
					}
				}
			}
		}()
	}

	if runKeySync {
		n.bgWG.Add(1)
		go func() {
			defer n.bgWG.Done()
			tk := time.NewTicker(defaultKeyRingSyncInterval)
			defer tk.Stop()
			for {
				select {
				case <-bgCtx.Done():
					return
				case <-tk.C:
					syncCtx, syncCancel := context.WithTimeout(bgCtx, 5*time.Second)
					err := n.syncKeyRingsFromStore(syncCtx, false)
					syncCancel()
					if err != nil && !errors.Is(err, context.Canceled) {
						n.logger.Warn("periodic key ring reconciliation failed", "node_id", n.cfg.NodeID, "err", err)
					}
				}
			}
		}()
	}
}

func (n *Node) stopPeriodicJobs() {
	n.mu.Lock()
	cancel := n.bgCancel
	n.bgCancel = nil
	n.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	n.bgWG.Wait()
}

func (n *Node) registerJobHandlers(
	targetResolver LibraryTargetResolver,
	liveBlobLister LiveBlobKeyLister,
	subStore ExternalSubtitleStore,
	indexStore MediaIndexStore,
) {
	n.jobsRunner.Register(jobs.KindLibraryScan, func(ctx context.Context, job jobs.Job) error {
		var payload struct {
			LibraryID int64  `json:"library_id"`
			Prefix    string `json:"prefix,omitempty"`
			Force     bool   `json:"force,omitempty"`
		}
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode library_scan payload: %w", err)
			}
		}
		if payload.LibraryID <= 0 {
			return errors.New("jobs: library_scan requires positive library_id")
		}
		if targetResolver == nil {
			return errors.New("jobs: library target resolver not configured")
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		if rawPrefix := strings.TrimSpace(payload.Prefix); rawPrefix != "" {
			cleanPrefix, err := storage.CleanRelPath(rawPrefix)
			if err != nil {
				return fmt.Errorf("jobs: invalid library_scan prefix %q: %w", rawPrefix, err)
			}
			target.Prefix = cleanPrefix
		}
		stats, err := n.scanner.ScanLibrary(ctx, target)
		if err != nil {
			return err
		}
		if n.catalog != nil {
			smallDelta := !payload.Force && stats.MarkedMissing == 0 && len(stats.ItemIDs) > 0 && len(stats.ItemIDs) <= 32
			if payload.Force || stats.MarkedMissing > 0 || (stats.Upserted > 0 && !smallDelta) {
				_ = n.catalog.RefreshLibrary(ctx, payload.LibraryID)
			} else if smallDelta && n.eventBus == nil {
				_ = n.catalog.RefreshItems(ctx, payload.LibraryID, stats.ItemIDs)
			}
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindMetadataImport, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.MetadataImportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode metadata_import payload: %w", err)
			}
		}
		if payload.ItemID <= 0 || payload.RelPath == "" || targetResolver == nil {
			return nil
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}
		hints := metadata.SidecarHints{
			Known:         payload.SidecarHintsKnown,
			MetadataPaths: payload.SidecarMetadata,
			PosterPaths:   payload.SidecarPosters,
			BackdropPaths: payload.SidecarBackdrops,
		}
		if _, err := n.metadata.ImportSidecarWithHints(ctx, payload.ItemID, target.Backend, payload.RelPath, hints); err != nil {
			if !errors.Is(err, metadata.ErrNotFound) {
				return err
			}
			// No adjacent .goby.json / .nfo / artwork sidecars: automatically fall back
			// to the built-in TMDB online scraper when configured.
			if strings.TrimSpace(n.cfg.TMDBAPIKey) == "" {
				return nil
			}
			parsed := ingest.ParsePath(target.Kind, payload.RelPath)
			req := buildTMDBScrapeRequest(payload, parsed, n.cfg.TMDBLanguage)
			if existing, getErr := n.metadata.Get(ctx, payload.ItemID); getErr == nil {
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
			if _, scrapeErr := n.metadata.RunScraper(ctx, payload.ItemID, "tmdb", req); scrapeErr != nil {
				if errors.Is(scrapeErr, metadata.ErrNotFound) {
					return nil
				}
				return scrapeErr
			}
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindSubtitleExtract, func(ctx context.Context, job jobs.Job) error {
		const maxSubtitleBytes = 8 << 20
		var payload ingest.SubtitleExtractPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode subtitle_extract payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || targetResolver == nil || n.blobs == nil {
			return nil
		}
		if len(payload.SidecarSubtitles) == 0 && len(payload.EmbeddedStreamIndices) == 0 {
			return nil
		}
		target, err := targetResolver(ctx, payload.LibraryID)
		if err != nil {
			return err
		}

		sidecarUpdated, err := n.ingestSidecarSubtitles(ctx, target.Backend, payload, subStore, maxSubtitleBytes)
		if err != nil {
			return err
		}
		embeddedUpdated, err := n.extractEmbeddedSubtitles(ctx, target.Backend, payload, subStore, maxSubtitleBytes)
		if err != nil {
			return err
		}

		if (sidecarUpdated || embeddedUpdated) && n.eventBus != nil && payload.LibraryID > 0 {
			itemID := payload.ItemID
			if itemID <= 0 {
				itemID = n.resolveAssetItemID(ctx, payload.AssetID, subStore)
			}
			ev := map[string]any{
				"library_id": payload.LibraryID,
				"asset_id":   payload.AssetID,
				"reason":     "subtitle_extract",
			}
			if itemID > 0 {
				ev["item_id"] = itemID
			}
			_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, ev)
		}
		return nil
	})

	n.jobsRunner.Register(jobs.KindBlobGC, func(ctx context.Context, job jobs.Job) error {
		if n.blobs == nil || liveBlobLister == nil {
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
		liveKeys, err := liveBlobLister(ctx)
		if err != nil {
			return err
		}
		_, err = blob.MarkAndSweep(ctx, n.blobs, liveKeys, n.now().UTC(), grace)
		return err
	})

	n.jobsRunner.Register(jobs.KindBuildMediaIndex, func(ctx context.Context, job jobs.Job) error {
		var payload ingest.BuildMediaIndexPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode build_media_index payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || n.blobs == nil || n.assetResolver == nil {
			return nil
		}

		asset, backend, err := n.assetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, mediaplane.ErrAssetNotFound) {
				return nil
			}
			return err
		}
		if payload.MediaRevision > 0 && asset.MediaRevision < payload.MediaRevision {
			if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(payload.AssetID)
				asset, backend, err = n.assetResolver.ResolveAsset(ctx, payload.AssetID)
				if err != nil {
					if errors.Is(err, mediaplane.ErrAssetNotFound) {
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
		// one helper IPC round-trip when backed by the warm Rust pool).
		var (
			probedChapters        []probe.ChapterFacts
			alreadyProbed         bool
			fusedIndexBlob        []byte
			fusedIndexUnsupported bool
		)
		if asset.ProbeSource == probe.SourcePending || (asset.ProbeSource == "" && asset.Video == nil && len(asset.AudioTracks) == 0) {
			probeRes, probeErr := n.ensureAssetProbedEx(
				ctx,
				asset.AssetID,
				asset.LibraryID,
				asset.RelPath,
				asset.MtimeNS,
				asset.MediaRevision,
				backend,
				defaultRustProbeLimit,
				true,
			)
			if probeErr != nil && n.logger != nil {
				n.logger.Warn("background rust media probe failed",
					"asset_id", asset.AssetID,
					"rel_path", asset.RelPath,
					"err", probeErr,
				)
			}
			if probeRes.updated {
				alreadyProbed = true
				probedChapters = probeRes.facts.Chapters
				fusedIndexBlob = probeRes.indexBlob
				fusedIndexUnsupported = probeRes.indexUnsupported
				if refreshed, refreshedBE, rerr := n.assetResolver.ResolveAsset(ctx, payload.AssetID); rerr == nil {
					asset = refreshed
					if refreshedBE != nil {
						backend = refreshedBE
					}
				}
			}
		}

		// Extract/promote container chapters and run fast background Intro/Credits
		// detection for full-length videos (>= 3 minutes) regardless of whether the
		// container/codec supports Tier 1 CMAF remux indexing.
		markersUpdated, mErr := n.analyzeChaptersAndMarkers(ctx, asset.AssetID, backend, asset.RelPath, asset.DurationMS, probedChapters, alreadyProbed, subStore)
		if mErr != nil && n.logger != nil {
			n.logger.Debug("background chapter/marker analysis skipped",
				"asset_id", asset.AssetID,
				"rel_path", asset.RelPath,
				"err", mErr,
			)
		}

		if !mediaplane.IsCMAFIndexableContainer(asset.Container, asset.RelPath) {
			if markersUpdated {
				n.invalidateAssetAndItems(ctx, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
			}
			return nil
		}

		publishMarkersIfUpdated := func() {
			if !markersUpdated {
				return
			}
			n.invalidateAssetAndItems(ctx, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
		}

		var raw []byte
		switch {
		case len(fusedIndexBlob) > 0:
			raw = fusedIndexBlob
		case fusedIndexUnsupported:
			publishMarkersIfUpdated()
			return nil
		default:
			if n.indexBuilder == nil {
				publishMarkersIfUpdated()
				return nil
			}
			videoIdx, audioIdxs := mediaplane.ResolveIndexTrackSelection(asset)
			var buildErr error
			raw, buildErr = n.indexBuilder.BuildMediaIndex(
				ctx,
				backend,
				asset.RelPath,
				asset.MtimeNS,
				videoIdx,
				audioIdxs,
			)
			if buildErr != nil {
				if errors.Is(buildErr, storage.ErrNotFound) {
					return nil
				}
				if errors.Is(buildErr, cmaf.ErrUnsupported) || errors.Is(buildErr, mediaplane.ErrIndexBuilderUnavailable) {
					publishMarkersIfUpdated()
					return nil
				}
				return buildErr
			}
		}

		blobKey, _, err := n.blobs.Put(ctx, bytes.NewReader(raw))
		if err != nil {
			return fmt.Errorf("jobs: store media index blob for asset %d: %w", asset.AssetID, err)
		}

		if indexStore != nil {
			if err := indexStore.SetMediaIndexBlob(ctx, asset.AssetID, asset.MediaRevision, blobKey, int16(cmaf.IndexFormatVersion)); err != nil {
				return fmt.Errorf("jobs: persist media index blob key for asset %d: %w", asset.AssetID, err)
			}
		}

		n.invalidateAssetAndItems(ctx, asset.AssetID, asset.LibraryID, asset.ItemID, "build_media_index")
		return nil
	})

	n.jobsRunner.Register(jobs.KindMediaAnalysis, func(ctx context.Context, job jobs.Job) error {
		var payload MediaAnalysisPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode media_analysis payload: %w", err)
			}
		}
		if payload.AssetID <= 0 || n.blobs == nil {
			return nil
		}
		return n.runMediaAnalysis(ctx, payload, targetResolver, subStore)
	})

	n.jobsRunner.Register(jobs.KindMetadataExport, func(ctx context.Context, job jobs.Job) error {
		var payload MetadataExportPayload
		if len(job.Payload) > 0 {
			if err := json.Unmarshal(job.Payload, &payload); err != nil {
				return fmt.Errorf("jobs: decode metadata_export payload: %w", err)
			}
		}
		if payload.LibraryID <= 0 {
			return errors.New("jobs: metadata_export requires positive library_id")
		}
		if n.metadata == nil || n.blobs == nil {
			return errors.New("jobs: metadata export dependencies unavailable")
		}
		codec := strings.ToLower(strings.TrimSpace(payload.Codec))
		if codec == "" {
			codec = "goby"
		}
		if _, ok := n.metadata.Registry().Get(codec); !ok {
			return fmt.Errorf("jobs: %w: %q", metacodec.ErrUnknownCodec, codec)
		}

		tmpFile, err := os.CreateTemp("", "goby-meta-export-*.tar.gz")
		if err != nil {
			return fmt.Errorf("jobs: create metadata export temp file: %w", err)
		}
		tmpPath := tmpFile.Name()
		defer func() {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}()

		bw := &boundedFileWriter{w: tmpFile, limit: maxMetadataExportBytes}
		if err := n.metadata.ExportLibraryArchive(ctx, payload.LibraryID, codec, bw); err != nil {
			return fmt.Errorf("jobs: export metadata archive for library %d: %w", payload.LibraryID, err)
		}
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("jobs: rewind metadata export temp file: %w", err)
		}

		blobKey, sizeBytes, err := n.blobs.Put(ctx, tmpFile)
		if err != nil {
			return fmt.Errorf("jobs: store metadata export blob for library %d: %w", payload.LibraryID, err)
		}

		nowFn := n.now
		if nowFn == nil {
			nowFn = time.Now
		}
		resultPayload := MetadataExportPayload{
			LibraryID:  payload.LibraryID,
			Codec:      codec,
			BlobKey:    blobKey,
			SizeBytes:  sizeBytes,
			ExportedAt: nowFn().UTC().Format(time.RFC3339),
		}
		if err := n.jobsRunner.UpdatePayload(ctx, job.ID, resultPayload); err != nil {
			return fmt.Errorf("jobs: persist metadata export result on job %d: %w", job.ID, err)
		}
		return nil
	})
}

func buildTMDBScrapeRequest(payload ingest.MetadataImportPayload, parsed ingest.ParsedMedia, lang string) metadata.ScrapeRequest {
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

func (n *Node) resolveAssetItemID(ctx context.Context, assetID int64, subStore ExternalSubtitleStore) int64 {
	if assetID <= 0 {
		return 0
	}
	if resolver, ok := subStore.(AssetItemIDResolver); ok {
		if id, err := resolver.ResolveAssetItemID(ctx, assetID); err == nil && id > 0 {
			return id
		}
	}
	if n.pools == nil || n.pools.Background == nil {
		return 0
	}
	var itemID int64
	if err := n.pools.Background.QueryRow(ctx, `
		SELECT COALESCE(mv.item_id, ps_mv.item_id, 0)
		FROM media_assets ma
		LEFT JOIN media_versions mv ON mv.id = ma.version_id
		LEFT JOIN LATERAL (
			SELECT mv2.item_id
			FROM playable_segments ps
			JOIN media_versions mv2 ON mv2.id = ps.version_id
			WHERE ps.asset_id = ma.id
			ORDER BY ps.version_id ASC, ps.part_index ASC
			LIMIT 1
		) ps_mv ON mv.item_id IS NULL
		WHERE ma.id = $1
	`, assetID).Scan(&itemID); err != nil {
		return 0
	}
	return itemID
}
