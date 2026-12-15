package media

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	assetCacheShards          = 16
	assetCachePerShard        = 256 // 4,096 hot assets bounded in memory
	defaultAssetCacheTTL      = 10 * time.Minute
	defaultAssetFlightTimeout = 10 * time.Second
)

// AssetCacheStats summarizes bounded in-memory PGAssetResolver cache occupancy.
type AssetCacheStats struct {
	Shards           int
	CapacityPerShard int
	CachedItems      int
}

type assetFlightKey struct {
	assetID int64
	epoch   uint64
	direct  bool
}

type libraryURIFlightKey struct {
	libraryID int64
	epoch     uint64
}

type cachedAssetEntry struct {
	directOnly bool
	assetID    int64
	meta       AssetMeta
	storedAt   time.Time
	el         *list.Element
}

type assetCacheShard struct {
	mu    sync.Mutex
	epoch uint64
	items map[int64]*cachedAssetEntry
	order *list.List // front = newest, back = oldest
}

// PGAssetResolver resolves active media assets from PostgreSQL with a 16-shard
// epoch-fenced true-LRU cache, TTL expiration, and singleflight coalescing.
// ResolveAssetMeta serves purely from PostgreSQL and memory without opening any
// storage backend; ResolveAsset / BackendForURI open storage lazily on demand.
type PGAssetResolver struct {
	pool      *pgxpool.Pool
	storage   storage.BackendOpener
	ttl       time.Duration
	now       func() time.Time
	flight    *singleflight.Group[assetFlightKey, AssetMeta]
	shards    [assetCacheShards]assetCacheShard
	libMu     sync.RWMutex
	libEpoch  uint64
	libURIs   map[int64]string
	libFlight *singleflight.Group[libraryURIFlightKey, string]
}

// NewPGAssetResolver constructs a PGAssetResolver backed by pool and storageOpener.
func NewPGAssetResolver(pool *pgxpool.Pool, storageOpener storage.BackendOpener) *PGAssetResolver {
	r := &PGAssetResolver{
		pool:      pool,
		storage:   storageOpener,
		ttl:       defaultAssetCacheTTL,
		now:       time.Now,
		flight:    singleflight.New[assetFlightKey, AssetMeta](defaultAssetFlightTimeout),
		libURIs:   make(map[int64]string, 16),
		libFlight: singleflight.New[libraryURIFlightKey, string](defaultAssetFlightTimeout),
	}
	for i := range r.shards {
		r.shards[i].items = make(map[int64]*cachedAssetEntry, 64)
		r.shards[i].order = list.New()
	}
	return r
}

// SetTTL overrides the asset cache TTL.
func (r *PGAssetResolver) SetTTL(d time.Duration) {
	if r != nil {
		r.ttl = d
	}
}

// SetClock overrides the clock used for TTL checks (useful in deterministic tests).
func (r *PGAssetResolver) SetClock(fn func() time.Time) {
	if r != nil {
		r.now = fn
	}
}

// Stats returns a point-in-time snapshot of cache occupancy across all shards.
func (r *PGAssetResolver) Stats() AssetCacheStats {
	st := AssetCacheStats{
		Shards:           assetCacheShards,
		CapacityPerShard: assetCachePerShard,
	}
	if r == nil {
		return st
	}
	for i := range r.shards {
		sh := &r.shards[i]
		sh.mu.Lock()
		st.CachedItems += len(sh.items)
		sh.mu.Unlock()
	}
	return st
}

func (r *PGAssetResolver) nowFn() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *PGAssetResolver) effectiveTTL() time.Duration {
	if r != nil && r.ttl > 0 {
		return r.ttl
	}
	return defaultAssetCacheTTL
}

func (r *PGAssetResolver) shard(assetID int64) *assetCacheShard {
	h := uint64(assetID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return &r.shards[h&(assetCacheShards-1)]
}

func (r *PGAssetResolver) getCached(assetID int64) (AssetMeta, uint64, bool) {
	return r.lookup(assetID, false)
}

func (r *PGAssetResolver) lookup(assetID int64, direct bool) (AssetMeta, uint64, bool) {
	sh := r.shard(assetID)
	now := r.nowFn()
	ttl := r.effectiveTTL()

	sh.mu.Lock()
	epoch := sh.epoch
	if ent, ok := sh.items[assetID]; ok && (direct || !ent.directOnly) {
		if ttl > 0 && !ent.storedAt.IsZero() && now.Sub(ent.storedAt) > ttl {
			if sh.order != nil && ent.el != nil {
				sh.order.Remove(ent.el)
				ent.el = nil
			}
			delete(sh.items, assetID)
			sh.mu.Unlock()
			return AssetMeta{}, epoch, false
		}
		if sh.order != nil && ent.el != nil {
			sh.order.MoveToFront(ent.el)
		}
		meta := ent.meta
		sh.mu.Unlock()
		return meta, epoch, true
	}
	sh.mu.Unlock()
	return AssetMeta{}, epoch, false
}

func (r *PGAssetResolver) putCached(assetID int64, meta AssetMeta) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	r.putCachedLocked(sh, assetID, meta, r.nowFn(), false)
	sh.mu.Unlock()
}

func (r *PGAssetResolver) putCachedIfEpoch(assetID int64, expectEpoch uint64, meta AssetMeta) {
	if r == nil || assetID <= 0 {
		return
	}
	sh := r.shard(assetID)
	sh.mu.Lock()
	if sh.epoch == expectEpoch {
		r.putCachedLocked(sh, assetID, meta, r.nowFn(), false)
	}
	sh.mu.Unlock()
}

func (r *PGAssetResolver) putCachedLocked(sh *assetCacheShard, assetID int64, meta AssetMeta, now time.Time, directOnly bool) {
	if sh.items == nil {
		sh.items = make(map[int64]*cachedAssetEntry, 64)
	}
	if sh.order == nil {
		sh.order = list.New()
	}
	if existing, exists := sh.items[assetID]; exists {
		// A late direct load never downgrades full technical metadata.
		if directOnly {
			return
		}
		existing.directOnly = false
		existing.meta = meta
		existing.storedAt = now
		if existing.el != nil {
			sh.order.MoveToFront(existing.el)
		} else {
			existing.el = sh.order.PushFront(existing)
		}
		return
	}
	for len(sh.items) >= assetCachePerShard {
		back := sh.order.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*cachedAssetEntry)
		sh.order.Remove(back)
		delete(sh.items, evict.assetID)
	}
	ent := &cachedAssetEntry{
		directOnly: directOnly,
		assetID:    assetID,
		meta:       meta,
		storedAt:   now,
	}
	ent.el = sh.order.PushFront(ent)
	sh.items[assetID] = ent
}

// InvalidateAsset evicts assetID and advances its shard epoch to fence concurrent loads.
func (r *PGAssetResolver) InvalidateAsset(assetID int64) {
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

// InvalidateLibrary evicts all cached assets belonging to libraryID.
func (r *PGAssetResolver) InvalidateLibrary(libraryID int64) {
	if r == nil || libraryID <= 0 {
		return
	}
	r.libMu.Lock()
	r.libEpoch++
	delete(r.libURIs, libraryID)
	r.libMu.Unlock()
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

// InvalidateAll clears all cached assets and advances every shard epoch.
func (r *PGAssetResolver) InvalidateAll() {
	if r == nil {
		return
	}
	r.libMu.Lock()
	r.libEpoch++
	clear(r.libURIs)
	r.libMu.Unlock()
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

func (r *PGAssetResolver) lookupLibraryURI(libraryID int64) (string, uint64, bool) {
	r.libMu.RLock()
	epoch := r.libEpoch
	uri, ok := r.libURIs[libraryID]
	r.libMu.RUnlock()
	if ok && uri != "" {
		return uri, epoch, true
	}
	return "", epoch, false
}

func (r *PGAssetResolver) putLibraryURIIfEpoch(libraryID int64, expectEpoch uint64, uri string) {
	if r == nil || libraryID <= 0 || uri == "" {
		return
	}
	r.libMu.Lock()
	if r.libEpoch == expectEpoch {
		if r.libURIs == nil {
			r.libURIs = make(map[int64]string, 16)
		}
		r.libURIs[libraryID] = uri
	}
	r.libMu.Unlock()
}

var (
	_ AssetResolver         = (*PGAssetResolver)(nil)
	_ AssetMetaResolver     = (*PGAssetResolver)(nil)
	_ storage.BackendOpener = (*PGAssetResolver)(nil)
)

// BackendForURI opens (or returns a cached) read-only storage.Backend for
// storageURI without touching PostgreSQL.
func (r *PGAssetResolver) BackendForURI(storageURI string) (storage.Backend, error) {
	if r == nil || r.storage == nil {
		return nil, ErrAssetNotFound
	}
	return r.storage.BackendForURI(storageURI)
}

// BackendForLibrary resolves libraryID into its read-only storage.Backend using
// an epoch-fenced in-memory libraryID -> storage_uri map with singleflight cold
// loads, eliminating per-Range-request PostgreSQL lookups on stateless tickets.
func (r *PGAssetResolver) BackendForLibrary(ctx context.Context, libraryID int64) (storage.Backend, error) {
	if r == nil || r.storage == nil || libraryID <= 0 {
		return nil, ErrAssetNotFound
	}
	uri, startEpoch, ok := r.lookupLibraryURI(libraryID)
	if !ok {
		if r.pool == nil {
			return nil, ErrAssetNotFound
		}
		load := func(loadCtx context.Context) (string, error) {
			if cached, _, hit := r.lookupLibraryURI(libraryID); hit {
				return cached, nil
			}
			var loaded string
			err := r.pool.QueryRow(loadCtx, `
				SELECT storage_uri
				FROM libraries
				WHERE id = $1 AND deleted_at IS NULL
			`, libraryID).Scan(&loaded)
			if errors.Is(err, pgx.ErrNoRows) {
				return "", ErrAssetNotFound
			}
			if err != nil {
				return "", err
			}
			loaded = strings.TrimSpace(loaded)
			if loaded == "" {
				return "", ErrAssetNotFound
			}
			r.putLibraryURIIfEpoch(libraryID, startEpoch, loaded)
			return loaded, nil
		}
		var err error
		if r.libFlight != nil {
			uri, err = r.libFlight.Do(ctx, libraryURIFlightKey{libraryID: libraryID, epoch: startEpoch}, load)
		} else {
			uri, err = load(ctx)
		}
		if err != nil {
			return nil, err
		}
	}
	backend, err := r.storage.BackendForURI(uri)
	if err != nil {
		return nil, err
	}
	if backend == nil {
		return nil, ErrAssetNotFound
	}
	return backend, nil
}

// ResolveAssetMeta returns pure AssetMeta (including StorageURI) from memory
// cache or PostgreSQL without opening or touching any storage backend.
func (r *PGAssetResolver) ResolveAssetMeta(ctx context.Context, assetID int64) (AssetMeta, error) {
	return r.resolveMeta(ctx, assetID, false)
}

// ResolveDirectMeta loads only fields used by original-file responses. The
// existing LRU can upgrade this entry in place for remux or subtitles later.
func (r *PGAssetResolver) ResolveDirectMeta(ctx context.Context, assetID int64) (AssetMeta, error) {
	return r.resolveMeta(ctx, assetID, true)
}

func (r *PGAssetResolver) resolveMeta(ctx context.Context, assetID int64, direct bool) (AssetMeta, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return AssetMeta{}, ErrAssetNotFound
	}
	meta, startEpoch, ok := r.lookup(assetID, direct)
	if ok {
		return meta, nil
	}
	load := func(loadCtx context.Context) (AssetMeta, error) {
		if meta, _, ok := r.lookup(assetID, direct); ok {
			return meta, nil
		}
		_, libEpoch, _ := r.lookupLibraryURI(0)
		if direct {
			var m AssetMeta
			err := r.pool.QueryRow(loadCtx, `
				SELECT ma.id, ma.library_id, ma.rel_path, ma.mtime_ns, ma.container, ma.media_revision, l.storage_uri
				FROM media_assets ma JOIN libraries l ON l.id=ma.library_id AND l.deleted_at IS NULL
				WHERE ma.id=$1 AND ma.status='active'`, assetID).Scan(&m.AssetID, &m.LibraryID, &m.RelPath, &m.MtimeNS, &m.Container, &m.MediaRevision, &m.StorageURI)
			if errors.Is(err, pgx.ErrNoRows) {
				return AssetMeta{}, ErrAssetNotFound
			}
			if err != nil {
				return AssetMeta{}, err
			}
			r.putLibraryURIIfEpoch(m.LibraryID, libEpoch, m.StorageURI)
			sh := r.shard(assetID)
			sh.mu.Lock()
			if sh.epoch == startEpoch {
				r.putCachedLocked(sh, assetID, m, r.nowFn(), true)
			}
			sh.mu.Unlock()
			return m, nil
		}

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

		var meta AssetMeta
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
			&meta.StorageURI,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return AssetMeta{}, ErrAssetNotFound
			}
			return AssetMeta{}, err
		}

		rows, err := br.Query()
		if err != nil {
			return AssetMeta{}, err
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
				return AssetMeta{}, err
			}
			switch strings.ToLower(strings.TrimSpace(kind)) {
			case "video":
				if meta.Video == nil {
					meta.Video = &VideoTrackMeta{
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
				meta.AudioTracks = append(meta.AudioTracks, TrackMeta{
					Index:     int(idx),
					Codec:     codec,
					Language:  language,
					Title:     title,
					Channels:  int(channels),
					IsDefault: isDefault,
				})
			case "subtitle":
				meta.Subtitles = append(meta.Subtitles, SubtitleMeta{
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
			return AssetMeta{}, err
		}
		rows.Close()

		attRows, err := br.Query()
		if err != nil {
			return AssetMeta{}, err
		}
		for attRows.Next() {
			var att AttachmentMeta
			if err := attRows.Scan(&att.Filename, &att.MimeType, &att.BlobKey); err != nil {
				attRows.Close()
				return AssetMeta{}, err
			}
			meta.Attachments = append(meta.Attachments, att)
		}
		if err := attRows.Err(); err != nil {
			attRows.Close()
			return AssetMeta{}, err
		}
		attRows.Close()

		r.putLibraryURIIfEpoch(meta.LibraryID, libEpoch, meta.StorageURI)
		r.putCachedIfEpoch(assetID, startEpoch, meta)
		return meta, nil
	}

	if r.flight != nil {
		return r.flight.Do(ctx, assetFlightKey{assetID, startEpoch, direct}, load)
	}
	return load(ctx)
}

// ResolveAsset returns the AssetMeta and read-only storage.Backend for assetID.
func (r *PGAssetResolver) ResolveAsset(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	meta, err := r.ResolveAssetMeta(ctx, assetID)
	if err != nil {
		return AssetMeta{}, nil, err
	}
	if r.storage == nil {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	backend, err := r.storage.BackendForURI(meta.StorageURI)
	if err != nil {
		return AssetMeta{}, nil, err
	}
	return meta, backend, nil
}

// ResolveAssetItemIDs returns all distinct catalog item IDs referencing assetID
// via either media_versions or playable_segments.
func (r *PGAssetResolver) ResolveAssetItemIDs(ctx context.Context, assetID int64) ([]int64, error) {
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

// ResolveAssetLibraryID returns the owning library_id for assetID.
func (r *PGAssetResolver) ResolveAssetLibraryID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	if meta, _, ok := r.lookup(assetID, true); ok && meta.LibraryID > 0 {
		return meta.LibraryID, true
	}

	var libID int64
	if err := r.pool.QueryRow(ctx, `SELECT library_id FROM media_assets WHERE id = $1`, assetID).Scan(&libID); err != nil {
		return 0, false
	}
	return libID, true
}

// ResolveAssetItemID returns the primary owning catalog item_id for assetID.
func (r *PGAssetResolver) ResolveAssetItemID(ctx context.Context, assetID int64) (int64, bool) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return 0, false
	}
	if meta, _, ok := r.getCached(assetID); ok && meta.ItemID > 0 {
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

// ResolveLibraryTarget resolves libraryID into an ingest.LibraryTarget using
// the resolver's pool and confined storage cache.
func (r *PGAssetResolver) ResolveLibraryTarget(ctx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
	if r == nil || r.pool == nil || r.storage == nil {
		return ingest.LibraryTarget{}, errors.New("media: resolver unavailable")
	}
	return ResolveLibraryTarget(ctx, r.pool, r.storage, libraryID)
}

// ResolveLibraryTarget queries PostgreSQL for libraryID's kind and storage_uri
// and resolves its read-only storage backend through storageOpener.
func ResolveLibraryTarget(
	ctx context.Context,
	pool *pgxpool.Pool,
	storageOpener storage.BackendOpener,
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
	backend, err := storageOpener.BackendForURI(storageURI)
	if err != nil {
		return ingest.LibraryTarget{}, err
	}
	return ingest.LibraryTarget{
		LibraryID: libraryID,
		Kind:      kind,
		Backend:   backend,
	}, nil
}

// PGExternalSubtitleStore persists external sidecar and extracted embedded
// subtitle blobs in PostgreSQL media_streams.
type PGExternalSubtitleStore struct {
	pool *pgxpool.Pool
}

// NewPGExternalSubtitleStore constructs a PGExternalSubtitleStore backed by pool.
func NewPGExternalSubtitleStore(pool *pgxpool.Pool) *PGExternalSubtitleStore {
	return &PGExternalSubtitleStore{pool: pool}
}

var (
	_ ExternalSubtitleStore = (*PGExternalSubtitleStore)(nil)
	_ EmbeddedSubtitleStore = (*PGExternalSubtitleStore)(nil)
)

func (s *PGExternalSubtitleStore) ReplaceExternalSubtitles(ctx context.Context, assetID int64, subs []ExternalSubtitleRecord) error {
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

func (s *PGExternalSubtitleStore) SetEmbeddedSubtitleBlob(ctx context.Context, assetID int64, streamIndex int, blobKey string) error {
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

// PGMediaIndexStore persists precomputed goby.idx.v2 blob keys on media_assets.
type PGMediaIndexStore struct {
	pool *pgxpool.Pool
}

// NewPGMediaIndexStore constructs a PGMediaIndexStore backed by pool.
func NewPGMediaIndexStore(pool *pgxpool.Pool) *PGMediaIndexStore {
	return &PGMediaIndexStore{pool: pool}
}

var _ MediaIndexStore = (*PGMediaIndexStore)(nil)

func (s *PGMediaIndexStore) SetMediaIndexBlob(ctx context.Context, assetID int64, mediaRev int32, blobKey string, indexVersion int16) error {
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

// PGMediaStore persists container chapters, auto-detected intro/credits markers,
// media attachments (ASS fonts, trickplay.bif), and asset->item lookups in PostgreSQL.
type PGMediaStore struct {
	pool *pgxpool.Pool
}

// NewPGMediaStore constructs a PGMediaStore backed by pool.
func NewPGMediaStore(pool *pgxpool.Pool) *PGMediaStore {
	if pool == nil {
		return nil
	}
	return &PGMediaStore{pool: pool}
}

var (
	_ MediaAttachmentStore = (*PGMediaStore)(nil)
	_ MediaMarkerStore     = (*PGMediaStore)(nil)
	_ AutoMarkerStore      = (*PGMediaStore)(nil)
	_ AssetItemIDResolver  = (*PGMediaStore)(nil)
)

// ReplaceContainerChapters atomically replaces container-sourced chapter/intro/credits
// markers for assetID while never overwriting manually curated markers.
func (s *PGMediaStore) ReplaceContainerChapters(ctx context.Context, assetID int64, chapters []probe.ChapterFacts) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(chapters) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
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
		if promotedKind := ClassifyChapterMarkerKind(title); promotedKind != "" && endMS > startMS {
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

// UpsertAutoDetectedMarkers persists auto-detected intro/credits markers while
// preserving any manual or container-sourced markers.
func (s *PGMediaStore) UpsertAutoDetectedMarkers(ctx context.Context, assetID int64, markers []DetectedMarker) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(markers) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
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

// UpsertMediaAttachments upserts deduplicated media attachments (fonts, BIF)
// for assetID in a single transaction.
func (s *PGMediaStore) UpsertMediaAttachments(ctx context.Context, assetID int64, attachments []catalog.MediaAttachment) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(attachments) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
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

// ResolveAssetItemID resolves a media_assets.id to its primary owning item_id.
func (s *PGMediaStore) ResolveAssetItemID(ctx context.Context, assetID int64) (int64, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return 0, nil
	}
	var itemID int64
	err := s.pool.QueryRow(ctx, `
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
	`, assetID).Scan(&itemID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return itemID, nil
}
