package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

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
