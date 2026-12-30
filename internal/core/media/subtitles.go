package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// ExistingSidecarSubtitleReader is optionally implemented by ExternalSubtitleStore
// backends so IngestSidecarSubtitles can reuse already-stored blob keys for
// unchanged sibling sidecar subtitles without re-reading cold storage.
type ExistingSidecarSubtitleReader interface {
	ListSidecarSubtitles(ctx context.Context, assetID int64, mediaRevision int32) ([]ExternalSubtitleRecord, error)
}

func formatSidecarSubtitleStamp(subRelPath string, stamp ingest.SidecarFileStamp) string {
	return fmt.Sprintf("%s:%d:%d", path.Base(subRelPath), stamp.Size, stamp.MtimeNS)
}

// SubtitlePipelineConfig configures a SubtitlePipeline.
type SubtitlePipelineConfig struct {
	Blobs           blob.Store
	BGPool          *gpupool.Pool
	RangeProxy      *LoopbackRangeProxy
	AttachmentStore MediaAttachmentStore
	AssetResolver   AssetResolver
	Logger          *slog.Logger
}

// SubtitlePipeline ingests external sidecar subtitles and extracts embedded
// subtitle tracks and ASS font attachments via the resident Rust helper pool.
type SubtitlePipeline struct {
	blobs           blob.Store
	bgPool          *gpupool.Pool
	rangeProxy      *LoopbackRangeProxy
	attachmentStore MediaAttachmentStore
	assetResolver   AssetResolver
	logger          *slog.Logger
}

// NewSubtitlePipeline constructs a SubtitlePipeline.
func NewSubtitlePipeline(cfg SubtitlePipelineConfig) *SubtitlePipeline {
	return &SubtitlePipeline{
		blobs:           cfg.Blobs,
		bgPool:          cfg.BGPool,
		rangeProxy:      cfg.RangeProxy,
		attachmentStore: cfg.AttachmentStore,
		assetResolver:   cfg.AssetResolver,
		logger:          cfg.Logger,
	}
}

// IngestSidecarSubtitles replaces the scan-owned tracks, reusing existing blob
// keys for unchanged sibling sidecars whenever payload.SidecarStamps matches a
// previously persisted SidecarStamp. A nil list does not request reconciliation.
func (p *SubtitlePipeline) IngestSidecarSubtitles(
	ctx context.Context,
	backend storage.Backend,
	payload ingest.SubtitleExtractPayload,
	subStore ExternalSubtitleStore,
	maxSubtitleBytes int,
) (bool, error) {
	if p == nil || p.blobs == nil || payload.SidecarSubtitles == nil || subStore == nil {
		return false, nil
	}

	var existingByStamp map[string]string
	if !payload.SkipExistingLookup && len(payload.SidecarSubtitles) > 0 && len(payload.SidecarStamps) > 0 {
		if reader, ok := subStore.(ExistingSidecarSubtitleReader); ok {
			existing, err := reader.ListSidecarSubtitles(ctx, payload.AssetID, payload.MediaRevision)
			if err != nil && ctx.Err() != nil {
				return false, ctx.Err()
			}
			if err == nil && len(existing) > 0 {
				existingByStamp = make(map[string]string, len(existing))
				for _, rec := range existing {
					if rec.SidecarStamp != "" && strings.TrimSpace(rec.BlobKey) != "" {
						existingByStamp[rec.SidecarStamp] = rec.BlobKey
					}
				}
			}
		}
	}

	records := make([]ExternalSubtitleRecord, 0, len(payload.SidecarSubtitles))
	for _, subRelPath := range payload.SidecarSubtitles {
		var sidecarStamp string
		if stamp, ok := payload.SidecarStamps[subRelPath]; ok {
			if stamp.Size <= 0 && stamp.MtimeNS > 0 {
				// Walk-discovered 0-byte subtitle file: skip without opening storage.
				continue
			}
			if maxSubtitleBytes > 0 && stamp.Size > int64(maxSubtitleBytes) {
				// Walk-discovered oversized subtitle file: skip without opening storage.
				continue
			}
			sidecarStamp = formatSidecarSubtitleStamp(subRelPath, stamp)
		}

		var key string
		if sidecarStamp != "" {
			key = existingByStamp[sidecarStamp]
		}
		if key == "" {
			readLimit := int64(maxSubtitleBytes) + 1
			if maxSubtitleBytes <= 0 {
				readLimit = 0
			}
			rc, err := backend.OpenRange(ctx, subRelPath, 0, readLimit)
			if errors.Is(err, storage.ErrNotFound) {
				continue
			}
			if err != nil {
				return false, fmt.Errorf("jobs: open sidecar subtitle %q: %w", subRelPath, err)
			}
			raw, readErr := io.ReadAll(io.LimitReader(rc, int64(maxSubtitleBytes)+1))
			_ = rc.Close()
			if readErr != nil {
				return false, fmt.Errorf("jobs: read sidecar subtitle %q: %w", subRelPath, readErr)
			}
			if len(raw) == 0 || len(raw) > maxSubtitleBytes {
				continue
			}
			var putErr error
			key, _, putErr = p.blobs.Put(ctx, bytes.NewReader(raw))
			if putErr != nil {
				return false, fmt.Errorf("jobs: store sidecar subtitle %q: %w", subRelPath, putErr)
			}
		}
		info := subtitle.ParseSidecarFilename(payload.RelPath, subRelPath)
		records = append(records, ExternalSubtitleRecord{
			Codec:        info.Codec,
			Language:     info.Language,
			Title:        info.Title,
			IsDefault:    info.IsDefault,
			IsForced:     info.IsForced,
			BlobKey:      key,
			SidecarStamp: sidecarStamp,
		})
	}
	return subStore.ReplaceSidecarSubtitles(ctx, payload.AssetID, payload.MediaRevision, payload.SubtitleDigest, records)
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
	var persistEmbedded func(ctx context.Context, streamIndex int, blobKey, codec string) error
	switch s := subStore.(type) {
	case EmbeddedSubtitleStore:
		persistEmbedded = func(ctx context.Context, streamIndex int, blobKey, codec string) error {
			return s.SetEmbeddedSubtitleBlobAndCodec(ctx, payload.AssetID, payload.MediaRevision, streamIndex, blobKey, codec)
		}
	case interface {
		SetEmbeddedSubtitleBlobAndCodec(context.Context, int64, int, string, string) error
	}:
		persistEmbedded = func(ctx context.Context, streamIndex int, blobKey, codec string) error {
			return s.SetEmbeddedSubtitleBlobAndCodec(ctx, payload.AssetID, streamIndex, blobKey, codec)
		}
	case interface {
		SetEmbeddedSubtitleBlob(context.Context, int64, int, string) error
	}:
		persistEmbedded = func(ctx context.Context, streamIndex int, blobKey, _ string) error {
			return s.SetEmbeddedSubtitleBlob(ctx, payload.AssetID, streamIndex, blobKey)
		}
	default:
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
	hasFonts, fileSize := p.assetFontAttachmentState(ctx, payload.AssetID, subStore)
	extractFonts := !hasFonts
	extractCtx := ctx
	if fileSize > 0 {
		if _, hasKnown := storage.KnownSizeFromContext(extractCtx); !hasKnown {
			extractCtx = storage.WithKnownSize(extractCtx, fileSize)
		}
	}
	rustSubs, rustFonts, rustErr := RunExtractSubtitles(extractCtx, p.bgPool, p.rangeProxy, backend, payload.RelPath, payload.EmbeddedStreamIndices, extractFonts)
	if rustErr != nil {
		if p.logger != nil {
			p.logger.Warn("rust embedded subtitle extraction failed",
				"asset_id", payload.AssetID,
				"rel_path", payload.RelPath,
				"err", rustErr,
			)
		}
		if isTransientSubtitleExtractError(rustErr) {
			return false, rustErr
		}
		return false, nil
	}
	updated := false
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
		persistSubtitleSidecarManifest(ctx, p.blobs, key, storedCodec, sub.PGSManifestJSON, sub.ASSFontsJSON)
		if err := persistEmbedded(ctx, sub.StreamIndex, key, storedCodec); err != nil {
			return false, err
		}
		updated = true
	}
	if len(rustFonts) > 0 {
		if err := p.persistExtractedFonts(ctx, payload.AssetID, rustFonts, subStore); err != nil {
			return false, err
		}
		updated = true
	}
	return updated, nil
}

// ExtractEmbeddedAttachments extracts container header font attachments without
// reading media stream packets (zero full-file demux). Used by automatic Phase 2
// local ingest for MKV files carrying embedded ASS/SSA tracks.
func (p *SubtitlePipeline) ExtractEmbeddedAttachments(
	ctx context.Context,
	backend storage.Backend,
	assetID int64,
	relPath string,
	subStore ExternalSubtitleStore,
) (bool, error) {
	if p == nil || p.blobs == nil || assetID <= 0 || relPath == "" || backend == nil || subStore == nil {
		return false, nil
	}
	if p.bgPool == nil || !p.bgPool.Enabled() {
		return false, nil
	}
	_, rustFonts, rustErr := RunExtractSubtitles(ctx, p.bgPool, p.rangeProxy, backend, relPath, nil, true)
	if rustErr != nil {
		if p.logger != nil {
			p.logger.Warn("rust embedded font attachment extraction failed",
				"asset_id", assetID,
				"rel_path", relPath,
				"err", rustErr,
			)
		}
		if isTransientSubtitleExtractError(rustErr) {
			return false, rustErr
		}
		return false, nil
	}
	if len(rustFonts) == 0 {
		return false, nil
	}
	if err := p.persistExtractedFonts(ctx, assetID, rustFonts, subStore); err != nil {
		return false, err
	}
	return true, nil
}

// PersistExtractedFonts stores already-extracted embedded font attachments
// (e.g. emitted inline during Rust container probing) into the blob store and
// media attachment table without opening the source container a second time.
func (p *SubtitlePipeline) PersistExtractedFonts(
	ctx context.Context,
	assetID int64,
	rustFonts []ExtractedFont,
	subStore ExternalSubtitleStore,
) (bool, error) {
	if p == nil || p.blobs == nil || assetID <= 0 || len(rustFonts) == 0 {
		return false, nil
	}
	if err := p.persistExtractedFonts(ctx, assetID, rustFonts, subStore); err != nil {
		return false, err
	}
	return true, nil
}

func (p *SubtitlePipeline) persistExtractedFonts(
	ctx context.Context,
	assetID int64,
	rustFonts []ExtractedFont,
	subStore ExternalSubtitleStore,
) error {
	atts := make([]catalog.MediaAttachment, 0, len(rustFonts))
	for _, f := range rustFonts {
		if len(f.Data) == 0 || strings.TrimSpace(f.Filename) == "" {
			continue
		}
		key, _, putErr := p.blobs.Put(ctx, bytes.NewReader(f.Data))
		if putErr != nil {
			return fmt.Errorf("jobs: store rust-extracted font %s: %w", f.Filename, putErr)
		}
		mimeType := strings.TrimSpace(f.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		atts = append(atts, catalog.MediaAttachment{
			AssetID:  assetID,
			Filename: f.Filename,
			MimeType: mimeType,
			BlobKey:  key,
		})
	}
	if len(atts) == 0 {
		return nil
	}
	return p.UpsertMediaAttachments(ctx, assetID, atts, subStore)
}

func (p *SubtitlePipeline) assetHasFontAttachments(ctx context.Context, assetID int64, subStore ExternalSubtitleStore) bool {
	has, _ := p.assetFontAttachmentState(ctx, assetID, subStore)
	return has
}

func (p *SubtitlePipeline) assetFontAttachmentState(ctx context.Context, assetID int64, subStore ExternalSubtitleStore) (bool, int64) {
	if p == nil || assetID <= 0 {
		return false, 0
	}
	if metaResolver, ok := p.assetResolver.(AssetMetaResolver); ok {
		if meta, err := metaResolver.ResolveAssetMeta(ctx, assetID); err == nil {
			for _, att := range meta.Attachments {
				if att.BlobKey != "" && subtitle.IsFontAttachment(att.Filename, att.MimeType) {
					return true, meta.FileSize
				}
			}
			return false, meta.FileSize
		}
	}
	type fontAttachmentChecker interface {
		HasFontAttachments(context.Context, int64) (bool, error)
	}
	if checker, ok := subStore.(fontAttachmentChecker); ok {
		if has, err := checker.HasFontAttachments(ctx, assetID); err == nil {
			return has, 0
		}
	}
	if checker, ok := p.attachmentStore.(fontAttachmentChecker); ok {
		if has, err := checker.HasFontAttachments(ctx, assetID); err == nil {
			return has, 0
		}
	}
	return false, 0
}

func isTransientSubtitleExtractError(err error) bool {
	return errors.Is(err, gpupool.ErrPoolBusy) ||
		errors.Is(err, gpupool.ErrHelperUnavailable) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled)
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

// persistSubtitleSidecarManifest stores Rust-precomputed PGS window manifests
// (<key>.pgs-manifest.json) and ASS font/codepoint manifests (<key>.ass-fonts.json)
// emitted by goby-cpu-worker (`extract_subs`) alongside extracted subtitle blobs
// so playback startup never scans cold .sup or .ass payloads. Best-effort: errors
// never fail ingest.
func persistSubtitleSidecarManifest(
	ctx context.Context,
	store blob.Store,
	blobKey string,
	codec string,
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
		}
	}
}
