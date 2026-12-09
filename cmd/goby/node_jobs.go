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
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/ffmpeg"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultBlobGCInterval = 24 * time.Hour
	blobGCResourceKey     = "global"
	maxAttachmentBytes    = 32 << 20 // 32 MiB per embedded font attachment
)

// MediaAttachmentStore optionally persists extracted embedded asset attachments
// (such as ASS font files) into media_attachments.
type MediaAttachmentStore interface {
	UpsertMediaAttachments(ctx context.Context, assetID int64, attachments []catalog.MediaAttachment) error
}

// EmbeddedSubtitleCodecUpdater optionally persists both the extracted blob key
// and updated codec on an embedded subtitle stream when conversion occurs
// (for example mov_text or subrip -> webvtt).
type EmbeddedSubtitleCodecUpdater interface {
	SetEmbeddedSubtitleBlobAndCodec(ctx context.Context, assetID int64, streamIndex int, blobKey, codec string) error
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

func (n *Node) registerJobHandlers(targetResolver LibraryTargetResolver, liveBlobLister LiveBlobKeyLister, subStore ExternalSubtitleStore) {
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
		if payload.Prefix != "" {
			target.Prefix = payload.Prefix
		}
		stats, err := n.scanner.ScanLibrary(ctx, target)
		if err != nil {
			return err
		}
		if payload.Force || stats.Upserted > 0 || stats.MarkedMissing > 0 {
			_ = n.catalog.RefreshLibrary(ctx, payload.LibraryID)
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
		if _, err := n.metadata.ImportSidecar(ctx, payload.ItemID, target.Backend, payload.RelPath); err != nil {
			if !errors.Is(err, metadata.ErrNotFound) {
				return err
			}
			// No adjacent .goby.json / .nfo / artwork sidecars: automatically fall back
			// to the built-in TMDB online scraper when configured.
			if strings.TrimSpace(n.cfg.TMDBAPIKey) == "" {
				return nil
			}
			parsed := ingest.ParsePath(target.Kind, payload.RelPath)
			req := metadata.ScrapeRequest{
				ItemID:        payload.ItemID,
				Kind:          payload.Kind,
				Title:         parsed.Title,
				ReleaseYear:   int(parsed.ReleaseYear),
				Language:      n.cfg.TMDBLanguage,
				SeasonNumber:  parsed.SeasonNumber,
				EpisodeNumber: parsed.EpisodeNumber,
			}
			if parsed.Kind == ingest.ItemKindEpisode && parsed.SeriesTitle != "" {
				req.Title = parsed.SeriesTitle
			}
			if existing, getErr := n.metadata.Get(ctx, payload.ItemID); getErr == nil {
				if req.Title == "" {
					req.Title = existing.Canonical.Title
				}
				if req.ReleaseYear == 0 {
					req.ReleaseYear = existing.Canonical.ReleaseYear
				}
				if len(existing.Canonical.ExternalIDs) > 0 {
					req.ExternalIDs = existing.Canonical.ExternalIDs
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
			_ = n.eventBus.Publish(ctx, bus.TopicCatalogDelta, map[string]any{
				"library_id": payload.LibraryID,
				"asset_id":   payload.AssetID,
				"reason":     "subtitle_extract",
			})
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
