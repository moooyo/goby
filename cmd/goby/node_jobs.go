package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/subtitle"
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

func (n *Node) startPeriodicJobs(ctx context.Context) {
	if n.blobs == nil || n.liveBlobLister == nil || n.jobsRunner == nil {
		return
	}
	interval := n.blobGCInterval
	if interval <= 0 {
		interval = defaultBlobGCInterval
	}

	bgCtx, cancel := context.WithCancel(ctx)
	n.mu.Lock()
	n.bgCancel = cancel
	n.mu.Unlock()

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
				if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
					inv.InvalidateAsset(asset.AssetID)
				}
				if n.catalog != nil {
					_ = n.catalog.RefreshLibrary(ctx, asset.LibraryID)
				}
				if n.eventBus != nil {
					_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
						"asset_id":   asset.AssetID,
						"library_id": asset.LibraryID,
						"asset_only": true,
						"reason":     "build_media_index",
					})
				}
			}
			return nil
		}

		publishMarkersIfUpdated := func() {
			if !markersUpdated {
				return
			}
			if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(asset.AssetID)
			}
			if n.catalog != nil {
				_ = n.catalog.RefreshLibrary(ctx, asset.LibraryID)
			}
			if n.eventBus != nil {
				_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
					"asset_id":   asset.AssetID,
					"library_id": asset.LibraryID,
					"asset_only": true,
					"reason":     "build_media_index",
				})
			}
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

		if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
			inv.InvalidateAsset(asset.AssetID)
		}
		if n.catalog != nil {
			_ = n.catalog.RefreshLibrary(ctx, asset.LibraryID)
		}
		if n.eventBus != nil {
			_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"asset_id":   asset.AssetID,
				"library_id": asset.LibraryID,
				"asset_only": true,
				"reason":     "build_media_index",
			})
		}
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

func (n *Node) ingestSidecarSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if len(payload.SidecarSubtitles) == 0 || subStore == nil {
		return false, nil
	}
	records := make([]ExternalSubtitleRecord, 0, len(payload.SidecarSubtitles))
	for _, subRelPath := range payload.SidecarSubtitles {
		rc, err := backend.OpenRange(ctx, subRelPath, 0, 0)
		if err != nil {
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(rc, int64(maxSubtitleBytes)+1))
		_ = rc.Close()
		if readErr != nil || len(raw) == 0 || len(raw) > maxSubtitleBytes {
			continue
		}
		key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(raw))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store sidecar subtitle %q: %w", subRelPath, putErr)
		}
		info := subtitle.ParseSidecarFilename(payload.RelPath, subRelPath)
		records = append(records, ExternalSubtitleRecord{
			Codec:     info.Codec,
			Language:  info.Language,
			Title:     info.Title,
			IsDefault: info.IsDefault,
			IsForced:  info.IsForced,
			BlobKey:   key,
		})
	}
	if err := subStore.ReplaceExternalSubtitles(ctx, payload.AssetID, records); err != nil {
		return false, err
	}
	return true, nil
}

type plannedEmbeddedTrack struct {
	StreamIndex int
	SourceCodec string
	FFmpegCodec string
	StoredCodec string
	OutputPath  string
}

func planEmbeddedSubtitleExtraction(streamIndices []int, codecs map[int]string, subDir string) []plannedEmbeddedTrack {
	seen := make(map[int]struct{}, len(streamIndices))
	planned := make([]plannedEmbeddedTrack, 0, len(streamIndices))
	for _, streamIdx := range streamIndices {
		if streamIdx < 0 {
			continue
		}
		if _, dup := seen[streamIdx]; dup {
			continue
		}
		seen[streamIdx] = struct{}{}

		srcCodec := ""
		if codecs != nil {
			if c, found := codecs[streamIdx]; found {
				if !isExtractableTextSubtitleCodec(c) {
					continue
				}
				srcCodec = c
			}
		}

		norm := strings.ToLower(strings.TrimSpace(srcCodec))
		switch norm {
		case "ass":
			planned = append(planned, plannedEmbeddedTrack{
				StreamIndex: streamIdx,
				SourceCodec: norm,
				FFmpegCodec: "copy",
				StoredCodec: "ass",
				OutputPath:  filepath.Join(subDir, fmt.Sprintf("track_%d.ass", streamIdx)),
			})
		case "ssa":
			planned = append(planned, plannedEmbeddedTrack{
				StreamIndex: streamIdx,
				SourceCodec: norm,
				FFmpegCodec: "copy",
				StoredCodec: "ssa",
				OutputPath:  filepath.Join(subDir, fmt.Sprintf("track_%d.ssa", streamIdx)),
			})
		case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
			planned = append(planned, plannedEmbeddedTrack{
				StreamIndex: streamIdx,
				SourceCodec: norm,
				FFmpegCodec: "copy",
				StoredCodec: "pgs",
				OutputPath:  filepath.Join(subDir, fmt.Sprintf("track_%d.sup", streamIdx)),
			})
		default:
			planned = append(planned, plannedEmbeddedTrack{
				StreamIndex: streamIdx,
				SourceCodec: norm,
				FFmpegCodec: "webvtt",
				StoredCodec: "webvtt",
				OutputPath:  filepath.Join(subDir, fmt.Sprintf("track_%d.vtt", streamIdx)),
			})
		}
	}
	return planned
}

func fontAttachmentMimeType(filename string) (string, bool) {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(filename))) {
	case ".ttf":
		return "font/ttf", true
	case ".otf":
		return "font/otf", true
	case ".ttc":
		return "font/collection", true
	case ".woff":
		return "font/woff", true
	case ".woff2":
		return "font/woff2", true
	default:
		return "", false
	}
}

func (n *Node) extractEmbeddedSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if len(payload.EmbeddedStreamIndices) == 0 || payload.RelPath == "" || backend == nil {
		return false, nil
	}
	embStore, ok := subStore.(EmbeddedSubtitleStore)
	if !ok {
		return false, nil
	}

	if n.bgPool == nil || !n.bgPool.Enabled() {
		if n.logger != nil {
			n.logger.Warn("embedded subtitle extraction skipped: resident Rust media engine pool is not configured",
				"asset_id", payload.AssetID,
				"rel_path", payload.RelPath,
			)
		}
		return false, nil
	}
	rustSubs, rustFonts, rustErr := runRustSubtitleExtract(ctx, n.bgPool, backend, payload.RelPath, payload.EmbeddedStreamIndices, true)
	if rustErr != nil {
		if n.logger != nil {
			n.logger.Warn("rust embedded subtitle extraction failed",
				"asset_id", payload.AssetID,
				"rel_path", payload.RelPath,
				"err", rustErr,
			)
		}
		return false, nil
	}
	updated := false
	codecUpdater, hasCodecUpdater := subStore.(EmbeddedSubtitleCodecUpdater)
	for _, sub := range rustSubs {
		if len(sub.Data) == 0 {
			continue
		}
		storedData := sub.Data
		storedCodec := strings.ToLower(strings.TrimSpace(sub.Codec))
		if storedCodec == "hdmv_pgs_subtitle" || storedCodec == "pgssub" || storedCodec == "sup" {
			storedCodec = "pgs"
		}
		if storedCodec != "ass" && storedCodec != "ssa" && storedCodec != "webvtt" && storedCodec != "vtt" && storedCodec != "pgs" {
			if vtt, convErr := subtitle.ToWebVTT(storedCodec, sub.Data); convErr == nil && len(vtt) > 0 {
				storedData = vtt
				storedCodec = "webvtt"
			}
		}
		key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(storedData))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store rust-extracted subtitle %s#%d: %w", payload.RelPath, sub.StreamIndex, putErr)
		}
		if hasCodecUpdater {
			if err := codecUpdater.SetEmbeddedSubtitleBlobAndCodec(ctx, payload.AssetID, sub.StreamIndex, key, storedCodec); err != nil {
				return false, err
			}
		} else if err := embStore.SetEmbeddedSubtitleBlob(ctx, payload.AssetID, sub.StreamIndex, key); err != nil {
			return false, err
		}
		updated = true
	}
	if len(rustFonts) > 0 {
		atts := make([]catalog.MediaAttachment, 0, len(rustFonts))
		for _, f := range rustFonts {
			if len(f.Data) == 0 || strings.TrimSpace(f.Filename) == "" {
				continue
			}
			key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(f.Data))
			if putErr != nil {
				return false, fmt.Errorf("jobs: store rust-extracted font %s: %w", f.Filename, putErr)
			}
			mimeType := strings.TrimSpace(f.MimeType)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			atts = append(atts, catalog.MediaAttachment{
				AssetID:  payload.AssetID,
				Filename: f.Filename,
				MimeType: mimeType,
				BlobKey:  key,
			})
		}
		if len(atts) > 0 {
			if err := n.upsertMediaAttachments(ctx, payload.AssetID, atts, subStore); err != nil {
				return false, err
			}
			updated = true
		}
	}
	return updated, nil
}

func (n *Node) ingestExtractedFontAttachments(
	ctx context.Context,
	assetID int64,
	attDir string,
) ([]catalog.MediaAttachment, error) {
	entries, err := os.ReadDir(attDir)
	if err != nil {
		return nil, nil
	}
	attachments := make([]catalog.MediaAttachment, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
			continue
		}
		mimeType, ok := fontAttachmentMimeType(name)
		if !ok {
			continue
		}
		fullPath := filepath.Join(attDir, name)
		info, statErr := entry.Info()
		if statErr != nil || info.Size() <= 0 || info.Size() > maxAttachmentBytes {
			continue
		}
		f, openErr := os.Open(fullPath)
		if openErr != nil {
			continue
		}
		key, _, putErr := n.blobs.Put(ctx, io.LimitReader(f, maxAttachmentBytes))
		_ = f.Close()
		if putErr != nil {
			return nil, fmt.Errorf("jobs: store font attachment %q: %w", name, putErr)
		}
		attachments = append(attachments, catalog.MediaAttachment{
			AssetID:  assetID,
			Filename: name,
			MimeType: mimeType,
			BlobKey:  key,
		})
	}
	return attachments, nil
}

func (n *Node) upsertMediaAttachments(
	ctx context.Context,
	assetID int64,
	attachments []catalog.MediaAttachment,
	subStore ExternalSubtitleStore,
) error {
	if assetID <= 0 || len(attachments) == 0 {
		return nil
	}
	if attStore, ok := subStore.(MediaAttachmentStore); ok {
		return attStore.UpsertMediaAttachments(ctx, assetID, attachments)
	}
	if n.pools == nil || n.pools.Background == nil {
		return nil
	}
	tx, err := n.pools.Background.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, att := range attachments {
		if strings.TrimSpace(att.Filename) == "" || strings.TrimSpace(att.BlobKey) == "" {
			continue
		}
		mimeType := strings.TrimSpace(att.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_attachments (asset_id, filename, mime_type, blob_key)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (asset_id, filename) DO UPDATE
			SET mime_type = EXCLUDED.mime_type,
			    blob_key  = EXCLUDED.blob_key
		`, assetID, att.Filename, mimeType, att.BlobKey); err != nil {
			return fmt.Errorf("jobs: upsert media_attachment %q: %w", att.Filename, err)
		}
	}
	return tx.Commit(ctx)
}

func (n *Node) updateEmbeddedSubtitleCodecPG(ctx context.Context, assetID int64, streamIndex int, codec string) error {
	if n.pools == nil || n.pools.Background == nil || assetID <= 0 || strings.TrimSpace(codec) == "" {
		return nil
	}
	_, err := n.pools.Background.Exec(ctx, `
		UPDATE media_streams
		SET codec = $3
		WHERE asset_id = $1 AND stream_index = $2 AND kind = 'subtitle' AND is_external = FALSE
	`, assetID, streamIndex, codec)
	return err
}

func isExtractableTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "utf8",
		"pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		return true
	default:
		return false
	}
}

func readBoundedFile(path string, maxBytes int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > maxBytes {
		return nil, nil
	}
	return raw, nil
}

type boundedFileWriter struct {
	w       io.Writer
	limit   int64
	written int64
}

func (b *boundedFileWriter) Write(p []byte) (int, error) {
	if b.limit > 0 && b.written+int64(len(p)) > b.limit {
		return 0, fmt.Errorf("metadata export exceeds %d byte limit", b.limit)
	}
	n, err := b.w.Write(p)
	b.written += int64(n)
	return n, err
}

func normalizeTrickplayIntervalMS(raw uint32) uint32 {
	if raw == 0 {
		return defaultTrickplayIntervalMS
	}
	if raw < minTrickplayIntervalMS {
		return minTrickplayIntervalMS
	}
	if raw > maxTrickplayIntervalMS {
		return maxTrickplayIntervalMS
	}
	return raw
}

func (n *Node) runMediaAnalysis(
	ctx context.Context,
	payload MediaAnalysisPayload,
	targetResolver LibraryTargetResolver,
	subStore ExternalSubtitleStore,
) error {
	var (
		backend   storage.Backend
		relPath   = strings.TrimSpace(payload.RelPath)
		libraryID = payload.LibraryID
	)
	if libraryID > 0 && relPath != "" && targetResolver != nil {
		target, err := targetResolver(ctx, libraryID)
		if err != nil {
			return err
		}
		backend = target.Backend
	} else if n.assetResolver != nil {
		meta, b, err := n.assetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, mediaplane.ErrAssetNotFound) {
				return nil
			}
			return err
		}
		backend = b
		if relPath == "" {
			relPath = meta.RelPath
		}
		if libraryID <= 0 {
			libraryID = meta.LibraryID
		}
	}
	if backend == nil || relPath == "" {
		return nil
	}

	intervalMS := normalizeTrickplayIntervalMS(payload.IntervalMS)
	var bifBytes []byte
	if n.bgPool != nil && n.bgPool.Enabled() {
		rawBIF, rustErr := runRustBuildBIF(ctx, n.bgPool, backend, relPath, int64(intervalMS), defaultRustBIFWidth)
		if rustErr != nil {
			return fmt.Errorf("jobs: build trickplay BIF via Rust media engine for asset %d: %w", payload.AssetID, rustErr)
		}
		bifBytes = rawBIF
	} else if n.logger != nil {
		n.logger.Warn("trickplay BIF generation skipped: resident Rust media engine pool is not configured",
			"asset_id", payload.AssetID,
			"rel_path", relPath,
		)
	}

	updated := false
	if len(bifBytes) > 0 {
		blobKey, _, err := n.blobs.Put(ctx, bytes.NewReader(bifBytes))
		if err != nil {
			return fmt.Errorf("jobs: store trickplay BIF blob for asset %d: %w", payload.AssetID, err)
		}
		att := catalog.MediaAttachment{
			AssetID:  payload.AssetID,
			Filename: mediaplane.TrickplayBIFFilename,
			MimeType: mediaplane.ContentTypeBIF,
			BlobKey:  blobKey,
		}
		if err := n.upsertMediaAttachments(ctx, payload.AssetID, []catalog.MediaAttachment{att}, subStore); err != nil {
			return err
		}
		updated = true
	}

	if markersUpdated, mErr := n.analyzeChaptersAndMarkers(ctx, payload.AssetID, backend, relPath, 0, nil, false, subStore); mErr != nil {
		return mErr
	} else if markersUpdated {
		updated = true
	}

	if updated {
		if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
			inv.InvalidateAsset(payload.AssetID)
		}
		if n.eventBus != nil {
			_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"asset_id":   payload.AssetID,
				"library_id": libraryID,
				"asset_only": true,
				"reason":     "media_analysis",
			})
		}
	}
	return nil
}

const defaultOnDemandProbeTimeout = 5 * time.Second

type probeFlightResult struct {
	facts            probe.AssetFacts
	updated          bool
	indexBlob        []byte
	indexUnsupported bool
}

// onDemandProbeItem probes any pending active assets attached to detail via
// singleflight-deduplicated Rust libavformat probing so first-touch Detail and
// PlaybackInfo/Session calls always observe complete stream, HDR, subtitle,
// and duration metadata even immediately after a Phase 1 fast scan.
func (n *Node) onDemandProbeItem(ctx context.Context, detail *catalog.ItemDetail) bool {
	if n == nil || detail == nil || n.mediaProber == nil || n.probeRepo == nil {
		return false
	}
	probedAny := false
	seen := make(map[int64]struct{}, 4)
	for i := range detail.Versions {
		for j := range detail.Versions[i].Assets {
			a := &detail.Versions[i].Assets[j]
			if a.ID <= 0 || a.Status != "active" || a.ProbeSource != probe.SourcePending {
				continue
			}
			if _, dup := seen[a.ID]; dup {
				continue
			}
			seen[a.ID] = struct{}{}

			var backend storage.Backend
			if n.targetResolver != nil && detail.LibraryID > 0 {
				if tgt, err := n.targetResolver(ctx, detail.LibraryID); err == nil {
					backend = tgt.Backend
				}
			}
			if backend == nil && n.assetResolver != nil {
				if _, be, err := n.assetResolver.ResolveAsset(ctx, a.ID); err == nil {
					backend = be
				}
			}
			if backend == nil {
				continue
			}

			_, updated, err := n.ensureAssetProbed(ctx, a.ID, detail.LibraryID, a.RelPath, a.MediaRevision, backend, defaultOnDemandProbeTimeout)
			if err != nil && n.logger != nil {
				n.logger.Debug("on-demand rust probe skipped",
					"item_id", detail.ID,
					"asset_id", a.ID,
					"rel_path", a.RelPath,
					"err", err,
				)
			}
			if updated {
				probedAny = true
			}
		}
	}
	return probedAny
}

func isTransientProbeError(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, gpupool.ErrFallbackRequired) ||
		errors.Is(err, storage.ErrNotFound) ||
		errors.Is(err, storage.ErrOutsideRoot)
}

// ensureAssetProbed executes singleflight-coalesced Rust probing for assetID,
// atomically persists probe facts (streams, duration, bitrate, chapters, and
// playable_segments windows), invalidates local and peer caches, and enqueues
// embedded subtitle extraction when subtitle tracks are discovered.
func (n *Node) ensureAssetProbed(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
) (probe.AssetFacts, bool, error) {
	res, err := n.ensureAssetProbedEx(ctx, assetID, libraryID, relPath, 0, mediaRevision, backend, timeout, false)
	return res.facts, res.updated, err
}

func (n *Node) ensureAssetProbedEx(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	sourceMtimeNS int64,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
	wantIndex bool,
) (probeFlightResult, error) {
	if n == nil || assetID <= 0 || backend == nil || n.mediaProber == nil || n.probeRepo == nil {
		return probeFlightResult{}, nil
	}
	if timeout <= 0 {
		timeout = defaultRustProbeLimit
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	run := func(flightCtx context.Context) (probeFlightResult, error) {
		var (
			facts            probe.AssetFacts
			indexBlob        []byte
			indexUnsupported bool
			err              error
			usedFused        bool
		)
		// When running Phase 2 background probe+index against the resident Rust
		// helper pool (default *rustMediaProber), fuse libavformat probe and
		// goby.idx.v2 build into one single helper IPC round-trip.
		if wantIndex && n.bgPool != nil && n.bgPool.Enabled() {
			if _, isRustProber := n.mediaProber.(*rustMediaProber); isRustProber {
				var unsupReason string
				facts, indexBlob, unsupReason, err = runRustProbeAndBuildMediaIndex(
					flightCtx,
					n.bgPool,
					backend,
					relPath,
					sourceMtimeNS,
				)
				if err == nil {
					usedFused = true
					indexUnsupported = len(indexBlob) == 0 && unsupReason != ""
				} else if !errors.Is(err, gpupool.ErrFallbackRequired) {
					usedFused = true
				}
			}
		}
		if !usedFused {
			facts, err = n.mediaProber.Probe(flightCtx, backend, relPath)
		}
		if err != nil {
			if !isTransientProbeError(err) {
				if ok, merr := n.probeRepo.MarkAssetProbeFailed(flightCtx, assetID, mediaRevision); merr == nil && ok {
					if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
						inv.InvalidateAsset(assetID)
					}
					return probeFlightResult{updated: true}, err
				}
			}
			return probeFlightResult{}, err
		}
		if facts.ProbeSource == "" || facts.ProbeSource == probe.SourcePending {
			facts.ProbeSource = probe.SourceRust
		}
		updated, itemIDs, uerr := n.probeRepo.UpdateAssetProbeFacts(flightCtx, assetID, mediaRevision, facts)
		if uerr != nil {
			return probeFlightResult{}, uerr
		}
		if updated {
			if len(facts.Chapters) > 0 {
				_ = n.replaceContainerChapters(flightCtx, assetID, facts.Chapters, nil)
			}
			if inv, ok := n.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(assetID)
			}
			if n.catalog != nil {
				for _, itemID := range itemIDs {
					n.catalog.InvalidateDetail(itemID)
				}
			}
			if n.eventBus != nil {
				_ = n.eventBus.Publish(flightCtx, bus.TopicCatalogDelta, map[string]any{
					"asset_id":   assetID,
					"library_id": libraryID,
					"item_ids":   itemIDs,
					"asset_only": true,
					"reason":     "rust_probe",
				})
			}
			if n.jobsRunner != nil {
				var embeddedSubIndices []int
				for _, st := range facts.Streams {
					if st.Kind == probe.KindSubtitle {
						embeddedSubIndices = append(embeddedSubIndices, st.Index)
					}
				}
				if len(embeddedSubIndices) > 0 {
					var primaryItemID int64
					if len(itemIDs) > 0 {
						primaryItemID = itemIDs[0]
					}
					enqCtx, enqCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_, _, _ = n.jobsRunner.Enqueue(enqCtx, jobs.EnqueueRequest{
						Kind:        jobs.KindSubtitleExtract,
						ResourceKey: fmt.Sprintf("lib:%d:asset:%s:rev:%d:embedded", libraryID, relPath, mediaRevision),
						Priority:    140,
						Payload: ingest.SubtitleExtractPayload{
							LibraryID:             libraryID,
							ItemID:                primaryItemID,
							AssetID:               assetID,
							RelPath:               relPath,
							MediaRevision:         mediaRevision,
							EmbeddedStreamIndices: embeddedSubIndices,
						},
					})
					enqCancel()
				}
			}
		}
		return probeFlightResult{
			facts:            facts,
			updated:          updated,
			indexBlob:        indexBlob,
			indexUnsupported: indexUnsupported,
		}, nil
	}

	var (
		res probeFlightResult
		err error
	)
	if n.probeFlight != nil {
		res, err = n.probeFlight.Do(probeCtx, assetID, run)
	} else {
		res, err = run(probeCtx)
	}
	return res, err
}

func (n *Node) analyzeChaptersAndMarkers(
	ctx context.Context,
	assetID int64,
	backend storage.Backend,
	relPath string,
	durationMS int64,
	knownChapters []probe.ChapterFacts,
	alreadyProbed bool,
	subStore ExternalSubtitleStore,
) (bool, error) {
	updated := false
	chapters := knownChapters
	var chErr error
	if !alreadyProbed && len(chapters) == 0 && n.mediaProber != nil {
		if facts, perr := n.mediaProber.Probe(ctx, backend, relPath); perr != nil {
			chErr = perr
		} else {
			chapters = facts.Chapters
			if durationMS <= 0 && facts.DurationMS > 0 {
				durationMS = facts.DurationMS
			}
		}
	}
	if chErr != nil {
		if n.logger != nil {
			n.logger.Warn("container chapter extraction skipped",
				"asset_id", assetID,
				"rel_path", relPath,
				"err", chErr,
			)
		}
	} else if len(chapters) > 0 {
		if err := n.replaceContainerChapters(ctx, assetID, chapters, subStore); err != nil {
			return false, err
		}
		updated = true
	}

	// Skip keyframe luma scan for short clips (< 3 minutes) to keep short-fixture
	// scans zero-overhead.
	const minAutoMarkerDurationMS = 180_000
	if durationMS > 0 && durationMS < minAutoMarkerDurationMS {
		return updated, nil
	}

	hasIntro, hasCredits := chapterMarkersCoverIntroCredits(chapters)
	if (!hasIntro || !hasCredits) && n.bgPool != nil && n.bgPool.Enabled() {
		detected, detErr := runRustDetectMarkers(ctx, n.bgPool, backend, relPath, durationMS)
		if detErr != nil {
			if n.logger != nil {
				n.logger.Debug("auto intro/credits marker detection skipped",
					"asset_id", assetID,
					"rel_path", relPath,
					"err", detErr,
				)
			}
		} else if len(detected) > 0 {
			filtered := make([]rustDetectedMarker, 0, len(detected))
			for _, m := range detected {
				if (m.Kind == "intro" && hasIntro) || (m.Kind == "credits" && hasCredits) {
					continue
				}
				if m.Kind == "intro" || m.Kind == "credits" {
					filtered = append(filtered, m)
				}
			}
			if len(filtered) > 0 {
				if err := n.upsertAutoDetectedMarkers(ctx, assetID, filtered); err != nil {
					return false, err
				}
				updated = true
			}
		}
	}
	return updated, nil
}

func (n *Node) replaceContainerChapters(
	ctx context.Context,
	assetID int64,
	chapters []probe.ChapterFacts,
	subStore ExternalSubtitleStore,
) error {
	if assetID <= 0 || len(chapters) == 0 {
		return nil
	}
	if markerStore, ok := subStore.(MediaMarkerStore); ok {
		return markerStore.ReplaceContainerChapters(ctx, assetID, chapters)
	}
	if n.pools == nil || n.pools.Background == nil {
		return nil
	}
	tx, err := n.pools.Background.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_markers
		WHERE asset_id = $1 AND source = 'container' AND kind IN ('chapter', 'intro', 'credits')
	`, assetID); err != nil {
		return err
	}

	for _, ch := range chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		title := strings.TrimSpace(ch.Title)
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
			VALUES ($1, 'chapter', $2, $3, $4, 'container')
			ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
				end_ms = EXCLUDED.end_ms,
				title  = EXCLUDED.title,
				source = EXCLUDED.source
		`, assetID, startMS, endMS, title); err != nil {
			return fmt.Errorf("jobs: upsert container chapter marker: %w", err)
		}
		if promotedKind := classifyChapterMarkerKind(title); promotedKind != "" && endMS > startMS {
			if _, err := tx.Exec(ctx, `
				INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
				VALUES ($1, $2, $3, $4, $5, 'container')
				ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
					end_ms = EXCLUDED.end_ms,
					title  = EXCLUDED.title,
					source = EXCLUDED.source
				WHERE media_markers.source <> 'manual'
			`, assetID, promotedKind, startMS, endMS, title); err != nil {
				return fmt.Errorf("jobs: upsert promoted %s marker: %w", promotedKind, err)
			}
		}
	}
	return tx.Commit(ctx)
}

func classifyChapterMarkerKind(title string) string {
	norm := strings.ToLower(strings.TrimSpace(title))
	if norm == "" {
		return ""
	}
	switch norm {
	case "intro", "opening", "op", "opening credits", "opening theme", "title sequence", "片头", "片头曲":
		return "intro"
	case "credits", "end credits", "ending", "ed", "outro", "closing", "closing credits", "ending theme", "片尾", "片尾曲":
		return "credits"
	}
	if strings.HasPrefix(norm, "opening ") || strings.HasPrefix(norm, "op ") || strings.Contains(norm, "opening theme") {
		return "intro"
	}
	if strings.HasPrefix(norm, "ending ") || strings.HasPrefix(norm, "end credits") || strings.Contains(norm, "closing credits") {
		return "credits"
	}
	return ""
}

func chapterMarkersCoverIntroCredits(chapters []probe.ChapterFacts) (hasIntro, hasCredits bool) {
	for _, ch := range chapters {
		if ch.EndMS <= ch.StartMS {
			continue
		}
		switch classifyChapterMarkerKind(ch.Title) {
		case "intro":
			hasIntro = true
		case "credits":
			hasCredits = true
		}
	}
	return hasIntro, hasCredits
}

func (n *Node) upsertAutoDetectedMarkers(
	ctx context.Context,
	assetID int64,
	markers []rustDetectedMarker,
) error {
	if assetID <= 0 || len(markers) == 0 || n.pools == nil || n.pools.Background == nil {
		return nil
	}
	tx, err := n.pools.Background.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, m := range markers {
		if (m.Kind != "intro" && m.Kind != "credits") || m.EndMS <= m.StartMS {
			continue
		}
		// Never overwrite manually curated or container-chapter markers.
		if _, err := tx.Exec(ctx, `
			DELETE FROM media_markers
			WHERE asset_id = $1 AND kind = $2 AND source = 'auto_detect'
		`, assetID, m.Kind); err != nil {
			return fmt.Errorf("jobs: clear stale auto_detect %s marker: %w", m.Kind, err)
		}
		var existingManualOrContainer int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM media_markers
			WHERE asset_id = $1 AND kind = $2 AND source IN ('manual', 'container')
		`, assetID, m.Kind).Scan(&existingManualOrContainer); err != nil {
			return err
		}
		if existingManualOrContainer > 0 {
			continue
		}
		title := strings.TrimSpace(m.Title)
		if title == "" {
			if m.Kind == "intro" {
				title = "Intro"
			} else {
				title = "Credits"
			}
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
			VALUES ($1, $2, $3, $4, $5, 'auto_detect')
			ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
				end_ms = EXCLUDED.end_ms,
				title  = EXCLUDED.title,
				source = EXCLUDED.source
			WHERE media_markers.source = 'auto_detect'
		`, assetID, m.Kind, max(m.StartMS, int64(0)), m.EndMS, title); err != nil {
			return fmt.Errorf("jobs: upsert auto_detect %s marker: %w", m.Kind, err)
		}
	}
	return tx.Commit(ctx)
}
