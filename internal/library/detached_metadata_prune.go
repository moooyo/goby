package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
)

const detachedMetadataPruneGrace = 5 * time.Minute

// DetachedMetadataPruneStats reports how many orphaned files or item
// directories were reclaimed under GOBY_METADATA_DIR.
type DetachedMetadataPruneStats struct {
	ArtworkRemoved           int
	BackgroundClipsRemoved   int
	AudioWaveformsRemoved    int
	SubtitleTimelinesRemoved int
	SubtitlesRemoved         int
}

// PruneDetachedMetadata removes orphaned local artwork mirrors, derived media
// artifacts, and retired detached subtitles under GOBY_METADATA_DIR without
// touching mounted media roots.
func (s *Store) PruneDetachedMetadata(ctx context.Context) (DetachedMetadataPruneStats, error) {
	return s.pruneDetachedMetadataWithGrace(ctx, detachedMetadataPruneGrace)
}

func (s *Store) pruneDetachedMetadataWithGrace(ctx context.Context, grace time.Duration) (DetachedMetadataPruneStats, error) {
	var stats DetachedMetadataPruneStats
	if s == nil || s.metadataStore == nil || s.pool == nil {
		return stats, nil
	}
	if err := ctx.Err(); err != nil {
		return stats, err
	}
	cutoff := time.Now().Add(-grace)

	// Collect live references from PostgreSQL in one repeatable-read snapshot.
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return stats, err
	}
	defer rollback(tx)

	liveArtwork := make(map[string]struct{})
	rows, err := tx.Query(ctx, `SELECT DISTINCT source_hash FROM item_images`)
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			rows.Close()
			return stats, err
		}
		liveArtwork[hash] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}

	liveItems := make(map[string]struct{})
	rows, err = tx.Query(ctx, `SELECT id FROM items WHERE NOT is_folder`)
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return stats, err
		}
		liveItems[id] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}

	liveSubtitles := make(map[string]map[string]struct{})
	rows, err = tx.Query(ctx, `SELECT item_id, relative_path FROM item_subtitles WHERE active AND detached`)
	if err != nil {
		return stats, err
	}
	for rows.Next() {
		var itemID, relPath string
		if err := rows.Scan(&itemID, &relPath); err != nil {
			rows.Close()
			return stats, err
		}
		names := liveSubtitles[itemID]
		if names == nil {
			names = make(map[string]struct{})
			liveSubtitles[itemID] = names
		}
		names[filepath.Base(filepath.FromSlash(relPath))] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return stats, err
	}
	if err := tx.Commit(ctx); err != nil {
		return stats, err
	}

	stats.ArtworkRemoved = s.metadataStore.pruneArtworkBucket(ctx, liveArtwork, cutoff)
	stats.BackgroundClipsRemoved = s.metadataStore.pruneItemDirBucket(ctx, metadataBucketBackgroundClips, liveItems, cutoff)
	stats.AudioWaveformsRemoved = s.metadataStore.pruneItemDirBucket(ctx, metadataBucketAudioWaveforms, liveItems, cutoff)
	stats.SubtitleTimelinesRemoved = s.metadataStore.pruneItemDirBucket(ctx, metadataBucketSubtitleTimelines, liveItems, cutoff)
	stats.SubtitlesRemoved = s.metadataStore.pruneSubtitleBucket(ctx, liveSubtitles, cutoff)
	return stats, ctx.Err()
}

func (m *metadataStore) pruneArtworkBucket(ctx context.Context, live map[string]struct{}, cutoff time.Time) int {
	bucketPath := filepath.Join(m.dir, metadataBucketArtwork)
	shards, err := os.ReadDir(bucketPath)
	if err != nil {
		return 0
	}
	removed := 0
	for _, shard := range shards {
		if ctx.Err() != nil {
			return removed
		}
		if !shard.IsDir() {
			continue
		}
		shardPath := filepath.Join(bucketPath, shard.Name())
		entries, err := os.ReadDir(shardPath)
		if err != nil {
			continue
		}
		remaining := len(entries)
		for _, entry := range entries {
			if ctx.Err() != nil {
				return removed
			}
			name := entry.Name()
			if _, ok := live[name]; ok {
				continue
			}
			info, err := entry.Info()
			if err != nil || info.IsDir() || info.ModTime().After(cutoff) {
				continue
			}
			if os.Remove(filepath.Join(shardPath, name)) == nil {
				removed++
				remaining--
			}
		}
		if remaining == 0 {
			_ = os.Remove(shardPath)
		}
	}
	return removed
}

func (m *metadataStore) pruneItemDirBucket(ctx context.Context, bucket string, liveItems map[string]struct{}, cutoff time.Time) int {
	bucketPath := filepath.Join(m.dir, bucket)
	shards, err := os.ReadDir(bucketPath)
	if err != nil {
		return 0
	}
	removed := 0
	for _, shard := range shards {
		if ctx.Err() != nil {
			return removed
		}
		if !shard.IsDir() {
			continue
		}
		shardPath := filepath.Join(bucketPath, shard.Name())
		items, err := os.ReadDir(shardPath)
		if err != nil {
			continue
		}
		remaining := len(items)
		for _, item := range items {
			if ctx.Err() != nil {
				return removed
			}
			if !item.IsDir() {
				continue
			}
			itemID := item.Name()
			if _, ok := liveItems[itemID]; ok {
				continue
			}
			info, err := item.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			itemPath := filepath.Join(shardPath, itemID)
			if newestDirEntryAfter(itemPath, cutoff) {
				continue
			}
			if os.RemoveAll(itemPath) == nil {
				removed++
				remaining--
			}
		}
		if remaining == 0 {
			_ = os.Remove(shardPath)
		}
	}
	return removed
}

func (m *metadataStore) pruneSubtitleBucket(ctx context.Context, live map[string]map[string]struct{}, cutoff time.Time) int {
	bucketPath := filepath.Join(m.dir, metadataBucketSubtitles)
	shards, err := os.ReadDir(bucketPath)
	if err != nil {
		return 0
	}
	removed := 0
	for _, shard := range shards {
		if ctx.Err() != nil {
			return removed
		}
		if !shard.IsDir() {
			continue
		}
		shardPath := filepath.Join(bucketPath, shard.Name())
		items, err := os.ReadDir(shardPath)
		if err != nil {
			continue
		}
		remainingShards := len(items)
		for _, item := range items {
			if ctx.Err() != nil {
				return removed
			}
			if !item.IsDir() {
				continue
			}
			itemID := item.Name()
			itemPath := filepath.Join(shardPath, itemID)
			files, err := os.ReadDir(itemPath)
			if err != nil {
				continue
			}
			keep := live[itemID]
			remainingFiles := len(files)
			for _, file := range files {
				if ctx.Err() != nil {
					return removed
				}
				name := file.Name()
				if keep != nil {
					if _, ok := keep[name]; ok {
						continue
					}
				}
				info, err := file.Info()
				if err != nil || info.IsDir() || info.ModTime().After(cutoff) {
					continue
				}
				if os.Remove(filepath.Join(itemPath, name)) == nil {
					removed++
					remainingFiles--
				}
			}
			if remainingFiles == 0 && len(keep) == 0 {
				if info, err := item.Info(); err == nil && !info.ModTime().After(cutoff) {
					if err := os.Remove(itemPath); err == nil || errors.Is(err, os.ErrNotExist) {
						remainingShards--
					}
				}
			}
		}
		if remainingShards == 0 {
			_ = os.Remove(shardPath)
		}
	}
	return removed
}

func newestDirEntryAfter(dir string, cutoff time.Time) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return true
		}
	}
	return false
}
