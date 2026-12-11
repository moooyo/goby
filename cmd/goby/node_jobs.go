package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/bif"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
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
		if backend == nil || !mediaplane.IsCMAFIndexableContainer(asset.Container, asset.RelPath) {
			return nil
		}

		ra, size, err := backend.OpenReaderAt(ctx, asset.RelPath)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) {
				return nil
			}
			return err
		}
		defer func() { _ = ra.Close() }()

		videoIdx, audioIdxs := mediaplane.ResolveIndexTrackSelection(asset)
		idx, err := cmaf.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
		if err != nil && len(audioIdxs) > 0 {
			idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, nil)
		}
		if err != nil {
			if errors.Is(err, cmaf.ErrUnsupported) {
				return nil
			}
			return err
		}

		raw, err := cmaf.MarshalMultiAudioIndex(idx, asset.MtimeNS, cmaf.IndexEncodeOptions{
			IncludePrebuiltInits: true,
		})
		if err != nil {
			return fmt.Errorf("jobs: marshal media index for asset %d: %w", asset.AssetID, err)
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
	codecs, _ := embStore.GetEmbeddedSubtitleCodecs(ctx, payload.AssetID)

	if n.bgPool != nil && n.bgPool.Enabled() {
		rustSubs, rustFonts, rustErr := runRustSubtitleExtract(ctx, n.bgPool, backend, payload.RelPath, payload.EmbeddedStreamIndices, true)
		if rustErr == nil {
			updated := false
			codecUpdater, hasCodecUpdater := subStore.(EmbeddedSubtitleCodecUpdater)
			for _, sub := range rustSubs {
				if len(sub.Data) == 0 {
					continue
				}
				key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(sub.Data))
				if putErr != nil {
					return false, fmt.Errorf("jobs: store rust-extracted subtitle %s#%d: %w", payload.RelPath, sub.StreamIndex, putErr)
				}
				if hasCodecUpdater {
					if err := codecUpdater.SetEmbeddedSubtitleBlobAndCodec(ctx, payload.AssetID, sub.StreamIndex, key, sub.Codec); err != nil {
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
		if n.logger != nil {
			n.logger.Warn("rust subtitle extraction fell back to CLI ffmpeg",
				"asset_id", payload.AssetID,
				"rel_path", payload.RelPath,
				"err", rustErr,
			)
		}
	}

	tmpRoot, err := os.MkdirTemp("", "goby-subextract-*")
	if err != nil {
		return false, fmt.Errorf("jobs: create subtitle extract temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpRoot) }()

	subDir := filepath.Join(tmpRoot, "subs")
	attDir := filepath.Join(tmpRoot, "att")
	if err := os.MkdirAll(subDir, 0o700); err != nil {
		return false, fmt.Errorf("jobs: create subtitle output dir: %w", err)
	}
	if err := os.MkdirAll(attDir, 0o700); err != nil {
		return false, fmt.Errorf("jobs: create attachment output dir: %w", err)
	}

	planned := planEmbeddedSubtitleExtraction(payload.EmbeddedStreamIndices, codecs, subDir)
	if len(planned) == 0 {
		return false, nil
	}

	if err := runSinglePassSubtitleExtract(ctx, n.cfg.FFmpegBin, backend, payload.RelPath, planned, attDir); err != nil {
		// Retry once without attachment dumping if a malformed attachment (for
		// example missing filename metadata) caused FFmpeg to abort before writing
		// subtitle outputs.
		if !anyPlannedTrackExists(planned) {
			if retryErr := runSinglePassSubtitleExtract(ctx, n.cfg.FFmpegBin, backend, payload.RelPath, planned, ""); retryErr != nil {
				n.logger.Warn("single-pass embedded subtitle extraction failed",
					"asset_id", payload.AssetID,
					"rel_path", payload.RelPath,
					"err", retryErr,
				)
				return false, nil
			}
		}
	}

	updated := false
	codecUpdater, hasCodecUpdater := subStore.(EmbeddedSubtitleCodecUpdater)

	for _, tr := range planned {
		raw, readErr := readBoundedFile(tr.OutputPath, maxSubtitleBytes)
		if readErr != nil || len(raw) == 0 {
			continue
		}
		key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(raw))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store embedded subtitle %s#%d: %w", payload.RelPath, tr.StreamIndex, putErr)
		}
		if hasCodecUpdater {
			if err := codecUpdater.SetEmbeddedSubtitleBlobAndCodec(ctx, payload.AssetID, tr.StreamIndex, key, tr.StoredCodec); err != nil {
				return false, err
			}
		} else {
			if err := embStore.SetEmbeddedSubtitleBlob(ctx, payload.AssetID, tr.StreamIndex, key); err != nil {
				return false, err
			}
			if tr.StoredCodec != "" && !strings.EqualFold(tr.StoredCodec, tr.SourceCodec) {
				if err := n.updateEmbeddedSubtitleCodecPG(ctx, payload.AssetID, tr.StreamIndex, tr.StoredCodec); err != nil {
					return false, err
				}
			}
		}
		updated = true
	}

	attachments, err := n.ingestExtractedFontAttachments(ctx, payload.AssetID, attDir)
	if err != nil {
		return false, err
	}
	if len(attachments) > 0 {
		if err := n.upsertMediaAttachments(ctx, payload.AssetID, attachments, subStore); err != nil {
			return false, err
		}
		updated = true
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
	case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "utf8":
		return true
	default:
		return false
	}
}

func runSinglePassSubtitleExtract(
	ctx context.Context,
	ffmpegBin string,
	backend storage.Backend,
	relPath string,
	planned []plannedEmbeddedTrack,
	dumpAttachmentsDir string,
) error {
	if backend == nil || len(planned) == 0 {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		bin = defaultFFmpegBin
	}

	inputPath, err := resolvePOSIXInputPath(backend, relPath)
	if err != nil {
		return err
	}
	var stdin io.ReadCloser
	if inputPath == "" {
		rc, err := backend.OpenRange(runCtx, relPath, 0, 0)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	} else if !filepath.IsAbs(inputPath) {
		if absPath, absErr := filepath.Abs(inputPath); absErr == nil {
			inputPath = absPath
		}
	}

	tracks := make([]ffmpeg.SubtitleExtractTrack, len(planned))
	for i, tr := range planned {
		tracks[i] = ffmpeg.SubtitleExtractTrack{
			StreamIndex: tr.StreamIndex,
			Codec:       tr.FFmpegCodec,
			OutputPath:  tr.OutputPath,
		}
	}

	args, err := ffmpeg.BuildSubtitleExtractArgs(ffmpeg.SubtitleExtractSpec{
		Input:              inputPath,
		Tracks:             tracks,
		DumpAttachmentsDir: dumpAttachmentsDir,
	})
	if err != nil {
		return err
	}

	cmd := exec.CommandContext(runCtx, bin, args...)
	if dumpAttachmentsDir != "" {
		cmd.Dir = dumpAttachmentsDir
	}
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, max: 32 << 10}
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("ffmpeg single-pass subtitle extract failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func anyPlannedTrackExists(planned []plannedEmbeddedTrack) bool {
	for _, tr := range planned {
		if info, err := os.Stat(tr.OutputPath); err == nil && info.Size() > 0 {
			return true
		}
	}
	return false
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
		if rustErr == nil && len(rawBIF) > 0 {
			bifBytes = rawBIF
		} else if rustErr != nil && n.logger != nil {
			n.logger.Warn("rust trickplay BIF build fell back to CLI ffmpeg",
				"asset_id", payload.AssetID,
				"rel_path", relPath,
				"err", rustErr,
			)
		}
	}
	if len(bifBytes) == 0 {
		frames, err := extractTrickplayFrames(ctx, n.cfg.FFmpegBin, backend, relPath, intervalMS)
		if err != nil {
			return fmt.Errorf("jobs: extract trickplay frames for asset %d: %w", payload.AssetID, err)
		}
		if len(frames) > 0 {
			var bifBuf bytes.Buffer
			if err := bif.Encode(&bifBuf, intervalMS, frames); err != nil {
				return fmt.Errorf("jobs: encode trickplay BIF for asset %d: %w", payload.AssetID, err)
			}
			bifBytes = bifBuf.Bytes()
		}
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

	var chapters []probe.ChapterFacts
	var chErr error
	if n.bgPool != nil && n.bgPool.Enabled() {
		chapters, chErr = newRustMediaProber(n.bgPool, nil).ProbeChapters(ctx, backend, relPath)
	}
	if len(chapters) == 0 && (n.bgPool == nil || !n.bgPool.Enabled() || chErr != nil) {
		ffprobeBin := resolveFFprobeBin(n.cfg.FFprobeBin, n.cfg.FFmpegBin)
		chapters, chErr = extractAssetChapters(ctx, ffprobeBin, backend, relPath)
	}
	if chErr != nil {
		if n.logger != nil {
			n.logger.Warn("container chapter extraction skipped",
				"asset_id", payload.AssetID,
				"rel_path", relPath,
				"err", chErr,
			)
		}
	} else if len(chapters) > 0 {
		if err := n.replaceContainerChapters(ctx, payload.AssetID, chapters, subStore); err != nil {
			return err
		}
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

// extractTrickplayFrames invokes FFmpeg directly (no shell) to sample bounded
// 320px-wide JPEG trickplay frames every intervalMS milliseconds.
func extractTrickplayFrames(
	ctx context.Context,
	ffmpegBin string,
	backend storage.Backend,
	relPath string,
	intervalMS uint32,
) ([][]byte, error) {
	if backend == nil || strings.TrimSpace(relPath) == "" {
		return nil, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "goby-trickplay-*")
	if err != nil {
		return nil, fmt.Errorf("create trickplay temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	bin := strings.TrimSpace(ffmpegBin)
	if bin == "" {
		bin = defaultFFmpegBin
	}

	inputPath, err := resolvePOSIXInputPath(backend, relPath)
	if err != nil {
		return nil, err
	}
	var stdin io.ReadCloser
	if inputPath == "" {
		rc, openErr := backend.OpenRange(runCtx, relPath, 0, 0)
		if openErr != nil {
			return nil, openErr
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	} else if !filepath.IsAbs(inputPath) {
		if absPath, absErr := filepath.Abs(inputPath); absErr == nil {
			inputPath = absPath
		}
	}

	args := make([]string, 0, 20)
	args = append(args, "-hide_banner", "-loglevel", "error")
	if stdin == nil {
		args = append(args, "-nostdin")
	}
	args = append(args,
		"-i", inputPath,
		"-an", "-sn", "-dn",
		"-vf", fmt.Sprintf("fps=1000/%d,scale=320:-2:flags=fast_bilinear", intervalMS),
		"-frames:v", strconv.Itoa(maxTrickplayFrames),
		"-q:v", "8",
		"-f", "image2",
		filepath.Join(tmpDir, "frame_%06d.jpg"),
	)

	cmd := exec.CommandContext(runCtx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, max: 32 << 10}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg trickplay extract failed: %w: %s", err, strings.TrimSpace(stderr.String()))
	}

	return readTrickplayFramesDir(tmpDir)
}

func readTrickplayFramesDir(dir string) ([][]byte, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !entry.Type().IsRegular() {
			continue
		}
		name := entry.Name()
		if strings.HasSuffix(strings.ToLower(name), ".jpg") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) > maxTrickplayFrames {
		names = names[:maxTrickplayFrames]
	}

	frames := make([][]byte, 0, len(names))
	totalBytes := 0
	for _, name := range names {
		raw, err := readBoundedFile(filepath.Join(dir, name), maxTrickplayFrameBytes)
		if err != nil || len(raw) == 0 {
			continue
		}
		if totalBytes+len(raw) > maxTrickplayBIFBytes {
			break
		}
		totalBytes += len(raw)
		frames = append(frames, raw)
	}
	return frames, nil
}

func extractAssetChapters(
	ctx context.Context,
	ffprobeBin string,
	backend storage.Backend,
	relPath string,
) ([]probe.ChapterFacts, error) {
	if backend == nil || strings.TrimSpace(relPath) == "" {
		return nil, nil
	}
	if ra, size, err := backend.OpenReaderAt(ctx, relPath); err == nil {
		facts, ok := probe.Probe(ra, size)
		_ = ra.Close()
		if ok && len(facts.Chapters) > 0 {
			return facts.Chapters, nil
		}
	}

	prober := &ffprobeFallbackProber{
		FFprobeBin: ffprobeBin,
		Timeout:    defaultFFprobeTimeout,
	}
	facts, err := prober.ProbeFallback(ctx, backend, relPath)
	if err != nil {
		return nil, err
	}
	return facts.Chapters, nil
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
		WHERE asset_id = $1 AND kind = 'chapter' AND source = 'container'
	`, assetID); err != nil {
		return err
	}

	for _, ch := range chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_markers (asset_id, kind, start_ms, end_ms, title, source)
			VALUES ($1, 'chapter', $2, $3, $4, 'container')
			ON CONFLICT (asset_id, kind, start_ms) DO UPDATE SET
				end_ms = EXCLUDED.end_ms,
				title  = EXCLUDED.title,
				source = EXCLUDED.source
		`, assetID, startMS, endMS, strings.TrimSpace(ch.Title)); err != nil {
			return fmt.Errorf("jobs: upsert container chapter marker: %w", err)
		}
	}
	return tx.Commit(ctx)
}
