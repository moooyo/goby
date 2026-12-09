package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- PostgreSQL Production Storage, Asset Resolver & Blob GC Helpers ---

type pgStorageCache struct {
	mediaRoot string

	mu       sync.Mutex
	backends map[string]*storage.POSIXBackend
}

func newPGStorageCache(mediaRoot string) *pgStorageCache {
	return &pgStorageCache{
		mediaRoot: strings.TrimSpace(mediaRoot),
		backends:  make(map[string]*storage.POSIXBackend),
	}
}

func (c *pgStorageCache) BackendForURI(storageURI string) (storage.Backend, error) {
	dir, err := resolveStorageDir(c.mediaRoot, storageURI)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if b, ok := c.backends[dir]; ok {
		return b, nil
	}
	b, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		return nil, err
	}
	c.backends[dir] = b
	return b, nil
}

func (c *pgStorageCache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.backends {
		_ = b.Close()
		delete(c.backends, k)
	}
}

func resolveStorageDir(mediaRoot, storageURI string) (string, error) {
	raw := strings.TrimSpace(storageURI)
	if raw == "" {
		if mediaRoot == "" {
			return "", errors.New("storage: empty storage_uri and GOBY_MEDIA_ROOT")
		}
		return filepath.Clean(mediaRoot), nil
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", err
		}
		raw = u.Path
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	if mediaRoot != "" {
		return filepath.Clean(filepath.Join(mediaRoot, raw)), nil
	}
	return filepath.Clean(raw), nil
}

const (
	assetCacheShards  = 16
	assetCachePerShrd = 256 // 4,096 hot assets bounded in memory
)

type cachedAssetEntry struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

type assetCacheShard struct {
	mu    sync.RWMutex
	items map[int64]cachedAssetEntry
	order []int64
}

type pgAssetResolver struct {
	pool    *pgxpool.Pool
	storage *pgStorageCache
	shards  [assetCacheShards]assetCacheShard
}

func newPGAssetResolver(pool *pgxpool.Pool, storageCache *pgStorageCache) *pgAssetResolver {
	r := &pgAssetResolver{
		pool:    pool,
		storage: storageCache,
	}
	for i := range r.shards {
		r.shards[i].items = make(map[int64]cachedAssetEntry, 64)
	}
	return r
}

func (r *pgAssetResolver) shard(assetID int64) *assetCacheShard {
	h := uint64(assetID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &r.shards[h&(assetCacheShards-1)]
}

func (r *pgAssetResolver) InvalidateAsset(assetID int64) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	delete(sh.items, assetID)
	sh.mu.Unlock()
}

func (r *pgAssetResolver) InvalidateLibrary(libraryID int64) {
	if r == nil || libraryID <= 0 {
		return
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		for id, ent := range sh.items {
			if ent.meta.LibraryID == libraryID {
				delete(sh.items, id)
			}
		}
		sh.mu.Unlock()
	}
}

func (r *pgAssetResolver) InvalidateAll() {
	if r == nil {
		return
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		clear(sh.items)
		sh.order = sh.order[:0]
		sh.mu.Unlock()
	}
}

var _ mediaplane.AssetResolver = (*pgAssetResolver)(nil)

func (r *pgAssetResolver) ResolveAsset(ctx context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if r == nil || r.pool == nil {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	sh := r.shard(assetID)
	sh.mu.RLock()
	if ent, ok := sh.items[assetID]; ok {
		sh.mu.RUnlock()
		return ent.meta, ent.backend, nil
	}
	sh.mu.RUnlock()

	var (
		meta       mediaplane.AssetMeta
		storageURI string
	)
	err := r.pool.QueryRow(ctx, `
		SELECT
			ma.id, ma.library_id, ma.rel_path, ma.file_size, ma.mtime_ns,
			ma.container, ma.duration_ms, ma.media_revision, l.storage_uri
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id
		WHERE ma.id = $1 AND ma.status = 'active'
	`, assetID).Scan(
		&meta.AssetID,
		&meta.LibraryID,
		&meta.RelPath,
		&meta.FileSize,
		&meta.MtimeNS,
		&meta.Container,
		&meta.DurationMS,
		&meta.MediaRevision,
		&storageURI,
	)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
		}
		return mediaplane.AssetMeta{}, nil, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT
			stream_index, kind, codec, profile, bit_depth, chroma, width, height,
			color_space, color_transfer, dv_profile,
			language, title, channels, is_default, is_external, blob_key
		FROM media_streams
		WHERE asset_id = $1
		ORDER BY stream_index ASC
	`, assetID)
	if err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			idx           int32
			kind          string
			codec         string
			profile       string
			bitDepth      int16
			chroma        string
			width         int32
			height        int32
			colorSpace    string
			colorTransfer string
			dvProfile     int16
			language      string
			title         string
			channels      int16
			isDefault     bool
			isExternal    bool
			blobKey       string
		)
		if err := rows.Scan(
			&idx, &kind, &codec, &profile, &bitDepth, &chroma, &width, &height,
			&colorSpace, &colorTransfer, &dvProfile,
			&language, &title, &channels, &isDefault, &isExternal, &blobKey,
		); err != nil {
			return mediaplane.AssetMeta{}, nil, err
		}
		switch strings.ToLower(strings.TrimSpace(kind)) {
		case "video":
			if meta.Video == nil {
				meta.Video = &mediaplane.VideoTrackMeta{
					Index:         int(idx),
					Codec:         codec,
					Profile:       profile,
					BitDepth:      int(bitDepth),
					Chroma:        chroma,
					Width:         int(width),
					Height:        int(height),
					ColorSpace:    colorSpace,
					ColorTransfer: colorTransfer,
					DVProfile:     int(dvProfile),
				}
			}
		case "audio":
			meta.AudioTracks = append(meta.AudioTracks, mediaplane.TrackMeta{
				Index:     int(idx),
				Codec:     codec,
				Language:  language,
				Title:     title,
				Channels:  int(channels),
				IsDefault: isDefault,
			})
		case "subtitle":
			meta.Subtitles = append(meta.Subtitles, mediaplane.SubtitleMeta{
				Index:      int(idx),
				Codec:      codec,
				Language:   language,
				Title:      title,
				IsExternal: isExternal,
				BlobKey:    blobKey,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}

	backend, err := r.storage.BackendForURI(storageURI)
	if err != nil {
		return mediaplane.AssetMeta{}, nil, err
	}

	sh.mu.Lock()
	if sh.items == nil {
		sh.items = make(map[int64]cachedAssetEntry, 64)
	}
	if _, exists := sh.items[assetID]; !exists {
		if len(sh.items) >= assetCachePerShrd && len(sh.order) > 0 {
			evictID := sh.order[0]
			sh.order = sh.order[1:]
			delete(sh.items, evictID)
		}
		sh.order = append(sh.order, assetID)
	}
	sh.items[assetID] = cachedAssetEntry{meta: meta, backend: backend}
	sh.mu.Unlock()

	return meta, backend, nil
}

func (r *pgAssetResolver) ResolveAssetLibraryID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	var libID int64
	if err := r.pool.QueryRow(ctx, `SELECT library_id FROM media_assets WHERE id = $1`, assetID).Scan(&libID); err != nil {
		return 0, false
	}
	return libID, true
}

func resolvePGLibraryTarget(
	ctx context.Context,
	pool *pgxpool.Pool,
	storageCache *pgStorageCache,
	libraryID int64,
) (ingest.LibraryTarget, error) {
	var (
		kind       string
		storageURI string
	)
	err := pool.QueryRow(ctx, `
		SELECT kind, storage_uri
		FROM libraries
		WHERE id = $1
	`, libraryID).Scan(&kind, &storageURI)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ingest.LibraryTarget{}, fmt.Errorf("library %s not found", strconv.FormatInt(libraryID, 10))
		}
		return ingest.LibraryTarget{}, err
	}
	backend, err := storageCache.BackendForURI(storageURI)
	if err != nil {
		return ingest.LibraryTarget{}, err
	}
	return ingest.LibraryTarget{
		LibraryID: libraryID,
		Kind:      kind,
		Backend:   backend,
	}, nil
}

func listPGLiveBlobKeys(ctx context.Context, pool *pgxpool.Pool) (map[string]struct{}, error) {
	live := make(map[string]struct{})
	const q = `
		SELECT key FROM (
			SELECT value AS key FROM catalog_metadata, jsonb_each_text(artwork)
			UNION
			SELECT blob_key AS key FROM media_streams WHERE blob_key <> ''
			UNION
			SELECT blob_key AS key FROM media_attachments WHERE blob_key <> ''
			UNION
			SELECT image_blob_key AS key FROM entities WHERE image_blob_key <> ''
			UNION
			SELECT poster_blob_key AS key FROM collections WHERE poster_blob_key <> ''
		) refs
		WHERE key <> ''
	`
	rows, err := pool.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		if blob.IsValidKey(key) {
			live[key] = struct{}{}
		}
	}
	return live, rows.Err()
}

type pgExternalSubtitleStore struct {
	pool *pgxpool.Pool
}

func (s *pgExternalSubtitleStore) ReplaceExternalSubtitles(ctx context.Context, assetID int64, subs []ExternalSubtitleRecord) error {
	if s == nil || s.pool == nil || assetID <= 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var maxEmbedded int32
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(MAX(stream_index), -1)
		FROM media_streams
		WHERE asset_id = $1 AND is_external = FALSE
	`, assetID).Scan(&maxEmbedded); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		DELETE FROM media_streams
		WHERE asset_id = $1 AND is_external = TRUE
	`, assetID); err != nil {
		return err
	}

	baseIdx := maxEmbedded + 1
	if baseIdx < 100 {
		baseIdx = 100
	}
	for i, sub := range subs {
		if strings.TrimSpace(sub.BlobKey) == "" {
			continue
		}
		codec := strings.TrimSpace(sub.Codec)
		if codec == "" {
			codec = "srt"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_streams (
				asset_id, stream_index, kind, codec,
				language, title, is_default, is_forced, is_external, blob_key
			) VALUES ($1, $2, 'subtitle', $3, $4, $5, $6, $7, TRUE, $8)
		`, assetID, baseIdx+int32(i), codec, sub.Language, sub.Title, sub.IsDefault, sub.IsForced, sub.BlobKey); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *pgExternalSubtitleStore) GetEmbeddedSubtitleCodecs(ctx context.Context, assetID int64) (map[int]string, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT stream_index, codec
		FROM media_streams
		WHERE asset_id = $1 AND kind = 'subtitle' AND is_external = FALSE
	`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]string)
	for rows.Next() {
		var idx int32
		var codec string
		if err := rows.Scan(&idx, &codec); err != nil {
			return nil, err
		}
		out[int(idx)] = codec
	}
	return out, rows.Err()
}

func (s *pgExternalSubtitleStore) SetEmbeddedSubtitleBlob(ctx context.Context, assetID int64, streamIndex int, blobKey string) error {
	if s == nil || s.pool == nil || assetID <= 0 || strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_streams
		SET blob_key = $3
		WHERE asset_id = $1 AND stream_index = $2 AND kind = 'subtitle' AND is_external = FALSE
	`, assetID, streamIndex, blobKey)
	return err
}
