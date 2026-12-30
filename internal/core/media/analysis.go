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
	MediaRevision int32  `json:"media_revision,omitempty"`
	AssetID       int64  `json:"asset_id"`
	LibraryID     int64  `json:"library_id,omitempty"`
	RelPath       string `json:"rel_path,omitempty"`
	IntervalMS    uint32 `json:"interval_ms,omitempty"`
}

// ProbeFlightResult carries the coalesced outcome of a singleflight probe
// for one asset.
type ProbeFlightResult struct {
	Facts              probe.AssetFacts
	Updated            bool
	ObservedNonPending bool
	DeferredInvalidate bool
	EmbeddedSubIndices []int
	PrimaryItemID      int64
	ItemIDs            []int64
	ExtractedFonts     []ExtractedFont
	FontsHandled       bool
	FontsPersisted     bool
}

// AnalyzerConfig configures an Analyzer coordinating on-demand probing,
// trickplay BIF generation, container chapter extraction, and intro/credits
// marker detection.
type AnalyzerConfig struct {
	Logger          *slog.Logger
	Blobs           blob.Store
	BGPool          *gpupool.Pool
	RangeProxy      *LoopbackRangeProxy
	Prober          ingest.Prober
	ProbeRepo       ingest.AssetProbeRepository
	TargetResolver  LibraryTargetResolver
	AssetResolver   AssetResolver
	Catalog         *catalog.Service
	Notifier        catalog.CatalogNotifier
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
	rangeProxy      *LoopbackRangeProxy
	mediaProber     ingest.Prober
	probeRepo       ingest.AssetProbeRepository
	targetResolver  LibraryTargetResolver
	assetResolver   AssetResolver
	catalog         *catalog.Service
	notifier        catalog.CatalogNotifier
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
		rangeProxy:      cfg.RangeProxy,
		mediaProber:     cfg.Prober,
		probeRepo:       cfg.ProbeRepo,
		targetResolver:  cfg.TargetResolver,
		assetResolver:   cfg.AssetResolver,
		catalog:         cfg.Catalog,
		notifier:        cfg.Notifier,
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

func assetResolverCoveredBy(projResolver, target AssetResolver) bool {
	if projResolver == nil || target == nil {
		return false
	}
	if projResolver == target {
		return true
	}
	if checker, ok := projResolver.(interface{ ContainsAssetResolver(AssetResolver) bool }); ok {
		return checker.ContainsAssetResolver(target)
	}
	return false
}

func invalidateAssetWithKnownItems(
	ctx context.Context,
	assetResolver AssetResolver,
	cat *catalog.Service,
	notifier catalog.CatalogNotifier,
	assetID, libraryID int64,
	itemIDs []int64,
	reason string,
) {
	proj, isProj := notifier.(*CatalogProjector)
	if !(isProj && proj != nil && assetResolverCoveredBy(proj.cfg.AssetResolver, assetResolver)) {
		if inv, ok := assetResolver.(interface{ InvalidateAsset(int64) }); ok && assetID > 0 {
			inv.InvalidateAsset(assetID)
		}
	}
	// When notifier is a CatalogProjector bound to cat, NotifyCatalogChanged
	// already performs a single library-scoped RefreshItems for itemIDs. Calling
	// cat.InvalidateDetail first would duplicate detail eviction and bump the
	// global catalog generation whenever a cold item is absent from detailCache.
	if !(isProj && proj != nil && proj.cfg.Catalog == cat) && cat != nil && len(itemIDs) > 0 {
		if libraryID > 0 {
			_ = cat.RefreshItems(ctx, libraryID, itemIDs)
		} else {
			for _, id := range itemIDs {
				if id > 0 {
					cat.InvalidateDetail(id)
				}
			}
		}
	}
	if notifier != nil {
		notifier.NotifyCatalogChanged(ctx, catalog.CatalogDelta{
			LibraryID: libraryID,
			ItemIDs:   itemIDs,
			AssetIDs:  []int64{assetID},
			AssetOnly: true,
			Reason:    reason,
		})
	}
}

// InvalidateAssetWithKnownItems performs targeted DetailCache + AssetResolver
// invalidation using caller-known item IDs without querying PostgreSQL again.
func InvalidateAssetWithKnownItems(
	ctx context.Context,
	assetResolver AssetResolver,
	cat *catalog.Service,
	notifier catalog.CatalogNotifier,
	assetID, libraryID int64,
	itemIDs []int64,
	reason string,
) {
	invalidateAssetWithKnownItems(ctx, assetResolver, cat, notifier, assetID, libraryID, itemIDs, reason)
}

type atomicMarkLocalIngestKey struct{}

// WithAtomicMarkLocalIngest requests EnsureAssetProbed* to atomically advance
// media_assets.local_ingest_revision inside the same UpdateAssetProbeFacts
// transaction when the asset has no deferred sidecar/font work.
func WithAtomicMarkLocalIngest(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, atomicMarkLocalIngestKey{}, true)
}

func wantsAtomicMarkLocalIngest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(atomicMarkLocalIngestKey{}).(bool)
	return v
}

// InvalidateAssetAndItems performs targeted DetailCache + AssetResolver
// invalidation for all catalog items referencing assetID (across both
// media_versions and playable_segments) without triggering a full-library
// RefreshLibrary wipe.
func InvalidateAssetAndItems(
	ctx context.Context,
	assetResolver AssetResolver,
	cat *catalog.Service,
	notifier catalog.CatalogNotifier,
	assetID, libraryID, fallbackItemID int64,
	reason string,
) {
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
	invalidateAssetWithKnownItems(ctx, assetResolver, cat, notifier, assetID, libraryID, itemIDs, reason)
}

// RunMediaAnalysis generates trickplay BIF archives and extracts container
// chapters + auto-detected intro/credits markers for payload.AssetID in a
// single-pass `analyze_video` keyframe decode without redundant re-probing.
func (a *Analyzer) RunMediaAnalysis(
	ctx context.Context,
	payload AnalysisPayload,
	targetResolver LibraryTargetResolver,
	subStore ExternalSubtitleStore,
) error {
	if a == nil {
		return nil
	}
	store, _ := a.attachmentStore.(timelineAnalysisStore)
	if payload.MediaRevision > 0 && store != nil {
		current, err := store.AssetAnalysisCurrent(ctx, payload.AssetID, payload.MediaRevision)
		if err != nil || !current {
			return err
		}
	}
	var (
		backend     storage.Backend
		relPath     = strings.TrimSpace(payload.RelPath)
		libraryID   = payload.LibraryID
		libraryKind string
		durationMS  int64
		probeSource string
		asset       AssetMeta
	)
	if payload.MediaRevision == 0 && libraryID > 0 && relPath != "" && targetResolver != nil {
		target, err := targetResolver(ctx, libraryID)
		if err != nil {
			return err
		}
		backend = target.Backend
		libraryKind = strings.ToLower(strings.TrimSpace(target.Kind))
		// Read already-probed metadata (DurationMS / ProbeSource) from DB/cache
		// without opening storage so we never re-probe an already-probed asset.
		if metaResolver, ok := a.assetResolver.(AssetMetaResolver); ok && payload.AssetID > 0 {
			if meta, merr := metaResolver.ResolveAssetMeta(ctx, payload.AssetID); merr == nil {
				asset = meta
				durationMS = meta.DurationMS
				probeSource = meta.ProbeSource
				if libraryKind == "" {
					libraryKind = strings.ToLower(strings.TrimSpace(meta.LibraryKind))
				}
			}
		}
	} else if a.assetResolver != nil {
		meta, b, err := a.assetResolver.ResolveAsset(ctx, payload.AssetID)
		if err != nil {
			if errors.Is(err, ErrAssetNotFound) {
				return nil
			}
			return err
		}
		if payload.MediaRevision > 0 && meta.MediaRevision != payload.MediaRevision {
			return nil
		}
		asset = meta
		backend = b
		libraryKind = strings.ToLower(strings.TrimSpace(meta.LibraryKind))
		durationMS = meta.DurationMS
		probeSource = meta.ProbeSource
		if relPath == "" || payload.MediaRevision > 0 {
			relPath = meta.RelPath
		}
		if libraryID <= 0 || payload.MediaRevision > 0 {
			libraryID = meta.LibraryID
		}
	}
	if backend == nil || relPath == "" {
		return nil
	}

	const minAutoMarkerDurationMS = 180_000
	alreadyProbed := probeSource != "" && probeSource != probe.SourcePending
	// Music libraries and probed assets with zero video tracks have no video
	// keyframes for trickplay BIF or visual intro/credits markers; skip before
	// opening cold storage.
	if libraryKind == ingest.LibraryKindMusic || (alreadyProbed && asset.Video == nil) {
		return nil
	}
	// Movies rely on container chapters rather than black-frame intro/credits scans,
	// avoiding extra seeks and false-positive studio-logo intro markers.
	wantMarkers := (durationMS <= 0 || durationMS >= minAutoMarkerDurationMS) && libraryKind != ingest.LibraryKindMovie

	intervalMS := NormalizeTrickplayIntervalMS(payload.IntervalMS)
	anCtx := ctx
	if asset.FileSize > 0 {
		anCtx = storage.WithKnownSize(ctx, asset.FileSize)
	}
	var (
		bifBytes    []byte
		analysisOut RustAnalyzeVideoOutput
		ranFused    bool
	)
	if a.bgPool != nil && a.bgPool.Enabled() {
		rawBIF, out, rustErr := RunAnalyzeVideo(
			anCtx,
			a.bgPool,
			a.rangeProxy,
			backend,
			relPath,
			int64(intervalMS),
			DefaultRustBIFWidth,
			durationMS,
			true,
			wantMarkers,
		)
		if rustErr != nil {
			var jobErr gpupool.JobError
			if errors.As(rustErr, &jobErr) && jobErr.Code == "invalid_stream" {
				return jobs.PermanentError(fmt.Errorf("jobs: analyze video (BIF + markers) via Rust media engine for asset %d: %w", payload.AssetID, rustErr))
			}
			return fmt.Errorf("jobs: analyze video (BIF + markers) via Rust media engine for asset %d: %w", payload.AssetID, rustErr)
		}
		bifBytes = rawBIF
		analysisOut = out
		ranFused = true
	} else if a.logger != nil {
		a.logger.Warn("media analysis skipped: resident Rust media engine pool is not configured",
			"asset_id", payload.AssetID,
			"rel_path", relPath,
		)
	}

	// Fast coalesced persistence path: commit BIF + change-detected chapters/auto
	// markers + timeline in ONE single PostgreSQL transaction (write-before-commit
	// for blobs, zero redundant AssetAnalysisCurrent or ResolveAssetItemIDs).
	if coalesced, ok := store.(coalescedAnalysisStore); ok && payload.MediaRevision > 0 && ranFused {
		var write MediaAnalysisWrite
		if len(bifBytes) > 0 && a.blobs != nil {
			bifKey, _, err := a.blobs.Put(ctx, bytes.NewReader(bifBytes))
			if err != nil {
				return fmt.Errorf("jobs: store trickplay BIF blob for asset %d: %w", payload.AssetID, err)
			}
			write.BIFBlobKey = bifKey
		}
		write.Chapters = analysisOut.Chapters
		if len(analysisOut.Markers) > 0 {
			hasIntro, hasCredits := chapterMarkersCoverIntroCredits(analysisOut.Chapters)
			for _, m := range analysisOut.Markers {
				if (m.Kind == "intro" && hasIntro) || (m.Kind == "credits" && hasCredits) {
					continue
				}
				if m.Kind == "intro" || m.Kind == "credits" {
					write.Markers = append(write.Markers, m)
				}
			}
		}
		if a.blobs != nil && analysisOut.TimelineJSON != "" {
			rawTimeline := []byte(analysisOut.TimelineJSON)
			if len(rawTimeline) > 0 && len(rawTimeline) <= maxTimelineBytes && validTimelineAnalysis(rawTimeline, asset) {
				tKey, _, err := a.blobs.Put(ctx, bytes.NewReader(rawTimeline))
				if err != nil {
					return fmt.Errorf("jobs: analyze timeline for asset %d: %w", asset.AssetID, err)
				}
				write.TimelineBlobKey = tKey
			}
		}
		updated, itemIDs, err := coalesced.StoreMediaAnalysisResults(ctx, payload.AssetID, payload.MediaRevision, write)
		if err != nil {
			return err
		}
		if updated {
			if len(itemIDs) > 0 {
				InvalidateAssetWithKnownItems(ctx, a.assetResolver, a.catalog, a.notifier, payload.AssetID, libraryID, itemIDs, "media_analysis")
			} else {
				InvalidateAssetAndItems(ctx, a.assetResolver, a.catalog, a.notifier, payload.AssetID, libraryID, 0, "media_analysis")
			}
		}
		return nil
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
		if payload.MediaRevision > 0 && store != nil {
			updated, err = store.StoreAnalysisBIF(ctx, payload.AssetID, payload.MediaRevision, blobKey)
			if err != nil || !updated {
				return err
			}
		} else {
			if err := a.upsertMediaAttachments(ctx, payload.AssetID, []catalog.MediaAttachment{att}, subStore); err != nil {
				return err
			}
			updated = true
		}
	}

	if ranFused {
		if len(analysisOut.Chapters) > 0 {
			var err error
			if payload.MediaRevision > 0 && store != nil {
				err = store.ReplaceAnalysisChapters(ctx, payload.AssetID, payload.MediaRevision, analysisOut.Chapters)
			} else {
				err = a.replaceContainerChapters(ctx, payload.AssetID, analysisOut.Chapters, subStore)
			}
			if err != nil {
				return err
			}
			updated = true
		}
		hasIntro, hasCredits := chapterMarkersCoverIntroCredits(analysisOut.Chapters)
		if len(analysisOut.Markers) > 0 {
			filtered := make([]DetectedMarker, 0, len(analysisOut.Markers))
			for _, m := range analysisOut.Markers {
				if (m.Kind == "intro" && hasIntro) || (m.Kind == "credits" && hasCredits) {
					continue
				}
				if m.Kind == "intro" || m.Kind == "credits" {
					filtered = append(filtered, m)
				}
			}
			if len(filtered) > 0 {
				var err error
				if payload.MediaRevision > 0 && store != nil {
					err = store.StoreAnalysisMarkers(ctx, payload.AssetID, payload.MediaRevision, filtered)
				} else {
					err = a.upsertAutoDetectedMarkers(ctx, payload.AssetID, filtered)
				}
				if err != nil {
					return err
				}
				updated = true
			}
		}
	} else if !alreadyProbed {
		if markersUpdated, mErr := a.AnalyzeChaptersAndMarkers(ctx, payload.AssetID, backend, relPath, durationMS, nil, alreadyProbed, subStore); mErr != nil {
			return mErr
		} else if markersUpdated {
			updated = true
		}
	}

	if payload.MediaRevision > 0 && ranFused && store != nil && a.blobs != nil && analysisOut.TimelineJSON != "" {
		current, err := store.AssetAnalysisCurrent(ctx, asset.AssetID, asset.MediaRevision)
		if err != nil || !current {
			if updated {
				InvalidateAssetAndItems(ctx, a.assetResolver, a.catalog, a.notifier, payload.AssetID, libraryID, 0, "media_analysis")
			}
			return err
		}
		published, err := a.storeInlineTimelineAnalysis(ctx, store, asset, []byte(analysisOut.TimelineJSON))
		if err != nil {
			if updated {
				InvalidateAssetAndItems(ctx, a.assetResolver, a.catalog, a.notifier, payload.AssetID, libraryID, 0, "media_analysis")
			}
			return fmt.Errorf("jobs: analyze timeline for asset %d: %w", asset.AssetID, err)
		}
		if published {
			updated = true
		}
	}
	if updated {
		InvalidateAssetAndItems(ctx, a.assetResolver, a.catalog, a.notifier, payload.AssetID, libraryID, 0, "media_analysis")
	}
	return nil
}

// OnDemandProbeItem probes any pending active assets attached to detail via
// singleflight-deduplicated Rust libavformat probing so first-touch Detail and
// PlaybackInfo/Session calls always observe complete stream, HDR, subtitle,
// and duration metadata even immediately after a Phase 1 fast scan.
func (a *Analyzer) OnDemandProbeItem(ctx context.Context, detail *catalog.ItemDetail) bool {
	return a.OnDemandProbeItemForTarget(ctx, detail, 0, 0)
}

// OnDemandProbeItemForTarget probes pending active assets attached to detail
// scoped to an optional (versionID, assetID) target so playback startup only
// synchronously probes the selected version/asset instead of all versions/parts.
func (a *Analyzer) OnDemandProbeItemForTarget(ctx context.Context, detail *catalog.ItemDetail, versionID, assetID int64) bool {
	if a == nil || detail == nil || a.mediaProber == nil || a.probeRepo == nil {
		return false
	}
	probedAny := false
	seen := make(map[int64]struct{}, 4)
	for i := range detail.Versions {
		v := &detail.Versions[i]
		if versionID > 0 && assetID <= 0 && v.ID != versionID {
			continue
		}
		for j := range v.Assets {
			asset := &v.Assets[j]
			if assetID > 0 && asset.ID != assetID {
				continue
			}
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

			probeCtx := ctx
			if asset.FileSize > 0 {
				probeCtx = storage.WithKnownSize(ctx, asset.FileSize)
			}
			res, err := a.EnsureAssetProbedEx(probeCtx, asset.ID, detail.LibraryID, asset.RelPath, asset.MediaRevision, backend, DefaultOnDemandProbeTimeout, true)
			if err != nil && a.logger != nil {
				a.logger.Debug("on-demand rust probe skipped",
					"item_id", detail.ID,
					"asset_id", asset.ID,
					"rel_path", asset.RelPath,
					"err", err,
				)
			}
			if res.Updated || res.ObservedNonPending {
				if a.catalog != nil && detail.ID > 0 {
					if detail.LibraryID > 0 {
						_ = a.catalog.RefreshItems(ctx, detail.LibraryID, []int64{detail.ID})
					} else {
						a.catalog.InvalidateDetail(detail.ID)
					}
				}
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
		errors.Is(err, gpupool.ErrHelperUnavailable) ||
		errors.Is(err, gpupool.ErrPoolBusy) ||
		errors.Is(err, storage.ErrNotFound)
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
	res, err := a.EnsureAssetProbedEx(ctx, assetID, libraryID, relPath, mediaRevision, backend, timeout, true)
	return res.Facts, res.Updated, err
}

// EnsureAssetProbedEx runs singleflight-coalesced libavformat probing.
// When enqueueEmbeddedSubs is true (playback on-demand path), discovered
// embedded text subtitle tracks are enqueued asynchronously as KindSubtitleExtract;
// when false (background KindProbeMedia), callers extract them inline in
// the same wake-up window using ProbeFlightResult.EmbeddedSubIndices.
func (a *Analyzer) EnsureAssetProbedEx(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
	enqueueEmbeddedSubs bool,
) (ProbeFlightResult, error) {
	return a.ensureAssetProbed(ctx, assetID, libraryID, relPath, mediaRevision, backend, timeout, enqueueEmbeddedSubs, false)
}

// EnsureAssetProbedDeferredInvalidate behaves like EnsureAssetProbedEx while
// skipping intermediate cache/projector invalidation when deferInvalidate is
// true so multi-step ingest pipelines (such as RunAssetLocalIngest) can emit a
// single consolidated invalidation after sidecar subtitle and font writes finish.
func (a *Analyzer) EnsureAssetProbedDeferredInvalidate(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
	enqueueEmbeddedSubs bool,
	deferInvalidate bool,
) (ProbeFlightResult, error) {
	return a.ensureAssetProbed(ctx, assetID, libraryID, relPath, mediaRevision, backend, timeout, enqueueEmbeddedSubs, deferInvalidate)
}

func (a *Analyzer) ensureAssetProbed(
	ctx context.Context,
	assetID int64,
	libraryID int64,
	relPath string,
	mediaRevision int32,
	backend storage.Backend,
	timeout time.Duration,
	enqueueEmbeddedSubs bool,
	deferInvalidate bool,
) (ProbeFlightResult, error) {
	if a == nil || assetID <= 0 || backend == nil || a.mediaProber == nil || a.probeRepo == nil {
		return ProbeFlightResult{}, nil
	}
	if timeout <= 0 {
		timeout = DefaultRustProbeLimit
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	type attachmentProber interface {
		ProbeWithAttachments(context.Context, storage.Backend, string) (probe.AssetFacts, []ExtractedFont, bool, error)
	}

	run := func(flightCtx context.Context) (ProbeFlightResult, error) {
		var (
			facts          probe.AssetFacts
			extractedFonts []ExtractedFont
			fontsHandled   bool
			err            error
		)
		if isMKVRelPathOrContainer("", relPath) {
			if ap, ok := a.mediaProber.(attachmentProber); ok {
				facts, extractedFonts, fontsHandled, err = ap.ProbeWithAttachments(flightCtx, backend, relPath)
			} else {
				facts, err = a.mediaProber.Probe(flightCtx, backend, relPath)
			}
		} else {
			facts, err = a.mediaProber.Probe(flightCtx, backend, relPath)
		}
		if err != nil {
			if !isTransientProbeError(err) {
				if ok, merr := a.probeRepo.MarkAssetProbeFailed(flightCtx, assetID, mediaRevision); merr == nil {
					var itemIDs []int64
					if r, okResolver := a.assetResolver.(interface {
						ResolveAssetItemIDs(context.Context, int64) ([]int64, error)
					}); okResolver && assetID > 0 {
						if resolved, rerr := r.ResolveAssetItemIDs(flightCtx, assetID); rerr == nil && len(resolved) > 0 {
							itemIDs = resolved
						}
					}
					if !deferInvalidate {
						invalidateAssetWithKnownItems(flightCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, itemIDs, "rust_probe_failed")
					}
					if ok {
						return ProbeFlightResult{Updated: true, DeferredInvalidate: deferInvalidate, ItemIDs: itemIDs}, err
					}
					return ProbeFlightResult{ObservedNonPending: true, DeferredInvalidate: deferInvalidate, ItemIDs: itemIDs}, err
				}
			}
			return ProbeFlightResult{}, err
		}
		if facts.ProbeSource == "" || facts.ProbeSource == probe.SourcePending {
			facts.ProbeSource = probe.SourceRust
		}

		type assetProbeWithOptionsRepo interface {
			UpdateAssetProbeFactsWithOptions(context.Context, int64, int32, probe.AssetFacts, ingest.ProbePersistOptions) (bool, []int64, error)
		}

		var (
			updated        bool
			itemIDs        []int64
			uerr           error
			fontsPersisted bool
		)
		if optRepo, ok := a.probeRepo.(assetProbeWithOptionsRepo); ok {
			var opts ingest.ProbePersistOptions
			// Write-before-commit: store inline-extracted MKV font blobs before
			// entering the PostgreSQL transaction so probe facts + fonts commit in
			// one single media_assets UPDATE.
			if len(extractedFonts) > 0 && a.blobs != nil {
				probeAtts := make([]ingest.ProbeAttachment, 0, len(extractedFonts))
				var blobPutErr error
				for _, f := range extractedFonts {
					if len(f.Data) == 0 || strings.TrimSpace(f.Filename) == "" {
						continue
					}
					key, _, perr := a.blobs.Put(flightCtx, bytes.NewReader(f.Data))
					if perr != nil {
						blobPutErr = perr
						break
					}
					mimeType := strings.TrimSpace(f.MimeType)
					if mimeType == "" {
						mimeType = "application/octet-stream"
					}
					probeAtts = append(probeAtts, ingest.ProbeAttachment{
						Filename: f.Filename,
						MimeType: mimeType,
						BlobKey:  key,
					})
				}
				if blobPutErr != nil {
					if a.logger != nil {
						a.logger.Warn("inline probe font attachment persistence skipped",
							"asset_id", assetID,
							"rel_path", relPath,
							"err", blobPutErr,
						)
					}
				} else if len(probeAtts) > 0 {
					opts.Attachments = probeAtts
				}
			}
			// Only coalesce local_ingest_revision completion when the caller has no
			// sidecar work AND inline font extraction (if MKV) is already handled.
			isMKV := isMKVRelPathOrContainer(facts.Container, relPath)
			fontsComplete := !isMKV || (fontsHandled && (len(extractedFonts) == 0 || len(opts.Attachments) > 0))
			if wantsAtomicMarkLocalIngest(flightCtx) && ingest.CanAtomicMarkLocalIngest(flightCtx) && fontsComplete {
				opts.MarkLocalIngestRevision = true
			}
			updated, itemIDs, uerr = optRepo.UpdateAssetProbeFactsWithOptions(flightCtx, assetID, mediaRevision, facts, opts)
			if uerr == nil && updated {
				if len(opts.Attachments) > 0 {
					fontsPersisted = true
				}
				if opts.MarkLocalIngestRevision {
					ingest.NotifyLocalIngestMarked(flightCtx)
				}
			}
		} else {
			updated, itemIDs, uerr = a.probeRepo.UpdateAssetProbeFacts(flightCtx, assetID, mediaRevision, facts)
		}
		if uerr != nil {
			return ProbeFlightResult{}, uerr
		}
		if !updated {
			if !deferInvalidate {
				InvalidateAssetAndItems(flightCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, 0, "rust_probe")
			}
			return ProbeFlightResult{
				Facts:              facts,
				ObservedNonPending: true,
				DeferredInvalidate: deferInvalidate,
				ExtractedFonts:     extractedFonts,
				FontsHandled:       fontsHandled,
			}, nil
		}
		var (
			embeddedSubIndices []int
			primaryItemID      int64
		)
		if updated {
			if len(itemIDs) > 0 {
				primaryItemID = itemIDs[0]
			}
			if !fontsPersisted && len(extractedFonts) > 0 && a.blobs != nil && a.attachmentStore != nil {
				if perr := a.persistExtractedFonts(flightCtx, assetID, extractedFonts); perr != nil {
					if a.logger != nil {
						a.logger.Warn("inline probe font attachment persistence skipped",
							"asset_id", assetID,
							"rel_path", relPath,
							"err", perr,
						)
					}
				} else {
					fontsPersisted = true
				}
			}
			// UpdateAssetProbeFacts already persisted container chapters (including
			// promoted intro/credits markers) atomically in the same transaction;
			// emit a single deduplicated cache/projector invalidation unless deferred.
			if !deferInvalidate {
				invalidateAssetWithKnownItems(flightCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, itemIDs, "rust_probe")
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
			DeferredInvalidate: deferInvalidate,
			EmbeddedSubIndices: embeddedSubIndices,
			PrimaryItemID:      primaryItemID,
			ItemIDs:            itemIDs,
			ExtractedFonts:     extractedFonts,
			FontsHandled:       fontsHandled,
			FontsPersisted:     fontsPersisted,
		}, nil
	}

	var (
		res ProbeFlightResult
		err error
	)
	if a.probeFlight != nil {
		res, err = a.probeFlight.Do(probeCtx, assetID, run)
	} else {
		res, err = run(probeCtx)
	}
	if !deferInvalidate && res.DeferredInvalidate {
		if err != nil {
			invalidateAssetWithKnownItems(probeCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, res.ItemIDs, "rust_probe_failed")
		} else if len(res.ItemIDs) > 0 {
			invalidateAssetWithKnownItems(probeCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, res.ItemIDs, "rust_probe")
		} else {
			InvalidateAssetAndItems(probeCtx, a.assetResolver, a.catalog, a.notifier, assetID, libraryID, 0, "rust_probe")
		}
		res.DeferredInvalidate = false
	}
	return res, err
}

// PersistContainerChapters persists container chapter markers (promoting intro
// and credits titles) without running video keyframe luma decoding. Used by
// automatic Phase 2 local ingest to keep post-scan storage I/O header-only;
// visual keyframe marker detection runs only via explicit KindMediaAnalysis.
func (a *Analyzer) PersistContainerChapters(
	ctx context.Context,
	assetID int64,
	backend storage.Backend,
	relPath string,
	knownChapters []probe.ChapterFacts,
	alreadyProbed bool,
	subStore ExternalSubtitleStore,
) (bool, error) {
	if a == nil || alreadyProbed {
		return false, nil
	}
	chapters := knownChapters
	if len(chapters) == 0 && a.mediaProber != nil && backend != nil && relPath != "" {
		facts, perr := a.mediaProber.Probe(ctx, backend, relPath)
		if perr != nil {
			if a.logger != nil {
				a.logger.Warn("container chapter extraction skipped",
					"asset_id", assetID,
					"rel_path", relPath,
					"err", perr,
				)
			}
			return false, nil
		}
		chapters = facts.Chapters
	}
	if len(chapters) == 0 {
		return false, nil
	}
	if err := a.replaceContainerChapters(ctx, assetID, chapters, subStore); err != nil {
		return false, err
	}
	return true, nil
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
	} else if !alreadyProbed && len(chapters) > 0 {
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
		detected, detErr := RunDetectMarkers(ctx, a.bgPool, a.rangeProxy, backend, relPath, durationMS)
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

func isAudioOnlyRelPathOrContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp3", "flac", "ogg", "oga", "opus", "m4a", "aac", "wav", "aiff", "aif", "wma", "alac", "ape", "wv", "dsf", "dff", "mka":
		return true
	default:
		return false
	}
}

func (a *Analyzer) persistExtractedFonts(
	ctx context.Context,
	assetID int64,
	rustFonts []ExtractedFont,
) error {
	if a == nil || a.blobs == nil || a.attachmentStore == nil || assetID <= 0 || len(rustFonts) == 0 {
		return nil
	}
	atts := make([]catalog.MediaAttachment, 0, len(rustFonts))
	for _, f := range rustFonts {
		if len(f.Data) == 0 || strings.TrimSpace(f.Filename) == "" {
			continue
		}
		key, _, putErr := a.blobs.Put(ctx, bytes.NewReader(f.Data))
		if putErr != nil {
			return fmt.Errorf("jobs: store probe-extracted font %s: %w", f.Filename, putErr)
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
	return a.attachmentStore.UpsertMediaAttachments(ctx, assetID, atts)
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
	return ingest.ClassifyChapterMarkerKind(title)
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
