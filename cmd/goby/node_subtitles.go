package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/storage"
)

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
