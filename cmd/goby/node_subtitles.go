package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
