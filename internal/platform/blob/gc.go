package blob

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// DefaultGCMinAge protects in-flight write-before-commit uploads from being
	// deleted before their authoritative PostgreSQL reference commits.
	DefaultGCMinAge = 24 * time.Hour

	// DefaultMissingAssetRetention retains status='missing' media_assets for 30 days
	// so cross-scan folder moves/renames still relocate via (fingerprint, file_size)
	// before expired missing rows and their derivative blobs are reclaimed.
	DefaultMissingAssetRetention = 30 * 24 * time.Hour

	pgPruneBatchSize = 1000
)

// StaleTmpSweeper is an optional Store extension (implemented by LocalCAS and
// DiskReadThroughCache) that removes abandoned staging files in .tmp during GC.
type StaleTmpSweeper interface {
	SweepStaleTmp(ctx context.Context, cutoff time.Time) (removed int, reclaimedBytes int64, err error)
}

var gcPauseInterval = 250 * time.Millisecond

// GCTarget pairs a diagnostic store name with a Store to sweep.
type GCTarget struct {
	Name  string
	Store Store
}

// GCConfig configures a single mark-and-sweep RunGC pass.
type GCConfig struct {
	LiveKeys   func(ctx context.Context) (map[string]struct{}, error)
	Targets    []GCTarget
	MinAge     time.Duration    // <= 0 defaults to DefaultGCMinAge (24h)
	Now        func() time.Time // nil defaults to time.Now
	PauseCheck func() bool      // optional; pauses briefly when true (e.g. PlaybackPressure)
	DryRun     bool
	Logger     *slog.Logger
}

// GCStoreStats summarizes the mark-and-sweep results for one Store.
type GCStoreStats struct {
	Name           string
	Scanned        int
	Live           int
	SkippedRecent  int
	Deleted        int
	TmpDeleted     int
	ReclaimedBytes int64
	Errors         int
}

// GCStats summarizes the aggregate results of RunGC across all unique targets.
type GCStats struct {
	LiveKeyCount   int
	Deleted        int
	TmpDeleted     int
	ReclaimedBytes int64
	Stores         []GCStoreStats
	Duration       time.Duration
}

// RunGC executes a safe mark-and-sweep garbage-collection pass across cfg.Targets.
// It collects the authoritative live key set once up front (aborting with zero
// deletions if LiveKeys fails), deduplicates aliased target stores, skips any
// blob newer than MinAge to protect concurrent write-before-commit uploads, and
// deletes orphans after each store's Walk completes so database-backed stores
// never hold an open cursor while deleting.
func RunGC(ctx context.Context, cfg GCConfig) (GCStats, error) {
	wallStart := time.Now()
	if err := ctx.Err(); err != nil {
		return GCStats{}, err
	}
	if cfg.LiveKeys == nil {
		return GCStats{}, errors.New("blob: gc requires LiveKeys collector")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	minAge := cfg.MinAge
	if minAge <= 0 {
		minAge = DefaultGCMinAge
	}

	markTime := nowFn().UTC()
	liveKeys, err := cfg.LiveKeys(ctx)
	if err != nil {
		return GCStats{Duration: time.Since(wallStart)}, fmt.Errorf("blob: collect live keys: %w", err)
	}

	stats := GCStats{
		LiveKeyCount: len(liveKeys),
		Stores:       make([]GCStoreStats, 0, len(cfg.Targets)),
	}
	seenStores := make(map[any]struct{}, len(cfg.Targets))
	var errs []error

	for _, target := range cfg.Targets {
		if target.Store == nil {
			continue
		}
		rv := reflect.ValueOf(target.Store)
		if rv.Kind() == reflect.Pointer && rv.IsNil() {
			continue
		}
		if rv.Type().Comparable() {
			if _, dup := seenStores[target.Store]; dup {
				continue
			}
			seenStores[target.Store] = struct{}{}
		}

		if err := ctx.Err(); err != nil {
			stats.Duration = time.Since(wallStart)
			return stats, err
		}

		storeStats := GCStoreStats{Name: target.Name}
		var orphans []BlobInfo

		walkErr := target.Store.Walk(ctx, func(info BlobInfo) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if cfg.PauseCheck != nil && cfg.PauseCheck() {
				if err := sleepContext(ctx, gcPauseInterval); err != nil {
					return err
				}
			}
			storeStats.Scanned++
			if _, live := liveKeys[info.Key]; live {
				storeStats.Live++
				return nil
			}
			if markTime.Sub(info.ModTime) < minAge {
				storeStats.SkippedRecent++
				return nil
			}
			if cfg.DryRun {
				storeStats.Deleted++
				storeStats.ReclaimedBytes += info.Size
				return nil
			}
			orphans = append(orphans, info)
			return nil
		})
		if walkErr != nil {
			if ctx.Err() != nil {
				stats.Deleted += storeStats.Deleted
				stats.ReclaimedBytes += storeStats.ReclaimedBytes
				stats.Stores = append(stats.Stores, storeStats)
				stats.Duration = time.Since(wallStart)
				return stats, walkErr
			}
			storeStats.Errors++
			if cfg.Logger != nil {
				cfg.Logger.Warn("blob gc: walk store failed", "store", target.Name, "err", walkErr)
			}
			errs = append(errs, fmt.Errorf("blob gc: walk %s: %w", target.Name, walkErr))
			stats.Deleted += storeStats.Deleted
			stats.ReclaimedBytes += storeStats.ReclaimedBytes
			stats.Stores = append(stats.Stores, storeStats)
			continue
		}

		for _, orphan := range orphans {
			if err := ctx.Err(); err != nil {
				stats.Deleted += storeStats.Deleted
				stats.ReclaimedBytes += storeStats.ReclaimedBytes
				stats.Stores = append(stats.Stores, storeStats)
				stats.Duration = time.Since(wallStart)
				return stats, err
			}
			if cfg.PauseCheck != nil && cfg.PauseCheck() {
				if err := sleepContext(ctx, gcPauseInterval); err != nil {
					stats.Deleted += storeStats.Deleted
					stats.ReclaimedBytes += storeStats.ReclaimedBytes
					stats.Stores = append(stats.Stores, storeStats)
					stats.Duration = time.Since(wallStart)
					return stats, err
				}
			}
			if err := target.Store.Delete(ctx, orphan.Key); err != nil {
				if errors.Is(err, ErrNotFound) {
					continue
				}
				storeStats.Errors++
				if cfg.Logger != nil {
					cfg.Logger.Warn("blob gc: delete orphan failed", "store", target.Name, "key", orphan.Key, "err", err)
				}
				continue
			}
			storeStats.Deleted++
			storeStats.ReclaimedBytes += orphan.Size
		}

		if !cfg.DryRun {
			if sweeper, ok := target.Store.(StaleTmpSweeper); ok {
				tmpAge := min(minAge, defaultLocalCASTmpSweepAge)
				tmpRemoved, tmpReclaimed, tmpErr := sweeper.SweepStaleTmp(ctx, markTime.Add(-tmpAge))
				storeStats.TmpDeleted += tmpRemoved
				storeStats.ReclaimedBytes += tmpReclaimed
				if tmpErr != nil && ctx.Err() != nil {
					stats.Deleted += storeStats.Deleted
					stats.TmpDeleted += storeStats.TmpDeleted
					stats.ReclaimedBytes += storeStats.ReclaimedBytes
					stats.Stores = append(stats.Stores, storeStats)
					stats.Duration = time.Since(wallStart)
					return stats, tmpErr
				}
			}
		}

		stats.Deleted += storeStats.Deleted
		stats.TmpDeleted += storeStats.TmpDeleted
		stats.ReclaimedBytes += storeStats.ReclaimedBytes
		stats.Stores = append(stats.Stores, storeStats)
	}

	stats.Duration = time.Since(wallStart)
	return stats, errors.Join(errs...)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

const pgLiveBlobKeysQuery = `
SELECT value AS blob_key
FROM catalog_items, LATERAL jsonb_each_text(artwork)
WHERE deleted_at IS NULL AND artwork <> '{}'::jsonb AND value <> ''
UNION
SELECT sp->>'blob_key' AS blob_key
FROM catalog_items, LATERAL jsonb_array_elements(stage_previews) AS sp
WHERE deleted_at IS NULL AND stage_previews <> '[]'::jsonb AND COALESCE(sp->>'blob_key', '') <> ''
UNION
SELECT poster_blob_key AS blob_key
FROM collections
WHERE poster_blob_key <> ''
UNION
SELECT e.image_blob_key AS blob_key
FROM entities e
WHERE e.image_blob_key <> ''
  AND EXISTS (SELECT 1 FROM item_entities ie WHERE ie.entity_id = e.id)
UNION
SELECT s->>'blob_key' AS blob_key
FROM media_assets, LATERAL jsonb_array_elements(streams) AS s
WHERE streams <> '[]'::jsonb AND COALESCE(s->>'blob_key', '') <> ''
UNION
SELECT a->>'blob_key' AS blob_key
FROM media_assets, LATERAL jsonb_array_elements(attachments) AS a
WHERE attachments <> '[]'::jsonb AND COALESCE(a->>'blob_key', '') <> ''
UNION
SELECT timeline_analysis_blob_key AS blob_key
FROM media_assets
WHERE timeline_analysis_blob_key <> ''`

// CollectPGLiveBlobKeys returns the deduplicated set of all valid 64-hex SHA-256
// blob keys referenced by authoritative PostgreSQL tables within a single MVCC
// snapshot, without touching any BYTEA blob payload columns.
func CollectPGLiveBlobKeys(ctx context.Context, pool *pgxpool.Pool) (map[string]struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pool == nil {
		return nil, errors.New("blob: nil pg pool")
	}
	rows, err := pool.Query(ctx, pgLiveBlobKeysQuery)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	live := make(map[string]struct{})
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if IsValidKey(key) {
			live[key] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return live, nil
}

// PGPruneStats summarizes stale PostgreSQL rows pruned prior to blob mark-and-sweep.
type PGPruneStats struct {
	MissingAssetsDeleted  int
	OrphanVersionsDeleted int
	OrphanEntitiesDeleted int
}

// PruneStalePGState removes long-missing media_assets (older than missingRetention),
// any media_versions left without playable_segments as a result, and unreferenced
// entities rows in bounded 1,000-row batches so superseded derivative and portrait
// blobs become eligible for reclamation by the subsequent RunGC pass.
// Catalog items and user playstate history are intentionally preserved.
func PruneStalePGState(ctx context.Context, pool *pgxpool.Pool, now time.Time, missingRetention time.Duration) (PGPruneStats, error) {
	if err := ctx.Err(); err != nil {
		return PGPruneStats{}, err
	}
	if pool == nil {
		return PGPruneStats{}, errors.New("blob: nil pg pool")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if missingRetention <= 0 {
		missingRetention = DefaultMissingAssetRetention
	}

	var stats PGPruneStats
	missingCutoff := now.UTC().Add(-missingRetention)

	// 1. Prune expired status='missing' media_assets (cascades playable_segments
	//    and NULLs media_versions.primary_asset_id).
	for {
		tag, err := pool.Exec(ctx, `
			WITH stale AS (
				SELECT id
				FROM media_assets
				WHERE status = 'missing'
				  AND updated_at < $1
				ORDER BY id ASC
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			)
			DELETE FROM media_assets ma
			USING stale s
			WHERE ma.id = s.id`,
			missingCutoff, pgPruneBatchSize,
		)
		if err != nil {
			return stats, fmt.Errorf("blob: prune missing media_assets: %w", err)
		}
		n := int(tag.RowsAffected())
		stats.MissingAssetsDeleted += n
		if n < pgPruneBatchSize {
			break
		}
	}

	// 2. Clean up empty media_versions whose primary_asset_id was cleared and that
	//    no longer have any playable_segments.
	if stats.MissingAssetsDeleted > 0 {
		for {
			tag, err := pool.Exec(ctx, `
				WITH empty_versions AS (
					SELECT mv.id
					FROM media_versions mv
					WHERE mv.primary_asset_id IS NULL
					  AND NOT EXISTS (
						SELECT 1 FROM playable_segments ps WHERE ps.version_id = mv.id
					  )
					ORDER BY mv.id ASC
					LIMIT $1
					FOR UPDATE SKIP LOCKED
				)
				DELETE FROM media_versions mv
				USING empty_versions ev
				WHERE mv.id = ev.id`,
				pgPruneBatchSize,
			)
			if err != nil {
				return stats, fmt.Errorf("blob: prune empty media_versions: %w", err)
			}
			n := int(tag.RowsAffected())
			stats.OrphanVersionsDeleted += n
			if n < pgPruneBatchSize {
				break
			}
		}
	}

	// 3. Prune unreferenced entities (people/studios/networks/genres/tags no longer
	//    linked to any catalog item via item_entities).
	for {
		tag, err := pool.Exec(ctx, `
			WITH orphan_entities AS (
				SELECT e.id
				FROM entities e
				WHERE NOT EXISTS (
					SELECT 1 FROM item_entities ie WHERE ie.entity_id = e.id
				)
				ORDER BY e.id ASC
				LIMIT $1
				FOR UPDATE SKIP LOCKED
			)
			DELETE FROM entities e
			USING orphan_entities oe
			WHERE e.id = oe.id`,
			pgPruneBatchSize,
		)
		if err != nil {
			return stats, fmt.Errorf("blob: prune orphan entities: %w", err)
		}
		n := int(tag.RowsAffected())
		stats.OrphanEntitiesDeleted += n
		if n < pgPruneBatchSize {
			break
		}
	}

	return stats, nil
}
