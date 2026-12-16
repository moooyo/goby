package media

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// SubtitlePipelineConfig configures a SubtitlePipeline.
type SubtitlePipelineConfig struct {
	Blobs           blob.Store
	BGPool          *gpupool.Pool
	AttachmentStore MediaAttachmentStore
	Logger          *slog.Logger
}

// SubtitlePipeline ingests external sidecar subtitles and extracts embedded
// subtitle tracks and ASS font attachments via the resident Rust helper pool.
type SubtitlePipeline struct {
	blobs           blob.Store
	bgPool          *gpupool.Pool
	attachmentStore MediaAttachmentStore
	logger          *slog.Logger
}

// NewSubtitlePipeline constructs a SubtitlePipeline.
func NewSubtitlePipeline(cfg SubtitlePipelineConfig) *SubtitlePipeline {
	return &SubtitlePipeline{
		blobs:           cfg.Blobs,
		bgPool:          cfg.BGPool,
		attachmentStore: cfg.AttachmentStore,
		logger:          cfg.Logger,
	}
}

// IngestSidecarSubtitles reads sidecar subtitle files from backend, stores
// them in BlobStore, and replaces the asset's external subtitle stream records.
func (p *SubtitlePipeline) IngestSidecarSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if p == nil || p.blobs == nil || len(payload.SidecarSubtitles) == 0 || subStore == nil {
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
		key, _, putErr := p.blobs.Put(ctx, bytes.NewReader(raw))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store sidecar subtitle %q: %w", subRelPath, putErr)
		}
		info := subtitle.ParseSidecarFilename(payload.RelPath, subRelPath)
		persistSubtitleSidecarManifest(ctx, p.blobs, key, info.Codec, raw, nil, nil)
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

// ExtractEmbeddedSubtitles extracts embedded subtitle tracks and font
// attachments via the resident Rust background pool and persists them.
func (p *SubtitlePipeline) ExtractEmbeddedSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if p == nil || p.blobs == nil || len(payload.EmbeddedStreamIndices) == 0 || payload.RelPath == "" || backend == nil {
		return false, nil
	}
	embStore, ok := subStore.(EmbeddedSubtitleStore)
	if !ok {
		return false, nil
	}

	if p.bgPool == nil || !p.bgPool.Enabled() {
		if p.logger != nil {
			p.logger.Warn("embedded subtitle extraction skipped: resident Rust media engine pool is not configured",
				"asset_id", payload.AssetID,
				"rel_path", payload.RelPath,
			)
		}
		return false, nil
	}
	rustSubs, rustFonts, rustErr := RunExtractSubtitles(ctx, p.bgPool, backend, payload.RelPath, payload.EmbeddedStreamIndices, true)
	if rustErr != nil {
		if p.logger != nil {
			p.logger.Warn("rust embedded subtitle extraction failed",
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
		key, _, putErr := p.blobs.Put(ctx, bytes.NewReader(storedData))
		if putErr != nil {
			return false, fmt.Errorf("jobs: store rust-extracted subtitle %s#%d: %w", payload.RelPath, sub.StreamIndex, putErr)
		}
		persistSubtitleSidecarManifest(ctx, p.blobs, key, storedCodec, storedData, sub.PGSManifestJSON, sub.ASSFontsJSON)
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
			key, _, putErr := p.blobs.Put(ctx, bytes.NewReader(f.Data))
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
			if err := p.UpsertMediaAttachments(ctx, payload.AssetID, atts, subStore); err != nil {
				return false, err
			}
			updated = true
		}
	}
	return updated, nil
}

// UpsertMediaAttachments persists asset attachments via subStore when it
// implements MediaAttachmentStore, falling back to the pipeline's AttachmentStore.
func (p *SubtitlePipeline) UpsertMediaAttachments(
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
	if p != nil && p.attachmentStore != nil {
		return p.attachmentStore.UpsertMediaAttachments(ctx, assetID, attachments)
	}
	return nil
}

// persistSubtitleSidecarManifest stores precomputed PGS window manifests
// (<key>.pgs-manifest.json) and ASS font/codepoint manifests (<key>.ass-fonts.json)
// alongside extracted/ingested subtitle blobs so playback startup never scans
// cold 64 MiB .sup or 16 MiB .ass payloads. Best-effort: errors never fail ingest.
func persistSubtitleSidecarManifest(
	ctx context.Context,
	store blob.Store,
	blobKey string,
	codec string,
	rawData []byte,
	precomputedPGS []byte,
	precomputedASS []byte,
) {
	if store == nil || blobKey == "" {
		return
	}
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		if len(precomputedPGS) > 0 {
			_ = blob.PutSidecar(ctx, store, blobKey, blob.SidecarPGSManifest, precomputedPGS)
			return
		}
		if len(rawData) > 0 {
			if manifest, err := subtitle.BuildPGSWindowManifest(rawData, subtitle.DefaultPGSWindowMS); err == nil {
				if encoded, mErr := json.Marshal(manifest); mErr == nil {
					_ = blob.PutSidecar(ctx, store, blobKey, blob.SidecarPGSManifest, encoded)
				}
			}
		}
	case "ass", "ssa":
		if len(precomputedASS) > 0 {
			var analysis subtitle.ASSFontAnalysis
			if uErr := json.Unmarshal(precomputedASS, &analysis); uErr == nil && len(analysis.Codepoints) > 0 {
				if analysis.CodepointsHash == "" {
					analysis.CodepointsHash = subtitle.HashCodepoints(analysis.Codepoints)
				}
				if encoded, mErr := json.Marshal(analysis); mErr == nil {
					_ = blob.PutSidecar(ctx, store, blobKey, blob.SidecarASSFonts, encoded)
					return
				}
			}
			_ = blob.PutSidecar(ctx, store, blobKey, blob.SidecarASSFonts, precomputedASS)
			return
		}
		if len(rawData) > 0 {
			analysis := subtitle.AnalyzeASS(rawData)
			if encoded, mErr := json.Marshal(analysis); mErr == nil {
				_ = blob.PutSidecar(ctx, store, blobKey, blob.SidecarASSFonts, encoded)
			}
		}
	}
}
