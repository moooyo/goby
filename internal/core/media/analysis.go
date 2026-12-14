package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/bus"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	DefaultTrickplayIntervalMS  uint32 = 10_000
	MinTrickplayIntervalMS      uint32 = 1_000
	MaxTrickplayIntervalMS      uint32 = 600_000
	DefaultOnDemandProbeTimeout        = 5 * time.Second
)

// AnalysisPayload is the JSON payload for jobs.KindMediaAnalysis.
type AnalysisPayload struct {
	RestoreRequired bool   `json:"restore_required,omitempty"`
	MediaRevision   int32  `json:"media_revision,omitempty"`
	AssetID         int64  `json:"asset_id"`
	LibraryID       int64  `json:"library_id,omitempty"`
	RelPath         string `json:"rel_path,omitempty"`
	IntervalMS      uint32 `json:"interval_ms,omitempty"`
}

// ProbeFlightResult carries the coalesced outcome of a singleflight probe
// (and optional fused goby.idx.v2 build) for one asset.
type ProbeFlightResult struct {
	Facts              probe.AssetFacts
	Updated            bool
	IndexBlob          []byte
	IndexUnsupported   bool
	EmbeddedSubIndices []int
	PrimaryItemID      int64
}

// AnalyzerConfig configures an Analyzer coordinating on-demand probing,
// trickplay BIF generation, container chapter extraction, and intro/credits
// marker detection.
type AnalyzerConfig struct {
	Logger          *slog.Logger
	Blobs           blob.Store
	BGPool          *gpupool.Pool
	Prober          ingest.Prober
	ProbeRepo       ingest.AssetProbeRepository
	TargetResolver  LibraryTargetResolver
	AssetResolver   AssetResolver
	Catalog         *catalog.Service
	EventBus        bus.Bus
	JobsRunner      *jobs.Runner
	AttachmentStore MediaAttachmentStore
	MarkerStore     MediaMarkerStore
	AutoMarkerStore AutoMarkerStore
}

// Analyzer coordinates singleflight Rust media probing, trickplay BIF building,
// and chapter/intro/credits marker analysis.
type Analyzer struct {
	logger          *slog.Logger
	blobs           blob.Store
	bgPool          *gpupool.Pool
	mediaProber     ingest.Prober
	probeRepo       ingest.AssetProbeRepository
	targetResolver  LibraryTargetResolver
	assetResolver   AssetResolver
	catalog         *catalog.Service
	eventBus        bus.Bus
	jobsRunner      *jobs.Runner
	attachmentStore MediaAttachmentStore
	markerStore     MediaMarkerStore
	autoMarkerStore AutoMarkerStore
	probeFlight     *singleflight.Group[int64, ProbeFlightResult]
}

// NewAnalyzer constructs an Analyzer with a bounded singleflight group.
func NewAnalyzer(cfg AnalyzerConfig) *Analyzer {
	return &Analyzer{
		logger:          cfg.Logger,
		blobs:           cfg.Blobs,
		bgPool:          cfg.BGPool,
		mediaProber:     cfg.Prober,
		probeRepo:       cfg.ProbeRepo,
		targetResolver:  cfg.TargetResolver,
		assetResolver:   cfg.AssetResolver,
		catalog:         cfg.Catalog,
		eventBus:        cfg.EventBus,
		jobsRunner:      cfg.JobsRunner,
		attachmentStore: cfg.AttachmentStore,
		markerStore:     cfg.MarkerStore,
		autoMarkerStore: cfg.AutoMarkerStore,
		probeFlight:     singleflight.New[int64, ProbeFlightResult](DefaultRustProbeLimit),
	}
}

// NormalizeTrickplayIntervalMS clamps raw into [MinTrickplayIntervalMS, MaxTrickplayIntervalMS].
func NormalizeTrickplayIntervalMS(raw uint32) uint32 {
	if raw == 0 {
		return DefaultTrickplayIntervalMS
	}
	if raw < MinTrickplayIntervalMS {
		return MinTrickplayIntervalMS
	}
	if raw > MaxTrickplayIntervalMS {
		return MaxTrickplayIntervalMS
	}
	return raw
}

// InvalidateAssetAndItems performs targeted local & cross-node DetailCache +
// AssetResolver invalidation for all catalog items referencing assetID (across
// both media_versions and playable_segments) without triggering a full-library
// RefreshLibrary wipe or leaving peer DetailCaches stale.
func InvalidateAssetAndItems(
	ctx context.Context,
	assetResolver AssetResolver,
	cat *catalog.Service,
	eventBus bus.Bus,
	assetID, libraryID, fallbackItemID int64,
	reason string,
) {
	if inv, ok := assetResolver.(interface{ InvalidateAsset(int64) }); ok && assetID > 0 {
		inv.InvalidateAsset(assetID)
	}
	var itemIDs []int64
	if r, ok := assetResolver.(interface {
		ResolveAssetItemIDs(context.Context, int64) ([]int64, error)
	}); ok && assetID > 0 {
		if resolved, err := r.ResolveAssetItemIDs(ctx, assetID); err == nil && len(resolved) > 0 {
			itemIDs = resolved
		}
	}
	if len(itemIDs) == 0 && fallbackItemID > 0 {
		itemIDs = []int64{fallbackItemID}
	}
	if cat != nil {
		for _, id := range itemIDs {
			if id > 0 {
				cat.InvalidateDetail(id)
			}
		}
	}
	if eventBus != nil {
		payload := map[string]any{
			"asset_id":   assetID,
			"library_id": libraryID,
			"asset_only": true,
			"reason":     reason,
		}
		if len(itemIDs) > 0 {
			payload["item_ids"] = itemIDs
		}
		_ = bus.PublishCatalogWakeup(ctx, eventBus, payload)
	}
}

// RunMediaAnalysis generates trickplay BIF archives and extracts container
// chapters + auto-detected intro/credits markers for payload.AssetID.
func (a *Analyzer) RunMediaAnalysis(
	ctx context.Context,
	payload AnalysisPayload,
	targetResolver LibraryTargetResolver,
	subStore ExternalSubtitleStore,
) error {
	if a == nil {
		return nil
	}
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
	} else if a.assetResolver != nil {
		meta, b, err := a.assetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if !payload.RestoreRequired && errors.Is(err, ErrAssetNotFound) {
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
		if payload.RestoreRequired {
			return fmt.Errorf("restore: trickplay input unavailable for asset %d", payload.AssetID)
		}
		return nil
	}

	intervalMS := NormalizeTrickplayIntervalMS(payload.IntervalMS)
	var bifBytes []byte
	if a.bgPool != nil && a.bgPool.Enabled() {
		rawBIF, rustErr := RunBuildBIF(ctx, a.bgPool, backend, relPath, int64(intervalMS), DefaultRustBIFWidth)
		if rustErr != nil {
			return fmt.Errorf("jobs: build trickplay BIF via Rust media engine for asset %d: %w", payload.AssetID, rustErr)
		}
		bifBytes = rawBIF
	} else if a.logger != nil {
		a.logger.Warn("trickplay BIF generation skipped: resident Rust media engine pool is not configured",
			"asset_id", payload.AssetID,
			"rel_path", relPath,
		)
	}

	_, hasStore := subStore.(MediaAttachmentStore)
	if payload.RestoreRequired && (len(bifBytes) == 0 || a.blobs == nil || (!hasStore && a.attachmentStore == nil)) {
		return fmt.Errorf("restore: no trickplay output for asset %d", payload.AssetID)
	}
	updated := false
	if len(bifBytes) > 0 && a.blobs != nil {
		blobKey, _, err := a.blobs.Put(ctx, bytes.NewReader(bifBytes))
		if err != nil {
			return fmt.Errorf("jobs: store trickplay BIF blob for asset %d: %w", payload.AssetID, err)
		}
		att := catalog.MediaAttachment{
			AssetID:  payload.AssetID,
			Filename: TrickplayBIFFilename,
			MimeType: ContentTypeBIF,
			BlobKey:  blobKey,
		}
		if err := a.upsertMediaAttachments(ctx, payload.AssetID, []catalog.MediaAttachment{att}, subStore); err != nil {
			return err
		}
		updated = true
	}

	if markersUpdated, mErr := a.AnalyzeChaptersAndMarkers(ctx, payload.AssetID, backend, relPath, 0, nil, false, subStore); mErr != nil {
		return mErr
	} else if markersUpdated {
		updated = true
	}

	if updated {
		InvalidateAssetAndItems(ctx, a.assetResolver, a.catalog, a.eventBus, payload.AssetID, libraryID, 0, "media_analysis")
	}
	return nil
}

// OnDemandProbeItem probes any pending active assets attached to detail via
// singleflight-deduplicated Rust libavformat probing so first-touch Detail and
// PlaybackInfo/Session calls always observe complete stream, HDR, subtitle,
// and duration metadata even immediately after a Phase 1 fast scan.
func (a *Analyzer) OnDemandProbeItem(ctx context.Context, detail *catalog.ItemDetail) bool {
	if a == nil || detail == nil || a.mediaProber == nil || a.probeRepo == nil {
		return false
	}
	probedAny := false
	seen := make(map[int64]struct{}, 4)
	for i := range detail.Versions {
		for j := range detail.Versions[i].Assets {
			asset := &detail.Versions[i].Assets[j]
			if asset.ID <= 0 || asset.Status != "active" || asset.ProbeSource != probe.SourcePending {
				continue
			}
			if _, dup := seen[asset.ID]; dup {
				continue
			}
			seen[asset.ID] = struct{}{}

			var backend storage.Backend
			if a.targetResolver != nil && detail.LibraryID > 0 {
				if tgt, err := a.targetResolver(ctx, detail.LibraryID); err == nil {
					backend = tgt.Backend
				}
			}
			if backend == nil && a.assetResolver != nil {
				if _, be, err := a.assetResolver.ResolveAsset(ctx, asset.ID); err == nil {
					backend = be
				}
			}
			if backend == nil {
				continue
			}

			_, updated, err := a.EnsureAssetProbed(ctx, asset.ID, detail.LibraryID, asset.RelPath, asset.MediaRevision, backend, DefaultOnDemandProbeTimeout)
			if err != nil && a.logger != nil {
				a.logger.Debug("on-demand rust probe skipped",
					"item_id", detail.ID,
					"asset_id", asset.ID,
					"rel_path", asset.RelPath,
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

// EnsureAssetProbed executes singleflight-coalesced Rust probing for assetID,
// atomically persists probe facts (streams, duration, bitrate, chapters, and
// playable_segments windows), invalidates local and peer caches, and enqueues
// embedded subtitle extraction when subtitle tracks are discovered.
func (a *Analyzer) EnsureAssetProbed(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
) (probe.AssetFacts, bool, error) {
	res, err := a.EnsureAssetProbedEx(ctx, assetID, libraryID, relPath, 0, mediaRevision, backend, timeout, false, true)
	return res.Facts, res.Updated, err
}

// EnsureAssetProbedEx runs singleflight-coalesced probing and, when wantIndex
// is true against a resident *RustMediaProber, fuses libavformat probing and
// goby.idx.v2 index building into a single Rust helper IPC round-trip.
// When enqueueEmbeddedSubs is true (playback on-demand path), discovered
// embedded text subtitle tracks are enqueued asynchronously as KindSubtitleExtract;
// when false (background KindBuildMediaIndex), callers extract them inline in
// the same wake-up window using ProbeFlightResult.EmbeddedSubIndices.
func (a *Analyzer) EnsureAssetProbedEx(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	sourceMtimeNS int64,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
	wantIndex bool,
	enqueueEmbeddedSubs bool,
) (ProbeFlightResult, error) {
	if a == nil || assetID <= 0 || backend == nil || a.mediaProber == nil || a.probeRepo == nil {
		return ProbeFlightResult{}, nil
	}
	if timeout <= 0 {
		timeout = DefaultRustProbeLimit
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	run := func(flightCtx context.Context) (ProbeFlightResult, error) {
		var (
			facts            probe.AssetFacts
			indexBlob        []byte
			indexUnsupported bool
			err              error
			usedFused        bool
		)
		// When running Phase 2 background probe+index against the resident Rust
		// helper pool (default *RustMediaProber), fuse libavformat probe and
		// goby.idx.v2 build into one single helper IPC round-trip.
		if wantIndex && a.bgPool != nil && a.bgPool.Enabled() {
			if _, isRustProber := a.mediaProber.(*RustMediaProber); isRustProber {
				var unsupReason string
				facts, indexBlob, unsupReason, err = RunProbeAndBuildMediaIndex(
					flightCtx,
					a.bgPool,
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
			facts, err = a.mediaProber.Probe(flightCtx, backend, relPath)
		}
		if err != nil {
			if !isTransientProbeError(err) {
				if ok, merr := a.probeRepo.MarkAssetProbeFailed(flightCtx, assetID, mediaRevision); merr == nil && ok {
					if inv, ok := a.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
						inv.InvalidateAsset(assetID)
					}
					return ProbeFlightResult{Updated: true}, err
				}
			}
			return ProbeFlightResult{}, err
		}
		if facts.ProbeSource == "" || facts.ProbeSource == probe.SourcePending {
			facts.ProbeSource = probe.SourceRust
		}
		updated, itemIDs, uerr := a.probeRepo.UpdateAssetProbeFacts(flightCtx, assetID, mediaRevision, facts)
		if uerr != nil {
			return ProbeFlightResult{}, uerr
		}
		var (
			embeddedSubIndices []int
			primaryItemID      int64
		)
		if updated {
			if len(itemIDs) > 0 {
				primaryItemID = itemIDs[0]
			}
			if len(facts.Chapters) > 0 {
				_ = a.replaceContainerChapters(flightCtx, assetID, facts.Chapters, nil)
			}
			if inv, ok := a.assetResolver.(interface{ InvalidateAsset(int64) }); ok {
				inv.InvalidateAsset(assetID)
			}
			if a.catalog != nil {
				for _, itemID := range itemIDs {
					a.catalog.InvalidateDetail(itemID)
				}
			}
			if a.eventBus != nil {
				_ = bus.PublishCatalogWakeup(flightCtx, a.eventBus, map[string]any{
					"asset_id":   assetID,
					"library_id": libraryID,
					"item_ids":   itemIDs,
					"asset_only": true,
					"reason":     "rust_probe",
				})
			}
			isMKV := isMKVRelPathOrContainer(facts.Container, relPath)
			for _, st := range facts.Streams {
				if st.Kind == probe.KindSubtitle {
					if isMKV && isPGSSubtitleCodec(st.Codec) {
						continue
					}
					embeddedSubIndices = append(embeddedSubIndices, st.Index)
				}
			}
			if enqueueEmbeddedSubs && a.jobsRunner != nil && len(embeddedSubIndices) > 0 {
				enqCtx, enqCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_, _, _ = a.jobsRunner.Enqueue(enqCtx, jobs.EnqueueRequest{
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
		return ProbeFlightResult{
			Facts:              facts,
			Updated:            updated,
			IndexBlob:          indexBlob,
			IndexUnsupported:   indexUnsupported,
			EmbeddedSubIndices: embeddedSubIndices,
			PrimaryItemID:      primaryItemID,
		}, nil
	}

	if a.probeFlight != nil {
		return a.probeFlight.Do(probeCtx, assetID, run)
	}
	return run(probeCtx)
}

// AnalyzeChaptersAndMarkers persists container chapter markers (promoting intro
// and credits titles) and runs background keyframe luma detection for missing
// intro/credits markers on assets >= 3 minutes.
func (a *Analyzer) AnalyzeChaptersAndMarkers(
	ctx context.Context,
	assetID int64,
	backend storage.Backend,
	relPath string,
	durationMS int64,
	knownChapters []probe.ChapterFacts,
	alreadyProbed bool,
	subStore ExternalSubtitleStore,
) (bool, error) {
	if a == nil {
		return false, nil
	}
	updated := false
	chapters := knownChapters
	var chErr error
	if !alreadyProbed && len(chapters) == 0 && a.mediaProber != nil {
		if facts, perr := a.mediaProber.Probe(ctx, backend, relPath); perr != nil {
			chErr = perr
		} else {
			chapters = facts.Chapters
			if durationMS <= 0 && facts.DurationMS > 0 {
				durationMS = facts.DurationMS
			}
		}
	}
	if chErr != nil {
		if a.logger != nil {
			a.logger.Warn("container chapter extraction skipped",
				"asset_id", assetID,
				"rel_path", relPath,
				"err", chErr,
			)
		}
	} else if len(chapters) > 0 {
		if err := a.replaceContainerChapters(ctx, assetID, chapters, subStore); err != nil {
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
	if (!hasIntro || !hasCredits) && a.bgPool != nil && a.bgPool.Enabled() {
		detected, detErr := RunDetectMarkers(ctx, a.bgPool, backend, relPath, durationMS)
		if detErr != nil {
			if a.logger != nil {
				a.logger.Debug("auto intro/credits marker detection skipped",
					"asset_id", assetID,
					"rel_path", relPath,
					"err", detErr,
				)
			}
		} else if len(detected) > 0 {
			filtered := make([]DetectedMarker, 0, len(detected))
			for _, m := range detected {
				if (m.Kind == "intro" && hasIntro) || (m.Kind == "credits" && hasCredits) {
					continue
				}
				if m.Kind == "intro" || m.Kind == "credits" {
					filtered = append(filtered, m)
				}
			}
			if len(filtered) > 0 {
				if err := a.upsertAutoDetectedMarkers(ctx, assetID, filtered); err != nil {
					return false, err
				}
				updated = true
			}
		}
	}
	return updated, nil
}

func isMKVRelPathOrContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mkv", "matroska", "webm", "mka", "mks":
		return true
	default:
		return false
	}
}

func isPGSSubtitleCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "sup":
		return true
	default:
		return false
	}
}

func (a *Analyzer) upsertMediaAttachments(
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
	if a.attachmentStore != nil {
		return a.attachmentStore.UpsertMediaAttachments(ctx, assetID, attachments)
	}
	return nil
}

func (a *Analyzer) replaceContainerChapters(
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
	if a.markerStore != nil {
		return a.markerStore.ReplaceContainerChapters(ctx, assetID, chapters)
	}
	return nil
}

func (a *Analyzer) upsertAutoDetectedMarkers(
	ctx context.Context,
	assetID int64,
	markers []DetectedMarker,
) error {
	if assetID <= 0 || len(markers) == 0 || a.autoMarkerStore == nil {
		return nil
	}
	return a.autoMarkerStore.UpsertAutoDetectedMarkers(ctx, assetID, markers)
}

// ClassifyChapterMarkerKind maps common multilingual chapter titles to "intro"
// or "credits" marker kinds, or "" when the chapter is a regular scene marker.
func ClassifyChapterMarkerKind(title string) string {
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
		switch ClassifyChapterMarkerKind(ch.Title) {
		case "intro":
			hasIntro = true
		case "credits":
			hasCredits = true
		}
	}
	return hasIntro, hasCredits
}
