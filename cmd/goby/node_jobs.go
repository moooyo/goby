package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultBlobGCInterval = 24 * time.Hour
	blobGCResourceKey     = "global"
)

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

func (n *Node) extractEmbeddedSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if len(payload.EmbeddedStreamIndices) == 0 || payload.RelPath == "" {
		return false, nil
	}
	embStore, ok := subStore.(EmbeddedSubtitleStore)
	if !ok {
		return false, nil
	}
	codecs, _ := embStore.GetEmbeddedSubtitleCodecs(ctx, payload.AssetID)
	updated := false
	for _, streamIdx := range payload.EmbeddedStreamIndices {
		if codecs != nil {
			if c, found := codecs[streamIdx]; found && !isExtractableTextSubtitleCodec(c) {
				continue
			}
		}
		vttBytes, extErr := extractEmbeddedSubtitleWebVTT(ctx, n.cfg.FFmpegBin, backend, payload.RelPath, streamIdx, maxSubtitleBytes)
		if extErr != nil || len(vttBytes) == 0 {
			continue
		}
		key, _, putErr := n.blobs.Put(ctx, bytes.NewReader(vttBytes))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store embedded subtitle %s#%d: %w", payload.RelPath, streamIdx, putErr)
		}
		if err := embStore.SetEmbeddedSubtitleBlob(ctx, payload.AssetID, streamIdx, key); err != nil {
			return false, err
		}
		updated = true
	}
	return updated, nil
}

func isExtractableTextSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "subrip", "srt", "ass", "ssa", "webvtt", "vtt", "mov_text", "text", "utf8":
		return true
	default:
		return false
	}
}

func extractEmbeddedSubtitleWebVTT(
	ctx context.Context,
	ffmpegBin string,
	backend storage.Backend,
	relPath string,
	streamIndex int,
	maxBytes int,
) ([]byte, error) {
	if backend == nil || streamIndex < 0 {
		return nil, nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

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
		rc, err := backend.OpenRange(runCtx, relPath, 0, 0)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		stdin = rc
		inputPath = "pipe:0"
	}

	args := []string{
		"-hide_banner",
		"-nostdin",
		"-loglevel", "error",
		"-i", inputPath,
		"-map", fmt.Sprintf("0:%d", streamIndex),
		"-f", "webvtt",
		"pipe:1",
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	if stdin != nil {
		cmd.Stdin = stdin
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &stdout, max: maxBytes + 1}
	cmd.Stderr = &limitedWriter{w: &stderr, max: 32 << 10}
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg extract subtitle 0:%d failed: %w: %s", streamIndex, err, strings.TrimSpace(stderr.String()))
	}
	if stdout.Len() == 0 || stdout.Len() > maxBytes {
		return nil, nil
	}
	return stdout.Bytes(), nil
}
