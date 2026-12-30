package media

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/ingest"
	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/probe"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/subtitle"
	"github.com/moooyo/goby/internal/platform/pg"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	assetCacheShards          = 64
	assetCachePerShard        = 64 // 4,096 hot assets bounded in memory across 64 read-lock-free shards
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
	meta       AssetMeta
}

func hashAssetID(assetID int64) uint64 {
	h := uint64(assetID)
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

// PGAssetResolver resolves active media assets from PostgreSQL with a 64-shard
// epoch-fenced read-lock-free SIEVE cache, TTL expiration, and singleflight
// coalescing. ResolveAssetMeta serves purely from PostgreSQL and memory without
// opening any storage backend; ResolveAsset / BackendForURI open storage lazily.
type cachedLibraryTarget struct {
	kind       string
	storageURI string
}

type PGAssetResolver struct {
	pool      *pgxpool.Pool
	storage   storage.BackendOpener
	ttl       time.Duration
	now       func() time.Time
	flight    *singleflight.Group[assetFlightKey, AssetMeta]
	cache     *cache.ShardedSIEVE[int64, cachedAssetEntry]
	libMu     sync.RWMutex
	libEpoch  uint64
	libs      map[int64]cachedLibraryTarget
	libFlight *singleflight.Group[libraryURIFlightKey, cachedLibraryTarget]
}

// NewPGAssetResolver constructs a PGAssetResolver backed by pool and storageOpener.
func NewPGAssetResolver(pool *pgxpool.Pool, storageOpener storage.BackendOpener) *PGAssetResolver {
	return &PGAssetResolver{
		pool:      pool,
		storage:   storageOpener,
		ttl:       defaultAssetCacheTTL,
		now:       time.Now,
		flight:    singleflight.New[assetFlightKey, AssetMeta](defaultAssetFlightTimeout),
		cache:     cache.NewShardedSIEVE[int64, cachedAssetEntry](assetCacheShards, assetCacheShards*assetCachePerShard, hashAssetID),
		libs:      make(map[int64]cachedLibraryTarget, 16),
		libFlight: singleflight.New[libraryURIFlightKey, cachedLibraryTarget](defaultAssetFlightTimeout),
	}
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
	if r == nil || r.cache == nil {
		return st
	}
	st.CachedItems = r.cache.Len()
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

func (r *PGAssetResolver) getCached(assetID int64) (AssetMeta, uint64, bool) {
	return r.lookup(assetID, false)
}

func (r *PGAssetResolver) lookup(assetID int64, direct bool) (AssetMeta, uint64, bool) {
	if r == nil || r.cache == nil {
		return AssetMeta{}, 0, false
	}
	ent, epoch, ok := r.cache.GetWithEpoch(assetID, r.nowFn().UnixNano())
	if !ok || (!direct && ent.directOnly) {
		return AssetMeta{}, epoch, false
	}
	return ent.meta, epoch, true
}

func (r *PGAssetResolver) putCached(assetID int64, meta AssetMeta) {
	r.putAsset(assetID, false, 0, meta, false)
}

func (r *PGAssetResolver) putCachedIfEpoch(assetID int64, expectEpoch uint64, meta AssetMeta) {
	r.putAsset(assetID, true, expectEpoch, meta, false)
}

func (r *PGAssetResolver) putAsset(assetID int64, checkEpoch bool, expectEpoch uint64, meta AssetMeta, directOnly bool) {
	if r == nil || r.cache == nil || assetID <= 0 {
		return
	}
	var exp int64
	if ttl := r.effectiveTTL(); ttl > 0 {
		exp = r.nowFn().Add(ttl).UnixNano()
	}
	r.cache.PutConditional(assetID, checkEpoch, expectEpoch, func(cur cachedAssetEntry, exists bool) (cachedAssetEntry, int64, bool) {
		if exists && directOnly && !cur.directOnly {
			// A late direct load never downgrades full technical metadata.
			return cur, 0, false
		}
		return cachedAssetEntry{directOnly: directOnly, meta: meta}, exp, true
	}, nil)
}

// InvalidateAsset evicts assetID and advances its shard epoch to fence concurrent loads.
func (r *PGAssetResolver) InvalidateAsset(assetID int64) {
	if r == nil || r.cache == nil || assetID <= 0 {
		return
	}
	r.cache.DeleteAndBumpEpoch(assetID)
}

// InvalidateLibrary evicts all cached assets belonging to libraryID.
func (r *PGAssetResolver) InvalidateLibrary(libraryID int64) {
	if r == nil || libraryID <= 0 {
		return
	}
	r.libMu.Lock()
	r.libEpoch++
	delete(r.libs, libraryID)
	r.libMu.Unlock()
	if r.cache != nil {
		r.cache.DeleteIfAndBumpEpoch(func(_ int64, ent cachedAssetEntry) bool {
			return ent.meta.LibraryID == libraryID
		}, nil)
	}
}

// InvalidateAll clears all cached assets and advances every shard epoch.
func (r *PGAssetResolver) InvalidateAll() {
	if r == nil {
		return
	}
	r.libMu.Lock()
	r.libEpoch++
	clear(r.libs)
	r.libMu.Unlock()
	if r.cache != nil {
		r.cache.ClearAndBumpEpoch()
	}
}

func (r *PGAssetResolver) lookupLibraryTarget(libraryID int64) (cachedLibraryTarget, uint64, bool) {
	r.libMu.RLock()
	epoch := r.libEpoch
	lt, ok := r.libs[libraryID]
	r.libMu.RUnlock()
	if ok && lt.storageURI != "" {
		return lt, epoch, true
	}
	return cachedLibraryTarget{}, epoch, false
}

func (r *PGAssetResolver) putLibraryTargetIfEpoch(libraryID int64, expectEpoch uint64, lt cachedLibraryTarget) {
	if r == nil || libraryID <= 0 || lt.storageURI == "" {
		return
	}
	r.libMu.Lock()
	if r.libEpoch == expectEpoch {
		if r.libs == nil {
			r.libs = make(map[int64]cachedLibraryTarget, 16)
		}
		r.libs[libraryID] = lt
	}
	r.libMu.Unlock()
}

func (r *PGAssetResolver) resolveCachedLibraryTarget(ctx context.Context, libraryID int64) (cachedLibraryTarget, error) {
	if r == nil || libraryID <= 0 {
		return cachedLibraryTarget{}, ErrAssetNotFound
	}
	lt, startEpoch, ok := r.lookupLibraryTarget(libraryID)
	if ok {
		return lt, nil
	}
	if r.pool == nil {
		return cachedLibraryTarget{}, ErrAssetNotFound
	}
	load := func(loadCtx context.Context) (cachedLibraryTarget, error) {
		if cached, _, hit := r.lookupLibraryTarget(libraryID); hit {
			return cached, nil
		}
		var loaded cachedLibraryTarget
		err := r.pool.QueryRow(loadCtx, `
			SELECT kind, storage_uri
			FROM libraries
			WHERE id = $1 AND deleted_at IS NULL
		`, libraryID).Scan(&loaded.kind, &loaded.storageURI)
		if errors.Is(err, pgx.ErrNoRows) {
			return cachedLibraryTarget{}, ErrAssetNotFound
		}
		if err != nil {
			return cachedLibraryTarget{}, err
		}
		loaded.storageURI = strings.TrimSpace(loaded.storageURI)
		if loaded.storageURI == "" {
			return cachedLibraryTarget{}, ErrAssetNotFound
		}
		r.putLibraryTargetIfEpoch(libraryID, startEpoch, loaded)
		return loaded, nil
	}
	if r.libFlight != nil {
		return r.libFlight.Do(ctx, libraryURIFlightKey{libraryID: libraryID, epoch: startEpoch}, load)
	}
	return load(ctx)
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
// an epoch-fenced in-memory libraryID -> (kind, storage_uri) map with
// singleflight cold loads, eliminating per-request PostgreSQL lookups.
func (r *PGAssetResolver) BackendForLibrary(ctx context.Context, libraryID int64) (storage.Backend, error) {
	if r == nil || r.storage == nil || libraryID <= 0 {
		return nil, ErrAssetNotFound
	}
	lt, err := r.resolveCachedLibraryTarget(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	backend, err := r.storage.BackendForURI(lt.storageURI)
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
		_, libEpoch, _ := r.lookupLibraryTarget(0)
		if direct {
			var m AssetMeta
			err := r.pool.QueryRow(loadCtx, `
				SELECT ma.id, ma.library_id, l.kind, ma.rel_path, ma.mtime_ns, ma.container, ma.media_revision, l.storage_uri
				FROM media_assets ma JOIN libraries l ON l.id=ma.library_id AND l.deleted_at IS NULL
				WHERE ma.id=$1 AND ma.status='active'`, assetID).Scan(&m.AssetID, &m.LibraryID, &m.LibraryKind, &m.RelPath, &m.MtimeNS, &m.Container, &m.MediaRevision, &m.StorageURI)
			if errors.Is(err, pgx.ErrNoRows) {
				return AssetMeta{}, ErrAssetNotFound
			}
			if err != nil {
				return AssetMeta{}, err
			}
			r.putLibraryTargetIfEpoch(m.LibraryID, libEpoch, cachedLibraryTarget{kind: m.LibraryKind, storageURI: m.StorageURI})
			r.putAsset(assetID, true, startEpoch, m, true)
			return m, nil
		}

		var (
			meta           AssetMeta
			streamsRaw     []byte
			attachmentsRaw []byte
		)
		err := r.pool.QueryRow(loadCtx, `
			SELECT
				ma.id, COALESCE(ps_mv.item_id, 0), ma.library_id, l.kind, ma.rel_path, ma.file_size, ma.mtime_ns,
				ma.container, ma.duration_ms, ma.media_revision, ma.probe_source, l.storage_uri,
				ma.streams, ma.attachments
			FROM media_assets ma
			LEFT JOIN LATERAL (
				SELECT mv2.item_id
				FROM playable_segments ps
				JOIN media_versions mv2 ON mv2.id = ps.version_id
				WHERE ps.asset_id = ma.id
				ORDER BY ps.version_id ASC, ps.part_index ASC
				LIMIT 1
			) ps_mv ON TRUE
			JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
			WHERE ma.id = $1 AND ma.status = 'active'
		`, assetID).Scan(
			&meta.AssetID,
			&meta.ItemID,
			&meta.LibraryID,
			&meta.LibraryKind,
			&meta.RelPath,
			&meta.FileSize,
			&meta.MtimeNS,
			&meta.Container,
			&meta.DurationMS,
			&meta.MediaRevision,
			&meta.ProbeSource,
			&meta.StorageURI,
			&streamsRaw,
			&attachmentsRaw,
		)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return AssetMeta{}, ErrAssetNotFound
			}
			return AssetMeta{}, err
		}

		streams, err := pg.DecodeAssetStreams(streamsRaw)
		if err != nil {
			return AssetMeta{}, err
		}
		for _, st := range streams {
			switch strings.ToLower(strings.TrimSpace(st.Kind)) {
			case "video":
				if meta.Video == nil {
					meta.Video = &VideoTrackMeta{
						Index:         int(st.StreamIndex),
						Codec:         st.Codec,
						Profile:       st.Profile,
						BitDepth:      int(st.BitDepth),
						Chroma:        st.Chroma,
						Width:         int(st.Width),
						Height:        int(st.Height),
						ColorSpace:    st.ColorSpace,
						ColorTransfer: st.ColorTransfer,
						DVProfile:     int(st.DVProfile),
						DVBLCompatID:  int(st.DVBLCompatID),
						Interlaced:    st.IsInterlaced,
					}
				}
			case "audio":
				meta.AudioTracks = append(meta.AudioTracks, TrackMeta{
					Index:     int(st.StreamIndex),
					Codec:     st.Codec,
					Language:  st.Language,
					Title:     st.Title,
					Channels:  int(st.Channels),
					IsDefault: st.IsDefault,
				})
			case "subtitle":
				meta.Subtitles = append(meta.Subtitles, SubtitleMeta{
					Index:      int(st.StreamIndex),
					Codec:      st.Codec,
					Language:   st.Language,
					Title:      st.Title,
					IsDefault:  st.IsDefault,
					IsForced:   st.IsForced,
					IsExternal: st.IsExternal,
					BlobKey:    st.BlobKey,
				})
			}
		}

		atts, err := pg.DecodeAssetAttachments(attachmentsRaw)
		if err != nil {
			return AssetMeta{}, err
		}
		if len(atts) > 0 {
			meta.Attachments = make([]AttachmentMeta, len(atts))
			for i, att := range atts {
				meta.Attachments[i] = AttachmentMeta{
					Filename: att.Filename,
					MimeType: att.MimeType,
					BlobKey:  att.BlobKey,
				}
			}
		}

		r.putLibraryTargetIfEpoch(meta.LibraryID, libEpoch, cachedLibraryTarget{kind: meta.LibraryKind, storageURI: meta.StorageURI})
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
// via playable_segments.
func (r *PGAssetResolver) ResolveAssetItemIDs(ctx context.Context, assetID int64) ([]int64, error) {
	if r == nil || r.pool == nil || assetID <= 0 {
		return nil, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT DISTINCT mv.item_id
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE ps.asset_id = $1 AND mv.item_id > 0
		ORDER BY mv.item_id ASC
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
		SELECT COALESCE(mv.item_id, 0)
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE ps.asset_id = $1
		ORDER BY ps.version_id ASC, ps.part_index ASC
		LIMIT 1
	`, assetID).Scan(&itemID); err != nil {
		return 0, false
	}
	return itemID, itemID > 0
}

// ResolveLibraryTarget resolves libraryID into an ingest.LibraryTarget using
// the resolver's epoch-fenced library cache and confined storage opener,
// eliminating per-asset `libraries` lookups during background ingest sweeps.
func (r *PGAssetResolver) ResolveLibraryTarget(ctx context.Context, libraryID int64) (ingest.LibraryTarget, error) {
	if r == nil || r.storage == nil {
		return ingest.LibraryTarget{}, errors.New("media: resolver unavailable")
	}
	lt, err := r.resolveCachedLibraryTarget(ctx, libraryID)
	if err != nil {
		if errors.Is(err, ErrAssetNotFound) {
			return ingest.LibraryTarget{}, fmt.Errorf("library %s not found", strconv.FormatInt(libraryID, 10))
		}
		return ingest.LibraryTarget{}, err
	}
	backend, err := r.storage.BackendForURI(lt.storageURI)
	if err != nil {
		return ingest.LibraryTarget{}, err
	}
	return ingest.LibraryTarget{
		LibraryID: libraryID,
		Kind:      lt.kind,
		Backend:   backend,
	}, nil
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
		WHERE id = $1 AND deleted_at IS NULL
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
// subtitle blobs in PostgreSQL media_assets.streams JSONB.
type PGExternalSubtitleStore struct {
	pool *pgxpool.Pool
}

// NewPGExternalSubtitleStore constructs a PGExternalSubtitleStore backed by pool.
func NewPGExternalSubtitleStore(pool *pgxpool.Pool) *PGExternalSubtitleStore {
	return &PGExternalSubtitleStore{pool: pool}
}

var (
	_ ExternalSubtitleStore         = (*PGExternalSubtitleStore)(nil)
	_ EmbeddedSubtitleStore         = (*PGExternalSubtitleStore)(nil)
	_ ExistingSidecarSubtitleReader = (*PGExternalSubtitleStore)(nil)
)

// ListSidecarSubtitles returns currently persisted scan-owned sidecar subtitle
// tracks (including their BlobKey and SidecarStamp) for assetID at mediaRevision.
func (s *PGExternalSubtitleStore) ListSidecarSubtitles(ctx context.Context, assetID int64, mediaRevision int32) ([]ExternalSubtitleRecord, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return nil, nil
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT streams FROM media_assets
		WHERE id = $1
		  AND ($2::integer <= 0 OR (media_revision = $2 AND status = 'active'))`,
		assetID, mediaRevision,
	).Scan(&raw)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	streams, err := pg.DecodeAssetStreams(raw)
	if err != nil {
		return nil, err
	}
	var out []ExternalSubtitleRecord
	for _, st := range streams {
		if !st.FromSidecar || strings.TrimSpace(st.BlobKey) == "" {
			continue
		}
		out = append(out, ExternalSubtitleRecord{
			Codec:        st.Codec,
			Language:     st.Language,
			Title:        st.Title,
			IsDefault:    st.IsDefault,
			IsForced:     st.IsForced,
			BlobKey:      st.BlobKey,
			SidecarStamp: st.SidecarStamp,
		})
	}
	return out, nil
}

// ReplaceSidecarSubtitles writes only while the scan snapshot still owns the asset.
func (s *PGExternalSubtitleStore) ReplaceSidecarSubtitles(ctx context.Context, assetID int64, mediaRevision int32, subtitleDigest string, subs []ExternalSubtitleRecord) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	var digest string
	if err := tx.QueryRow(ctx, `
		SELECT streams, sidecar_digest FROM media_assets
		WHERE id = $1 AND media_revision = $2 AND status = 'active'
		FOR UPDATE`, assetID, mediaRevision).Scan(&raw, &digest); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if ingest.SubtitleSidecarDigest(digest) != subtitleDigest {
		return false, nil
	}
	existing, err := pg.DecodeAssetStreams(raw)
	if err != nil {
		return false, err
	}

	var maxPreserved int32 = -1
	var manualDefault bool
	next := make([]pg.AssetStreamJSON, 0, len(existing)+len(subs))
	for _, st := range existing {
		if st.FromSidecar {
			continue
		}
		maxPreserved = max(maxPreserved, st.StreamIndex)
		manualDefault = manualDefault || st.IsExternal && st.IsDefault
		next = append(next, st)
	}

	baseIdx := maxPreserved + 1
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
		next = append(next, pg.AssetStreamJSON{
			StreamIndex:  baseIdx + int32(i),
			Kind:         "subtitle",
			Codec:        codec,
			Language:     sub.Language,
			Title:        sub.Title,
			IsDefault:    sub.IsDefault && !manualDefault,
			IsForced:     sub.IsForced,
			IsExternal:   true,
			FromSidecar:  true,
			BlobKey:      sub.BlobKey,
			SidecarStamp: sub.SidecarStamp,
		})
	}
	encoded, err := pg.EncodeAssetStreams(next)
	if err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET streams = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}

// SetEmbeddedSubtitleBlobAndCodec updates the extracted blob key (and converted
// codec, when non-empty) for an embedded subtitle stream in media_assets.streams
// JSONB, fenced on media_revision and status = 'active' when mediaRevision > 0.
func (s *PGExternalSubtitleStore) SetEmbeddedSubtitleBlobAndCodec(
	ctx context.Context,
	assetID int64,
	mediaRevision int32,
	streamIndex int,
	blobKey, codec string,
) error {
	if s == nil || s.pool == nil || assetID <= 0 || strings.TrimSpace(blobKey) == "" {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := tx.QueryRow(ctx, `
		SELECT streams FROM media_assets
		WHERE id = $1
		  AND ($2::integer <= 0 OR (media_revision = $2 AND status = 'active'))
		FOR UPDATE`, assetID, mediaRevision).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	streams, err := pg.DecodeAssetStreams(raw)
	if err != nil {
		return err
	}
	normCodec := strings.ToLower(strings.TrimSpace(codec))
	changed := false
	for i := range streams {
		if streams[i].StreamIndex == int32(streamIndex) && streams[i].Kind == "subtitle" && !streams[i].IsExternal {
			if streams[i].BlobKey != blobKey {
				streams[i].BlobKey = blobKey
				changed = true
			}
			if normCodec != "" && streams[i].Codec != normCodec {
				streams[i].Codec = normCodec
				changed = true
			}
			break
		}
	}
	if !changed {
		return tx.Commit(ctx)
	}
	encoded, err := pg.EncodeAssetStreams(streams)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET streams = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// SetEmbeddedSubtitleBlob updates only the extracted blob key without revision fencing.
func (s *PGExternalSubtitleStore) SetEmbeddedSubtitleBlob(ctx context.Context, assetID int64, streamIndex int, blobKey string) error {
	return s.SetEmbeddedSubtitleBlobAndCodec(ctx, assetID, 0, streamIndex, blobKey, "")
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
	_ MediaAttachmentStore   = (*PGMediaStore)(nil)
	_ MediaMarkerStore       = (*PGMediaStore)(nil)
	_ AutoMarkerStore        = (*PGMediaStore)(nil)
	_ AssetItemIDResolver    = (*PGMediaStore)(nil)
	_ coalescedAnalysisStore = (*PGMediaStore)(nil)
)

func buildContainerChapterMarkers(chapters []probe.ChapterFacts) []pg.AssetMarkerJSON {
	incoming := make([]pg.AssetMarkerJSON, 0, len(chapters)+2)
	for _, ch := range chapters {
		startMS := max(ch.StartMS, int64(0))
		endMS := max(ch.EndMS, startMS)
		title := strings.TrimSpace(ch.Title)
		incoming = append(incoming, pg.AssetMarkerJSON{
			Kind:    "chapter",
			StartMS: startMS,
			EndMS:   endMS,
			Title:   title,
			Source:  "container",
		})
		if promotedKind := ClassifyChapterMarkerKind(title); promotedKind != "" && endMS > startMS {
			incoming = append(incoming, pg.AssetMarkerJSON{
				Kind:    promotedKind,
				StartMS: startMS,
				EndMS:   endMS,
				Title:   title,
				Source:  "container",
			})
		}
	}
	return incoming
}

func mergeAutoDetectedMarkers(cur []pg.AssetMarkerJSON, markers []DetectedMarker) []pg.AssetMarkerJSON {
	out := slices.Clone(cur)
	for _, m := range markers {
		if (m.Kind != "intro" && m.Kind != "credits") || m.EndMS <= m.StartMS {
			continue
		}
		// Never overwrite manually curated or container-chapter markers.
		filtered := out[:0]
		hasProtected := false
		for _, em := range out {
			if em.Kind == m.Kind && em.Source == "auto_detect" {
				continue
			}
			if em.Kind == m.Kind && (em.Source == "manual" || em.Source == "container") {
				hasProtected = true
			}
			filtered = append(filtered, em)
		}
		out = filtered
		if hasProtected {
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
		startMS := max(m.StartMS, int64(0))
		replaced := false
		blocked := false
		for i := range out {
			if out[i].Kind == m.Kind && out[i].StartMS == startMS {
				if out[i].Source == "auto_detect" {
					out[i].EndMS = m.EndMS
					out[i].Title = title
					replaced = true
				} else {
					blocked = true
				}
				break
			}
		}
		if !replaced && !blocked {
			out = append(out, pg.AssetMarkerJSON{
				Kind:    m.Kind,
				StartMS: startMS,
				EndMS:   m.EndMS,
				Title:   title,
				Source:  "auto_detect",
			})
		}
	}
	return out
}

// ReplaceContainerChapters atomically replaces container-sourced chapter/intro/credits
// markers in media_assets.markers JSONB while never overwriting manually curated markers.
func (s *PGMediaStore) ReplaceContainerChapters(ctx context.Context, assetID int64, chapters []probe.ChapterFacts) error {
	return s.ReplaceAnalysisChapters(ctx, assetID, 0, chapters)
}

func (s *PGMediaStore) ReplaceAnalysisChapters(ctx context.Context, assetID int64, revision int32, chapters []probe.ChapterFacts) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(chapters) == 0 {
		return nil
	}
	incoming := buildContainerChapterMarkers(chapters)
	if len(incoming) == 0 {
		return nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := lockAnalysisMarkers(ctx, tx, assetID, revision).Scan(&raw); err != nil {
		if revision > 0 && errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("jobs: upsert container chapter markers: %w", err)
	}
	existing, err := pg.DecodeAssetMarkers(raw)
	if err != nil {
		return err
	}
	merged := pg.MergeContainerMarkers(existing, incoming)
	if slices.Equal(existing, merged) {
		return nil
	}
	encoded, err := pg.EncodeAssetMarkers(merged)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return fmt.Errorf("jobs: upsert container chapter markers: %w", err)
	}
	return tx.Commit(ctx)
}

// UpsertAutoDetectedMarkers persists auto-detected intro/credits markers in
// media_assets.markers JSONB while preserving any manual or container-sourced markers.
func (s *PGMediaStore) UpsertAutoDetectedMarkers(ctx context.Context, assetID int64, markers []DetectedMarker) error {
	return s.StoreAnalysisMarkers(ctx, assetID, 0, markers)
}

func (s *PGMediaStore) StoreAnalysisMarkers(ctx context.Context, assetID int64, revision int32, markers []DetectedMarker) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(markers) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := lockAnalysisMarkers(ctx, tx, assetID, revision).Scan(&raw); err != nil {
		if revision > 0 && errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	cur, err := pg.DecodeAssetMarkers(raw)
	if err != nil {
		return err
	}
	next := mergeAutoDetectedMarkers(cur, markers)
	if slices.Equal(cur, next) {
		return nil
	}
	encoded, err := pg.EncodeAssetMarkers(next)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET markers = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return fmt.Errorf("jobs: upsert auto_detect markers: %w", err)
	}
	return tx.Commit(ctx)
}

// HasFontAttachments reports whether assetID already has at least one
// persisted font attachment in media_assets.attachments.
func (s *PGMediaStore) HasFontAttachments(ctx context.Context, assetID int64) (bool, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return false, nil
	}
	var raw []byte
	if err := s.pool.QueryRow(ctx, `SELECT attachments FROM media_assets WHERE id = $1`, assetID).Scan(&raw); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	atts, err := pg.DecodeAssetAttachments(raw)
	if err != nil {
		return false, err
	}
	for _, att := range atts {
		if att.BlobKey != "" && subtitle.IsFontAttachment(att.Filename, att.MimeType) {
			return true, nil
		}
	}
	return false, nil
}

// UpsertMediaAttachments upserts deduplicated media attachments (fonts, BIF)
// into media_assets.attachments JSONB in a single transaction.
func (s *PGMediaStore) UpsertMediaAttachments(ctx context.Context, assetID int64, attachments []catalog.MediaAttachment) error {
	if s == nil || s.pool == nil || assetID <= 0 || len(attachments) == 0 {
		return nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var raw []byte
	if err := tx.QueryRow(ctx, `SELECT attachments FROM media_assets WHERE id = $1 FOR UPDATE`, assetID).Scan(&raw); err != nil {
		return fmt.Errorf("jobs: load media_assets.attachments: %w", err)
	}
	cur, err := pg.DecodeAssetAttachments(raw)
	if err != nil {
		return err
	}
	for _, att := range attachments {
		if strings.TrimSpace(att.Filename) == "" || strings.TrimSpace(att.BlobKey) == "" {
			continue
		}
		mimeType := strings.TrimSpace(att.MimeType)
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		cur = append(cur, pg.AssetAttachmentJSON{
			Filename: att.Filename,
			MimeType: mimeType,
			BlobKey:  att.BlobKey,
		})
	}
	encoded, err := pg.EncodeAssetAttachments(cur)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE media_assets SET attachments = $2::jsonb WHERE id = $1`, assetID, encoded); err != nil {
		return fmt.Errorf("jobs: upsert media_assets.attachments: %w", err)
	}
	return tx.Commit(ctx)
}

func lockAnalysisMarkers(ctx context.Context, tx pgx.Tx, assetID int64, revision int32) pgx.Row {
	return tx.QueryRow(ctx, `SELECT markers FROM media_assets WHERE id = $1 AND ($2::integer = 0 OR (
		media_revision = $2 AND status = 'active' AND EXISTS (SELECT 1 FROM libraries WHERE id = media_assets.library_id AND deleted_at IS NULL)
	)) FOR UPDATE`, assetID, revision)
}

// AssetAnalysisCurrent checks the live row rather than the playback resolver cache.
func (s *PGMediaStore) AssetAnalysisCurrent(ctx context.Context, assetID int64, revision int32) (bool, error) {
	var current bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
		WHERE ma.id = $1 AND ma.media_revision = $2 AND ma.status = 'active')`, assetID, revision).Scan(&current)
	return current, err
}

// StoreTimelineAnalysis publishes an immutable derivative only for the source revision read by the job.
func (s *PGMediaStore) StoreTimelineAnalysis(ctx context.Context, assetID int64, revision int32, key string) (bool, error) {
	result, err := s.pool.Exec(ctx, `UPDATE media_assets ma
		SET timeline_analysis_revision = $2, timeline_analysis_blob_key = $3
		FROM libraries l WHERE ma.id = $1 AND ma.media_revision = $2 AND ma.status = 'active'
		AND l.id = ma.library_id AND l.deleted_at IS NULL`, assetID, revision, key)
	return result.RowsAffected() == 1, err
}

// StoreAnalysisBIF writes the generated BIF without altering unrelated attachments.
func (s *PGMediaStore) StoreAnalysisBIF(ctx context.Context, assetID int64, revision int32, key string) (bool, error) {
	result, err := s.pool.Exec(ctx, `UPDATE media_assets ma SET attachments = (
		SELECT COALESCE(jsonb_agg(att), '[]'::jsonb) FROM jsonb_array_elements(ma.attachments) att
		WHERE lower(att->>'filename') IS DISTINCT FROM $4
	) || jsonb_build_array(jsonb_build_object('filename', $4::text, 'mime_type', $5::text, 'blob_key', $3::text))
		FROM libraries l WHERE ma.id = $1 AND ma.media_revision = $2 AND ma.status = 'active'
		AND l.id = ma.library_id AND l.deleted_at IS NULL`, assetID, revision, key, TrickplayBIFFilename, ContentTypeBIF)
	return result.RowsAffected() == 1, err
}

// StoreMediaAnalysisResults commits BIF attachment, change-detected chapter/auto
// markers, and timeline analysis in a single revision-fenced PostgreSQL
// transaction and row UPDATE, also returning affected catalog item IDs for
// cache invalidation without a separate lookup round-trip.
func (s *PGMediaStore) StoreMediaAnalysisResults(
	ctx context.Context,
	assetID int64,
	revision int32,
	write MediaAnalysisWrite,
) (bool, []int64, error) {
	if s == nil || s.pool == nil || assetID <= 0 || revision <= 0 {
		return false, nil, nil
	}
	if write.BIFBlobKey == "" && len(write.Chapters) == 0 && len(write.Markers) == 0 && write.TimelineBlobKey == "" {
		return false, nil, nil
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		existingMarkersRaw     []byte
		existingAttachmentsRaw []byte
	)
	err = tx.QueryRow(ctx, `
		SELECT ma.markers, ma.attachments
		FROM media_assets ma
		JOIN libraries l ON l.id = ma.library_id AND l.deleted_at IS NULL
		WHERE ma.id = $1
		  AND ma.media_revision = $2::integer
		  AND ma.status = 'active'
		FOR UPDATE OF ma`,
		assetID, revision,
	).Scan(&existingMarkersRaw, &existingAttachmentsRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("jobs: lock media_assets for analysis results: %w", err)
	}

	var nextAttachmentsJSON string
	if write.BIFBlobKey != "" {
		atts, err := pg.DecodeAssetAttachments(existingAttachmentsRaw)
		if err != nil {
			return false, nil, err
		}
		kept := make([]pg.AssetAttachmentJSON, 0, len(atts)+1)
		for _, att := range atts {
			if strings.EqualFold(att.Filename, TrickplayBIFFilename) {
				continue
			}
			kept = append(kept, att)
		}
		kept = append(kept, pg.AssetAttachmentJSON{
			Filename: TrickplayBIFFilename,
			MimeType: ContentTypeBIF,
			BlobKey:  write.BIFBlobKey,
		})
		enc, err := pg.EncodeAssetAttachments(kept)
		if err != nil {
			return false, nil, err
		}
		nextAttachmentsJSON = enc
	}

	var nextMarkersJSON string
	if len(write.Chapters) > 0 || len(write.Markers) > 0 {
		existingMarkers, err := pg.DecodeAssetMarkers(existingMarkersRaw)
		if err != nil {
			return false, nil, err
		}
		merged := existingMarkers
		if len(write.Chapters) > 0 {
			if incoming := buildContainerChapterMarkers(write.Chapters); len(incoming) > 0 {
				merged = pg.MergeContainerMarkers(merged, incoming)
			}
		}
		if len(write.Markers) > 0 {
			merged = mergeAutoDetectedMarkers(merged, write.Markers)
		}
		if !slices.Equal(existingMarkers, merged) {
			enc, err := pg.EncodeAssetMarkers(merged)
			if err != nil {
				return false, nil, err
			}
			nextMarkersJSON = enc
		}
	}

	if nextAttachmentsJSON == "" && nextMarkersJSON == "" && write.TimelineBlobKey == "" {
		return false, nil, nil
	}

	var itemIDs []int64
	batch := &pgx.Batch{}
	batch.Queue(`
		UPDATE media_assets
		SET attachments                = COALESCE(NULLIF($3::text, '')::jsonb, attachments),
		    markers                    = COALESCE(NULLIF($4::text, '')::jsonb, markers),
		    timeline_analysis_revision = CASE WHEN $5::text <> '' THEN $2::integer ELSE timeline_analysis_revision END,
		    timeline_analysis_blob_key = CASE WHEN $5::text <> '' THEN $5::text ELSE timeline_analysis_blob_key END
		WHERE id = $1`,
		assetID, revision, nextAttachmentsJSON, nextMarkersJSON, write.TimelineBlobKey,
	)
	batch.Queue(`
		SELECT DISTINCT mv.item_id
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE ps.asset_id = $1 AND mv.item_id > 0
		ORDER BY mv.item_id ASC`,
		assetID,
	).Query(func(rows pgx.Rows) error {
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			itemIDs = append(itemIDs, id)
		}
		return rows.Err()
	})
	if err := tx.SendBatch(ctx, batch).Close(); err != nil {
		return false, nil, fmt.Errorf("jobs: persist coalesced media analysis for asset %d: %w", assetID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, nil, err
	}
	return true, itemIDs, nil
}

// ResolveAssetItemID resolves a media_assets.id to its primary owning item_id.
func (s *PGMediaStore) ResolveAssetItemID(ctx context.Context, assetID int64) (int64, error) {
	if s == nil || s.pool == nil || assetID <= 0 {
		return 0, nil
	}
	var itemID int64
	err := s.pool.QueryRow(ctx, `
		SELECT COALESCE(mv.item_id, 0)
		FROM playable_segments ps
		JOIN media_versions mv ON mv.id = ps.version_id
		WHERE ps.asset_id = $1
		ORDER BY ps.version_id ASC, ps.part_index ASC
		LIMIT 1
	`, assetID).Scan(&itemID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	return itemID, nil
}
