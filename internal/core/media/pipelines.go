package media

import (
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/gpupool"
	"github.com/moooyo/goby/internal/platform/blob"
)

// PipelinesConfig configures construction of the background media analysis and
// subtitle extraction pipelines along with their optional PG media store.
type PipelinesConfig struct {
	Logger         *slog.Logger
	Blobs          blob.Store
	BGPool         *gpupool.Pool
	RangeProxy     *LoopbackRangeProxy
	Prober         ingest.Prober
	ProbeRepo      ingest.AssetProbeRepository
	TargetResolver LibraryTargetResolver
	AssetResolver  AssetResolver
	Catalog        *catalog.Service
	Notifier       catalog.CatalogNotifier
	JobsRunner     *jobs.Runner
	BackgroundPG   *pgxpool.Pool
}

// Pipelines bundles the constructed media Analyzer, SubtitlePipeline, and
// optional PostgreSQL stores.
type Pipelines struct {
	Analyzer            *Analyzer
	Subtitles           *SubtitlePipeline
	AssetItemIDResolver AssetItemIDResolver
	AutoMediaRepo       AutoMediaSweepRepository
}

// BuildPipelines constructs the media analysis and subtitle pipelines and wires
// them to PGMediaStore when BackgroundPG is configured.
func BuildPipelines(cfg PipelinesConfig) Pipelines {
	var (
		attStore        MediaAttachmentStore
		markerStore     MediaMarkerStore
		autoMarkerStore AutoMarkerStore
		itemIDResolver  AssetItemIDResolver
		autoMediaRepo   AutoMediaSweepRepository
	)
	if cfg.BackgroundPG != nil {
		pgStore := NewPGMediaStore(cfg.BackgroundPG)
		attStore = pgStore
		markerStore = pgStore
		autoMarkerStore = pgStore
		itemIDResolver = pgStore
		autoMediaRepo = pgStore
	}
	return Pipelines{
		Analyzer: NewAnalyzer(AnalyzerConfig{
			Logger:          cfg.Logger,
			Blobs:           cfg.Blobs,
			BGPool:          cfg.BGPool,
			RangeProxy:      cfg.RangeProxy,
			Prober:          cfg.Prober,
			ProbeRepo:       cfg.ProbeRepo,
			TargetResolver:  cfg.TargetResolver,
			AssetResolver:   cfg.AssetResolver,
			Catalog:         cfg.Catalog,
			Notifier:        cfg.Notifier,
			JobsRunner:      cfg.JobsRunner,
			AttachmentStore: attStore,
			MarkerStore:     markerStore,
			AutoMarkerStore: autoMarkerStore,
		}),
		Subtitles: NewSubtitlePipeline(SubtitlePipelineConfig{
			Blobs:           cfg.Blobs,
			BGPool:          cfg.BGPool,
			RangeProxy:      cfg.RangeProxy,
			AttachmentStore: attStore,
			AssetResolver:   cfg.AssetResolver,
			Logger:          cfg.Logger,
		}),
		AssetItemIDResolver: itemIDResolver,
		AutoMediaRepo:       autoMediaRepo,
	}
}
