package main

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/storage"
)

// --- PostgreSQL Production Storage, Asset Resolver & Blob GC Helpers ---

type pgStorageCache struct {
	mediaRoot string

	mu       sync.RWMutex
	byURI    map[string]*storage.POSIXBackend
	backends map[string]*storage.POSIXBackend
}

func newPGStorageCache(mediaRoot string) *pgStorageCache {
	return &pgStorageCache{
		mediaRoot: strings.TrimSpace(mediaRoot),
		byURI:     make(map[string]*storage.POSIXBackend),
		backends:  make(map[string]*storage.POSIXBackend),
	}
}

func (c *pgStorageCache) BackendForURI(storageURI string) (storage.Backend, error) {
	raw := strings.TrimSpace(storageURI)

	c.mu.RLock()
	if b, ok := c.byURI[raw]; ok {
		c.mu.RUnlock()
		return b, nil
	}
	c.mu.RUnlock()

	dir, err := resolveStorageDir(c.mediaRoot, raw)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if b, ok := c.byURI[raw]; ok {
		return b, nil
	}
	if b, ok := c.backends[dir]; ok {
		c.byURI[raw] = b
		return b, nil
	}
	b, err := storage.NewPOSIXBackend(dir)
	if err != nil {
		return nil, err
	}
	c.backends[dir] = b
	c.byURI[raw] = b
	return b, nil
}

func (c *pgStorageCache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, b := range c.backends {
		_ = b.Close()
		delete(c.backends, k)
	}
	clear(c.byURI)
}

func resolveStorageDir(mediaRoot, storageURI string) (string, error) {
	mediaRoot = strings.TrimSpace(mediaRoot)
	raw := strings.TrimSpace(storageURI)
	if strings.ContainsRune(raw, 0) {
		return "", fmt.Errorf("%w: storage_uri contains NUL byte", storage.ErrInvalidPath)
	}
	if strings.HasPrefix(raw, "file://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("%w: invalid file URI: %v", storage.ErrInvalidPath, err)
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", fmt.Errorf("%w: non-local file URI host %q", storage.ErrInvalidPath, u.Host)
		}
		raw = u.Path
	}

	if mediaRoot == "" {
		if raw == "" {
			return "", errors.New("storage: empty storage_uri and GOBY_MEDIA_ROOT")
		}
		return filepath.Clean(raw), nil
	}

	rootAbs, err := filepath.Abs(filepath.Clean(mediaRoot))
	if err != nil {
		return "", fmt.Errorf("storage: resolve GOBY_MEDIA_ROOT: %w", err)
	}
	rootReal, err := evalSymlinksPrefix(rootAbs)
	if err != nil {
		return "", fmt.Errorf("storage: resolve GOBY_MEDIA_ROOT symlinks: %w", err)
	}
	if raw == "" {
		return rootReal, nil
	}

	var candidate string
	if filepath.IsAbs(raw) {
		candidate = filepath.Clean(raw)
	} else {
		candidate = filepath.Clean(filepath.Join(rootAbs, raw))
	}
	if !isWithinRoot(rootAbs, candidate) && !isWithinRoot(rootReal, candidate) {
		return "", fmt.Errorf("%w: storage_uri %q escapes GOBY_MEDIA_ROOT", storage.ErrOutsideRoot, storageURI)
	}

	targetReal, err := evalSymlinksPrefix(candidate)
	if err != nil {
		return "", fmt.Errorf("storage: resolve storage_uri symlinks: %w", err)
	}
	if !isWithinRoot(rootReal, targetReal) {
		return "", fmt.Errorf("%w: storage_uri %q resolves outside GOBY_MEDIA_ROOT", storage.ErrOutsideRoot, storageURI)
	}
	return targetReal, nil
}

// isWithinRoot reports whether target is equal to base or strictly inside base.
func isWithinRoot(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// evalSymlinksPrefix resolves symlinks for the deepest existing ancestor of p
// and appends any remaining non-existent trailing path segments. This prevents
// symlinked parent directories from escaping confinement even when the leaf
// directory has not been created yet.
func evalSymlinksPrefix(p string) (string, error) {
	cur := filepath.Clean(p)
	var suffix []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(suffix) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, suffix[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p), nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

const (
	assetCacheShards  = 16
	assetCachePerShrd = 256 // 4,096 hot assets bounded in memory
)

const (
	defaultAssetCacheTTL    = 10 * time.Minute
	defaultAssetFlightLimit = 4096
)

type cachedAssetEntry struct {
	assetID  int64
	meta     mediaplane.AssetMeta
	backend  storage.Backend
	storedAt time.Time
	el       *list.Element
}

type resolvedAssetResult struct {
	meta    mediaplane.AssetMeta
	backend storage.Backend
}

type assetCacheShard struct {
	mu    sync.Mutex
	epoch uint64
	items map[int64]*cachedAssetEntry
	order *list.List // front = newest, back = oldest
}

type pgAssetResolver struct {
	pool    *pgxpool.Pool
	storage *pgStorageCache
	ttl     time.Duration
	now     func() time.Time
	flight  *singleflight.Group[int64, resolvedAssetResult]
	shards  [assetCacheShards]assetCacheShard
}

func newPGAssetResolver(pool *pgxpool.Pool, storageCache *pgStorageCache) *pgAssetResolver {
	r := &pgAssetResolver{
		pool:    pool,
		storage: storageCache,
		ttl:     defaultAssetCacheTTL,
		now:     time.Now,
		flight:  singleflight.New[int64, resolvedAssetResult](defaultAssetFlightLimit),
	}
	for i := range r.shards {
		r.shards[i].items = make(map[int64]*cachedAssetEntry, 64)
		r.shards[i].order = list.New()
	}
	return r
}

func (r *pgAssetResolver) nowFn() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *pgAssetResolver) effectiveTTL() time.Duration {
	if r != nil && r.ttl > 0 {
		return r.ttl
	}
	return defaultAssetCacheTTL
}

func (r *pgAssetResolver) shard(assetID int64) *assetCacheShard {
	h := uint64(assetID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &r.shards[h&(assetCacheShards-1)]
}

func (r *pgAssetResolver) getCached(assetID int64) (mediaplane.AssetMeta, storage.Backend, uint64, bool) {
	sh := r.shard(assetID)
	now := r.nowFn()
	ttl := r.effectiveTTL()

	sh.mu.Lock()
	epoch := sh.epoch
	if ent, ok := sh.items[assetID]; ok {
		if ttl > 0 && !ent.storedAt.IsZero() && now.Sub(ent.storedAt) > ttl {
			if sh.order != nil && ent.el != nil {
				sh.order.Remove(ent.el)
				ent.el = nil
			}
			delete(sh.items, assetID)
			sh.mu.Unlock()
			return mediaplane.AssetMeta{}, nil, epoch, false
		}
		if sh.order != nil && ent.el != nil {
			sh.order.MoveToFront(ent.el)
		}
		meta, backend := ent.meta, ent.backend
		sh.mu.Unlock()
		return meta, backend, epoch, true
	}
	sh.mu.Unlock()
	return mediaplane.AssetMeta{}, nil, epoch, false
}

func (r *pgAssetResolver) putCached(assetID int64, meta mediaplane.AssetMeta, backend storage.Backend) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	r.putCachedLocked(sh, assetID, meta, backend, r.nowFn())
	sh.mu.Unlock()
}

func (r *pgAssetResolver) putCachedIfEpoch(assetID int64, expectEpoch uint64, meta mediaplane.AssetMeta, backend storage.Backend) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	if sh.epoch == expectEpoch {
		r.putCachedLocked(sh, assetID, meta, backend, r.nowFn())
	}
	sh.mu.Unlock()
}

func (r *pgAssetResolver) putCachedLocked(sh *assetCacheShard, assetID int64, meta mediaplane.AssetMeta, backend storage.Backend, now time.Time) {
	if sh.items == nil {
		sh.items = make(map[int64]*cachedAssetEntry, 64)
	}
	if sh.order == nil {
		sh.order = list.New()
	}
	if existing, exists := sh.items[assetID]; exists {
		existing.meta = meta
		existing.backend = backend
		existing.storedAt = now
		if existing.el != nil {
			sh.order.MoveToFront(existing.el)
		} else {
			existing.el = sh.order.PushFront(existing)
		}
		return
	}
	for len(sh.items) >= assetCachePerShrd {
		back := sh.order.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*cachedAssetEntry)
		sh.order.Remove(back)
		delete(sh.items, evict.assetID)
	}
	ent := &cachedAssetEntry{
		assetID:  assetID,
		meta:     meta,
		backend:  backend,
		storedAt: now,
	}
	ent.el = sh.order.PushFront(ent)
	sh.items[assetID] = ent
}

func (r *pgAssetResolver) InvalidateAsset(assetID int64) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	sh.epoch++
	if ent, ok := sh.items[assetID]; ok {
		if sh.order != nil && ent.el != nil {
			sh.order.Remove(ent.el)
			ent.el = nil
		}
		delete(sh.items, assetID)
	}
	sh.mu.Unlock()
}

func (r *pgAssetResolver) InvalidateLibrary(libraryID int64) {
	if r == nil || libraryID <= 0 {
		return
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		sh.epoch++
		for id, ent := range sh.items {
			if ent.meta.LibraryID == libraryID {
				if sh.order != nil && ent.el != nil {
					sh.order.Remove(ent.el)
					ent.el = nil
				}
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
		sh.epoch++
		clear(sh.items)
		if sh.order != nil {
			sh.order.Init()
		}
		sh.mu.Unlock()
	}
}

var _ mediaplane.AssetResolver = (*pgAssetResolver)(nil)

func (r *pgAssetResolver) ResolveAsset(ctx context.Context, assetID int64) (mediaplane.AssetMeta, storage.Backend, error) {
	if r == nil || r.pool == nil {
		return mediaplane.AssetMeta{}, nil, mediaplane.ErrAssetNotFound
	}
	if meta, backend, _, ok := r.getCached(assetID); ok {
		return meta, backend, nil
	}

	load := func(loadCtx context.Context) (resolvedAssetResult, error) {
		if meta, backend, _, ok := r.getCached(assetID); ok {
			return resolvedAssetResult{meta: meta, backend: backend}, nil
		}
		sh := r.shard(assetID)
		sh.mu.Lock()
		startEpoch := sh.epoch
		sh.mu.Unlock()

		var batch pgx.Batch
		batch.Queue(`
			SELECT
				ma.id, COALESCE(mv.item_id, ps_mv.item_id, 0), ma.library_id, ma.rel_path, ma.file_size, ma.mtime_ns,
				ma.container, ma.duration_ms, ma.media_revision, ma.probe_source,
				ma.index_blob_key, ma.index_version, l.storage_uri
			FROM media_assets ma
			LEFT JOIN media_versions mv ON mv.id = ma.version_id
			LEFT JOIN LATERAL (
				SELECT mv2.item_id
				FROM playable_segments ps
				JOIN media_versions mv2 ON mv2.id = ps.version_id
				WHERE ps.asset_id = ma.id
				ORDER BY ps.version_id ASC, ps.part_index ASC
				LIMIT 1
			) ps_mv ON mv.item_id IS NULL
			JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
			WHERE ma.id = $1 AND ma.status = 'active'
		`, assetID)
		batch.Queue(`
			SELECT
				stream_index, kind, codec, profile, bit_depth, chroma, width, height,
				color_space, color_transfer, dv_profile, is_interlaced,
				language, title, channels, is_default, is_forced, is_external, blob_key
			FROM media_streams
			WHERE asset_id = $1
			ORDER BY stream_index ASC
		`, assetID)
		batch.Queue(`
			SELECT filename, mime_type, blob_key
			FROM media_attachments
			WHERE asset_id = $1
			ORDER BY filename ASC
		`, assetID)

		br := r.pool.SendBatch(loadCtx, &batch)
		defer func() { _ = br.Close() }()

		var (
			meta       mediaplane.AssetMeta
			storageURI string
		)
		err := br.QueryRow().Scan(
			&meta.AssetID,
			&meta.ItemID,
			&meta.LibraryID,
			&meta.RelPath,
			&meta.FileSize,
			&meta.MtimeNS,
			&meta.Container,
			&meta.DurationMS,
			&meta.MediaRevision,
			&meta.ProbeSource,
			&meta.IndexBlobKey,
			&meta.IndexVersion,
			&storageURI,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return resolvedAssetResult{}, mediaplane.ErrAssetNotFound
			}
			return resolvedAssetResult{}, err
		}

		rows, err := br.Query()
		if err != nil {
			return resolvedAssetResult{}, err
		}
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
				isInterlaced  bool
				language      string
				title         string
				channels      int16
				isDefault     bool
				isForced      bool
				isExternal    bool
				blobKey       string
			)
			if err := rows.Scan(
				&idx, &kind, &codec, &profile, &bitDepth, &chroma, &width, &height,
				&colorSpace, &colorTransfer, &dvProfile, &isInterlaced,
				&language, &title, &channels, &isDefault, &isForced, &isExternal, &blobKey,
			); err != nil {
				rows.Close()
				return resolvedAssetResult{}, err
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
						Interlaced:    isInterlaced,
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
					IsDefault:  isDefault,
					IsForced:   isForced,
					IsExternal: isExternal,
					BlobKey:    blobKey,
				})
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return resolvedAssetResult{}, err
		}
		rows.Close()

		attRows, err := br.Query()
		if err != nil {
			return resolvedAssetResult{}, err
		}
		for attRows.Next() {
			var att mediaplane.AttachmentMeta
			if err := attRows.Scan(&att.Filename, &att.MimeType, &att.BlobKey); err != nil {
				attRows.Close()
				return resolvedAssetResult{}, err
			}
			meta.Attachments = append(meta.Attachments, att)
		}
		if err := attRows.Err(); err != nil {
			attRows.Close()
			return resolvedAssetResult{}, err
		}
		attRows.Close()

		backend, err := r.storage.BackendForURI(storageURI)
		if err != nil {
			return resolvedAssetResult{}, err
		}

		r.putCachedIfEpoch(assetID, startEpoch, meta, backend)
		return resolvedAssetResult{meta: meta, backend: backend}, nil
	}

	if r.flight != nil {
		res, err := r.flight.Do(ctx, assetID, load)
		return res.meta, res.backend, err
	}
	res, err := load(ctx)
	return res.meta, res.backend, err
}

func (r *pgAssetResolver) ResolveAssetItemIDs(ctx context.Context, assetID int64) ([]int64, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT item_id
		FROM (
			SELECT mv.item_id
			FROM media_assets ma
			JOIN media_versions mv ON mv.id = ma.version_id
			WHERE ma.id = $1 AND ma.version_id IS NOT NULL
			UNION
			SELECT mv.item_id
			FROM playable_segments ps
			JOIN media_versions mv ON mv.id = ps.version_id
			WHERE ps.asset_id = $1
		) items
		WHERE item_id > 0
		ORDER BY item_id ASC
	`, assetID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *pgAssetResolver) ResolveAssetLibraryID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	if meta, _, _, ok := r.getCached(assetID); ok && meta.LibraryID > 0 {
		return meta.LibraryID, true
	}

	var libID int64
	if err := r.pool.QueryRow(ctx, `SELECT library_id FROM media_assets WHERE id = $1`, assetID).Scan(&libID); err != nil {
		return 0, false
	}
	return libID, true
}

func (r *pgAssetResolver) ResolveAssetItemID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	if meta, _, _, ok := r.getCached(assetID); ok && meta.ItemID > 0 {
		return meta.ItemID, true
	}

	var itemID int64
	if err := r.pool.QueryRow(ctx, `
		SELECT COALESCE(mv.item_id, ps_mv.item_id, 0)
		FROM media_assets ma
		LEFT JOIN media_versions mv ON mv.id = ma.version_id
		LEFT JOIN LATERAL (
			SELECT mv2.item_id
			FROM playable_segments ps
			JOIN media_versions mv2 ON mv2.id = ps.version_id
			WHERE ps.asset_id = ma.id
			ORDER BY ps.version_id ASC, ps.part_index ASC
			LIMIT 1
		) ps_mv ON mv.item_id IS NULL
		WHERE ma.id = $1
	`, assetID).Scan(&itemID); err != nil {
		return 0, false
	}
	return itemID, itemID > 0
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
			SELECT index_blob_key AS key FROM media_assets WHERE index_blob_key <> ''
			UNION
			SELECT image_blob_key AS key FROM entities WHERE image_blob_key <> ''
			UNION
			SELECT poster_blob_key AS key FROM collections WHERE poster_blob_key <> ''
			UNION
			SELECT payload->>'blob_key' AS key FROM jobs
			WHERE kind = 'metadata_export' AND state = 'done' AND COALESCE(payload->>'blob_key', '') <> ''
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

// MediaIndexStore persists precomputed goby.idx.v1 blob keys on media_assets.
type MediaIndexStore interface {
	SetMediaIndexBlob(ctx context.Context, assetID int64, mediaRev int32, blobKey string, indexVersion int16) error
}

type pgMediaIndexStore struct {
	pool *pgxpool.Pool
}

var _ MediaIndexStore = (*pgMediaIndexStore)(nil)

func (s *pgMediaIndexStore) SetMediaIndexBlob(ctx context.Context, assetID int64, mediaRev int32, blobKey string, indexVersion int16) error {
	if s == nil || s.pool == nil || assetID <= 0 || strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE media_assets
		SET index_blob_key = $3,
		    index_version  = $4,
		    updated_at     = now()
		WHERE id = $1 AND media_revision = $2
	`, assetID, mediaRev, blobKey, indexVersion)
	return err
}
